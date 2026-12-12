package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// requireImageMagick skips without ImageMagick, unless REQUIRE_IMAGEMAGICK=1
// (CI), where a missing binary must fail rather than skip.
func requireImageMagick(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(findImageMagick()); err != nil {
		if os.Getenv("REQUIRE_IMAGEMAGICK") == "1" {
			t.Fatalf("ImageMagick required but not found: %v", err)
		}
		t.Skip("ImageMagick not found; set REQUIRE_IMAGEMAGICK=1 to make this fatal")
	}
}

// testCanvas is a w×h image filled with color, onto which pictures of random
// noise (which is never flat) are drawn.
func testCanvas(w, h int, color [3]byte) *rgbImage {
	m := &rgbImage{w: w, h: h, pix: make([]byte, w*h*3)}
	for i := 0; i < w*h; i++ {
		copy(m.pix[i*3:], color[:])
	}
	return m
}

func (m *rgbImage) set(x, y int, c [3]byte) { copy(m.pix[(y*m.w+x)*3:], c[:]) }

func (m *rgbImage) drawNoise(box CropBox, seed int64) *rgbImage {
	r := rand.New(rand.NewSource(seed))
	for y := box.Y; y < box.Y+box.Height; y++ {
		for x := box.X; x < box.X+box.Width; x++ {
			m.set(x, y, [3]byte{byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256))})
		}
	}
	return m
}

func (m *rgbImage) fill(box CropBox, c [3]byte) *rgbImage {
	for y := box.Y; y < box.Y+box.Height; y++ {
		for x := box.X; x < box.X+box.Width; x++ {
			m.set(x, y, c)
		}
	}
	return m
}

// jitter adds ±amp noise to every pixel, as JPEG leaves in flat areas.
func (m *rgbImage) jitter(amp int, seed int64) *rgbImage {
	r := rand.New(rand.NewSource(seed))
	for i, v := range m.pix {
		n := int(v) + r.Intn(2*amp+1) - amp
		m.pix[i] = byte(min(255, max(0, n)))
	}
	return m
}

var (
	black = [3]byte{0, 0, 0}
	white = [3]byte{255, 255, 255}
	sky   = [3]byte{120, 170, 230}
)

func TestDecideImageBorder(t *testing.T) {
	gradientTop := testCanvas(400, 300, black).drawNoise(CropBox{0, 0, 400, 300}, 9)
	for y := 0; y < 60; y++ { // a sky brightening a little every line
		gradientTop.fill(CropBox{0, y, 400, 1}, [3]byte{100, 150, byte(170 + y)})
	}
	gradientBoth := testCanvas(400, 300, black).drawNoise(CropBox{0, 0, 400, 300}, 9)
	for y := 0; y < 60; y++ {
		gradientBoth.fill(CropBox{0, y, 400, 1}, [3]byte{100, 150, byte(170 + y)})
		gradientBoth.fill(CropBox{0, 299 - y, 400, 1}, [3]byte{100, 150, byte(170 + y)})
	}

	cases := []struct {
		name string
		img  *rgbImage
		want *CropBox
	}{
		{"letterbox", testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1), &CropBox{0, 44, 640, 272}},
		{"pillarbox", testCanvas(640, 360, black).drawNoise(CropBox{80, 0, 480, 360}, 2), &CropBox{80, 0, 480, 360}},
		{"white mat on all sides", testCanvas(500, 400, white).drawNoise(CropBox{30, 25, 440, 350}, 3), &CropBox{30, 25, 440, 350}},
		{"coloured frame", testCanvas(500, 400, sky).drawNoise(CropBox{20, 20, 460, 360}, 4), &CropBox{20, 20, 460, 360}},
		{"uneven letterbox", testCanvas(640, 360, black).drawNoise(CropBox{0, 30, 640, 300}, 5), &CropBox{0, 30, 640, 300}},
		{"windowbox: pillar inside a letterbox", testCanvas(640, 360, black).fill(CropBox{0, 40, 640, 280}, white).drawNoise(CropBox{100, 40, 440, 280}, 6), &CropBox{100, 40, 440, 280}},
		{"letterbox around a narrow pillarboxed picture", testCanvas(1200, 668, black).fill(CropBox{360, 14, 480, 640}, white).drawNoise(CropBox{460, 114, 280, 440}, 18), &CropBox{360, 14, 480, 640}},
		{"JPEG-like noise in the bars", testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 7).jitter(4, 7), &CropBox{0, 44, 640, 272}},
		{"no border", testCanvas(640, 360, black).drawNoise(CropBox{0, 0, 640, 360}, 8), nil},
		{"one flat side (a sky) is not a border", testCanvas(400, 300, sky).drawNoise(CropBox{0, 60, 400, 240}, 10), nil},
		{"a gradient is not flat", gradientTop, nil},
		{"gradient top and bottom", gradientBoth, nil},
		{"pair of different colours", testCanvas(640, 360, black).fill(CropBox{0, 316, 640, 44}, white).drawNoise(CropBox{0, 44, 640, 272}, 11), nil},
		{"subject on a plain background", testCanvas(600, 600, white).drawNoise(CropBox{250, 150, 100, 300}, 12), nil},
		{"hairline frame is left alone", testCanvas(600, 400, white).drawNoise(CropBox{2, 2, 596, 396}, 13), nil},
		{"too little picture left", testCanvas(600, 400, black).drawNoise(CropBox{0, 180, 600, 40}, 14), nil},
		{"blank image", testCanvas(300, 200, white), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := decideImageBorder(c.img); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("decideImageBorder = %+v, want %+v", got, c.want)
			}
		})
	}
}

// cropNear reports whether got contains want and stops at most slack pixels
// short of each of its edges.
func cropNear(got, want *CropBox, slack int) bool {
	if got == nil || want == nil {
		return got == want
	}
	gotRight, gotBottom := got.X+got.Width, got.Y+got.Height
	wantRight, wantBottom := want.X+want.Width, want.Y+want.Height
	return got.X <= want.X && want.X-got.X <= slack && got.Y <= want.Y && want.Y-got.Y <= slack &&
		gotRight >= wantRight && gotRight-wantRight <= slack && gotBottom >= wantBottom && gotBottom-wantBottom <= slack
}

func TestScaleBorderCrop(t *testing.T) {
	// Found on a 2048x1152 analysis copy of a 4096x2304 image.
	got := scaleBorderCrop(&CropBox{0, 141, 2048, 870}, 2048, 1152, 4096, 2304)
	if want := (&CropBox{0, 282, 4096, 1740}); !reflect.DeepEqual(got, want) {
		t.Errorf("scaled = %+v, want %+v", got, want)
	}
	// Rounds toward keeping more: 3 analysis px at 1.5x is 4.5, kept as 4.
	got = scaleBorderCrop(&CropBox{3, 0, 194, 100}, 200, 100, 300, 150)
	if want := (&CropBox{4, 0, 292, 150}); !reflect.DeepEqual(got, want) {
		t.Errorf("scaled = %+v, want %+v", got, want)
	}
	if scaleBorderCrop(nil, 10, 10, 10, 10) != nil {
		t.Error("nil crop must stay nil")
	}
}

func TestReadPPM(t *testing.T) {
	img, err := readPPM(bytes.NewReader(append([]byte("P6\n2 1\n255\n"), 1, 2, 3, 4, 5, 6)))
	if err != nil || img.w != 2 || img.h != 1 || img.at(1, 0) != [3]byte{4, 5, 6} {
		t.Fatalf("readPPM = %+v, %v", img, err)
	}
	// Comments anywhere in the header, including one ending a token.
	img, err = readPPM(bytes.NewReader(append([]byte("P6\n# made by a camera\n2# width\n 1\n#\n255\n"), 1, 2, 3, 35, 10, 6)))
	if err != nil || img.w != 2 || img.h != 1 || img.at(1, 0) != [3]byte{35, 10, 6} {
		t.Fatalf("commented readPPM = %+v, %v", img, err)
	}
	for _, bad := range []string{"P3\n1 1\n255\n0 0 0", "P6\n1 1\n65535\n\x00\x00\x00", "P6\nx 1\n255\n\x00\x00\x00", "P6\n1 1\n# no end"} {
		if _, err := readPPM(strings.NewReader(bad)); err == nil {
			t.Errorf("readPPM(%q) accepted", bad)
		}
	}
	if _, err := readPPM(strings.NewReader("P3\n1 1\n255\n0 0 0")); err == nil {
		t.Error("ASCII PPM accepted")
	}
	if _, err := readPPM(strings.NewReader("P6\n2 2\n255\n\x00")); err == nil {
		t.Error("short PPM accepted")
	}
}

// writeImage encodes img to path with ImageMagick (format from the extension).
func writeImage(t *testing.T, img *rgbImage, path string, extra ...string) {
	t.Helper()
	args := append([]string{"-size", fmt.Sprintf("%dx%d", img.w, img.h), "-depth", "8", "rgb:-"}, extra...)
	cmd := exec.Command(findImageMagick(), append(args, path)...)
	cmd.Stdin = bytes.NewReader(img.pix)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("writing %s: %v\n%s", path, err, out)
	}
}

// withExifOrientation inserts an EXIF block with the given orientation into
// a JPEG, as phone cameras write for a photo taken sideways.
func withExifOrientation(t *testing.T, path string, orientation uint16) {
	t.Helper()
	jpeg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tiff bytes.Buffer
	tiff.WriteString("II*\x00")
	for _, v := range []any{uint32(8), uint16(1), uint16(0x0112), uint16(3), uint32(1), orientation, uint16(0), uint32(0)} {
		_ = binary.Write(&tiff, binary.LittleEndian, v)
	}
	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	app1 := append([]byte{0xff, 0xe1, 0, 0}, payload...)
	binary.BigEndian.PutUint16(app1[2:], uint16(len(payload)+2))
	out := append(append(append([]byte{}, jpeg[:2]...), app1...), jpeg[2:]...)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectImageBorderWithImageMagick(t *testing.T) {
	requireImageMagick(t)
	dir := t.TempDir()

	letterbox := filepath.Join(dir, "letterbox.jpg")
	writeImage(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1), letterbox, "-quality", "85")
	mat := filepath.Join(dir, "mat.png")
	writeImage(t, testCanvas(500, 400, white).drawNoise(CropBox{30, 25, 440, 350}, 3), mat)
	plain := filepath.Join(dir, "plain.jpg")
	writeImage(t, testCanvas(400, 300, black).drawNoise(CropBox{0, 0, 400, 300}, 8), plain)
	// Stored 360 wide and 640 tall with its bars at the sides, shown turned a
	// quarter clockwise (orientation 6): upright it is a letterbox.
	rotated := filepath.Join(dir, "rotated.jpg")
	writeImage(t, testCanvas(360, 640, black).drawNoise(CropBox{44, 0, 272, 640}, 15), rotated, "-quality", "90")
	withExifOrientation(t, rotated, 6)
	// Larger than the analysis size: measured on a half-size copy.
	large := filepath.Join(dir, "large.png")
	writeImage(t, testCanvas(4096, 2304, black).drawNoise(CropBox{0, 288, 4096, 1728}, 16), large)
	// A transparent frame counts as white.
	transparent := filepath.Join(dir, "transparent.png")
	writeImage(t, testCanvas(400, 300, black).drawNoise(CropBox{40, 30, 320, 240}, 17), transparent,
		"-alpha", "set", "-region", "320x240+40+30", "-alpha", "opaque", "+region",
		"-fill", "none", "-draw", "rectangle 0,0 399,29", "-draw", "rectangle 0,270 399,299",
		"-draw", "rectangle 0,0 39,299", "-draw", "rectangle 360,0 399,299")
	// Comments (as cameras and editors write) would otherwise be copied into
	// the analysis PPM's header.
	commentedJPEG := filepath.Join(dir, "commented.jpg")
	writeImage(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 18), commentedJPEG,
		"-quality", "90", "-set", "comment", "Captured with an example app")
	commentedPNG := filepath.Join(dir, "commented.png")
	writeImage(t, testCanvas(500, 400, white).drawNoise(CropBox{30, 25, 440, 350}, 19), commentedPNG,
		"-set", "comment", "# a comment\nover two lines")

	cases := []struct {
		name, path string
		w, h       int
		want       *CropBox
		// slack is how far short of the picture's edge the crop may stop:
		// rounding back up from the half-size analysis copy keeps up to a
		// pixel or two of border.
		slack int
	}{
		{"letterboxed screen capture (JPEG)", letterbox, 640, 360, &CropBox{0, 44, 640, 272}, 0},
		{"white mat (PNG)", mat, 500, 400, &CropBox{30, 25, 440, 350}, 0},
		{"no border", plain, 400, 300, nil, 0},
		{"EXIF-rotated: crop is upright", rotated, 640, 360, &CropBox{0, 44, 640, 272}, 0},
		{"large image", large, 4096, 2304, &CropBox{0, 288, 4096, 1728}, 4},
		{"transparent frame", transparent, 400, 300, &CropBox{40, 30, 320, 240}, 0},
		{"commented JPEG", commentedJPEG, 640, 360, &CropBox{0, 44, 640, 272}, 0},
		{"commented PNG", commentedPNG, 500, 400, &CropBox{30, 25, 440, 350}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := DetectImageBorder(context.Background(), c.path, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got.Width != c.w || got.Height != c.h || got.DetectorVersion != ImageBorderDetectorVersion {
				t.Errorf("measured %dx%d v%d, want %dx%d", got.Width, got.Height, got.DetectorVersion, c.w, c.h)
			}
			if !cropNear(got.Crop, c.want, c.slack) {
				t.Errorf("crop = %+v, want %+v (within %d px, never into the picture)", got.Crop, c.want, c.slack)
			}
		})
	}

	if _, err := DetectImageBorder(context.Background(), filepath.Join(dir, "missing.jpg"), t.TempDir()); err == nil {
		t.Error("an unreadable image must be an error")
	}
}

// imageBorderFixture holds one hashed image (mapped without a border) in a
// fake source and destination bucket.
func imageBorderFixture(t *testing.T, body []byte, border *ImageBorder) (*cleanupS3Fake, pairArgs, SourceObject, ImageMapping) {
	t.Helper()
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	fake.mu.Lock()
	fake.objects["src/photos/cap.jpg"] = body
	fake.mu.Unlock()
	etag := strings.Trim(etagFor(body), `"`)
	m := ImageMapping{SourceKey: "photos/cap.jpg", SourceBucket: "src", SourceEtag: etag, SourceSize: int64(len(body)),
		PDQHash: strings.Repeat("ab", 32), Quality: 90, HashedAt: "2026-01-01T00:00:00Z", HasherVersion: "0.1.0", Border: border}
	fake.put("dest", ImageMappingKey(m.SourceKey), m)
	a := pairArgs{
		pair:   BucketPair{Source: BucketConfig{Bucket: "src"}, Dest: BucketConfig{Bucket: "dest"}},
		cfg:    &Config{ImageBorderDetection: true, ErrorTombstones: true, TombstoneMaxAttempts: 3, Platform: PlatformLocal},
		logger: NewLogger(LevelError), sourceClient: client, destClient: client,
	}
	return fake, a, SourceObject{Key: m.SourceKey, ETag: etag, Size: int64(len(body)), LastModified: time.Now()}, m
}

func readImageMappingT(t *testing.T, a pairArgs, key string) *ImageMapping {
	t.Helper()
	m, err := ReadImageMapping(context.Background(), a.destClient, "dest", key)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProcessImageMeasuresHashedImagesKeepingTheirHash(t *testing.T) {
	fakePDQHasher(t, "")
	path := filepath.Join(t.TempDir(), "cap.jpg")
	writeImage(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1), path)
	body, _ := os.ReadFile(path)
	_, a, source, before := imageBorderFixture(t, body, nil)

	outcome, err := processImage(context.Background(), a, source)
	if err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
	after := readImageMappingT(t, a, source.Key)
	if after.Border == nil || !reflect.DeepEqual(after.Border.Crop, &CropBox{0, 44, 640, 272}) {
		t.Fatalf("border = %+v", after.Border)
	}
	if after.PDQHash != before.PDQHash || after.HashedAt != before.HashedAt || after.HasherVersion != before.HasherVersion {
		t.Errorf("hash fields changed: %+v", after)
	}
	if after.Border.PDQHash == "" || after.Border.PDQError != "" {
		t.Errorf("picture inside the border not hashed: %+v", after.Border)
	}

	// Measured now: the next sweep is a cache hit.
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeCached {
		t.Errorf("second pass: outcome %v, err %v", outcome, err)
	}
	// With detection off, an unmeasured image is a cache hit too.
	_, off, offSource, _ := imageBorderFixture(t, body, nil)
	off.cfg.ImageBorderDetection = false
	if outcome, err := processImage(context.Background(), off, offSource); err != nil || outcome != outcomeCached {
		t.Errorf("detection off: outcome %v, err %v", outcome, err)
	}
}

func TestProcessImageRecordsUnmeasurableImages(t *testing.T) {
	requireImageMagick(t)
	_, a, source, _ := imageBorderFixture(t, []byte("not an image"), nil)
	outcome, err := processImage(context.Background(), a, source)
	if err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v: a border failure must not fail the image", outcome, err)
	}
	m := readImageMappingT(t, a, source.Key)
	if m.Border == nil || m.Border.Error == "" || m.Border.Crop != nil || m.Border.DetectorVersion != ImageBorderDetectorVersion {
		t.Fatalf("border = %+v, want a recorded failure", m.Border)
	}
	if outcome, _ := processImage(context.Background(), a, source); outcome != outcomeCached {
		t.Errorf("a recorded failure is retried every sweep (outcome %v)", outcome)
	}
}

func TestProcessImageSkipsBorderCheckOfReplacedImage(t *testing.T) {
	fake, a, source, before := imageBorderFixture(t, []byte("listed bytes"), nil)
	fake.mu.Lock()
	fake.objects["src/"+source.Key] = []byte("replaced since listing")
	fake.mu.Unlock()
	outcome, err := processImage(context.Background(), a, source)
	if err != nil || outcome != outcomeCached {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
	if m := readImageMappingT(t, a, source.Key); !reflect.DeepEqual(*m, before) {
		t.Errorf("mapping changed: %+v", m)
	}
}

func TestProcessImageBorderCheckDownloadFailureIsNotAFailure(t *testing.T) {
	fake, a, source, _ := imageBorderFixture(t, []byte("bytes"), nil)
	fake.mu.Lock()
	delete(fake.objects, "src/"+source.Key)
	fake.mu.Unlock()
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeCached {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
}

func TestLoadConfigImageBorderDetection(t *testing.T) {
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src-a","endpoint":"https://r2.example.com"},"dest":{"bucket":"dest-a","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
	for env, want := range map[string]bool{"": true, "false": false, "true": true} {
		t.Setenv("IMAGE_BORDER_DETECTION", env)
		cfg, err := LoadConfig(PlatformLocal)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ImageBorderDetection != want {
			t.Errorf("IMAGE_BORDER_DETECTION=%q gave %v", env, cfg.ImageBorderDetection)
		}
	}
}

func TestImageMagickAvailable(t *testing.T) {
	_, onPath := exec.LookPath("convert")
	if os.Getenv("REQUIRE_IMAGEMAGICK") == "" && onPath != nil {
		t.Skip("ImageMagick not installed")
	}
	if !ImageMagickAvailable() {
		t.Errorf("ImageMagick installed but not found (resolved %q)", findImageMagick())
	}
}

func TestRunnable(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "convert-plain")
	exe := filepath.Join(dir, "convert-exe")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{exe: true, plain: false, dir: false, filepath.Join(dir, "missing"): false, "no-such-binary-anywhere": false} {
		if got := runnable(path); got != want {
			t.Errorf("runnable(%q) = %v, want %v", path, got, want)
		}
	}
}

// fakePDQHasher points ComputePDQ at a script standing in for the PDQ tool:
// its "hash" is the SHA-256 of the pixels ImageMagick decodes (without EXIF
// orientation, as the PDQ tool decodes), with quality 77, so only identical
// pictures hash alike. It fails on any path containing failOn, if set.
func fakePDQHasher(t *testing.T, failOn string) {
	t.Helper()
	requireImageMagick(t)
	sum, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skip("sha256sum not found")
	}
	fail := ""
	if failOn != "" {
		fail = fmt.Sprintf("case \"$1\" in *%s*) echo 'cannot decode' >&2; exit 1;; esac\n", failOn)
	}
	script := filepath.Join(t.TempDir(), "pdq-photo-hasher")
	body := fmt.Sprintf("#!/bin/sh\nset -e\n%spx=$(mktemp)\ntrap 'rm -f \"$px\"' EXIT\n%q \"$1[0]\" -depth 8 rgb:\"$px\"\nh=$(%q < \"$px\" | cut -c1-64)\necho \"$h,77,$1\"\n",
		fail, findImageMagick(), sum)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	findPDQHasher() // settle the lookup before replacing its answer
	prev := pdqHasherPath
	pdqHasherPath = script
	t.Cleanup(func() { pdqHasherPath = prev })
}

func fakePDQ(t *testing.T, path string) string {
	t.Helper()
	res, err := ComputePDQ(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return res.Hash
}

// rgbPixels decodes an image file as ImageMagick does by default (no EXIF
// orientation), after any extra operations.
func rgbPixels(t *testing.T, path string, ops ...string) []byte {
	t.Helper()
	args := append(append([]string{path + "[0]"}, ops...), "-depth", "8", "rgb:-")
	out, err := exec.Command(findImageMagick(), args...).Output()
	if err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
	return out
}

func TestCropImageBorder(t *testing.T) {
	requireImageMagick(t)
	dir := t.TempDir()
	ctx := context.Background()

	letterbox := filepath.Join(dir, "letterbox.png")
	writeImage(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1), letterbox)
	picture := filepath.Join(dir, "picture.png")
	writeImage(t, testCanvas(640, 272, black).drawNoise(CropBox{0, 0, 640, 272}, 1), picture)
	got, err := CropImageBorder(ctx, letterbox, t.TempDir(), &ImageBorder{Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rgbPixels(t, got), rgbPixels(t, picture)) {
		t.Error("cropped picture differs from the picture without its border")
	}

	// Measured upright (640x360, bars top and bottom), cut back out in the
	// sideways frame the file stores and the PDQ tool decodes.
	rotated := filepath.Join(dir, "rotated.jpg")
	writeImage(t, testCanvas(360, 640, black).drawNoise(CropBox{44, 0, 272, 640}, 15), rotated, "-quality", "90")
	withExifOrientation(t, rotated, 6)
	got, err = CropImageBorder(ctx, rotated, t.TempDir(), &ImageBorder{Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rgbPixels(t, got), rgbPixels(t, rotated, "-crop", "272x640+44+0", "+repage")) {
		t.Error("crop of an EXIF-rotated image is not the stored picture without its bars")
	}

	// A crop measured on another frame of pixels is refused.
	if _, err := CropImageBorder(ctx, letterbox, t.TempDir(), &ImageBorder{Width: 360, Height: 640, Crop: &CropBox{44, 0, 272, 640}}); err == nil {
		t.Error("a crop for another image size was accepted")
	}
	if _, err := CropImageBorder(ctx, letterbox, t.TempDir(), &ImageBorder{Width: 640, Height: 360}); err == nil {
		t.Error("cropping without a crop was accepted")
	}
	if _, err := CropImageBorder(ctx, filepath.Join(dir, "missing.png"), t.TempDir(), &ImageBorder{Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}}); err == nil {
		t.Error("an unreadable image must be an error")
	}
}

// newImageFixture is imageBorderFixture with no mapping yet: the image is
// hashed from scratch.
func newImageFixture(t *testing.T, img *rgbImage) (*cleanupS3Fake, pairArgs, SourceObject) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cap.png")
	writeImage(t, img, path)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fake, a, source, _ := imageBorderFixture(t, body, nil)
	fake.mu.Lock()
	delete(fake.objects, "dest/"+ImageMappingKey(source.Key))
	fake.mu.Unlock()
	return fake, a, source
}

func TestProcessImageHashesPictureInsideBorder(t *testing.T) {
	fakePDQHasher(t, "")
	_, a, source := newImageFixture(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1))
	picture := filepath.Join(t.TempDir(), "picture.png")
	writeImage(t, testCanvas(640, 272, black).drawNoise(CropBox{0, 0, 640, 272}, 1), picture)

	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
	m := readImageMappingT(t, a, source.Key)
	b := m.Border
	if b == nil || !reflect.DeepEqual(b.Crop, &CropBox{0, 44, 640, 272}) {
		t.Fatalf("border = %+v", b)
	}
	if want := fakePDQ(t, picture); b.PDQHash != want || b.Quality == nil || *b.Quality != 77 || b.PDQError != "" {
		t.Errorf("border hash %q quality %v error %q, want the picture's hash %q", b.PDQHash, b.Quality, b.PDQError, want)
	}
	if m.PDQHash == "" || m.PDQHash == b.PDQHash {
		t.Errorf("image hash %q must be of the whole image", m.PDQHash)
	}
}

func TestProcessImageNoBorderHasNoPictureHash(t *testing.T) {
	fakePDQHasher(t, "")
	fake, a, source := newImageFixture(t, testCanvas(400, 300, black).drawNoise(CropBox{0, 0, 400, 300}, 8))
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
	m := readImageMappingT(t, a, source.Key)
	if m.Border == nil || m.Border.Crop != nil || m.Border.PDQHash != "" || m.Border.Quality != nil || m.Border.PDQError != "" {
		t.Fatalf("border = %+v", m.Border)
	}
	fake.mu.Lock()
	raw := string(fake.objects["dest/"+ImageMappingKey(source.Key)])
	fake.mu.Unlock()
	if strings.Count(raw, `"pdqHash"`) != 1 || strings.Contains(raw, `"quality":null`) {
		t.Errorf("mapping without a border carries a picture hash: %s", raw)
	}
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeCached {
		t.Errorf("second pass: outcome %v, err %v", outcome, err)
	}
}

func TestProcessImageBackfillsPictureHash(t *testing.T) {
	fakePDQHasher(t, "")
	path := filepath.Join(t.TempDir(), "cap.png")
	writeImage(t, testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1), path)
	body, _ := os.ReadFile(path)
	picture := filepath.Join(t.TempDir(), "picture.png")
	writeImage(t, testCanvas(640, 272, black).drawNoise(CropBox{0, 0, 640, 272}, 1), picture)

	// Measured by this detector before pictures were hashed: downloaded once
	// more, its measurement kept and its picture hashed.
	measured := &ImageBorder{DetectorVersion: ImageBorderDetectorVersion, Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}}
	_, a, source, before := imageBorderFixture(t, body, measured)
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v", outcome, err)
	}
	after := readImageMappingT(t, a, source.Key)
	if after.Border.PDQHash != fakePDQ(t, picture) || !reflect.DeepEqual(after.Border.Crop, measured.Crop) {
		t.Errorf("border = %+v", after.Border)
	}
	after.Border = before.Border
	if !reflect.DeepEqual(*after, before) {
		t.Errorf("image fields changed: %+v", after)
	}
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeCached {
		t.Errorf("second pass: outcome %v, err %v", outcome, err)
	}

	// Nothing to hash, or a failure already recorded: not downloaded again.
	for name, border := range map[string]*ImageBorder{
		"no border":           {DetectorVersion: ImageBorderDetectorVersion, Width: 640, Height: 360},
		"unmeasurable":        {DetectorVersion: ImageBorderDetectorVersion, Error: "decode failed"},
		"picture hash failed": {DetectorVersion: ImageBorderDetectorVersion, Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}, PDQError: "pdq hasher failed"},
		"picture hashed":      {DetectorVersion: ImageBorderDetectorVersion, Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}, PDQHash: strings.Repeat("cd", 32)},
	} {
		fake, a, source, before := imageBorderFixture(t, body, border)
		if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeCached {
			t.Errorf("%s: outcome %v, err %v", name, outcome, err)
		}
		if n := fake.getCount("src", source.Key); n != 0 {
			t.Errorf("%s: downloaded %d times", name, n)
		}
		if m := readImageMappingT(t, a, source.Key); !reflect.DeepEqual(*m, before) {
			t.Errorf("%s: mapping changed: %+v", name, m)
		}
	}
}

func TestProcessImageRecordsPictureHashFailure(t *testing.T) {
	fakePDQHasher(t, "border-picture")
	img := testCanvas(640, 360, black).drawNoise(CropBox{0, 44, 640, 272}, 1)

	// Hashed from scratch: the image's own hash is kept.
	_, a, source := newImageFixture(t, img)
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeTranscoded {
		t.Fatalf("outcome %v, err %v: a picture-hash failure must not fail the image", outcome, err)
	}
	m := readImageMappingT(t, a, source.Key)
	if m.PDQHash == "" || m.Border == nil || m.Border.Crop == nil || m.Border.PDQHash != "" || m.Border.Quality != nil || m.Border.PDQError == "" {
		t.Fatalf("mapping = %+v, border = %+v: want the image hashed and the picture's failure recorded", m, m.Border)
	}
	if outcome, _ := processImage(context.Background(), a, source); outcome != outcomeCached {
		t.Errorf("a recorded failure is retried every sweep (outcome %v)", outcome)
	}

	// Backfilled: recorded the same way.
	path := filepath.Join(t.TempDir(), "cap.png")
	writeImage(t, img, path)
	body, _ := os.ReadFile(path)
	_, a, source, before := imageBorderFixture(t, body, &ImageBorder{DetectorVersion: ImageBorderDetectorVersion, Width: 640, Height: 360, Crop: &CropBox{0, 44, 640, 272}})
	if outcome, err := processImage(context.Background(), a, source); err != nil || outcome != outcomeTranscoded {
		t.Fatalf("backfill: outcome %v, err %v", outcome, err)
	}
	after := readImageMappingT(t, a, source.Key)
	if after.Border.PDQError == "" || after.PDQHash != before.PDQHash || after.HashedAt != before.HashedAt {
		t.Errorf("backfill: mapping = %+v, border = %+v", after, after.Border)
	}
	if outcome, _ := processImage(context.Background(), a, source); outcome != outcomeCached {
		t.Errorf("backfill: a recorded failure is retried every sweep (outcome %v)", outcome)
	}
}

func TestImageMappingBorderCurrent(t *testing.T) {
	crop := &CropBox{0, 10, 100, 80}
	v := ImageBorderDetectorVersion
	for name, c := range map[string]struct {
		border *ImageBorder
		want   bool
	}{
		"not measured":             {nil, false},
		"older detector":           {&ImageBorder{DetectorVersion: v - 1}, false},
		"no border":                {&ImageBorder{DetectorVersion: v}, true},
		"unmeasurable":             {&ImageBorder{DetectorVersion: v, Error: "x"}, true},
		"border, picture unhashed": {&ImageBorder{DetectorVersion: v, Crop: crop}, false},
		"border, picture hashed":   {&ImageBorder{DetectorVersion: v, Crop: crop, PDQHash: strings.Repeat("ab", 32)}, true},
		"border, hash failed":      {&ImageBorder{DetectorVersion: v, Crop: crop, PDQError: "x"}, true},
	} {
		if got := (&ImageMapping{Border: c.border}).borderCurrent(); got != c.want {
			t.Errorf("%s: borderCurrent = %v, want %v", name, got, c.want)
		}
	}
	if (*ImageMapping)(nil).borderCurrent() {
		t.Error("nil mapping is current")
	}
}

func TestBorderPicturePixelLimitBeforeDecode(t *testing.T) {
	for _, size := range [][2]int{{8000, 4001}, {1, 0}, {int(^uint(0) >> 1), 2}} {
		border := &ImageBorder{Width: size[0], Height: size[1], Crop: &CropBox{0, 0, 100, 100}}
		if _, err := CropImageBorder(context.Background(), "unused", t.TempDir(), border); err == nil || !strings.Contains(err.Error(), "pixel budget") {
			t.Fatalf("%v: %v", size, err)
		}
	}
}
