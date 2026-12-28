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

// Image perceptual-hashing pipeline. It shares all of the transcoder's
// scaffolding — the global dest-bucket lock, the source scanner, the per-source
// mapping cache, error tombstones, and the runtime budget — but the per-object
// work is just "download → PDQ hash → write mapping" instead of a transcode.
// The worker computes hashes only; all duplicate decisioning lives in the app
// that reads these mappings.

const (
	imageMappingPrefix = "image-mappings/"
	imageMappingSuffix = ".json"
)

// ImageMapping points a source image key at its PDQ perceptual hash. This is the
// client contract: the app reads image-mappings/<source-key>.json and uses
// pdqHash for near-duplicate detection. App-neutral by design — no consumer
// names or columns leak into the format.
type ImageMapping struct {
	SourceKey string `json:"sourceKey"`
	// SourceBucket/SourceEndpoint record which pair wrote the mapping so that
	// cleanup never treats another pair's mapping as one of its own orphans.
	SourceBucket       string `json:"sourceBucket"`
	SourceEndpoint     string `json:"sourceEndpoint"`
	SourceEtag         string `json:"sourceEtag"`
	SourceSize         int64  `json:"sourceSize"`
	SourceLastModified string `json:"sourceLastModified"`
	PDQHash            string `json:"pdqHash"`
	Quality            int    `json:"quality"`
	HashedAt           string `json:"hashedAt"`
	HasherVersion      string `json:"hasherVersion"`
	// Border is the solid-border measurement (IMAGE_BORDER_DETECTION); absent
	// when the image was not measured.
	Border *ImageBorder `json:"border,omitempty"`
}

// borderCurrent reports whether a mapping already carries a measurement by
// the current border detector, and, when it found a border, the hash of the
// picture inside it.
func (m *ImageMapping) borderCurrent() bool {
	return m.borderMeasured() && !m.Border.needsPDQ()
}

// borderMeasured reports whether the current border detector has measured
// the mapping's image (its picture may still need hashing).
func (m *ImageMapping) borderMeasured() bool {
	return m != nil && m.Border != nil && m.Border.DetectorVersion >= ImageBorderDetectorVersion
}

// ImageMappingKey is the dest-bucket key for a source key's PDQ mapping.
func ImageMappingKey(sourceKey string) string {
	return imageMappingPrefix + sourceKey + imageMappingSuffix
}

func sourceKeyFromImageMappingKey(key string) (string, bool) {
	if !strings.HasPrefix(key, imageMappingPrefix) || !strings.HasSuffix(key, imageMappingSuffix) {
		return "", false
	}
	return key[len(imageMappingPrefix) : len(key)-len(imageMappingSuffix)], true
}

// ReadImageMapping returns the PDQ mapping for a source key, or nil if none exists.
func ReadImageMapping(ctx context.Context, client *s3.Client, bucket, sourceKey string) (*ImageMapping, error) {
	return getJSONObject[ImageMapping](ctx, client, bucket, ImageMappingKey(sourceKey))
}

// WriteImageMapping writes (overwrites) a source key's PDQ mapping.
func WriteImageMapping(ctx context.Context, client *s3.Client, bucket string, m ImageMapping) error {
	return putJSONObject(ctx, client, bucket, ImageMappingKey(m.SourceKey), m)
}

// IsCachedImageMapping reports whether an existing mapping already covers the
// current source object (ETag + size match) — i.e. nothing to re-hash.
func IsCachedImageMapping(m *ImageMapping, etag string, size int64) bool {
	return m != nil && m.SourceEtag == etag && m.SourceSize == size
}

// RunImagesOnce runs one fair, globally serial sweep of image bucket pairs.
func RunImagesOnce(ctx context.Context, opts OrchestratorOptions) RunSummary {
	next := 0
	return runScheduled(ctx, opts, &next, processImage, true)
}

// RunImageCleanupPass deletes image-mapping objects whose source image no longer
// exists in the source bucket. Only mappings tagged with this pair's source
// bucket and endpoint are candidates, so one pair's cleanup cannot delete
// another pair's mappings when several pairs share a destination bucket.
// Unlike the video cleanup it needs no refcounting:
// each mapping is a row-private hash with no shared output tree to GC.
func RunImageCleanupPass(ctx context.Context, opts CleanupOptions) (CleanupResult, error) {
	opts.Logger.Info("image cleanup: enumerating live source keys", Fields{"sourceBucket": opts.SourceBucket})
	liveSources, err := liveSourceKeys(ctx, opts)
	if err != nil {
		return CleanupResult{}, err
	}

	var res CleanupResult
	var token *string
	for {
		out, err := opts.DestClient.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: aws.String(opts.DestBucket), Prefix: aws.String(imageMappingPrefix), ContinuationToken: token,
		})
		if err != nil {
			return res, err
		}
		for _, o := range out.Contents {
			if o.Key == nil || !strings.HasSuffix(*o.Key, imageMappingSuffix) {
				continue
			}
			sourceKey, ok := sourceKeyFromImageMappingKey(*o.Key)
			if !ok {
				continue
			}
			if opts.SourcePrefix != "" && !strings.HasPrefix(sourceKey, opts.SourcePrefix) {
				continue
			}
			if liveSources[sourceKey] {
				continue
			}
			m, err := ReadImageMapping(ctx, opts.DestClient, opts.DestBucket, sourceKey)
			if err != nil {
				return res, err
			}
			if m == nil {
				continue
			}
			if m.SourceBucket != opts.SourceBucket || m.SourceEndpoint != opts.SourceEndpoint {
				continue
			}
			res.OrphanMappingsFound++
			if opts.DryRun {
				res.OrphanMappingsDeleted++
				continue
			}
			if _, err := opts.DestClient.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String(opts.DestBucket), Key: aws.String(*o.Key),
			}); err != nil {
				return res, err
			}
			res.OrphanMappingsDeleted++
		}
		if out.IsTruncated != nil && *out.IsTruncated && out.NextContinuationToken != nil {
			token = out.NextContinuationToken
		} else {
			break
		}
	}

	opts.Logger.Info("image cleanup pass complete", Fields{
		"orphanMappingsFound": res.OrphanMappingsFound, "orphanMappingsDeleted": res.OrphanMappingsDeleted, "dryRun": opts.DryRun,
	})
	return res, nil
}

func processImage(ctx context.Context, a pairArgs, source SourceObject) (processOutcome, error) {
	dest := a.pair.Dest.Bucket

	// 1. Mapping cache check — already hashed at this exact version.
	existing, err := ReadImageMapping(ctx, a.destClient, dest, source.Key)
	if err != nil {
		return 0, err
	}
	// With IMAGE_BORDER_DETECTION, a hashed image not yet measured by the
	// current border detector, or whose border's picture is not yet hashed,
	// is downloaded again and only measured: its own hash is kept as it is.
	measureOnly := false
	if IsCachedImageMapping(existing, source.ETag, source.Size) {
		if !a.cfg.ImageBorderDetection || existing.borderCurrent() {
			a.logger.Debug("image mapping cache hit", Fields{"sourceKey": source.Key})
			return outcomeCached, nil
		}
		measureOnly = true
	}

	// 2. Tombstone check — skip a deterministically-broken source version.
	if a.cfg.ErrorTombstones && !measureOnly {
		tomb, err := ReadTombstone(ctx, a.destClient, dest, source.Key)
		if err != nil {
			return 0, err
		}
		if tomb.Blocks(source.ETag, source.Size, a.cfg.TombstoneMaxAttempts) {
			a.logger.Info("skipping tombstoned source", Fields{"sourceKey": source.Key, "attempts": tomb.Attempts})
			return outcomeTombstoned, nil
		}
	}

	// No per-image lease: PDQ hashing is cheap and the global pair lock already
	// serializes work. The lease exists for the video path to make raising
	// MAX_CONCURRENCY safe under expensive transcodes; it is not worth a tiny
	// object per image here.

	tempDir, err := os.MkdirTemp("", "imagehasher-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tempDir)
	localSource := filepath.Join(tempDir, "source")

	// 3. Download (the SHA-256 from DownloadAndHash is unused here — exact-bytes
	// dedup is the app's job — but it streams to disk in one pass, which is what
	// the hasher needs).
	a.logger.Info("downloading image", Fields{"sourceKey": source.Key, "sizeBytes": source.Size})
	dl, err := DownloadAndHash(ctx, a.sourceClient, a.pair.Source.Bucket, source.Key, localSource)
	if err != nil {
		if measureOnly {
			// The image is already hashed: a failed border check must not
			// count against it. A later sweep tries again.
			if ctx.Err() != nil {
				return outcomeCached, err
			}
			a.logger.Warn("image border check skipped; download failed", Fields{"sourceKey": source.Key, "error": err.Error()})
			return outcomeCached, nil
		}
		return 0, err
	}

	if measureOnly {
		if dl.ETag != existing.SourceEtag || dl.Bytes != existing.SourceSize {
			// Replaced since it was listed: the next sweep hashes the new
			// bytes, and its border with them.
			a.logger.Info("image changed before its border check; leaving it to the next sweep", Fields{"sourceKey": source.Key})
			return outcomeCached, nil
		}
		m := *existing
		if existing.borderMeasured() {
			// Measured already, before the picture inside a border was
			// hashed: keep the measurement and hash its picture.
			border := *existing.Border
			m.Border = &border
		} else if m.Border, err = measureImageBorder(ctx, a, localSource, tempDir, source.Key); err != nil {
			return outcomeCached, err
		}
		if err := hashBorderPicture(ctx, a, localSource, tempDir, source.Key, m.Border); err != nil {
			return outcomeCached, err
		}
		if err := WriteImageMapping(ctx, a.destClient, dest, m); err != nil {
			return outcomeCached, err
		}
		return outcomeTranscoded, nil
	}

	// 4. PDQ hash.
	result, err := ComputePDQ(ctx, localSource)
	if err != nil {
		return 0, err
	}
	a.logger.Info("hashed image", Fields{"sourceKey": source.Key, "quality": result.Quality})

	// 5. Border (IMAGE_BORDER_DETECTION), and the hash of the picture inside it.
	var border *ImageBorder
	if a.cfg.ImageBorderDetection {
		if border, err = measureImageBorder(ctx, a, localSource, tempDir, source.Key); err != nil {
			return 0, err
		}
		if err := hashBorderPicture(ctx, a, localSource, tempDir, source.Key, border); err != nil {
			return 0, err
		}
	}

	// 6. Write mapping.
	m := ImageMapping{
		SourceKey: source.Key, SourceBucket: a.pair.Source.Bucket, SourceEndpoint: a.pair.Source.Endpoint,
		SourceEtag: source.ETag, SourceSize: source.Size,
		SourceLastModified: source.LastModified.UTC().Format(time.RFC3339Nano),
		PDQHash:            result.Hash,
		Quality:            result.Quality,
		HashedAt:           nowISO(),
		HasherVersion:      Version,
		Border:             border,
	}
	if err := WriteImageMapping(ctx, a.destClient, dest, m); err != nil {
		return 0, err
	}

	clearTombstone(ctx, a, source.Key)
	return outcomeTranscoded, nil
}

// measureImageBorder measures a downloaded image's border. An image that
// cannot be measured gets a measurement carrying the error, so it is not
// downloaded again on every sweep and never fails the source: the border is
// a cosmetic matter. Only cancellation is returned as an error.
func measureImageBorder(ctx context.Context, a pairArgs, localSource, workDir, sourceKey string) (*ImageBorder, error) {
	border, err := DetectImageBorder(ctx, localSource, workDir)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		a.logger.Warn("image border detection failed", Fields{"sourceKey": sourceKey, "error": err.Error()})
		return &ImageBorder{DetectorVersion: ImageBorderDetectorVersion, Error: tail(err.Error(), 300)}, nil
	}
	a.logger.Info("measured image border", Fields{"sourceKey": sourceKey, "crop": border.Crop})
	return border, nil
}

// hashBorderPicture records the PDQ hash of the picture inside a measured
// border, which lets a letterboxed or matted copy match the picture without
// its border. Like the measurement, a picture that cannot be hashed gets the
// error recorded instead, so it is not downloaded again on every sweep and
// never fails the source. Only cancellation is returned as an error.
func hashBorderPicture(ctx context.Context, a pairArgs, localSource, workDir, sourceKey string, border *ImageBorder) error {
	if border == nil || border.Crop == nil {
		return nil
	}
	picture, err := CropImageBorder(ctx, localSource, workDir, border)
	var result PDQResult
	if err == nil {
		defer os.Remove(picture)
		result, err = ComputePDQ(ctx, picture)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logger.Warn("hashing the picture inside an image border failed", Fields{"sourceKey": sourceKey, "error": err.Error()})
		border.PDQHash, border.Quality, border.PDQError = "", nil, tail(err.Error(), 300)
		return nil
	}
	border.PDQHash, border.Quality, border.PDQError = result.Hash, &result.Quality, ""
	a.logger.Info("hashed the picture inside an image border", Fields{"sourceKey": sourceKey, "quality": result.Quality})
	return nil
}
