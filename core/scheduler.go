package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"
)

type sourceProcessor func(context.Context, pairArgs, SourceObject) (processOutcome, error)

type scheduledPair struct {
	args                         pairArgs
	next                         func() (SourceObject, error, bool)
	stop                         func()
	lock                         *LockHandle
	done                         bool
	lastAttempted, lastCompleted string
	// work ends when the run is interrupted or this pair's lock is lost;
	// scan also ends with the run's budget.
	work, scan context.Context
	cancel     func()
}

// NewTranscoderRunner retains the next tenant between sweeps. Calls on one
// runner are serialized: there is at most one active source job across tenants.
func NewTranscoderRunner(opts OrchestratorOptions) RunFunc {
	return newRunner(opts, processSource, false)
}

// NewImageRunner provides the same scheduler for the image worker.
func NewImageRunner(opts OrchestratorOptions) RunFunc {
	return newRunner(opts, processImage, true)
}

func newRunner(opts OrchestratorOptions, process sourceProcessor, images bool) RunFunc {
	var mu sync.Mutex
	next := 0
	return func(ctx context.Context) RunSummary {
		mu.Lock()
		defer mu.Unlock()
		return runScheduled(ctx, opts, &next, process, images)
	}
}

// runScheduled pulls one source per tenant per round. Iterators retain only a
// listing page, not the entire bucket. Locks remain held while a pair's scan is
// suspended, preserving the existing bucket-global index/cleanup invariants.
//
// The budget decides when to stop starting work. A source already being
// processed is finished: the locks are renewed while they are held, so an
// encode longer than the budget completes instead of being restarted by every
// later run. EncodeTimeoutSeconds bounds it.
func runScheduled(parent context.Context, opts OrchestratorOptions, nextPair *int, process sourceProcessor, images bool) (sum RunSummary) {
	cfg, logger := opts.Config, opts.Logger
	startedAt := time.Now()
	budget := ComputeBudgetSeconds(cfg.MaxRuntimeSeconds, cfg.BudgetMultiplier)
	endsAt := startedAt.Add(time.Duration(budget * float64(time.Second)))
	ctx, cancel := context.WithDeadline(parent, endsAt)
	defer cancel()
	sum = RunSummary{TotalPairs: len(cfg.Pairs)}
	hintCtx, stopHint := context.WithTimeout(ctx, min(2*time.Second, time.Until(endsAt)/10))
	resume, err := readTenantCheckpoint(hintCtx, cfg.Pairs, images, *nextPair)
	stopHint()
	if err != nil {
		sum.Failed++
		logger.Error("failed to read tenant progress", Fields{"error": err.Error()})
		resume = *nextPair // A scheduling hint must not disable other tenants.
	}
	*nextPair = resume
	pairs := make([]scheduledPair, len(cfg.Pairs))
	var scenes, previews *analysisBackfill
	if !images && cfg.SceneBackfill && cfg.SceneBackfillMaxPerRun > 0 {
		scenes = newSceneBackfill(cfg.SceneBackfillMaxPerRun)
	}
	if !images && cfg.Trickplay && cfg.TrickplayBackfill && cfg.TrickplayBackfillMaxPerRun > 0 {
		previews = newTrickplayBackfill(cfg.TrickplayBackfillMaxPerRun)
	}
	maxAttempts := 0
	if cfg.ErrorTombstones {
		maxAttempts = cfg.TombstoneMaxAttempts
	}
	status := startStatusReporter(parent, images, opts.SweepSeconds, maxAttempts, cmp.Or(opts.statusInterval, defaultStatusInterval))
	// Cleanup must have a live context even after the shared deadline or SIGTERM.
	defer func() {
		status.finish()
		advance := parent.Err() == nil && ctx.Err() == context.DeadlineExceeded
		sum.Failed += finalizeScheduledPairs(pairs, cfg.Pairs, images, *nextPair, advance, logger, 10*time.Second-statusFinalTimeout)
		sum.DurationMs = time.Since(startedAt).Milliseconds()
		fields := Fields{
			"processed": sum.Processed, "cached": sum.Cached, "deduped": sum.Deduped,
			"busy": sum.Busy, "errored": sum.Errored, "failed": sum.Failed,
			"durationMs": sum.DurationMs, "pairsProcessed": sum.PairsProcessed, "totalPairs": sum.TotalPairs,
			"scenesBackfilled": sum.ScenesBackfilled, "trickplayBackfilled": sum.TrickplayBackfilled, "interrupted": ctx.Err() != nil,
		}
		if anyExclusion(cfg.Pairs) {
			fields["excluded"] = sum.Excluded
		}
		if cfg.CloudEncode != nil {
			fields["dispatched"], fields["pending"] = sum.Dispatched, sum.Pending
		}
		logger.Info("run complete", fields)
	}()
	start := 0
	if len(pairs) > 0 {
		start = *nextPair % len(pairs)
	}
	remaining := len(pairs)
	for remaining > 0 && ctx.Err() == nil {
		for offset := range pairs {
			if ctx.Err() != nil {
				break
			}
			i := (start + offset) % len(pairs)
			p := &pairs[i]
			if p.done {
				continue
			}
			// Include lock acquisition and listing in the turn: an unavailable
			// tenant must not monopolize every sweep before reaching process.
			*nextPair = (i + 1) % len(pairs)
			if p.next == nil {
				pair := cfg.Pairs[i]
				name := pairName(pair, i)
				p.args = pairArgs{
					pair: pair, name: name, cfg: cfg,
					logger:       logger.WithFields(Fields{"tenant": name, "pairIndex": i}),
					sourceClient: NewS3Client(pair.Source), destClient: NewS3Client(pair.Dest),
					lockTTLSeconds: ComputeLockTTLSeconds(cfg.MaxRuntimeSeconds, cfg.LockTTLMultiplier),
				}
				if scenes != nil {
					p.args.noteCached = scenes.noter(i, pair.Dest)
				} else if previews != nil {
					p.args.noteCached = previews.noter(i, pair.Dest)
				}
				lock, err := AcquireLock(ctx, AcquireOptions{
					Client: p.args.destClient, Bucket: pair.Dest.Bucket, Platform: cfg.Platform,
					MaxRuntimeSeconds: cfg.MaxRuntimeSeconds, LockTTLSeconds: p.args.lockTTLSeconds, Logger: p.args.logger,
				})
				if err != nil || lock == nil {
					if err != nil && ctx.Err() == nil {
						sum.Failed++
						p.args.logger.Error("failed to acquire pair lock", Fields{"error": err.Error()})
					}
					p.done = true
					remaining--
					continue
				}
				p.lock = lock
				work, lost := context.WithCancelCause(parent)
				scanCtx, cancelScan := context.WithDeadline(work, endsAt)
				p.work, p.scan = work, scanCtx
				p.cancel = func() { cancelScan(); lost(nil) }
				lock.KeepAlive(lost)
				status.add(p)
				sum.PairsProcessed++
				// Use the same destination lock as hlskeys. Retain the unwrap
				// set through the final sweep when disabling encryption.
				if !images && len(pair.hls.keys) > 0 {
					maintenance := keyTool{client: p.args.destClient, bucket: pair.Dest.Bucket}
					if err := maintenance.recoverPending(p.scan); err != nil {
						if ctx.Err() == nil {
							sum.Failed++
							p.args.logger.Error("HLS publish recovery failed", Fields{"error": err.Error()})
						}
						stopScheduledPair(p)
						p.done = true
						remaining--
						continue
					}
					if err := maintenance.reap(p.scan); err != nil && ctx.Err() == nil {
						sum.Failed++
						p.args.logger.Error("HLS retirement failed", Fields{"error": err.Error()})
					}
				}

				p.args.logger.Info("starting pair", Fields{"sourceBucket": pair.Source.Bucket, "destBucket": pair.Dest.Bucket})
				resume, err := readSourceCheckpoint(p.scan, p.args, images)
				if err != nil {
					if ctx.Err() == nil {
						sum.Failed++
						p.args.logger.Error("failed to read source progress", Fields{"error": err.Error()})
					}
					stopScheduledPair(p)
					p.done = true
					remaining--
					continue
				}
				// Exclusion markers are listed in full once per pass. A pair
				// whose markers cannot be read is neither processed nor
				// cleaned up: guessing "nothing excluded" would re-encode a
				// withdrawn source, or count it as live and keep its output.
				if pair.Source.ExcludePrefix != "" {
					excluded, err := ListExcludedSources(p.scan, p.args.sourceClient, pair.Source.Bucket, pair.Source.ExcludePrefix)
					if err != nil {
						if ctx.Err() == nil {
							sum.Failed++
							p.args.logger.Error("failed to list source exclusion markers; skipping pair this pass", Fields{"excludePrefix": pair.Source.ExcludePrefix, "error": err.Error()})
						}
						stopScheduledPair(p)
						p.done = true
						remaining--
						continue
					}
					p.args.excluded = excluded
					p.args.logger.Info("source exclusion markers listed", Fields{"excludePrefix": pair.Source.ExcludePrefix, "excluded": len(excluded)})
				}
				// Publish what the cloud encoder finished before looking for
				// new sources. If its jobs cannot be read, this pass must not
				// guess: it would encode the same videos a second time.
				if !images && cfg.CloudEncode != nil {
					cloud, err := openCloudQueue(p.scan, p.args, &sum)
					if err != nil {
						if ctx.Err() == nil {
							sum.Failed++
							p.args.logger.Error("failed to settle cloud encoding jobs; skipping pair this pass", Fields{"error": err.Error()})
						}
						stopScheduledPair(p)
						p.done = true
						remaining--
						continue
					}
					p.args.cloud = cloud
				}
				scan := ScanOptions{Prefix: pair.Source.Prefix, StartAfter: resume}
				if images {
					scan.Filter = IsImageKey
				}
				p.next, p.stop = iter.Pull2(ScanSource(p.scan, p.args.sourceClient, pair.Source.Bucket, scan))
			}
			source, err, ok := p.next()
			if ctx.Err() != nil {
				break
			}
			if !ok || err != nil {
				if err != nil {
					sum.Failed++
					p.args.logger.Error("source scan failed", Fields{"error": err.Error()})
				} else {
					// EOF wraps the next sweep, including keys changed or added
					// behind the cursor. Cleanup still scans the entire source.
					if err := clearSourceCheckpoint(p.scan, p.args, images); err != nil && ctx.Err() == nil {
						sum.Failed++
						p.args.logger.Error("failed to reset source progress", Fields{"error": err.Error()})
					}
				}
				if err == nil && cfg.CleanupDeletedSources {
					cleanup := CleanupOptions{
						SourceClient: p.args.sourceClient, DestClient: p.args.destClient,
						SourceBucket: p.args.pair.Source.Bucket, SourceEndpoint: p.args.pair.Source.Endpoint,
						DestBucket: p.args.pair.Dest.Bucket, SourcePrefix: p.args.pair.Source.Prefix,
						Excluded: p.args.excluded, Logger: p.args.logger, DryRun: cfg.CleanupDryRun,
					}
					var cleanupErr error
					if images {
						_, cleanupErr = RunImageCleanupPass(p.scan, cleanup)
					} else {
						_, cleanupErr = RunCleanupPass(p.scan, cleanup)
					}
					if cleanupErr != nil && ctx.Err() == nil {
						sum.Failed++
						p.args.logger.Error("cleanup pass failed", Fields{"error": cleanupErr.Error()})
					}
				}
				stopScheduledPair(p)
				p.done = true
				remaining--
				continue
			}
			if p.args.excluded[source.Key] {
				// Withdrawn by the app: no download, mapping, tombstone or
				// fingerprint. The cursor still moves past it.
				p.lastAttempted, p.lastCompleted = source.Key, source.Key
				sum.Excluded++
				p.args.logger.Debug("skipping excluded source", Fields{"sourceKey": source.Key})
				continue
			}
			p.lastAttempted = source.Key
			status.begin(p.args, source.Key)
			outcome, err := processWithTimeout(p.work, cfg, p.args, source, process)
			status.end()
			if parent.Err() != nil {
				break
			} // interruption is not a bad source
			if errors.Is(err, errLockLost) {
				// Another worker owns this pair or this content now. The
				// source is retried after the scan wraps, with no tombstone.
				sum.Failed++
				p.args.logger.Error("lock lost while processing; source abandoned", Fields{"sourceKey": source.Key, "error": err.Error()})
				if p.work.Err() != nil {
					stopScheduledPair(p)
					p.done = true
					remaining--
				}
				continue
			}
			p.lastCompleted = source.Key
			if ctx.Err() != nil && err == nil {
				p.args.logger.Info("source finished after the run's budget", Fields{"sourceKey": source.Key, "budgetSeconds": budget})
			}
			if err != nil {
				sum.Failed++
				p.args.logger.Error("source processing failed", Fields{"sourceKey": source.Key, "error": err.Error()})
				// A check of content whose output already plays (outcomeCached)
				// is not an attempt at the source, however long it takes.
				slowCheck := outcome == outcomeCached && errors.Is(err, errEncodeTimeout)
				if cfg.ErrorTombstones && !slowCheck && !errors.Is(err, errCloudUnavailable) {
					writeFailureTombstone(p.work, p.args, source, err)
				}
				continue
			}
			switch outcome {
			case outcomeTranscoded:
				sum.Processed++
			case outcomeDeduped:
				sum.Deduped++
			case outcomeCached:
				sum.Cached++
			case outcomeLeaseBusy:
				sum.Busy++
			case outcomeTombstoned:
				sum.Errored++
			case outcomeDispatched:
				sum.Dispatched++
			case outcomePending:
				sum.Pending++
			}
		}
	}
	// Every sweep has finished and the pair locks are still held: spend any
	// remaining budget on analysis backfill. Both jobs share candidates.
	if scenes != nil && ctx.Err() == nil {
		sum.ScenesBackfilled = scenes.run(ctx, pairs)
	}
	if previews != nil && ctx.Err() == nil {
		if scenes != nil {
			previews.candidates = scenes.candidates
		}
		sum.TrickplayBackfilled = previews.run(ctx, pairs)
	}
	return sum
}

var errEncodeTimeout = errors.New("not finished within ENCODE_TIMEOUT_SECONDS")

// processWithTimeout runs process with the per-source time limit. Reaching the
// limit is a failure of the source: unlike an interruption it counts toward its
// tombstone, so a video this host cannot encode in time is not retried forever.
func processWithTimeout(ctx context.Context, cfg *Config, a pairArgs, source SourceObject, process sourceProcessor) (processOutcome, error) {
	limit := time.Duration(cfg.EncodeTimeoutSeconds * float64(time.Second))
	sctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	outcome, err := process(sctx, a, source)
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, errLockLost) {
		return 0, cause
	}
	if err != nil && ctx.Err() == nil && errors.Is(sctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w (%s): %w", errEncodeTimeout, formatFloat(cfg.EncodeTimeoutSeconds), err)
	}
	return outcome, err
}

// Reserve half the finalization budget for independent release attempts. A
// stalled checkpoint write or earlier release cannot consume another lock's
// entire allowance. The total sequential allowance stays within budget.
func finalizeScheduledPairs(pairs []scheduledPair, configured []BucketPair, images bool, next int, advance bool, logger *Logger, budget time.Duration) int {
	failed := 0
	progressSlice := min(2*time.Second, budget/2/time.Duration(len(pairs)+1))
	for i := range pairs {
		p := &pairs[i]
		stopScheduledPair(p)
		if p.done || p.lock == nil {
			continue
		}
		key := p.lastCompleted
		if advance {
			key = p.lastAttempted
		}
		if key != "" {
			ctx, cancel := context.WithTimeout(context.Background(), progressSlice)
			err := writeSourceCheckpoint(ctx, p.args, images, key)
			cancel()
			if err != nil {
				failed++
				p.args.logger.Error("failed to persist source progress", Fields{"error": err.Error()})
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), progressSlice)
	err := writeTenantCheckpoint(ctx, configured, images, next)
	cancel()
	if err != nil {
		failed++
		logger.Error("failed to persist tenant progress", Fields{"error": err.Error()})
	}
	releaseSlice := min(2*time.Second, budget/2/time.Duration(max(1, len(pairs))))
	for i := range pairs {
		ctx, cancel := context.WithTimeout(context.Background(), releaseSlice)
		closeScheduledPairContext(&pairs[i], ctx)
		cancel()
	}
	return failed
}

// pairName is the pair's label in logs, hlskeys --pair and cloud encoding jobs.
func pairName(pair BucketPair, index int) string {
	return firstNonEmpty(pair.Name, fmt.Sprintf("pair-%d", index))
}

func stopScheduledPair(p *scheduledPair) {
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}

func closeScheduledPairContext(p *scheduledPair, ctx context.Context) {
	stopScheduledPair(p)
	if p.lock != nil {
		p.lock.Release(ctx)
		p.lock = nil
	}
	if p.cancel != nil {
		p.cancel()
	}
}

func releaseAfterRun(lock *LockHandle) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lock.Release(ctx)
}

// anyExclusion reports whether any pair has exclusion markers configured, so
// a deployment without them keeps its existing run summary log unchanged.
func anyExclusion(pairs []BucketPair) bool {
	for _, p := range pairs {
		if p.Source.ExcludePrefix != "" {
			return true
		}
	}
	return false
}
