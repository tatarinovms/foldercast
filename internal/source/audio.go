// Package source implements audio sources (decoded to raw PCM) and FFmpeg
// video/audio sources (static image + now playing overlay, fallback bars+tone).
package source

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// PCM format fed to the long-lived encoder through stdin.
const (
	PCMFormat      = "s16le"
	SampleRate     = 44100
	Channels       = 2
	BytesPerSample = 2
	BytesPerFrame  = Channels * BytesPerSample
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
	f, err := OpenLocalMedia(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return OpenPCM(ctx, ffmpegPath, f, 0, false)
}

// OpenLocalMedia opens only nonempty regular files. Nonblocking open avoids
// hanging on a FIFO even if a configured path is replaced during an outage.
func OpenLocalMedia(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("not a nonempty regular file")
	}
	return f, nil
}

// OpenPCM inherits the verified file descriptor so path replacement between
// identity validation and decoder startup cannot seek into a different file.
// frames is elapsed playback at SampleRate; FFmpeg performs an accurate input
// seek (to microsecond precision, subject to the source format's timestamps).
func OpenPCM(ctx context.Context, ffmpegPath string, f *os.File, frames int64, loop bool) (Stream, error) {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-protocol_whitelist", "file,pipe", "-threads", "1"}
	if frames > 0 {
		us := frames * 1_000_000 / SampleRate
		args = append(args, "-ss", fmt.Sprintf("%d.%06d", us/1_000_000, us%1_000_000))
	}
	if loop {
		// Don't burn CPU looping decoder errors on a broken fallback file.
		args = append(args, "-xerror", "-stream_loop", "-1")
	}
	args = append(args, "-i", "/proc/self/fd/3",
		"-vn", "-sn", "-dn",
		"-map", "0:a:0",
		"-f", PCMFormat, "-acodec", "pcm_s16le",
		"-ar", strconv.Itoa(SampleRate), "-ac", strconv.Itoa(Channels),
		"pipe:1",
	)
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.ExtraFiles = []*os.File{f}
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
