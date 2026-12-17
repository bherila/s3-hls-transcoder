package core

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type encryptionInput struct {
	Encryption string `json:"hlsEncryption"`
	ID         string `json:"hlsKekId"`
	Key        string `json:"hlsKek"`
	Extra      string `json:"hlsKeks"`
}

// Keys are pair-local and never serialized with a job or its metadata.
type hlsKeys struct {
	enabled bool
	current string
	keys    map[string][]byte
}

var (
	kekIDPattern = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	keyURI       = regexp.MustCompile(`^keys/([0-9a-f]{16})\.key$`)
)

func parseKEKs(s string) (map[string][]byte, error) {
	keys := map[string][]byte{}
	if s == "" {
		return keys, nil
	}
	for _, item := range strings.Split(s, ",") {
		id, v, _ := strings.Cut(item, ":")
		b, err := base64.StdEncoding.Strict().DecodeString(v)
		if !kekIDPattern.MatchString(id) || err != nil || len(b) != 32 || base64.StdEncoding.EncodeToString(b) != v || keys[id] != nil {
			return nil, errors.New("invalid HLS KEK set: expected unique lowercase alphanumeric ids (1-16) and base64-encoded 32-byte keys")
		}
		keys[id] = b
	}
	return keys, nil
}

func resolveHLSKeys(dest, pair encryptionInput) (hlsKeys, error) {
	mode := firstNonEmpty(dest.Encryption, pair.Encryption, os.Getenv("HLS_ENCRYPTION"), "off")
	if mode != "aes-128" && mode != "off" {
		return hlsKeys{}, errors.New("HLS_ENCRYPTION must be off or aes-128")
	}
	id := firstNonEmpty(dest.ID, pair.ID, os.Getenv("HLS_KEK_ID"))
	key := firstNonEmpty(dest.Key, pair.Key, os.Getenv("HLS_KEK"))
	extras := firstNonEmpty(dest.Extra, pair.Extra, os.Getenv("HLS_KEKS"))
	if id != "" || key != "" || mode == "aes-128" {
		if !kekIDPattern.MatchString(id) || key == "" || strings.Contains(key, ",") {
			return hlsKeys{}, errors.New("valid HLS_KEK_ID and HLS_KEK are required together")
		}
		if extras != "" {
			extras += ","
		}
		extras += id + ":" + key
	}
	keys, err := parseKEKs(extras)
	return hlsKeys{enabled: mode == "aes-128", current: id, keys: keys}, err
}

type EncryptionMetadata struct {
	Rotation string `json:"rotation,omitempty"`
	Method   string `json:"method"`
	KEK      string `json:"kek,omitempty"`
	DK       string `json:"dk,omitempty"`
}

type wrappedKey struct {
	Version   int    `json:"v"`
	Algorithm string `json:"alg"`
	KEK       string `json:"kek"`
	Nonce     []byte `json:"nonce"`
	CT        []byte `json:"ct"`
}

func (k hlsKeys) gcm(id string) (cipher.AEAD, error) {
	if !kekIDPattern.MatchString(id) || len(k.keys[id]) != 32 {
		return nil, errors.New("missing HLS KEK")
	}
	block, err := aes.NewCipher(k.keys[id])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (k hlsKeys) wrap(contentID, dkID, kekID string, dk []byte) (wrappedKey, error) {
	g, err := k.gcm(kekID)
	if err != nil {
		return wrappedKey{}, err
	}
	nonce := make([]byte, g.NonceSize())
	rand.Read(nonce)
	return wrappedKey{1, "A256GCM", kekID, nonce, g.Seal(nil, nonce, dk, []byte(contentID+"|"+dkID))}, nil
}

func (k hlsKeys) unwrap(contentID, dkID string, w wrappedKey) ([]byte, error) {
	if w.Version != 1 || w.Algorithm != "A256GCM" || len(w.Nonce) != 12 || len(w.CT) != 32 {
		return nil, errors.New("invalid HLS key envelope")
	}
	g, err := k.gcm(w.KEK)
	if err != nil {
		return nil, err
	}
	return g.Open(nil, w.Nonce, w.CT, []byte(contentID+"|"+dkID))
}

type renditionCipher struct {
	id      string
	key, iv []byte
}

func (r renditionCipher) encrypt(data []byte) []byte {
	block, _ := aes.NewCipher(r.key) // only 16-byte generated or unwrapped keys
	padding := aes.BlockSize - len(data)%aes.BlockSize
	out := append(data, bytes.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, r.iv).CryptBlocks(out, out)
	return out
}

func (r renditionCipher) decrypt(data []byte) ([]byte, error) {
	if r.id == "" {
		return data, nil
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("invalid encrypted media length")
	}
	block, _ := aes.NewCipher(r.key)
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, r.iv).CryptBlocks(out, data)
	n := int(out[len(out)-1])
	if n < 1 || n > aes.BlockSize || !bytes.Equal(out[len(out)-n:], bytes.Repeat([]byte{byte(n)}, n)) {
		return nil, errors.New("invalid encrypted media padding")
	}
	return out[:len(out)-n], nil
}

func (r renditionCipher) tag() string {
	return fmt.Sprintf("#EXT-X-KEY:METHOD=AES-128,URI=\"keys/%s.key\",IV=0x%x", r.id, r.iv)
}

func (k hlsKeys) readCipher(ctx context.Context, get hlsObjectGetter, contentID string, playlist []byte) (renditionCipher, error) {
	var r renditionCipher
	seenMap := false
	for _, line := range strings.Split(string(playlist), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			seenMap = true
		}
		if !strings.HasPrefix(line, "#EXT-X-KEY:") {
			continue
		}
		attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
		m := keyURI.FindStringSubmatch(attrs["URI"])
		iv, err := hex.DecodeString(strings.TrimPrefix(attrs["IV"], "0x"))
		if seenMap || r.id != "" || attrs["METHOD"] != "AES-128" || m == nil || err != nil || len(iv) != aes.BlockSize {
			return r, errors.New("unsupported HLS key tag")
		}
		raw, err := get(ctx, "keys/"+m[1]+".json")
		if err != nil {
			return r, err
		}
		var w wrappedKey
		if json.Unmarshal(raw, &w) != nil {
			return r, errors.New("invalid or missing wrapped HLS key")
		}
		key, err := k.unwrap(contentID, m[1], w)
		if err != nil {
			return r, err
		}
		r = renditionCipher{id: m[1], key: key, iv: iv}
	}
	return r, nil
}

// A getter belongs to one sequential playback or analysis operation. Bind
// decryption to the exact objects named in each fetched rendition playlist.
func (k hlsKeys) reader(contentID string, get hlsObjectGetter) hlsObjectGetter {
	ciphers := map[string]renditionCipher{}
	return func(ctx context.Context, rel string) ([]byte, error) {
		data, err := get(ctx, rel)
		if err != nil || data == nil {
			return data, err
		}
		if r, ok := ciphers[rel]; ok {
			return r.decrypt(data)
		}
		if strings.HasSuffix(rel, ".m3u8") && bytes.Contains(data, []byte("#EXT-X-KEY:")) {
			r, err := k.readCipher(ctx, get, contentID, data)
			if err != nil {
				return nil, err
			}
			media := parseMediaPlaylist(data)
			for _, uri := range media.paths() {
				p, err := resolveHLSURI(rel, uri)
				if err != nil {
					return nil, err
				}
				ciphers[p] = r
			}
		}
		return data, nil
	}
}

func (m hlsMedia) paths() []string {
	uris := []string{m.initURI}
	for _, segment := range m.segments {
		uris = append(uris, segment.uri)
	}
	return uris
}

func randomHex(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

func (k hlsKeys) newOutput(contentID string) (renditionCipher, wrappedKey, error) {
	r := renditionCipher{id: randomHex(8), key: make([]byte, 16)}
	rand.Read(r.key)
	w, err := k.wrap(contentID, r.id, k.current, r.key)
	return r, w, err
}

func (r renditionCipher) withIV() renditionCipher {
	r.iv = make([]byte, aes.BlockSize)
	rand.Read(r.iv)
	return r
}

// ffmpeg cannot encrypt fMP4 with -hls_key_info_file. Transform only the
// validated tree, after media tagging. Keep the DK entirely in memory.
func (k hlsKeys) prepareOutput(ctx context.Context, contentID, dir string) (*EncryptionMetadata, error) {
	if !k.enabled {
		return &EncryptionMetadata{Method: "NONE"}, nil
	}
	output, w, err := k.newOutput(contentID)
	if err != nil {
		return nil, err
	}
	defer clear(output.key)
	variants, _, err := playlistRefs(dir, "master.m3u8")
	if err != nil {
		return nil, err
	}
	encrypted := map[string]bool{}
	for _, v := range variants {
		segments, inits, err := playlistRefs(dir, v)
		if err != nil {
			return nil, err
		}
		if len(inits) != 1 || len(segments) == 0 {
			return nil, errors.New("expected one map and at least one segment")
		}
		r := output.withIV()
		for _, rel := range append(inits, segments...) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if encrypted[rel] {
				return nil, errors.New("media shared between renditions")
			}
			name := filepath.Join(dir, rel)
			body, err := os.ReadFile(name)
			if err != nil {
				return nil, err
			}
			if err = os.WriteFile(name, r.encrypt(body), 0600); err != nil {
				return nil, err
			}
			encrypted[rel] = true
		}
		playlist := filepath.Join(dir, v)
		data, err := os.ReadFile(playlist)
		if err != nil {
			return nil, err
		}
		if !bytes.Contains(data, []byte("#EXT-X-MAP:")) {
			return nil, errors.New("missing HLS map")
		}
		data = bytes.Replace(data, []byte("#EXT-X-MAP:"), []byte(r.tag()+"\n#EXT-X-MAP:"), 1)
		if err = os.WriteFile(playlist, data, 0644); err != nil {
			return nil, err
		}
	}
	// Refuse to publish any stray plaintext in ffmpeg's output directory.
	err = filepath.WalkDir(dir, func(name string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		if !strings.HasSuffix(rel, ".m3u8") && !encrypted[filepath.ToSlash(rel)] {
			return errors.New("unexpected file in encrypted output")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(dir, "keys"), 0700); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "keys", output.id+".json"), raw, 0600); err != nil {
		return nil, err
	}
	return &EncryptionMetadata{Method: "AES-128", KEK: k.current, DK: output.id}, nil
}
