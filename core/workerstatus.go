package core

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The status objects tell an app's admin view whether the worker is alive and
// what it is encoding. They are advisory: no worker reads them, and failing to
// write one never fails a pass.
const (
	TranscoderStatusKey  = "status/transcoder.json"
	ImageHasherStatusKey = "status/imagehasher.json"

	workerStatusVersion = 1

	statusRunning = "running"
	statusIdle    = "idle"

	defaultStatusInterval = 15 * time.Second
	statusWriteTimeout    = 5 * time.Second
	// statusFinalTimeout is taken from the time a stopping worker has left.
	statusFinalTimeout = 2 * time.Second
)

// WorkerStatus is the body of a status object.
type WorkerStatus struct {
	Version        int    `json:"version"`
	State          string `json:"state"` // "running" during a pass, "idle" after it
	EncoderVersion string `json:"encoderVersion"`
	UpdatedAt      string `json:"updatedAt"`
	PassStartedAt  string `json:"passStartedAt"`
	// SweepSeconds is the longest wait between two passes of a long-running
	// worker. It is absent under cron, where the schedule is not known here.
	SweepSeconds int `json:"sweepSeconds,omitempty"`
	// MaxAttempts is how often a source may fail before it is left alone
	// (TOMBSTONE_MAX_ATTEMPTS), absent when failures are not recorded.
	MaxAttempts int `json:"maxAttempts,omitempty"`
	// Current is the source being processed. Sources that need no work pass
	// too quickly to be shown.
	Current *CurrentSource `json:"current,omitempty"`
}

// CurrentSource names the source a worker is busy with.
type CurrentSource struct {
	SourceKey string `json:"sourceKey"`
	StartedAt string `json:"startedAt"`
}

type statusTarget struct {
	client  *s3.Client
	bucket  string
	logger  *Logger
	work    context.Context // cancelled with errLockLost when another worker owns the bucket
	written string          // the source last written
	at      time.Time
}

// statusReporter writes the status object of every pair whose lock the run
// holds. A run makes little visible progress during a long encode, so it writes
// from its own goroutine.
type statusReporter struct {
	key       string
	sweep     int
	attempts  int
	startedAt string
	interval  time.Duration

	mu      sync.Mutex
	targets []*statusTarget
	owner   *s3.Client // destination client of the pair being processed
	current *CurrentSource
	since   time.Time

	stop context.CancelFunc
	done chan struct{}
}

// startStatusReporter looks for something to write every interval, and writes
// an unchanged status again after four of them.
func startStatusReporter(parent context.Context, images bool, sweepSeconds, maxAttempts int, interval time.Duration) *statusReporter {
	key := TranscoderStatusKey
	if images {
		key = ImageHasherStatusKey
	}
	ctx, stop := context.WithCancel(parent)
	r := &statusReporter{
		key: key, sweep: sweepSeconds, attempts: maxAttempts, startedAt: nowISO(), interval: interval,
		stop: stop, done: make(chan struct{}),
	}
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.write(ctx, statusRunning, statusWriteTimeout)
			}
		}
	}()
	return r
}

// add starts reporting to a pair whose lock is held.
func (r *statusReporter) add(p *scheduledPair) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, &statusTarget{
		client: p.args.destClient, bucket: p.args.pair.Dest.Bucket, logger: p.args.logger, work: p.work,
	})
}

// begin and end bracket the processing of one source.
func (r *statusReporter) begin(a pairArgs, sourceKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owner, r.since = a.destClient, time.Now()
	r.current = &CurrentSource{SourceKey: sourceKey, StartedAt: nowISO()}
}

func (r *statusReporter) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owner, r.current = nil, nil
}

// finish writes the idle status. The pair locks must still be held.
func (r *statusReporter) finish() {
	r.stop()
	<-r.done
	r.end()
	// The run may have been interrupted: this write outlives its context.
	r.write(context.Background(), statusIdle, statusFinalTimeout)
}

func (r *statusReporter) write(parent context.Context, state string, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	r.mu.Lock()
	owner, current := r.owner, r.current
	if time.Since(r.since) < r.interval/2 {
		current = nil // most sources need no work and are gone in a moment
	}
	targets := r.targets[:len(r.targets):len(r.targets)]
	r.mu.Unlock()

	var writes sync.WaitGroup
	for _, t := range targets {
		if errors.Is(context.Cause(t.work), errLockLost) {
			continue
		}
		// Another tenant's source key must not reach this tenant's bucket.
		var mine *CurrentSource
		source := ""
		if current != nil && t.client == owner {
			mine, source = current, current.StartedAt+current.SourceKey
		}
		if state == statusRunning && source == t.written && time.Since(t.at) < 4*r.interval {
			continue
		}
		writes.Go(func() {
			err := putJSONObject(ctx, t.client, t.bucket, r.key, WorkerStatus{
				Version: workerStatusVersion, State: state, EncoderVersion: Version,
				UpdatedAt: nowISO(), PassStartedAt: r.startedAt, SweepSeconds: r.sweep, MaxAttempts: r.attempts, Current: mine,
			})
			if err != nil {
				if parent.Err() == nil {
					t.logger.Warn("failed to write worker status", Fields{"error": err.Error()})
				}
				return
			}
			t.written, t.at = source, time.Now()
		})
	}
	writes.Wait()
}
