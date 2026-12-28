package core

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// OrchestratorOptions configures a run.
type OrchestratorOptions struct {
	Config *Config
	Logger *Logger
}

// RunSummary is the per-invocation outcome.
type RunSummary struct {
	Processed      int   `json:"processed"`
	Cached         int   `json:"cached"`
	Deduped        int   `json:"deduped"`
	Busy           int   `json:"busy"`
	Errored        int   `json:"errored"` // skipped due to a blocking tombstone
	Failed         int   `json:"failed"`  // failed this run (tombstone written/updated)
	DurationMs     int64 `json:"durationMs"`
	PairsProcessed int   `json:"pairsProcessed"`
	TotalPairs     int   `json:"totalPairs"`
	// ScenesBackfilled counts contents given a scene analysis by SCENE_BACKFILL.
	ScenesBackfilled    int `json:"scenesBackfilled,omitempty"`
	TrickplayBackfilled int `json:"trickplayBackfilled,omitempty"`
	// Excluded counts sources skipped because an exclusion marker names them.
	Excluded int `json:"excluded,omitempty"`
}

type processOutcome int

const (
	outcomeTranscoded processOutcome = iota
	outcomeDeduped
	outcomeCached
	outcomeLeaseBusy
	outcomeTombstoned
)

// RunOnce runs one fair, globally serial sweep of the configured bucket pairs.
// Daemons should use NewTranscoderRunner to retain their next-tenant cursor.
func RunOnce(ctx context.Context, opts OrchestratorOptions) RunSummary {
	next := 0
	return runScheduled(ctx, opts, &next, processSource, false)
}

type pairArgs struct {
	pair           BucketPair
	cfg            *Config
	logger         *Logger
	sourceClient   *s3.Client
	destClient     *s3.Client
	lockTTLSeconds float64
	// noteCached, when set, records a mapping-cache hit as an analysis
	// backfill candidate, processed after the run's sweep (see analysisBackfill).
	noteCached func(SourceObject, SourceMapping)
	// excluded holds the source keys this pass's exclusion markers name
	// (nil when the pair has no exclude prefix).
	excluded map[string]bool
}

func processSource(ctx context.Context, a pairArgs, source SourceObject) (processOutcome, error) {
	dest := a.pair.Dest.Bucket

	// 1. Mapping cache check.
	existing, err := ReadMapping(ctx, a.destClient, dest, source.Key)
	if err != nil {
		return 0, err
	}
	reencode := false
	// blocked reports a source version that failed too often to try again.
	blocked := func() (bool, error) {
		if !a.cfg.ErrorTombstones {
			return false, nil
		}
		tomb, err := ReadTombstone(ctx, a.destClient, dest, source.Key)
		if err != nil || !tomb.Blocks(source.ETag, source.Size, a.cfg.TombstoneMaxAttempts) {
			return false, err
		}
		a.logger.Info("skipping tombstoned source", Fields{"sourceKey": source.Key, "attempts": tomb.Attempts})
		return true, nil
	}
	// knownCrop is a black-bar measurement of the mapped content made by the
	// AUTO_CROP backfill check, reused if these are still the same bytes.
	var knownCrop *AutoCropResult
	if IsCachedMapping(existing, source.ETag, source.Size) {
		legacy := a.cfg.ReencodeBelowVersion != "" && versionBelow(existing.EncoderVersion, a.cfg.ReencodeBelowVersion)
		cropDue := a.autoCropBackfillDue(*existing)
		if legacy || cropDue {
			// Both checks download the source and may lead to a re-encode. One
			// that kept failing is left alone: its existing output still plays.
			if skip, err := blocked(); err != nil {
				return 0, err
			} else if skip {
				a.noteCachedSource(source, *existing)
				return outcomeCached, nil
			}
		}
		switch {
		case legacy:
			stale, err := legacyOutputNeedsReencode(ctx, a, source, *existing)
			if err != nil {
				return 0, err
			}
			if !stale {
				a.noteCachedSource(source, *existing)
				return outcomeCached, nil
			}
			a.logger.Info("re-encoding legacy output", Fields{"sourceKey": source.Key, "contentId": existing.ContentID, "encoderVersion": existing.EncoderVersion})
		case cropDue:
			stale, measured, err := autoCropBackfillNeedsReencode(ctx, a, source, *existing)
			if err != nil {
				// Not an attempt at the source: its output already plays.
				return outcomeCached, err
			}
			if !stale {
				a.noteCachedSource(source, *existing)
				return outcomeCached, nil
			}
			a.logger.Info("re-encoding to remove black bars", Fields{"sourceKey": source.Key, "contentId": existing.ContentID, "crop": measured.Crop})
			knownCrop = measured
		default:
			a.logger.Debug("mapping cache hit", Fields{"sourceKey": source.Key})
			a.noteCachedSource(source, *existing)
			return outcomeCached, nil
		}
		reencode = true
	}

	// 2. Tombstone check — skip a deterministically-broken source version.
	if skip, err := blocked(); err != nil {
		return 0, err
	} else if skip {
		return outcomeTombstoned, nil
	}

	tempDir, err := os.MkdirTemp("", "transcoder-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tempDir)
	localSource := filepath.Join(tempDir, "source")

	// 3. Download + hash.
	a.logger.Info("downloading", Fields{"sourceKey": source.Key, "sizeBytes": source.Size})
	dl, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, source.Key, localSource)
	if err != nil {
		return 0, err
	}
	if dl.Bytes != source.Size {
		a.logger.Warn("downloaded size differs from listing", Fields{"sourceKey": source.Key, "listed": source.Size, "downloaded": dl.Bytes})
	}
	contentID := FormatContentID(SchemeSHA256, dl.SHA256)
	if reencode && !reencodeStillApplies(*existing, contentID) {
		// The source was replaced after the legacy check: the migration
		// decision was about other bytes, so process these normally
		// (including byte-hash dedup) instead of re-encoding over a tree.
		a.logger.Info("source changed since legacy check; processing normally", Fields{
			"sourceKey": source.Key, "mappedContentId": existing.ContentID, "contentId": contentID,
		})
		reencode = false
		knownCrop = nil
	}

	// 4. Byte-hash dedup.
	exists, err := TranscodedOutputExists(ctx, a.destClient, dest, contentID)
	if err != nil {
		return 0, err
	}
	if exists && !reencode {
		a.logger.Info("byte-hash dedup hit", Fields{"sourceKey": source.Key, "contentId": contentID})
		// The content was encoded under whatever mode applied then, so the
		// mapping carries no AUTO_CROP stamp: the backfill checks it.
		if err := writeMappingWithRefs(ctx, a, buildMapping(source, a.pair, contentID, ""), existing, true); err != nil {
			return 0, err
		}
		clearTombstone(ctx, a, source.Key)
		return outcomeDeduped, nil
	}

	// 5. Per-video lease.
	lease, err := AcquireLease(ctx, AcquireOptions{
		Client: a.destClient, Bucket: dest, Platform: a.cfg.Platform,
		MaxRuntimeSeconds: a.cfg.MaxRuntimeSeconds, LockTTLSeconds: a.lockTTLSeconds, Logger: a.logger,
		Purpose: LeasePurposeTranscode,
	}, contentID)
	if err != nil {
		return 0, err
	}
	if lease == nil {
		a.logger.Info("per-video lease busy; skipping", Fields{"sourceKey": source.Key, "contentId": contentID})
		return outcomeLeaseBusy, nil
	}
	defer releaseAfterRun(lease)

	// 6. Probe, refusing a source longer than MAX_SOURCE_DURATION_SECONDS.
	maxSeconds := a.cfg.MaxSourceDurationSeconds
	probe, err := probeLimitedSource(ctx, localSource, maxSeconds)
	if err != nil {
		return 0, err
	}
	a.logger.Info("probed source", Fields{"sourceKey": source.Key, "width": probe.Width, "height": probe.Height, "rotation": probe.Rotation, "hasAudio": probe.HasAudio, "colorTransfer": probe.ColorTransfer})
	toneMap := ""
	if probe.ToneMappable() {
		toneMap = probe.ColorTransfer
		a.logger.Info("tone-mapping HDR source to SDR", Fields{"sourceKey": source.Key, "colorTransfer": probe.ColorTransfer, "dolbyVisionProfile": probe.DolbyVisionProfile})
	} else if probe.IsHDR() {
		a.logger.Info("HDR source cannot be tone-mapped; encoding as before", Fields{"sourceKey": source.Key, "colorTransfer": probe.ColorTransfer, "dolbyVisionProfile": probe.DolbyVisionProfile})
	}

	// 7. Black bars (AUTO_CROP), then the effective ladder. A crop keeps the
	// rungs chosen for the full frame and only drops the bars from each.
	autoCrop, err := measureAutoCrop(ctx, a, localSource, probe, source.Key, knownCrop)
	if err != nil {
		return 0, err
	}
	ladder := computeEffectiveLadder(a.cfg.Ladder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)
	var crop *CropBox
	if autoCrop != nil && a.pair.AutoCrop == AutoCropOn && autoCrop.Crop != nil {
		crop = autoCrop.Crop
		autoCrop.Applied = true
		cropW, cropH := croppedDisplaySize(*crop, probe.FrameWidth, probe.FrameHeight, probe.Width, probe.Height)
		ladder = croppedLadder(ladder, probe.Width, probe.Height, cropW, cropH)
		a.logger.Info("removing black bars", Fields{"sourceKey": source.Key, "crop": crop, "frameWidth": probe.FrameWidth, "frameHeight": probe.FrameHeight})
	}

	// 8. Fingerprint.
	fp, err := FingerprintVideo(ctx, localSource, 2, maxSeconds)
	if err != nil {
		return 0, err
	}

	// 9. Perceptual matches (advisory only). Fingerprints do not prove that this
	// source is authorized to affect the matched content, so matches are logged
	// and recorded in metadata.json for an ownership-aware consumer, but never
	// used to reuse, repoint, or delete existing output.
	matches, err := FindPerceptualMatches(ctx, a.destClient, dest, contentID, fp, a.cfg.PerceptualThreshold)
	if err != nil {
		return 0, err
	}
	if len(matches) > 0 {
		match := matches[0]
		a.logger.Info("perceptual match", Fields{
			"sourceKey": source.Key, "matchedContentId": match.ContentID, "similarity": match.Similarity,
			"stored":                Fields{"width": match.Entry.Width, "height": match.Entry.Height, "videoBitrateKbps": match.Entry.VideoBitrateKbps},
			"incoming":              Fields{"width": probe.Width, "height": probe.Height, "bitrateKbps": probe.BitrateKbps},
			"incomingHigherQuality": isHigherQuality(probe, match.Entry),
			"matchCount":            len(matches),
			"actedUpon":             false,
			"reason":                "perceptual matches are advisory unless source ownership can be proven",
			"dryRun":                a.cfg.PerceptualDryRun,
		})
	}

	// 10. Transcode.
	outputDir := filepath.Join(tempDir, "hls")
	a.logger.Info("transcoding", Fields{"sourceKey": source.Key, "rungs": rungNames(ladder)})
	if err := TranscodeToHLS(ctx, TranscodeOptions{Input: localSource, OutputDir: outputDir, Ladder: ladder, HasAudio: probe.HasAudio, Crop: crop, ToneMapTransfer: toneMap, ConvertToYUV420: probe.NeedsYUV420(), MaxDurationSeconds: maxSeconds, MaxFrameRate: probe.MaxFrameRate}); err != nil {
		return 0, err
	}
	if err := checkEncodedLength(outputDir, ladder[0].Name, probe.LongestSeconds, maxSeconds); err != nil {
		return 0, err
	}

	// Render optional previews from the final clear rendition. Only move
	// complete tracks into the upload tree. Preview errors must never
	// tombstone an otherwise playable source.
	var track *TrickplayTrack
	if a.cfg.Trickplay {
		out := filepath.Join(tempDir, "previews")
		track, err = renderTrickplay(ctx, localHLSGetter(outputDir), out, a.cfg.TrickplayIntervalSeconds, maxSeconds)
		if err == nil {
			err = os.Rename(out, filepath.Join(outputDir, "trickplay"))
		}
		if err != nil {
			track = nil
			a.logger.Error("trickplay failed; publishing without previews", Fields{"contentId": contentID, "error": err.Error()})
		}
	}

	// 11. Upload HLS tree.
	encryption, err := a.pair.hls.prepareOutput(ctx, contentID, outputDir)
	if err != nil {
		return 0, err
	}
	maintenance := keyTool{client: a.destClient, bucket: dest}
	md := OutputMetadata{
		Trickplay: track, Encryption: encryption, ContentID: contentID,
		EncoderVersion: Version, EncodedAt: nowISO(), Source: sourceMetadata(probe),
		Ladder: ladder, PerceptualMatches: MetadataMatches(matches), AutoCrop: autoCrop, ToneMapped: toneMap != "",
	}
	var publish *publishIntent
	if a.pair.hls.enabled {
		publish, err = maintenance.stageEncode(ctx, outputDir, &md, exists)
		if err != nil {
			return 0, err
		}
	}
	if _, err := UploadDirectory(ctx, a.destClient, dest, ByIDPrefix(contentID), outputDir, 8); err != nil {
		return 0, err
	}

	// 12. Fingerprint blob + index.
	if err := UploadFingerprint(ctx, a.destClient, dest, contentID, SerializeFingerprint(fp)); err != nil {
		return 0, err
	}
	entry := FingerprintIndexEntry{ContentID: contentID, IntervalSeconds: fp.IntervalSeconds, HashCount: len(fp.Hashes), Width: probe.Width, Height: probe.Height, EncodedAt: nowISO(), VideoBitrateKbps: probe.BitrateKbps}
	if err := UpsertIndexEntry(ctx, a.destClient, dest, entry); err != nil {
		return 0, err
	}

	// 13. Metadata + mapping.
	if publish != nil {
		if err = maintenance.finishPublish(ctx, contentID, publish); err != nil {
			return 0, err
		}
	} else if err := WriteMetadata(ctx, a.destClient, dest, md); err != nil {
		return 0, err
	}
	// A re-encode overwrites content other keys may already reference, so the
	// reverse index must be seeded from them rather than started fresh.
	stamp := ""
	if autoCrop != nil {
		stamp = autoCropStamp(a.pair.AutoCrop)
	}
	if err := writeMappingWithRefs(ctx, a, buildMapping(source, a.pair, contentID, stamp), existing, reencode); err != nil {
		return 0, err
	}
	a.logger.Info("transcode complete", Fields{"sourceKey": source.Key, "contentId": contentID})
	clearTombstone(ctx, a, source.Key)

	// 14. Scene analysis, optional. The video is already playable; a failure
	// here leaves it without suggestions (a later backfill can add them) and
	// never fails the source.
	if a.cfg.SceneAnalysis {
		if err := publishSceneAnalysis(ctx, a, contentID, localSource, probe.DurationSeconds, tempDir, a.pair.hls.reader(contentID, localHLSGetter(outputDir)), &md); err != nil && ctx.Err() == nil {
			a.logger.Error("scene analysis failed; output published without it", Fields{"sourceKey": source.Key, "contentId": contentID, "error": err.Error()})
		}
	}
	return outcomeTranscoded, nil
}

// localHLSGetter reads a tree that has not been uploaded yet.
func localHLSGetter(dir string) hlsObjectGetter {
	return func(_ context.Context, rel string) ([]byte, error) {
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			return nil, nil
		}
		return body, err
	}
}

// bucketHLSGetter reads a published content's tree from the destination bucket.
func bucketHLSGetter(a pairArgs, contentID string) hlsObjectGetter {
	return a.pair.hls.reader(contentID, func(ctx context.Context, rel string) ([]byte, error) {
		return getObjectBytes(ctx, a.destClient, a.pair.Dest.Bucket, ByIDPrefix(contentID)+rel)
	})
}

func (a pairArgs) noteCachedSource(source SourceObject, m SourceMapping) {
	if a.noteCached != nil && m.ContentID != "" {
		a.noteCached(source, m)
	}
}

// publishSceneAnalysis analyses a local source and publishes its thumbnails,
// then scenes.json, then metadata.json with the pointer, in that order. hls
// reads the published tree, to put times on the playback timeline.
func publishSceneAnalysis(ctx context.Context, a pairArgs, contentID, localSource string, durationSeconds float64, workDir string, hls hlsObjectGetter, md *OutputMetadata) error {
	dest := a.pair.Dest.Bucket
	actx, cancel := context.WithTimeout(ctx, sceneAnalysisTimeout(durationSeconds))
	defer cancel()
	outDir := filepath.Join(workDir, "scene-analysis")
	started := time.Now()
	lead, err := HLSPlaybackLead(actx, hls, filepath.Join(workDir, "scene-lead"))
	if err != nil {
		return err
	}
	analysis, err := AnalyzeScenes(actx, SceneOptions{
		Input: localSource, ContentID: contentID, DurationSeconds: durationSeconds, MaxDurationSeconds: a.cfg.MaxSourceDurationSeconds,
		Threshold: a.cfg.SceneThreshold, ThumbnailThreshold: a.cfg.SceneThumbnailThreshold,
		PlaybackLeadSeconds: lead, OutputDir: outDir, Crop: md.AppliedCrop(), ToneMap: md.SceneToneMap(),
	})
	if err != nil {
		return err
	}
	prefix := ByIDPrefix(contentID)
	if _, err := UploadDirectory(ctx, a.destClient, dest, prefix+SceneThumbnailDir+"/", filepath.Join(outDir, SceneThumbnailDir), 8); err != nil {
		return err
	}
	if err := putJSONObject(ctx, a.destClient, dest, prefix+SceneAnalysisKey, analysis); err != nil {
		return err
	}
	md.Analysis = &OutputAnalysis{Scenes: &SceneAnalysisRef{Key: SceneAnalysisKey, DetectorVersion: SceneDetectorVersion}}
	if err := WriteMetadata(ctx, a.destClient, dest, *md); err != nil {
		return err
	}
	a.logger.Info("scene analysis published", Fields{
		"contentId": contentID, "cuts": len(analysis.Cuts), "blackSegments": len(analysis.BlackSegments),
		"truncated": analysis.Truncated, "durationMs": time.Since(started).Milliseconds(),
	})
	return nil
}

// legacyOutputNeedsReencode decides whether a mapping written by an encoder
// older than REENCODE_BELOW_VERSION must be re-encoded (legacyOutputStale).
// Deciding costs one download of the source: ffprobe only ever reads local
// files. Content that another key already re-encoded, or whose old output is
// still right, has its mapping restamped so it is never checked again. Content
// known to be longer than MAX_SOURCE_DURATION_SECONDS could not be re-encoded,
// so its output is kept and nothing is downloaded.
func legacyOutputNeedsReencode(ctx context.Context, a pairArgs, source SourceObject, existing SourceMapping) (bool, error) {
	dest := a.pair.Dest.Bucket
	md, err := ReadMetadata(ctx, a.destClient, dest, existing.ContentID)
	if err != nil {
		return false, err
	}
	if md != nil && !versionBelow(md.EncoderVersion, a.cfg.ReencodeBelowVersion) {
		return false, restampMapping(ctx, a, existing, md.EncoderVersion)
	}

	if md != nil && exceedsSourceLimit(md.Source.DurationSeconds, a.cfg.MaxSourceDurationSeconds) {
		a.logger.Info("legacy output kept: its source is longer than MAX_SOURCE_DURATION_SECONDS", Fields{"sourceKey": source.Key, "contentId": existing.ContentID})
		return false, nil
	}

	workDir, err := os.MkdirTemp("", "legacy-check-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(workDir)
	localSource := filepath.Join(workDir, "source")
	if _, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, source.Key, localSource); err != nil {
		return false, err
	}
	probe, err := ProbeSource(ctx, localSource)
	if err != nil {
		return false, err
	}
	if legacyOutputStale(md, probe) {
		return true, nil
	}

	a.logger.Info("legacy output is already correct; restamping", Fields{
		"sourceKey": source.Key, "contentId": existing.ContentID, "width": probe.Width, "height": probe.Height,
	})
	md.EncoderVersion = Version
	if err := WriteMetadata(ctx, a.destClient, dest, *md); err != nil {
		return false, err
	}
	return false, restampMapping(ctx, a, existing, Version)
}

// legacyOutputStale reports whether an older encoder's output differs from
// what this one would publish:
//   - before 0.2.0, every source was fitted into the ladder's landscape boxes,
//     so sources of another display aspect (portrait, square, 4:3, rotated
//     phone video) or with non-square pixels came out letterboxed;
//   - before 0.3.0, HDR sources were encoded without tone mapping and play
//     back flat and grey. This is judged from the stored output rather than
//     its version, so an SDR library is never re-encoded for it, and a
//     restamp can never hide an HDR output that still needs it.
func legacyOutputStale(md *OutputMetadata, probe *ProbeResult) bool {
	if md == nil {
		return true
	}
	if versionBelow(md.EncoderVersion, "0.2.0") && legacyLayoutWrong(probe, md.Ladder) {
		return true
	}
	return probe.ToneMappable() && !md.ToneMapped
}

// sourceMetadata is metadata.json's description of a probed source.
func sourceMetadata(p *ProbeResult) MetadataSource {
	return MetadataSource{
		Width: p.Width, Height: p.Height, DurationSeconds: p.DurationSeconds,
		BitrateKbps: p.BitrateKbps, FrameRate: p.FrameRate,
		ColorTransfer: p.ColorTransfer, ColorPrimaries: p.ColorPrimaries,
		HDR: p.IsHDR(), DolbyVisionProfile: p.DolbyVisionProfile,
	}
}

func restampMapping(ctx context.Context, a pairArgs, m SourceMapping, version string) error {
	m.EncoderVersion = version
	return WriteMapping(ctx, a.destClient, a.pair.Dest.Bucket, m)
}

func writeFailureTombstone(ctx context.Context, a pairArgs, source SourceObject, cause error) {
	attempts := 1
	if prev, err := ReadTombstone(ctx, a.destClient, a.pair.Dest.Bucket, source.Key); err == nil && prev.sameAttempt(source.ETag, source.Size) {
		attempts = prev.Attempts + 1
	}
	t := ErrorTombstone{
		SourceKey: source.Key, SourceEtag: source.ETag, SourceSize: source.Size,
		SourceLastModified: source.LastModified.UTC().Format(time.RFC3339Nano),
		Error:              cause.Error(), FailedAt: nowISO(), Attempts: attempts, EncoderVersion: Version,
	}
	if err := WriteTombstone(ctx, a.destClient, a.pair.Dest.Bucket, t); err != nil {
		a.logger.Warn("failed to write error tombstone", Fields{"sourceKey": source.Key, "error": err.Error()})
	}
}

func clearTombstone(ctx context.Context, a pairArgs, sourceKey string) {
	if !a.cfg.ErrorTombstones {
		return
	}
	if err := DeleteTombstone(ctx, a.destClient, a.pair.Dest.Bucket, sourceKey); err != nil {
		a.logger.Warn("failed to clear error tombstone", Fields{"sourceKey": sourceKey, "error": err.Error()})
	}
}

// writeMappingWithRefs writes a mapping and keeps the reverse index in step.
// The new reference is added before the mapping is written and a superseded one
// dropped after, so the index only ever over-reports: a failure in between can
// leave a stale entry (cleanup prunes it) but never lose a live one, which
// would let cleanup GC content a mapping still points at.
// contentPreexisting says whether the content was already in the bucket before
// this write (a dedup hit), which is what decides whether a missing reverse
// index has to be seeded from a scan — see AddRef.
func writeMappingWithRefs(ctx context.Context, a pairArgs, m SourceMapping, previous *SourceMapping, contentPreexisting bool) error {
	dest := a.pair.Dest.Bucket
	if err := AddRef(ctx, a.destClient, dest, m.ContentID, m.SourceKey, contentPreexisting); err != nil {
		return err
	}
	if err := WriteMapping(ctx, a.destClient, dest, m); err != nil {
		return err
	}
	if previous != nil && previous.ContentID != "" && previous.ContentID != m.ContentID {
		// The source bytes changed: this key no longer references the old
		// content. Best-effort — the mapping is already written, so a failure
		// here must not fail the source; the stale entry is pruned by cleanup.
		if err := RemoveRef(ctx, a.destClient, dest, previous.ContentID, m.SourceKey); err != nil {
			a.logger.Warn("failed to drop superseded reverse-index entry", Fields{
				"sourceKey": m.SourceKey, "contentId": previous.ContentID, "error": err.Error(),
			})
		}
	}
	return nil
}

func buildMapping(source SourceObject, pair BucketPair, contentID, autoCropCheck string) SourceMapping {
	return SourceMapping{
		SourceKey: source.Key, SourceBucket: pair.Source.Bucket, SourceEndpoint: pair.Source.Endpoint,
		SourceEtag: source.ETag, SourceSize: source.Size,
		SourceLastModified: source.LastModified.UTC().Format(time.RFC3339Nano),
		ContentID:          contentID, HLSRoot: MasterPlaylistKey(contentID),
		EncodedAt: nowISO(), EncoderVersion: Version, AutoCropCheck: autoCropCheck,
	}
}

func isHigherQuality(probe *ProbeResult, stored FingerprintIndexEntry) bool {
	in := probe.Width * probe.Height
	st := stored.Width * stored.Height
	if in != st {
		return in > st
	}
	if probe.BitrateKbps != nil && stored.VideoBitrateKbps != nil {
		return *probe.BitrateKbps > *stored.VideoBitrateKbps
	}
	return false
}

func rungNames(ladder []LadderRung) []string {
	names := make([]string, len(ladder))
	for i, r := range ladder {
		names[i] = r.Name
	}
	return names
}

func nowISO() string { return time.Now().UTC().Format(time.RFC3339Nano) }
