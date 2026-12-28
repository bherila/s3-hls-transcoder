package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// measureAutoCrop measures a downloaded source's black bars under the pair's
// AUTO_CROP mode (nil when off). known is a measurement of the same bytes
// made by the backfill check; it is reused when it is current. A detection
// failure is logged and the source is encoded without a crop: bars are a
// cosmetic matter and must never keep a video from playing. Only
// cancellation is returned as an error.
func measureAutoCrop(ctx context.Context, a pairArgs, localSource string, probe *ProbeResult, sourceKey string, known *AutoCropResult) (*AutoCropResult, error) {
	mode := a.pair.AutoCrop
	if mode == "" || mode == AutoCropOff {
		return nil, nil
	}
	if known != nil && known.DetectorVersion == AutoCropDetectorVersion &&
		known.FrameWidth == probe.FrameWidth && known.FrameHeight == probe.FrameHeight {
		res := *known
		res.Mode, res.Applied = mode, false
		return &res, nil
	}
	started := time.Now()
	res, err := DetectAutoCrop(ctx, localSource, probe.FrameWidth, probe.FrameHeight, a.cfg.MaxSourceDurationSeconds)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		a.logger.Error("black-bar detection failed; encoding the full frame", Fields{"sourceKey": sourceKey, "error": err.Error()})
		return nil, nil
	}
	res.Mode = mode
	a.logger.Info("measured black bars", Fields{
		"sourceKey": sourceKey, "mode": mode, "samples": res.Samples, "crop": res.Crop,
		"durationMs": time.Since(started).Milliseconds(),
	})
	return res, nil
}

// autoCropBackfillDue reports whether AUTO_CROP_BACKFILL should check a cached
// mapping: its content was encoded or checked under another mode or detector.
func (a pairArgs) autoCropBackfillDue(m SourceMapping) bool {
	mode := a.pair.AutoCrop
	return a.cfg.AutoCropBackfill && mode != "" && mode != AutoCropOff && m.AutoCropCheck != autoCropStamp(mode)
}

// autoCropBackfillNeedsReencode checks already-encoded content for black bars
// (AUTO_CROP_BACKFILL). A current measurement in metadata.json is reused;
// otherwise the source is downloaded once and measured from its keyframes.
// Under AUTO_CROP=on content with bars it was not cropped for is re-encoded
// (the measurement is returned so the encode need not repeat it); everything
// else has the measurement recorded in metadata.json and the mapping stamped,
// so it is not checked again until the mode or detector changes. Content already encoded
// with a crop is never re-encoded to put the bars back.
//
// The content is already playable, so a check that cannot be completed (a
// failed read or measurement, or a source replaced while it was measured) is
// logged and the cached output kept unstamped for a later sweep: it must
// never count as a failure of the source. Only cancellation and failed writes
// are returned as errors.
func autoCropBackfillNeedsReencode(ctx context.Context, a pairArgs, source SourceObject, existing SourceMapping) (bool, *AutoCropResult, error) {
	dest := a.pair.Dest.Bucket
	mode := a.pair.AutoCrop
	stamp := func() error {
		existing.AutoCropCheck = autoCropStamp(mode)
		return WriteMapping(ctx, a.destClient, dest, existing)
	}
	skip := func(reason string, err error) (bool, *AutoCropResult, error) {
		if ctx.Err() != nil {
			return false, nil, ctx.Err()
		}
		fields := Fields{"sourceKey": source.Key, "contentId": existing.ContentID}
		if err != nil {
			fields["error"] = err.Error()
		}
		a.logger.Warn("black-bar check skipped; keeping the cached output: "+reason, fields)
		return false, nil, nil
	}

	md, err := ReadMetadata(ctx, a.destClient, dest, existing.ContentID)
	if err != nil {
		return skip("reading metadata.json failed", err)
	}
	if md == nil {
		a.logger.Warn("content has no metadata.json; not checked for black bars", Fields{"sourceKey": source.Key, "contentId": existing.ContentID})
		return false, nil, stamp()
	}
	if md.AppliedCrop() != nil {
		return false, nil, stamp()
	}

	res := md.AutoCrop
	measure := res == nil || res.DetectorVersion < AutoCropDetectorVersion
	if (measure || mode == AutoCropOn && res.Crop != nil) && exceedsSourceLimit(md.Source.DurationSeconds, a.cfg.MaxSourceDurationSeconds) {
		// Neither measuring nor re-encoding it would be allowed.
		return skip("the source is longer than MAX_SOURCE_DURATION_SECONDS", nil)
	}
	if measure {
		started := time.Now()
		measured, err := measureMappedSource(ctx, a, source.Key)
		if err != nil {
			return skip("measuring the source failed", err)
		}
		// The download names only the key: make sure the bytes measured
		// are still the ones this content was encoded from, so a replacement
		// uploaded meanwhile cannot lend its bars to the old content.
		same, err := sourceUnchanged(ctx, a, source.Key, existing.SourceEtag, existing.SourceSize)
		if err != nil {
			return skip("re-checking the source failed", err)
		}
		if !same {
			return skip("the source changed while it was measured", nil)
		}
		res = measured
		res.Mode = mode
		a.logger.Info("measured black bars of encoded content", Fields{
			"sourceKey": source.Key, "contentId": existing.ContentID, "mode": mode,
			"samples": res.Samples, "crop": res.Crop, "durationMs": time.Since(started).Milliseconds(),
		})
	}

	if mode == AutoCropOn && res.Crop != nil {
		return true, res, nil
	}
	if md.AutoCrop != res {
		md.AutoCrop = res
		if err := WriteMetadata(ctx, a.destClient, dest, *md); err != nil {
			return false, nil, err
		}
	}
	return false, nil, stamp()
}

// measureMappedSource downloads a source object, then probes and measures it.
func measureMappedSource(ctx context.Context, a pairArgs, key string) (*AutoCropResult, error) {
	workDir, err := os.MkdirTemp("", "autocrop-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)
	localSource := filepath.Join(workDir, "source")
	if _, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, key, localSource); err != nil {
		return nil, err
	}
	probe, err := probeLimitedSource(ctx, localSource, a.cfg.MaxSourceDurationSeconds)
	if err != nil {
		return nil, err
	}
	return DetectAutoCrop(ctx, localSource, probe.FrameWidth, probe.FrameHeight, a.cfg.MaxSourceDurationSeconds)
}

// sourceUnchanged reports whether the source object still has the ETag and
// size a mapping recorded (false when it is gone).
func sourceUnchanged(ctx context.Context, a pairArgs, key, etag string, size int64) (bool, error) {
	out, err := a.sourceClient.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(a.pair.Source.Bucket), Key: aws.String(key)})
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return strings.Trim(aws.ToString(out.ETag), `"`) == etag && aws.ToInt64(out.ContentLength) == size, nil
}
