package core

import (
	"context"
	"os"
	"path/filepath"
)

// sceneBackfill collects mapping-cache hits during a run's sweep and, once
// every pair's sweep has finished, analyses up to max contents whose
// metadata.json has no current scene analysis. New and changed sources are
// therefore never delayed by backfill; it uses only the budget left over.
type sceneBackfill struct {
	max        int
	candidates []sceneBackfillCandidate
	seen       map[string]bool
}

type sceneBackfillCandidate struct {
	pairIndex int
	sourceKey string
	contentID string
}

func newSceneBackfill(max int) *sceneBackfill {
	return &sceneBackfill{max: max, seen: map[string]bool{}}
}

// noter returns the pairArgs.noteCached hook for one pair. Candidates are
// deduplicated per destination (endpoint and bucket) and content ID: two pairs
// may use the same bucket name on different endpoints.
func (b *sceneBackfill) noter(pairIndex int, dest BucketConfig) func(SourceObject, SourceMapping) {
	return func(source SourceObject, m SourceMapping) {
		key := normalizeEndpoint(dest.Endpoint) + "\x00" + dest.Bucket + "\x00" + m.ContentID
		if b.seen[key] {
			return
		}
		b.seen[key] = true
		b.candidates = append(b.candidates, sceneBackfillCandidate{pairIndex: pairIndex, sourceKey: source.Key, contentID: m.ContentID})
	}
}

// run analyses candidates until max have been analysed or attempted, the
// context ends, or none are left. It returns how many were analysed.
func (b *sceneBackfill) run(ctx context.Context, pairs []scheduledPair) int {
	analysed, attempts := 0, 0
	for _, c := range b.candidates {
		if attempts >= b.max || ctx.Err() != nil {
			break
		}
		p := &pairs[c.pairIndex]
		if p.lock == nil {
			continue // this pair never started (lock unavailable); its bucket is not ours this run
		}
		done, attempted, err := backfillSceneAnalysis(ctx, p.args, c)
		if attempted {
			attempts++
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			p.args.logger.Error("scene backfill failed", Fields{"sourceKey": c.sourceKey, "contentId": c.contentID, "error": err.Error()})
			continue
		}
		if done {
			analysed++
		}
	}
	return analysed
}

// backfillSceneAnalysis analyses one previously encoded content if it still
// lacks a current analysis. attempted reports whether it did real work (a
// download and analysis), which is what the per-run limit counts.
func backfillSceneAnalysis(ctx context.Context, a pairArgs, c sceneBackfillCandidate) (done, attempted bool, err error) {
	dest := a.pair.Dest.Bucket
	md, err := ReadMetadata(ctx, a.destClient, dest, c.contentID)
	if err != nil {
		return false, false, err
	}
	// Outputs older than metadata.json are left alone: re-encoding them is
	// REENCODE_BELOW_VERSION's job.
	if md == nil || md.HasCurrentSceneAnalysis() {
		return false, false, nil
	}

	lease, err := AcquireLease(ctx, AcquireOptions{
		Client: a.destClient, Bucket: dest, Platform: a.cfg.Platform,
		MaxRuntimeSeconds: a.cfg.MaxRuntimeSeconds, LockTTLSeconds: a.lockTTLSeconds, Logger: a.logger,
		Purpose: LeasePurposeSceneAnalysis,
	}, c.contentID)
	if err != nil || lease == nil {
		return false, false, err
	}
	defer releaseAfterRun(lease)

	// Re-read under the lease: another worker may have just analysed or
	// re-encoded this content.
	md, err = ReadMetadata(ctx, a.destClient, dest, c.contentID)
	if err != nil || md == nil || md.HasCurrentSceneAnalysis() {
		return false, false, err
	}

	tempDir, err := os.MkdirTemp("", "scene-backfill-")
	if err != nil {
		return false, false, err
	}
	defer os.RemoveAll(tempDir)
	localSource := filepath.Join(tempDir, "source")

	a.logger.Info("scene backfill: downloading", Fields{"sourceKey": c.sourceKey, "contentId": c.contentID})
	dl, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, c.sourceKey, localSource)
	if err != nil {
		return false, true, err
	}
	if got := FormatContentID(SchemeSHA256, dl.SHA256); got != c.contentID {
		// The source was replaced since its mapping was written; the next
		// sweep transcodes the new bytes, with analysis if enabled.
		a.logger.Info("scene backfill: source changed since mapping; skipping", Fields{"sourceKey": c.sourceKey, "mappedContentId": c.contentID, "contentId": got})
		return false, true, nil
	}

	if md.Source.FrameRate == "" {
		if probe, err := ProbeSource(ctx, localSource); err == nil {
			md.Source.FrameRate = probe.FrameRate
		} else if ctx.Err() != nil {
			return false, true, ctx.Err()
		}
	}
	if err := publishSceneAnalysis(ctx, a, c.contentID, localSource, md.Source.DurationSeconds, tempDir, bucketHLSGetter(a, c.contentID), md); err != nil {
		return false, true, err
	}
	return true, true, nil
}
