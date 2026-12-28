package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// This file is the encoder's side of cloud encoding (cmd/cloudencoder). See
// cloudjob.go for the contract.

// cloudLeaseTTLSeconds is short because the lease is renewed: a killed encoder
// blocks its content for a few minutes, not for the length of a run.
const cloudLeaseTTLSeconds = 300

// EncodeCloudJob encodes the source one job names, uploads it and records the
// result for the host. pair is the pair's name, as in hlskeys --pair. It
// returns an error when the job did not succeed; the result says so too, except
// for a job that is gone or that another encoder already took.
func EncodeCloudJob(ctx context.Context, cfg *Config, logger *Logger, pair, jobID string) error {
	a := pairArgs{name: pair, logger: logger.WithFields(Fields{"tenant": pair, "job": jobID}), lockTTLSeconds: cloudLeaseTTLSeconds}
	found := false
	for i, p := range cfg.Pairs {
		if pairName(p, i) == pair {
			a.pair, found = p, true
		}
	}
	if !found {
		return fmt.Errorf("no bucket pair is named %q", pair)
	}
	a.sourceClient, a.destClient = NewS3Client(a.pair.Source), NewS3Client(a.pair.Dest)
	dest := a.pair.Dest.Bucket

	job, err := getJSONObject[cloudJob](ctx, a.destClient, dest, cloudJobKey(jobID))
	if err != nil {
		return err
	}
	if job == nil || job.ID != jobID || job.HostOnly != "" || !time.Now().Before(job.ExpiresAt) {
		return errors.New("the job does not exist or is over")
	}
	// Providers may deliver a job twice. The second one stops here, without a
	// result, because the first is still going to write one.
	claimed, err := claimCloudJob(ctx, a, job)
	if err != nil {
		return err
	}
	if !claimed {
		return errors.New("the job was already taken by another encoder")
	}

	jctx, cancel := context.WithDeadline(ctx, job.ExpiresAt)
	defer cancel()
	result, err := encodeCloudJob(jctx, cfg, a, job)
	if err != nil {
		result.Status, result.Error = cloudFailed, err.Error()
		a.logger.Error("cloud encode failed", Fields{"sourceKey": job.SourceKey, "error": err.Error()})
	}
	result.Nonce, result.FinishedAt = job.Nonce, time.Now().UTC()
	// A signal or the deadline ends the work, not the report about it.
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if werr := putJSONObject(rctx, a.destClient, dest, cloudResultKey(jobID), result); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

func claimCloudJob(ctx context.Context, a pairArgs, job *cloudJob) (bool, error) {
	body, err := json.Marshal(cloudClaim{Nonce: job.Nonce, ClaimedAt: time.Now().UTC()})
	if err != nil {
		return false, err
	}
	_, err = a.destClient.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(a.pair.Dest.Bucket), Key: aws.String(cloudClaimKey(job.ID)),
		Body: bytes.NewReader(body), ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*"),
	})
	if IsPreconditionFailed(err) {
		return false, nil
	}
	return err == nil, err
}

// encodeCloudJob does the work. The result it returns with an error carries the
// content ID, so the host can remove whatever was uploaded.
func encodeCloudJob(ctx context.Context, cfg *Config, a pairArgs, job *cloudJob) (result cloudResult, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer func() {
		if cause := context.Cause(ctx); err != nil && errors.Is(cause, errLockLost) {
			err = cause
		}
		cancel(nil)
	}()
	dest := a.pair.Dest.Bucket
	if job.EncoderVersion != Version {
		return result, fmt.Errorf("this encoder is version %s and the host is %s; run the same image on both", Version, job.EncoderVersion)
	}
	if job.SourceBucket != a.pair.Source.Bucket || normalizeEndpoint(job.SourceEndpoint) != normalizeEndpoint(a.pair.Source.Endpoint) {
		return result, errors.New("this encoder's source bucket differs from the host's")
	}
	kek := ""
	if a.pair.hls.enabled {
		kek = a.pair.hls.current
	}
	if kek != job.Settings.EncryptionKEK {
		return result, errors.New("this encoder's HLS encryption settings differ from the host's")
	}
	set := job.Settings
	jobCfg := *cfg
	jobCfg.Ladder = set.Ladder
	jobCfg.Trickplay, jobCfg.TrickplayIntervalSeconds = set.Trickplay, set.TrickplayIntervalSeconds
	jobCfg.SceneThreshold, jobCfg.SceneThumbnailThreshold = set.SceneThreshold, set.SceneThumbnailThreshold
	a.cfg, a.pair.AutoCrop = &jobCfg, set.AutoCrop

	tempDir, err := os.MkdirTemp("", "cloudencoder-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tempDir)
	localSource := filepath.Join(tempDir, "source")
	a.logger.Info("downloading", Fields{"sourceKey": job.SourceKey, "sizeBytes": job.SourceSize})
	dl, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, job.SourceKey, localSource)
	if err != nil {
		return result, err
	}
	if dl.ETag != job.SourceEtag {
		return result, errors.New("the source changed after the job was created")
	}
	contentID := FormatContentID(SchemeSHA256, dl.SHA256)
	result.ContentID = contentID

	lease, err := AcquireLease(ctx, AcquireOptions{
		Client: a.destClient, Bucket: dest, Platform: a.cfg.Platform,
		MaxRuntimeSeconds: time.Until(job.ExpiresAt).Seconds(), LockTTLSeconds: a.lockTTLSeconds, Logger: a.logger,
		Purpose: LeasePurposeTranscode,
	}, contentID)
	if err != nil {
		return result, err
	}
	if lease == nil {
		result.Status = cloudBusy
		return result, nil
	}
	lease.KeepAlive(cancel)
	defer releaseAfterRun(lease)
	exists, err := TranscodedOutputExists(ctx, a.destClient, dest, contentID)
	if err != nil {
		return result, err
	}
	if exists {
		result.Status = cloudExists
		return result, nil
	}

	plan, err := planEncode(ctx, a, job.SourceKey, localSource, tempDir, nil)
	if err != nil {
		return result, err
	}
	outputDir := filepath.Join(tempDir, "hls")
	md, err := plan.encode(ctx, a, contentID, outputDir)
	if err != nil {
		return result, err
	}

	// The host may have stopped waiting for this job while it was encoding.
	// Name the content before the first upload, for its cleanup.
	current, err := getJSONObject[cloudJob](ctx, a.destClient, dest, cloudJobKey(job.ID))
	if err != nil {
		return result, err
	}
	if current == nil || current.Nonce != job.Nonce || current.HostOnly != "" {
		return result, errors.New("the host gave up on the job")
	}
	if err := putJSONObject(ctx, a.destClient, dest, cloudClaimKey(job.ID), cloudClaim{Nonce: job.Nonce, ClaimedAt: job.DispatchedAt, ContentID: contentID}); err != nil {
		return result, err
	}
	prefix := ByIDPrefix(contentID)
	if set.SceneAnalysis {
		hls := a.pair.hls.reader(contentID, localHLSGetter(outputDir))
		if err := uploadSceneAnalysis(ctx, a, contentID, localSource, plan.probe.DurationSeconds, tempDir, hls, md); err != nil {
			if ctx.Err() != nil {
				return result, err
			}
			a.logger.Error("scene analysis failed; the output goes without it", Fields{"sourceKey": job.SourceKey, "contentId": contentID, "error": err.Error()})
		}
	}
	// Playlists get names of their own too, so that an upload can never change
	// an output that someone else published meanwhile.
	_, master, err := tagPlaylists(ctx, outputDir, randomHex(8))
	if err != nil {
		return result, err
	}
	if err := os.Remove(filepath.Join(outputDir, "master.m3u8")); err != nil {
		return result, err
	}
	keys, err := UploadDirectory(ctx, a.destClient, dest, prefix, outputDir, 8)
	if err != nil {
		return result, err
	}
	if err := UploadFingerprint(ctx, a.destClient, dest, contentID, SerializeFingerprint(plan.fingerprint)); err != nil {
		return result, err
	}
	result.Status, result.Metadata, result.Master = cloudEncoded, md, string(master)
	for _, key := range keys {
		result.Files = append(result.Files, strings.TrimPrefix(key, prefix))
	}
	a.logger.Info("cloud encode uploaded", Fields{"sourceKey": job.SourceKey, "contentId": contentID, "files": len(keys)})
	return result, nil
}

// CloudEncoderOptions configures the encoder's HTTP server.
type CloudEncoderOptions struct {
	Config *Config
	Logger *Logger
	Addr   string
	// Token must accompany every job as a bearer token.
	Token string
	// WakeURL, when set, gets a POST after each job (the host's POST /wake), so
	// the host publishes the result without waiting for its next pass.
	WakeURL, WakeToken string
	// encode is replaced in tests.
	encode func(ctx context.Context, pair, job string) error
}

// NewCloudEncoderHandler serves POST /encode {"pair","job"} and GET /healthz.
//
// It runs one job at a time and answers 429 while it is busy. By default the
// response comes when the job has ended, which keeps a container or function
// that lives only as long as its request alive for the whole encode. A caller
// that sends "Prefer: respond-async" gets 202 at once. A caller that
// disconnects does not end the job; ending ctx does. wait blocks until no job
// is running.
func NewCloudEncoderHandler(ctx context.Context, opts CloudEncoderOptions) (handler http.Handler, wait func()) {
	encode := opts.encode
	if encode == nil {
		encode = func(ctx context.Context, pair, job string) error {
			return EncodeCloudJob(ctx, opts.Config, opts.Logger, pair, job)
		}
	}
	busy := make(chan struct{}, 1)
	var running sync.WaitGroup
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /encode", func(w http.ResponseWriter, r *http.Request) {
		if opts.Token == "" || !wakeTokenValid(opts.Token, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req cloudDispatch
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.Pair == "" || !cloudJobIDPattern.MatchString(req.Job) {
			http.Error(w, "expected {\"pair\":\"…\",\"job\":\"…\"}", http.StatusBadRequest)
			return
		}
		select {
		case busy <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "60")
			http.Error(w, "an encode is already running", http.StatusTooManyRequests)
			return
		}
		done := make(chan error, 1)
		running.Add(1)
		go func() {
			defer running.Done()
			err := encode(ctx, req.Pair, req.Job)
			<-busy
			wakeHost(ctx, opts)
			done <- err
		}()
		if strings.Contains(r.Header.Get("Prefer"), "respond-async") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-r.Context().Done():
		case err := <-done:
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("encoded\n"))
		}
	})
	return mux, running.Wait
}

// wakeHost is a hint: without it the host settles the job on its next pass.
func wakeHost(ctx context.Context, opts CloudEncoderOptions) {
	if opts.WakeURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, opts.WakeURL, nil)
	if err == nil {
		if opts.WakeToken != "" {
			req.Header.Set("Authorization", "Bearer "+opts.WakeToken)
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		var res *http.Response
		if res, err = client.Do(req); err == nil {
			res.Body.Close()
			if res.StatusCode > 299 {
				err = fmt.Errorf("HTTP %d", res.StatusCode)
			}
		}
	}
	if err != nil {
		opts.Logger.Warn("could not wake the host; it will find the result on its next pass", Fields{"error": err.Error()})
	}
}

// ServeCloudEncoder runs the encoder's HTTP server until ctx ends, then lets a
// running job record that it was interrupted.
func ServeCloudEncoder(ctx context.Context, opts CloudEncoderOptions) error {
	if opts.Token == "" {
		return errors.New("a token is required: anyone who can start jobs can spend money")
	}
	handler, wait := NewCloudEncoderHandler(ctx, opts)
	listener, err := newListener(ctx, opts.Addr)
	if err != nil {
		return fmt.Errorf("address %q: %w", opts.Addr, err)
	}
	// No ReadTimeout: it would also end the wait of a request for its encode.
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	opts.Logger.Info("cloud encoder listening", Fields{"addr": listener.Addr().String(), "version": Version})
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	wait()
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return server.Shutdown(sctx)
}
