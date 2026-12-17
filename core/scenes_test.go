package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSceneCutsReadsMetadataPrintOutput(t *testing.T) {
	printed := []byte(`frame:0    pts:60060   pts_time:2.002
lavfi.scd.mafd=15.625
lavfi.scd.score=15.625
lavfi.scd.time=2.002
frame:1    pts:120120  pts_time:4.004
lavfi.black_start=4.004
lavfi.scd.score=9.7661
lavfi.scd.time=4.004
frame:2    pts:N/A  pts_time:N/A
lavfi.scd.score=50
`)
	cuts := parseSceneCuts(printed)
	want := []SceneCut{{Ms: 2002, Score: 15.63, sourceUs: 2_002_000}, {Ms: 4004, Score: 9.77, sourceUs: 4_004_000}}
	if len(cuts) != len(want) {
		t.Fatalf("cuts = %+v, want %+v", cuts, want)
	}
	for i := range want {
		if cuts[i] != want[i] {
			t.Errorf("cut %d = %+v, want %+v", i, cuts[i], want[i])
		}
	}
}

func TestParseBlackSegmentsReadsBlackdetectLog(t *testing.T) {
	stderr := []byte(`[blackdetect @ 0x7f] black_start:4.004 black_end:5.005 black_duration:1.001
something else
[blackdetect @ 0x7f] black_start:0 black_end:0.5 black_duration:0.5
[blackdetect @ 0x7f] black_start:9 black_end:9 black_duration:0`)
	got := parseBlackSegments(stderr)
	want := []BlackSegment{{StartMs: 0, EndMs: 500, endUs: 500_000}, {StartMs: 4004, EndMs: 5005, startUs: 4_004_000, endUs: 5_005_000}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("segments = %+v, want %+v", got, want)
	}
}

func TestSecondsToUsFloorsWithoutLosingExactFrames(t *testing.T) {
	// 60 frames at 30000/1001 is 2.002 s; float noise must not drop it below.
	if got := secondsToUs(60 * 1001.0 / 30000.0); got != 2_002_000 {
		t.Errorf("secondsToUs = %d, want 2002000", got)
	}
	if got := secondsToUs(1.0339999); got != 1_033_999 {
		t.Errorf("secondsToUs = %d, want 1033999", got)
	}
}

func TestShiftSceneTimesFloorsSourcePlusLeadOnce(t *testing.T) {
	// At 24000/1001 fps frame 25 is at 1042.708 ms and a two-frame lead is
	// 83.417 ms: 1126.125 ms on the playback timeline, so ms must be 1126
	// (flooring each separately would give 1125, before the frame starts).
	frame := 1001.0 / 24000.0
	a := &SceneAnalysis{
		Cuts:          []SceneCut{{Ms: 1042, sourceUs: secondsToUs(25 * frame)}},
		BlackSegments: []BlackSegment{{StartMs: 0, EndMs: 1042, startUs: 0, endUs: secondsToUs(25 * frame)}},
	}
	if err := shiftSceneTimes(a, map[int64]bool{}, int64(math.Round(2*frame*1e6)), t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if a.Cuts[0].Ms != 1126 || a.BlackSegments[0].EndMs != 1126 || a.BlackSegments[0].StartMs != 83 {
		t.Fatalf("shifted = %+v %+v", a.Cuts[0], a.BlackSegments[0])
	}
}

func TestMergeSceneCutsKeepsTheStrongestOfABurst(t *testing.T) {
	cuts := []SceneCut{{Ms: 1000, Score: 10}, {Ms: 1200, Score: 30}, {Ms: 1600, Score: 20}, {Ms: 5000, Score: 9}, {Ms: 2500, Score: 40}}
	got := mergeSceneCuts(cuts, 500)
	want := []SceneCut{{Ms: 1200, Score: 30}, {Ms: 2500, Score: 40}, {Ms: 5000, Score: 9}}
	if len(got) != len(want) {
		t.Fatalf("merged = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("merged[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	if got := mergeSceneCuts(nil, 500); got == nil || len(got) != 0 {
		t.Errorf("empty input should give an empty, non-nil slice, got %#v", got)
	}
}

func TestCapSceneCutsKeepsTheStrongestInTimeOrder(t *testing.T) {
	cuts := []SceneCut{{Ms: 1, Score: 5}, {Ms: 2, Score: 50}, {Ms: 3, Score: 20}, {Ms: 4, Score: 40}}
	got, truncated := capSceneCuts(cuts, 2)
	if !truncated || len(got) != 2 || got[0].Ms != 2 || got[1].Ms != 4 {
		t.Fatalf("capped = %+v truncated=%v", got, truncated)
	}
	if _, truncated := capSceneCuts(cuts, 4); truncated {
		t.Error("no truncation expected at the limit")
	}
}

func TestSceneThumbnailPointsPrefersBlackEndsThenStrongCuts(t *testing.T) {
	cut := func(ms int64, score float64) SceneCut { return SceneCut{Ms: ms, Score: score, sourceUs: ms * 1000} }
	black := func(start, end int64) BlackSegment {
		return BlackSegment{StartMs: start, EndMs: end, startUs: start * 1000, endUs: end * 1000}
	}
	a := &SceneAnalysis{
		DurationMs:    10_000,
		Cuts:          []SceneCut{cut(1000, 13), cut(2000, 11), cut(3000, 60), cut(5005, 41)},
		BlackSegments: []BlackSegment{black(4004, 5005), black(9500, 10_000)},
	}
	got := sceneThumbnailPoints(a, 12, 10)
	want := []int64{1_000_000, 3_000_000, 5_005_000}
	if strings.Join(int64s(got), ",") != strings.Join(int64s(want), ",") {
		t.Fatalf("points = %v, want %v (a black end at the very end has no frame after it)", got, want)
	}
	if got := sceneThumbnailPoints(a, 12, 2); strings.Join(int64s(got), ",") != "3000000,5005000" {
		t.Fatalf("capped points = %v, want black end then strongest cut", got)
	}
}

func int64s(v []int64) []string {
	out := make([]string, len(v))
	for i, n := range v {
		out[i] = formatFloat(float64(n))
	}
	return out
}

func TestProbeReportsTheVideoFrameRate(t *testing.T) {
	raw := []byte(`{"streams":[{"codec_type":"video","width":720,"height":480,"avg_frame_rate":"0/0","r_frame_rate":"30000/1001"}],"format":{}}`)
	probe, err := parseProbeOutput(raw, "x")
	if err != nil {
		t.Fatal(err)
	}
	if probe.FrameRate != "30000/1001" {
		t.Errorf("FrameRate = %q, want the base rate when the average is unknown", probe.FrameRate)
	}
	raw = []byte(`{"streams":[{"codec_type":"video","width":720,"height":480,"avg_frame_rate":"25/1","r_frame_rate":"50/1"}],"format":{}}`)
	if probe, _ := parseProbeOutput(raw, "x"); probe.FrameRate != "25/1" {
		t.Errorf("FrameRate = %q, want the average rate", probe.FrameRate)
	}
	raw = []byte(`{"streams":[{"codec_type":"video","width":720,"height":480,"avg_frame_rate":"0/0","r_frame_rate":"0/0"}],"format":{}}`)
	if probe, _ := parseProbeOutput(raw, "x"); probe.FrameRate != "" {
		t.Errorf("FrameRate = %q, want empty when unknown", probe.FrameRate)
	}
}

func TestSceneThumbnailsAreServedAsJPEG(t *testing.T) {
	if got := ContentTypeFor("scenes/2002.jpg"); got != "image/jpeg" {
		t.Errorf("ContentTypeFor = %q", got)
	}
}

func TestLoadConfigReadsSceneSettings(t *testing.T) {
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com"},"dest":{"bucket":"dst","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)

	cfg, err := LoadConfig(PlatformLocal)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SceneAnalysis || cfg.SceneBackfill || cfg.SceneThreshold != 8 || cfg.SceneThumbnailThreshold != 12 || cfg.SceneBackfillMaxPerRun != 5 {
		t.Fatalf("defaults = %+v", cfg)
	}

	t.Setenv("SCENE_ANALYSIS", "true")
	t.Setenv("SCENE_BACKFILL", "true")
	t.Setenv("SCENE_THRESHOLD", "6.5")
	t.Setenv("SCENE_BACKFILL_MAX_PER_RUN", "2")
	cfg, err = LoadConfig(PlatformLocal)
	if err != nil || !cfg.SceneAnalysis || !cfg.SceneBackfill || cfg.SceneThreshold != 6.5 || cfg.SceneBackfillMaxPerRun != 2 {
		t.Fatalf("configured = %+v err=%v", cfg, err)
	}

	for name, value := range map[string]string{"SCENE_THRESHOLD": "0", "SCENE_THUMBNAIL_THRESHOLD": "101", "SCENE_BACKFILL_MAX_PER_RUN": "1.5"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := LoadConfig(PlatformLocal); err == nil {
				t.Fatalf("%s=%s should be rejected", name, value)
			}
		})
	}
}

// sceneTestClip writes a 29.97 fps clip with hard cuts at frames 60 and 120
// (2.002 s and 4.004 s), black from 4.004 s to 5.005 s, then a test pattern.
func sceneTestClip(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "scenes.mp4")
	gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=red:s=320x240:r=30000/1001:d=2",
		"-f", "lavfi", "-i", "color=c=blue:s=320x240:r=30000/1001:d=2",
		"-f", "lavfi", "-i", "color=c=black:s=320x240:r=30000/1001:d=1",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=30000/1001:d=2",
		"-filter_complex", "[0][1][2][3]concat=n=4:v=1:a=0,format=yuv420p[v]", "-map", "[v]",
		"-c:v", "libx264", "-g", "48", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generating clip: %v\n%s", err, out)
	}
	return path
}

func TestAnalyzeScenesFindsKnownCutsAndBlackGaps(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	clip := sceneTestClip(t, dir)
	probe, err := ProbeSource(context.Background(), clip)
	if err != nil {
		t.Fatal(err)
	}
	if probe.FrameRate != "30000/1001" {
		t.Errorf("FrameRate = %q", probe.FrameRate)
	}

	out := filepath.Join(dir, "analysis")
	a, err := AnalyzeScenes(context.Background(), SceneOptions{
		Input: clip, ContentID: "sha256:test", DurationSeconds: probe.DurationSeconds,
		Threshold: 8, ThumbnailThreshold: 12, OutputDir: out,
	})
	if err != nil {
		t.Fatal(err)
	}

	const frameMs = 34 // one frame at 29.97 fps, rounded up
	for _, wantMs := range []int64{2002, 4004, 5005} {
		found := false
		for _, c := range a.Cuts {
			if abs64(c.Ms-wantMs) <= frameMs {
				found = true
			}
		}
		if !found {
			t.Errorf("no cut within one frame of %dms in %+v", wantMs, a.Cuts)
		}
	}
	if len(a.BlackSegments) != 1 || abs64(a.BlackSegments[0].StartMs-4004) > frameMs || abs64(a.BlackSegments[0].EndMs-5005) > frameMs {
		t.Fatalf("black segments = %+v, want one from 4004 to 5005", a.BlackSegments)
	}
	if a.BlackSegments[0].Thumbnail == "" {
		t.Error("the black segment's end should have a thumbnail")
	}
	if a.Schema != 1 || a.Detector.Name != "ffmpeg-scdet" || a.Detector.Version != SceneDetectorVersion || a.DurationMs < 6900 {
		t.Errorf("analysis header = %+v", a)
	}

	// Every named thumbnail exists, is a JPEG, and keeps the 4:3 shape at 180p.
	named := 0
	for _, c := range a.Cuts {
		if c.Thumbnail != "" {
			named++
			assertSceneThumbnail(t, filepath.Join(out, c.Thumbnail))
		}
	}
	if named == 0 {
		t.Error("expected thumbnails for the strong cuts")
	}
	if _, err := os.Stat(filepath.Join(out, "scdet.txt")); !os.IsNotExist(err) {
		t.Error("the detector's scratch output must not be left beside the thumbnails")
	}
}

func assertSceneThumbnail(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command(findFfprobe(), "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", path)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("probing %s: %v", path, err)
	}
	if got := strings.TrimSpace(string(out)); got != "mjpeg,240,180" {
		t.Errorf("%s = %q, want mjpeg,240,180", path, got)
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestSceneBackfillAnalysesOnlyContentThatNeedsIt(t *testing.T) {
	t.Run("plain", func(t *testing.T) { testSceneBackfill(t, hlsKeys{}) })
	t.Run("encrypted", func(t *testing.T) { testSceneBackfill(t, testHLSKeys()) })
}

func testSceneBackfill(t *testing.T, keys hlsKeys) {
	requireFfmpeg(t)
	dir := t.TempDir()
	clip := sceneTestClip(t, dir)
	body, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	contentID := FormatContentID(SchemeSHA256, hex.EncodeToString(sum[:]))

	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	fake.mu.Lock()
	fake.objects["src/uploads/tape.mp4"] = body
	fake.mu.Unlock()
	// Backfill measures the playback lead from the already-published tree.
	hls := transcodeForTest(t, clip)
	encryption, err := keys.prepareOutput(context.Background(), contentID, hls)
	if err != nil {
		t.Fatal(err)
	}
	seedHLS(t, fake, "dest", contentID, hls)
	fake.put("dest", MetadataKey(contentID), OutputMetadata{Encryption: encryption, ContentID: contentID, EncoderVersion: Version, Source: MetadataSource{Width: 320, Height: 240, DurationSeconds: 7}})
	// sha256:legacy has a mapping but predates metadata.json.

	a := pairArgs{
		pair:   BucketPair{hls: keys, Source: BucketConfig{Bucket: "src"}, Dest: BucketConfig{Bucket: "dest"}},
		cfg:    &Config{SceneThreshold: 8, SceneThumbnailThreshold: 12, MaxRuntimeSeconds: 60, Platform: PlatformLocal},
		logger: NewLogger(LevelError), sourceClient: client, destClient: client, lockTTLSeconds: 30,
	}
	backfill := newSceneBackfill(5)
	note := backfill.noter(0, BucketConfig{Bucket: "dest"})
	note(SourceObject{Key: "uploads/tape.mp4"}, SourceMapping{ContentID: contentID})
	note(SourceObject{Key: "uploads/copy.mp4"}, SourceMapping{ContentID: contentID})
	note(SourceObject{Key: "uploads/old.mp4"}, SourceMapping{ContentID: "sha256:legacy"})
	if len(backfill.candidates) != 2 {
		t.Fatalf("candidates = %+v, want one per content", backfill.candidates)
	}

	pairs := []scheduledPair{{args: a, lock: &LockHandle{}}}
	if got := backfill.run(context.Background(), pairs); got != 1 {
		t.Fatalf("analysed = %d, want 1", got)
	}

	var md OutputMetadata
	mustDecodeFake(t, fake, "dest", MetadataKey(contentID), &md)
	if md.Encryption == nil || *md.Encryption != *encryption || !md.HasCurrentSceneAnalysis() || md.Analysis.Scenes.Key != SceneAnalysisKey || md.Source.FrameRate != "30000/1001" {
		t.Fatalf("metadata = %+v", md)
	}
	var analysis SceneAnalysis
	mustDecodeFake(t, fake, "dest", ByIDPrefix(contentID)+SceneAnalysisKey, &analysis)
	if analysis.ContentID != contentID || len(analysis.Cuts) == 0 {
		t.Fatalf("analysis = %+v", analysis)
	}
	for _, c := range analysis.Cuts {
		if c.Thumbnail != "" && !fake.has("dest", ByIDPrefix(contentID)+c.Thumbnail) {
			t.Errorf("thumbnail %s was named but not uploaded", c.Thumbnail)
		}
	}
	if fake.getCount("src", "uploads/old.mp4") != 0 {
		t.Error("content without metadata.json is left to re-encoding, never backfilled")
	}

	// A second run finds nothing left to do and downloads nothing.
	gets := fake.getCount("src", "uploads/tape.mp4")
	if got := newSceneBackfillWith(backfill.candidates).run(context.Background(), pairs); got != 0 {
		t.Fatalf("second run analysed %d", got)
	}
	if fake.getCount("src", "uploads/tape.mp4") != gets {
		t.Error("an up-to-date content must not be downloaded again")
	}
}

func TestSceneBackfillSkipsReplacedSourcesAndRespectsTheLimit(t *testing.T) {
	requireFfmpeg(t)
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	fake.mu.Lock()
	fake.objects["src/a.mp4"] = []byte("not the mapped bytes")
	fake.objects["src/b.mp4"] = []byte("also replaced")
	fake.mu.Unlock()
	for _, id := range []string{"sha256:aaa", "sha256:bbb"} {
		fake.put("dest", MetadataKey(id), OutputMetadata{ContentID: id, Source: MetadataSource{DurationSeconds: 1}})
	}
	a := pairArgs{
		pair:   BucketPair{Source: BucketConfig{Bucket: "src"}, Dest: BucketConfig{Bucket: "dest"}},
		cfg:    &Config{SceneThreshold: 8, SceneThumbnailThreshold: 12, MaxRuntimeSeconds: 60, Platform: PlatformLocal},
		logger: NewLogger(LevelError), sourceClient: client, destClient: client, lockTTLSeconds: 30,
	}
	backfill := newSceneBackfill(1)
	note := backfill.noter(0, BucketConfig{Bucket: "dest"})
	note(SourceObject{Key: "a.mp4"}, SourceMapping{ContentID: "sha256:aaa"})
	note(SourceObject{Key: "b.mp4"}, SourceMapping{ContentID: "sha256:bbb"})

	if got := backfill.run(context.Background(), []scheduledPair{{args: a, lock: &LockHandle{}}}); got != 0 {
		t.Fatalf("analysed = %d, want 0 for a replaced source", got)
	}
	if fake.getCount("src", "a.mp4") != 1 || fake.getCount("src", "b.mp4") != 0 {
		t.Error("the per-run limit counts the attempted download and stops there")
	}
	var md OutputMetadata
	mustDecodeFake(t, fake, "dest", MetadataKey("sha256:aaa"), &md)
	if md.Analysis != nil {
		t.Error("a replaced source must not be analysed under the old content ID")
	}
}

func newSceneBackfillWith(candidates []sceneBackfillCandidate) *sceneBackfill {
	b := newSceneBackfill(5)
	b.candidates = candidates
	return b
}

func mustDecodeFake(t *testing.T, fake *cleanupS3Fake, bucket, key string, v any) {
	t.Helper()
	fake.mu.Lock()
	body, ok := fake.objects[bucket+"/"+key]
	fake.mu.Unlock()
	if !ok {
		t.Fatalf("%s/%s not written", bucket, key)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decoding %s: %v", key, err)
	}
}

func TestSceneBackfillKeepsCandidatesPerDestinationEndpoint(t *testing.T) {
	b := newSceneBackfill(5)
	a := b.noter(0, BucketConfig{Bucket: "hls", Endpoint: "https://one.example.com"})
	c := b.noter(1, BucketConfig{Bucket: "hls", Endpoint: "https://two.example.com/"})
	again := b.noter(2, BucketConfig{Bucket: "hls", Endpoint: "https://ONE.example.com/"})
	for _, note := range []func(SourceObject, SourceMapping){a, c, again} {
		note(SourceObject{Key: "x.mp4"}, SourceMapping{ContentID: "sha256:same"})
	}
	if len(b.candidates) != 2 || b.candidates[0].pairIndex != 0 || b.candidates[1].pairIndex != 1 {
		t.Fatalf("candidates = %+v, want one per destination endpoint", b.candidates)
	}
}

func TestSceneThumbnailsPropagateRealFailuresButSkipMissingFrames(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	clip := sceneTestClip(t, dir)

	written, err := extractSceneThumbnails(context.Background(), clip, filepath.Join(dir, "past"), []int64{60_000_000}, nil, "")
	if err != nil || len(written) != 0 {
		t.Fatalf("a point past the end should just get no thumbnail: written=%v err=%v", written, err)
	}

	_, err = extractSceneThumbnails(context.Background(), filepath.Join(dir, "missing.mp4"), filepath.Join(dir, "broken"), []int64{1_000_000}, nil, "")
	if err == nil || errors.Is(err, errNoFrame) {
		t.Fatalf("an ffmpeg failure must be returned, got %v", err)
	}
}

func transcodeForTest(t *testing.T, src string) string {
	t.Helper()
	probe, err := ProbeSource(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "hls")
	if err := TranscodeToHLS(context.Background(), TranscodeOptions{Input: src, OutputDir: out, MediaTag: "t", HasAudio: probe.HasAudio,
		Ladder: computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSceneCutTimesNameTheFramePlayersShowAfterTheCut ties the two features
// together: a cut's playback time, sent back as a frame request, yields the
// first frame of the new shot, and one frame earlier yields the old shot.
func TestSceneCutTimesNameTheFramePlayersShowAfterTheCut(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	clip := sceneTestClip(t, dir)
	hls := transcodeForTest(t, clip)
	lead, err := HLSPlaybackLead(context.Background(), localHLSGetter(hls), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if lead <= 0 || lead > 0.2 {
		t.Fatalf("lead = %v, want the encoder's B-frame delay", lead)
	}
	probe, _ := ProbeSource(context.Background(), clip)
	out := filepath.Join(dir, "analysis")
	a, err := AnalyzeScenes(context.Background(), SceneOptions{
		Input: clip, ContentID: "sha256:test", DurationSeconds: probe.DurationSeconds,
		Threshold: 8, ThumbnailThreshold: 12, PlaybackLeadSeconds: lead, OutputDir: out,
	})
	if err != nil {
		t.Fatal(err)
	}

	var redToBlue *SceneCut
	for i := range a.Cuts {
		if abs64(a.Cuts[i].Ms-2002-int64(math.Round(lead*1000))) <= 1 {
			redToBlue = &a.Cuts[i]
		}
	}
	if redToBlue == nil {
		t.Fatalf("no red→blue cut shifted by the lead in %+v", a.Cuts)
	}
	if redToBlue.Thumbnail != "" {
		if _, err := os.Stat(filepath.Join(out, redToBlue.Thumbnail)); err != nil {
			t.Errorf("thumbnail %s not at its playback-time name: %v", redToBlue.Thumbnail, err)
		}
	}

	after, err := ExtractHLSFrame(context.Background(), localHLSGetter(hls), redToBlue.Ms, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	before, err := ExtractHLSFrame(context.Background(), localHLSGetter(hls), redToBlue.Ms-34, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := dominantChannel(t, after.FullPath); got != "blue" {
		t.Errorf("frame at the cut is %s, want the first blue frame", got)
	}
	if got := dominantChannel(t, before.FullPath); got != "red" {
		t.Errorf("frame one frame before the cut is %s, want the last red frame", got)
	}
}

func dominantChannel(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command(findFfmpeg(), "-v", "error", "-i", path, "-vf", "scale=1:1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-").Output()
	if err != nil || len(out) < 3 {
		t.Fatalf("decoding %s: %v", path, err)
	}
	if out[0] > out[2] {
		return "red"
	}
	return "blue"
}

func TestFfmpegProducedNothingTellsEmptyRunsFromFailures(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "none.jpg")
	written := filepath.Join(dir, "some.jpg")
	if err := os.WriteFile(written, []byte{0xFF, 0xD8}, 0o644); err != nil {
		t.Fatal(err)
	}
	exitErr := exec.Command("sh", "-c", "exit 234").Run()
	startErr := exec.Command(filepath.Join(dir, "no-such-binary")).Run()

	cases := []struct {
		name   string
		err    error
		stderr string
		out    string
		want   bool
	}{
		{"older ffmpeg: clean exit, no file", nil, "", missing, true},
		{"newer ffmpeg: no packets", exitErr, "Could not open encoder before EOF\nNothing was written into output file, because at least one of its streams received no packets.", missing, true},
		{"missing input", exitErr, "missing.mp4: No such file or directory", missing, false},
		{"binary did not start", startErr, "", missing, false},
		{"output written", exitErr, "received no packets", written, false},
	}
	for _, c := range cases {
		if got := ffmpegProducedNothing(c.err, c.stderr, c.out); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
