package core

import (
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestProbeReadsColourTagsAndDolbyVisionProfile(t *testing.T) {
	cases := []struct {
		name, stream              string
		transfer, primaries       string
		dv                        int
		wantHDR, wantToneMappable bool
	}{
		{
			name:     "iPhone HLG with Dolby Vision 8.4",
			stream:   `"color_transfer":"arib-std-b67","color_primaries":"bt2020","color_space":"bt2020nc","side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":8}]`,
			transfer: TransferHLG, primaries: "bt2020", dv: 8, wantHDR: true, wantToneMappable: true,
		},
		{
			name:     "HDR10 (PQ)",
			stream:   `"color_transfer":"smpte2084","color_primaries":"bt2020","color_space":"bt2020nc"`,
			transfer: TransferPQ, primaries: "bt2020", wantHDR: true, wantToneMappable: true,
		},
		{
			name:     "Dolby Vision profile 5 is HDR but left alone",
			stream:   `"color_transfer":"smpte2084","color_primaries":"bt2020","side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":5}]`,
			transfer: TransferPQ, primaries: "bt2020", dv: 5, wantHDR: true,
		},
		{
			name:     "SDR BT.709",
			stream:   `"color_transfer":"bt709","color_primaries":"bt709","color_space":"bt709"`,
			transfer: "bt709", primaries: "bt709",
		},
		{
			name:   "untagged placeholders read as empty",
			stream: `"color_transfer":"unknown","color_primaries":"unspecified"`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := []byte(`{"streams":[{"codec_type":"video","codec_name":"hevc","width":1920,"height":1080,` + c.stream + `}],"format":{}}`)
			p, err := parseProbeOutput(raw, "x")
			if err != nil {
				t.Fatal(err)
			}
			if p.ColorTransfer != c.transfer || p.ColorPrimaries != c.primaries || p.DolbyVisionProfile != c.dv {
				t.Errorf("got transfer %q primaries %q dv %d", p.ColorTransfer, p.ColorPrimaries, p.DolbyVisionProfile)
			}
			if p.IsHDR() != c.wantHDR || p.ToneMappable() != c.wantToneMappable {
				t.Errorf("IsHDR %v ToneMappable %v, want %v %v", p.IsHDR(), p.ToneMappable(), c.wantHDR, c.wantToneMappable)
			}
			md := sourceMetadata(p)
			if md.HDR != c.wantHDR || md.ColorTransfer != c.transfer || md.DolbyVisionProfile != c.dv {
				t.Errorf("metadata source %+v", md)
			}
		})
	}
}

func filterComplexOf(t *testing.T, args []string) string {
	t.Helper()
	for i, a := range args {
		if a == "-filter_complex" {
			return args[i+1]
		}
	}
	t.Fatal("no -filter_complex")
	return ""
}

func TestSDRSourcesKeepTodaysEncodeArguments(t *testing.T) {
	ladder := computeEffectiveLadder(DefaultLadder, 1920, 1080, nil, "h264")
	base := TranscodeOptions{Input: "in", OutputDir: "out", Ladder: ladder, HasAudio: true, MediaTag: "t"}
	plain := buildHLSArgs(base)
	for _, transfer := range []string{"", "bt709", "bt2020-10", "smpte170m"} {
		opts := base
		opts.ToneMapTransfer = transfer
		if got := buildHLSArgs(opts); strings.Join(got, "\x00") != strings.Join(plain, "\x00") {
			t.Errorf("transfer %q changed the arguments:\n%v\n%v", transfer, got, plain)
		}
	}
	want := "[0:v]split=4[v0][v1][v2][v3];" +
		"[v0]scale=w=640:h=360,setsar=1[s0];[v1]scale=w=854:h=480,setsar=1[s1];" +
		"[v2]scale=w=1280:h=720,setsar=1[s2];[v3]scale=w=1920:h=1080,setsar=1[s3]"
	if fc := filterComplexOf(t, plain); fc != want {
		t.Errorf("SDR filter graph changed:\n got %s\nwant %s", fc, want)
	}
	if joined := strings.Join(plain, " "); strings.Contains(joined, "-color_trc") || strings.Contains(joined, "zscale") {
		t.Errorf("SDR args gained colour handling: %s", joined)
	}
}

func TestHDRSourcesAreToneMappedOnceBeforeTheSplit(t *testing.T) {
	ladder := computeEffectiveLadder(DefaultLadder, 2160, 3840, nil, "hevc") // portrait 4K
	crop := &CropBox{Width: 2160, Height: 3600, X: 0, Y: 120}
	for _, transfer := range []string{TransferHLG, TransferPQ} {
		args := buildHLSArgs(TranscodeOptions{Input: "in", OutputDir: "out", Ladder: ladder, Crop: crop, ToneMapTransfer: transfer})
		fc := filterComplexOf(t, args)
		top := ladder[len(ladder)-1]
		wantPrefix := "[0:v]" + crop.Filter() + "," + ToneMapFilter(transfer, top.Width, top.Height) + ",split="
		if !strings.HasPrefix(fc, wantPrefix) {
			t.Errorf("%s: filter graph\n%s\nwant prefix\n%s", transfer, fc, wantPrefix)
		}
		if n := strings.Count(fc, "tonemap=mobius"); n != 1 {
			t.Errorf("%s: tone-mapped %d times, want once", transfer, n)
		}
		if !strings.Contains(ToneMapFilter(transfer, 1, 1), "tin="+transfer) {
			t.Errorf("%s: chain does not name the input transfer", transfer)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "-color_primaries bt709 -color_trc bt709 -colorspace bt709") {
			t.Errorf("%s: output not tagged BT.709: %s", transfer, joined)
		}
	}
}

func TestNon420SourcesAreConvertedForH264Main(t *testing.T) {
	ladder := computeEffectiveLadder(DefaultLadder, 1280, 720, nil, "hevc")
	args := buildHLSArgs(TranscodeOptions{Input: "in", OutputDir: "out", Ladder: ladder, ConvertToYUV420: true})
	if fc := filterComplexOf(t, args); !strings.HasPrefix(fc, "[0:v]format=yuv420p,split=") {
		t.Errorf("filter graph %s does not convert before the split", fc)
	}
	if strings.Contains(strings.Join(args, " "), "-color_trc") {
		t.Error("an SDR conversion tagged the output")
	}
	// Tone mapping already ends in yuv420p; the flag adds nothing to it.
	both := buildHLSArgs(TranscodeOptions{Input: "in", OutputDir: "out", Ladder: ladder, ConvertToYUV420: true, ToneMapTransfer: TransferHLG})
	if fc := filterComplexOf(t, both); strings.Count(fc, "format=yuv420p") != 1 {
		t.Errorf("filter graph %s converts twice", fc)
	}
	for fmt, want := range map[string]bool{"": false, "yuv420p": false, "yuvj420p": false, "yuv420p10le": true, "yuv422p": true, "yuv422p10le": true} {
		if got := (&ProbeResult{PixFmt: fmt}).NeedsYUV420(); got != want {
			t.Errorf("NeedsYUV420(%q) = %v, want %v", fmt, got, want)
		}
	}
}

// TestTenBitAndFourTwoTwoSourcesTranscode is the 0.2.0 failure: every iPhone
// HDR clip (10-bit) and 4:2:2 camera files made libx264 exit at startup.
func TestTenBitAndFourTwoTwoSourcesTranscode(t *testing.T) {
	requireFfmpeg(t)
	ctx := context.Background()
	for _, pixFmt := range []string{"yuv420p10le", "yuv422p"} {
		t.Run(pixFmt, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.mkv")
			gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
				"-t", "1", "-c:v", "ffv1", "-pix_fmt", pixFmt, src)
			if out, err := gen.CombinedOutput(); err != nil {
				t.Fatalf("generating source: %v\n%s", err, out)
			}
			probe, err := ProbeSource(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			if probe.PixFmt != pixFmt || !probe.NeedsYUV420() {
				t.Fatalf("probed pix_fmt %q", probe.PixFmt)
			}
			ladder := computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)
			if err := TranscodeToHLS(ctx, TranscodeOptions{Input: src, OutputDir: filepath.Join(dir, "hls"), Ladder: ladder, ConvertToYUV420: probe.NeedsYUV420()}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTombstonesFromAnOlderEncoderDoNotBlock(t *testing.T) {
	current := &ErrorTombstone{SourceEtag: "e", SourceSize: 1, Attempts: 3, EncoderVersion: Version}
	if !current.Blocks("e", 1, 3) {
		t.Error("a current tombstone at the ceiling does not block")
	}
	older := &ErrorTombstone{SourceEtag: "e", SourceSize: 1, Attempts: 3, EncoderVersion: "0.2.0"}
	if older.Blocks("e", 1, 3) {
		t.Error("a 0.2.0 failure blocks the encoder that fixed it")
	}
	if older.sameAttempt("e", 1) {
		t.Error("a new failure would continue an older encoder's attempt count")
	}
	var none *ErrorTombstone
	if none.Blocks("e", 1, 1) || none.sameAttempt("e", 1) {
		t.Error("a missing tombstone blocks")
	}
}

func TestLegacyOutputStale(t *testing.T) {
	landscape := []LadderRung{{Name: "1080p", Width: 1920, Height: 1080}}
	sdr := &ProbeResult{Width: 1920, Height: 1080, ColorTransfer: "bt709"}
	portrait := &ProbeResult{Width: 1080, Height: 1920}
	hlg := &ProbeResult{Width: 1920, Height: 1080, ColorTransfer: TransferHLG}
	dv5 := &ProbeResult{Width: 1920, Height: 1080, ColorTransfer: TransferPQ, DolbyVisionProfile: 5}
	cases := []struct {
		name  string
		md    *OutputMetadata
		probe *ProbeResult
		want  bool
	}{
		{"no metadata", nil, sdr, true},
		{"0.1 letterboxed portrait", &OutputMetadata{EncoderVersion: "0.1.0", Ladder: landscape}, portrait, true},
		{"0.1 landscape SDR already right", &OutputMetadata{EncoderVersion: "0.1.0", Ladder: landscape}, sdr, false},
		{"0.1 landscape HLG", &OutputMetadata{EncoderVersion: "0.1.0", Ladder: landscape}, hlg, true},
		{"0.2 SDR is never re-encoded", &OutputMetadata{EncoderVersion: "0.2.0", Ladder: landscape}, sdr, false},
		{"0.2 portrait layout is already right", &OutputMetadata{EncoderVersion: "0.2.0", Ladder: landscape}, portrait, false},
		{"0.2 HLG needs tone mapping", &OutputMetadata{EncoderVersion: "0.2.0", Ladder: landscape}, hlg, true},
		{"tone-mapped HLG is current", &OutputMetadata{EncoderVersion: "0.3.0", Ladder: landscape, ToneMapped: true}, hlg, false},
		{"restamped HLG without tone mapping is still stale", &OutputMetadata{EncoderVersion: "0.3.0", Ladder: landscape}, hlg, true},
		{"Dolby Vision 5 is left alone", &OutputMetadata{EncoderVersion: "0.2.0", Ladder: landscape}, dv5, false},
	}
	for _, c := range cases {
		if got := legacyOutputStale(c.md, c.probe); got != c.want {
			t.Errorf("%s: stale %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSceneThumbnailsFollowTheRenditions(t *testing.T) {
	var none *OutputMetadata
	if none.SceneToneMap() != "" {
		t.Error("nil metadata tone-maps")
	}
	hdrNotMapped := &OutputMetadata{Source: MetadataSource{ColorTransfer: TransferPQ, HDR: true}}
	if hdrNotMapped.SceneToneMap() != "" {
		t.Error("an HDR output that was not tone-mapped gets tone-mapped thumbnails")
	}
	mapped := &OutputMetadata{Source: MetadataSource{ColorTransfer: TransferHLG, HDR: true}, ToneMapped: true}
	if got, want := mapped.SceneToneMap(), ToneMapFilter(TransferHLG, 0, 0); got != want || got == "" || strings.Contains(got, "w=") {
		t.Errorf("SceneToneMap %q, want %q (no resize)", got, want)
	}
}

// requireFilter skips when ffmpeg lacks a filter (Homebrew's build has no
// zscale), unless REQUIRE_FFMPEG=1: CI's and the image's ffmpeg must have it.
func requireFilter(t *testing.T, name string) {
	t.Helper()
	requireFfmpeg(t)
	out, err := exec.Command(findFfmpeg(), "-hide_banner", "-filters").Output()
	if err == nil && strings.Contains(string(out), " "+name+" ") {
		return
	}
	if os.Getenv("REQUIRE_FFMPEG") == "1" {
		t.Fatalf("ffmpeg filter %s required but missing", name)
	}
	t.Skipf("ffmpeg has no %s filter", name)
}

// meanLuma is the average Rec.601 luma of a JPEG, 0–255.
func meanLuma(t *testing.T, path string) float64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	sum := 0.0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			sum += float64(color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y)
		}
	}
	return sum / float64(b.Dx()*b.Dy())
}

// meanSaturation is the average HSV saturation of a JPEG, 0–1.
func meanSaturation(t *testing.T, path string) float64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return saturationOf(img)
}

func saturationOf(img image.Image) float64 {
	b := img.Bounds()
	sum := 0.0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			hi := math.Max(float64(r), math.Max(float64(g), float64(bl)))
			lo := math.Min(float64(r), math.Min(float64(g), float64(bl)))
			if hi > 0 {
				sum += (hi - lo) / hi
			}
		}
	}
	return sum / float64(b.Dx()*b.Dy())
}

// TestToneMappingRestoresTheSDRPicture encodes one test pattern three ways —
// SDR, and HLG and PQ (converted and tagged as a phone would) — and checks
// that the tone-mapped renditions and scene thumbnails are tagged BT.709 and
// look closer to the SDR original than the same HDR source only squeezed to
// 8 bits, which plays back flat and grey. (Encoders before 0.3.0 did not even
// get that far: libx264's Main profile refuses 10-bit frames.)
func TestToneMappingRestoresTheSDRPicture(t *testing.T) {
	requireFilter(t, "zscale")
	ctx := context.Background()
	dir := t.TempDir()
	pattern := "testsrc2=size=640x360:rate=24"

	sdrSrc := filepath.Join(dir, "sdr.mkv")
	gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-f", "lavfi", "-i", pattern, "-t", "1",
		"-c:v", "ffv1", "-pix_fmt", "yuv420p", "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", sdrSrc)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generating SDR source: %v\n%s", err, out)
	}

	// encodeHLS transcodes src and returns a frame from its top rendition.
	encodeHLS := func(name, src, transfer string) (string, *ProbeResult) {
		probe, err := ProbeSource(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, name)
		ladder := computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)
		if err := TranscodeToHLS(ctx, TranscodeOptions{Input: src, OutputDir: out, Ladder: ladder, ToneMapTransfer: transfer, ConvertToYUV420: probe.NeedsYUV420(), MediaTag: "0-3-0-test"}); err != nil {
			t.Fatal(err)
		}
		// The top rendition's init segment plus its first media segment is a
		// playable fMP4 on its own.
		rungDir := filepath.Join(out, ladder[len(ladder)-1].Name)
		inits, _ := filepath.Glob(filepath.Join(rungDir, "init*.mp4"))
		segs, _ := filepath.Glob(filepath.Join(rungDir, "seg_*.m4s"))
		if len(inits) != 1 || len(segs) == 0 {
			t.Fatalf("unexpected rendition files: %v %v", inits, segs)
		}
		sort.Strings(segs)
		head := filepath.Join(dir, name+"-head.mp4")
		var joined []byte
		for _, part := range []string{inits[0], segs[0]} {
			b, err := os.ReadFile(part)
			if err != nil {
				t.Fatal(err)
			}
			joined = append(joined, b...)
		}
		if err := os.WriteFile(head, joined, 0o644); err != nil {
			t.Fatal(err)
		}
		rendition, err := ProbeSource(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		frame := filepath.Join(dir, name+".jpg")
		if err := extractFrameJPEG(ctx, head, 0, frame, 0, 2, nil, ""); err != nil {
			t.Fatal(err)
		}
		return frame, rendition
	}

	sdrFrame, _ := encodeHLS("sdr", sdrSrc, "")
	sdrLuma, sdrSat := meanLuma(t, sdrFrame), meanSaturation(t, sdrFrame)

	for _, transfer := range []string{TransferHLG, TransferPQ} {
		t.Run(transfer, func(t *testing.T) {
			src := filepath.Join(dir, transfer+".mkv")
			gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-f", "lavfi", "-i", pattern, "-t", "1",
				"-vf", "zscale=tin=bt709:pin=bt709:min=bt709:t="+transfer+":p=bt2020:m=bt2020nc:npl=203,format=yuv420p10le",
				"-c:v", "ffv1", "-color_primaries", "bt2020", "-color_trc", transfer, "-colorspace", "bt2020nc", src)
			if out, err := gen.CombinedOutput(); err != nil {
				t.Fatalf("generating %s source: %v\n%s", transfer, err, out)
			}
			probe, err := ProbeSource(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			if !probe.ToneMappable() {
				t.Fatalf("generated source probes as %q, not HDR", probe.ColorTransfer)
			}

			mappedFrame, rendition := encodeHLS(transfer+"-mapped", src, transfer)
			if rendition.ColorTransfer != "bt709" || rendition.ColorPrimaries != "bt709" {
				t.Errorf("rendition tagged %q/%q, want bt709", rendition.ColorTransfer, rendition.ColorPrimaries)
			}
			naiveFrame, _ := encodeHLS(transfer+"-naive", src, "")

			mapped, naive := meanLuma(t, mappedFrame), meanLuma(t, naiveFrame)
			if math.Abs(mapped-sdrLuma) > 20 {
				t.Errorf("tone-mapped mean luma %.1f is far from the SDR original's %.1f", mapped, sdrLuma)
			}
			mappedSat, naiveSat := meanSaturation(t, mappedFrame), meanSaturation(t, naiveFrame)
			mappedErr := math.Abs(mapped-sdrLuma)/255 + math.Abs(mappedSat-sdrSat)
			naiveErr := math.Abs(naive-sdrLuma)/255 + math.Abs(naiveSat-sdrSat)
			t.Logf("luma sdr %.1f mapped %.1f naive %.1f; saturation sdr %.3f mapped %.3f naive %.3f", sdrLuma, mapped, naive, sdrSat, mappedSat, naiveSat)
			if mappedErr >= naiveErr {
				t.Errorf("tone mapping did not bring the picture closer to SDR (error %.3f vs %.3f untreated)", mappedErr, naiveErr)
			}

			// A scene thumbnail cut from the source matches the rendition.
			thumb := filepath.Join(dir, transfer+"-thumb.jpg")
			md := &OutputMetadata{Source: sourceMetadata(probe), ToneMapped: true}
			if err := extractFrameJPEG(ctx, src, 0, thumb, 0, 2, nil, md.SceneToneMap()); err != nil {
				t.Fatal(err)
			}
			if got := meanLuma(t, thumb); math.Abs(got-mapped) > 12 {
				t.Errorf("thumbnail luma %.1f differs from the rendition's %.1f", got, mapped)
			}
		})
	}
}
