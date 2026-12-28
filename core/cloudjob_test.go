package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// cloudFixture is a host with one pair and a cloud front that records the
// jobs it is asked to start. Encoders run only when the test runs them.
type cloudFixture struct {
	t      *testing.T
	fake   *cleanupS3Fake
	opts   OrchestratorOptions
	mu     sync.Mutex
	jobs   []cloudDispatch
	status int // the front's answer
}

func newCloudFixture(t *testing.T) *cloudFixture {
	t.Helper()
	f := &cloudFixture{t: t, fake: &cleanupS3Fake{}, status: http.StatusAccepted}
	endpoint := newCleanupS3Server(t, f.fake)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer cloud-token" {
			t.Errorf("unexpected dispatch %s %q", r.Method, r.Header.Get("Authorization"))
		}
		var job cloudDispatch
		if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.jobs = append(f.jobs, job)
		w.WriteHeader(f.status)
	}))
	t.Cleanup(front.Close)
	source := BucketConfig{Bucket: "src", Endpoint: endpoint, AccessKeyID: "AKID", SecretAccessKey: "SECRET", Region: "us-east-1", Prefix: "videos/", ExcludePrefix: "excluded/"}
	dest := source
	dest.Bucket, dest.Prefix, dest.ExcludePrefix = "dest", "", ""
	f.opts = OrchestratorOptions{Logger: NewLogger(LevelError), Config: &Config{
		Pairs:             []BucketPair{{Source: source, Dest: dest, AutoCrop: AutoCropOff}},
		Ladder:            []LadderRung{{"120p", 160, 120, 150, 64}, {"240p", 320, 240, 300, 64}},
		MaxRuntimeSeconds: 60, BudgetMultiplier: 0.75, LockTTLMultiplier: 1.5, EncodeTimeoutSeconds: 60,
		PerceptualThreshold: 0.95, ErrorTombstones: true, TombstoneMaxAttempts: 3, Platform: PlatformLocal,
		CleanupDeletedSources: true, SceneThreshold: 8, SceneThumbnailThreshold: 12, TrickplayIntervalSeconds: 1,
		CloudEncode: &CloudEncodeConfig{target: &httpTarget{url: front.URL, token: "cloud-token"}, MaxJobs: 2, TimeoutSeconds: 600},
	}}
	return f
}

func (f *cloudFixture) putBytes(bucket, key string, body []byte) {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	f.fake.objects[bucket+"/"+key] = body
}

func (f *cloudFixture) run() RunSummary {
	f.t.Helper()
	sum := RunOnce(context.Background(), f.opts)
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	for key := range f.fake.objects {
		if strings.HasSuffix(key, GlobalLockKey) {
			f.t.Errorf("lock leaked: %s", key)
		}
	}
	return sum
}

func (f *cloudFixture) dispatched() []cloudDispatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs)
}

// encoderConfig is the encoder's own configuration: the pair's buckets and
// keys, and none of the host's encode settings.
func (f *cloudFixture) encoderConfig() *Config {
	pair := f.opts.Config.Pairs[0]
	pair.AutoCrop = AutoCropOff
	return &Config{Pairs: []BucketPair{pair}, Platform: PlatformLocal, Ladder: DefaultLadder}
}

func (f *cloudFixture) encode(job cloudDispatch) error {
	return EncodeCloudJob(context.Background(), f.encoderConfig(), f.opts.Logger, job.Pair, job.Job, false)
}

func (f *cloudFixture) keys(prefix string) []string {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	var keys []string
	for key := range f.fake.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func (f *cloudFixture) client() pairArgs {
	pair := f.opts.Config.Pairs[0]
	return pairArgs{pair: pair, name: "pair-0", cfg: f.opts.Config, logger: f.opts.Logger, sourceClient: NewS3Client(pair.Source), destClient: NewS3Client(pair.Dest)}
}

func (f *cloudFixture) mapping(key string) *SourceMapping {
	f.t.Helper()
	m, err := ReadMapping(context.Background(), f.client().destClient, "dest", key)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *cloudFixture) job(id string) cloudJob {
	f.t.Helper()
	var job cloudJob
	mustDecodeFake(f.t, f.fake, "dest", cloudJobKey(id), &job)
	return job
}

func (f *cloudFixture) expire(id string) {
	job := f.job(id)
	job.ExpiresAt = time.Now().Add(-time.Hour)
	f.fake.put("dest", cloudJobKey(id), job)
}

// claimedAgo leaves the claim of an encoder that was killed that long ago.
func (f *cloudFixture) claimedAgo(id string, ago time.Duration) {
	f.fake.put("dest", cloudClaimKey(id), LockBody{
		WorkerID: "killed", Purpose: f.job(id).Nonce, LockTTLSeconds: cloudLeaseTTLSeconds,
		StartedAt: time.Now().Add(-ago).UTC().Format(time.RFC3339Nano),
	})
}

func smallVideo(t *testing.T, pattern string) []byte {
	t.Helper()
	requireFfmpeg(t)
	src := filepath.Join(t.TempDir(), "source.mp4")
	if out, err := exec.Command(findFfmpeg(), "-v", "error", "-f", "lavfi", "-i", pattern+"=size=320x240:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440", "-t", "3", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", src).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return mustRead(t, src)
}

func TestCloudEncodeEndToEnd(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		name := "clear"
		if encrypted {
			name = "encrypted"
		}
		t.Run(name, func(t *testing.T) {
			f := newCloudFixture(t)
			f.opts.Config.Trickplay, f.opts.Config.SceneAnalysis = true, true
			if encrypted {
				f.opts.Config.Pairs[0].hls = testHLSKeys()
			}
			const key = "videos/one.mp4"
			f.putBytes("src", key, smallVideo(t, "testsrc2"))

			if sum := f.run(); sum.Dispatched != 1 || sum.Processed != 0 || sum.Failed != 0 {
				t.Fatalf("first pass: %+v", sum)
			}
			jobs := f.dispatched()
			if len(jobs) != 1 || jobs[0].Pair != "pair-0" {
				t.Fatalf("dispatched %+v", jobs)
			}
			// While it runs, passes wait for it and dispatch nothing more.
			if sum := f.run(); sum.Pending != 1 || sum.Dispatched != 0 {
				t.Fatalf("second pass: %+v", sum)
			}
			if err := f.encode(jobs[0]); err != nil {
				t.Fatal(err)
			}
			// Nothing is visible until the host publishes it.
			if f.mapping(key) != nil || len(f.keys("dest/fingerprints/index")) != 0 {
				t.Fatal("the encoder wrote shared state")
			}
			for _, k := range f.keys("dest/by-id/") {
				if strings.HasSuffix(k, "/master.m3u8") || strings.HasSuffix(k, "/metadata.json") || strings.HasSuffix(k, "/.processing") {
					t.Fatalf("the encoder left %s", k)
				}
			}
			// A second delivery of the same job does nothing.
			if err := f.encode(jobs[0]); err == nil {
				t.Fatal("a job was encoded twice")
			}

			if sum := f.run(); sum.Processed != 1 || sum.Cached != 1 || sum.Failed != 0 {
				t.Fatalf("publishing pass: %+v", sum)
			}
			m := f.mapping(key)
			if m == nil {
				t.Fatal("no mapping")
			}
			var md OutputMetadata
			mustDecodeFake(t, f.fake, "dest", MetadataKey(m.ContentID), &md)
			if len(md.Ladder) != 2 || md.Trickplay == nil || !md.HasCurrentSceneAnalysis() || md.PerceptualMatches == nil || md.Encryption == nil || (md.Encryption.Method == "AES-128") != encrypted {
				t.Fatalf("metadata %+v", md)
			}
			ctx, a := context.Background(), f.client()
			frame, err := ExtractHLSFrame(ctx, bucketHLSGetter(a, m.ContentID), 1000, t.TempDir())
			if err != nil {
				t.Fatalf("the published output does not play: %v", err)
			}
			if frame.FullPath == "" {
				t.Fatal("no frame")
			}
			idx, err := ReadIndex(ctx, a.destClient, "dest")
			if err != nil || len(idx.Entries) != 1 || idx.Entries[0].ContentID != m.ContentID {
				t.Fatalf("index %+v %v", idx, err)
			}
			refs, err := ReadRefs(ctx, a.destClient, "dest", m.ContentID)
			if err != nil || refs == nil || !slices.Equal(refs.SourceKeys, []string{key}) {
				t.Fatalf("refs %+v %v", refs, err)
			}
			if left := append(f.keys("dest/"+cloudJobPrefix), f.keys("dest/"+intentPrefix)...); len(left) != 0 {
				t.Fatalf("leftover job objects %v", left)
			}
			if sum := f.run(); sum.Cached != 1 || sum.Dispatched != 0 || len(f.dispatched()) != 1 {
				t.Fatalf("settled pass: %+v", sum)
			}
		})
	}
}

func TestCloudFailuresFallBackToTheHost(t *testing.T) {
	video := smallVideo(t, "testsrc2")
	const key = "videos/one.mp4"
	cases := map[string]func(t *testing.T, f *cloudFixture){
		"dispatch refused": func(t *testing.T, f *cloudFixture) {
			f.status = http.StatusUnauthorized
		},
		"encoder never answers": func(t *testing.T, f *cloudFixture) {
			f.run()
			f.expire(f.dispatched()[0].Job)
		},
		"no encoder takes the job": func(t *testing.T, f *cloudFixture) {
			f.run()
			id := f.dispatched()[0].Job
			job := f.job(id)
			job.DispatchedAt, job.ExpiresAt = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
			f.fake.put("dest", cloudJobKey(id), job)
		},
		"encoder died while uploading": func(t *testing.T, f *cloudFixture) {
			f.run()
			id := f.dispatched()[0].Job
			orphan := "sha256:" + strings.Repeat("e", 64)
			f.claimedAgo(id, cloudRestartGrace+time.Hour)
			f.fake.put("dest", cloudUploadKey(id), cloudUpload{Nonce: f.job(id).Nonce, ContentID: orphan})
			f.fake.put("dest", ByIDPrefix(orphan)+"120p/seg_x.m4s", "partial")
		},
		"another encoder version": func(t *testing.T, f *cloudFixture) {
			f.run()
			id := f.dispatched()[0].Job
			job := f.job(id)
			job.EncoderVersion = "9.9.9"
			f.fake.put("dest", cloudJobKey(id), job)
			if err := f.encode(f.dispatched()[0]); err == nil || !strings.Contains(err.Error(), "same image") {
				t.Fatalf("error %v", err)
			}
			job.EncoderVersion = Version
			f.fake.put("dest", cloudJobKey(id), job)
		},
		"encoder without the encryption key": func(t *testing.T, f *cloudFixture) {
			f.opts.Config.Pairs[0].hls = testHLSKeys()
			f.run()
			cfg := f.encoderConfig()
			cfg.Pairs[0].hls = hlsKeys{}
			job := f.dispatched()[0]
			if err := EncodeCloudJob(context.Background(), cfg, f.opts.Logger, job.Pair, job.Job, false); err == nil {
				t.Fatal("encoded in the clear for a pair that encrypts")
			}
		},
		"uploaded files went missing": func(t *testing.T, f *cloudFixture) {
			f.run()
			if err := f.encode(f.dispatched()[0]); err != nil {
				t.Fatal(err)
			}
			f.fake.mu.Lock()
			defer f.fake.mu.Unlock()
			for k := range f.fake.objects {
				if strings.HasSuffix(k, ".m4s") {
					delete(f.fake.objects, k)
					return
				}
			}
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			f := newCloudFixture(t)
			f.putBytes("src", key, video)
			prepare(t, f)
			sum := f.run()
			if sum.Processed != 1 || sum.Dispatched != 0 || sum.Failed != 0 {
				t.Fatalf("summary %+v", sum)
			}
			m := f.mapping(key)
			if m == nil {
				t.Fatal("the host did not encode it")
			}
			if n := len(f.dispatched()); n != 1 {
				t.Fatalf("dispatched %d times, want one cloud attempt", n)
			}
			for _, k := range f.keys("dest/by-id/") {
				if !strings.HasPrefix(k, "dest/"+ByIDPrefix(m.ContentID)) {
					t.Errorf("orphaned upload %s", k)
				}
			}
			// The record is dropped once the host's output is published.
			f.run()
			if left := f.keys("dest/" + cloudJobPrefix); len(left) != 0 {
				t.Fatalf("leftover job objects %v", left)
			}
		})
	}
}

func TestCloudQueueLimitsAndDrains(t *testing.T) {
	f := newCloudFixture(t)
	for _, name := range []string{"a", "b", "c"} {
		f.putBytes("src", "videos/"+name+".mp4", []byte(name))
	}
	if sum := f.run(); sum.Dispatched != 2 || sum.Pending != 1 || sum.Failed != 0 {
		t.Fatalf("over the limit: %+v", sum)
	}
	// A provider that is full is not a failure: the source stays in line.
	f.status = http.StatusTooManyRequests
	f.opts.Config.CloudEncode.MaxJobs = 3
	if sum := f.run(); sum.Dispatched != 0 || sum.Pending != 3 || len(f.keys("dest/"+cloudJobPrefix)) != 2 {
		t.Fatalf("provider full: %+v", sum)
	}
	f.status = http.StatusAccepted
	if sum := f.run(); sum.Dispatched != 1 || sum.Pending != 2 {
		t.Fatalf("after the provider recovered: %+v", sum)
	}
	// MaxJobs 0 leaves running jobs alone and gives new sources to the host,
	// which fails on this one because it is not a video.
	f.opts.Config.CloudEncode.MaxJobs = 0
	f.putBytes("src", "videos/d.mp4", []byte("d"))
	if sum := f.run(); sum.Dispatched != 0 || sum.Pending != 3 || sum.Failed != 1 {
		t.Fatalf("draining: %+v", sum)
	}
}

func TestCloudJobWhoseSourceWasWithdrawn(t *testing.T) {
	video := smallVideo(t, "testsrc2")
	const key = "videos/one.mp4"
	for name, withdraw := range map[string]func(f *cloudFixture){
		"deleted": func(f *cloudFixture) {
			f.fake.mu.Lock()
			defer f.fake.mu.Unlock()
			delete(f.fake.objects, "src/"+key)
		},
		"excluded": func(f *cloudFixture) { f.fake.put("src", ExclusionMarkerKey("excluded/", key), "x") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCloudFixture(t)
			f.putBytes("src", key, video)
			f.run()
			if err := f.encode(f.dispatched()[0]); err != nil {
				t.Fatal(err)
			}
			withdraw(f)
			if sum := f.run(); sum.Processed != 0 || sum.Failed != 0 {
				t.Fatalf("summary %+v", sum)
			}
			left := slices.Concat(f.keys("dest/by-id/"), f.keys("dest/mappings/"), f.keys("dest/fingerprints/"), f.keys("dest/"+cloudJobPrefix))
			if len(left) != 0 {
				t.Fatalf("withdrawn source left %v", left)
			}
		})
	}
}

func TestCloudJobsForTheSameBytes(t *testing.T) {
	video := smallVideo(t, "testsrc2")
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", video)
	f.putBytes("src", "videos/two.mp4", video)
	f.run()
	for _, job := range f.dispatched() {
		if err := f.encode(job); err != nil {
			t.Fatal(err)
		}
	}
	// Both encoded, because neither was published yet. One is published and
	// the other's upload is removed.
	if sum := f.run(); sum.Processed != 1 || sum.Deduped != 1 || sum.Failed != 0 {
		t.Fatalf("summary %+v", sum)
	}
	one, two := f.mapping("videos/one.mp4"), f.mapping("videos/two.mp4")
	if one == nil || two == nil || one.ContentID != two.ContentID {
		t.Fatalf("mappings %+v %+v", one, two)
	}
	playlists := 0
	for _, k := range f.keys("dest/" + ByIDPrefix(one.ContentID)) {
		if strings.HasSuffix(k, ".m3u8") {
			playlists++
		}
	}
	if playlists != 3 {
		t.Fatalf("%d playlists left, want one output's master and two renditions", playlists)
	}
	if _, err := ExtractHLSFrame(context.Background(), bucketHLSGetter(f.client(), one.ContentID), 1000, t.TempDir()); err != nil {
		t.Fatalf("the published output lost files: %v", err)
	}
	// A third copy finds the published output and uploads nothing.
	f.putBytes("src", "videos/three.mp4", video)
	f.run()
	before := len(f.keys("dest/by-id/"))
	if err := f.encode(f.dispatched()[2]); err != nil {
		t.Fatal(err)
	}
	if got := len(f.keys("dest/by-id/")); got != before {
		t.Fatalf("a published content grew from %d to %d objects", before, got)
	}
	if sum := f.run(); sum.Deduped != 1 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestCloudPublishResumesAfterACrash(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		f := newCloudFixture(t)
		if encrypted {
			f.opts.Config.Pairs[0].hls = testHLSKeys()
		}
		const key = "videos/one.mp4"
		f.putBytes("src", key, smallVideo(t, "testsrc2"))
		f.run()
		if err := f.encode(f.dispatched()[0]); err != nil {
			t.Fatal(err)
		}
		saved := map[string][]byte{}
		for _, k := range f.keys("dest/" + cloudJobPrefix) {
			saved[k] = f.fake.objects[k]
		}
		if sum := f.run(); sum.Processed != 1 {
			t.Fatalf("summary %+v", sum)
		}
		id := f.mapping(key).ContentID
		files := f.keys("dest/" + ByIDPrefix(id))
		// The host died after the master playlist went live, before the
		// mapping: the job is still there.
		f.fake.mu.Lock()
		for k, body := range saved {
			f.fake.objects[k] = body
		}
		delete(f.fake.objects, "dest/"+MappingKey(key))
		f.fake.mu.Unlock()
		if sum := f.run(); sum.Processed != 1 || sum.Deduped != 0 || sum.Failed != 0 || len(f.dispatched()) != 1 {
			t.Fatalf("after the crash: %+v", sum)
		}
		if m := f.mapping(key); m == nil || m.ContentID != id {
			t.Fatalf("mapping %+v", m)
		}
		if got := f.keys("dest/" + ByIDPrefix(id)); !slices.Equal(got, files) {
			t.Fatalf("files changed:\n%v\n%v", files, got)
		}
	}
}

func TestCloudJobListingFailureSkipsThePair(t *testing.T) {
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", []byte("x"))
	f.fake.failListPrefix = cloudJobPrefix
	if sum := f.run(); sum.Failed != 1 || sum.Dispatched != 0 || f.fake.getCount("src", "videos/one.mp4") != 0 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestCloudResultMustMatchThePair(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	valid := func() *cloudRecord {
		return &cloudRecord{result: &cloudResult{
			Status: cloudEncoded, ContentID: id,
			Master:   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,RESOLUTION=160x120\n120p/index_ab.m3u8\n",
			Files:    []string{"120p/index_ab.m3u8", "120p/init_x.mp4"},
			Metadata: &OutputMetadata{ContentID: id, EncoderVersion: Version, Ladder: []LadderRung{{Name: "120p"}}, Encryption: &EncryptionMetadata{Method: "NONE"}},
		}}
	}
	clear, encrypting := pairArgs{}, pairArgs{pair: BucketPair{hls: testHLSKeys()}}
	if err := checkCloudResult(clear, valid()); err != nil {
		t.Fatal(err)
	}
	if err := checkCloudResult(encrypting, valid()); !errors.Is(err, errCloudResultUnusable) {
		t.Errorf("a clear output for a pair that encrypts: %v", err)
	}
	for name, change := range map[string]func(*cloudResult){
		"content id":       func(r *cloudResult) { r.ContentID = "sha256:../../x" },
		"other content":    func(r *cloudResult) { r.Metadata.ContentID = "sha256:" + strings.Repeat("b", 64) },
		"version":          func(r *cloudResult) { r.Metadata.EncoderVersion = "0.0.1" },
		"traversal":        func(r *cloudResult) { r.Files = append(r.Files, "../other/seg_1.m4s") },
		"master in files":  func(r *cloudResult) { r.Files = append(r.Files, "master.m3u8") },
		"missing playlist": func(r *cloudResult) { r.Files = r.Files[1:] },
		"empty master":     func(r *cloudResult) { r.Master = "" },
		"no metadata":      func(r *cloudResult) { r.Metadata = nil },
	} {
		r := valid()
		change(r.result)
		if err := checkCloudResult(clear, r); !errors.Is(err, errCloudResultUnusable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCloudEncoderHandler(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	started, finish := make(chan string, 4), make(chan error)
	woken := make(chan string, 4)
	host := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { woken <- r.Header.Get("Authorization") }))
	defer host.Close()
	encoder := &CloudEncoder{
		Logger: NewLogger(LevelError), WakeURL: host.URL, WakeToken: "wake",
		encode: func(_ context.Context, pair, job string) error {
			started <- pair + "/" + job
			return <-finish
		},
	}
	handler, wait := encoder.handler(context.Background(), "secret")
	server := httptest.NewServer(handler)
	defer server.Close()
	post := func(token, body, prefer string) int {
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/encode", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Prefer", prefer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		res.Body.Close()
		return res.StatusCode
	}
	body := `{"pair":"vora","job":"` + id + `"}`
	if got := post("wrong", body, ""); got != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", got)
	}
	if got := post("secret", `{"pair":"vora","job":"../../x"}`, ""); got != http.StatusBadRequest {
		t.Fatalf("bad job id: %d", got)
	}
	if got := post("secret", body, "respond-async"); got != http.StatusAccepted {
		t.Fatalf("async: %d", got)
	}
	if got := <-started; got != "vora/"+id {
		t.Fatalf("started %s", got)
	}
	if got := post("secret", body, ""); got != http.StatusTooManyRequests {
		t.Fatalf("while busy: %d", got)
	}
	finish <- nil
	if got := <-woken; got != "Bearer wake" {
		t.Fatalf("host woken with %q", got)
	}
	wait()
	// Without the preference the answer is the job's outcome.
	for _, want := range []struct {
		err    error
		status int
	}{{nil, http.StatusOK}, {errors.New("boom"), http.StatusInternalServerError}} {
		go func() { <-started; finish <- want.err }()
		if got := post("secret", body, ""); got != want.status {
			t.Fatalf("sync with %v: %d", want.err, got)
		}
		wait()
	}
}

func TestCloudEncodeConfig(t *testing.T) {
	names := []string{"TARGET", "TOKEN", "MAX_JOBS", "TIMEOUT_SECONDS", "MAX_SOURCE_BYTES", "FALLBACK", "IMAGE",
		"ACCESS_KEY_ID", "SECRET_ACCESS_KEY", "TENANT_ID", "CLIENT_ID", "CLIENT_SECRET", "JOB_DEFINITION"}
	load := func(env map[string]string) (*CloudEncodeConfig, error) {
		for _, k := range names {
			t.Setenv("CLOUD_ENCODE_"+k, env[k])
		}
		return loadCloudEncode()
	}
	if c, err := load(nil); c != nil || err != nil {
		t.Fatalf("on by default: %+v %v", c, err)
	}
	const (
		web    = "https://encode.example.test/jobs"
		lambda = "arn:aws:lambda:eu-west-1:123456789012:function:video-encoder"
		queue  = "arn:aws:batch:eu-west-1:123456789012:job-queue/video-encoder"
		batch  = "https://account.westeurope.batch.azure.com/jobs/encode"
	)
	c, err := load(map[string]string{"TARGET": web, "TOKEN": "t"})
	if err != nil || c.MaxJobs != 2 || c.TimeoutSeconds != 7200 || c.MaxSourceBytes != 0 || c.NoFallback {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = load(map[string]string{"TARGET": lambda, "ACCESS_KEY_ID": "AKID", "SECRET_ACCESS_KEY": "s", "MAX_SOURCE_BYTES": "1000"})
	if err != nil || c.MaxSourceBytes != 1000 {
		t.Fatalf("%+v %v", c, err)
	}
	if l, ok := c.target.(*lambdaTarget); !ok || l.region != "eu-west-1" || l.endpoint != "https://lambda.eu-west-1.amazonaws.com" {
		t.Fatalf("%+v", c.target)
	}
	c, err = load(map[string]string{"TARGET": queue, "ACCESS_KEY_ID": "AKID", "SECRET_ACCESS_KEY": "s", "JOB_DEFINITION": "video-encoder"})
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := c.target.(*awsBatchTarget); !ok || b.queue != queue || b.definition != "video-encoder" || b.endpoint != "https://batch.eu-west-1.amazonaws.com" {
		t.Fatalf("%+v", c.target)
	}
	azure := map[string]string{"TARGET": batch, "IMAGE": "ghcr.io/example/encoder:1", "TENANT_ID": "tenant", "CLIENT_ID": "id", "CLIENT_SECRET": "s", "FALLBACK": "none"}
	c, err = load(azure)
	if err != nil || !c.NoFallback {
		t.Fatalf("%+v %v", c, err)
	}
	if b, ok := c.target.(*azureBatchTarget); !ok || b.tokenURL != "https://login.microsoftonline.com/tenant/oauth2/v2.0/token" {
		t.Fatalf("%+v", c.target)
	}
	if _, err := load(map[string]string{"TARGET": "http://127.0.0.1:8080/encode", "TOKEN": "t", "MAX_JOBS": "0"}); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"no token":                 {"TARGET": web},
		"clear http":               {"TARGET": "http://encode.example.test", "TOKEN": "t"},
		"not a url":                {"TARGET": "encode", "TOKEN": "t"},
		"fraction":                 {"TARGET": web, "TOKEN": "t", "MAX_JOBS": "1.5"},
		"negative":                 {"TARGET": web, "TOKEN": "t", "MAX_JOBS": "-1"},
		"short timeout":            {"TARGET": web, "TOKEN": "t", "TIMEOUT_SECONDS": "10"},
		"unknown fallback":         {"TARGET": web, "TOKEN": "t", "FALLBACK": "cloud"},
		"no fallback, size limit":  {"TARGET": web, "TOKEN": "t", "FALLBACK": "none", "MAX_SOURCE_BYTES": "5"},
		"no fallback, no jobs":     {"TARGET": web, "TOKEN": "t", "FALLBACK": "none", "MAX_JOBS": "0"},
		"lambda without its key":   {"TARGET": lambda, "TOKEN": "t"},
		"queue, no definition":     {"TARGET": queue, "ACCESS_KEY_ID": "AKID", "SECRET_ACCESS_KEY": "s"},
		"batch without its secret": {"TARGET": batch, "TOKEN": "t"},
		"batch account, no job":    {"TARGET": "https://account.westeurope.batch.azure.com", "IMAGE": "i", "TENANT_ID": "t", "CLIENT_ID": "c", "CLIENT_SECRET": "s"},
	} {
		if _, err := load(env); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	load(azure)
	t.Setenv("ERROR_TOMBSTONES", "false")
	if _, err := loadCloudEncode(); err == nil {
		t.Error("retries without a limit were accepted")
	}
}

func TestCloudHostThatCannotEncode(t *testing.T) {
	video := smallVideo(t, "testsrc2")
	const key = "videos/one.mp4"
	f := newCloudFixture(t)
	f.opts.Config.CloudEncode.NoFallback = true
	f.putBytes("src", key, video)
	// A provider that can't be reached is no fault of the video.
	f.status = http.StatusForbidden
	for range 4 {
		if sum := f.run(); sum.Failed != 1 || sum.Processed != 0 {
			t.Fatalf("provider down: %+v", sum)
		}
	}
	if left := append(f.keys("dest/errors/"), f.keys("dest/"+cloudJobPrefix)...); len(left) != 0 {
		t.Fatalf("blamed the video: %v", left)
	}
	f.status = http.StatusAccepted
	f.run()
	// Nor is one that has no machine to give.
	id := f.dispatched()[len(f.dispatched())-1].Job
	job := f.job(id)
	job.DispatchedAt = time.Now().Add(-time.Hour)
	f.fake.put("dest", cloudJobKey(id), job)
	if sum := f.run(); sum.Failed != 1 || sum.Dispatched != 1 || len(f.keys("dest/errors/")) != 0 {
		t.Fatalf("no capacity: %+v", sum)
	}
	// Each encode that fails is tried again in the cloud, up to the limit.
	for attempt := 1; attempt <= 3; attempt++ {
		jobs := f.dispatched()
		f.claimedAgo(jobs[len(jobs)-1].Job, cloudRestartGrace+time.Hour)
		sum := f.run()
		again := attempt < 3
		if sum.Failed != 1 || sum.Processed != 0 || (sum.Dispatched == 1) != again || (sum.Errored == 1) == again {
			t.Fatalf("attempt %d: %+v", attempt, sum)
		}
	}
	if len(f.keys("dest/by-id/")) != 0 || f.mapping(key) != nil {
		t.Fatal("the host encoded it")
	}
	if left := f.keys("dest/" + cloudJobPrefix); len(left) != 0 {
		t.Fatalf("leftover job objects %v", left)
	}
}

func TestCloudLeavesLargeSourcesToTheHost(t *testing.T) {
	f := newCloudFixture(t)
	video := smallVideo(t, "testsrc2")
	f.opts.Config.CloudEncode.MaxSourceBytes = int64(len(video)) - 1
	f.putBytes("src", "videos/one.mp4", video)
	if sum := f.run(); sum.Processed != 1 || sum.Dispatched != 0 {
		t.Fatalf("summary %+v", sum)
	}
}

// The host's length limit travels with the job, and its fallback applies the
// same one: neither side encodes a source that the other would refuse.
func TestCloudEncoderAppliesTheHostsLengthLimit(t *testing.T) {
	const key = "videos/one.mp4"
	f := newCloudFixture(t)
	f.opts.Config.MaxSourceDurationSeconds = 2
	f.putBytes("src", key, smallVideo(t, "testsrc2")) // three seconds
	f.run()
	if err := f.encode(f.dispatched()[0]); err == nil || !strings.Contains(err.Error(), "MAX_SOURCE_DURATION_SECONDS") {
		t.Fatalf("error %v", err)
	}
	if sum := f.run(); sum.Failed != 1 || sum.Processed != 0 || sum.Dispatched != 0 {
		t.Fatalf("summary %+v", sum)
	}
	if len(f.keys("dest/by-id/")) != 0 || f.mapping(key) != nil {
		t.Fatal("a source over the limit was published")
	}
	var tomb ErrorTombstone
	mustDecodeFake(t, f.fake, "dest", TombstoneKey(key), &tomb)
	if tomb.Attempts != 1 || !strings.Contains(tomb.Error, "MAX_SOURCE_DURATION_SECONDS") {
		t.Fatalf("tombstone %+v", tomb)
	}
}

// setForTest changes a package variable until the test ends.
func setForTest[T any](t *testing.T, v *T, value T) {
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

func TestCloudJobRestartedAfterItsMachineWasTaken(t *testing.T) {
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", smallVideo(t, "testsrc2"))
	f.run()
	job := f.dispatched()[0]
	// The host gives the provider time to start the job again.
	f.claimedAgo(job.Job, 8*time.Minute)
	if sum := f.run(); sum.Pending != 1 || sum.Processed != 0 {
		t.Fatalf("while the job may restart: %+v", sum)
	}
	// The second encoder waits out the first one's claim, then takes over.
	setForTest(t, &cloudLeaseTTLSeconds, 2)
	f.claimedAgo(job.Job, time.Second)
	if err := f.encode(job); err != nil {
		t.Fatal(err)
	}
	if sum := f.run(); sum.Processed != 1 || sum.Failed != 0 || len(f.keys("dest/"+cloudJobPrefix)) != 0 {
		t.Fatalf("summary %+v, left %v", sum, f.keys("dest/"+cloudJobPrefix))
	}
}

func TestCloudJobInterruptedAndStartedAgain(t *testing.T) {
	setForTest(t, &cloudLeaseTTLSeconds, 2)
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", smallVideo(t, "testsrc2"))
	f.run()
	job := f.dispatched()[0]
	ctx, interrupt := context.WithCancel(context.Background())
	go func() {
		for len(f.keys("dest/"+cloudClaimKey(job.Job))) == 0 {
			time.Sleep(time.Millisecond)
		}
		interrupt()
	}()
	e := &CloudEncoder{Config: f.encoderConfig(), Logger: f.opts.Logger, Restarts: true}
	if err := e.Run(ctx, job.Pair, job.Job); !errors.Is(err, ErrCloudInterrupted) {
		t.Fatalf("error %v", err)
	}
	// The host neither gives up nor takes the video itself.
	if sum := f.run(); sum.Pending != 1 || sum.Processed != 0 || len(f.keys("dest/"+cloudResultKey(job.Job))) != 0 {
		t.Fatalf("after the interruption: %+v", sum)
	}
	if err := e.Run(context.Background(), job.Pair, job.Job); err != nil {
		t.Fatal(err)
	}
	if sum := f.run(); sum.Processed != 1 || sum.Failed != 0 || len(f.keys("dest/"+cloudJobPrefix)) != 0 {
		t.Fatalf("summary %+v, left %v", sum, f.keys("dest/"+cloudJobPrefix))
	}
}

func TestCloudJobDeliveredTwice(t *testing.T) {
	setForTest(t, &cloudLeaseTTLSeconds, 1)
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", smallVideo(t, "testsrc2"))
	f.run()
	job := f.dispatched()[0]
	a := f.client()
	first, err := AcquireLock(context.Background(), AcquireOptions{Client: a.destClient, Bucket: "dest", Key: cloudClaimKey(job.Job), LockTTLSeconds: 1, Purpose: f.job(job.Job).Nonce, Logger: a.logger})
	if err != nil || first == nil {
		t.Fatal(first, err)
	}
	first.KeepAlive(func(err error) { t.Error(err) })
	if err := f.encode(job); err == nil || !strings.Contains(err.Error(), "another encoder") {
		t.Fatalf("error %v", err)
	}
	first.Release(context.Background())
	if len(f.keys("dest/by-id/")) != 0 {
		t.Fatal("the second delivery uploaded something")
	}
}

func TestCloudEncoderReportsTheProvidersTimeLimit(t *testing.T) {
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", smallVideo(t, "testsrc2"))
	f.run()
	job := f.dispatched()[0]
	ctx, cancel := context.WithTimeout(context.Background(), cloudReportTime+20*time.Millisecond)
	defer cancel()
	e := &CloudEncoder{Config: f.encoderConfig(), Logger: f.opts.Logger}
	event, _ := json.Marshal(job)
	if err := e.LambdaHandler(ctx, event); !errors.Is(err, errCloudTimeLimit) {
		t.Fatalf("error %v", err)
	}
	var result cloudResult
	mustDecodeFake(t, f.fake, "dest", cloudResultKey(job.Job), &result)
	if result.Status != cloudFailed || !strings.Contains(result.Error, "time limit") {
		t.Fatalf("result %+v", result)
	}
	if err := e.LambdaHandler(ctx, []byte(`{"Records":[]}`)); err == nil {
		t.Fatal("accepted an event that is not a job")
	}
}

func TestCronRunPublishesItsOwnCloudEncodes(t *testing.T) {
	setForTest(t, &cloudPollInterval, 20*time.Millisecond)
	f := newCloudFixture(t)
	f.putBytes("src", "videos/one.mp4", smallVideo(t, "testsrc2"))
	passes := 0
	opts := ServeOptions{
		Logger: f.opts.Logger, AwaitFor: time.Minute,
		Run: func(context.Context) RunSummary {
			passes++
			sum := f.run()
			if passes == 1 {
				go func() { _ = f.encode(f.dispatched()[0]) }()
			}
			return sum
		},
		Await: func(ctx context.Context) bool { return AwaitCloudResult(ctx, f.opts.Config, f.opts.Logger) },
	}
	if sum, err := Serve(context.Background(), opts); err != nil || sum.Processed != 1 || passes != 2 {
		t.Fatalf("%+v %v after %d passes", sum, err, passes)
	}
	// It does not outstay its budget.
	f.putBytes("src", "videos/two.mp4", []byte("two"))
	opts.AwaitFor, passes = 100*time.Millisecond, 5
	if sum, err := Serve(context.Background(), opts); err != nil || sum.Dispatched != 1 || passes != 6 {
		t.Fatalf("%+v %v after %d passes", sum, err, passes)
	}
}
