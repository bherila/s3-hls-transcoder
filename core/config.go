package core

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Platform selects platform-specific defaults (currently only the runtime ceiling).
type Platform string

const (
	PlatformAWSLambda           Platform = "aws-lambda"
	PlatformCloudflareContainer Platform = "cloudflare-container"
	PlatformLocal               Platform = "local"
)

// BucketConfig is a fully-resolved S3 bucket target.
type BucketConfig struct {
	Bucket          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	Region          string
	Prefix          string
	// ExcludePrefix (source buckets only) is the normalized prefix under which
	// an app writes exclusion markers (see exclude.go). Empty disables them.
	ExcludePrefix string
}

// BucketPair is one source→dest transcoding job.
type BucketPair struct {
	hls hlsKeys
	// Name is an optional operator label, never part of object paths.
	Name   string
	Source BucketConfig
	Dest   BucketConfig
	// AutoCrop is this pair's black-bar mode: its own `autoCrop` setting, else
	// AUTO_CROP. Destinations are unique per run, so a content's output never
	// depends on which pair encoded it.
	AutoCrop AutoCropMode
}

// LadderRung is one ABR rung.
type LadderRung struct {
	Name             string `json:"name"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	VideoBitrateKbps int    `json:"videoBitrateKbps"`
	AudioBitrateKbps int    `json:"audioBitrateKbps"`
}

// Config is the fully-resolved runtime configuration.
type Config struct {
	Pairs             []BucketPair
	Ladder            []LadderRung
	MaxRuntimeSeconds float64
	LockTTLMultiplier float64
	BudgetMultiplier  float64
	// EncodeTimeoutSeconds bounds the work on one source, which may outlast the
	// run's budget. A source that reaches it has failed.
	EncodeTimeoutSeconds  float64
	PerceptualThreshold   float64
	PerceptualDryRun      bool
	CleanupDeletedSources bool
	CleanupDryRun         bool
	ErrorTombstones       bool
	TombstoneMaxAttempts  int
	// MaxSourceDurationSeconds is the longest source encoded or analysed; 0
	// removes the limit. A longer one fails before any expensive work.
	MaxSourceDurationSeconds int
	MaxConcurrency           int // reserved: Go source jobs remain globally serial
	// ReencodeBelowVersion, when set, re-checks outputs whose mapping was
	// written by an older encoder and re-encodes those the old encoder laid
	// out wrongly (see legacyOutputNeedsReencode). Empty disables it.
	ReencodeBelowVersion string
	// SceneAnalysis analyses scenes for new encodes; SceneBackfill also
	// analyses previously encoded content, at most SceneBackfillMaxPerRun
	// contents per run. See docs/INTEGRATION.md §7.
	SceneAnalysis bool
	// ImageBorderDetection makes the imagehasher measure solid borders and
	// record them in image mappings, measuring already-hashed images too.
	ImageBorderDetection    bool
	SceneThreshold          float64
	SceneThumbnailThreshold float64
	SceneBackfill           bool
	SceneBackfillMaxPerRun  int
	// Trickplay enables a WebVTT seek preview track generated from the lowest rendition.
	Trickplay                  bool
	TrickplayIntervalSeconds   int
	TrickplayBackfill          bool
	TrickplayBackfillMaxPerRun int
	// AutoCrop is the default black-bar mode (AUTO_CROP); each pair carries
	// the resolved mode. AutoCropBackfill re-checks content encoded or checked
	// under another mode (see autoCropBackfillNeedsReencode).
	AutoCrop         AutoCropMode
	AutoCropBackfill bool
	LogLevel         LogLevel
	Platform         Platform
	// CloudEncode, when set, sends new sources to a cloud encoder instead of
	// encoding them on this host (see cloudjob.go).
	CloudEncode *CloudEncodeConfig
	// Warnings are non-fatal configuration findings, logged by the
	// entrypoint once its logger exists.
	Warnings []string
}

// DefaultLadder is the v1 H.264/AAC ABR ladder.
var DefaultLadder = []LadderRung{
	{"360p", 640, 360, 800, 96},
	{"480p", 854, 480, 1400, 128},
	{"720p", 1280, 720, 2800, 128},
	{"1080p", 1920, 1080, 5000, 192},
}

var platformDefaultMaxRuntime = map[Platform]float64{
	PlatformAWSLambda:           900,
	PlatformCloudflareContainer: 3600,
	PlatformLocal:               3600,
}

// LoadConfig builds a Config from the environment for the given platform.
func LoadConfig(platform Platform) (*Config, error) {
	return loadConfig(platform, false)
}

func loadConfig(platform Platform, destinationOnly bool) (*Config, error) {
	pairs, err := loadPairs(destinationOnly)
	if err != nil {
		return nil, err
	}
	if err := validateNoOverlaps(pairs); err != nil {
		return nil, err
	}
	warnings, err := validateExcludePrefixes(pairs)
	if err != nil {
		return nil, err
	}
	autoCrop, err := ParseAutoCropMode(os.Getenv("AUTO_CROP"))
	if err != nil {
		return nil, fmt.Errorf("AUTO_CROP %w", err)
	}
	for i := range pairs {
		if pairs[i].AutoCrop == "" {
			pairs[i].AutoCrop = autoCrop
		}
	}
	ladder, err := parseLadder(os.Getenv("HLS_LADDER"))
	if err != nil {
		return nil, err
	}
	logLevel, err := parseLogLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return nil, err
	}
	maxRuntime, err := parseNumber("MAX_RUNTIME_SECONDS", platformDefaultMaxRuntime[platform])
	if err != nil {
		return nil, err
	}
	lockTTLMul, err := parseNumber("LOCK_TTL_MULTIPLIER", 1.5)
	if err != nil {
		return nil, err
	}
	budgetMul, err := parseNumber("BUDGET_MULTIPLIER", 0.75)
	if err != nil {
		return nil, err
	}
	encodeTimeout, err := parseNumber("ENCODE_TIMEOUT_SECONDS", 6*3600)
	if err != nil {
		return nil, err
	}
	for name, v := range map[string]float64{
		"MAX_RUNTIME_SECONDS": maxRuntime, "LOCK_TTL_MULTIPLIER": lockTTLMul,
		"BUDGET_MULTIPLIER": budgetMul, "ENCODE_TIMEOUT_SECONDS": encodeTimeout,
	} {
		if v <= 0 {
			return nil, fmt.Errorf("%s must be greater than 0, got %s", name, formatFloat(v))
		}
	}
	threshold, err := parseNumber("PERCEPTUAL_THRESHOLD", 0.95)
	if err != nil {
		return nil, err
	}
	maxConc, err := parseNumber("MAX_CONCURRENCY", 1)
	if err != nil {
		return nil, err
	}
	tombstoneAttempts, err := parseNumber("TOMBSTONE_MAX_ATTEMPTS", 3)
	if err != nil {
		return nil, err
	}

	maxSourceDuration, err := parseNumber("MAX_SOURCE_DURATION_SECONDS", 6*3600)
	if err != nil || !(maxSourceDuration >= 0 && maxSourceDuration <= math.MaxInt32 && maxSourceDuration == math.Trunc(maxSourceDuration)) {
		return nil, fmt.Errorf("MAX_SOURCE_DURATION_SECONDS must be a whole number of seconds, or 0 for no limit")
	}

	sceneThreshold, err := parseNumber("SCENE_THRESHOLD", 8)
	if err != nil {
		return nil, err
	}
	sceneThumbnailThreshold, err := parseNumber("SCENE_THUMBNAIL_THRESHOLD", 12)
	if err != nil {
		return nil, err
	}
	for name, v := range map[string]float64{"SCENE_THRESHOLD": sceneThreshold, "SCENE_THUMBNAIL_THRESHOLD": sceneThumbnailThreshold} {
		if v <= 0 || v > 100 {
			return nil, fmt.Errorf("%s must be between 0 (exclusive) and 100, got %s", name, formatFloat(v))
		}
	}
	sceneBackfillMax, err := parseNumber("SCENE_BACKFILL_MAX_PER_RUN", 5)
	if err != nil {
		return nil, err
	}
	if sceneBackfillMax < 0 || sceneBackfillMax != math.Trunc(sceneBackfillMax) {
		return nil, fmt.Errorf("SCENE_BACKFILL_MAX_PER_RUN must be a whole number ≥ 0, got %s", formatFloat(sceneBackfillMax))
	}

	trickplayInterval, err := parseNumber("TRICKPLAY_INTERVAL_SECONDS", 2)
	if err != nil || !(trickplayInterval >= 1 && trickplayInterval <= 86400 && trickplayInterval == math.Trunc(trickplayInterval)) {
		return nil, fmt.Errorf("TRICKPLAY_INTERVAL_SECONDS must be a whole number from 1 to 86400")
	}
	trickplayMax, err := parseNumber("TRICKPLAY_BACKFILL_MAX_PER_RUN", 5)
	if err != nil || !(trickplayMax >= 0 && trickplayMax <= math.MaxInt32 && trickplayMax == math.Trunc(trickplayMax)) {
		return nil, fmt.Errorf("TRICKPLAY_BACKFILL_MAX_PER_RUN must be a nonnegative 32-bit integer")
	}

	reencodeBelow := strings.TrimSpace(os.Getenv("REENCODE_BELOW_VERSION"))
	if reencodeBelow != "" {
		if _, ok := parseVersion(reencodeBelow); !ok {
			return nil, fmt.Errorf("REENCODE_BELOW_VERSION %q is not a dotted version like 0.2.0", reencodeBelow)
		}
		// Outputs are stamped with this binary's Version; a threshold above it
		// would mark every output stale again on every sweep.
		if versionBelow(Version, reencodeBelow) {
			return nil, fmt.Errorf("REENCODE_BELOW_VERSION %s is newer than this encoder (%s)", reencodeBelow, Version)
		}
	}

	cloudEncode, err := loadCloudEncode()
	if err != nil {
		return nil, err
	}
	if cloudEncode != nil && cloudEncode.NoFallback {
		for _, name := range []string{"AUTO_CROP_BACKFILL", "SCENE_BACKFILL", "TRICKPLAY_BACKFILL"} {
			if os.Getenv(name) == "true" {
				return nil, fmt.Errorf("%s encodes on the host, which CLOUD_ENCODE_FALLBACK=none rules out", name)
			}
		}
		if reencodeBelow != "" {
			return nil, fmt.Errorf("REENCODE_BELOW_VERSION encodes on the host, which CLOUD_ENCODE_FALLBACK=none rules out")
		}
	}

	return &Config{
		CloudEncode:             cloudEncode,
		Pairs:                   pairs,
		Ladder:                  ladder,
		MaxRuntimeSeconds:       maxRuntime,
		LockTTLMultiplier:       lockTTLMul,
		BudgetMultiplier:        budgetMul,
		EncodeTimeoutSeconds:    encodeTimeout,
		PerceptualThreshold:     threshold,
		PerceptualDryRun:        os.Getenv("PERCEPTUAL_DRY_RUN") == "true",
		CleanupDeletedSources:   os.Getenv("CLEANUP_DELETED_SOURCES") == "true",
		CleanupDryRun:           os.Getenv("CLEANUP_DRY_RUN") == "true",
		ErrorTombstones:         os.Getenv("ERROR_TOMBSTONES") != "false",
		TombstoneMaxAttempts:    int(tombstoneAttempts),
		MaxConcurrency:          int(maxConc),
		ReencodeBelowVersion:    reencodeBelow,
		SceneAnalysis:           os.Getenv("SCENE_ANALYSIS") == "true",
		ImageBorderDetection:    os.Getenv("IMAGE_BORDER_DETECTION") != "false",
		SceneThreshold:          sceneThreshold,
		SceneThumbnailThreshold: sceneThumbnailThreshold,
		SceneBackfill:           os.Getenv("SCENE_BACKFILL") == "true",
		SceneBackfillMaxPerRun:  int(sceneBackfillMax),
		AutoCrop:                autoCrop,
		AutoCropBackfill:        os.Getenv("AUTO_CROP_BACKFILL") == "true",
		LogLevel:                logLevel,
		Platform:                platform,
		Warnings:                warnings,

		Trickplay:                  os.Getenv("TRICKPLAY") == "true",
		TrickplayIntervalSeconds:   int(trickplayInterval),
		TrickplayBackfill:          os.Getenv("TRICKPLAY_BACKFILL") == "true",
		TrickplayBackfillMaxPerRun: int(trickplayMax),

		MaxSourceDurationSeconds: int(maxSourceDuration),
	}, nil
}

type bucketInput struct {
	encryptionInput
	Bucket          string `json:"bucket"`
	Endpoint        string `json:"endpoint"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	Region          string `json:"region"`
	Prefix          string `json:"prefix"`
	ExcludePrefix   string `json:"excludePrefix"`
}

type pairInput struct {
	encryptionInput
	Name            string       `json:"name"`
	Source          *bucketInput `json:"source"`
	Dest            *bucketInput `json:"dest"`
	AccessKeyID     string       `json:"accessKeyId"`
	SecretAccessKey string       `json:"secretAccessKey"`
	Region          string       `json:"region"`
	// AutoCrop overrides AUTO_CROP for this pair: off, detect or on.
	AutoCrop string `json:"autoCrop"`
}

// loadPairs resolves bucket pairs in priority order: BUCKETS_CONFIG_FILE,
// BUCKETS_CONFIG, then a single pair from SOURCE_*/DEST_* env vars.
func loadPairs(destinationOnly bool) ([]BucketPair, error) {
	if path := os.Getenv("BUCKETS_CONFIG_FILE"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("BUCKETS_CONFIG_FILE: %w", err)
		}
		return parseBucketsConfigJSON(raw, "BUCKETS_CONFIG_FILE", destinationOnly)
	}
	if raw := os.Getenv("BUCKETS_CONFIG"); raw != "" {
		return parseBucketsConfigJSON([]byte(raw), "BUCKETS_CONFIG", destinationOnly)
	}
	pair, err := singlePairFromEnv(destinationOnly)
	if err != nil {
		return nil, err
	}
	return []BucketPair{pair}, nil
}

func parseBucketsConfigJSON(raw []byte, sourceName string, destinationOnly bool) ([]BucketPair, error) {
	var inputs []pairInput
	if err := json.Unmarshal(raw, &inputs); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", sourceName, err)
	}
	if len(inputs) == 0 {
		return nil, fmt.Errorf("%s must be a non-empty JSON array of bucket pairs", sourceName)
	}
	pairs := make([]BucketPair, 0, len(inputs))
	for i, in := range inputs {
		if in.Source == nil || in.Dest == nil {
			return nil, fmt.Errorf("%s[%d] must have both 'source' and 'dest' fields", sourceName, i)
		}
		src, err := resolveBucket(*in.Source, in, "source", i, sourceName, !destinationOnly)
		if err != nil {
			return nil, err
		}
		dst, err := resolveBucket(*in.Dest, in, "dest", i, sourceName, true)
		if err != nil {
			return nil, err
		}
		keys, err := resolveHLSKeys(in.Dest.encryptionInput, in.encryptionInput)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", sourceName, i, err)
		}
		pair := BucketPair{Name: in.Name, Source: src, Dest: dst, hls: keys}
		if strings.TrimSpace(in.AutoCrop) != "" {
			if pair.AutoCrop, err = ParseAutoCropMode(in.AutoCrop); err != nil {
				return nil, fmt.Errorf("%s[%d].autoCrop %w", sourceName, i, err)
			}
		}
		pairs = append(pairs, pair)
	}
	return pairs, nil
}

func resolveBucket(b bucketInput, pair pairInput, side string, idx int, sourceName string, requireCredentials bool) (BucketConfig, error) {
	if b.Bucket == "" {
		return BucketConfig{}, fmt.Errorf("%s[%d].%s.bucket is required", sourceName, idx, side)
	}
	if b.Endpoint == "" {
		return BucketConfig{}, fmt.Errorf("%s[%d].%s.endpoint is required for bucket '%s'", sourceName, idx, side, b.Bucket)
	}
	envPrefix := "DEST"
	if side == "source" {
		envPrefix = "SOURCE"
	}
	accessKeyID := firstNonEmpty(b.AccessKeyID, pair.AccessKeyID, os.Getenv(envPrefix+"_ACCESS_KEY_ID"))
	secretAccessKey := firstNonEmpty(b.SecretAccessKey, pair.SecretAccessKey, os.Getenv(envPrefix+"_SECRET_ACCESS_KEY"))
	region := firstNonEmpty(b.Region, pair.Region, os.Getenv(envPrefix+"_REGION"), "auto")
	if requireCredentials && (accessKeyID == "" || secretAccessKey == "") {
		return BucketConfig{}, fmt.Errorf("%s[%d].%s bucket '%s' is missing credentials (bucket/pair level or %s_ACCESS_KEY_ID / %s_SECRET_ACCESS_KEY)",
			sourceName, idx, side, b.Bucket, envPrefix, envPrefix)
	}
	if side == "dest" && b.ExcludePrefix != "" {
		return BucketConfig{}, fmt.Errorf("%s[%d].dest.excludePrefix is not supported: exclusion markers live in the source bucket (source.excludePrefix)", sourceName, idx)
	}
	excludePrefix, err := NormalizeExcludePrefix(b.ExcludePrefix)
	if err != nil {
		return BucketConfig{}, fmt.Errorf("%s[%d].source.excludePrefix %w", sourceName, idx, err)
	}
	return BucketConfig{
		Bucket: b.Bucket, Endpoint: b.Endpoint, AccessKeyID: accessKeyID,
		SecretAccessKey: secretAccessKey, Region: region, Prefix: b.Prefix,
		ExcludePrefix: excludePrefix,
	}, nil
}

func singlePairFromEnv(destinationOnly bool) (BucketPair, error) {
	src, err := requiredBucket("SOURCE", !destinationOnly)
	if err != nil {
		return BucketPair{}, err
	}
	src.Prefix = os.Getenv("SOURCE_PREFIX")
	if src.ExcludePrefix, err = NormalizeExcludePrefix(os.Getenv("SOURCE_EXCLUDE_PREFIX")); err != nil {
		return BucketPair{}, fmt.Errorf("SOURCE_EXCLUDE_PREFIX %w", err)
	}
	dst, err := requiredBucket("DEST", true)
	if err != nil {
		return BucketPair{}, err
	}
	keys, err := resolveHLSKeys(encryptionInput{}, encryptionInput{})
	return BucketPair{Source: src, Dest: dst, hls: keys}, err
}

func requiredBucket(prefix string, requireCredentials bool) (BucketConfig, error) {
	get := func(suffix string) (string, error) {
		v := os.Getenv(prefix + "_" + suffix)
		if v == "" && (requireCredentials || suffix == "BUCKET" || suffix == "ENDPOINT") {
			return "", fmt.Errorf("missing required env var: %s_%s", prefix, suffix)
		}
		return v, nil
	}
	bucket, err := get("BUCKET")
	if err != nil {
		return BucketConfig{}, err
	}
	endpoint, err := get("ENDPOINT")
	if err != nil {
		return BucketConfig{}, err
	}
	ak, err := get("ACCESS_KEY_ID")
	if err != nil {
		return BucketConfig{}, err
	}
	sk, err := get("SECRET_ACCESS_KEY")
	if err != nil {
		return BucketConfig{}, err
	}
	region := os.Getenv(prefix + "_REGION")
	if region == "" {
		region = "auto"
	}
	return BucketConfig{Bucket: bucket, Endpoint: endpoint, AccessKeyID: ak, SecretAccessKey: sk, Region: region}, nil
}

// validateNoOverlaps refuses to run if any source bucket overlaps with any
// destination bucket. Source-vs-source sharing is allowed, but destination
// buckets must be unique within a run because mappings are stored in a
// bucket-global namespace and would collide across pairs.
func validateNoOverlaps(pairs []BucketPair) error {
	if len(pairs) == 0 {
		return fmt.Errorf("at least one bucket pair must be configured")
	}
	names := map[string]bool{}
	for i, pair := range pairs {
		if pair.Name != "" {
			if strings.TrimSpace(pair.Name) != pair.Name || names[pair.Name] {
				return fmt.Errorf("pairs[%d].name must be unique and have no surrounding whitespace", i)
			}
			names[pair.Name] = true
		}
	}
	for i := range pairs {
		for j := i + 1; j < len(pairs); j++ {
			a, b := pairs[i].Dest, pairs[j].Dest
			if sameBucketLocation(a, b) {
				return fmt.Errorf("configuration error: destination pairs[%d] '%s' at %s shares a bucket namespace with destination pairs[%d] '%s' at %s; destination buckets must be unique to avoid mapping collisions",
					i, a.Bucket, a.Endpoint, j, b.Bucket, b.Endpoint)
			}
		}
	}
	for i := range pairs {
		for j := range pairs {
			if BucketsOverlap(pairs[i].Source, pairs[j].Dest) {
				return fmt.Errorf("configuration error: source pairs[%d] '%s' (prefix=%q) at %s overlaps with destination pairs[%d] '%s' (prefix=%q) at %s; source and destination must be disjoint",
					i, pairs[i].Source.Bucket, pairs[i].Source.Prefix, pairs[i].Source.Endpoint,
					j, pairs[j].Dest.Bucket, pairs[j].Dest.Prefix, pairs[j].Dest.Endpoint)
			}
		}
	}
	return nil
}

// BucketsOverlap reports whether two buckets share endpoint + name. Output
// paths are bucket-global, so destination prefixes cannot isolate source data.
func BucketsOverlap(a, b BucketConfig) bool {
	return sameBucketLocation(a, b)
}

func sameBucketLocation(a, b BucketConfig) bool {
	return normalizeEndpoint(a.Endpoint) == normalizeEndpoint(b.Endpoint) && a.Bucket == b.Bucket
}

func normalizeEndpoint(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.ToLower(s)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseLadder(raw string) ([]LadderRung, error) {
	if raw == "" {
		out := make([]LadderRung, len(DefaultLadder))
		copy(out, DefaultLadder)
		return out, nil
	}
	var rungs []LadderRung
	if err := json.Unmarshal([]byte(raw), &rungs); err != nil {
		return nil, fmt.Errorf("HLS_LADDER is not valid JSON: %w", err)
	}
	if len(rungs) == 0 {
		return nil, fmt.Errorf("HLS_LADDER must be a non-empty JSON array")
	}
	for _, r := range rungs {
		if r.Name == "" || r.Width == 0 || r.Height == 0 || r.VideoBitrateKbps == 0 || r.AudioBitrateKbps == 0 {
			return nil, fmt.Errorf("HLS_LADDER rung is malformed: %+v", r)
		}
		// The name becomes the rendition's path in every published playlist;
		// validateHLSTree (and consumers' playback proxies) accept only these
		// characters, so reject other names at startup rather than after
		// every encode.
		if !safeHLSPath.MatchString(r.Name) || strings.Contains("/"+r.Name+"/", "/../") || strings.Contains("/"+r.Name+"/", "/./") {
			return nil, fmt.Errorf("HLS_LADDER rung name %q must be letters, digits, '.', '_', '-' and '/' segments", r.Name)
		}
	}
	return rungs, nil
}

func parseLogLevel(raw string) (LogLevel, error) {
	v := strings.ToLower(raw)
	if v == "" {
		return LevelInfo, nil
	}
	switch LogLevel(v) {
	case LevelDebug, LevelInfo, LevelWarn, LevelError:
		return LogLevel(v), nil
	}
	return "", fmt.Errorf("LOG_LEVEL must be debug|info|warn|error, got: %s", raw)
}

func parseNumber(name string, fallback float64) (float64, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be numeric, got: %s", name, raw)
	}
	return n, nil
}
