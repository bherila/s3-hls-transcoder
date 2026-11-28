// Command framegrabber extracts exact video frames on request. An app writes
// frame-requests/<contentId>/<ms>.json to its source bucket; the worker cuts
// the frame presented at that playback time from the highest-resolution HLS
// rendition already in the destination bucket and writes
// by-id/<contentId>/frames/<ms>_thumb.jpg, then frames/<ms>.jpg, or
// frames/<ms>.error.json when the request cannot succeed (see
// docs/INTEGRATION.md §7).
//
// It is a sibling of the transcoder with the same configuration (SOURCE_* /
// DEST_* or BUCKETS_CONFIG), but it holds its own lock (.framegrabber.lock), so
// a request never waits behind a long transcode, and it scans only
// FRAME_REQUEST_PREFIX (default frame-requests/), ignoring SOURCE_PREFIX.
//
// Trigger modes (selected by environment), as for the other workers:
//
//   - one-shot (cron): no wake source and no POLL_FALLBACK_SECONDS.
//   - poll: POLL_FALLBACK_SECONDS set.
//   - wake: REDIS_URL (LPUSH on FRAME_QUEUE) and/or FRAMEGRABBER_WAKE_HTTP_ADDR
//     (POST /wake, authenticated by WAKE_HTTP_TOKEN when set).
package main

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/bherila/s3-hls-transcoder/core"
)

func main() {
	cfg, err := core.LoadConfig(core.PlatformLocal)
	if err != nil {
		os.Stderr.WriteString("config error: " + err.Error() + "\n")
		os.Exit(1)
	}
	logger := core.NewLogger(cfg.LogLevel)
	prefix := getenv("FRAME_REQUEST_PREFIX", core.DefaultFrameRequestPrefix)
	logger.Info("framegrabber starting", core.Fields{"platform": "local", "version": core.Version, "pairs": len(cfg.Pairs), "requestPrefix": prefix})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := core.ServeOptions{
		Logger:          logger,
		RedisURL:        os.Getenv("REDIS_URL"),
		Queue:           getenv("FRAME_QUEUE", "frame:requests"),
		WakeHTTPAddr:    getenv("FRAMEGRABBER_WAKE_HTTP_ADDR", ""),
		WakeHTTPToken:   os.Getenv("WAKE_HTTP_TOKEN"),
		FallbackSeconds: envInt("POLL_FALLBACK_SECONDS", 0),
		Run:             core.NewFrameRunner(core.FrameRunnerOptions{Config: cfg, Logger: logger, RequestPrefix: prefix}),
	}

	sum, err := core.Serve(ctx, opts)
	if err != nil {
		logger.Error("serve error", core.Fields{"error": err.Error()})
		os.Exit(1)
	}
	if opts.IsOneShot() && sum.Failed > 0 {
		os.Exit(1)
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
