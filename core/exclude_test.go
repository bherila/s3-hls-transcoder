package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"
)

// exclusionFixture is one pair whose buckets live in a cleanupS3Fake: source
// "source-a" scanned under "videos/", destination "dest". excludePrefix ""
// leaves the feature off.
func exclusionFixture(t *testing.T, excludePrefix string) (OrchestratorOptions, *cleanupS3Fake) {
	t.Helper()
	fake := &cleanupS3Fake{}
	endpoint := newCleanupS3Server(t, fake)
	source := BucketConfig{Bucket: "source-a", Endpoint: endpoint, AccessKeyID: "AKID", SecretAccessKey: "SECRET", Region: "us-east-1", Prefix: "videos/", ExcludePrefix: excludePrefix}
	dest := source
	dest.Bucket, dest.Prefix, dest.ExcludePrefix = "dest", "", ""
	cfg := &Config{
		Pairs:             []BucketPair{{Name: "a", Source: source, Dest: dest}},
		MaxRuntimeSeconds: 60, BudgetMultiplier: 0.75, EncodeTimeoutSeconds: 60, LockTTLMultiplier: 1.5,
		ErrorTombstones: true, TombstoneMaxAttempts: 3, Platform: PlatformLocal,
	}
	return OrchestratorOptions{Config: cfg, Logger: NewLogger(LevelError)}, fake
}

// putSource stores a source object and returns the mapping a previous pass
// would have written for it, pointing at contentID.
func putSource(f *cleanupS3Fake, key, contentID string) SourceMapping {
	f.put("source-a", key, map[string]string{"video": key})
	f.mu.Lock()
	body := f.objects["source-a/"+key]
	f.mu.Unlock()
	m := testMapping(key, "source-a", f.endpoint(), contentID)
	m.SourceEtag, m.SourceSize = strings.Trim(etagFor(body), `"`), int64(len(body))
	return m
}

func (f *cleanupS3Fake) endpoint() string { return f.serverURL }

func recordingProcessor(seen *[]string) sourceProcessor {
	return func(_ context.Context, _ pairArgs, s SourceObject) (processOutcome, error) {
		*seen = append(*seen, s.Key)
		return outcomeCached, nil
	}
}

func assertNoLocksOrTombstones(t *testing.T, f *cleanupS3Fake) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.objects {
		if strings.HasSuffix(key, "/"+GlobalLockKey) || strings.HasSuffix(key, "/.processing") {
			t.Errorf("lock leaked: %s", key)
		}
		if strings.HasPrefix(key, "dest/errors/") {
			t.Errorf("unexpected tombstone: %s", key)
		}
	}
}

func TestExclusionOffLeavesSweepUnchanged(t *testing.T) {
	opts, f := exclusionFixture(t, "")
	f.put("source-a", "videos/a.mp4", "x")
	f.put("source-a", "videos/b.mp4", "x")
	// A would-be marker is just another object when the feature is off.
	f.put("source-a", "excluded/videos/b.mp4.json", map[string]string{"reason": "rejected"})

	var seen []string
	next := 0
	sum := runScheduled(context.Background(), opts, &next, recordingProcessor(&seen), false)
	if !slices.Equal(seen, []string{"videos/a.mp4", "videos/b.mp4"}) || sum.Excluded != 0 || sum.Failed != 0 {
		t.Fatalf("seen=%v summary=%+v", seen, sum)
	}
	if !slices.Equal(f.lists, []string{"source-a/videos/"}) {
		t.Errorf("listings = %v, want only the source scan", f.lists)
	}
}

func TestExcludedSourceIsNeverDownloadedOrRecorded(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	keep := putSource(f, "videos/keep.mp4", "sha256:keep")
	f.put("dest", MappingKey(keep.SourceKey), keep)
	putSource(f, "videos/rejected.mp4", "")
	f.put("source-a", "excluded/videos/rejected.mp4.json", map[string]string{"reason": "rejected", "excludedAt": "2026-12-01T00:00:00Z"})

	sum := RunOnce(context.Background(), opts)
	if sum.Cached != 1 || sum.Excluded != 1 || sum.Failed != 0 || sum.Processed+sum.Deduped != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if n := f.getCount("source-a", "videos/rejected.mp4"); n != 0 {
		t.Errorf("excluded source was downloaded %d times", n)
	}
	for _, key := range []string{MappingKey("videos/rejected.mp4"), TombstoneKey("videos/rejected.mp4")} {
		if f.has("dest", key) {
			t.Errorf("excluded source produced %s", key)
		}
	}
	if !f.has("source-a", "excluded/videos/rejected.mp4.json") {
		t.Error("the transcoder removed the app's marker")
	}
	assertNoLocksOrTombstones(t, f)
}

func TestExclusionMarkerInsideScanPrefixIsNotASource(t *testing.T) {
	for _, images := range []bool{false, true} {
		opts, f := exclusionFixture(t, "videos/excluded/")
		f.put("source-a", "videos/a.mp4", "x")
		f.put("source-a", "videos/a.jpg", "x")
		f.put("source-a", "videos/rejected.mp4", "x")
		f.put("source-a", "videos/excluded/videos/rejected.mp4.json", map[string]string{"reason": "rejected"})

		var seen []string
		next := 0
		sum := runScheduled(context.Background(), opts, &next, recordingProcessor(&seen), images)
		want := []string{"videos/a.mp4"}
		if images {
			want = []string{"videos/a.jpg"}
		}
		if !slices.Equal(seen, want) || sum.Failed != 0 {
			t.Fatalf("images=%v: seen=%v summary=%+v", images, seen, sum)
		}
		if !images && sum.Excluded != 1 {
			t.Fatalf("excluded = %d, want 1", sum.Excluded)
		}
	}
}

func TestExclusionListingFailureFailsClosed(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	opts.Config.CleanupDeletedSources = true
	f.put("source-a", "videos/new.mp4", "x")
	// An orphan this pair's cleanup would otherwise delete.
	gone := testMapping("videos/deleted.mp4", "source-a", f.endpoint(), "sha256:gone")
	f.put("dest", MappingKey(gone.SourceKey), gone)
	f.put("dest", MasterPlaylistKey("sha256:gone"), "x")
	f.failListPrefix = "excluded/"

	var seen []string
	next := 0
	sum := runScheduled(context.Background(), opts, &next, recordingProcessor(&seen), false)
	if len(seen) != 0 {
		t.Fatalf("processed %v although exclusion markers could not be listed", seen)
	}
	if sum.Failed != 1 {
		t.Fatalf("summary = %+v, want one failure", sum)
	}
	if deleted := f.deletedKeys(); !slices.Equal(deleted, []string{"dest/" + GlobalLockKey}) || !f.has("dest", MappingKey(gone.SourceKey)) {
		t.Errorf("cleanup ran although exclusion markers could not be listed: %v", deleted)
	}
	if !slices.Equal(f.lists, []string{"source-a/excluded/"}) {
		t.Errorf("listings = %v, want only the failed marker listing", f.lists)
	}
	if f.has("dest", checkpointKey(false)) {
		t.Error("a skipped pair advanced its source cursor")
	}
	assertNoLocksOrTombstones(t, f)
}

func TestExclusionCleanupReclaimsOnlyUnsharedOutput(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	opts.Config.CleanupDeletedSources = true
	// rejected-a shares its content with a live source; rejected-b does not.
	shared, alone := "sha256:shared", "sha256:alone"
	for key, contentID := range map[string]string{"videos/live.mp4": shared, "videos/rejected-a.mp4": shared, "videos/rejected-b.mp4": alone} {
		m := putSource(f, key, contentID)
		f.put("dest", MappingKey(key), m)
	}
	f.put("dest", RefsKey(shared), ContentRefs{Version: 1, ContentID: shared, SourceKeys: []string{"videos/live.mp4", "videos/rejected-a.mp4"}})
	f.put("dest", RefsKey(alone), ContentRefs{Version: 1, ContentID: alone, SourceKeys: []string{"videos/rejected-b.mp4"}})
	for _, id := range []string{shared, alone} {
		f.put("dest", MasterPlaylistKey(id), "x")
		f.put("dest", FingerprintKey(id), "x")
	}
	f.put("source-a", "excluded/videos/rejected-a.mp4.json", "{}")
	f.put("source-a", "excluded/videos/rejected-b.mp4.json", "{}")

	sum := RunOnce(context.Background(), opts)
	if sum.Cached != 1 || sum.Excluded != 2 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	for _, key := range []string{MappingKey("videos/rejected-a.mp4"), MappingKey("videos/rejected-b.mp4"), MasterPlaylistKey(alone), FingerprintKey(alone), RefsKey(alone)} {
		if f.has("dest", key) {
			t.Errorf("%s survived cleanup", key)
		}
	}
	for _, key := range []string{MappingKey("videos/live.mp4"), MasterPlaylistKey(shared), FingerprintKey(shared)} {
		if !f.has("dest", key) {
			t.Errorf("%s was deleted although a live source references it", key)
		}
	}
	refs, err := ReadRefs(context.Background(), NewS3Client(opts.Config.Pairs[0].Dest), "dest", shared)
	if err != nil || refs == nil || !slices.Equal(refs.SourceKeys, []string{"videos/live.mp4"}) {
		t.Errorf("shared refs = %+v, %v", refs, err)
	}
	for _, key := range []string{"videos/rejected-a.mp4", "videos/rejected-b.mp4"} {
		if !f.has("source-a", key) {
			t.Errorf("source %s was touched", key)
		}
	}
	assertNoLocksOrTombstones(t, f)
}

func TestExclusionCleanupDryRunDeletesNothing(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	opts.Config.CleanupDeletedSources, opts.Config.CleanupDryRun = true, true
	m := putSource(f, "videos/rejected.mp4", "sha256:alone")
	f.put("dest", MappingKey(m.SourceKey), m)
	f.put("dest", MasterPlaylistKey("sha256:alone"), "x")
	f.put("source-a", "excluded/videos/rejected.mp4.json", "{}")

	sum := RunOnce(context.Background(), opts)
	if sum.Excluded != 1 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	for _, key := range f.deletedKeys() {
		if key != "dest/"+GlobalLockKey && key != "dest/"+checkpointKey(false) {
			t.Errorf("dry run deleted %s", key)
		}
	}
	if !f.has("dest", MappingKey(m.SourceKey)) || !f.has("dest", MasterPlaylistKey("sha256:alone")) {
		t.Error("dry run removed the excluded source's mapping or output")
	}
}

func TestExclusionCleanupOffKeepsExistingMapping(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	m := putSource(f, "videos/rejected.mp4", "sha256:alone")
	f.put("dest", MappingKey(m.SourceKey), m)
	f.put("source-a", "excluded/videos/rejected.mp4.json", "{}")

	sum := RunOnce(context.Background(), opts)
	if sum.Excluded != 1 || sum.Cached != 0 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if !f.has("dest", MappingKey(m.SourceKey)) {
		t.Error("mapping removed without CLEANUP_DELETED_SOURCES")
	}
}

func TestRemovingExclusionMarkerReenablesProcessing(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	f.put("source-a", "videos/rejected.mp4", map[string]string{"video": "bytes"})
	f.put("source-a", "excluded/videos/rejected.mp4.json", "{}")
	// Identical bytes were already encoded, so the source dedups instead of
	// needing ffmpeg once it is processed.
	f.mu.Lock()
	sum256 := sha256.Sum256(f.objects["source-a/videos/rejected.mp4"])
	f.mu.Unlock()
	contentID := FormatContentID(SchemeSHA256, hex.EncodeToString(sum256[:]))
	f.put("dest", MasterPlaylistKey(contentID), "x")

	if sum := RunOnce(context.Background(), opts); sum.Excluded != 1 || sum.Deduped != 0 {
		t.Fatalf("with marker: summary = %+v", sum)
	}
	if f.has("dest", MappingKey("videos/rejected.mp4")) {
		t.Fatal("excluded source was mapped")
	}

	f.mu.Lock()
	delete(f.objects, "source-a/excluded/videos/rejected.mp4.json")
	f.mu.Unlock()
	sum := RunOnce(context.Background(), opts)
	if sum.Excluded != 0 || sum.Deduped != 1 || sum.Failed != 0 {
		t.Fatalf("after removing the marker: summary = %+v", sum)
	}
	m, err := ReadMapping(context.Background(), NewS3Client(opts.Config.Pairs[0].Dest), "dest", "videos/rejected.mp4")
	if err != nil || m == nil || m.ContentID != contentID {
		t.Fatalf("mapping = %+v, %v", m, err)
	}
	assertNoLocksOrTombstones(t, f)
}

// The wake path runs the same pass as a sweep, so a marker written after the
// previous pass takes effect on the woken one.
func TestWakeTriggeredPassHonoursNewExclusionMarker(t *testing.T) {
	opts, f := exclusionFixture(t, "excluded/")
	opts.Config.CleanupDeletedSources = true
	for _, key := range []string{"videos/keep.mp4", "videos/rejected.mp4"} {
		contentID := "sha256:" + strings.TrimSuffix(strings.TrimPrefix(key, "videos/"), ".mp4")
		m := putSource(f, key, contentID)
		f.put("dest", MappingKey(key), m)
		f.put("dest", RefsKey(contentID), ContentRefs{Version: 1, ContentID: contentID, SourceKeys: []string{key}})
		f.put("dest", MasterPlaylistKey(contentID), "x")
	}

	runner := NewTranscoderRunner(opts)
	passes := make(chan RunSummary, 4)
	base := startWakeServer(t, "", func(ctx context.Context) RunSummary {
		sum := runner(ctx)
		passes <- sum
		return sum
	})
	next := func(what string) RunSummary {
		t.Helper()
		select {
		case sum := <-passes:
			return sum
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return RunSummary{}
		}
	}
	if sum := next("startup pass"); sum.Cached != 2 || sum.Excluded != 0 {
		t.Fatalf("startup pass = %+v", sum)
	}

	f.put("source-a", "excluded/videos/rejected.mp4.json", map[string]string{"reason": "rejected"})
	postWake(t, base, "", "").Body.Close()
	if sum := next("woken pass"); sum.Cached != 1 || sum.Excluded != 1 || sum.Failed != 0 {
		t.Fatalf("woken pass = %+v", sum)
	}
	if f.has("dest", MappingKey("videos/rejected.mp4")) || f.has("dest", MasterPlaylistKey("sha256:rejected")) {
		t.Error("woken pass kept the excluded source's mapping or unshared output")
	}
	if !f.has("dest", MappingKey("videos/keep.mp4")) {
		t.Error("woken pass removed a live source's mapping")
	}
	if n := f.getCount("source-a", "videos/rejected.mp4"); n != 0 {
		t.Errorf("excluded source was downloaded %d times", n)
	}
}

func TestListExcludedSourcesPaginatesAndIgnoresNonMarkers(t *testing.T) {
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	fake.put("source-a", "excluded/videos/a.mp4.json", "{}")
	fake.put("source-a", "excluded/videos/nested/b c.mov.json", "{}")
	fake.put("source-a", "excluded/videos/readme.txt", "x")
	fake.put("source-a", "excluded/.json", "{}")
	fake.put("source-a", "videos/a.mp4", "x")

	got, err := ListExcludedSources(context.Background(), client, "source-a", "excluded/")
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"videos/a.mp4", "videos/nested/b c.mov"}) {
		t.Fatalf("excluded = %v", keys)
	}
	if ExclusionMarkerKey("excluded/", "videos/a.mp4") != "excluded/videos/a.mp4.json" {
		t.Error("marker key format changed")
	}
}

func TestExcludePrefixConfig(t *testing.T) {
	single := func(t *testing.T, sourcePrefix, excludePrefix string) {
		t.Setenv("BUCKETS_CONFIG_FILE", "")
		t.Setenv("BUCKETS_CONFIG", "")
		for k, v := range map[string]string{
			"SOURCE_BUCKET": "src", "SOURCE_ENDPOINT": "https://r2.example.com", "SOURCE_ACCESS_KEY_ID": "ak", "SOURCE_SECRET_ACCESS_KEY": "sk",
			"DEST_BUCKET": "dst", "DEST_ENDPOINT": "https://r2.example.com", "DEST_ACCESS_KEY_ID": "ak", "DEST_SECRET_ACCESS_KEY": "sk",
			"SOURCE_PREFIX": sourcePrefix, "SOURCE_EXCLUDE_PREFIX": excludePrefix,
		} {
			t.Setenv(k, v)
		}
	}

	t.Run("unset is off", func(t *testing.T) {
		single(t, "", "")
		cfg, err := LoadConfig(PlatformLocal)
		if err != nil || cfg.Pairs[0].Source.ExcludePrefix != "" || len(cfg.Warnings) != 0 {
			t.Fatalf("cfg=%+v err=%v", cfg, err)
		}
	})
	t.Run("normalized, outside the scan prefix", func(t *testing.T) {
		for _, raw := range []string{"excluded", "/excluded", "excluded/", "/excluded//"} {
			single(t, "videos/", raw)
			cfg, err := LoadConfig(PlatformLocal)
			if err != nil || cfg.Pairs[0].Source.ExcludePrefix != "excluded/" || len(cfg.Warnings) != 0 {
				t.Fatalf("%q: cfg=%+v err=%v", raw, cfg, err)
			}
		}
	})
	t.Run("overlapping prefixes rejected", func(t *testing.T) {
		for _, prefix := range []string{"", "vid", "videos/", "videos/excluded/uploads/"} {
			single(t, prefix, "videos/excluded")
			if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("source prefix %q: err=%v", prefix, err)
			}
		}
	})
	t.Run("other pairs sharing a bucket", func(t *testing.T) {
		pairs := []BucketPair{
			{Source: BucketConfig{Bucket: "src", Endpoint: "https://R2.example.com", Prefix: "videos/", ExcludePrefix: "markers/"}},
			{Source: BucketConfig{Bucket: "src", Endpoint: "https://r2.example.com", Prefix: "markers/uploads/"}},
		}
		if _, err := validateExcludePrefixes(pairs); err == nil {
			t.Fatal("cross-pair overlap accepted")
		}
		pairs[1].Source.Bucket = "other"
		if _, err := validateExcludePrefixes(pairs); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("equal to the source prefix is rejected", func(t *testing.T) {
		for _, raw := range []string{"videos/", "videos", "/videos/"} {
			single(t, "videos/", raw)
			if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "equals the source prefix") {
				t.Fatalf("%q: err=%v", raw, err)
			}
		}
	})
	t.Run("only slashes is rejected", func(t *testing.T) {
		single(t, "", "/")
		if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "SOURCE_EXCLUDE_PREFIX") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("multi-pair source.excludePrefix", func(t *testing.T) {
		t.Setenv("BUCKETS_CONFIG_FILE", "")
		t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com","prefix":"videos/","excludePrefix":"/excluded"},"dest":{"bucket":"dst","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
		cfg, err := LoadConfig(PlatformLocal)
		if err != nil || cfg.Pairs[0].Source.ExcludePrefix != "excluded/" || cfg.Pairs[0].Dest.ExcludePrefix != "" {
			t.Fatalf("cfg=%+v err=%v", cfg, err)
		}
		t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com","prefix":"videos/","excludePrefix":"videos"},"dest":{"bucket":"dst","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
		if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "equals the source prefix") {
			t.Fatalf("equal prefixes accepted: %v", err)
		}
		t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com"},"dest":{"bucket":"dst","endpoint":"https://r2.example.com","excludePrefix":"excluded/"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
		if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "dest.excludePrefix") {
			t.Fatalf("dest excludePrefix accepted: %v", err)
		}
	})
}
