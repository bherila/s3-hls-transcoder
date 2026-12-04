package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// seedFingerprint stores a fingerprint blob and its index entry.
func seedFingerprint(t *testing.T, ctx context.Context, fake *cleanupS3Fake, contentID string, hashes []uint64) {
	t.Helper()
	client := newCleanupS3Client(t, fake)
	fp := &VideoFingerprint{Hashes: hashes, IntervalSeconds: 2}
	if err := UploadFingerprint(ctx, client, "dest", contentID, SerializeFingerprint(fp)); err != nil {
		t.Fatalf("UploadFingerprint: %v", err)
	}
	entry := FingerprintIndexEntry{ContentID: contentID, IntervalSeconds: 2, HashCount: len(hashes), Width: 1280, Height: 720, EncodedAt: "2026-01-01T00:00:00Z"}
	if err := UpsertIndexEntry(ctx, client, "dest", entry); err != nil {
		t.Fatalf("UpsertIndexEntry: %v", err)
	}
}

func TestFindPerceptualMatchesReturnsEveryMatchBestFirstAndSkipsSelf(t *testing.T) {
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	ctx := context.Background()
	same := []uint64{0, 0, 0, 0}
	close := []uint64{0, 0, 0, 0xFF} // 8 of 256 bits differ
	far := []uint64{^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0)}

	seedFingerprint(t, ctx, fake, "sha256:self", same)
	seedFingerprint(t, ctx, fake, "sha256:close", close)
	seedFingerprint(t, ctx, fake, "sha256:same-b", same)
	seedFingerprint(t, ctx, fake, "sha256:same-a", same)
	seedFingerprint(t, ctx, fake, "sha256:far", far)
	seedFingerprint(t, ctx, fake, "sha256:too-short", []uint64{0}) // fails the frame-count pre-filter

	matches, err := FindPerceptualMatches(ctx, client, "dest", "sha256:self", &VideoFingerprint{Hashes: same, IntervalSeconds: 2}, 0.9)
	if err != nil {
		t.Fatalf("FindPerceptualMatches: %v", err)
	}
	var got []string
	for _, m := range matches {
		got = append(got, fmt.Sprintf("%s@%.3f", m.ContentID, m.Similarity))
	}
	// Equal similarity breaks ties by content ID; self, far and too-short are absent.
	if want := "sha256:same-a@1.000 sha256:same-b@1.000 sha256:close@0.969"; strings.Join(got, " ") != want {
		t.Errorf("matches = %s, want %s", strings.Join(got, " "), want)
	}
}

func TestFindPerceptualMatchesIsCapped(t *testing.T) {
	fake := &cleanupS3Fake{}
	client := newCleanupS3Client(t, fake)
	ctx := context.Background()
	hashes := []uint64{1, 2, 3}
	for i := 0; i < MaxRecordedPerceptualMatches+5; i++ {
		seedFingerprint(t, ctx, fake, fmt.Sprintf("sha256:copy-%02d", i), hashes)
	}

	matches, err := FindPerceptualMatches(ctx, client, "dest", "sha256:new", &VideoFingerprint{Hashes: hashes, IntervalSeconds: 2}, 0.9)
	if err != nil {
		t.Fatalf("FindPerceptualMatches: %v", err)
	}
	if len(matches) != MaxRecordedPerceptualMatches {
		t.Fatalf("len = %d, want %d", len(matches), MaxRecordedPerceptualMatches)
	}
}

func TestMetadataRecordsCheckedNoneAsAnEmptyListAndOldEncodesAsAbsent(t *testing.T) {
	checked, err := json.Marshal(OutputMetadata{ContentID: "sha256:a", PerceptualMatches: MetadataMatches(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(checked), `"perceptualMatches":[]`) {
		t.Errorf("checked-none metadata = %s, want perceptualMatches: []", checked)
	}

	legacy, err := json.Marshal(OutputMetadata{ContentID: "sha256:a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(legacy), "perceptualMatches") {
		t.Errorf("legacy metadata = %s, want no perceptualMatches field", legacy)
	}

	// A rewrite (scene analysis) round-trips the recorded list unchanged.
	var md OutputMetadata
	in := `{"contentId":"sha256:a","perceptualMatches":[{"contentId":"sha256:b","similarity":0.934}]}`
	if err := json.Unmarshal([]byte(in), &md); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(md)
	if !strings.Contains(string(out), `"perceptualMatches":[{"contentId":"sha256:b","similarity":0.934}]`) {
		t.Errorf("round trip = %s", out)
	}
}
