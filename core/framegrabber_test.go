package core

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestParseMasterPlaylistPicksTheHighestResolution(t *testing.T) {
	master := []byte(`#EXTM3U
#EXT-X-VERSION:7
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2"
360p/index_t.m3u8

#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,CODECS="avc1.4d401f"
720p/index_t.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720
720p-low/index.m3u8
`)
	variants := parseMasterPlaylist(master)
	if len(variants) != 3 || variants[0].width != 640 || variants[0].bandwidth != 900000 {
		t.Fatalf("variants = %+v", variants)
	}
	best, ok := bestVariant(variants)
	if !ok || best.uri != "720p/index_t.m3u8" {
		t.Fatalf("best = %+v", best)
	}
	if _, ok := bestVariant(nil); ok {
		t.Error("no variants should report none")
	}
}

func TestParseMediaPlaylistTracksSegmentStarts(t *testing.T) {
	media := parseMediaPlaylist([]byte(`#EXTM3U
#EXT-X-MAP:URI="init_t.mp4"
#EXTINF:6.006000,
seg_t_00000.m4s
#EXTINF:6.006000,
seg_t_00001.m4s
#EXTINF:1.988000,
seg_t_00002.m4s
#EXT-X-ENDLIST`))
	if media.initURI != "init_t.mp4" || len(media.segments) != 3 || media.segments[2].start != 12.012 {
		t.Fatalf("media = %+v", media)
	}
	around, ok := segmentsAround(media, 6.5, 0.067)
	if !ok || len(around) != 3 || around[0].uri != "seg_t_00000.m4s" || around[2].uri != "seg_t_00002.m4s" {
		t.Fatalf("around 6.5s = %+v", around)
	}
	if first, ok := segmentsAround(media, 0, 0.067); !ok || len(first) != 2 {
		t.Fatalf("around the start = %+v", first)
	}
	// B-frame delay can put the last frame just past the playlist's end.
	if last, ok := segmentsAround(media, 14.05, 0.067); !ok || len(last) != 2 || last[1].uri != "seg_t_00002.m4s" {
		t.Fatalf("just past the end = %+v", last)
	}
	if _, ok := segmentsAround(media, 15.1, 0.067); ok {
		t.Error("well past the end should report none")
	}
}

func TestSegmentsAroundUsesMeasuredPlaybackLead(t *testing.T) {
	media := hlsMedia{segments: []hlsSegment{{uri: "last.m4s", start: 0, duration: 10}}}
	for _, tc := range []struct {
		name       string
		time, lead float64
		want       bool
	}{
		{"low frame rate last frame", 11, 2, true},
		{"end of measured allowance", 12, 2, false},
		{"no lead", 10, 0, false},
		{"negative time", -1, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segments, ok := segmentsAround(media, tc.time, tc.lead)
			if ok != tc.want || (ok && (len(segments) != 1 || segments[0].uri != "last.m4s")) {
				t.Fatalf("segmentsAround = %+v, %v; want available=%v", segments, ok, tc.want)
			}
		})
	}
}

func TestParseHLSAttributesHandlesQuotedCommas(t *testing.T) {
	got := parseHLSAttributes(`BANDWIDTH=1,CODECS="avc1.4d401e,mp4a.40.2",RESOLUTION=640x360`)
	if got["BANDWIDTH"] != "1" || got["CODECS"] != "avc1.4d401e,mp4a.40.2" || got["RESOLUTION"] != "640x360" {
		t.Fatalf("attributes = %#v", got)
	}
}

func TestResolveHLSURIStaysInsideTheContentDirectory(t *testing.T) {
	if got, err := resolveHLSURI("720p/index.m3u8", "seg_1.m4s"); err != nil || got != "720p/seg_1.m4s" {
		t.Fatalf("resolve = %q %v", got, err)
	}
	for _, ref := range []string{"../../other/seg.m4s", "/abs.m4s", "https://evil.example/seg.m4s"} {
		if _, err := resolveHLSURI("720p/index.m3u8", ref); err == nil {
			t.Errorf("%q should be refused", ref)
		}
	}
}

func TestParseFrameRequestKey(t *testing.T) {
	req, err := ParseFrameRequestKey("frame-requests/", "frame-requests/sha256:"+strings.Repeat("a", 64)+"/754287.json")
	if err != nil || req.ContentID != "sha256:"+strings.Repeat("a", 64) || req.Ms != 754287 {
		t.Fatalf("request = %+v err=%v", req, err)
	}
	for _, key := range []string{
		"elsewhere/sha256:" + strings.Repeat("a", 64) + "/1.json",
		"frame-requests/notascheme/1.json",
		"frame-requests/sha256:" + strings.Repeat("a", 64) + "/-1.json",
		"frame-requests/sha256:" + strings.Repeat("a", 64) + "/01.json",
		"frame-requests/sha256:" + strings.Repeat("a", 64) + "/1.txt",
		"frame-requests/sha256:" + strings.Repeat("a", 64) + "/x/1.json",
		"frame-requests/sha256:" + strings.Repeat("a", 64) + "/" + strconv.Itoa(MaxFrameRequestMs+1) + ".json",
	} {
		if _, err := ParseFrameRequestKey("frame-requests/", key); err == nil {
			t.Errorf("%q should be rejected", key)
		}
	}
}

// numberedHLS transcodes a 29.97 fps clip whose luma encodes the frame number
// (16 + 6·(N mod 36)) with the production encoder settings, so it has
// B-frames and several segments, and returns the output directory.
func numberedHLS(t *testing.T, seconds int) string {
	t.Helper()
	return numberedHLSAtRate(t, seconds, "30000/1001")
}

func numberedHLSAtRate(t *testing.T, seconds int, rate string) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "numbered.mp4")
	gen := exec.Command(findFfmpeg(), "-loglevel", "error", "-y", "-f", "lavfi",
		"-i", "nullsrc=s=640x360:r="+rate+":d="+strconv.Itoa(seconds)+",geq=lum='16+mod(N\\,36)*6':cb=128:cr=128,format=yuv420p",
		"-c:v", "libx264", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generating clip: %v\n%s", err, out)
	}
	probe, err := ProbeSource(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "hls")
	if err := TranscodeToHLS(context.Background(), TranscodeOptions{Input: src, OutputDir: out, MediaTag: "t",
		Ladder: computeEffectiveLadder(DefaultLadder, probe.Width, probe.Height, probe.BitrateKbps, probe.VideoCodec)}); err != nil {
		t.Fatal(err)
	}
	return out
}

func dirGetter(dir string) hlsObjectGetter {
	return func(_ context.Context, rel string) ([]byte, error) {
		body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			return nil, nil
		}
		return body, err
	}
}

// jpegFrameNumber reads the luma the numbered clip assigns to frame N mod 36.
func jpegFrameNumber(t *testing.T, path string) int {
	t.Helper()
	out, err := exec.Command(findFfmpeg(), "-v", "error", "-i", path, "-vf", "format=gray,crop=2:2:iw/2:ih/2,scale=1:1", "-f", "rawvideo", "-").Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("decoding %s: %v", path, err)
	}
	// JPEG gray is full range; the clip's luma is limited range.
	return int(math.Round((float64(out[0])*219/255 + 16 - 16) / 6))
}

// TestExtractHLSFrameReturnsTheFramePlayersShow checks frames at the times
// hls.js reports. Measured in Chromium with hls.js 1.x, a frame's mediaTime is
// its presentation time minus the stream's first decode time: with x264's
// B-frame delay the first frame shows at 2/29.97 ≈ 0.0667 s. The test derives
// those times from ffprobe and includes frames on both sides of a segment
// boundary.
func TestExtractHLSFrameReturnsTheFramePlayersShow(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLS(t, 8)
	variant, _ := bestVariant(parseMasterPlaylist(mustRead(t, filepath.Join(hls, "master.m3u8"))))
	playlist := filepath.Join(hls, filepath.FromSlash(variant.uri))
	rendition := filepath.Dir(playlist)
	media := parseMediaPlaylist(mustRead(t, playlist))
	if len(media.segments) < 2 {
		t.Fatalf("expected several segments, got %+v", media)
	}
	whole := filepath.Join(t.TempDir(), "whole.mp4")
	parts := [][]byte{mustRead(t, filepath.Join(rendition, media.initURI))}
	for _, s := range media.segments {
		parts = append(parts, mustRead(t, filepath.Join(rendition, s.uri)))
	}
	if err := writeConcat(whole, parts...); err != nil {
		t.Fatal(err)
	}
	base, err := firstDecodeTime(context.Background(), whole)
	if err != nil {
		t.Fatal(err)
	}
	pts := framePresentationTimes(t, whole)

	boundary := 0
	for i, p := range pts {
		if p-base >= media.segments[1].start {
			boundary = i
			break
		}
	}
	for _, n := range []int{0, 1, 27, boundary - 1, boundary, boundary + 1, len(pts) - 1} {
		ms := int64(math.Floor((pts[n] - base) * 1000))
		res, err := ExtractHLSFrame(context.Background(), dirGetter(hls), ms, t.TempDir())
		if err != nil {
			t.Fatalf("frame %d at %dms: %v", n, ms, err)
		}
		if got := jpegFrameNumber(t, res.FullPath); got != n%36 {
			t.Errorf("frame %d at %dms: extracted frame %d (mod 36)", n, ms, got)
		}
		assertJPEGSize(t, res.ThumbPath, "426,240")
	}

	if _, err := ExtractHLSFrame(context.Background(), dirGetter(hls), 60_000, t.TempDir()); err == nil || !strings.Contains(err.Error(), "past the end") {
		t.Errorf("a time past the end should be unavailable, got %v", err)
	}
	if _, err := ExtractHLSFrame(context.Background(), dirGetter(t.TempDir()), 0, t.TempDir()); err == nil || !strings.Contains(err.Error(), "no master playlist") {
		t.Errorf("missing content should be unavailable, got %v", err)
	}
}

func TestExtractHLSFrameAllowsLowFrameRatePlaybackLead(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLSAtRate(t, 10, "1")
	variant, _ := bestVariant(parseMasterPlaylist(mustRead(t, filepath.Join(hls, "master.m3u8"))))
	playlist := filepath.Join(hls, filepath.FromSlash(variant.uri))
	rendition := filepath.Dir(playlist)
	media := parseMediaPlaylist(mustRead(t, playlist))
	parts := [][]byte{mustRead(t, filepath.Join(rendition, media.initURI))}
	for _, segment := range media.segments {
		parts = append(parts, mustRead(t, filepath.Join(rendition, segment.uri)))
	}
	whole := filepath.Join(t.TempDir(), "whole.mp4")
	if err := writeConcat(whole, parts...); err != nil {
		t.Fatal(err)
	}
	base, err := firstDecodeTime(context.Background(), whole)
	if err != nil {
		t.Fatal(err)
	}
	pts := framePresentationTimes(t, whole)
	if len(pts) != 10 {
		t.Fatalf("expected ten 1 fps frames, got %d", len(pts))
	}
	last := media.segments[len(media.segments)-1]
	end := last.start + last.duration
	ms := int64(math.Floor((pts[len(pts)-1] - base) * 1000))
	if float64(ms)/1000 < end+1 {
		t.Fatalf("fixture must put the last frame beyond the old cutoff: last=%dms end=%.3fs", ms, end)
	}
	result, err := ExtractHLSFrame(context.Background(), dirGetter(hls), ms, t.TempDir())
	if err != nil {
		t.Fatalf("last low-frame-rate frame at %dms: %v", ms, err)
	}
	if got := jpegFrameNumber(t, result.FullPath); got != 9 {
		t.Errorf("last frame = %d, want 9", got)
	}
	assertJPEGSize(t, result.ThumbPath, "426,240")
	if _, err := ExtractHLSFrame(context.Background(), dirGetter(hls), 60_000, t.TempDir()); !errors.Is(err, ErrFrameUnavailable) {
		t.Errorf("a time well past the end must remain unavailable: %v", err)
	}
}

func framePresentationTimes(t *testing.T, input string) []float64 {
	t.Helper()
	out, err := exec.Command(findFfprobe(), "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=pts_time", "-of", "csv=p=0", input).Output()
	if err != nil {
		t.Fatal(err)
	}
	var times []float64
	for _, line := range strings.Fields(string(out)) {
		v, err := strconv.ParseFloat(strings.TrimSuffix(line, ","), 64)
		if err == nil {
			times = append(times, v)
		}
	}
	return times
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func assertJPEGSize(t *testing.T, path, want string) {
	t.Helper()
	out, err := exec.Command(findFfprobe(), "-v", "error", "-show_entries", "stream=width,height", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("%s is %s, want %s", path, got, want)
	}
}

// seedHLS copies a local HLS tree into the fake bucket under by-id/<id>/.
func seedHLS(t *testing.T, fake *cleanupS3Fake, bucket, contentID, dir string) {
	t.Helper()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		fake.mu.Lock()
		fake.objects[bucket+"/"+ByIDPrefix(contentID)+filepath.ToSlash(rel)] = mustRead(t, path)
		fake.mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFrameRunnerAnswersRequestsAndMarksUnavailableOnes(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLS(t, 3)
	contentID := "sha256:" + strings.Repeat("b", 64)
	fake := &cleanupS3Fake{}
	endpoint := newCleanupS3Server(t, fake)
	seedHLS(t, fake, "dest", contentID, hls)
	fake.put("src", "frame-requests/"+contentID+"/1000.json", map[string]any{"contentId": contentID, "ms": 1000})
	fake.put("src", "frame-requests/"+contentID+"/90000.json", map[string]any{"ms": 90000})
	fake.put("src", "frame-requests/garbage.json", map[string]any{})
	fake.put("src", "uploads/tape.mp4", map[string]any{})

	cfg := &Config{
		Pairs: []BucketPair{{
			Source: BucketConfig{Bucket: "src", Endpoint: endpoint, Region: "auto", AccessKeyID: "AKID", SecretAccessKey: "SECRET"},
			Dest:   BucketConfig{Bucket: "dest", Endpoint: endpoint, Region: "auto", AccessKeyID: "AKID", SecretAccessKey: "SECRET"},
		}},
		MaxRuntimeSeconds: 120, BudgetMultiplier: 0.75, LockTTLMultiplier: 1.5, Platform: PlatformLocal,
	}
	run := NewFrameRunner(FrameRunnerOptions{Config: cfg, Logger: NewLogger(LevelError)})
	sum := run(context.Background())
	if sum.Processed != 1 || sum.Errored != 1 || sum.Failed != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	for _, key := range []string{FrameThumbKey(contentID, 1000), FrameKey(contentID, 1000), FrameErrorKey(contentID, 90000)} {
		if !fake.has("dest", key) {
			t.Errorf("%s not written", key)
		}
	}
	var marker FrameError
	mustDecodeFake(t, fake, "dest", FrameErrorKey(contentID, 90000), &marker)
	if !strings.Contains(marker.Error, "past the end") || marker.FailedAt == "" {
		t.Errorf("error marker = %+v", marker)
	}
	if fake.has("src", "frame-requests/"+contentID+"/1000.json") == false {
		t.Error("the worker must never delete from the source bucket")
	}
	if fake.has("dest", FrameGrabberLockKey) {
		t.Error("the frame lock should be released")
	}

	// A second run finds both requests answered.
	if sum := run(context.Background()); sum.Processed != 0 || sum.Cached != 2 || sum.Errored != 0 {
		t.Fatalf("second summary = %+v", sum)
	}
}

func TestFrameRequestRewrittenAfterAnErrorIsRetried(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLS(t, 3)
	contentID := "sha256:" + strings.Repeat("c", 64)
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	seedHLS(t, fake, "dest", contentID, hls)
	fake.put("dest", FrameErrorKey(contentID, 500), FrameError{Error: "earlier failure"})
	logger := NewLogger(LevelError)

	stale := FrameRequest{ContentID: contentID, Ms: 500, LastModified: time.Now().Add(-time.Hour)}
	if outcome, err := processFrameRequest(context.Background(), client, "dest", stale, logger, hlsKeys{}); err != nil || outcome != frameAlreadyDone {
		t.Fatalf("a request older than its error marker is answered: outcome=%v err=%v", outcome, err)
	}
	fresh := FrameRequest{ContentID: contentID, Ms: 500, LastModified: time.Now().Add(time.Hour)}
	if outcome, err := processFrameRequest(context.Background(), client, "dest", fresh, logger, hlsKeys{}); err != nil || outcome != frameWritten {
		t.Fatalf("a rewritten request is retried: outcome=%v err=%v", outcome, err)
	}
	if fake.has("dest", FrameErrorKey(contentID, 500)) {
		t.Error("a retry must remove the stale error marker")
	}
	fake.mu.Lock()
	full := fake.objects["dest/"+FrameKey(contentID, 500)]
	fake.mu.Unlock()
	if !bytes.HasPrefix(full, []byte{0xFF, 0xD8}) {
		t.Error("the frame should be a JPEG")
	}
}

func TestFrameWorkerWaitsOutATranscodeButNotASceneAnalysis(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLS(t, 3)
	logger := NewLogger(LevelError)
	lease := func(purpose string, startedAt time.Time) LockBody {
		return LockBody{WorkerID: "w", StartedAt: startedAt.UTC().Format(time.RFC3339Nano), LockTTLSeconds: 600, Purpose: purpose}
	}
	for _, tc := range []struct {
		name  string
		lease *LockBody
		want  frameOutcome
	}{
		{"no lease", nil, frameWritten},
		{"a live transcode", ptr(lease(LeasePurposeTranscode, time.Now())), frameDeferred},
		{"a live lease from an older worker", ptr(lease("", time.Now())), frameDeferred},
		{"a scene analysis", ptr(lease(LeasePurposeSceneAnalysis, time.Now())), frameWritten},
		{"a stale transcode", ptr(lease(LeasePurposeTranscode, time.Now().Add(-time.Hour))), frameWritten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentID := "sha256:" + strings.Repeat("d", 64)
			fake := &cleanupS3Fake{}
			client := newCleanupS3Client(t, fake)
			seedHLS(t, fake, "dest", contentID, hls)
			fake.put("dest", MetadataKey(contentID), OutputMetadata{ContentID: contentID, EncoderVersion: "1.0.0", EncodedAt: "2026-11-01T00:00:00Z"})
			if tc.lease != nil {
				fake.put("dest", LeaseKey(contentID), *tc.lease)
			}
			req := FrameRequest{ContentID: contentID, Ms: 500, LastModified: time.Now()}
			outcome, err := processFrameRequest(context.Background(), client, "dest", req, logger, hlsKeys{})
			if err != nil || outcome != tc.want {
				t.Fatalf("outcome=%v err=%v, want %v", outcome, err, tc.want)
			}
			if written := fake.has("dest", FrameKey(contentID, 500)); written != (tc.want == frameWritten) {
				t.Errorf("frame written = %v", written)
			}
			if fake.has("dest", FrameErrorKey(contentID, 500)) {
				t.Error("a deferred request must not get an error marker")
			}
		})
	}
}

func TestFrameDiscardedWhenTheOutputChangesDuringExtraction(t *testing.T) {
	requireFfmpeg(t)
	hls := numberedHLS(t, 3)
	contentID := "sha256:" + strings.Repeat("e", 64)
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	seedHLS(t, fake, "dest", contentID, hls)
	fake.put("dest", MetadataKey(contentID), OutputMetadata{ContentID: contentID, EncoderVersion: "1.0.0", EncodedAt: "2026-11-01T00:00:00Z"})
	logger := NewLogger(LevelError)

	// A re-encode publishes new output while the frame is being cut.
	var once sync.Once
	fake.onGet = func(bucket, key string) {
		if key == MasterPlaylistKey(contentID) {
			once.Do(func() {
				fake.put("dest", MetadataKey(contentID), OutputMetadata{ContentID: contentID, EncoderVersion: "1.1.0", EncodedAt: "2026-11-29T00:00:00Z"})
			})
		}
	}
	for _, ms := range []int64{500, 90_000} {
		req := FrameRequest{ContentID: contentID, Ms: ms, LastModified: time.Now()}
		once = sync.Once{}
		fake.put("dest", MetadataKey(contentID), OutputMetadata{ContentID: contentID, EncoderVersion: "1.0.0", EncodedAt: "2026-11-01T00:00:00Z"})
		if outcome, err := processFrameRequest(context.Background(), client, "dest", req, logger, hlsKeys{}); err != nil || outcome != frameDeferred {
			t.Fatalf("ms=%d: outcome=%v err=%v, want deferred", ms, outcome, err)
		}
		if fake.has("dest", FrameKey(contentID, ms)) || fake.has("dest", FrameThumbKey(contentID, ms)) || fake.has("dest", FrameErrorKey(contentID, ms)) {
			t.Fatalf("ms=%d: nothing may be committed from a changing output", ms)
		}
	}

	// Once the output is stable the request is answered, and a published
	// frame is kept when the content is re-encoded again.
	fake.onGet = nil
	req := FrameRequest{ContentID: contentID, Ms: 500, LastModified: time.Now()}
	if outcome, err := processFrameRequest(context.Background(), client, "dest", req, logger, hlsKeys{}); err != nil || outcome != frameWritten {
		t.Fatalf("stable output: outcome=%v err=%v", outcome, err)
	}
	fake.put("dest", MetadataKey(contentID), OutputMetadata{ContentID: contentID, EncoderVersion: "1.2.0", EncodedAt: "2026-12-01T00:00:00Z"})
	if outcome, err := processFrameRequest(context.Background(), client, "dest", req, logger, hlsKeys{}); err != nil || outcome != frameAlreadyDone {
		t.Fatalf("after a re-encode the frame is kept: outcome=%v err=%v", outcome, err)
	}
}

func TestLeasesRecordTheirPurpose(t *testing.T) {
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	handle, err := AcquireLease(context.Background(), AcquireOptions{
		Client: client, Bucket: "dest", Platform: PlatformLocal, MaxRuntimeSeconds: 60, LockTTLSeconds: 90,
		Logger: NewLogger(LevelError), Purpose: LeasePurposeTranscode,
	}, "sha256:"+strings.Repeat("f", 64))
	if err != nil || handle == nil {
		t.Fatalf("lease: %v %v", handle, err)
	}
	var body LockBody
	mustDecodeFake(t, fake, "dest", LeaseKey("sha256:"+strings.Repeat("f", 64)), &body)
	if body.Purpose != LeasePurposeTranscode || !body.live(time.Now()) {
		t.Errorf("lease body = %+v", body)
	}
}

func TestFrameBatchResumesAndWrapsWithoutChangingSource(t *testing.T) {
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	pair := BucketPair{Source: BucketConfig{Bucket: "src"}, Dest: BucketConfig{Bucket: "dest"}}
	id := "sha256:" + strings.Repeat("c", 64)
	prefix := "jobs/"
	for i := 0; i < frameBatchSize; i++ {
		fake.put("src", prefix+id+"/"+strconv.Itoa(1000+i)+".json", map[string]any{})
		fake.put("dest", FrameKey(id, int64(1000+i)), map[string]any{})
	}
	fake.put("src", prefix+id+"/9000.json", map[string]any{})
	fake.put("dest", FrameKey(id, 9000), map[string]any{})
	for i, want := range []int{frameBatchSize, 1, frameBatchSize} {
		var sum RunSummary
		runPairFrameRequests(context.Background(), client, client, pair, prefix, NewLogger(LevelError), &sum)
		if int(sum.Cached) != want || sum.Failed != 0 || fake.has("dest", frameCheckpoint) != (i != 1) {
			t.Fatalf("run %d: %+v", i, sum)
		}
		if !fake.has("src", prefix+id+"/9000.json") {
			t.Fatal("source changed")
		}
	}
}
