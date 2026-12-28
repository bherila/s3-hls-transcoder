// Command cloudencoder encodes single videos for a transcoder that runs
// elsewhere with CLOUD_ENCODE_URL set. It needs the transcoder's bucket
// configuration and nothing else from it; every encode setting comes with the
// job. See docs/CLOUD_ENCODING.md.
//
//   - cloudencoder: serve POST /encode on ENCODE_HTTP_ADDR (default ":8080"),
//     one job at a time, for a container or function that is started by a
//     request.
//   - cloudencoder --pair NAME --job ID: encode one job and exit, for a
//     provider that starts a container per task.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/bherila/s3-hls-transcoder/core"
)

func main() {
	pair := flag.String("pair", "", "bucket pair of the job")
	job := flag.String("job", "", "job id")
	flag.Parse()

	cfg, err := core.LoadConfig(core.PlatformLocal)
	if err != nil {
		os.Stderr.WriteString("config error: " + err.Error() + "\n")
		os.Exit(1)
	}
	logger := core.NewLogger(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *pair != "" || *job != "" {
		err = core.EncodeCloudJob(ctx, cfg, logger, *pair, *job)
	} else {
		addr := os.Getenv("ENCODE_HTTP_ADDR")
		if addr == "" {
			addr = ":8080"
		}
		err = core.ServeCloudEncoder(ctx, core.CloudEncoderOptions{
			Config: cfg, Logger: logger, Addr: addr, Token: os.Getenv("ENCODE_HTTP_TOKEN"),
			WakeURL: os.Getenv("HOST_WAKE_URL"), WakeToken: os.Getenv("HOST_WAKE_TOKEN"),
		})
	}
	if err != nil {
		logger.Error("cloud encoder stopped", core.Fields{"error": err.Error()})
		os.Exit(1)
	}
}
