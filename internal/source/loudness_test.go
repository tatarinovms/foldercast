package source

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseIntegratedLUFS(t *testing.T) {
	for _, log := range []string{``, `{"output_i":"-24.0"}`, `{"input_i":"-inf"}`, `{"input_i":"NaN"}`, `{"input_i":`, `{"input_i":"-100"}`} {
		if _, ok := parseIntegratedLUFS(log); ok {
			t.Errorf("accepted invalid measurement %q", log)
		}
	}
	if got, ok := parseIntegratedLUFS("[filter]\n{\"input_i\":\"-16.05\"}\n[summary] bytes=42"); !ok || got != -16.05 {
		t.Fatalf("valid measurement: %f, %v", got, ok)
	}
}

func TestIntegratedLUFSDiscardsTimedOutResult(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\n' '{\"input_i\":\"-12.0\"}' >&2\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The fake FFmpeg doesn't read any media. Pass it an inert descriptor.
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, ok := IntegratedLUFS(ctx, fake, f); ok || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("an incomplete process yielded a measurement or failed without timing out: %v", ctx.Err())
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("analyzer was not stopped promptly at the deadline")
	}
}
