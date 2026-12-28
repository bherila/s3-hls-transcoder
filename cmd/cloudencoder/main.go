// Command cloudencoder encodes single videos for a transcoder that runs
// elsewhere with CLOUD_ENCODE_TARGET set. It needs the transcoder's bucket
// configuration and nothing else from it; every encode setting comes with the
// job. See docs/CLOUD_ENCODING.md. How it gets its jobs depends on where it runs:
//
//   - ENCODE_PAIR and ENCODE_JOB: encode that job and exit, for a provider that
//     starts a container per job (Cloudflare Containers, AWS Batch, Azure Batch).
//   - in AWS Lambda: each event is a job.
//   - otherwise: serve POST /encode on ENCODE_HTTP_ADDR (default ":8080"), one
//     job at a time.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/bherila/s3-hls-transcoder/core"
)

// exitInterrupted tells AWS Batch to start the job again (EX_TEMPFAIL). The
// retry rule in deploy/aws-batch looks for it.
const exitInterrupted = 75

func main() {
	// Azure Batch puts a task's directory on the machine's large disk, unlike /tmp.
	if dir := os.Getenv("AZ_BATCH_TASK_WORKING_DIR"); dir != "" {
		os.Setenv("TMPDIR", dir)
	}
	cfg, err := core.LoadConfig(core.PlatformLocal)
	if err != nil {
		os.Stderr.WriteString("config error: " + err.Error() + "\n")
		os.Exit(1)
	}
	logger := core.NewLogger(cfg.LogLevel)
	encoder := &core.CloudEncoder{
		Config: cfg, Logger: logger,
		WakeURL: os.Getenv("HOST_WAKE_URL"), WakeToken: os.Getenv("HOST_WAKE_TOKEN"),
		// Both services named Batch do so when they lose a Spot machine.
		Restarts: os.Getenv("AWS_BATCH_JOB_ID") != "" || os.Getenv("AZ_BATCH_TASK_ID") != "",
	}
	if os.Getenv("AWS_LAMBDA_RUNTIME_API") != "" {
		lambda.Start(encoder.LambdaHandler) // does not return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if job := os.Getenv("ENCODE_JOB"); job != "" {
		err = encoder.Run(ctx, os.Getenv("ENCODE_PAIR"), job)
	} else {
		addr := os.Getenv("ENCODE_HTTP_ADDR")
		if addr == "" {
			addr = ":8080"
		}
		err = encoder.Serve(ctx, addr, os.Getenv("ENCODE_HTTP_TOKEN"))
	}
	if errors.Is(err, core.ErrCloudInterrupted) {
		os.Exit(exitInterrupted)
	}
	if err != nil {
		logger.Error("cloud encoder stopped", core.Fields{"error": err.Error()})
		os.Exit(1)
	}
}
