package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func storedStatus(t *testing.T, f *schedulerS3, path string) *WorkerStatus {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	body, ok := f.locks[path]
	if !ok {
		return nil
	}
	var s WorkerStatus
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func waitForStatus(t *testing.T, f *schedulerS3, path string, ok func(*WorkerStatus) bool) *WorkerStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s := storedStatus(t, f, path); s != nil && ok(s) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never reached the wanted state: %+v", path, storedStatus(t, f, path))
	return nil
}

func TestWorkerStatusReportsSourceThenIdle(t *testing.T) {
	opts, f := schedulerFixture(t)
	opts.statusInterval, opts.SweepSeconds = 10*time.Millisecond, 300
	opts.Config.ErrorTombstones, opts.Config.TombstoneMaxAttempts = true, 3
	f.objects["source-a"], f.objects["source-b"] = []string{"videos/a.mp4"}, []string{"videos/b.mp4"}
	next := 0
	runScheduled(context.Background(), opts, &next, func(_ context.Context, a pairArgs, _ SourceObject) (processOutcome, error) {
		if a.name != "b" {
			return outcomeCached, nil
		}
		s := waitForStatus(t, f, "dest-b/"+TranscoderStatusKey, func(s *WorkerStatus) bool { return s.Current != nil })
		if s.State != "running" || s.Current.SourceKey != "videos/b.mp4" || s.SweepSeconds != 300 || s.MaxAttempts != 3 || s.Version != 1 {
			t.Errorf("status during an encode = %+v", s)
		}
		// It is renewed while the encode shows no other sign of life.
		waitForStatus(t, f, "dest-b/"+TranscoderStatusKey, func(later *WorkerStatus) bool { return later.UpdatedAt > s.UpdatedAt })
		other := waitForStatus(t, f, "dest-a/"+TranscoderStatusKey, func(*WorkerStatus) bool { return true })
		if other.State != "running" || other.Current != nil {
			t.Errorf("another tenant's status = %+v", other)
		}
		return outcomeTranscoded, nil
	}, false)
	for _, dest := range []string{"dest-a/", "dest-b/"} {
		if s := storedStatus(t, f, dest+TranscoderStatusKey); s == nil || s.State != "idle" || s.Current != nil {
			t.Errorf("%s after the run = %+v", dest, s)
		}
	}
	assertSchedulerLocksReleased(t, f)
}

func TestWorkerStatusIsIdleAfterInterruption(t *testing.T) {
	opts, f := schedulerFixture(t)
	opts.statusInterval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	next := 0
	runScheduled(ctx, opts, &next, func(ctx context.Context, _ pairArgs, _ SourceObject) (processOutcome, error) {
		waitForStatus(t, f, "dest-a/"+ImageHasherStatusKey, func(s *WorkerStatus) bool { return s.Current != nil })
		cancel()
		return 0, ctx.Err()
	}, true)
	if s := storedStatus(t, f, "dest-a/"+ImageHasherStatusKey); s == nil || s.State != "idle" || s.Current != nil || s.SweepSeconds != 0 {
		t.Errorf("status after an interruption = %+v", s)
	}
	assertSchedulerLocksReleased(t, f)
}

func TestWorkerStatusLeavesALostPairAlone(t *testing.T) {
	opts, f := schedulerFixture(t)
	lost, lose := context.WithCancelCause(context.Background())
	r := startStatusReporter(context.Background(), false, 0, 0, time.Hour)
	r.add(&scheduledPair{work: lost, args: pairArgs{
		pair: opts.Config.Pairs[0], destClient: NewS3Client(opts.Config.Pairs[0].Dest), logger: opts.Logger,
	}})
	lose(fmt.Errorf("%w: taken over", errLockLost))
	r.finish()
	if s := storedStatus(t, f, "dest-a/"+TranscoderStatusKey); s != nil {
		t.Errorf("wrote over the new owner's status: %+v", s)
	}
}

func TestWorkerStatusFailureDoesNotFailTheRun(t *testing.T) {
	opts, f := schedulerFixture(t)
	opts.statusInterval = time.Millisecond
	f.failStatus = true
	next := 0
	sum := runScheduled(context.Background(), opts, &next, func(context.Context, pairArgs, SourceObject) (processOutcome, error) {
		time.Sleep(5 * time.Millisecond)
		return outcomeTranscoded, nil
	}, false)
	if sum.Failed != 0 || sum.Processed != 5 {
		t.Errorf("summary = %+v", sum)
	}
	assertSchedulerLocksReleased(t, f)
}
