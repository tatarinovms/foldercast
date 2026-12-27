// Package source implements audio sources (decoded to raw PCM) and FFmpeg
// video/audio sources (static image + now playing overlay, fallback bars+tone).
package source

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// PCM format fed to the long-lived encoder through stdin.
const (
	SampleRate     = 44100
	Channels       = 2
	BytesPerSample = 2
	// BytesPerSecond is the PCM data rate: 44100 Hz * 2 ch * 2 bytes.
	BytesPerSecond = SampleRate * Channels * BytesPerSample
)

// Stream is a decoded PCM byte stream backed by a child process.
type Stream interface {
	io.ReadCloser
	// Wait waits for the decoder process to exit and returns its error
	// (including the tail of its stderr), if any.
	Wait() error
}

// OpenClip starts an FFmpeg decoder process that decodes path (any format
// FFmpeg understands) to raw s16le stereo 44.1 kHz PCM on stdout.
func OpenClip(ctx context.Context, ffmpegPath, path string) (Stream, error) {
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-i", path,
		"-vn", "-sn", "-dn",
		"-map", "0:a:0",
		"-f", "s16le", "-acodec", "pcm_s16le",
		"-ar", strconv.Itoa(SampleRate), "-ac", strconv.Itoa(Channels),
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("decoder stdout pipe: %w", err)
	}
	tb := &tailBuffer{max: 4096}
	cmd.Stderr = tb
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start decoder: %w", err)
	}
	return &decodedStream{cmd: cmd, stdout: stdout, stderr: tb}, nil
}

type decodedStream struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr *tailBuffer

	waitOnce sync.Once
	waitErr  error
	closed   atomic.Bool
}

func (d *decodedStream) Read(p []byte) (int, error) { return d.stdout.Read(p) }

func (d *decodedStream) Wait() error {
	d.waitOnce.Do(func() {
		err := d.cmd.Wait()
		if err == nil {
			return
		}
		if msg := strings.TrimSpace(d.stderr.String()); msg != "" {
			d.waitErr = fmt.Errorf("%w: %s", err, msg)
		} else {
			d.waitErr = err
		}
	})
	return d.waitErr
}

func (d *decodedStream) Close() error {
	if d.closed.Swap(true) {
		return nil
	}
	if d.cmd.Process != nil {
		_ = d.cmd.Process.Kill()
	}
	// Drain stdout so the pipe writer cannot stay blocked and Wait returns.
	_, _ = io.Copy(io.Discard, d.stdout)
	_ = d.stdout.Close()
	_ = d.Wait()
	return nil
}

// tailBuffer keeps the last max bytes written to it. It is used to capture the
// tail of a child process stderr without unbounded memory growth.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
