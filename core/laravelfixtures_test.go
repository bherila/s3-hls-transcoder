package core

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The Laravel package (laravel/) reads these records in applications. Its tests
// use the files this test compares with, so a change to a record here shows up
// there. After an intended change, run this test with UPDATE_FIXTURES=1, then
// the package's own tests.
func TestLaravelFixturesMatchTheRecords(t *testing.T) {
	dir := filepath.Join("..", "laravel", "tests", "fixtures")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		t.Skip("only the compiled test is here, not the repository") // the images job in ci.yml
	}
	const source, job = "uploads/2026/wedding.mp4", "0123456789abcdef0123456789abcdef"
	at := time.Date(2026, 6, 1, 10, 0, 0, 123_000_000, time.UTC)
	iso := func(d time.Duration) string { return at.Add(d).Format("2006-01-02T15:04:05.000Z") }

	for name, record := range map[string]any{
		"status-running.json": WorkerStatus{
			Version: workerStatusVersion, State: statusRunning, EncoderVersion: "0.3.0", UpdatedAt: iso(0), PassStartedAt: iso(-2 * time.Minute),
			SweepSeconds: 900, MaxAttempts: 3, Current: &CurrentSource{SourceKey: source, StartedAt: iso(-time.Minute)},
		},
		"status-idle-cron.json": WorkerStatus{
			Version: workerStatusVersion, State: statusIdle, EncoderVersion: "0.3.0", UpdatedAt: iso(0), PassStartedAt: iso(-2 * time.Minute),
		},
		"failure.json": ErrorTombstone{
			SourceKey: source, SourceEtag: "etag", SourceSize: 4096, SourceLastModified: iso(-time.Hour),
			Error: "ffprobe failed: moov atom not found", FailedAt: iso(-time.Minute), Attempts: 3, EncoderVersion: "0.3.0",
		},
		"cloud-job.json": cloudJob{
			ID: job, Nonce: "nonce", SourceBucket: "source", SourceEndpoint: "https://s3.example.test", SourceKey: source, SourceEtag: "etag",
			SourceSize: 4096, EncoderVersion: "0.3.0", DispatchedAt: at.Add(-5 * time.Minute), ExpiresAt: at.Add(time.Hour),
		},
		"cloud-job-host-only.json": cloudJob{
			ID: job, Nonce: "nonce", SourceKey: source, DispatchedAt: at.Add(-5 * time.Minute), ExpiresAt: at.Add(time.Hour), HostOnly: "timed out",
		},
		"cloud-claim.json": LockBody{
			WorkerID: "worker", Platform: "cloud", Hostname: "host", StartedAt: iso(-4 * time.Minute), ExpectedEndBy: iso(time.Minute), LockTTLSeconds: 300.5,
		},
	} {
		want, err := json.MarshalIndent(record, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, '\n')
		path := filepath.Join(dir, name)
		if os.Getenv("UPDATE_FIXTURES") != "" {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from what the worker writes (%v). Update laravel/ with it: see this test.", name, err)
		}
	}
}

// The object names the package looks for.
func TestLaravelObjectNames(t *testing.T) {
	for got, want := range map[string]string{
		TranscoderStatusKey: "status/transcoder.json", ImageHasherStatusKey: "status/imagehasher.json",
		TombstoneKey("a/b.mp4"): "errors/a/b.mp4.json", cloudJobPrefix: "cloud-jobs/",
	} {
		if got != want {
			t.Errorf("%q is no longer %q, which laravel/src/RecordReader.php reads", got, want)
		}
	}
}
