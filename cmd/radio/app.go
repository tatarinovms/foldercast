package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"folder-radio/assets"
	"folder-radio/internal/api"
	"folder-radio/internal/config"
	"folder-radio/internal/kuma"
	"folder-radio/internal/library"
	"folder-radio/internal/nowplaying"
	"folder-radio/internal/player"
	"folder-radio/internal/streamer"
)

const (
	// progressTimeout is the watchdog threshold: if FFmpeg reports no progress
	// for this long the stream is considered dead and the process is killed.
	progressTimeout = 15 * time.Second
	// gracefulTimeout is how long FFmpeg gets to exit after SIGINT.
	gracefulTimeout = 10 * time.Second
	// maxBackoff caps the exponential reconnect delay.
	maxBackoff = 5 * time.Minute
	// stableSessionAfter resets the backoff once a session survived this long.
	stableSessionAfter = 60 * time.Second
	// probeTimeout bounds each ffprobe invocation.
	probeTimeout = 3 * time.Second
	// embeddedFontName is the file name the embedded font is extracted to.
	embeddedFontName = "folder-radio-dejavu.ttf"
)

// App wires all components together and supervises the streaming pipeline.
type App struct {
	cfg     *config.Config
	log     *slog.Logger
	lib     *library.Library
	pl      *player.Player
	runner  *streamer.Runner
	np      *nowplaying.Writer
	font    string
	fontTmp string

	outputURL  string
	imageProbe func(path string) error
	kuma       *kuma.Pusher

	mode         atomic.Value // string: config.ModeNormal | config.ModeFallback
	ffmpegActive atomic.Bool
	imageOK      atomic.Bool
	restarts     atomic.Int64

	rescanCh chan struct{}

	// rescan/startup loop state (owned by the rescan goroutine after startup)
	lastImageErr string
	lastScanErr  string
}

// newApp validates runtime prerequisites and constructs the application.
func newApp(cfg *config.Config, log *slog.Logger) (*App, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found in PATH (install it first: on DietPi run 'sudo dietpi-software install 118' or 'sudo apt install -y ffmpeg'): %w", err)
	}

	var probe library.ProbeFunc
	var imageProbe func(string) error
	if ffprobePath, lookErr := exec.LookPath("ffprobe"); lookErr == nil {
		baseProbe := library.FFprobeProber(ffprobePath, probeTimeout)
		probe = func(path string, _ int64, _ time.Time) error { return baseProbe(path) }
		imageProbe = library.FFprobeImageProber(ffprobePath, probeTimeout)
	} else {
		log.Warn("ffprobe not found in PATH: broken audio files are only checked for non-zero size")
	}

	fontPath, fontTmp, err := resolveFont(cfg.Video.FontPath)
	if err != nil {
		return nil, err
	}

	var npWriter *nowplaying.Writer
	if cfg.Video.ShowNowPlaying && cfg.Video.NowPlayingFile != "" {
		npWriter = nowplaying.NewWriter(cfg.Video.NowPlayingFile)
	}

	lib := library.New(cfg.Audio.Folder, library.Options{
		Extensions: cfg.Audio.Extensions,
		Recursive:  cfg.Audio.Recursive,
		Shuffle:    cfg.Audio.Shuffle,
		Probe:      probe,
	})

	diff, scanErr := lib.Rescan()
	initialScanErr := ""
	if scanErr != nil {
		// Remember the error so the periodic rescan does not repeat the same
		// message every rescan_interval until the situation changes.
		initialScanErr = scanErr.Error()
	}
	switch {
	case cfg.Audio.Folder == "":
		log.Info("audio.folder is not set: fallback mode will be used")
	case scanErr != nil:
		log.Error("music folder scan failed: falling back to fallback mode", "folder", cfg.Audio.Folder, "error", scanErr)
	default:
		log.Info("music folder scanned", "folder", cfg.Audio.Folder, "tracks", lib.Size(),
			"recursive", cfg.Audio.Recursive, "shuffle", cfg.Audio.Shuffle,
			"rescan_interval", cfg.Audio.RescanInterval.Duration().String())
		if !cfg.Audio.Recursive {
			log.Info("non-recursive scan: nested subdirectories are ignored", "skipped_subdirs", diff.SkippedSubdirs)
		}
	}
	for _, w := range diff.Warnings {
		log.Warn("library warning", "detail", w)
	}

	resolver := nowplaying.NewResolver(cfg.Video.NPFormat, log)
	pl := player.New(lib, player.Options{
		FFmpeg:       ffmpegPath,
		Jingle:       cfg.Audio.Jingle,
		JingleEveryN: cfg.Audio.JingleEveryNTracks,
		NowPlaying:   npWriter,
		Resolver:     resolver,
		Logger:       log,
	})

	if cfg.Audio.Jingle != "" && cfg.Audio.JingleEveryNTracks > 0 {
		if err := checkUsableFile(cfg.Audio.Jingle); err != nil {
			log.Warn("audio.jingle is not usable at startup: jingles will be skipped", "path", cfg.Audio.Jingle, "error", err)
		}
	}

	runner := &streamer.Runner{
		FFmpegPath:      ffmpegPath,
		Logger:          log,
		Redact:          cfg.Redact,
		ProgressTimeout: progressTimeout,
		GracefulTimeout: gracefulTimeout,
	}

	a := &App{
		cfg:         cfg,
		log:         log,
		lib:         lib,
		pl:          pl,
		runner:      runner,
		np:          npWriter,
		font:        fontPath,
		fontTmp:     fontTmp,
		outputURL:   cfg.OutputURL(),
		imageProbe:  imageProbe,
		rescanCh:    make(chan struct{}, 1),
		lastScanErr: initialScanErr,
	}
	a.mode.Store(config.ModeFallback)

	// Initial image validation (falls back instead of failing if unusable).
	a.refreshImage()
	if cfg.Video.Image == "" {
		log.Info("video.image is not set: fallback mode will be used")
	}

	if cfg.UptimeKuma.Enabled && strings.TrimSpace(cfg.UptimeKuma.PushURL) != "" {
		a.kuma = kuma.New(cfg.UptimeKuma.PushURL,
			cfg.UptimeKuma.Interval.Duration(),
			cfg.UptimeKuma.Timeout.Duration(),
			a.kumaState,
			log)
	}

	mode := a.currentMode()
	log.Info("initial stream mode", "mode", mode, "playlist_size", lib.Size(), "image_ok", a.imageOK.Load())
	return a, nil
}

// resolveFont returns the font file to use for drawtext. An explicitly
// configured font_path wins; otherwise the embedded DejaVu Sans is extracted
// to $TMPDIR/folder-radio-dejavu.ttf (FFmpeg needs a real file on disk).
func resolveFont(configured string) (fontPath, tempPath string, err error) {
	if configured != "" {
		return configured, "", nil
	}
	p := filepath.Join(os.TempDir(), embeddedFontName)
	if err := os.WriteFile(p, assets.DejaVuSansTTF, 0o644); err != nil {
		return "", "", fmt.Errorf("extract embedded font to %s: %w", p, err)
	}
	return p, p, nil
}

func checkUsableFile(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("is a directory")
	}
	if st.Size() <= 0 {
		return errors.New("file is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// Close removes temporary files (the extracted embedded font).
func (a *App) Close() {
	if a.fontTmp != "" {
		if err := os.Remove(a.fontTmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.log.Warn("cannot remove temporary font", "path", a.fontTmp, "error", err)
		}
	}
}

func (a *App) currentMode() string {
	if a.imageOK.Load() && a.lib.Size() > 0 {
		return config.ModeNormal
	}
	return config.ModeFallback
}

func (a *App) modeString() string {
	if v, ok := a.mode.Load().(string); ok && v != "" {
		return v
	}
	return config.ModeFallback
}

func (a *App) setMode(mode string) {
	prev := a.modeString()
	if prev == mode {
		return
	}
	a.mode.Store(mode)
	a.log.Info("stream mode changed", "from", prev, "to", mode, "playlist_size", a.lib.Size())
}

// Healthy is used by /healthz: the service is healthy when FFmpeg is active.
func (a *App) Healthy() bool { return a.ffmpegActive.Load() }

// Status builds the /status JSON document.
func (a *App) Status() api.Status {
	st := api.Status{
		Version:        version,
		Mode:           a.modeString(),
		PlaylistSize:   a.lib.Size(),
		FFmpegRestarts: a.restarts.Load(),
		FFmpegActive:   a.ffmpegActive.Load(),
	}
	if t := a.lib.LastRescan(); !t.IsZero() {
		st.LastRescan = t.UTC().Format(time.RFC3339)
	}
	if st.Mode == config.ModeNormal {
		ps := a.pl.State()
		st.CurrentTrack = ps.TrackRel
		st.Jingle = ps.Jingle
		st.PositionSeconds = math.Round(ps.PositionSeconds*1000) / 1000
		st.NowPlaying = ps.Title
		st.NowPlayingSource = ps.Source
	}
	return st
}

// kumaState reports the status pushed to Uptime Kuma.
func (a *App) kumaState() (status, msg string) {
	if !a.ffmpegActive.Load() {
		return "down", "ffmpeg_restart_failed"
	}
	if a.modeString() == config.ModeFallback {
		return "up", "fallback"
	}
	return "up", "streaming"
}

// checkImage validates the configured image file (exists, non-empty, readable
// and, when ffprobe is available, contains a video stream).
func (a *App) checkImage() (bool, error) {
	path := a.cfg.Video.Image
	if path == "" {
		return false, nil
	}
	if err := checkUsableFile(path); err != nil {
		return false, err
	}
	if a.imageProbe != nil {
		if err := a.imageProbe(path); err != nil {
			return false, err
		}
	}
	return true, nil
}

// refreshImage re-validates the image and logs state transitions. It reports
// whether the validity changed.
func (a *App) refreshImage() bool {
	if a.cfg.Video.Image == "" {
		return a.imageOK.Swap(false)
	}
	ok, err := a.checkImage()
	prev := a.imageOK.Swap(ok)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	if ok != prev || (!ok && errText != a.lastImageErr) {
		if ok {
			a.log.Info("video image is usable", "path", a.cfg.Video.Image)
		} else {
			a.log.Error("video image is unusable: fallback mode will be used", "path", a.cfg.Video.Image, "error", errText)
		}
	}
	if ok {
		a.lastImageErr = ""
	} else {
		a.lastImageErr = errText
	}
	return ok != prev
}

func (a *App) clearNowPlaying() {
	if a.np == nil {
		return
	}
	if err := a.np.Set(""); err != nil {
		a.log.Warn("cannot clear now_playing file", "path", a.np.Path(), "error", err)
	}
}

func (a *App) notifyChange() {
	select {
	case a.rescanCh <- struct{}{}:
	default:
	}
}

func trackRels(tracks []library.Track) []string {
	out := make([]string, len(tracks))
	for i, t := range tracks {
		out[i] = t.Rel
	}
	return out
}

// rescanLoop periodically rescans the music folder and re-validates the image.
func (a *App) rescanLoop(ctx context.Context) {
	ticker := time.NewTicker(a.cfg.Audio.RescanInterval.Duration())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.rescanOnce()
		}
	}
}

func (a *App) rescanOnce() {
	diff, err := a.lib.Rescan()
	if err != nil {
		errText := err.Error()
		if diff.Changed || errText != a.lastScanErr {
			a.log.Error("music folder rescan failed: playlist cleared", "folder", a.cfg.Audio.Folder, "error", err)
		} else {
			a.log.Debug("music folder still unavailable", "folder", a.cfg.Audio.Folder, "error", err)
		}
		a.lastScanErr = errText
	} else {
		if a.lastScanErr != "" {
			a.log.Info("music folder is available again", "folder", a.cfg.Audio.Folder, "tracks", a.lib.Size())
			a.lastScanErr = ""
		}
		if diff.Changed {
			added := trackRels(diff.Added)
			a.log.Info("playlist updated",
				"added", added,
				"removed", trackRels(diff.Removed),
				"playlist_size", a.lib.Size(),
				"last_rescan", a.lib.LastRescan().UTC().Format(time.RFC3339))
			addedPaths := make([]string, len(diff.Added))
			for i, t := range diff.Added {
				addedPaths[i] = t.Path
			}
			a.pl.Invalidate(addedPaths)
		}
	}
	for _, w := range diff.Warnings {
		a.log.Warn("library warning", "detail", w)
	}
	imgChanged := a.refreshImage()
	if diff.Changed || err != nil || imgChanged {
		a.notifyChange()
	}
}

type outcome int

const (
	outcomeFailure outcome = iota
	outcomeModeChange
	outcomeShutdown
)

func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		return max
	}
	return d
}

type backoffResult int

const (
	backoffRetry backoffResult = iota
	backoffStop
	backoffModeChanged
)

// waitBackoff sleeps for d and reports whether to retry, stop (shutdown) or
// retry immediately because the stream mode changed meanwhile.
func (a *App) waitBackoff(ctx context.Context, d time.Duration, mode string) backoffResult {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return backoffStop
		case <-timer.C:
			return backoffRetry
		case <-a.rescanCh:
			if a.currentMode() != mode {
				return backoffModeChanged
			}
		}
	}
}

// supervise runs the FFmpeg sessions until ctx is cancelled.
func (a *App) supervise(ctx context.Context) {
	backoff := a.cfg.Stream.ReconnectDelay.Duration()
	restarted := false
	for {
		if ctx.Err() != nil {
			return
		}
		mode := a.currentMode()
		a.setMode(mode)
		if mode == config.ModeFallback {
			a.pl.EnterFallback()
			a.clearNowPlaying()
		} else {
			// Restore the current track title before FFmpeg starts.
			a.pl.PrepareNowPlaying()
		}
		if restarted {
			a.restarts.Add(1)
		}
		restarted = true

		in := streamer.BuildInput{
			Config:    a.cfg,
			Mode:      mode,
			FontFile:  a.font,
			OutputURL: a.outputURL,
		}
		startedAt := time.Now()
		sess, err := a.runner.Start(in)
		if err != nil {
			a.log.Error("failed to start ffmpeg", "error", err)
			backoff = a.handleFailureWait(ctx, backoff, mode)
			if backoff < 0 {
				return
			}
			continue
		}
		a.ffmpegActive.Store(true)
		a.log.Info("ffmpeg session started", "mode", mode, "pid", sess.PID())

		oc := a.watchSession(ctx, sess, mode)
		a.ffmpegActive.Store(false)
		ran := time.Since(startedAt)

		switch oc {
		case outcomeShutdown:
			return
		case outcomeModeChange:
			backoff = a.cfg.Stream.ReconnectDelay.Duration()
			continue
		default:
			if ran >= stableSessionAfter {
				backoff = a.cfg.Stream.ReconnectDelay.Duration()
			}
			if sess.WatchdogFired() {
				a.log.Warn("ffmpeg session killed by progress watchdog", "ran", ran.Round(time.Second))
			} else {
				a.log.Warn("ffmpeg session ended unexpectedly",
					"error", sess.Err(), "ran", ran.Round(time.Second), "stderr", sess.LastStderr())
			}
			backoff = a.handleFailureWait(ctx, backoff, mode)
			if backoff < 0 {
				return
			}
			continue
		}
	}
}

// handleFailureWait sleeps according to the current backoff and advances the
// backoff for the next failure. It returns a negative backoff when the service
// must shut down.
func (a *App) handleFailureWait(ctx context.Context, backoff time.Duration, mode string) time.Duration {
	switch a.waitBackoff(ctx, backoff, mode) {
	case backoffStop:
		return -1
	case backoffModeChanged:
		return a.cfg.Stream.ReconnectDelay.Duration()
	default:
		return nextBackoff(backoff, maxBackoff)
	}
}

func (a *App) watchSession(ctx context.Context, sess *streamer.Session, mode string) outcome {
	if mode == config.ModeFallback {
		for {
			select {
			case <-ctx.Done():
				a.log.Info("stopping ffmpeg (shutdown)")
				sess.Stop(true)
				return outcomeShutdown
			case <-sess.Done():
				if ctx.Err() != nil {
					a.log.Info("stopping ffmpeg (shutdown)")
					sess.Stop(true)
					return outcomeShutdown
				}
				return outcomeFailure
			case <-a.rescanCh:
				if a.currentMode() != mode {
					a.log.Info("mode changed: restarting pipeline", "from", mode, "to", a.currentMode())
					sess.Stop(true)
					return outcomeModeChange
				}
			}
		}
	}

	feedCtx, cancelFeed := context.WithCancel(ctx)
	defer cancelFeed()
	feedCh := make(chan error, 1)
	go func() { feedCh <- a.pl.Feed(feedCtx, sess.Stdin()) }()
	waitFeed := func() {
		select {
		case <-feedCh:
		case <-time.After(2 * time.Second):
		}
	}

	for {
		select {
		case <-ctx.Done():
			cancelFeed()
			a.log.Info("stopping ffmpeg (shutdown)")
			sess.Stop(true)
			waitFeed()
			return outcomeShutdown
		case err := <-feedCh:
			if ctx.Err() != nil {
				sess.Stop(true)
				return outcomeShutdown
			}
			if errors.Is(err, player.ErrPlaylistEmpty) {
				a.log.Info("playlist is empty: switching to fallback mode")
				sess.Stop(true)
				return outcomeModeChange
			}
			a.log.Warn("audio feed stopped", "error", err)
			sess.Stop(false)
			select {
			case <-sess.Done():
			case <-time.After(2 * time.Second):
			}
			return outcomeFailure
		case <-sess.Done():
			cancelFeed()
			waitFeed()
			if ctx.Err() != nil {
				a.log.Info("stopping ffmpeg (shutdown)")
				return outcomeShutdown
			}
			return outcomeFailure
		case <-a.rescanCh:
			if a.currentMode() != mode {
				a.log.Info("mode changed: restarting pipeline", "from", mode, "to", a.currentMode())
				cancelFeed()
				sess.Stop(true)
				waitFeed()
				return outcomeModeChange
			}
		}
	}
}

// Run starts the HTTP server, background workers and the stream supervisor
// and blocks until ctx is cancelled (SIGINT/SIGTERM).
func (a *App) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", a.cfg.HTTP.Listen)
	if err != nil {
		return fmt.Errorf("http listen %s: %w", a.cfg.HTTP.Listen, err)
	}
	srv := &http.Server{Handler: api.Handler(a.Status, a.Healthy)}
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	a.log.Info("http server listening", "addr", ln.Addr().String())

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var wg sync.WaitGroup
	if a.kuma != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.kuma.Run(runCtx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.rescanLoop(runCtx)
	}()

	superviseDone := make(chan struct{})
	go func() {
		a.supervise(runCtx)
		close(superviseDone)
	}()

	var runErr error
	serveConsumed := false
	select {
	case <-superviseDone:
	case err := <-serveErr:
		serveConsumed = true
		if err != nil {
			runErr = fmt.Errorf("http server: %w", err)
			a.log.Error("http server failed", "error", err)
		}
		cancelRun()
		<-superviseDone
	}

	cancelRun()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = srv.Shutdown(shutdownCtx)
	cancel()
	wg.Wait()
	if !serveConsumed {
		<-serveErr
	}
	a.log.Info("service stopped")
	return runErr
}
