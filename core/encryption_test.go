package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testHLSKeys() hlsKeys {
	return hlsKeys{true, "test", map[string][]byte{"test": bytes.Repeat([]byte("k"), 32), "new": bytes.Repeat([]byte("n"), 32)}}
}

func TestHLSEnvelope(t *testing.T) {
	keys := testHLSKeys()
	dk, w, err := keys.newOutput("sha256:a")
	if err != nil {
		t.Fatal(err)
	}
	got, err := keys.unwrap("sha256:a", dk.id, w)
	if err != nil || !bytes.Equal(got, dk.key) {
		t.Fatal("key round trip failed")
	}
	for _, bad := range []struct{ content, id string }{{"sha256:b", dk.id}, {"sha256:a", "bad"}} {
		if _, err := keys.unwrap(bad.content, bad.id, w); err == nil {
			t.Fatal("accepted moved envelope")
		}
	}
	w.KEK = "new"
	if _, err := keys.unwrap("sha256:a", dk.id, w); err == nil {
		t.Fatal("accepted wrong KEK")
	}
	w.KEK = "test"
	w.CT[0] ^= 1
	if _, err := keys.unwrap("sha256:a", dk.id, w); err == nil {
		t.Fatal("accepted changed ciphertext")
	}
}

func TestHLSEncryptionConfig(t *testing.T) {
	for _, v := range []string{"BUCKETS_CONFIG_FILE", "HLS_ENCRYPTION", "HLS_KEK_ID", "HLS_KEK", "HLS_KEKS"} {
		t.Setenv(v, "")
	}
	t.Setenv("BUCKETS_CONFIG", `[{"source":{"bucket":"src","endpoint":"https://r2.example.com"},"dest":{"bucket":"dest","endpoint":"https://r2.example.com"},"accessKeyId":"ak","secretAccessKey":"sk"}]`)
	if cfg, err := LoadConfig(PlatformLocal); err != nil || cfg.Pairs[0].hls.enabled {
		t.Fatal("expected default off")
	}
	t.Setenv("HLS_ENCRYPTION", "aes-128")
	if _, err := LoadConfig(PlatformLocal); err == nil {
		t.Fatal("enabled with no KEK")
	}
	key := base64.StdEncoding.EncodeToString(testHLSKeys().keys["test"])
	t.Setenv("HLS_KEK", key)
	t.Setenv("HLS_KEK_ID", "env")
	t.Setenv("BUCKETS_CONFIG", strings.Replace(os.Getenv("BUCKETS_CONFIG"), `"dest":{`, `"hlsKekId":"pair","dest":{"hlsKekId":"bucket",`, 1))
	cfg, err := LoadConfig(PlatformLocal)
	if err != nil || !cfg.Pairs[0].hls.enabled || cfg.Pairs[0].hls.current != "bucket" {
		t.Fatalf("bad cascade: %v", err)
	}
	for _, bad := range []string{"bucket:" + key, "UPPER:" + key, "test:123", "test:" + key + ",test:" + key, "test:" + key + "\n"} {
		if err := RunHLSKeys(context.Background(), []string{"check", "--keks", "bucket:" + key + "," + bad}); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("invalid --keks accepted or echoed")
		}
		t.Setenv("HLS_KEKS", bad)
		if _, err := LoadConfig(PlatformLocal); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("invalid KEK accepted or echoed")
		}
	}
}

// HLS_FIXTURE_DIR can point to an empty scratch directory for Vora's
// interoperability check. Only synthetic material is used.
func TestEncryptedFixture(t *testing.T) {
	requireFfmpeg(t)
	ctx := context.Background()
	keys := testHLSKeys()
	id := "sha256:" + strings.Repeat("a", 64)
	root := os.Getenv("HLS_FIXTURE_DIR")
	if root == "" {
		root = t.TempDir()
	}
	dir := filepath.Join(root, ByIDPrefix(id))
	src := filepath.Join(t.TempDir(), "test.mp4")
	if data, err := exec.Command(findFfmpeg(), "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24", "-t", "3", "-c:v", "libx264", src).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	ladder := []LadderRung{{"120p", 160, 120, 150, 64}, {"240p", 320, 240, 300, 64}}
	if err := TranscodeToHLS(ctx, TranscodeOptions{Input: src, OutputDir: dir, Ladder: ladder, SegmentSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	md, err := keys.prepareOutput(ctx, id, dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &cleanupS3Fake{}
	client := newCleanupS3Client(t, f)
	old := OutputMetadata{ContentID: id, EncoderVersion: "old"}
	f.put("dest", MetadataKey(id), old)
	f.put("dest", MasterPlaylistKey(id), "old")
	const oldPath = "120p/seg_old_00000.m4s"
	f.put("dest", ByIDPrefix(id)+oldPath, "old")
	tool := keyTool{client: client, bucket: "dest"}
	output := OutputMetadata{ContentID: id, Encryption: md, Ladder: ladder, EncoderVersion: Version, EncodedAt: nowISO()}
	if _, err := tool.stageEncode(ctx, dir, &output, true); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "metadata.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	raw := localHLSGetter(dir)
	get := keys.reader(id, raw)
	variants := parseMasterPlaylist(mustRead(t, filepath.Join(dir, "master.m3u8")))
	if len(variants) != 2 {
		t.Fatal("missing variant")
	}
	var dk, iv []byte
	for _, v := range variants {
		body, err := get(ctx, v.uri)
		if err != nil {
			t.Fatal(err)
		}
		r, err := keys.readCipher(ctx, raw, id, body)
		if err != nil || r.id != md.DK || bytes.Equal(r.iv, iv) || !bytes.Contains(body, []byte(r.tag()+"\n#EXT-X-MAP:")) {
			t.Fatal("invalid key tag or duplicate IV")
		}
		dk, iv = r.key, r.iv
		for _, uri := range parseMediaPlaylist(body).paths() {
			rel, err := resolveHLSURI(v.uri, uri)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := get(ctx, rel)
			if err != nil {
				t.Fatal(err)
			}
			if len(plain) < 8 || !bytes.Equal(plain, r.decryptForTest(t, mustRead(t, filepath.Join(dir, rel)))) {
				t.Fatal("bad decrypted media")
			}
		}
	}
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b := mustRead(t, p)
		for _, s := range [][]byte{dk, keys.keys["test"]} {
			if bytes.Contains(b, s) || bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(s))) {
				t.Fatal("plaintext key in output")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = HLSPlaybackLead(ctx, get, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// A worker crashed after switching master but before updating metadata.
	// A fresh pass must repair this even if its cursor skips the source.
	seedHLS(t, f, "dest", id, dir)
	f.put("dest", MetadataKey(id), old)
	fresh := keyTool{client: client, bucket: "dest"}
	if err := fresh.recoverPending(ctx); err != nil {
		t.Fatal(err)
	}
	var repaired OutputMetadata
	mustDecodeFake(t, f, "dest", MetadataKey(id), &repaired)
	if repaired.Encryption == nil || *repaired.Encryption != *md || f.has("dest", intentKey(id)) {
		t.Fatal("worker metadata recovery failed")
	}
	marker := retirePrefix + id + ".json"
	var first, merged retiredMedia
	mustDecodeFake(t, f, "dest", marker, &first)
	const other = "240p/init_old.mp4"
	if err := fresh.retire(ctx, id, []string{other}, time.Minute); err != nil {
		t.Fatal(err)
	}
	mustDecodeFake(t, f, "dest", marker, &merged)
	if !merged.After.Equal(first.After) || !slices.Contains(merged.Objects, oldPath) || !slices.Contains(merged.Objects, other) {
		t.Fatal("overlapping retirement shortened grace or dropped media")
	}
	a := pairArgs{destClient: client, pair: BucketPair{Dest: BucketConfig{Bucket: "dest"}, hls: keys}}
	if _, err = HLSPlaybackLead(ctx, bucketHLSGetter(a, id), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if outcome, err := processFrameRequest(ctx, client, "dest", FrameRequest{ContentID: id, Ms: 100}, NewLogger(LevelError), keys); err != nil || outcome != frameWritten {
		t.Fatalf("frame %v: %v", outcome, err)
	}
	if _, err := DeleteByIDDirectory(ctx, client, "dest", id); err != nil || f.has("dest", ByIDPrefix(id)+"keys/"+md.DK+".json") {
		t.Fatalf("key cleanup: %v", err)
	}
}

func (r renditionCipher) decryptForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	b, err := r.decrypt(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
