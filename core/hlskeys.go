package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type keyOptions struct {
	command, pair, from, to, rotation string
	ids                               []string
	limit, concurrency                int
	bandwidth                         int64
	dry, write                        bool
	grace                             time.Duration
}

var contentPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

const keyUsage = "usage: hlskeys generate | {check,status,verify,encrypt-existing,rewrap,reencrypt,decrypt} [--pair NAME] [--content-id ID] [--limit N] [--concurrency N] [--max-bandwidth BYTES_PER_SECOND] [--dry-run] [--grace 2h] [--keks SET] [--from ID --to ID] [--rotation LABEL]"

// RunHLSKeys runs one bounded maintenance pass. Never echo CLI arguments:
// --keks may contain an operator's complete unwrap set.
func RunHLSKeys(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(keyUsage)
	}
	opts := keyOptions{command: args[0]}
	switch opts.command {
	case "generate":
		if len(args) != 1 {
			return errors.New(keyUsage)
		}
		b := make([]byte, 32)
		rand.Read(b)
		fmt.Printf("HLS_KEK_ID=%s\nHLS_KEK=%s\n", randomHex(8), base64.StdEncoding.EncodeToString(b))
		return nil
	case "check", "status", "verify":
	case "encrypt-existing", "rewrap", "reencrypt", "decrypt":
		opts.write = true
	default:
		return errors.New(keyUsage)
	}
	fs := flag.NewFlagSet("hlskeys", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.pair, "pair", "", "")
	fs.StringVar(&opts.pair, "tenant", "", "")
	fs.StringVar(&opts.from, "from", "", "")
	fs.StringVar(&opts.to, "to", "", "")
	fs.StringVar(&opts.rotation, "rotation", "default", "")
	fs.IntVar(&opts.limit, "limit", 0, "")
	fs.IntVar(&opts.concurrency, "concurrency", 4, "")
	fs.Int64Var(&opts.bandwidth, "max-bandwidth", 0, "")
	fs.BoolVar(&opts.dry, "dry-run", false, "")
	fs.DurationVar(&opts.grace, "grace", 2*time.Hour, "")
	var override map[string][]byte
	fs.Func("keks", "", func(v string) error {
		if opts.command != "check" || v == "" {
			return errors.New("invalid --keks")
		}
		var err error
		override, err = parseKEKs(v)
		return err
	})
	fs.Func("content-id", "", func(v string) error {
		if !contentPattern.MatchString(v) {
			return errors.New("invalid content id")
		}
		opts.ids = append(opts.ids, v)
		return nil
	})
	if fs.Parse(args[1:]) != nil || fs.NArg() != 0 || opts.limit < 0 || opts.concurrency < 1 || opts.concurrency > 64 || opts.bandwidth < 0 || opts.grace <= 0 || !kekIDPattern.MatchString(opts.rotation) {
		return errors.New(keyUsage)
	}
	if opts.command == "rewrap" && (!kekIDPattern.MatchString(opts.from) || !kekIDPattern.MatchString(opts.to) || opts.to == opts.from) {
		return errors.New("rewrap requires distinct valid --from and --to ids")
	}
	if opts.command == "reencrypt" && len(opts.ids) == 0 {
		return errors.New("reencrypt requires --content-id")
	}
	cfg, err := loadConfig(PlatformLocal, true)
	if err != nil {
		return err
	}
	if cfg.MaxRuntimeSeconds <= 0 || cfg.LockTTLMultiplier <= 1 {
		return errors.New("invalid runtime or lock lifetime")
	}
	matched := false
	for i, p := range cfg.Pairs {
		name := p.Name
		if name == "" {
			name = fmt.Sprintf("pair-%d", i)
		}
		if opts.pair != "" && opts.pair != name {
			continue
		}
		matched = true
		if override != nil {
			p.hls.keys = override
		}
		logger := NewLogger(LevelInfo).WithFields(Fields{"pair": name, "command": opts.command, "dryRun": opts.dry})
		tool := keyTool{keyOptions: opts, keys: p.hls, client: NewS3Client(p.Dest), bucket: p.Dest.Bucket, logger: logger}
		if err := tool.run(ctx, cfg.MaxRuntimeSeconds, cfg.LockTTLMultiplier); err != nil {
			return err
		}
	}
	if !matched {
		return errors.New("unknown pair")
	}
	return nil
}

type keyTool struct {
	keyOptions
	client *s3.Client
	bucket string
	keys   hlsKeys
	logger *Logger
	mu     sync.Mutex
	next   time.Time
}

// Share a byte budget across segment workers in both directions. Downloads
// are charged after receipt, uploads before sending. No unbounded catch-up.
func (t *keyTool) throttle(ctx context.Context, n int) error {
	if t.bandwidth == 0 {
		return nil
	}
	t.mu.Lock()
	now := time.Now()
	if t.next.Before(now) {
		t.next = now
	}
	t.next = t.next.Add(time.Duration(float64(n) / float64(t.bandwidth) * float64(time.Second)))
	wait := time.Until(t.next)
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func (t *keyTool) get(ctx context.Context, key string) ([]byte, error) {
	b, err := getObjectBytes(ctx, t.client, t.bucket, key)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errors.New("missing published HLS object")
	}
	return b, t.throttle(ctx, len(b))
}

func (t *keyTool) put(ctx context.Context, key string, b []byte) error {
	if err := t.throttle(ctx, len(b)); err != nil {
		return err
	}
	_, err := t.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(t.bucket), Key: aws.String(key), ContentType: aws.String(ContentTypeFor(key)), Body: bytes.NewReader(b)})
	return err
}

func (t *keyTool) remove(ctx context.Context, key string) error {
	_, err := t.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(t.bucket), Key: aws.String(key)})
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (t *keyTool) run(parent context.Context, runtime, ttl float64) error {
	ctx, cancel := context.WithTimeout(parent, time.Duration(runtime*float64(time.Second)))
	defer cancel()
	writing := t.write && !t.dry
	lockOpts := AcquireOptions{Client: t.client, Bucket: t.bucket, Platform: PlatformLocal, MaxRuntimeSeconds: runtime, LockTTLSeconds: ComputeLockTTLSeconds(runtime, ttl), Logger: t.logger, Purpose: LeasePurposeTranscode}
	if writing {
		lock, err := AcquireLock(ctx, lockOpts)
		if err != nil {
			return err
		}
		if lock == nil {
			return errors.New("destination lock is held")
		}
		defer releaseAfterRun(lock)
		if err = t.reap(ctx); err != nil {
			return err
		}
	}
	// Named operations are idempotent per output. Whole-bucket operations
	// additionally resume at the first unfinished content after a crash.
	cursor := fmt.Sprintf(".hlskeys/%x.json", sha256.Sum256([]byte(strings.Join([]string{t.command, t.from, t.to, t.keys.current}, "/"))))
	start := ""
	if writing && len(t.ids) == 0 {
		c, err := getJSONObject[string](ctx, t.client, t.bucket, cursor)
		if err != nil {
			return err
		}
		if c != nil {
			start = *c
		}
	}
	counts := map[string]int{}
	total, failed := 0, 0
	defer func() { t.logger.Info("HLS key summary", Fields{"counts": counts, "outputs": total, "failed": failed}) }()
	visit := func(id string) error {
		total++
		state, err := t.output(ctx, id, lockOpts)
		if err != nil {
			failed++
			t.logger.Error("HLS operation failed", Fields{"contentId": id, "error": err.Error()})
			if writing {
				return err
			}
			return nil
		}
		counts[state]++
		t.logger.Info("HLS output", Fields{"contentId": id, "state": state})
		return nil
	}
	if len(t.ids) > 0 {
		for _, id := range t.ids {
			if t.limit > 0 && total >= t.limit {
				break
			}
			if err := visit(id); err != nil {
				return err
			}
		}
	} else {
		scan := ScanOptions{Prefix: "by-id/", StartAfter: start, Filter: func(k string) bool { return strings.HasSuffix(k, "/master.m3u8") }}
		complete := true
		for obj, err := range ScanSource(ctx, t.client, t.bucket, scan) {
			if err != nil {
				return err
			}
			id := strings.TrimSuffix(strings.TrimPrefix(obj.Key, "by-id/"), "/master.m3u8")
			if !contentPattern.MatchString(id) {
				continue
			}
			if t.limit > 0 && total >= t.limit {
				complete = false
				break
			}
			if err = visit(id); err != nil {
				return err
			}
			if writing {
				if err = putJSONObject(ctx, t.client, t.bucket, cursor, obj.Key); err != nil {
					return err
				}
			}
		}
		if writing && complete {
			if err := t.remove(ctx, cursor); err != nil {
				return err
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d HLS outputs failed", failed)
	}
	return ctx.Err()
}

func (t *keyTool) output(ctx context.Context, id string, lockOpts AcquireOptions) (string, error) {
	writing := t.write && !t.dry
	if writing {
		lease, err := AcquireLease(ctx, lockOpts, id)
		if err != nil {
			return "", err
		}
		if lease == nil {
			return "", errors.New("output lease is held")
		}
		defer releaseAfterRun(lease)
		if err = t.recoverPublish(ctx, id); err != nil {
			return "", err
		}
	}
	md, err := ReadMetadata(ctx, t.client, t.bucket, id)
	if err != nil {
		return "", err
	}
	if md == nil || md.ContentID != id {
		return "", errors.New("missing or inconsistent output metadata")
	}
	enc := md.Encryption
	state := "plain"
	if enc != nil && enc.Method != "NONE" {
		if enc.Method != "AES-128" || !kekIDPattern.MatchString(enc.KEK) || !keyURI.MatchString("keys/"+enc.DK+".key") {
			return "", errors.New("invalid encryption metadata")
		}
		state = "encrypted:" + enc.KEK
	}
	switch t.command {
	case "status":
		return state, nil
	case "verify":
		return state, t.verify(ctx, id, enc)
	case "check", "rewrap":
		return state, t.checkKeys(ctx, id, md)
	case "encrypt-existing":
		if state != "plain" {
			return state, nil
		}
	case "decrypt":
		if state == "plain" {
			return state, nil
		}
	case "reencrypt":
		if state == "plain" {
			return "", errors.New("expected encrypted output")
		}
		if enc.Rotation == t.rotation && enc.KEK == t.keys.current {
			return state, nil
		}
	}
	if t.command != "decrypt" && t.keys.current == "" {
		return "", errors.New("a current wrapping key is required")
	}
	if t.dry {
		return "would " + t.command, nil
	}
	return t.command, t.convert(ctx, id, md)
}

// Check every retained envelope, even those still serving an earlier tag.
// Rotation never reads or rewrites a media segment.
func (t *keyTool) checkKeys(ctx context.Context, id string, md *OutputMetadata) error {
	prefix := ByIDPrefix(id) + "keys/"
	current := ""
	if md.Encryption != nil {
		current = md.Encryption.DK
	}
	if t.command == "rewrap" && len(t.keys.keys[t.to]) != 32 {
		return errors.New("missing target KEK")
	}
	found := current == ""
	for obj, err := range ScanSource(ctx, t.client, t.bucket, ScanOptions{Prefix: prefix, Filter: func(k string) bool { return strings.HasSuffix(k, ".json") }}) {
		if err != nil {
			return err
		}
		dkID := strings.TrimSuffix(strings.TrimPrefix(obj.Key, prefix), ".json")
		if !keyURI.MatchString("keys/" + dkID + ".key") {
			return errors.New("invalid wrapped key name")
		}
		var w wrappedKey
		raw, err := t.get(ctx, obj.Key)
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, &w) != nil || !kekIDPattern.MatchString(w.KEK) {
			return errors.New("invalid KEK envelope")
		}
		dk, err := t.keys.unwrap(id, dkID, w)
		if err != nil {
			return fmt.Errorf("cannot unwrap with KEK %s: %w", w.KEK, err)
		}
		if t.command == "rewrap" && w.KEK == t.from {
			t.logger.Info("rewrap key", Fields{"contentId": id, "from": t.from, "to": t.to})
			if !t.dry {
				w, err = t.keys.wrap(id, dkID, t.to, dk)
				if err != nil {
					return err
				}
				if err = putJSONObject(ctx, t.client, t.bucket, obj.Key, w); err != nil {
					return err
				}
			}
		}
		clear(dk)
		if dkID == current {
			found = true
			// Also repairs a crash between envelope replacement and metadata.
			if t.command == "rewrap" && !t.dry && md.Encryption.KEK != w.KEK {
				md.Encryption.KEK = w.KEK
				if err = t.writeEncryption(ctx, id, md.Encryption); err != nil {
					return err
				}
			}
		}
	}
	if !found {
		return errors.New("active wrapped key missing")
	}
	return nil
}

func (t *keyTool) writeEncryption(ctx context.Context, id string, enc *EncryptionMetadata) error {
	md, err := getJSONObject[map[string]json.RawMessage](ctx, t.client, t.bucket, MetadataKey(id))
	if err != nil {
		return err
	}
	if md == nil || *md == nil {
		return errors.New("missing metadata")
	}
	(*md)["encryption"], err = json.Marshal(enc)
	if err != nil {
		return err
	}
	return putJSONObject(ctx, t.client, t.bucket, MetadataKey(id), *md)
}
