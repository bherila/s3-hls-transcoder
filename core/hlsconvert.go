package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Only the generated CMAF layout may be transformed or retired. A playlist
// must never turn a relative path into an arbitrary object write or deletion.
var mediaName = regexp.MustCompile(`^(init[\w.-]*\.mp4|seg_[\w.-]+\.m4s|index[\w.-]*\.m3u8)$`)
var envelopeName = regexp.MustCompile(`^keys/[a-f0-9]{16}\.json$`)

func mediaPath(rel string) bool {
	return safeHLSPath.MatchString(rel) && path.Clean(rel) == rel && !strings.HasPrefix(rel, "../") && mediaName.MatchString(path.Base(rel))
}

type variantTree struct {
	uri      string
	playlist []byte
	paths    []string
	cipher   renditionCipher
}

func (t *keyTool) tree(ctx context.Context, id string, enc *EncryptionMetadata) ([]byte, []variantTree, error) {
	get := func(ctx context.Context, rel string) ([]byte, error) { return t.get(ctx, ByIDPrefix(id)+rel) }
	master, err := get(ctx, "master.m3u8")
	if err != nil {
		return nil, nil, err
	}
	var tree []variantTree
	seen := map[string]bool{}
	for _, v := range parseMasterPlaylist(master) {
		if !mediaPath(v.uri) || !strings.HasSuffix(v.uri, ".m3u8") || seen[path.Dir(v.uri)] {
			return nil, nil, errors.New("invalid HLS variant")
		}
		seen[path.Dir(v.uri)] = true
		playlist, err := get(ctx, v.uri)
		if err != nil {
			return nil, nil, err
		}
		r, err := t.keys.readCipher(ctx, get, id, playlist)
		if err != nil {
			return nil, nil, err
		}
		if (enc == nil && r.id != "") || (enc != nil && enc.DK != r.id) {
			return nil, nil, errors.New("key tag and metadata disagree")
		}
		media := parseMediaPlaylist(playlist)
		if media.initURI == "" || len(media.segments) == 0 || bytes.Count(playlist, []byte("#EXTINF:")) != len(media.segments) || bytes.Count(playlist, []byte("#EXT-X-MAP:")) != 1 {
			return nil, nil, errors.New("invalid media playlist")
		}
		paths := media.paths()
		for i, p := range paths {
			if !mediaName.MatchString(p) || i == 0 && !strings.HasSuffix(p, ".mp4") || i > 0 && !strings.HasSuffix(p, ".m4s") {
				return nil, nil, errors.New("invalid CMAF media name")
			}
		}
		tree = append(tree, variantTree{v.uri, playlist, paths, r})
	}
	if len(tree) == 0 {
		return nil, nil, errors.New("no published renditions")
	}
	return master, tree, nil
}

// A CMAF media fragment can have styp or sidx ahead of the first moof.
func validFragment(data []byte, init bool) bool {
	for len(data) >= 8 {
		n := uint64(binary.BigEndian.Uint32(data))
		kind := string(data[4:8])
		if n == 1 && len(data) >= 16 {
			n = binary.BigEndian.Uint64(data[8:])
		}
		if n < 8 || n > uint64(len(data)) {
			return false
		}
		if init {
			return kind == "ftyp"
		}
		if kind == "moof" {
			return true
		}
		data = data[n:]
	}
	return false
}

type segmentChange struct {
	old, new      string
	input, output renditionCipher
	init          bool
}

func (t *keyTool) transfer(ctx context.Context, c segmentChange) error {
	raw, err := t.get(ctx, c.old)
	if err != nil {
		return err
	}
	b, err := c.input.decrypt(raw)
	if err != nil {
		return err
	}
	if !validFragment(b, c.init) {
		return errors.New("invalid decrypted MP4 fragment")
	}
	if c.new == "" {
		return nil
	}
	if c.output.id != "" {
		b = c.output.encrypt(b)
	}
	return t.put(ctx, c.new, b)
}

func (t *keyTool) transferAll(ctx context.Context, changes []segmentChange) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan segmentChange)
	var wg sync.WaitGroup
	var once sync.Once
	var failure error
	for range min(t.concurrency, len(changes)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				if err := t.transfer(ctx, c); err != nil {
					once.Do(func() { failure = err; cancel() })
					return
				}
			}
		}()
	}
send:
	for _, c := range changes {
		select {
		case jobs <- c:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	if failure != nil {
		return failure
	}
	return ctx.Err()
}

func (t *keyTool) verify(ctx context.Context, id string, enc *EncryptionMetadata) error {
	_, tree, err := t.tree(ctx, id, enc)
	if err != nil {
		return err
	}
	var checks []segmentChange
	for _, v := range tree {
		for i, p := range v.paths[:2] {
			checks = append(checks, segmentChange{old: ByIDPrefix(id) + path.Join(path.Dir(v.uri), p), input: v.cipher, init: i == 0})
		}
	}
	return t.transferAll(ctx, checks)
}

func rewriteVariant(v variantTree, out renditionCipher, names map[string]string) []byte {
	lines := strings.Split(string(v.playlist), "\n")
	result := make([]string, 0, len(lines)+1)
	for _, line := range lines {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "#EXT-X-KEY:"):
			continue
		case strings.HasPrefix(l, "#EXT-X-MAP:"):
			if out.id != "" {
				result = append(result, out.tag())
			}
			line = uriAttr.ReplaceAllString(line, `URI="`+names[v.paths[0]]+`"`)
		case names[l] != "":
			line = names[l]
		}
		result = append(result, line)
	}
	return []byte(strings.Join(result, "\n"))
}

// A generation is reachable only when master changes. A durable intent
// permits recovery on either side of that PUT, including a lost response.
type publishIntent struct {
	MasterHash string             `json:"masterHash"`
	Next       EncryptionMetadata `json:"next"`
	Staged     []string           `json:"staged"`
	Previous   []string           `json:"previous"`
	Grace      time.Duration      `json:"grace"`
}

const intentFile = ".hlskeys.pending.json"
const retirePrefix = ".hlskeys/retire/"

type retiredMedia struct {
	ContentID string    `json:"contentId"`
	After     time.Time `json:"after"`
	Objects   []string  `json:"objects"`
}

func (t *keyTool) superseded(ctx context.Context, prefix string) ([]string, error) {
	var objects []string
	// Collect older, superseded tags too: an encrypted active playlist
	// alone would leave previous plaintext encodes readable in the bucket.
	for obj, err := range ScanSource(ctx, t.client, t.bucket, ScanOptions{Prefix: prefix, Filter: func(k string) bool {
		rel := strings.TrimPrefix(k, prefix)
		return mediaPath(rel) || envelopeName.MatchString(rel)
	}}) {
		if err != nil {
			return nil, err
		}
		objects = append(objects, strings.TrimPrefix(obj.Key, prefix))
	}
	return objects, nil
}

func (t *keyTool) convert(ctx context.Context, id string, md *OutputMetadata) error {
	master, tree, err := t.tree(ctx, id, md.Encryption)
	if err != nil {
		return err
	}
	prefix := ByIDPrefix(id)
	tag := randomHex(12)
	intent := publishIntent{Grace: t.grace, Next: EncryptionMetadata{Method: "NONE"}}
	intent.Previous, err = t.superseded(ctx, prefix)
	if err != nil {
		return err
	}
	var output renditionCipher
	var w wrappedKey
	if t.command != "decrypt" {
		output, w, err = t.keys.newOutput(id)
		if err != nil {
			return err
		}
		defer clear(output.key)
		intent.Next = EncryptionMetadata{Method: "AES-128", KEK: t.keys.current, DK: output.id}
		if t.command == "reencrypt" {
			intent.Next.Rotation = t.rotation
		}
		intent.Staged = append(intent.Staged, "keys/"+output.id+".json")
	}
	var changes []segmentChange
	playlists := map[string][]byte{}
	variants := map[string]string{}
	for _, v := range tree {
		dir := path.Dir(v.uri)
		names := map[string]string{}
		r := output.withIV()
		for i, p := range v.paths {
			next := fmt.Sprintf("seg_%s_%05d.m4s", tag, i-1)
			if i == 0 {
				next = "init_" + tag + ".mp4"
			}
			names[p] = next
			rel := path.Join(dir, next)
			intent.Staged = append(intent.Staged, rel)
			changes = append(changes, segmentChange{prefix + path.Join(dir, p), prefix + rel, v.cipher, r, i == 0})
		}
		rel := path.Join(dir, "index_"+tag+".m3u8")
		variants[v.uri] = rel
		playlists[rel] = rewriteVariant(v, r, names)
		intent.Staged = append(intent.Staged, rel)
	}
	lines := strings.Split(string(master), "\n")
	for i, l := range lines {
		if next := variants[strings.TrimSpace(l)]; next != "" {
			lines[i] = next
		}
	}
	nextMaster := []byte(strings.Join(lines, "\n"))
	intent.MasterHash = fmt.Sprintf("%x", sha256.Sum256(nextMaster))
	if err = putJSONObject(ctx, t.client, t.bucket, prefix+intentFile, intent); err != nil {
		return err
	}
	if output.id != "" {
		if err = putJSONObject(ctx, t.client, t.bucket, prefix+"keys/"+output.id+".json", w); err != nil {
			return err
		}
	}
	if err = t.transferAll(ctx, changes); err != nil {
		return err
	}
	for rel, b := range playlists {
		if err = t.put(ctx, prefix+rel, b); err != nil {
			return err
		}
	}
	if err = t.put(ctx, MasterPlaylistKey(id), nextMaster); err != nil {
		return err
	}
	return t.finishPublish(ctx, id, &intent)
}

func (t *keyTool) recoverPublish(ctx context.Context, id string) error {
	pending, err := getJSONObject[publishIntent](ctx, t.client, t.bucket, ByIDPrefix(id)+intentFile)
	if err != nil || pending == nil {
		return err
	}
	master, err := t.get(ctx, MasterPlaylistKey(id))
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(master)) == pending.MasterHash {
		return t.finishPublish(ctx, id, pending)
	}
	// Either the switch never happened, or a newer encode superseded it.
	// Wait the full grace interval in both cases.
	return t.retire(ctx, id, pending.Staged, pending.Grace)
}

func (t *keyTool) finishPublish(ctx context.Context, id string, p *publishIntent) error {
	if err := t.writeEncryption(ctx, id, &p.Next); err != nil {
		return err
	}
	return t.retire(ctx, id, p.Previous, p.Grace)
}

func (t *keyTool) retire(ctx context.Context, id string, obsolete []string, grace time.Duration) error {
	if grace <= 0 {
		return errors.New("invalid retirement grace")
	}
	batch := retiredMedia{id, time.Now().UTC().Add(grace), obsolete}
	marker := fmt.Sprintf("%s%020d-%s.json", retirePrefix, batch.After.Unix(), randomHex(8))
	if err := putJSONObject(ctx, t.client, t.bucket, marker, batch); err != nil {
		return err
	}
	return t.remove(ctx, ByIDPrefix(id)+intentFile)
}

// Caller holds the destination lock. Always re-check the current master:
// a later ffmpeg re-encode can reuse the original index.m3u8 name.
func (t *keyTool) reap(ctx context.Context) error {
	for obj, err := range ScanSource(ctx, t.client, t.bucket, ScanOptions{Prefix: retirePrefix, Filter: func(k string) bool { return strings.HasSuffix(k, ".json") }}) {
		if err != nil {
			return err
		}
		batch, err := getJSONObject[retiredMedia](ctx, t.client, t.bucket, obj.Key)
		if err != nil {
			return err
		}
		if batch == nil {
			continue
		}
		if time.Now().Before(batch.After) {
			continue
		}
		if !contentPattern.MatchString(batch.ContentID) {
			return errors.New("invalid retirement content id")
		}
		if err = t.deleteRetired(ctx, *batch); err != nil {
			return err
		}
		if err = t.remove(ctx, obj.Key); err != nil {
			return err
		}
	}
	return nil
}

func (t *keyTool) deleteRetired(ctx context.Context, b retiredMedia) error {
	id := b.ContentID
	master, err := getObjectBytes(ctx, t.client, t.bucket, MasterPlaylistKey(id))
	if err != nil || master == nil {
		return err
	} // full-tree GC already reclaimed this output
	live := map[string]bool{}
	variants := parseMasterPlaylist(master)
	if len(variants) == 0 {
		return errors.New("cannot retire objects without a readable master")
	}
	for _, v := range variants {
		if !mediaPath(v.uri) {
			return errors.New("unexpected active variant")
		}
		live[v.uri] = true
		data, err := t.get(ctx, ByIDPrefix(id)+v.uri)
		if err != nil {
			return err
		}
		media := parseMediaPlaylist(data)
		if media.initURI == "" || len(media.segments) == 0 {
			return errors.New("unexpected active playlist")
		}
		for _, p := range media.paths() {
			live[path.Join(path.Dir(v.uri), p)] = true
		}
		for _, m := range uriAttr.FindAllSubmatch(data, -1) {
			if key := keyURI.FindSubmatch(m[1]); key != nil {
				live["keys/"+string(key[1])+".json"] = true
			}
		}
	}
	var obsolete, envelopes []types.ObjectIdentifier
	for _, p := range b.Objects {
		if !mediaPath(p) && !envelopeName.MatchString(p) {
			return errors.New("invalid retirement key")
		}
		if live[p] {
			continue
		}
		target := types.ObjectIdentifier{Key: aws.String(ByIDPrefix(id) + p)}
		if envelopeName.MatchString(p) {
			envelopes = append(envelopes, target)
		} else {
			obsolete = append(obsolete, target)
		}
	}
	// Keep the old DK available until every old media object is gone.
	if err := t.deleteBatch(ctx, obsolete); err != nil {
		return err
	}
	return t.deleteBatch(ctx, envelopes)
}

func (t *keyTool) deleteBatch(ctx context.Context, obsolete []types.ObjectIdentifier) error {
	for len(obsolete) > 0 {
		n := min(1000, len(obsolete))
		result, err := t.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(t.bucket), Delete: &types.Delete{Objects: obsolete[:n]}})
		if err != nil {
			return err
		}
		if len(result.Errors) > 0 {
			return errors.New("partial HLS retirement failure")
		}
		obsolete = obsolete[n:]
	}
	return nil
}
