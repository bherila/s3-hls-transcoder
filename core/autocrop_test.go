package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestParseAutoCropMode(t *testing.T) {
	for raw, want := range map[string]AutoCropMode{
		"": AutoCropOff, "off": AutoCropOff, " OFF ": AutoCropOff,
		"detect": AutoCropDetect, "Detect": AutoCropDetect, "on": AutoCropOn,
	} {
		got, err := ParseAutoCropMode(raw)
		if err != nil || got != want {
			t.Errorf("ParseAutoCropMode(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"true", "1", "yes", "auto"} {
		if _, err := ParseAutoCropMode(raw); err == nil {
			t.Errorf("ParseAutoCropMode(%q) accepted", raw)
		}
	}
}

func TestAutoCropStamp(t *testing.T) {
	if autoCropStamp(AutoCropOff) != "" || autoCropStamp("") != "" {
		t.Error("off must not stamp")
	}
	if autoCropStamp(AutoCropDetect) == autoCropStamp(AutoCropOn) {
		t.Error("detect and on must stamp differently, so switching to on re-checks")
	}
	if !strings.HasSuffix(autoCropStamp(AutoCropOn), "/1") {
		t.Errorf("stamp %q lacks the detector version", autoCropStamp(AutoCropOn))
	}
}

func TestParseCropdetect(t *testing.T) {
	printed := `frame:0    pts:0       pts_time:0
lavfi.cropdetect.x1=0
lavfi.cropdetect.x2=1279
lavfi.cropdetect.y1=92
lavfi.cropdetect.y2=627
lavfi.cropdetect.w=1280
lavfi.cropdetect.h=536
lavfi.cropdetect.x=0
lavfi.cropdetect.y=92
lavfi.cropdetect.limit=0.094118
frame:1    pts:15360   pts_time:1
lavfi.cropdetect.x1=1279
lavfi.cropdetect.x2=0
lavfi.cropdetect.y1=719
lavfi.cropdetect.y2=0
frame:2    pts:30720   pts_time:2
lavfi.cropdetect.x1=0
lavfi.cropdetect.x2=1279
`
	got := parseCropdetect([]byte(printed))
	want := []cropSample{{0, 92, 1279, 627}, {1279, 719, 0, 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseCropdetect = %+v, want %+v (incomplete frame 2 skipped)", got, want)
	}
	if got[0].empty() || !got[1].empty() {
		t.Error("empty() misclassified a frame")
	}
	if parseCropdetect(nil) != nil {
		t.Error("no output must give no samples")
	}
}

func repeatSample(s cropSample, n int) []cropSample {
	out := make([]cropSample, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestDecideCrop(t *testing.T) {
	blank := cropSample{1279, 719, 0, 0}
	cases := []struct {
		name    string
		samples []cropSample
		w, h    int
		want    *CropBox
	}{
		{"letterbox", repeatSample(cropSample{0, 92, 1279, 627}, 6), 1280, 720, &CropBox{0, 92, 1280, 536}},
		{"pillarbox", repeatSample(cropSample{160, 0, 1119, 719}, 6), 1280, 720, &CropBox{160, 0, 960, 720}},
		{"windowbox", repeatSample(cropSample{160, 92, 1119, 627}, 6), 1280, 720, &CropBox{160, 92, 960, 536}},
		{"no bars", repeatSample(cropSample{0, 0, 1279, 719}, 6), 1280, 720, nil},
		{"too few frames with a picture", append(repeatSample(cropSample{0, 92, 1279, 627}, 4), repeatSample(blank, 10)...), 1280, 720, nil},
		{"black frames are ignored", append(repeatSample(cropSample{0, 92, 1279, 627}, 5), repeatSample(blank, 10)...), 1280, 720, &CropBox{0, 92, 1280, 536}},
		{"one full frame keeps the whole frame", append(repeatSample(cropSample{0, 92, 1279, 627}, 9), cropSample{0, 0, 1279, 719}), 1280, 720, nil},
		{"union of differing frames", append(repeatSample(cropSample{0, 100, 1279, 619}, 5), cropSample{0, 92, 1279, 600}, cropSample{0, 120, 1279, 627}), 1280, 720, &CropBox{0, 92, 1280, 536}},
		{"odd edges round outward", repeatSample(cropSample{0, 45, 639, 314}, 5), 640, 360, &CropBox{0, 44, 640, 272}},
		{"thin bars are left alone", repeatSample(cropSample{0, 6, 1279, 713}, 5), 1280, 720, nil},
		{"bar under 2% is left alone", repeatSample(cropSample{0, 20, 3839, 2139}, 5), 3840, 2160, nil},
		{"only the wide side is trimmed", repeatSample(cropSample{0, 4, 1279, 627}, 5), 1280, 720, &CropBox{0, 0, 1280, 628}},
		{"implausibly little picture", repeatSample(cropSample{0, 340, 1279, 379}, 5), 1280, 720, nil},
		{"odd frame size", repeatSample(cropSample{0, 50, 853, 429}, 5), 855, 481, &CropBox{0, 50, 854, 380}},
		{"out-of-range values are clamped", repeatSample(cropSample{-4, 92, 1300, 627}, 5), 1280, 720, &CropBox{0, 92, 1280, 536}},
		{"no frame size", repeatSample(cropSample{0, 92, 1279, 627}, 5), 0, 0, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := decideCrop(c.samples, c.w, c.h)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("decideCrop = %+v, want %+v", got, c.want)
			}
			if got != nil && (got.X%2 != 0 || got.Y%2 != 0 || got.Width%2 != 0 || got.Height%2 != 0) {
				t.Errorf("crop %+v is not even", got)
			}
			if got != nil && (got.X+got.Width > c.w || got.Y+got.Height > c.h) {
				t.Errorf("crop %+v leaves the %dx%d frame", got, c.w, c.h)
			}
		})
	}
}

func TestCropBoxFilter(t *testing.T) {
	if got := (CropBox{X: 0, Y: 92, Width: 1280, Height: 536}).Filter(); got != "crop=1280:536:0:92" {
		t.Errorf("Filter() = %q", got)
	}
}

func TestCroppedDisplaySize(t *testing.T) {
	box := CropBox{X: 0, Y: 60, Width: 720, Height: 360}
	// Anamorphic 720x480 stored, displayed 854x480.
	if w, h := croppedDisplaySize(box, 720, 480, 854, 480); w != 854 || h != 360 {
		t.Errorf("anamorphic = %dx%d, want 854x360", w, h)
	}
	if w, h := croppedDisplaySize(box, 720, 480, 720, 480); w != 720 || h != 360 {
		t.Errorf("square pixels = %dx%d, want 720x360", w, h)
	}
}

func TestCroppedLadderKeepsEachRungsScale(t *testing.T) {
	ladder := computeEffectiveLadder(DefaultLadder, 1920, 1080, nil, "h264")
	got := croppedLadder(ladder, 1920, 1080, 1920, 804)
	if len(got) != len(ladder) {
		t.Fatalf("rungs = %d, want %d", len(got), len(ladder))
	}
	top := got[len(got)-1]
	if top.Width != 1920 || top.Height != 804 {
		t.Errorf("top rung = %dx%d, want 1920x804 (the film keeps full resolution)", top.Width, top.Height)
	}
	for i, r := range got {
		if r.Name != ladder[i].Name || r.VideoBitrateKbps != ladder[i].VideoBitrateKbps {
			t.Errorf("rung %d renamed or re-rated: %+v vs %+v", i, r, ladder[i])
		}
		if r.Width%2 != 0 || r.Height%2 != 0 || r.Width > 1920 || r.Height > 804 {
			t.Errorf("rung %d size %dx%d", i, r.Width, r.Height)
		}
		if r.Width != ladder[i].Width {
			t.Errorf("rung %d width changed by a top/bottom crop: %d vs %d", i, r.Width, ladder[i].Width)
		}
	}
}

func TestBuildHLSArgsCropsBeforeSplit(t *testing.T) {
	args := buildHLSArgs(TranscodeOptions{
		Input: "in.mp4", OutputDir: "out", MediaTag: "t",
		Ladder: []LadderRung{{Name: "360", Width: 640, Height: 268, VideoBitrateKbps: 800, AudioBitrateKbps: 96}},
		Crop:   &CropBox{X: 0, Y: 92, Width: 1280, Height: 536},
	})
	graph := args[indexOf(args, "-filter_complex")+1]
	if !strings.HasPrefix(graph, "[0:v]crop=1280:536:0:92,split=1[v0];") {
		t.Errorf("filter graph %q does not crop before splitting", graph)
	}
	plain := buildHLSArgs(TranscodeOptions{
		Input: "in.mp4", OutputDir: "out", MediaTag: "t",
		Ladder: []LadderRung{{Name: "360", Width: 640, Height: 360, VideoBitrateKbps: 800, AudioBitrateKbps: 96}},
	})
	if g := plain[indexOf(plain, "-filter_complex")+1]; strings.Contains(g, "crop") {
		t.Errorf("uncropped graph %q crops", g)
	}
}

func indexOf(args []string, s string) int {
	for i, a := range args {
		if a == s {
			return i
		}
	}
	return -1
}

func TestLoadConfigAutoCrop(t *testing.T) {
	pairs := `[
		{"source":{"bucket":"src-a","endpoint":"https://r2.example.com"},"dest":{"bucket":"dest-a","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"},
		{"source":{"bucket":"src-b","endpoint":"https://r2.example.com"},"dest":{"bucket":"dest-b","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk","autoCrop":"off"}
	]`
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", pairs)

	t.Setenv("AUTO_CROP", "")
	t.Setenv("AUTO_CROP_BACKFILL", "")
	cfg, err := LoadConfig(PlatformLocal)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoCrop != AutoCropOff || cfg.Pairs[0].AutoCrop != AutoCropOff || cfg.AutoCropBackfill {
		t.Errorf("default = %q / %q / backfill %v, want off", cfg.AutoCrop, cfg.Pairs[0].AutoCrop, cfg.AutoCropBackfill)
	}

	t.Setenv("AUTO_CROP", "on")
	t.Setenv("AUTO_CROP_BACKFILL", "true")
	if cfg, err = LoadConfig(PlatformLocal); err != nil {
		t.Fatal(err)
	}
	if cfg.Pairs[0].AutoCrop != AutoCropOn {
		t.Errorf("pair without autoCrop = %q, want the AUTO_CROP default", cfg.Pairs[0].AutoCrop)
	}
	if cfg.Pairs[1].AutoCrop != AutoCropOff {
		t.Errorf("pair autoCrop off = %q, want off", cfg.Pairs[1].AutoCrop)
	}
	if !cfg.AutoCropBackfill {
		t.Error("AUTO_CROP_BACKFILL=true not read")
	}

	t.Setenv("AUTO_CROP", "yes")
	if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "AUTO_CROP") {
		t.Errorf("invalid AUTO_CROP: %v", err)
	}

	t.Setenv("AUTO_CROP", "")
	t.Setenv("BUCKETS_CONFIG", strings.Replace(pairs, `"autoCrop":"off"`, `"autoCrop":"maybe"`, 1))
	if _, err := LoadConfig(PlatformLocal); err == nil || !strings.Contains(err.Error(), "autoCrop") {
		t.Errorf("invalid per-pair autoCrop: %v", err)
	}
}

// makeClip encodes the [v] output of filterComplex as H.264 with a keyframe
// every 12 frames (half a second at 24fps) unless extra overrides it.
func makeClip(t *testing.T, dir, name, filterComplex string, extra ...string) string {
	t.Helper()
	out := filepath.Join(dir, name)
	args := []string{"-loglevel", "error", "-y", "-filter_complex", filterComplex, "-map", "[v]",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "12"}
	args = append(append(args, extra...), out)
	if b, err := exec.Command(findFfmpeg(), args...).CombinedOutput(); err != nil {
		t.Fatalf("generating %s: %v\n%s", name, err, b)
	}
	return out
}

func TestDetectAutoCropWithFfmpeg(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	const pic = "testsrc2=size=%s:rate=24:duration=4"
	letterbox := makeClip(t, dir, "letterbox.mp4", strings.Replace(pic, "%s", "640x272", 1)+",pad=640:360:0:44:black[v]")
	pillar := makeClip(t, dir, "pillar.mp4", strings.Replace(pic, "%s", "480x360", 1)+",pad=640:360:80:0:black[v]")
	full := makeClip(t, dir, "full.mp4", strings.Replace(pic, "%s", "640x360", 1)+"[v]")
	fadeIn := makeClip(t, dir, "fade-in.mp4",
		"color=black:size=640x360:rate=24:duration=1[b];"+strings.Replace(pic, "%s", "640x272", 1)+",pad=640:360:0:44:black[p];[b][p]concat=n=2:v=1[v]")
	allBlack := makeClip(t, dir, "black.mp4", "color=black:size=640x360:rate=24:duration=4[v]")
	short := makeClip(t, dir, "short.mp4", "testsrc2=size=640x272:rate=24:duration=1,pad=640:360:0:44:black[v]", "-g", "250")
	rotated := filepath.Join(dir, "rotated.mp4")
	if b, err := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-display_rotation", "90", "-i", letterbox, "-c", "copy", rotated).CombinedOutput(); err != nil {
		t.Fatalf("rotating: %v\n%s", err, b)
	}

	cases := []struct {
		name, input string
		want        *CropBox
	}{
		{"letterbox", letterbox, &CropBox{0, 44, 640, 272}},
		{"pillarbox", pillar, &CropBox{80, 0, 480, 360}},
		{"full frame", full, nil},
		{"black lead-in is ignored", fadeIn, &CropBox{0, 44, 640, 272}},
		{"all black", allBlack, nil},
		{"one keyframe falls back to sampled frames", short, &CropBox{0, 44, 640, 272}},
		{"rotated: crop is in upright pixels", rotated, &CropBox{44, 0, 272, 640}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probe, err := ProbeSource(context.Background(), c.input)
			if err != nil {
				t.Fatal(err)
			}
			res, err := DetectAutoCrop(context.Background(), c.input, probe.FrameWidth, probe.FrameHeight, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if res.Samples < cropMinSamples && c.want != nil {
				t.Errorf("only %d samples", res.Samples)
			}
			if !reflect.DeepEqual(res.Crop, c.want) {
				t.Errorf("crop = %+v, want %+v (frame %dx%d, %d samples)", res.Crop, c.want, res.FrameWidth, res.FrameHeight, res.Samples)
			}
		})
	}
}

// TestTranscodeToHLSWithCrop encodes a letterboxed clip through the same steps
// the orchestrator takes and checks the bars are gone from the output.
func TestTranscodeToHLSWithCrop(t *testing.T) {
	requireFfmpeg(t)
	dir := t.TempDir()
	src := makeClip(t, dir, "letterbox.mp4", "testsrc2=size=640x272:rate=24:duration=3,pad=640:360:0:44:black[v]")
	probe, err := ProbeSource(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	res, err := DetectAutoCrop(context.Background(), src, probe.FrameWidth, probe.FrameHeight, dir)
	if err != nil || res.Crop == nil {
		t.Fatalf("detect: %+v, %v", res, err)
	}
	ladder := computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)
	cw, ch := croppedDisplaySize(*res.Crop, probe.FrameWidth, probe.FrameHeight, probe.Width, probe.Height)
	ladder = croppedLadder(ladder, probe.Width, probe.Height, cw, ch)

	out := filepath.Join(dir, "hls")
	if err := TranscodeToHLS(context.Background(), TranscodeOptions{
		Input: src, OutputDir: out, Ladder: ladder, MediaTag: "0-2-0-test", Crop: res.Crop,
	}); err != nil {
		t.Fatal(err)
	}
	master, _ := os.ReadFile(filepath.Join(out, "master.m3u8"))
	if m := regexp.MustCompile(`RESOLUTION=(\d+x\d+)`).FindStringSubmatch(string(master)); m == nil || m[1] != "640x272" {
		t.Fatalf("master resolution %v, want 640x272\n%s", m, master)
	}

	// The encoded picture has no bars left to find.
	segments, _ := filepath.Glob(filepath.Join(out, ladder[0].Name, "*.m4s"))
	init, _ := filepath.Glob(filepath.Join(out, ladder[0].Name, "*.mp4"))
	if len(segments) == 0 || len(init) != 1 {
		t.Fatalf("rendition files: init %v, segments %v", init, segments)
	}
	joined := filepath.Join(dir, "rendition.mp4")
	var buf []byte
	for _, f := range append(init, segments...) {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		buf = append(buf, b...)
	}
	if err := os.WriteFile(joined, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := DetectAutoCrop(context.Background(), joined, 640, 272, dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.Crop != nil {
		t.Errorf("output still has bars: %+v", again.Crop)
	}
}
