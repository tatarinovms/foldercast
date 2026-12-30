package streamer

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"folder-radio/internal/config"
)

func TestProgressFeedLine(t *testing.T) {
	p := newProgress()
	p.feedLine("frame=30")
	p.feedLine("total_size=12345")
	p.feedLine("progress=continue")
	p.feedLine("out_time_us=N/A")
	p.feedLine("out_time_us=-1")
	p.feedLine("out_time_us=0")
	if !p.LastAdvance().IsZero() {
		t.Fatal("non-output fields or non-positive timestamps counted as progress")
	}
	p.feedLine("out_time_us=1000000")
	if p.Frames() != 30 {
		t.Errorf("Frames = %d", p.Frames())
	}
	if p.TotalSize() != 12345 {
		t.Errorf("TotalSize = %d", p.TotalSize())
	}
	if p.OutTime() != 1000000 {
		t.Errorf("OutTime = %d", p.OutTime())
	}
	old := time.Now().Add(-time.Hour)
	p.lastAdvance = old
	for _, line := range []string{"progress=continue", "progress=end", "out_time_us=1000000", "out_time_us=999999", "out_time_us=N/A", "garbage"} {
		p.feedLine(line)
		if p.LastAdvance() != old || p.OutTime() != 1000000 {
			t.Fatalf("%q incorrectly advanced the output clock", line)
		}
	}
	p.feedLine("out_time_us=1000001")
	if !p.LastAdvance().After(old) {
		t.Error("clock did not advance on a new high timestamp")
	}
}

func TestOutputHealthRejectsLiveSessionWithStaleClock(t *testing.T) {
	s := &Session{progress: newProgress(), progressTimeout: time.Minute, done: make(chan struct{})}
	if at, ok := s.OutputHealth(); ok || !at.IsZero() {
		t.Fatal("healthy without advancing output")
	}
	s.progress.feedLine("out_time_us=1")
	if _, ok := s.OutputHealth(); !ok {
		t.Fatal("fresh output should be healthy")
	}
	s.progress.lastAdvance = time.Now().Add(-2 * time.Minute)
	s.progress.feedLine("out_time_us=1")
	s.progress.feedLine("progress=continue")
	if _, ok := s.OutputHealth(); ok {
		t.Fatal("stalled process is still alive but should be unhealthy before watchdog kills it")
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-ffmpeg.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunnerRedactsStderrAndExitError(t *testing.T) {
	cfg := testConfig(t)
	secret := cfg.RTMP.Key
	script := writeScript(t, `echo "rtmp://example.test/live/secret-key-1234: Connection refused" >&2; exit 3`)
	var logBuf lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := &Runner{
		FFmpegPath: script,
		Logger:     logger,
		Redact:     cfg.Redact,
	}
	sess, err := r.Start(BuildInput{Config: cfg, Mode: config.ModeFallback, FontFile: "/f.ttf", OutputURL: cfg.OutputURL()})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-sess.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("script did not exit")
	}
	if sess.Err() == nil {
		t.Error("expected non-nil exit error")
	}
	if sess.Stdin() != nil {
		t.Error("fallback mode must not expose stdin")
	}
	if strings.Contains(logBuf.String(), secret) {
		t.Errorf("secret leaked into logs:\n%s", logBuf.String())
	}
	if strings.Contains(sess.LastStderr(), secret) {
		t.Errorf("secret leaked into LastStderr: %s", sess.LastStderr())
	}
	if !strings.Contains(sess.LastStderr(), "[redacted]") {
		t.Errorf("expected masked key in LastStderr, got: %s", sess.LastStderr())
	}
	if !strings.Contains(logBuf.String(), "Connection refused") {
		t.Errorf("stderr not logged: %s", logBuf.String())
	}
}

func TestRunnerWatchdogKillsStalledProcess(t *testing.T) {
	cfg := testConfig(t)
	script := writeScript(t, `while :; do
  printf 'out_time_us=500000\nout_time_us=400000\nprogress=continue\n' >&3
  sleep 0.02
 done`)
	r := &Runner{FFmpegPath: script, ProgressTimeout: 200 * time.Millisecond}
	sess, err := r.Start(BuildInput{Config: cfg, Mode: config.ModeFallback, FontFile: "/f.ttf", OutputURL: cfg.OutputURL()})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	start := time.Now()
	select {
	case <-sess.Done():
	case <-time.After(6 * time.Second):
		sess.Stop(false)
		t.Fatal("watchdog did not kill stalled process")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("watchdog took too long: %v", elapsed)
	}
	if !sess.WatchdogFired() || sess.Progress().OutTime() != 500000 {
		t.Error("watchdog did not kill a process reporting repeated/regressing output timestamps")
	}
	if _, ok := sess.OutputHealth(); ok {
		t.Error("exited session reported as healthy")
	}
}

func TestRunnerNonGracefulStop(t *testing.T) {
	cfg := testConfig(t)
	script := writeScript(t, `exec sleep 30`)
	r := &Runner{FFmpegPath: script}
	sess, err := r.Start(BuildInput{Config: cfg, Mode: config.ModeFallback, FontFile: "/f.ttf", OutputURL: cfg.OutputURL()})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	start := time.Now()
	sess.Stop(false)
	if time.Since(start) > 3*time.Second {
		t.Error("non-graceful stop took too long")
	}
	select {
	case <-sess.Done():
	default:
		t.Error("Done not closed after Stop")
	}
	sess.Stop(true) // idempotent after exit
}

func ffmpegWithDrawtext(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	out, err := exec.Command(path, "-hide_banner", "-filters").CombinedOutput()
	if err != nil || !strings.Contains(string(out), " drawtext ") {
		t.Skip("ffmpeg build lacks the drawtext filter")
	}
	return path
}

func TestRunnerRealFFmpegFallbackToFile(t *testing.T) {
	ff := ffmpegWithDrawtext(t)
	cfg := testConfig(t)
	font := filepath.Join(t.TempDir(), "font.ttf")
	if err := os.WriteFile(font, []byte("not-a-real-font"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Use the embedded DejaVu font from the repo assets via a relative path.
	if b, err := os.ReadFile(filepath.Join("..", "..", "assets", "fonts", "DejaVuSans.ttf")); err == nil {
		if err := os.WriteFile(font, b, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Skipf("embedded font asset not readable: %v", err)
	}

	outFile := filepath.Join(t.TempDir(), "out.flv")
	cfg.Video.Width = 320
	cfg.Video.Height = 180
	cfg.Video.FPS = 10
	cfg.Stream.KeyframeInterval = 1

	r := &Runner{FFmpegPath: ff, Redact: cfg.Redact}
	sess, err := r.Start(BuildInput{Config: cfg, Mode: config.ModeFallback, FontFile: font, OutputURL: outFile})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if sess.Progress().OutTime() > 500_000 && sess.Progress().TotalSize() > 0 {
			break
		}
		select {
		case <-sess.Done():
			t.Fatalf("ffmpeg exited early: %v; stderr: %s", sess.Err(), sess.LastStderr())
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
	if sess.Progress().OutTime() <= 500_000 {
		sess.Stop(false)
		t.Fatalf("no sufficient progress: out_time=%d stderr=%s", sess.Progress().OutTime(), sess.LastStderr())
	}
	sess.Stop(true)
	select {
	case <-sess.Done():
	default:
		t.Fatal("session not stopped")
	}
	st, err := os.Stat(outFile)
	if err != nil || st.Size() == 0 {
		t.Fatalf("output file missing or empty: %v size=%v", err, st)
	}
	if sess.WatchdogFired() {
		t.Error("watchdog fired on healthy stream")
	}
	stderr := sess.LastStderr()
	if strings.Contains(stderr, "Error") {
		t.Errorf("ffmpeg reported errors: %s", stderr)
	}
}
