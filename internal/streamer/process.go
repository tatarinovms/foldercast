package streamer

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"folder-radio/internal/config"
)

// Defaults for Runner.
const (
	DefaultProgressTimeout = 15 * time.Second
	DefaultGracefulTimeout = 10 * time.Second
)

// Runner starts and supervises FFmpeg encoder processes.
type Runner struct {
	FFmpegPath      string
	Logger          *slog.Logger
	Redact          func(string) string // removes credentials from stderr/logs
	ProgressTimeout time.Duration       // kill FFmpeg if output time does not advance for this long
	GracefulTimeout time.Duration       // wait after SIGINT before SIGKILL
}

func (r *Runner) redact(s string) string {
	if r.Redact == nil {
		return s
	}
	return r.Redact(s)
}

func (r *Runner) logger() *slog.Logger {
	if r.Logger == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return r.Logger
}

// Progress tracks FFmpeg -progress output.
type Progress struct {
	mu          sync.Mutex
	lastAdvance time.Time
	outTimeUS   int64
	totalSize   int64
	frames      int64
}

func newProgress() *Progress {
	return &Progress{}
}

func (p *Progress) feedLine(line string) {
	line = strings.TrimSpace(line)
	key, val, ok := strings.Cut(line, "=")
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch key {
	case "out_time_us":
		if v, err := strconv.ParseInt(val, 10, 64); err == nil && v > p.outTimeUS {
			p.outTimeUS = v
			p.lastAdvance = time.Now()
		}
	case "total_size":
		if v, err := strconv.ParseInt(val, 10, 64); err == nil {
			p.totalSize = v
		}
	case "frame":
		if v, err := strconv.ParseInt(val, 10, 64); err == nil {
			p.frames = v
		}
	}
}

// LastAdvance returns the monotonic-backed time of the last new positive
// output timestamp, or zero until this session has produced one.
func (p *Progress) LastAdvance() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastAdvance
}

// OutTime returns the highest output timestamp in microseconds (initially zero).
func (p *Progress) OutTime() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outTimeUS
}

// TotalSize returns the last reported output size in bytes.
func (p *Progress) TotalSize() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.totalSize
}

// Frames returns the last reported frame count.
func (p *Progress) Frames() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.frames
}

// Session is one running FFmpeg process.
type Session struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser // non-nil in normal mode, nil in fallback mode
	progress *Progress

	logger          *slog.Logger
	startedAt       time.Time
	progressTimeout time.Duration
	gracefulTimeout time.Duration
	stderrTail      *lineRing

	done          chan struct{}
	waitErr       error
	readersWG     sync.WaitGroup
	watchdogFired atomic.Bool
}

// Start launches FFmpeg for the pipeline described by in.
func (r *Runner) Start(in BuildInput) (*Session, error) {
	return r.start(BuildArgs(in), in.Mode == config.ModeNormal, nil)
}

// StartMP3 starts the independent audio-only encoder. dst must not block on
// listeners: it runs in the pipe drain and must finish before the session ends.
func (r *Runner) StartMP3(rate int, dst io.Writer) (*Session, error) {
	return r.start(mp3Args(rate), true, dst)
}

func (r *Runner) start(args []string, pcm bool, dst io.Writer) (*Session, error) {
	args = withProgress(args)
	logger := r.logger()
	logger.Debug("starting ffmpeg", "args", r.redact(strings.Join(args, " ")))

	cmd := exec.Command(r.FFmpegPath, args...)
	cmd.Stdout = dst

	var stdin io.WriteCloser
	if pcm {
		p, err := cmd.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("ffmpeg stdin pipe: %w", err)
		}
		stdin = p
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, fmt.Errorf("ffmpeg stderr pipe: %w", err)
	}
	progressR, progressW, err := os.Pipe()
	if err != nil {
		_ = stderrPipe.Close()
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, fmt.Errorf("progress pipe: %w", err)
	}
	cmd.ExtraFiles = []*os.File{progressW}

	startErr := cmd.Start()
	// The child owns its copies of the write ends now.
	_ = progressW.Close()
	if startErr != nil {
		_ = progressR.Close()
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, fmt.Errorf("start ffmpeg: %w", startErr)
	}

	pt := r.ProgressTimeout
	if pt <= 0 {
		pt = DefaultProgressTimeout
	}
	gt := r.GracefulTimeout
	if gt <= 0 {
		gt = DefaultGracefulTimeout
	}

	s := &Session{
		cmd:             cmd,
		stdin:           stdin,
		progress:        newProgress(),
		startedAt:       time.Now(),
		logger:          logger,
		progressTimeout: pt,
		gracefulTimeout: gt,
		stderrTail:      &lineRing{max: 8},
		done:            make(chan struct{}),
	}

	s.readersWG.Add(2)
	go s.readStderr(stderrPipe, r.redact)
	go s.readProgress(progressR)

	go func() {
		// Pipes reach EOF only after the child exits; wait for the readers
		// before reaping the process so no stderr output is lost.
		s.readersWG.Wait()
		s.waitErr = cmd.Wait()
		close(s.done)
	}()
	go s.watchdog()

	return s, nil
}

func (s *Session) readStderr(rc io.ReadCloser, redact func(string) string) {
	defer s.readersWG.Done()
	defer rc.Close()
	scanner := bufio.NewScanner(rc)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if redact != nil {
			line = redact(line)
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		s.stderrTail.add(line)
		if isErrorLine(line) {
			s.logger.Warn("ffmpeg", "line", line)
		} else {
			s.logger.Info("ffmpeg", "line", line)
		}
	}
	if err := scanner.Err(); err != nil {
		s.logger.Debug("ffmpeg stderr scanner stopped", "error", err)
	}
}

func (s *Session) readProgress(rc io.ReadCloser) {
	defer s.readersWG.Done()
	defer rc.Close()
	scanner := bufio.NewScanner(rc)
	for scanner.Scan() {
		s.progress.feedLine(scanner.Text())
	}
}

func (s *Session) watchdog() {
	ticker := time.NewTicker(max(time.Millisecond, min(time.Second, s.progressTimeout/4)))
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			last := s.progress.LastAdvance()
			if last.IsZero() {
				last = s.startedAt // startup grace; does not make the session healthy
			}
			stalled := time.Since(last)
			if stalled <= s.progressTimeout {
				continue
			}
			s.watchdogFired.Store(true)
			s.logger.Error("ffmpeg output time stopped advancing; killing stalled stream",
				"stalled_for", stalled.Round(time.Second))
			if s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
			return
		}
	}
}

// Done is closed when the FFmpeg process has exited and its output is drained.
func (s *Session) Done() <-chan struct{} { return s.done }

// OutputHealth reports the last advance and whether the session still has
// recent output. A restarted session has no progress until it produces output.
func (s *Session) OutputHealth() (last time.Time, healthy bool) {
	last = s.progress.LastAdvance()
	select {
	case <-s.done:
		return last, false
	default:
		return last, !s.WatchdogFired() && !last.IsZero() && time.Since(last) <= s.progressTimeout
	}
}

// Err returns the process exit error. Valid after Done is closed.
func (s *Session) Err() error { return s.waitErr }

// PID returns the process id.
func (s *Session) PID() int {
	if s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// Stdin returns the PCM input pipe (nil in fallback mode).
func (s *Session) Stdin() io.WriteCloser { return s.stdin }

// Progress returns the parsed FFmpeg progress state.
func (s *Session) Progress() *Progress { return s.progress }

// WatchdogFired reports whether the process was killed by the progress watchdog.
func (s *Session) WatchdogFired() bool { return s.watchdogFired.Load() }

// LastStderr returns the tail of FFmpeg stderr (already redacted).
func (s *Session) LastStderr() string { return s.stderrTail.String() }

// Stop terminates the process. With graceful=true it sends SIGINT and waits up
// to GracefulTimeout before sending SIGKILL. Stop blocks until the process has
// exited and is safe to call multiple times.
func (s *Session) Stop(graceful bool) {
	select {
	case <-s.done:
		return
	default:
	}
	if s.cmd.Process == nil {
		<-s.done
		return
	}
	if !graceful {
		_ = s.cmd.Process.Kill()
		<-s.done
		return
	}
	// FFmpeg reading a PCM pipe can stay blocked in read() and postpone the
	// SIGINT handler; closing stdin makes the read return EOF so the signal is
	// handled promptly and the FLV trailer is flushed.
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	timer := time.NewTimer(s.gracefulTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		s.logger.Warn("ffmpeg did not stop gracefully; killing", "timeout", s.gracefulTimeout.String())
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

func isErrorLine(line string) bool {
	l := strings.ToLower(line)
	return strings.Contains(l, "error") || strings.Contains(l, "failed") ||
		strings.Contains(l, "invalid") || strings.Contains(l, "no such file") ||
		strings.Contains(l, "permission denied") || strings.Contains(l, "broken pipe")
}

// lineRing keeps the last max lines added to it.
type lineRing struct {
	mu    sync.Mutex
	max   int
	lines []string
}

func (r *lineRing) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

func (r *lineRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}
