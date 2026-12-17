package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
)

// Bound output while the child is running. In particular, FFmpeg's metadata
// filter can emit a record for every frame before any application-level cap.
const (
	maxAnalysisMetadata = 32 << 20
	maxAnalysisLog      = 8 << 20
	maxBorderPicture    = 128 << 20
)

type analysisWriter struct {
	dst       io.Writer
	remaining int
	cancel    context.CancelFunc
	exceeded  bool
}

func (w *analysisWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		w.exceeded = true
		w.cancel()
		return 0, fmt.Errorf("analysis output limit exceeded")
	}
	n, err := w.dst.Write(p)
	w.remaining -= n
	if err != nil {
		w.cancel()
	}
	return n, err
}

func runAnalysis(ctx context.Context, tool string, args []string, output io.Writer, limit int) ([]byte, error) {
	return runAnalysisInput(ctx, tool, args, nil, output, limit)
}

func runAnalysisInput(ctx context.Context, tool string, args []string, input io.Reader, output io.Writer, limit int) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var log bytes.Buffer
	stdout := &analysisWriter{dst: output, remaining: limit, cancel: cancel}
	stderr := &analysisWriter{dst: &log, remaining: maxAnalysisLog, cancel: cancel}
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, stdout, stderr
	err := cmd.Run()
	if stdout.exceeded || stderr.exceeded {
		return nil, fmt.Errorf("analysis output limit exceeded")
	}
	if err != nil {
		return nil, fmt.Errorf("%w\nstderr: %s", err, tail(log.String(), 1000))
	}
	return log.Bytes(), nil
}
