package core

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

// backfillFixture is a fake source and destination bucket holding one source
// whose content was encoded without a black-bar check.
type backfillFixture struct {
	fake     *cleanupS3Fake
	a        pairArgs
	source   SourceObject
	mapping  SourceMapping
	original []byte
}

func newBackfillFixture(t *testing.T, mode AutoCropMode, body []byte, md *OutputMetadata) backfillFixture {
	t.Helper()
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	fake.mu.Lock()
	fake.objects["src/uploads/film.mp4"] = body
	fake.mu.Unlock()
	const contentID = "sha256:film"
	if md != nil {
		md.ContentID = contentID
		fake.put("dest", MetadataKey(contentID), md)
	}
	etag := strings.Trim(etagFor(body), `"`)
	return backfillFixture{
		fake: fake,
		a: pairArgs{
			pair:   BucketPair{Source: BucketConfig{Bucket: "src"}, Dest: BucketConfig{Bucket: "dest"}, AutoCrop: mode},
			cfg:    &Config{AutoCropBackfill: true, Platform: PlatformLocal},
			logger: NewLogger(LevelError), sourceClient: client, destClient: client,
		},
		source:   SourceObject{Key: "uploads/film.mp4", ETag: etag, Size: int64(len(body))},
		mapping:  SourceMapping{SourceKey: "uploads/film.mp4", SourceEtag: etag, SourceSize: int64(len(body)), ContentID: contentID, HLSRoot: MasterPlaylistKey(contentID)},
		original: body,
	}
}

func (f backfillFixture) storedMetadata(t *testing.T) *OutputMetadata {
	t.Helper()
	md, err := ReadMetadata(context.Background(), f.a.destClient, "dest", f.mapping.ContentID)
	if err != nil {
		t.Fatal(err)
	}
	return md
}

func (f backfillFixture) storedStamp(t *testing.T) string {
	t.Helper()
	m, err := ReadMapping(context.Background(), f.a.destClient, "dest", f.mapping.SourceKey)
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		return "<none>"
	}
	return m.AutoCropCheck
}

// letterboxedSource is a 640x360 clip whose picture is 640x272, with its
// index at the front so ffmpeg can read it from the fake without seeking.
func letterboxedSource(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	path := makeClip(t, dir, "film.mp4", "testsrc2=size=640x272:rate=24:duration=3,pad=640:360:0:44:black[v]", "-movflags", "+faststart")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestAutoCropBackfillDetectRecordsAndStamps(t *testing.T) {
	requireFfmpeg(t)
	f := newBackfillFixture(t, AutoCropDetect, letterboxedSource(t), &OutputMetadata{EncoderVersion: Version})
	reencode, _, err := autoCropBackfillNeedsReencode(context.Background(), f.a, f.source, f.mapping)
	if err != nil || reencode {
		t.Fatalf("reencode=%v err=%v, want a recorded measurement", reencode, err)
	}
	md := f.storedMetadata(t)
	if md.AutoCrop == nil || md.AutoCrop.Crop == nil || *md.AutoCrop.Crop != (CropBox{0, 44, 640, 272}) || md.AutoCrop.Applied {
		t.Fatalf("metadata autoCrop = %+v", md.AutoCrop)
	}
	if got := f.storedStamp(t); got != autoCropStamp(AutoCropDetect) {
		t.Errorf("stamp = %q", got)
	}
}

func TestAutoCropBackfillOnReusesStoredMeasurement(t *testing.T) {
	stored := &AutoCropResult{Mode: AutoCropDetect, DetectorVersion: AutoCropDetectorVersion, FrameWidth: 640, FrameHeight: 360, Samples: 6, Crop: &CropBox{0, 44, 640, 272}}
	f := newBackfillFixture(t, AutoCropOn, []byte("not read"), &OutputMetadata{AutoCrop: stored})
	reencode, res, err := autoCropBackfillNeedsReencode(context.Background(), f.a, f.source, f.mapping)
	if err != nil || !reencode || res == nil || *res.Crop != *stored.Crop {
		t.Fatalf("reencode=%v res=%+v err=%v, want a re-encode from the stored measurement", reencode, res, err)
	}
	if n := f.fake.getCount("src", f.source.Key); n != 0 {
		t.Errorf("source read %d times; the stored measurement should be reused", n)
	}
}

func TestAutoCropBackfillNeverUncrops(t *testing.T) {
	applied := &AutoCropResult{Mode: AutoCropOn, DetectorVersion: AutoCropDetectorVersion, FrameWidth: 640, FrameHeight: 360, Samples: 6, Crop: &CropBox{0, 44, 640, 272}, Applied: true}
	for _, mode := range []AutoCropMode{AutoCropDetect, AutoCropOn} {
		f := newBackfillFixture(t, mode, []byte("not read"), &OutputMetadata{AutoCrop: applied})
		reencode, _, err := autoCropBackfillNeedsReencode(context.Background(), f.a, f.source, f.mapping)
		if err != nil || reencode {
			t.Fatalf("%s: reencode=%v err=%v", mode, reencode, err)
		}
		if got := f.storedStamp(t); got != autoCropStamp(mode) {
			t.Errorf("%s: stamp = %q", mode, got)
		}
	}
}

// A check that cannot complete keeps the playable output and leaves the
// mapping unstamped for a later sweep, without failing the source.
func TestAutoCropBackfillFailureIsNotASourceFailure(t *testing.T) {
	requireFfmpeg(t)
	f := newBackfillFixture(t, AutoCropOn, []byte("not a video"), &OutputMetadata{EncoderVersion: Version})
	reencode, _, err := autoCropBackfillNeedsReencode(context.Background(), f.a, f.source, f.mapping)
	if err != nil || reencode {
		t.Fatalf("reencode=%v err=%v, want the cached output kept", reencode, err)
	}
	if got := f.storedStamp(t); got != "<none>" {
		t.Errorf("mapping written with stamp %q", got)
	}
	if md := f.storedMetadata(t); md.AutoCrop != nil {
		t.Errorf("metadata gained %+v", md.AutoCrop)
	}
}

// A source replaced while it is measured must not lend its bars to the
// content encoded from the old bytes.
func TestAutoCropBackfillDiscardsMeasurementOfReplacedSource(t *testing.T) {
	requireFfmpeg(t)
	f := newBackfillFixture(t, AutoCropDetect, letterboxedSource(t), &OutputMetadata{EncoderVersion: Version})
	var once sync.Once
	f.fake.onGet = func(bucket, key string) {
		if bucket == "src" && key == f.source.Key {
			once.Do(func() {
				f.fake.mu.Lock()
				f.fake.objects["src/"+key] = append(append([]byte(nil), f.original...), 0)
				f.fake.mu.Unlock()
			})
		}
	}
	reencode, _, err := autoCropBackfillNeedsReencode(context.Background(), f.a, f.source, f.mapping)
	if err != nil || reencode {
		t.Fatalf("reencode=%v err=%v", reencode, err)
	}
	if md := f.storedMetadata(t); md.AutoCrop != nil {
		t.Errorf("measurement of the replacement recorded: %+v", md.AutoCrop)
	}
	if got := f.storedStamp(t); got != "<none>" {
		t.Errorf("mapping stamped %q", got)
	}
}
