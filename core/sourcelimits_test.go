package core

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runFfmpeg generates or inspects a test clip.
func runFfmpeg(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(findFfmpeg(), append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, stderr.String())
	}
	return out
}

// plainClip is a tiny clip without audio, ready to be remuxed.
func plainClip(t *testing.T, dir string, rate, frames int) string {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("plain-%d-%d.mp4", rate, frames))
	runFfmpeg(t, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=128x72:rate=%d", rate), "-frames:v", fmt.Sprint(frames),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-bf", "0", path)
	return path
}

// gapAfter copies a clip, moving every frame from the given one on later.
func gapAfter(t *testing.T, in, out string, frame, seconds int) {
	t.Helper()
	runFfmpeg(t, "-i", in, "-c", "copy", "-bsf:v", fmt.Sprintf("setts=ts='if(gte(N,%d),TS+%d/TB,TS)'", frame, seconds), out)
}

// unstated copies a clip to a stream-written Matroska file, which like many
// browser and screen recordings states no duration.
func unstated(t *testing.T, in, out string, extra ...string) {
	t.Helper()
	args := append([]string{"-i", in, "-c", "copy"}, extra...)
	if err := os.WriteFile(out, runFfmpeg(t, append(args, "-f", "matroska", "-")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// frameTimes lists a file's or playlist's decoded video frame times.
func frameTimes(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command(findFfprobe(), "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=pts_time", "-of", "default=nk=1:nw=1", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

func TestUsableDuration(t *testing.T) {
	for raw, want := range map[string]float64{
		"12.5": 12.5, "0.000000": 0, "": 0, "N/A": 0, "nan": 0, "inf": 0, "-inf": 0, "-3": 0, "1e999": 0, "12s": 0,
	} {
		if got := usableDuration(raw); got != want {
			t.Errorf("usableDuration(%q) = %v, want %v", raw, got, want)
		}
	}
	probe, err := parseProbeOutput([]byte(`{"streams":[{"codec_type":"video","width":64,"height":36}],"format":{"duration":"nan"}}`), "x")
	if err != nil || probe.DurationSeconds != 0 {
		t.Errorf("probe = %+v, %v; an unusable duration is an unknown one", probe, err)
	}
}

func TestOutputFrameRateLimit(t *testing.T) {
	const hour = 3600
	for _, c := range []struct {
		name    string
		frames  int
		seconds float64
		want    float64
	}{
		{"ordinary clip", 1800, 60, 240},
		{"slides for an hour", 60, hour, 240},
		{"slides for six hours", 60, 6 * hour, 60},
		{"sparse for three hours", 1000, 3 * hour, 120},
		{"sparse for a day, limit off", 1000, 24 * hour, 60},
		{"real 120 fps for five hours", 5 * hour * 120, 5 * hour, 240},
		{"real 480 fps", 4800, 10, 960},
		{"no timestamps", 100, 0, 240},
	} {
		if got := outputFrameRateLimit(c.frames, c.seconds); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%s: limit = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLoadConfigReadsMaxSourceDuration(t *testing.T) {
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://s3.example.com"},"dest":{"bucket":"dst","endpoint":"https://s3.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
	for raw, want := range map[string]int{"": 21600, "0": 0, "7200": 7200} {
		t.Setenv("MAX_SOURCE_DURATION_SECONDS", raw)
		cfg, err := LoadConfig(PlatformLocal)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.MaxSourceDurationSeconds != want {
			t.Errorf("%q: limit = %d, want %d", raw, cfg.MaxSourceDurationSeconds, want)
		}
	}
	for _, raw := range []string{"-1", "1.5", "NaN", "inf", "1e12", "6h"} {
		t.Setenv("MAX_SOURCE_DURATION_SECONDS", raw)
		if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") {
			t.Errorf("%q accepted: %v", raw, err)
		}
	}
}

func TestSourceLengthIsCheckedBeforeWork(t *testing.T) {
	requireFfmpeg(t)
	ctx, dir := context.Background(), t.TempDir()
	clip := plainClip(t, dir, 24, 96)
	stated := filepath.Join(dir, "stated.mp4")
	gapAfter(t, clip, stated, 48, 100)
	missing := filepath.Join(dir, "missing.mkv")
	unstated(t, clip, missing)
	missingLong := filepath.Join(dir, "missing-long.mkv")
	unstated(t, clip, missingLong, "-bsf:v", "setts=ts='if(gte(N,48),TS+100/TB,TS)'")

	for _, c := range []struct {
		name, path string
		limit      int
		refused    bool
	}{
		{"within the limit", clip, 4, false},
		{"stated length over", stated, 60, true},
		{"stated length under", stated, 105, false},
		{"limit off", stated, 0, false},
		{"no stated length", missing, 60, false},
		{"no stated length, frames past the limit", missingLong, 60, true},
	} {
		probe, err := probeLimitedSource(ctx, c.path, c.limit)
		if refused := err != nil; refused != c.refused {
			t.Errorf("%s: err = %v, want refused = %v", c.name, err, c.refused)
		}
		if err != nil && !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") {
			t.Errorf("%s: unclear error %v", c.name, err)
		}
		if err == nil && probe.MaxFrameRate != 240 {
			t.Errorf("%s: probe = %+v", c.name, probe)
		}
	}
}

// encodeClip encodes a source as processSource does and returns the output
// directory.
func encodeClip(t *testing.T, src string, limit int) (string, *ProbeResult) {
	t.Helper()
	ctx := context.Background()
	probe, err := probeLimitedSource(ctx, src, limit)
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := TranscodeToHLS(ctx, TranscodeOptions{
		Input: src, OutputDir: out, HasAudio: probe.HasAudio, MaxDurationSeconds: limit, MaxFrameRate: probe.MaxFrameRate,
		Ladder: computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec),
	}); err != nil {
		t.Fatal(err)
	}
	return out, probe
}

func firstRung(t *testing.T, out string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(out, "*", "index.m3u8"))
	if err != nil || len(found) == 0 {
		t.Fatalf("no renditions in %s: %v", out, err)
	}
	return filepath.Base(filepath.Dir(found[0]))
}

// A stream joined from parts restarts its timestamps, so neither its stated
// length nor its timestamps show how long it is: only the encode does.
func TestEncodeStopsAtTheLimitAndIsNotPublishedCutOff(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	part := filepath.Join(dir, "part.ts")
	runFfmpeg(t, "-i", plainClip(t, dir, 24, 96), "-c", "copy", "-f", "mpegts", part)
	body, err := os.ReadFile(part)
	if err != nil {
		t.Fatal(err)
	}
	joined := filepath.Join(dir, "joined.ts")
	if err := os.WriteFile(joined, []byte(strings.Repeat(string(body), 10)), 0o644); err != nil {
		t.Fatal(err)
	}

	// It reports the four seconds of its last part. That may be well under the
	// limit or just reach it: neither says where the recording ends.
	for _, limit := range []int{8, 4} {
		out, probe := encodeClip(t, joined, limit)
		if probe.DurationSeconds < 3.5 || probe.DurationSeconds > 4.5 {
			t.Fatalf("the joined recording reports %g seconds, want about 4", probe.DurationSeconds)
		}
		stop := encodeReadLimit(limit)
		if n := len(frameTimes(t, filepath.Join(out, firstRung(t, out), "index.m3u8"))); n < (stop-1)*24 || n > stop*24+2 {
			t.Errorf("encoded %d frames, want about %d seconds of 24 fps", n, stop)
		}
		if err := checkEncodedLength(out, firstRung(t, out), limit); err == nil || !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") {
			t.Errorf("limit %d: a cut-off encode was accepted: %v", limit, err)
		}
	}
	out, _ := encodeClip(t, joined, 60)
	if err := checkEncodedLength(out, firstRung(t, out), 60); err != nil {
		t.Errorf("a complete encode was refused: %v", err)
	}
}

// A few closely spaced frames followed by a gap make ffmpeg settle on a very
// high constant rate. The gap must not be filled at that rate.
func TestRepeatedFramesAreBounded(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	burst := filepath.Join(dir, "burst.mkv")
	gapAfter(t, plainClip(t, dir, 1000, 200), burst, 199, 10)
	out, _ := encodeClip(t, burst, 60)
	n := len(frameTimes(t, filepath.Join(out, firstRung(t, out), "index.m3u8")))
	if n < 100 || n > 11*highestFrameRate {
		t.Errorf("encoded %d frames for 10 seconds, want at most %d a second", n, highestFrameRate)
	}
}

// The limits must not move a single frame of ordinary video.
func TestLimitsLeaveOrdinaryFrameTimingAlone(t *testing.T) {
	requireFfmpeg(t)
	ctx, dir := context.Background(), t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	clip := plainClip(t, dir, 30, 90)
	runFfmpeg(t, "-i", clip, "-c", "copy", path("film.mov"))
	runFfmpeg(t, "-i", clip, "-c", "copy", "-video_track_timescale", "90000", "-bsf:v", "setts=ts='(N*3000+mod(N*7919,900))/90000/TB'", path("phone.mp4"))
	runFfmpeg(t, "-i", clip, "-c", "copy", "-bsf:v", "setts=ts='(N*200+mod(N*7919,150))/1000/TB'", path("screen.mkv"))
	runFfmpeg(t, "-i", plainClip(t, dir, 1, 4), "-c", "copy", "-bsf:v", "setts=ts='N*5/TB'", path("slides.mp4"))
	unstated(t, clip, path("recorder.webm.mkv"))

	for _, src := range []string{clip, path("film.mov"), path("phone.mp4"), path("screen.mkv"), path("slides.mp4"), path("recorder.webm.mkv"), plainClip(t, dir, 240, 240)} {
		limited, probe := encodeClip(t, src, 21600)
		plain := t.TempDir()
		if err := TranscodeToHLS(ctx, TranscodeOptions{Input: src, OutputDir: plain,
			Ladder: computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)}); err != nil {
			t.Fatal(err)
		}
		rung := firstRung(t, plain)
		want := frameTimes(t, filepath.Join(plain, rung, "index.m3u8"))
		got := frameTimes(t, filepath.Join(limited, rung, "index.m3u8"))
		if len(want) < 4 || strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: %d frames with the limits, %d without, or at other times", filepath.Base(src), len(got), len(want))
		}
	}
}

// manifestSources writes files that name another file or URL instead of
// holding video themselves.
func manifestSources(t *testing.T, dir, url string) map[string]string {
	t.Helper()
	segment := filepath.Join(dir, "segment.ts")
	runFfmpeg(t, "-i", plainClip(t, dir, 24, 48), "-c", "copy", "-f", "mpegts", segment)
	dash := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"><Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1000" codecs="avc1.42c00a" width="128" height="72"><BaseURL>` + url + `/clip.mp4</BaseURL><SegmentBase indexRange="0-10"><Initialization range="0-10"/></SegmentBase></Representation></AdaptationSet></Period></MPD>`
	out := map[string]string{}
	for name, body := range map[string]string{
		"hls":    "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsegment.ts\n#EXT-X-ENDLIST\n",
		"concat": "ffconcat version 1.0\nfile segment.ts\n",
		"dash":   dash,
	} {
		out[name] = filepath.Join(dir, name)
		if err := os.WriteFile(out[name], []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestManifestsAreNotSources(t *testing.T) {
	requireFfmpeg(t)
	ctx, dir := context.Background(), t.TempDir()
	for name, src := range manifestSources(t, dir, "http://127.0.0.1:9") {
		for step, open := range map[string]func() error{
			"probe":       func() error { _, err := ProbeSource(ctx, src); return err },
			"timeline":    func() error { _, _, err := measureTimeline(ctx, src); return err },
			"crop":        func() error { _, err := DetectAutoCrop(ctx, src, 128, 72, 0); return err },
			"fingerprint": func() error { _, err := FingerprintVideo(ctx, src, 2, 0); return err },
			"scenes": func() error {
				_, err := AnalyzeScenes(ctx, SceneOptions{Input: src, Threshold: 8, ThumbnailThreshold: 12, OutputDir: t.TempDir()})
				return err
			},
			"frame": func() error {
				return extractFrameJPEG(ctx, src, 0, filepath.Join(t.TempDir(), "f.jpg"), 0, 5, nil, "")
			},
			"transcode": func() error {
				return TranscodeToHLS(ctx, TranscodeOptions{Input: src, OutputDir: t.TempDir(), Ladder: []LadderRung{{"360p", 128, 72, 100, 64}}})
			},
		} {
			if err := open(); err == nil {
				t.Errorf("%s accepted a %s manifest as video", step, name)
			}
		}
	}
}

// Every ffmpeg and ffprobe input goes through the helpers that limit what it
// may open.
func TestEveryInputIsRestricted(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if file != "sourcelimits.go" && strings.Contains(string(body), `"-i"`) {
			t.Errorf("%s passes -i itself; use sourceInput or restrictedInput", file)
		}
		runs := strings.Count(string(body), "findFfmpeg(),") + strings.Count(string(body), "findFfprobe(),")
		inputs := strings.Count(string(body), "sourceInput(") + strings.Count(string(body), "restrictedInput(") + strings.Count(string(body), "buildHLSArgs(opts)")
		if runs > inputs {
			t.Errorf("%s runs ffmpeg or ffprobe %d times with %d restricted inputs", file, runs, inputs)
		}
	}
}

// The backfill checks work from a temporary local copy: whatever a source
// holds, ffmpeg opens nothing over the network, and the copy is removed.
func TestBackfillChecksReadALocalCopy(t *testing.T) {
	requireFfmpeg(t)
	ctx := context.Background()
	var opened atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		opened.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	sources := manifestSources(t, t.TempDir(), other.URL)
	manifest, err := os.ReadFile(sources["dash"])
	if err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)

	for _, body := range [][]byte{manifest, letterboxedSource(t)} {
		for _, md := range []*OutputMetadata{nil, {EncoderVersion: "0.1.0"}} {
			f := newBackfillFixture(t, AutoCropDetect, body, md)
			f.a.cfg.ReencodeBelowVersion = Version
			f.mapping.EncoderVersion = "0.1.0"
			_, legacyErr := legacyOutputNeedsReencode(ctx, f.a, f.source, f.mapping)
			_, cropErr := measureMappedSource(ctx, f.a, f.source.Key)
			if refused := legacyErr != nil && cropErr != nil; refused != (string(body) == string(manifest)) {
				t.Errorf("legacy check: %v; crop check: %v", legacyErr, cropErr)
			}
			if n := f.fake.getCount("src", f.source.Key); n != 2 {
				t.Errorf("source read %d times for two checks", n)
			}
		}
	}
	if n := opened.Load(); n != 0 {
		t.Errorf("%d requests made for what a source named", n)
	}
	left, err := os.ReadDir(temp)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range left {
		if strings.HasPrefix(entry.Name(), "legacy-check-") || strings.HasPrefix(entry.Name(), "autocrop-") {
			t.Errorf("temporary copy left behind: %s", entry.Name())
		}
	}
}

// Content whose recorded length is over the limit keeps its output, and is not
// downloaded again on every sweep to find that out.
func TestBackfillsSkipLongContentWithoutDownloading(t *testing.T) {
	ctx := context.Background()
	f := newBackfillFixture(t, AutoCropOn, []byte("not read"), &OutputMetadata{EncoderVersion: "0.1.0", Source: MetadataSource{DurationSeconds: 7201}})
	f.a.cfg.MaxSourceDurationSeconds = 7200
	f.a.cfg.ReencodeBelowVersion = Version
	if stale, err := legacyOutputNeedsReencode(ctx, f.a, f.source, f.mapping); stale || err != nil {
		t.Errorf("legacy check: stale=%v err=%v", stale, err)
	}
	if stale, _, err := autoCropBackfillNeedsReencode(ctx, f.a, f.source, f.mapping); stale || err != nil {
		t.Errorf("crop check: stale=%v err=%v", stale, err)
	}
	measured := newBackfillFixture(t, AutoCropOn, []byte("not read"), &OutputMetadata{Source: MetadataSource{DurationSeconds: 7201},
		AutoCrop: &AutoCropResult{DetectorVersion: AutoCropDetectorVersion, Crop: &CropBox{0, 44, 640, 272}}})
	measured.a.cfg.MaxSourceDurationSeconds = 7200
	if stale, _, err := autoCropBackfillNeedsReencode(ctx, measured.a, measured.source, measured.mapping); stale || err != nil {
		t.Errorf("measured content: stale=%v err=%v, want its output kept", stale, err)
	}
	for _, b := range []*analysisBackfill{newSceneBackfill(5), newTrickplayBackfill(5)} {
		if done, attempted, err := b.analyse(ctx, f.a, backfillCandidate{sourceKey: f.source.Key, contentID: f.mapping.ContentID}); done || attempted || err != nil {
			t.Errorf("%s: done=%v attempted=%v err=%v", b.purpose, done, attempted, err)
		}
	}
	if n := f.fake.getCount("src", f.source.Key); n != 0 {
		t.Errorf("source downloaded %d times", n)
	}
	if got := f.storedStamp(t); got != "<none>" {
		t.Errorf("mapping stamped %q: raising the limit must check it again", got)
	}
}

func TestTrickplayRefusesALongerStreamThanTheLimit(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:100,\nseg_0.m4s\n"
	get := func(_ context.Context, rel string) ([]byte, error) {
		if rel == "master.m3u8" {
			return []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=128x72\n360p/index.m3u8\n"), nil
		}
		return []byte(playlist), nil
	}
	if _, err := renderTrickplay(context.Background(), get, t.TempDir(), 2, 60); err == nil || !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") {
		t.Errorf("err = %v", err)
	}
}

// The whole pipeline: ordinary sources are published, one over the limit fails
// with nothing written for it, and its output never appears.
func TestProcessSourceAppliesTheLimit(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	clip := plainClip(t, dir, 24, 72)
	runFfmpeg(t, "-i", clip, "-f", "lavfi", "-i", "sine=frequency=440", "-t", "3", "-c:v", "copy", "-c:a", "aac", path("sound.mp4"))
	runFfmpeg(t, "-i", path("sound.mp4"), "-c", "copy", path("film.mov"))
	runFfmpeg(t, "-i", clip, "-c", "copy", "-bsf:v", "setts=ts='(N*42+mod(N*7919,30))/1000/TB'", path("variable.mp4"))
	unstated(t, clip, path("recorder.mkv"))
	gapAfter(t, clip, path("nearly-too-long.mp4"), 36, 50)
	gapAfter(t, clip, path("too-long.mp4"), 36, 100)

	for _, name := range []string{"sound.mp4", "film.mov", "variable.mp4", "recorder.mkv", "nearly-too-long.mp4", "too-long.mp4", filepath.Base(clip)} {
		body, err := os.ReadFile(path(name))
		if err != nil {
			t.Fatal(err)
		}
		f := newBackfillFixture(t, AutoCropDetect, body, nil)
		f.a.cfg.Ladder, f.a.cfg.MaxSourceDurationSeconds = DefaultLadder, 60
		f.a.cfg.MaxRuntimeSeconds, f.a.lockTTLSeconds = 60, 90
		outcome, err := processSource(context.Background(), f.a, f.source)
		m, readErr := ReadMapping(context.Background(), f.a.destClient, "dest", f.source.Key)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if name == "too-long.mp4" {
			if err == nil || !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") || m != nil {
				t.Errorf("%s: err=%v mapping=%+v", name, err, m)
			}
			continue
		}
		if err != nil || outcome != outcomeTranscoded || m == nil {
			t.Errorf("%s: outcome=%v err=%v mapping=%+v", name, outcome, err, m)
		}
	}
}

// Running out of budget counts against a source that had the run to itself,
// and against nothing else.
func TestBudgetExhaustionCountsOnlyWithAFullBudget(t *testing.T) {
	const key = "videos/first.mp4"
	untilStopped := func(ctx context.Context) (processOutcome, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	for _, c := range []struct {
		name    string
		process sourceProcessor
		counted bool
	}{
		{"whole budget", func(ctx context.Context, _ pairArgs, _ SourceObject) (processOutcome, error) {
			return untilStopped(ctx)
		}, true},
		{"started late", func(ctx context.Context, a pairArgs, _ SourceObject) (processOutcome, error) {
			if a.pair.Name == "b" {
				time.Sleep(300 * time.Millisecond)
				return outcomeCached, nil
			}
			return untilStopped(ctx)
		}, false},
		{"output already plays", func(ctx context.Context, _ pairArgs, _ SourceObject) (processOutcome, error) {
			_, err := untilStopped(ctx)
			return outcomeCached, err
		}, false},
		{"finished at the last moment", func(ctx context.Context, _ pairArgs, _ SourceObject) (processOutcome, error) {
			<-ctx.Done()
			return outcomeTranscoded, nil
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts, f := schedulerFixture(t)
			opts.Config.ErrorTombstones, opts.Config.TombstoneMaxAttempts = true, 3
			opts.Config.MaxRuntimeSeconds, opts.Config.BudgetMultiplier = 1, 1
			if c.counted {
				opts.Config.MaxRuntimeSeconds = 4 // a slow test machine must still count as an early start
			}
			// A second attempt adds to the first.
			for attempt := 1; attempt <= 2; attempt++ {
				for k := range f.locks {
					if !strings.Contains(k, "/errors/") {
						delete(f.locks, k) // start both runs at the same place
					}
				}
				next := 0
				if c.name == "started late" {
					next = 1
				}
				sum := runScheduled(context.Background(), opts, &next, c.process, false)
				a := pairArgs{pair: opts.Config.Pairs[0], destClient: NewS3Client(opts.Config.Pairs[0].Dest)}
				tomb, err := ReadTombstone(context.Background(), a.destClient, a.pair.Dest.Bucket, key)
				if err != nil {
					t.Fatal(err)
				}
				if !c.counted {
					if tomb != nil || sum.Failed != 0 {
						t.Fatalf("counted: %+v, summary %+v", tomb, sum)
					}
					continue
				}
				if tomb == nil || tomb.Attempts != attempt || sum.Failed != 1 || !strings.Contains(tomb.Error, "budget") {
					t.Fatalf("attempt %d: tombstone %+v, summary %+v", attempt, tomb, sum)
				}
			}
		})
	}
}

// Once a re-encode has failed as often as allowed, the content keeps playing
// and its source is not downloaded for a check on every sweep.
func TestTombstonedContentIsNotCheckedAgain(t *testing.T) {
	ctx := context.Background()
	for _, threshold := range []string{"", Version} {
		f := newBackfillFixture(t, AutoCropOn, []byte("not read"), &OutputMetadata{EncoderVersion: "0.1.0"})
		f.a.cfg.ErrorTombstones, f.a.cfg.TombstoneMaxAttempts, f.a.cfg.ReencodeBelowVersion = true, 3, threshold
		f.mapping.EncoderVersion = "0.1.0"
		f.fake.put("dest", MappingKey(f.source.Key), f.mapping)
		f.fake.put("dest", TombstoneKey(f.source.Key), ErrorTombstone{SourceKey: f.source.Key, SourceEtag: f.source.ETag, SourceSize: f.source.Size, Attempts: 3, EncoderVersion: Version})
		if outcome, err := processSource(ctx, f.a, f.source); err != nil || outcome != outcomeCached {
			t.Errorf("threshold %q: outcome=%v err=%v", threshold, outcome, err)
		}
		if n := f.fake.getCount("src", f.source.Key); n != 0 {
			t.Errorf("threshold %q: source downloaded %d times", threshold, n)
		}
	}
}
