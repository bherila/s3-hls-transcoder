package core

import (
	"bytes"
	"context"
	"testing"
)

func TestAnalysisWriterBoundsCumulativeOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var dst bytes.Buffer
	w := analysisWriter{dst: &dst, remaining: 5, cancel: cancel}
	for _, part := range []string{"ab", "cde"} {
		if n, err := w.Write([]byte(part)); err != nil || n != len(part) || ctx.Err() != nil {
			t.Fatalf("within limit: %d %v", n, err)
		}
	}
	if n, err := w.Write([]byte("f")); n != 0 || err == nil || !w.exceeded || ctx.Err() == nil || dst.String() != "abcde" {
		t.Fatalf("overflow: %d %v %q", n, err, dst.String())
	}
}
