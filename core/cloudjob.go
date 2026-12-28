package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Cloud encoding (CLOUD_ENCODE_URL). The worker on the host stays the only
// writer of everything shared: the lock, indexes, mappings, tombstones and
// cleanup. A cloud encoder (cmd/cloudencoder) only encodes one source and
// uploads its files under by-id/<contentId>/, all but master.m3u8. Until the
// host writes that file and the mapping, the output does not exist for anyone.
//
// The two sides talk through three objects per job in the destination bucket:
//
//	cloud-jobs/<id>/job.json     host → encoder: what to encode, how, until when
//	cloud-jobs/<id>/claim.json   encoder: this job was started
//	cloud-jobs/<id>/result.json  encoder → host: what was uploaded, or why not
//
// A source version gets one cloud attempt. If it fails or runs out of time the
// host encodes the source itself, so a broken cloud setup costs time, not videos.

const (
	cloudJobPrefix = "cloud-jobs/"
	// cloudJobMargin separates the encoder's own deadline from the moment the
	// host gives up on it, so the two never work on a job at once.
	cloudJobMargin = time.Minute
	// cloudDispatchTimeout bounds the call that starts a job.
	cloudDispatchTimeout = 30 * time.Second
)

// CloudEncodeConfig turns on cloud encoding for a transcoder.
type CloudEncodeConfig struct {
	// URL accepts POST {"pair","job"} with Token as a bearer token, and answers
	// 2xx once the job is accepted (it must not wait for the encode).
	URL   string
	Token string
	// MaxJobs is how many unfinished jobs each destination bucket may have.
	// 0 starts no new ones and still publishes those that finish.
	MaxJobs int
	// TimeoutSeconds is how long a job may take from its dispatch.
	TimeoutSeconds float64
}

func loadCloudEncode() (*CloudEncodeConfig, error) {
	c := CloudEncodeConfig{URL: os.Getenv("CLOUD_ENCODE_URL"), Token: os.Getenv("CLOUD_ENCODE_TOKEN")}
	if c.URL == "" {
		return nil, nil
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("CLOUD_ENCODE_URL must be an http(s) URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, errors.New("CLOUD_ENCODE_URL must use https unless it is a loopback address: the token is sent with every request")
	}
	if c.Token == "" {
		return nil, errors.New("CLOUD_ENCODE_TOKEN is required with CLOUD_ENCODE_URL")
	}
	maxJobs, err := parseNumber("CLOUD_ENCODE_MAX_JOBS", 2)
	if err != nil {
		return nil, err
	}
	if maxJobs < 0 || maxJobs > 1000 || maxJobs != float64(int(maxJobs)) {
		return nil, errors.New("CLOUD_ENCODE_MAX_JOBS must be a whole number from 0 to 1000")
	}
	c.MaxJobs = int(maxJobs)
	if c.TimeoutSeconds, err = parseNumber("CLOUD_ENCODE_TIMEOUT_SECONDS", 7200); err != nil {
		return nil, err
	}
	if c.TimeoutSeconds < 300 || c.TimeoutSeconds > 86400 {
		return nil, errors.New("CLOUD_ENCODE_TIMEOUT_SECONDS must be between 300 and 86400")
	}
	return &c, nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.")
}

// cloudSettings are the host's encode settings, carried by the job so the
// encoder's own environment needs only buckets and keys.
type cloudSettings struct {
	Ladder                   []LadderRung `json:"ladder"`
	AutoCrop                 AutoCropMode `json:"autoCrop"`
	Trickplay                bool         `json:"trickplay"`
	TrickplayIntervalSeconds int          `json:"trickplayIntervalSeconds"`
	SceneAnalysis            bool         `json:"sceneAnalysis"`
	SceneThreshold           float64      `json:"sceneThreshold"`
	SceneThumbnailThreshold  float64      `json:"sceneThumbnailThreshold"`
	// EncryptionKEK is the id of the wrapping key to encrypt with; empty means
	// a clear output. An encoder without that key must refuse the job.
	EncryptionKEK string `json:"encryptionKek,omitempty"`
}

// cloudJob is job.json.
type cloudJob struct {
	ID string `json:"id"`
	// Nonce ties a claim and a result to this dispatch.
	Nonce          string        `json:"nonce"`
	SourceBucket   string        `json:"sourceBucket"`
	SourceEndpoint string        `json:"sourceEndpoint"`
	SourceKey      string        `json:"sourceKey"`
	SourceEtag     string        `json:"sourceEtag"`
	SourceSize     int64         `json:"sourceSize"`
	EncoderVersion string        `json:"encoderVersion"`
	Settings       cloudSettings `json:"settings"`
	DispatchedAt   time.Time     `json:"dispatchedAt"`
	ExpiresAt      time.Time     `json:"expiresAt"`
	// HostOnly says why the host must encode this source version itself.
	HostOnly string `json:"hostOnly,omitempty"`
}

// cloudClaim is claim.json. ContentID is added before the first upload, so the
// host can clean up after an encoder that died.
type cloudClaim struct {
	Nonce     string    `json:"nonce"`
	ClaimedAt time.Time `json:"claimedAt"`
	ContentID string    `json:"contentId,omitempty"`
}

type cloudStatus string

const (
	// cloudEncoded: Files are uploaded and Master is ready to publish.
	cloudEncoded cloudStatus = "encoded"
	// cloudExists: the content is already published; nothing was uploaded.
	cloudExists cloudStatus = "exists"
	// cloudBusy: another worker is encoding the same content.
	cloudBusy   cloudStatus = "busy"
	cloudFailed cloudStatus = "failed"
)

// cloudResult is result.json.
type cloudResult struct {
	Nonce     string          `json:"nonce"`
	Status    cloudStatus     `json:"status"`
	Error     string          `json:"error,omitempty"`
	ContentID string          `json:"contentId,omitempty"`
	Metadata  *OutputMetadata `json:"metadata,omitempty"`
	// Master is the content of master.m3u8, which only the host writes.
	Master string `json:"master,omitempty"`
	// Files are the uploaded objects, relative to by-id/<contentId>/.
	Files      []string  `json:"files,omitempty"`
	FinishedAt time.Time `json:"finishedAt"`
}

// cloudJobIDPattern keeps an id from a request out of any other object key.
var cloudJobIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func cloudJobKey(id string) string    { return cloudJobPrefix + id + "/job.json" }
func cloudClaimKey(id string) string  { return cloudJobPrefix + id + "/claim.json" }
func cloudResultKey(id string) string { return cloudJobPrefix + id + "/result.json" }

// cloudJobID names the job for one version of one source.
func cloudJobID(pair BucketPair, source SourceObject) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		normalizeEndpoint(pair.Source.Endpoint), pair.Source.Bucket, source.Key,
		source.ETag, fmt.Sprint(source.Size), Version,
	}, "\x00")))
	return fmt.Sprintf("%x", sum[:16])
}

// cloudRecord is one job as found in the bucket.
type cloudRecord struct {
	job    cloudJob
	claim  *cloudClaim
	result *cloudResult
}

func (r *cloudRecord) contentID() string {
	if r.result != nil && r.result.ContentID != "" {
		return r.result.ContentID
	}
	if r.claim != nil {
		return r.claim.ContentID
	}
	return ""
}

// cloudQueue is one pair's jobs during a pass. The pair's lock is held.
type cloudQueue struct {
	cfg     CloudEncodeConfig
	records map[string]*cloudRecord
	active  int
	client  *http.Client
}

// openCloudQueue reads a pair's jobs and settles the finished ones: it
// publishes what was encoded, and hands what failed or expired to the host.
func openCloudQueue(ctx context.Context, a pairArgs, sum *RunSummary) (*cloudQueue, error) {
	q := &cloudQueue{
		cfg: *a.cfg.CloudEncode, records: map[string]*cloudRecord{},
		client: &http.Client{
			Timeout: cloudDispatchTimeout,
			// Never forward the token to another address.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	dest := a.pair.Dest.Bucket
	ids := map[string]bool{}
	for obj, err := range ScanSource(ctx, a.destClient, dest, ScanOptions{Prefix: cloudJobPrefix, Filter: func(string) bool { return true }}) {
		if err != nil {
			return nil, err
		}
		if id, _, ok := strings.Cut(strings.TrimPrefix(obj.Key, cloudJobPrefix), "/"); ok {
			ids[id] = true
		}
	}
	for id := range ids {
		job, err := getJSONObject[cloudJob](ctx, a.destClient, dest, cloudJobKey(id))
		if err != nil {
			return nil, err
		}
		if job == nil || job.ID != id {
			// The job was settled; an encoder that had outlived it left this.
			if err := q.remove(ctx, a, id); err != nil {
				return nil, err
			}
			continue
		}
		r := &cloudRecord{job: *job}
		if r.claim, err = getJSONObject[cloudClaim](ctx, a.destClient, dest, cloudClaimKey(id)); err != nil {
			return nil, err
		}
		if r.result, err = getJSONObject[cloudResult](ctx, a.destClient, dest, cloudResultKey(id)); err != nil {
			return nil, err
		}
		if r.claim != nil && r.claim.Nonce != job.Nonce {
			r.claim = nil
		}
		if r.result != nil && r.result.Nonce != job.Nonce {
			r.result = nil
		}
		q.records[id] = r
	}
	for id, r := range q.records {
		if err := q.settle(ctx, a, id, r, sum); err != nil {
			return nil, err
		}
	}
	for _, r := range q.records {
		if r.job.HostOnly == "" {
			q.active++
		}
	}
	return q, nil
}

// settle takes one job as far as it can go now. Jobs that are done are removed
// from the queue; those that remain are running, or left to the host.
func (q *cloudQueue) settle(ctx context.Context, a pairArgs, id string, r *cloudRecord, sum *RunSummary) error {
	source, wanted, err := q.currentSource(ctx, a, r.job)
	if err != nil {
		return err
	}
	expired := time.Now().After(r.job.ExpiresAt.Add(cloudJobMargin))
	if r.job.HostOnly == "" && r.result == nil && !expired {
		return nil // running, even if its source is gone: settle it once it has stopped
	}
	existing, err := ReadMapping(ctx, a.destClient, a.pair.Dest.Bucket, r.job.SourceKey)
	if err != nil {
		return err
	}
	fields := Fields{"sourceKey": r.job.SourceKey, "job": id}
	if !wanted || IsCachedMapping(existing, r.job.SourceEtag, r.job.SourceSize) {
		// The source was deleted, replaced or excluded, or it is published.
		if err := q.discard(ctx, a, id, r); err != nil {
			return err
		}
		a.logger.Info("cloud job closed", fields)
		return q.remove(ctx, a, id)
	}
	if r.job.HostOnly != "" {
		return nil
	}
	if r.result == nil {
		return q.leaveToHost(ctx, a, id, r, "the cloud encoder did not finish in time")
	}
	switch r.result.Status {
	case cloudEncoded:
		deduped, err := q.publish(ctx, a, source, existing, r)
		if errors.Is(err, errCloudResultUnusable) {
			return q.leaveToHost(ctx, a, id, r, err.Error())
		}
		if err != nil {
			return err
		}
		if deduped {
			sum.Deduped++
			if err := q.discard(ctx, a, id, r); err != nil {
				return err
			}
		} else {
			sum.Processed++
		}
		fields["contentId"], fields["deduped"] = r.result.ContentID, deduped
		a.logger.Info("cloud encode published", fields)
		return q.remove(ctx, a, id)
	case cloudExists, cloudBusy:
		if !contentPattern.MatchString(r.result.ContentID) {
			return q.leaveToHost(ctx, a, id, r, "the result names no content")
		}
		published, err := TranscodedOutputExists(ctx, a.destClient, a.pair.Dest.Bucket, r.result.ContentID)
		if err != nil {
			return err
		}
		if published {
			if err := mapDeduplicated(ctx, a, source, r.result.ContentID, existing); err != nil {
				return err
			}
			sum.Deduped++
			return q.remove(ctx, a, id)
		}
		// Whoever had this content is not done, or failed. Start over; the
		// sweep that follows may dispatch it again.
		return q.remove(ctx, a, id)
	default:
		return q.leaveToHost(ctx, a, id, r, firstNonEmpty(r.result.Error, "unknown result"))
	}
}

// currentSource reports whether the source version a job is for still exists
// and may be processed.
func (q *cloudQueue) currentSource(ctx context.Context, a pairArgs, job cloudJob) (SourceObject, bool, error) {
	if job.SourceBucket != a.pair.Source.Bucket || normalizeEndpoint(job.SourceEndpoint) != normalizeEndpoint(a.pair.Source.Endpoint) ||
		!strings.HasPrefix(job.SourceKey, a.pair.Source.Prefix) || a.excluded[job.SourceKey] || job.EncoderVersion != Version {
		return SourceObject{}, false, nil
	}
	head, err := a.sourceClient.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(job.SourceBucket), Key: aws.String(job.SourceKey)})
	if IsNotFound(err) {
		return SourceObject{}, false, nil
	}
	if err != nil {
		return SourceObject{}, false, err
	}
	source := SourceObject{
		Key: job.SourceKey, ETag: strings.Trim(aws.ToString(head.ETag), `"`),
		Size: aws.ToInt64(head.ContentLength), LastModified: aws.ToTime(head.LastModified),
	}
	return source, source.ETag == job.SourceEtag && source.Size == job.SourceSize, nil
}

// errCloudResultUnusable marks a result the host must not publish. The source
// is then encoded on the host.
var errCloudResultUnusable = errors.New("cloud result unusable")

// publish makes an encoder's upload live. It may run again after a crash at any
// point: every step overwrites or adds what an earlier attempt already wrote.
// deduped reports that the same content was published by someone else meanwhile.
func (q *cloudQueue) publish(ctx context.Context, a pairArgs, source SourceObject, existing *SourceMapping, r *cloudRecord) (deduped bool, err error) {
	dest, id, md := a.pair.Dest.Bucket, r.result.ContentID, r.result.Metadata
	if err := checkCloudResult(a, r); err != nil {
		return false, err
	}
	live, err := getObjectBytes(ctx, a.destClient, dest, MasterPlaylistKey(id))
	if err != nil {
		return false, err
	}
	if live != nil && string(live) != r.result.Master {
		return true, mapDeduplicated(ctx, a, source, id, existing)
	}
	// Cleanup may have deleted this content while the encoder was uploading
	// (the last other source with the same bytes went away).
	uploaded := map[string]bool{}
	for obj, err := range ScanSource(ctx, a.destClient, dest, ScanOptions{Prefix: ByIDPrefix(id), Filter: func(string) bool { return true }}) {
		if err != nil {
			return false, err
		}
		uploaded[strings.TrimPrefix(obj.Key, ByIDPrefix(id))] = true
	}
	for _, rel := range r.result.Files {
		if !uploaded[rel] {
			return false, fmt.Errorf("%w: %s is missing", errCloudResultUnusable, rel)
		}
	}
	fp, err := ReadFingerprint(ctx, a.destClient, dest, id)
	if err != nil {
		return false, err
	}
	if fp == nil {
		return false, fmt.Errorf("%w: its fingerprint is missing", errCloudResultUnusable)
	}

	matches, err := findMatches(ctx, a, source.Key, id, fp, md.Source)
	if err != nil {
		return false, err
	}
	md.PerceptualMatches = MetadataMatches(matches)
	if err := UpsertIndexEntry(ctx, a.destClient, dest, fingerprintEntry(md, fp)); err != nil {
		return false, err
	}
	tool := keyTool{client: a.destClient, bucket: dest}
	if a.pair.hls.enabled {
		intent := &publishIntent{
			Output: md, Grace: 2 * time.Hour, Staged: cloudMediaFiles(r.result.Files),
			MasterHash: fmt.Sprintf("%x", sha256.Sum256([]byte(r.result.Master))),
		}
		if err := putJSONObject(ctx, a.destClient, dest, intentKey(id), intent); err != nil {
			return false, err
		}
		if err := tool.put(ctx, MasterPlaylistKey(id), []byte(r.result.Master)); err != nil {
			return false, err
		}
		if err := tool.finishPublish(ctx, id, intent); err != nil {
			return false, err
		}
	} else {
		if err := WriteMetadata(ctx, a.destClient, dest, *md); err != nil {
			return false, err
		}
		if err := tool.put(ctx, MasterPlaylistKey(id), []byte(r.result.Master)); err != nil {
			return false, err
		}
	}
	if err := writeMappingWithRefs(ctx, a, buildMapping(source, a.pair, id, encodedCropStamp(a, md)), existing, live != nil); err != nil {
		return false, err
	}
	clearTombstone(ctx, a, source.Key)
	return false, nil
}

// checkCloudResult rejects a result that does not fit the job or this pair. An
// encoder set up differently from the host must not decide what is published,
// least of all whether it is encrypted.
func checkCloudResult(a pairArgs, r *cloudRecord) error {
	md := r.result.Metadata
	unusable := func(why string) error { return fmt.Errorf("%w: %s", errCloudResultUnusable, why) }
	if !contentPattern.MatchString(r.result.ContentID) || md == nil || md.ContentID != r.result.ContentID || md.EncoderVersion != Version {
		return unusable("it does not describe an output of this encoder version")
	}
	encrypted := md.Encryption != nil && md.Encryption.Method == "AES-128"
	if encrypted != a.pair.hls.enabled || encrypted && md.Encryption.KEK != a.pair.hls.current {
		return unusable("its encryption differs from this pair's")
	}
	files := map[string]bool{}
	for _, rel := range r.result.Files {
		if !safeHLSPath.MatchString(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "../") || rel == "master.m3u8" || rel == "metadata.json" {
			return unusable("unexpected file name")
		}
		files[rel] = true
	}
	variants := parseMasterPlaylist([]byte(r.result.Master))
	if len(variants) == 0 || len(variants) != len(md.Ladder) {
		return unusable("its master playlist does not list every rendition")
	}
	for _, v := range variants {
		if !mediaPath(v.uri) || !files[v.uri] {
			return unusable("its master playlist names a file that was not uploaded")
		}
	}
	return nil
}

// cloudMediaFiles are the uploads named after this one encode. The rest
// (previews, scene thumbnails) keep fixed names shared by every encode of the
// same content.
func cloudMediaFiles(files []string) []string {
	var media []string
	for _, rel := range files {
		if mediaPath(rel) || envelopeName.MatchString(rel) {
			media = append(media, rel)
		}
	}
	return media
}

// mapDeduplicated points a source at content that is already published.
func mapDeduplicated(ctx context.Context, a pairArgs, source SourceObject, contentID string, existing *SourceMapping) error {
	// The content was encoded under whatever mode applied then, so the
	// mapping carries no AUTO_CROP stamp: the backfill checks it.
	if err := writeMappingWithRefs(ctx, a, buildMapping(source, a.pair, contentID, ""), existing, true); err != nil {
		return err
	}
	clearTombstone(ctx, a, source.Key)
	return nil
}

// discard deletes what a stopped encoder uploaded, unless it is live or belongs
// to another job for the same content.
func (q *cloudQueue) discard(ctx context.Context, a pairArgs, id string, r *cloudRecord) error {
	contentID, dest := r.contentID(), a.pair.Dest.Bucket
	if !contentPattern.MatchString(contentID) {
		return nil // it never got as far as uploading
	}
	live, err := getObjectBytes(ctx, a.destClient, dest, MasterPlaylistKey(contentID))
	if err != nil {
		return err
	}
	if live != nil {
		if r.result == nil || r.result.Status != cloudEncoded || r.result.Master == string(live) {
			return nil
		}
		// Never live, so no player needs a grace period. deleteRetired still
		// checks them against the live playlists.
		tool := keyTool{client: a.destClient, bucket: dest}
		return tool.deleteRetired(ctx, retiredMedia{ContentID: contentID, Objects: cloudMediaFiles(r.result.Files)})
	}
	for otherID, other := range q.records {
		if otherID != id && other.contentID() == contentID {
			return nil
		}
	}
	if _, err := DeleteByIDDirectory(ctx, a.destClient, dest, contentID); err != nil {
		return err
	}
	return DeleteFingerprint(ctx, a.destClient, dest, contentID)
}

// leaveToHost gives up on the cloud for this source version. The record stays,
// so that later passes do not dispatch it again.
func (q *cloudQueue) leaveToHost(ctx context.Context, a pairArgs, id string, r *cloudRecord, reason string) error {
	a.logger.Error("cloud encode failed; the host will encode this source", Fields{"sourceKey": r.job.SourceKey, "job": id, "error": reason})
	if err := q.discard(ctx, a, id, r); err != nil {
		return err
	}
	r.job.HostOnly = reason
	r.claim, r.result = nil, nil
	return putJSONObject(ctx, a.destClient, a.pair.Dest.Bucket, cloudJobKey(id), r.job)
}

func (q *cloudQueue) remove(ctx context.Context, a pairArgs, id string) error {
	delete(q.records, id)
	// job.json goes first: without it, nobody acts on the other two.
	for _, key := range []string{cloudJobKey(id), cloudClaimKey(id), cloudResultKey(id)} {
		if _, err := a.destClient.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(a.pair.Dest.Bucket), Key: aws.String(key)}); err != nil && !IsNotFound(err) {
			return err
		}
	}
	return nil
}

// offer gives a source to the cloud. handled is false when the host should
// encode it itself.
func (q *cloudQueue) offer(ctx context.Context, a pairArgs, source SourceObject) (outcome processOutcome, handled bool, err error) {
	id := cloudJobID(a.pair, source)
	if r := q.records[id]; r != nil {
		return outcomePending, r.job.HostOnly == "", nil
	}
	if q.cfg.MaxJobs == 0 {
		return 0, false, nil
	}
	if q.active >= q.cfg.MaxJobs {
		return outcomePending, true, nil
	}
	now := time.Now().UTC()
	job := cloudJob{
		ID: id, Nonce: randomHex(8),
		SourceBucket: a.pair.Source.Bucket, SourceEndpoint: a.pair.Source.Endpoint,
		SourceKey: source.Key, SourceEtag: source.ETag, SourceSize: source.Size, EncoderVersion: Version,
		Settings: cloudSettings{
			Ladder: a.cfg.Ladder, AutoCrop: a.pair.AutoCrop,
			Trickplay: a.cfg.Trickplay, TrickplayIntervalSeconds: a.cfg.TrickplayIntervalSeconds,
			SceneAnalysis: a.cfg.SceneAnalysis, SceneThreshold: a.cfg.SceneThreshold, SceneThumbnailThreshold: a.cfg.SceneThumbnailThreshold,
		},
		DispatchedAt: now, ExpiresAt: now.Add(time.Duration(q.cfg.TimeoutSeconds * float64(time.Second))),
	}
	if a.pair.hls.enabled {
		job.Settings.EncryptionKEK = a.pair.hls.current
	}
	if err := putJSONObject(ctx, a.destClient, a.pair.Dest.Bucket, cloudJobKey(id), job); err != nil {
		return 0, true, err
	}
	r := &cloudRecord{job: job}
	q.records[id] = r
	status, err := q.dispatch(ctx, a, id)
	switch {
	case ctx.Err() != nil:
		return 0, true, ctx.Err() // the job expires, or the encoder has it
	case status == http.StatusTooManyRequests:
		// The provider is full: wait for a later pass.
		q.active = q.cfg.MaxJobs
		return outcomePending, true, q.remove(ctx, a, id)
	case err != nil:
		return 0, false, q.leaveToHost(ctx, a, id, r, "dispatch failed: "+err.Error())
	}
	q.active++
	a.logger.Info("source sent to the cloud encoder", Fields{"sourceKey": source.Key, "job": id, "expiresAt": job.ExpiresAt.Format(time.RFC3339)})
	return outcomeDispatched, true, nil
}

// cloudDispatch is the body of the call that starts a job. It names no bucket
// and carries no credential: the encoder has its own configuration.
type cloudDispatch struct {
	Pair string `json:"pair"`
	Job  string `json:"job"`
}

func (q *cloudQueue) dispatch(ctx context.Context, a pairArgs, id string) (status int, err error) {
	body, err := json.Marshal(cloudDispatch{Pair: a.name, Job: id})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+q.cfg.Token)
	// cmd/cloudencoder answers at once when asked to, instead of after the encode.
	req.Header.Set("Prefer", "respond-async")
	res, err := q.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL, which may hold a secret path
		}
		return 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return res.StatusCode, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return res.StatusCode, nil
}
