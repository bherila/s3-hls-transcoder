package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHLSKeysMaintenance(t *testing.T) {
	requireFfmpeg(t)
	id := "sha256:" + strings.Repeat("a", 64)
	prefix := ByIDPrefix(id)
	fake := &cleanupS3Fake{objects: map[string][]byte{}}
	dir := numberedHLS(t, 2)
	seedHLS(t, fake, "dest", id, dir)
	fake.put("dest", MetadataKey(id), map[string]any{"contentId": id, "futureField": "untouched"})
	var mu sync.Mutex
	var writes []string
	fail := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/dest/")
		if r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPost {
			mu.Lock()
			writes = append(writes, rel)
			inject := fail == rel && fail != ""
			mu.Unlock()
			if inject {
				http.Error(w, "unavailable", 403)
				return
			}
			if r.Header.Get("If-None-Match") == "*" && fake.has("dest", rel) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		fake.serveHTTP(w, r)
	}))
	defer server.Close()
	keys := testHLSKeys()
	t.Setenv("BUCKETS_CONFIG_FILE", "")
	t.Setenv("BUCKETS_CONFIG", fmt.Sprintf(`[{"name":"demo","source":{"bucket":"src","endpoint":"https://unused.example"},"dest":{"bucket":"dest","endpoint":%q,"accessKeyId":"ak","secretAccessKey":"sk","region":"us-east-1"}}]`, server.URL))
	t.Setenv("HLS_ENCRYPTION", "off")
	t.Setenv("HLS_KEK_ID", "test")
	t.Setenv("HLS_KEK", base64.StdEncoding.EncodeToString(keys.keys["test"]))
	t.Setenv("HLS_KEKS", "new:"+base64.StdEncoding.EncodeToString(keys.keys["new"]))
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(writes) }
	inject := func(key string) { mu.Lock(); defer mu.Unlock(); fail = key }
	run := func(wantFailure bool, args ...string) {
		t.Helper()
		err := RunHLSKeys(context.Background(), append(args, "--tenant", "demo"))
		if (err != nil) != wantFailure {
			t.Fatalf("%s: unexpected outcome %v", args[0], err)
		}
	}
	read := func(rel string) []byte {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return bytes.Clone(fake.objects["dest/"+prefix+rel])
	}
	metadata := func() EncryptionMetadata {
		var md struct {
			Encryption  EncryptionMetadata
			FutureField string
		}
		if err := json.Unmarshal(read("metadata.json"), &md); err != nil || md.FutureField != "untouched" {
			t.Fatal("metadata damaged")
		}
		return md.Encryption
	}
	media := func() [][]byte {
		uri := parseMasterPlaylist(read("master.m3u8"))[0].uri
		var objs [][]byte
		for _, f := range parseMediaPlaylist(read(uri)).paths() {
			objs = append(objs, read(path.Join(path.Dir(uri), f)))
		}
		return objs
	}
	plain := media()
	run(false, "status")
	run(false, "verify")
	run(false, "encrypt-existing", "--dry-run")
	run(false, "rewrap", "--from", "test", "--to", "new", "--dry-run")
	if count() != 0 {
		t.Fatal("dry run or inspection wrote to the bucket")
	}
	fake.put("dest", GlobalLockKey, LockBody{WorkerID: "other", StartedAt: nowISO(), LockTTLSeconds: 3600})
	run(true, "encrypt-existing")
	if !fake.has("dest", GlobalLockKey) || !reflect.DeepEqual(plain, media()) {
		t.Fatal("ignored foreign lock")
	}
	fake.mu.Lock()
	delete(fake.objects, "dest/"+GlobalLockKey)
	fake.mu.Unlock()

	// Failure after publishing the master must finish the same generation on retry.
	inject(MetadataKey(id))
	run(true, "encrypt-existing")
	if !fake.has("dest", prefix+intentFile) {
		t.Fatal("missing recovery record")
	}
	encryptedMaster := read("master.m3u8")
	inject("")
	run(false, "encrypt-existing")
	enc := metadata()
	if enc.KEK != "test" || enc.DK == "" || !bytes.Equal(encryptedMaster, read("master.m3u8")) {
		t.Fatal("published twice during recovery")
	}
	encrypted := media()
	if reflect.DeepEqual(plain, encrypted) {
		t.Fatal("media did not change")
	}
	mu.Lock()
	tier := -1
	for _, key := range writes {
		rel, ok := strings.CutPrefix(key, prefix)
		if !ok || (!mediaPath(rel) && !envelopeName.MatchString(rel) && rel != "master.m3u8") {
			continue
		}
		if uploadTier(rel) < tier {
			t.Fatalf("out-of-order upload: %s", rel)
		}
		tier = uploadTier(rel)
	}
	mu.Unlock()
	if tier != 2 {
		t.Fatal("no master uploaded")
	}
	run(false, "verify")
	run(false, "check")
	run(true, "check", "--keks", "new:"+base64.StdEncoding.EncodeToString(keys.keys["new"]))
	keyPath := "keys/" + enc.DK + ".json"
	wrapped := read(keyPath)
	fake.put("dest", prefix+keyPath, wrappedKey{})
	run(true, "verify")
	fake.mu.Lock()
	fake.objects["dest/"+prefix+keyPath] = wrapped
	fake.mu.Unlock()
	for i := 0; i < 2; i++ {
		run(false, "rewrap", "--from", "test", "--to", "new")
	}
	if metadata().KEK != "new" || !reflect.DeepEqual(media(), encrypted) {
		t.Fatal("rewrap rewrote media or skipped metadata")
	}
	run(false, "check", "--keks", "new:"+base64.StdEncoding.EncodeToString(keys.keys["new"]))
	run(false, "verify")
	before := count()
	run(false, "reencrypt", "--content-id", id, "--dry-run")
	run(false, "decrypt", "--dry-run")
	if count() != before {
		t.Fatal("dry run wrote to the bucket")
	}
	for i := 0; i < 2; i++ {
		run(false, "reencrypt", "--content-id", id)
		if i == 0 {
			encryptedMaster = read("master.m3u8")
		}
		if !bytes.Equal(encryptedMaster, read("master.m3u8")) || metadata().DK == enc.DK {
			t.Fatal("DK rotation not idempotent")
		}
	}
	run(false, "verify")
	for range 2 {
		run(false, "decrypt")
	}
	if !reflect.DeepEqual(media(), plain) || metadata().Method != "NONE" {
		t.Fatal("plaintext round trip failed")
	}
	run(false, "verify")
	if !fake.has("dest", prefix+keyPath) {
		t.Fatal("retired old key before grace expired")
	}
	fake.mu.Lock()
	for k, b := range fake.objects {
		if strings.HasPrefix(k, "dest/"+retirePrefix) {
			var batch retiredMedia
			if err := json.Unmarshal(b, &batch); err != nil {
				t.Fatal(err)
			}
			batch.After = time.Now().Add(-time.Second)
			fake.objects[k], _ = json.Marshal(batch)
		}
	}
	fake.mu.Unlock()
	run(false, "decrypt")
	if fake.has("dest", prefix+keyPath) || !reflect.DeepEqual(media(), plain) {
		t.Fatal("grace sweep removed live files or leaked old keys")
	}
	run(false, "verify")
	if fake.has("dest", GlobalLockKey) || fake.has("dest", LeaseKey(id)) {
		t.Fatal("failed to release locks")
	}
}

func TestHLSKeysResumesAfterLimit(t *testing.T) {
	f := &cleanupS3Fake{}
	client := newCleanupS3Client(t, f)
	tool := keyTool{keyOptions: keyOptions{command: "decrypt", write: true, limit: 1}, client: client, bucket: "dest", logger: NewLogger(LevelError)}
	ids := []string{"sha256:" + strings.Repeat("0", 64), "sha256:" + strings.Repeat("1", 64)}
	for _, id := range ids {
		f.put("dest", MasterPlaylistKey(id), "present")
		f.put("dest", MetadataKey(id), OutputMetadata{ContentID: id})
	}
	for _, id := range ids {
		if err := tool.run(context.Background(), 30, 1.5); err != nil {
			t.Fatal(err)
		}
		if f.getCount("dest", MetadataKey(id)) != 1 {
			t.Fatal("wrong cursor")
		}
	}
	if f.getCount("dest", MetadataKey(ids[0])) != 1 {
		t.Fatal("first content repeated")
	}
}

func TestVersionPreservesKeyURI(t *testing.T) {
	tag := `#EXT-X-KEY:METHOD=AES-128,URI="keys/0123456789abcdef.key",IV=0x11111111111111111111111111111111`
	dir := writeTree(t, map[string]string{"master.m3u8": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n360p/index.m3u8\n", "360p/index.m3u8": strings.Replace(rungPlaylist, "#EXT-X-MAP", tag+"\n#EXT-X-MAP", 1), "360p/init.mp4": "init", "360p/seg_00000.m4s": "0", "360p/seg_00001.m4s": "1"})
	if err := versionHLSTree(dir, "new"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Split(string(mustRead(t, path.Join(dir, "360p/index.m3u8"))), "\n"), tag) {
		t.Fatal("key URI changed")
	}
}
