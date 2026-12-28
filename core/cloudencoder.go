package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// This file is the encoder's side of cloud encoding (cmd/cloudencoder). See
// cloudjob.go for the contract.

// cloudLeaseTTLSeconds is short because the claim and the lease are renewed: a
// killed encoder blocks its job and its content for a few minutes, not for the
// length of a run. A variable for tests.
var cloudLeaseTTLSeconds = 180.0

// cloudReportTime is kept free at the end of an encoder's life to record why
// it stopped.
const cloudReportTime = 30 * time.Second

// ErrCloudInterrupted means the machine is being taken away and the provider
// starts the job again on another one.
var ErrCloudInterrupted = errors.New("interrupted; the provider starts the job again")

var errCloudTimeLimit = errors.New("the time limit was reached before the encode was done")

// EncodeCloudJob encodes the source one job names, uploads it and records the
// result for the host. pair is the pair's name, as in hlskeys --pair. It
// returns an error when the job did not succeed; the result says so too, except
// for a job that is over or that another encoder has. A deadline on ctx is the
// provider's own time limit. restarts says that the provider starts the job
// again if ctx is cancelled, so the job is left open for that.
func EncodeCloudJob(ctx context.Context, cfg *Config, logger *Logger, pair, jobID string, restarts bool) error {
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
	lock := AcquireOptions{
		Client: a.destClient, Bucket: dest, Platform: cfg.Platform, Logger: a.logger,
		MaxRuntimeSeconds: time.Until(job.ExpiresAt).Seconds(), LockTTLSeconds: cloudLeaseTTLSeconds,
	}
	claim, err := acquireOrOutwait(ctx, lock, cloudClaimKey(jobID), job.Nonce)
	if err != nil {
		return err
	}
	if claim == nil {
		return errors.New("another encoder has the job")
	}
	reported := true
	defer func() {
		if reported {
			releaseAfterRun(claim)
		} else {
			claim.stopRenewing() // left to expire, which tells the host
		}
	}()
	if done, err := getJSONObject[cloudResult](ctx, a.destClient, dest, cloudResultKey(jobID)); err != nil {
		return err
	} else if done != nil && done.Nonce == job.Nonce {
		return errors.New("the job is already done")
	}

	end := job.ExpiresAt
	if limit, ok := ctx.Deadline(); ok && limit.Add(-cloudReportTime).Before(end) {
		end = limit.Add(-cloudReportTime)
	}
	lctx, stop := context.WithDeadlineCause(ctx, end, errCloudTimeLimit)
	defer stop()
	jctx, cancel := context.WithCancelCause(lctx)
	defer cancel(nil)
	claim.KeepAlive(cancel)
	result, err := encodeCloudJob(jctx, cfg, a, job, lock)
	if cause := context.Cause(jctx); errors.Is(cause, errLockLost) {
		return cause // whoever has the job now reports on it
	} else if err != nil && errors.Is(cause, errCloudTimeLimit) {
		err = cause
	}
	if err != nil && restarts && errors.Is(ctx.Err(), context.Canceled) {
		// Keep the claim: it tells the host that the job was taken. The next
		// encoder waits for it to expire, and so does the host, for longer.
		reported = false
		a.logger.Warn("interrupted; the provider starts the job again", Fields{"sourceKey": job.SourceKey})
		return err
	}
	if err != nil {
		result.Status, result.Error = cloudFailed, err.Error()
		a.logger.Error("cloud encode failed", Fields{"sourceKey": job.SourceKey, "error": err.Error()})
	}
	result.Nonce, result.FinishedAt = job.Nonce, time.Now().UTC()
	// A signal or the deadline ends the work, not the report about it.
	rctx, stopReport := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stopReport()
	if werr := putJSONObject(rctx, a.destClient, dest, cloudResultKey(jobID), result); werr != nil {
		reported = false
		return errors.Join(err, werr)
	}
	return err
}

// acquireOrOutwait takes a lock. If another encoder holds it, it waits once for
// the time that lock lives without being renewed: a provider that lost a machine
// starts its job again on another one, and the first encoder's locks remain. It
// returns nil if the holder turns out to be alive.
func acquireOrOutwait(ctx context.Context, opts AcquireOptions, key, purpose string) (*LockHandle, error) {
	opts.Key, opts.Purpose = key, purpose
	lock, err := AcquireLock(ctx, opts)
	if lock != nil || err != nil {
		return lock, err
	}
	sleepCtx(ctx, time.Duration(opts.LockTTLSeconds*float64(time.Second))+time.Second)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return AcquireLock(ctx, opts)
}

// encodeCloudJob does the work. The result it returns with an error carries the
// content ID, so the host can remove whatever was uploaded.
func encodeCloudJob(ctx context.Context, cfg *Config, a pairArgs, job *cloudJob, lock AcquireOptions) (result cloudResult, err error) {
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
	jobCfg.MaxSourceDurationSeconds = set.MaxSourceDurationSeconds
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

	lease, err := acquireOrOutwait(ctx, lock, LeaseKey(contentID), LeasePurposeTranscode)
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
	if err := putJSONObject(ctx, a.destClient, dest, cloudUploadKey(job.ID), cloudUpload{Nonce: job.Nonce, ContentID: contentID}); err != nil {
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

// CloudEncoder runs jobs for a host, however the provider hands them over.
type CloudEncoder struct {
	Config *Config
	Logger *Logger
	// WakeURL, when set, gets a POST after each job (the host's POST /wake), so
	// the host publishes the result without waiting for its next pass.
	WakeURL, WakeToken string
	// Restarts says that the provider starts an interrupted job again.
	Restarts bool
	// encode is replaced in tests.
	encode func(ctx context.Context, pair, job string) error
}

// Run encodes one job and wakes the host.
func (e *CloudEncoder) Run(ctx context.Context, pair, job string) error {
	encode := e.encode
	if encode == nil {
		encode = func(ctx context.Context, pair, job string) error {
			return EncodeCloudJob(ctx, e.Config, e.Logger, pair, job, e.Restarts)
		}
	}
	err := encode(ctx, pair, job)
	if err != nil && e.Restarts && errors.Is(ctx.Err(), context.Canceled) {
		return ErrCloudInterrupted // nothing to tell the host yet
	}
	e.wakeHost(ctx)
	return err
}

// parseCloudDispatch reads the pair and the job from a provider's event.
func parseCloudDispatch(r io.Reader) (cloudDispatch, error) {
	var d cloudDispatch
	if err := json.NewDecoder(r).Decode(&d); err != nil || d.Pair == "" || !cloudJobIDPattern.MatchString(d.Job) {
		return d, errors.New(`expected {"pair":"…","job":"…"}`)
	}
	return d, nil
}

// LambdaHandler handles one AWS Lambda event, which is the dispatch itself.
func (e *CloudEncoder) LambdaHandler(ctx context.Context, event json.RawMessage) error {
	d, err := parseCloudDispatch(bytes.NewReader(event))
	if err != nil {
		return err
	}
	return e.Run(ctx, d.Pair, d.Job)
}

// handler serves POST /encode {"pair","job"} and GET /healthz.
//
// It runs one job at a time and answers 429 while it is busy. By default the
// response comes when the job has ended, which keeps a container or function
// that lives only as long as its request alive for the whole encode. A caller
// that sends "Prefer: respond-async" gets 202 at once. A caller that
// disconnects does not end the job; ending ctx does. wait blocks until no job
// is running.
func (e *CloudEncoder) handler(ctx context.Context, token string) (handler http.Handler, wait func()) {
	busy := make(chan struct{}, 1)
	var running sync.WaitGroup
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /encode", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || !wakeTokenValid(token, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		req, err := parseCloudDispatch(http.MaxBytesReader(w, r.Body, 4<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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
			err := e.Run(ctx, req.Pair, req.Job)
			<-busy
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
func (e *CloudEncoder) wakeHost(ctx context.Context) {
	if e.WakeURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.WakeURL, nil)
	if err == nil {
		if e.WakeToken != "" {
			req.Header.Set("Authorization", "Bearer "+e.WakeToken)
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
		e.Logger.Warn("could not wake the host; it will find the result on its next pass", Fields{"error": err.Error()})
	}
}

// Serve runs the encoder's HTTP server until ctx ends, then lets a running job
// record that it was interrupted. token must accompany every job.
func (e *CloudEncoder) Serve(ctx context.Context, addr, token string) error {
	if token == "" {
		return errors.New("a token is required: anyone who can start jobs can spend money")
	}
	handler, wait := e.handler(ctx, token)
	listener, err := newListener(ctx, addr)
	if err != nil {
		return fmt.Errorf("address %q: %w", addr, err)
	}
	// No ReadTimeout: it would also end the wait of a request for its encode.
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	e.Logger.Info("cloud encoder listening", Fields{"addr": listener.Addr().String(), "version": Version})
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
