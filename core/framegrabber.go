package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The frame worker (cmd/framegrabber) answers requests an app writes to its
// source bucket as frame-requests/<contentId>/<ms>.json by writing
// by-id/<contentId>/frames/<ms>_thumb.jpg and then frames/<ms>.jpg (the
// completion marker), or frames/<ms>.error.json. It holds its own lock, so a
// request never waits behind a transcode. See SPEC.md §6b.

// FrameGrabberLockKey is the frame worker's single-runner lock in each
// destination bucket, separate from the transcoder's.
const FrameGrabberLockKey = ".framegrabber.lock"

// DefaultFrameRequestPrefix is where apps write frame requests.
const DefaultFrameRequestPrefix = "frame-requests/"

// MaxFrameRequestMs bounds requested times (48 hours).
const MaxFrameRequestMs = 48 * 3600 * 1000

// FrameKey, FrameThumbKey and FrameErrorKey are a frame's objects in the
// destination bucket.
func FrameKey(contentID string, ms int64) string {
	return fmt.Sprintf("%sframes/%d.jpg", ByIDPrefix(contentID), ms)
}

func FrameThumbKey(contentID string, ms int64) string {
	return fmt.Sprintf("%sframes/%d_thumb.jpg", ByIDPrefix(contentID), ms)
}

func FrameErrorKey(contentID string, ms int64) string {
	return fmt.Sprintf("%sframes/%d.error.json", ByIDPrefix(contentID), ms)
}

// FrameError is written to frames/<ms>.error.json for a request that cannot
// succeed as asked.
type FrameError struct {
	Error    string `json:"error"`
	FailedAt string `json:"failedAt"`
}

// FrameRequest is a parsed request key.
type FrameRequest struct {
	Key       string
	ContentID string
	Ms        int64
	// LastModified lets a rewritten request retry after an error marker.
	LastModified time.Time
}

// ParseFrameRequestKey reads <prefix><contentId>/<ms>.json.
func ParseFrameRequestKey(prefix, key string) (FrameRequest, error) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return FrameRequest{}, fmt.Errorf("key %q is outside %q", key, prefix)
	}
	contentID, file, found := strings.Cut(rest, "/")
	if !found || strings.Contains(file, "/") {
		return FrameRequest{}, fmt.Errorf("key %q is not <contentId>/<ms>.json", key)
	}
	if _, _, err := ParseContentID(contentID); err != nil {
		return FrameRequest{}, err
	}
	msText, ok := strings.CutSuffix(file, ".json")
	if !ok {
		return FrameRequest{}, fmt.Errorf("key %q does not end in .json", key)
	}
	ms, err := strconv.ParseInt(msText, 10, 64)
	if err != nil || ms < 0 || ms > MaxFrameRequestMs || strconv.FormatInt(ms, 10) != msText {
		return FrameRequest{}, fmt.Errorf("key %q has no valid millisecond time", key)
	}
	return FrameRequest{Key: key, ContentID: contentID, Ms: ms}, nil
}

type frameOutcome int

const (
	frameWritten frameOutcome = iota
	frameAlreadyDone
	frameUnavailable
	// frameDeferred: the content's output is being transcoded, or changed
	// during extraction; the request is retried on a later run.
	frameDeferred
)

// outputGeneration identifies the published HLS output of a content, and
// reports whether a transcode (or re-encode) currently holds its per-video
// lease and may be rewriting it. A scene analysis lease does not count: it
// leaves the HLS tree alone. A live lease from an older worker, which records
// no purpose, is treated as a transcode.
func outputGeneration(ctx context.Context, client *s3.Client, bucket, contentID string) (generation string, changing bool, err error) {
	lease, err := readLock(ctx, client, bucket, LeaseKey(contentID))
	if err != nil {
		return "", false, err
	}
	if lease != nil && lease.live(time.Now()) && lease.Purpose != LeasePurposeSceneAnalysis && lease.Purpose != LeasePurposeTrickplay {
		return "", true, nil
	}
	md, err := ReadMetadata(ctx, client, bucket, contentID)
	if err != nil || md == nil {
		return "", false, err
	}
	// A scene backfill rewrites metadata.json but keeps these two fields.
	return md.EncoderVersion + "@" + md.EncodedAt, false, nil
}

// processFrameRequest handles one request. Transient failures are returned
// and retried on a later run; permanent ones become an error marker.
func processFrameRequest(ctx context.Context, client *s3.Client, bucket string, req FrameRequest, logger *Logger, keys hlsKeys) (frameOutcome, error) {
	if exists, _, err := objectInfo(ctx, client, bucket, FrameKey(req.ContentID, req.Ms)); err != nil || exists {
		return frameAlreadyDone, err
	}
	// An error marker answers the request until the app rewrites it. A
	// rewritten request retries; the stale marker goes first so an app
	// polling for an answer cannot mistake it for this attempt's.
	if exists, modified, err := objectInfo(ctx, client, bucket, FrameErrorKey(req.ContentID, req.Ms)); err != nil {
		return 0, err
	} else if exists && !req.LastModified.After(modified) {
		return frameAlreadyDone, nil
	} else if exists {
		if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(FrameErrorKey(req.ContentID, req.Ms))}); err != nil {
			return 0, err
		}
	}

	// Existing frames are kept when content is re-encoded: a frame cut from
	// an earlier encode still shows that moment, and apps treat a published
	// frame as permanent. What must not happen is a frame cut from a tree
	// that is being rewritten, so wait out a transcode, and discard the
	// result if the output changed while it was extracted.
	before, changing, err := outputGeneration(ctx, client, bucket, req.ContentID)
	if err != nil {
		return 0, err
	}
	if changing {
		logger.Info("content is being transcoded; frame deferred", Fields{"contentId": req.ContentID, "ms": req.Ms})
		return frameDeferred, nil
	}

	workDir, err := os.MkdirTemp("", "framegrabber-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(workDir)

	get := func(ctx context.Context, rel string) ([]byte, error) {
		return getObjectBytes(ctx, client, bucket, ByIDPrefix(req.ContentID)+rel)
	}
	result, err := ExtractHLSFrame(ctx, keys.reader(req.ContentID, get), req.Ms, workDir)
	if err == nil || errors.Is(err, ErrFrameUnavailable) {
		// Check again before answering, with a frame or an error marker.
		after, changing, genErr := outputGeneration(ctx, client, bucket, req.ContentID)
		if genErr != nil {
			return 0, genErr
		}
		if changing || after != before {
			logger.Info("content changed during extraction; frame deferred", Fields{"contentId": req.ContentID, "ms": req.Ms})
			return frameDeferred, nil
		}
	}
	if errors.Is(err, ErrFrameUnavailable) {
		logger.Info("frame unavailable", Fields{"contentId": req.ContentID, "ms": req.Ms, "error": err.Error()})
		return frameUnavailable, putJSONObject(ctx, client, bucket, FrameErrorKey(req.ContentID, req.Ms),
			FrameError{Error: err.Error(), FailedAt: nowISO()})
	}
	if err != nil {
		return 0, err
	}
	// The thumbnail first: the full frame is the completion marker.
	if err := putFileObject(ctx, client, bucket, FrameThumbKey(req.ContentID, req.Ms), result.ThumbPath, "image/jpeg"); err != nil {
		return 0, err
	}
	if err := putFileObject(ctx, client, bucket, FrameKey(req.ContentID, req.Ms), result.FullPath, "image/jpeg"); err != nil {
		return 0, err
	}
	logger.Info("frame written", Fields{"contentId": req.ContentID, "ms": req.Ms})
	return frameWritten, nil
}

func objectInfo(ctx context.Context, client *s3.Client, bucket, key string) (bool, time.Time, error) {
	out, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		if IsNotFound(err) {
			return false, time.Time{}, nil
		}
		return false, time.Time{}, err
	}
	return true, aws.ToTime(out.LastModified), nil
}

func getObjectBytes(ctx context.Context, client *s3.Client, bucket, key string) ([]byte, error) {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		if IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	defer out.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(out.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func putFileObject(ctx context.Context, client *s3.Client, bucket, key, path, contentType string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key),
		Body: bytes.NewReader(body), ContentType: aws.String(contentType),
	})
	return err
}

// FrameRunnerOptions configures NewFrameRunner.
type FrameRunnerOptions struct {
	Config        *Config
	Logger        *Logger
	RequestPrefix string
}

// NewFrameRunner returns the frame worker's run function: for each pair, take
// the frame lock, answer one bounded batch, and release it. Calls are
// serialized.
func NewFrameRunner(opts FrameRunnerOptions) RunFunc {
	var mu sync.Mutex
	prefix := opts.RequestPrefix
	if prefix == "" {
		prefix = DefaultFrameRequestPrefix
	}
	return func(parent context.Context) RunSummary {
		mu.Lock()
		defer mu.Unlock()
		return runFrameRequests(parent, opts.Config, opts.Logger, prefix)
	}
}

func runFrameRequests(parent context.Context, cfg *Config, logger *Logger, prefix string) (sum RunSummary) {
	startedAt := time.Now()
	budget := ComputeBudgetSeconds(cfg.MaxRuntimeSeconds, cfg.BudgetMultiplier)
	ctx, cancel := context.WithTimeout(parent, time.Duration(budget*float64(time.Second)))
	defer cancel()
	sum.TotalPairs = len(cfg.Pairs)
	defer func() {
		sum.DurationMs = time.Since(startedAt).Milliseconds()
		logger.Info("frame run complete", Fields{
			"written": sum.Processed, "alreadyDone": sum.Cached, "unavailable": sum.Errored, "deferred": sum.Busy,
			"failed": sum.Failed, "durationMs": sum.DurationMs, "interrupted": ctx.Err() != nil,
		})
	}()

	lockTTL := ComputeLockTTLSeconds(cfg.MaxRuntimeSeconds, cfg.LockTTLMultiplier)
	for i, pair := range cfg.Pairs {
		if ctx.Err() != nil {
			break
		}
		pairLogger := logger.WithFields(Fields{"pairIndex": i, "tenant": pair.Name})
		sourceClient, destClient := NewS3Client(pair.Source), NewS3Client(pair.Dest)
		lock, err := AcquireLock(ctx, AcquireOptions{
			Client: destClient, Bucket: pair.Dest.Bucket, Key: FrameGrabberLockKey, Platform: cfg.Platform,
			MaxRuntimeSeconds: cfg.MaxRuntimeSeconds, LockTTLSeconds: lockTTL, Logger: pairLogger,
		})
		if err != nil || lock == nil {
			if err != nil && ctx.Err() == nil {
				sum.Failed++
				pairLogger.Error("failed to acquire frame lock", Fields{"error": err.Error()})
			}
			continue
		}
		sum.PairsProcessed++
		runPairFrameRequests(ctx, sourceClient, destClient, pair, prefix, pairLogger, &sum)
		releaseAfterRun(lock)
	}
	return sum
}

const frameBatchSize = 64
const frameCheckpoint = ".framegrabber.cursor.json"

func runPairFrameRequests(ctx context.Context, sourceClient, destClient *s3.Client, pair BucketPair, prefix string, logger *Logger, sum *RunSummary) {
	cursor, err := getJSONObject[sourceCheckpoint](ctx, destClient, pair.Dest.Bucket, frameCheckpoint)
	if err != nil {
		sum.Failed++
		logger.Error("frame checkpoint read failed", Fields{"error": err.Error()})
		return
	}
	var after, last string
	if cursor != nil && cursor.Version == 1 && cursor.SourceBucket == pair.Source.Bucket &&
		normalizeEndpoint(cursor.SourceEndpoint) == normalizeEndpoint(pair.Source.Endpoint) &&
		cursor.SourcePrefix == prefix && strings.HasPrefix(cursor.LastSourceKey, prefix) {
		after = cursor.LastSourceKey
	}
	// Store progress before releasing the pair lock, even when extraction ran
	// out of time. An interrupted request gets another turn on the next sweep.
	defer func() {
		if last == "" || last == after {
			return
		}
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := putJSONObject(save, destClient, pair.Dest.Bucket, frameCheckpoint, sourceCheckpoint{
			Version: 1, SourceBucket: pair.Source.Bucket, SourceEndpoint: pair.Source.Endpoint,
			SourcePrefix: prefix, LastSourceKey: last,
		}); err != nil {
			sum.Failed++
			logger.Error("frame checkpoint write failed", Fields{"error": err.Error()})
		}
	}()
	seen := 0
	scan := ScanOptions{Prefix: prefix, StartAfter: after, IncludeFolders: true, Filter: func(string) bool { return true }}
	for obj, err := range ScanSource(ctx, sourceClient, pair.Source.Bucket, scan) {
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			sum.Failed++
			logger.Error("frame request scan failed", Fields{"error": err.Error()})
			return
		}
		if seen == frameBatchSize {
			return
		}
		seen++
		last = obj.Key
		if !strings.HasSuffix(obj.Key, ".json") {
			continue
		}
		req, err := ParseFrameRequestKey(prefix, obj.Key)
		if err != nil {
			// Not ours to delete (the source bucket is the app's); skip it.
			logger.Warn("ignoring malformed frame request", Fields{"key": obj.Key, "error": err.Error()})
			continue
		}
		req.LastModified = obj.LastModified
		outcome, err := processFrameRequest(ctx, destClient, pair.Dest.Bucket, req, logger, pair.hls)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			sum.Failed++
			logger.Error("frame request failed", Fields{"key": obj.Key, "error": err.Error()})
			continue
		}
		switch outcome {
		case frameWritten:
			sum.Processed++
		case frameAlreadyDone:
			sum.Cached++
		case frameUnavailable:
			sum.Errored++
		case frameDeferred:
			sum.Busy++
		}
	}
	// A complete sweep starts over next time, including keys added before the cursor.
	last = ""
	if cursor != nil && ctx.Err() == nil {
		if _, err := destClient.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(pair.Dest.Bucket), Key: aws.String(frameCheckpoint)}); err != nil {
			sum.Failed++
			logger.Error("frame checkpoint reset failed", Fields{"error": err.Error()})
		}
	}
}
