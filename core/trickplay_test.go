package core

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrickplayPortrait(t *testing.T) {
	requireFfmpeg(t)
	clip := makeClip(t, t.TempDir(), "phone.mp4", "color=red:size=180x320:rate=24:duration=2[r];color=blue:size=180x320:rate=24:duration=0.25[b];[r][b]concat=n=2:v=1[v]")
	hls := t.TempDir()
	if err := TranscodeToHLS(context.Background(), TranscodeOptions{Input: clip, OutputDir: hls, Ladder: []LadderRung{{"small", 180, 320, 400, 96}, {"large", 360, 640, 800, 96}}}); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	track, err := renderTrickplay(context.Background(), localHLSGetter(hls), out, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if *track != (TrickplayTrack{"trickplay/thumbnails.vtt", 2, 160, 284}) {
		t.Fatalf("track %+v", track)
	}
	vtt := string(mustRead(t, filepath.Join(out, "thumbnails.vtt")))
	if !strings.Contains(vtt, "00:00:00.000 --> 00:00:02.000\nsprite-0.jpg#xywh=0,0,160,284\n\n00:00:02.000 --> 00:00:02.250\nsprite-0.jpg#xywh=160,0,160,284") {
		t.Fatal(vtt)
	}
	im, err := jpeg.Decode(bytes.NewReader(mustRead(t, filepath.Join(out, "sprite-0.jpg"))))
	if err != nil {
		t.Fatal(err)
	}
	r1, _, b1, _ := im.At(80, 140).RGBA()
	r2, _, b2, _ := im.At(240, 140).RGBA()
	if im.Bounds().Dx() != 1600 || im.Bounds().Dy() != 2840 || r1 < 50000 || b1 > 10000 || r2 > 10000 || b2 < 50000 {
		t.Fatalf("bad tiles %v red=(%d,%d) blue=(%d,%d)", im.Bounds(), r1, b1, r2, b2)
	}
}

func TestTrickplayVTT(t *testing.T) {
	const duration = 3999123
	track := planTrickplay(hlsVariant{width: 1920, height: 1080}, duration, 2)
	if track.Interval != 4 {
		t.Fatal(track)
	}
	vtt := track.vtt(duration)
	cues := strings.Split(strings.TrimSpace(vtt), "\n\n")
	if len(cues) != 1001 || cues[0] != "WEBVTT" {
		t.Fatalf("got %d cues", len(cues)-1)
	}
	previous := "00:00:00.000"
	for i, cue := range cues[1:] {
		timing, tile, _ := strings.Cut(cue, "\n")
		start, end, ok := strings.Cut(timing, " --> ")
		if !ok || start != previous || end <= start {
			t.Fatalf("gap or overlap at %d, previous end %s: %q", i, previous, cue)
		}
		previous = end
		want := fmt.Sprintf("sprite-%d.jpg#xywh=%d,%d,160,90", i/100, 160*(i%10), 90*((i%100)/10))
		if tile != want {
			t.Fatalf("got %q, want %q", tile, want)
		}
	}
	if previous != "01:06:39.123" {
		t.Fatal(previous)
	}
	if uploadTier("trickplay/sprite-1.jpg") >= uploadTier(track.VTT) || uploadTier(track.VTT) >= uploadTier("master.m3u8") {
		t.Fatal("unsafe upload order")
	}
}

func TestTrickplayNewEncode(t *testing.T) {
	requireFfmpeg(t)
	t.Run("auto crop", func(t *testing.T) {
		md := encodeWithTrack(t, letterboxedSource(t), AutoCropOn)
		if md.AutoCrop == nil || !md.AutoCrop.Applied || md.Trickplay.TileHeight != 68 {
			t.Fatalf("crop %+v preview %+v", md.AutoCrop, md.Trickplay)
		}
	})
	t.Run("encrypted", func(t *testing.T) {
		f := newBackfillFixture(t, AutoCropOff, letterboxedSource(t), nil)
		f.a.cfg = &Config{Trickplay: true, Ladder: DefaultLadder, MaxRuntimeSeconds: 60, Platform: PlatformLocal}
		f.a.lockTTLSeconds, f.a.pair.hls = 90, testHLSKeys()
		if result, err := processSource(context.Background(), f.a, f.source); err != nil || result != outcomeTranscoded {
			t.Fatalf("encode %v %v", result, err)
		}
		m, err := ReadMapping(context.Background(), f.a.destClient, "dest", f.source.Key)
		if err != nil || m == nil {
			t.Fatalf("no mapping %v", err)
		}
		var md OutputMetadata
		mustDecodeFake(t, f.fake, "dest", MetadataKey(m.ContentID), &md)
		if md.Trickplay == nil || md.Encryption.Method != "AES-128" || !f.fake.has("dest", ByIDPrefix(m.ContentID)+md.Trickplay.VTT) {
			t.Fatalf("metadata %+v", md)
		}
	})
	t.Run("tone mapped HDR", func(t *testing.T) {
		requireFilter(t, "zscale")
		src := filepath.Join(t.TempDir(), "hdr.mkv")
		gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24", "-t", "1",
			"-vf", "zscale=tin=bt709:pin=bt709:min=bt709:t=smpte2084:p=bt2020:m=bt2020nc:npl=203,format=yuv420p10le",
			"-c:v", "ffv1", "-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", src)
		if out, err := gen.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		md := encodeWithTrack(t, mustRead(t, src), AutoCropOff)
		if !md.ToneMapped || md.Trickplay.TileHeight != 90 {
			t.Fatalf("HDR output %+v", md)
		}
	})
}

func encodeWithTrack(t *testing.T, src []byte, mode AutoCropMode) OutputMetadata {
	t.Helper()
	f := newBackfillFixture(t, mode, src, nil)
	f.a.cfg = &Config{Trickplay: true, Ladder: DefaultLadder, MaxRuntimeSeconds: 60, Platform: PlatformLocal}
	f.a.lockTTLSeconds = 90
	ctx := context.Background()
	if result, err := processSource(ctx, f.a, f.source); err != nil || result != outcomeTranscoded {
		t.Fatalf("encode %v %v", result, err)
	}
	m, err := ReadMapping(ctx, f.a.destClient, "dest", f.source.Key)
	if err != nil || m == nil {
		t.Fatalf("no mapping %v", err)
	}
	var md OutputMetadata
	mustDecodeFake(t, f.fake, "dest", MetadataKey(m.ContentID), &md)
	if md.Trickplay == nil || !f.fake.has("dest", ByIDPrefix(m.ContentID)+md.Trickplay.VTT) {
		t.Fatal("missing track")
	}
	// The first tile must match the actual rendition. This also checks the
	// expected size and catches an accidental second tone map/crop.
	dir := t.TempDir()
	frame, err := ExtractHLSFrame(ctx, bucketHLSGetter(f.a, m.ContentID), 0, dir)
	if err != nil {
		t.Fatal(err)
	}
	f.fake.mu.Lock()
	sprite := f.fake.objects["dest/"+ByIDPrefix(m.ContentID)+"trickplay/sprite-0.jpg"]
	f.fake.mu.Unlock()
	im, err := jpeg.Decode(bytes.NewReader(sprite))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := jpeg.Decode(bytes.NewReader(mustRead(t, frame.FullPath)))
	if err != nil {
		t.Fatal(err)
	}
	w, h := md.Trickplay.TileWidth, md.Trickplay.TileHeight
	if im.Bounds().Dx() != 10*w || im.Bounds().Dy() != 10*h {
		t.Fatal(im.Bounds())
	}
	var delta int64
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, _ := im.At(x, y).RGBA()
			rr, gg, bb, _ := ref.At((2*x+1)*ref.Bounds().Dx()/(2*w), (2*y+1)*ref.Bounds().Dy()/(2*h)).RGBA()
			delta += abs64(int64(r)-int64(rr)) + abs64(int64(g)-int64(gg)) + abs64(int64(b)-int64(bb))
		}
	}
	if avg := delta / int64(w*h*3*256); avg > 15 {
		t.Fatalf("preview differs from published video by %d per channel", avg)
	}
	return md
}

func TestTrickplayBackfill(t *testing.T) {
	requireFfmpeg(t)
	ctx := context.Background()
	hls := transcodeForTest(t, sceneTestClip(t, t.TempDir()))
	keys := testHLSKeys()
	const id = "sha256:film"
	enc, err := keys.prepareOutput(ctx, id, hls)
	if err != nil {
		t.Fatal(err)
	}
	f := newBackfillFixture(t, AutoCropOff, []byte("must not be read"), &OutputMetadata{Encryption: enc, EncodedAt: "original"})
	f.a.lockTTLSeconds = 90
	f.a.cfg.MaxRuntimeSeconds = 60
	b := newTrickplayBackfill(1)
	b.noter(0, f.a.pair.Dest)(f.source, f.mapping)
	pairs := []scheduledPair{{args: f.a, lock: &LockHandle{}}}
	seedHLS(t, f.fake, "dest", id, hls)
	// A missing unwrap key leaves the metadata uncommitted and retryable.
	if b.run(ctx, pairs) != 0 || f.storedMetadata(t).Trickplay != nil {
		t.Fatal("published a failed backfill")
	}
	pairs[0].args.pair.hls = keys
	if b.run(ctx, pairs) != 1 {
		t.Fatal("backfill failed")
	}
	md := f.storedMetadata(t)
	if md.Trickplay == nil || md.EncodedAt != "original" || md.Encryption == nil || *md.Encryption != *enc {
		t.Fatalf("metadata %+v", md)
	}
	if !f.fake.has("dest", ByIDPrefix(id)+"trickplay/sprite-0.jpg") || !f.fake.has("dest", ByIDPrefix(id)+md.Trickplay.VTT) {
		t.Fatal("incomplete track")
	}
	reads := f.fake.getCount("dest", MasterPlaylistKey(id))
	if b.run(ctx, pairs) != 0 || f.fake.getCount("dest", MasterPlaylistKey(id)) != reads || f.fake.getCount("src", f.source.Key) != 0 {
		t.Fatal("unexpected reprocessing")
	}
}

func TestTrickplayConfig(t *testing.T) {
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com"},"dest":{"bucket":"dst","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
	cfg, err := LoadConfig(PlatformLocal)
	if err != nil || cfg.Trickplay || cfg.TrickplayBackfill || cfg.TrickplayIntervalSeconds != 2 || cfg.TrickplayBackfillMaxPerRun != 5 {
		t.Fatal("unexpected defaults", err)
	}
	t.Setenv("TRICKPLAY", "true")
	t.Setenv("TRICKPLAY_BACKFILL", "true")
	t.Setenv("TRICKPLAY_INTERVAL_SECONDS", "3")
	t.Setenv("TRICKPLAY_BACKFILL_MAX_PER_RUN", "7")
	cfg, err = LoadConfig(PlatformLocal)
	if err != nil || !cfg.Trickplay || !cfg.TrickplayBackfill || cfg.TrickplayIntervalSeconds != 3 || cfg.TrickplayBackfillMaxPerRun != 7 {
		t.Fatal("unexpected overrides", err)
	}
	for key, value := range map[string]string{"TRICKPLAY_INTERVAL_SECONDS": "0", "TRICKPLAY_BACKFILL_MAX_PER_RUN": "NaN"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := LoadConfig(PlatformLocal); err == nil {
				t.Fatalf("accepted %s=%s", key, value)
			}
		})
	}
}
