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
	"folder-radio/internal/fanout"
	"folder-radio/internal/kuma"
	"folder-radio/internal/library"
	"folder-radio/internal/nowplaying"
	"folder-radio/internal/player"
	"folder-radio/internal/source"
	"folder-radio/internal/streamer"
)

const (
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
	cfg              *config.Config
	settings         *config.SettingsStore
	log              *slog.Logger
	lib              *library.Library
	pl               *player.Player
	runner           *streamer.Runner
	font             string
	overlay          string
	workDir          string
	art              *artwork
	audio            *audioOutput
	templateText     source.TemplateText
	templateProgress *nowplaying.Writer
	loadTrackArtwork trackArtworkLoader

	outputURL string
	kuma      *kuma.Pusher

	stateMu       sync.Mutex
	mode          string // reported content mode, independent of the video pipeline
	fallbackSince time.Time
	session       *streamer.Session
	lastError     string // stable diagnostic code; no FFmpeg text or URLs
	imageOK       atomic.Bool
	restarts      atomic.Int64
	startedAt     time.Time
	redact        func(string) string

	rescanMu      sync.Mutex
	rescanRequest chan struct{}
	rescanPending atomic.Bool
	scanFailed    atomic.Bool

	catalogMu sync.Mutex
	catalog   catalogSnapshot

	// rescan/startup loop state (owned by the rescan goroutine after startup)
	lastImageErr    string
	lastFallbackErr string
	lastTemplateErr string
	lastScanErr     string
}

// newApp validates runtime prerequisites and constructs the application.
func newApp(ctx context.Context, cfg *config.Config, log *slog.Logger) (*App, error) {
	return newAppWithClock(ctx, cfg, log, nil)
}

func newAppWithClock(ctx context.Context, cfg *config.Config, log *slog.Logger, clock func() time.Time) (*App, error) {
	if err := cfg.ValidateOutputs(); err != nil {
		return nil, err
	}
	if err := cfg.HTTP.ValidateAdmin(cfg.Audio.StateFile); err != nil {
		return nil, err
	}
	redact := cfg.Redactor()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found in PATH (install it first: on DietPi run 'sudo dietpi-software install 118' or 'sudo apt install -y ffmpeg'): %w", err)
	}

	var probe library.ContextProbeFunc
	ffprobePath, lookErr := exec.LookPath("ffprobe")
	if lookErr == nil {
		probe = library.FFprobeContextProber(ffprobePath, probeTimeout)
	} else {
		ffprobePath = ""
		log.Warn("ffprobe not found in PATH: broken audio files are only checked for non-zero size")
	}

	workDir, err := os.MkdirTemp("", "foldercast-*")
	if err != nil {
		return nil, fmt.Errorf("create private artwork directory: %w", err)
	}
	ready := false
	defer func() {
		if !ready {
			_ = os.RemoveAll(workDir)
		}
	}()
	var fontPath string
	var art *artwork
	if !cfg.RTMP.Disabled {
		fontPath, err = resolveFont(cfg.Video.FontPath, workDir)
		if err != nil {
			return nil, err
		}
		art, err = newArtwork(ctx, workDir, cfg, ffmpegPath, fontPath)
		if err != nil {
			return nil, err
		}
		if art.cardTextErr != nil {
			log.Warn("cannot render test card labels; using bare bars", "error", cfg.Redact(art.cardTextErr.Error()))
		}
	}

	var npWriter, overlay *nowplaying.Writer
	if cfg.Video.ShowNowPlaying && cfg.Video.NowPlayingFile != "" {
		npWriter = nowplaying.NewWriter(cfg.Video.NowPlayingFile)
		// The public text file may share a mount with the music library.
		// Losing it must not make drawtext fail the whole encoder session.
		if art != nil {
			overlay = nowplaying.NewWriter(filepath.Join(workDir, "now-playing.txt"))
			if err := overlay.Clear(); err != nil {
				return nil, fmt.Errorf("initialize private now-playing text: %w", err)
			}
		}
	}

	var artist, title, progress *nowplaying.Writer
	if art != nil && cfg.Video.Template.Enabled {
		artist, title, progress, err = templateWriters(workDir, cfg.Video.Template)
		if err != nil {
			return nil, err
		}
	}

	folders := make(map[string]string, len(cfg.Audio.Folders))
	weights := make(map[string]int, len(cfg.Audio.Folders))
	for name, folder := range cfg.Audio.Folders {
		folders[name], weights[name] = folder.Path, folder.Weight
	}
	var readArtist func(string) string
	if cfg.Audio.ArtistRepeatGap > 0 {
		readArtist = func(path string) string {
			meta, _ := nowplaying.ReadMeta(path)
			return meta.Artist
		}
	}
	lib := library.NewFolders(cfg.Audio.Folder, folders, library.Options{
		Extensions:   cfg.Audio.Extensions,
		Recursive:    cfg.Audio.Recursive,
		Shuffle:      cfg.Audio.Shuffle,
		ProbeContext: probe,
		ReadArtist:   readArtist,
	})

	diff, scanErr := lib.RescanContext(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	initialScanErr := ""
	if scanErr != nil {
		// Remember the error so the periodic rescan does not repeat the same
		// message every rescan_interval until the situation changes.
		initialScanErr = scanErr.Error()
	}
	switch {
	case cfg.Audio.Folder == "" && len(folders) == 0:
		log.Info("no audio folders configured: fallback mode will be used")
	case scanErr != nil:
		log.Error("music library scan failed: falling back to fallback mode", "error", scanErr)
	default:
		log.Info("music library scanned", "tracks", lib.Size(),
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
		FFmpeg:        ffmpegPath,
		Jingle:        cfg.Audio.Jingle,
		JingleEveryN:  cfg.Audio.JingleEveryNTracks,
		NowPlaying:    npWriter,
		Overlay:       overlay,
		ArtistOverlay: artist,
		TitleOverlay:  title,
		Resolver:      resolver,
		Logger:        log,
		Redact:        redact,
		StateFile:     cfg.Audio.StateFile,
		FallbackFile:  cfg.Audio.FallbackFile,
		Processing:    cfg.Audio.Processing,
		Now:           clock,
		Programming: player.Programming{
			Choose:          cfg.Audio.ProgramAt,
			Location:        cfg.Audio.ScheduleLocation(),
			Weights:         weights,
			TrackRepeatGap:  cfg.Audio.TrackRepeatGap,
			ArtistRepeatGap: cfg.Audio.ArtistRepeatGap,
			Jingles:         cfg.Audio.Jingles,
			HourlyJingles:   cfg.Audio.HourlyJingles,
		},
	})

	if cfg.Audio.Jingle != "" && cfg.Audio.JingleEveryNTracks > 0 {
		if f, err := source.OpenLocalMedia(cfg.Audio.Jingle); err != nil {
			log.Warn("audio.jingle is not usable at startup: jingles will be skipped", "path", cfg.Audio.Jingle, "error", err)
		} else {
			_ = f.Close()
		}
	}

	runner := &streamer.Runner{
		FFmpegPath:      ffmpegPath,
		Logger:          log,
		Redact:          redact,
		GracefulTimeout: gracefulTimeout,
	}

	a := &App{
		cfg:     cfg,
		log:     log,
		lib:     lib,
		pl:      pl,
		runner:  runner,
		font:    fontPath,
		overlay: overlay.Path(),
		workDir: workDir,
		art:     art,
		templateText: source.TemplateText{Artist: artist.Path(), Title: title.Path(), Progress: progress.Path(),
			ProgressBar: cfg.Video.Template.Enabled && cfg.Video.Template.ShowProgressBar},
		templateProgress: progress,
		outputURL:        cfg.OutputURL(),
		lastScanErr:      initialScanErr,
		redact:           redact,
		startedAt:        time.Now(),
		rescanRequest:    make(chan struct{}, 1),
	}
	if art != nil && cfg.Video.Template.PlaybackArtwork() {
		a.loadTrackArtwork = newTrackArtworkLoader(cfg.Video.Template, art, ffprobePath)
	}
	if cfg.HTTPAudio.Enabled {
		a.audio = &audioOutput{pcm: fanout.New(2, 32), mp3: fanout.New(32, 32)}
	}
	a.scanFailed.Store(scanErr != nil)
	a.mode = config.ModeFallback

	// Initial image validation (falls back instead of failing if unusable).
	a.refreshImage(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if art != nil && cfg.Video.PrimaryImage() == "" {
		log.Info("video.image is not set: fallback mode will be used")
	}

	if cfg.UptimeKuma.Enabled && strings.TrimSpace(cfg.UptimeKuma.PushURL) != "" {
		a.kuma = kuma.New(cfg.UptimeKuma.PushURL,
			cfg.UptimeKuma.Interval.Duration(),
			cfg.UptimeKuma.Timeout.Duration(),
			a.kumaState,
			log)
	}

	if (cfg.RTMP.Disabled || a.imageOK.Load()) && lib.Size() > 0 {
		a.mode = config.ModeNormal
	}
	log.Info("initial stream mode", "mode", a.mode, "playlist_size", lib.Size(), "image_ok", a.imageOK.Load())
	ready = true
	return a, nil
}

// FFmpeg needs the font on disk; extract the embedded font into the private
// working directory unless an operator-supplied path is configured.
func resolveFont(configured, dir string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	p := filepath.Join(dir, embeddedFontName)
	if err := os.WriteFile(p, assets.DejaVuSansTTF, 0o600); err != nil {
		return "", fmt.Errorf("extract embedded font: %w", err)
	}
	return p, nil
}

// Close removes the private artwork and embedded font after the workers exit.
func (a *App) Close() {
	if a.workDir != "" {
		if err := os.RemoveAll(a.workDir); err != nil {
			a.log.Warn("cannot remove temporary artwork directory", "error", err)
		}
	}
}

func (a *App) setMode(mode string) {
	a.stateMu.Lock()
	prev := a.mode
	a.mode = mode
	if mode != config.ModeFallback {
		a.fallbackSince = time.Time{}
	} else if a.fallbackSince.IsZero() {
		a.fallbackSince = time.Now()
	}
	a.stateMu.Unlock()
	if prev != mode {
		a.log.Info("stream mode changed", "from", prev, "to", mode, "playlist_size", a.lib.Size())
	}
}

type streamState struct {
	mode, lastError             string
	fallbackSince, lastProgress time.Time
	active, healthy             bool
}

func (a *App) streamState() streamState {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	st := streamState{mode: a.mode, lastError: a.lastError, fallbackSince: a.fallbackSince}
	if s := a.session; s != nil {
		select {
		case <-s.Done():
		default:
			st.active = true
			st.lastProgress, st.healthy = s.OutputHealth()
		}
	}
	if a.cfg.RTMP.Disabled && (a.audio == nil || !a.audio.listening.Load()) {
		st.healthy = false
		st.lastError = audioListenerUnavailable
	}
	return st
}

// Healthy requires advancing FFmpeg output and, in MP3-only mode, a live listener.
func (a *App) Healthy() bool { return a.streamState().healthy }

// Status builds the /status JSON document.
func (a *App) Status() api.Status {
	s := a.streamState()
	st := api.Status{
		Version:        a.safeText(version),
		Mode:           s.mode,
		PlaylistSize:   a.lib.Size(),
		FFmpegRestarts: a.restarts.Load(),
		FFmpegActive:   s.active,
		StreamState:    "reconnecting",
		LastError:      s.lastError,
	}
	switch {
	case s.healthy && s.mode == config.ModeNormal:
		st.StreamState = "streaming"
		st.LastError = ""
	case s.healthy:
		st.StreamState = "fallback"
		st.LastError = ""
	case s.lastError == audioListenerUnavailable:
		st.StreamState = "error"
	case s.active && !s.lastProgress.IsZero():
		st.StreamState = "error"
		st.LastError = "ffmpeg_stalled"
	case !s.active && s.lastError == "ffmpeg_start_failed":
		st.StreamState = "error"
	}
	if !s.lastProgress.IsZero() {
		st.LastProgressAt = s.lastProgress.UTC().Format(time.RFC3339Nano)
	}
	if t := a.lib.LastRescan(); !t.IsZero() {
		st.LastRescan = t.UTC().Format(time.RFC3339)
	}
	if st.Mode == config.ModeNormal {
		ps := a.pl.State()
		st.CurrentTrack = a.safeText(ps.TrackRel)
		st.Jingle = ps.Jingle
		st.PositionSeconds = math.Round(ps.PositionSeconds*1000) / 1000
		st.NowPlaying = a.safeText(ps.Title)
		st.NowPlayingSource = ps.Source
	}
	return st
}

// kumaState reports the status pushed to Uptime Kuma.
func (a *App) kumaState() (status, msg string) {
	s := a.streamState()
	if s.lastError == audioListenerUnavailable {
		return "down", audioListenerUnavailable
	}
	if !s.healthy {
		return "down", "ffmpeg_restart_failed"
	}
	if s.mode == config.ModeFallback {
		delay := a.cfg.UptimeKuma.FallbackAlertDelay.Duration()
		if delay > 0 && !s.fallbackSince.IsZero() && time.Since(s.fallbackSince) >= delay {
			return "down", "fallback"
		}
		return "up", "fallback"
	}
	return "up", "streaming"
}

// Refresh the normalized image without disturbing the live encoder.
func (a *App) refreshImage(ctx context.Context) {
	if a.art == nil {
		return
	}
	ok, primaryErr, fallbackErr := a.art.refresh(ctx, a.cfg.Video)
	if ctx.Err() != nil {
		return
	}
	prev := a.imageOK.Swap(ok)
	primary, fallback := "", ""
	if primaryErr != nil {
		primary = a.cfg.Redact(primaryErr.Error())
	}
	if fallbackErr != nil {
		fallback = a.cfg.Redact(fallbackErr.Error())
	}
	if ok && !prev {
		a.log.Info("video image is usable", "path", a.cfg.Video.PrimaryImage())
	} else if !ok && (prev || primary != a.lastImageErr) {
		a.log.Warn("video image is unusable: using fallback artwork", "error", primary)
	}
	if fallback != "" && fallback != a.lastFallbackErr {
		a.log.Warn("cannot use configured fallback artwork or publish frame", "error", fallback)
	}
	templateErr := ""
	if a.art.template.err != nil {
		templateErr = a.redact(a.art.template.err.Error())
		if templateErr != a.lastTemplateErr {
			a.log.Warn("cannot render optional template layer", "error", templateErr)
		}
	}
	a.lastImageErr, a.lastFallbackErr, a.lastTemplateErr = primary, fallback, templateErr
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
			a.rescanOnce(ctx)
		case <-a.rescanRequest:
			a.rescanOnce(ctx)
			a.rescanPending.Store(false)
		}
	}
}

func (a *App) rescanOnce(ctx context.Context) {
	a.rescanMu.Lock()
	defer a.rescanMu.Unlock()
	a.refreshImage(ctx)
	if ctx.Err() != nil {
		return
	}
	diff, err := a.lib.RescanContext(ctx)
	if ctx.Err() != nil {
		return
	}
	a.scanFailed.Store(err != nil)
	if err != nil {
		errText := err.Error()
		if diff.Changed || errText != a.lastScanErr {
			a.log.Error("music library rescan failed: playlist cleared", "error", err)
		} else {
			a.log.Debug("music library still unavailable", "error", err)
		}
		a.lastScanErr = errText
	} else {
		if a.lastScanErr != "" {
			a.log.Info("music library is available again", "tracks", a.lib.Size())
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
}

type outcome int

const (
	outcomeFailure outcome = iota
	outcomeShutdown
)

func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		return max
	}
	return d
}

// supervise runs the FFmpeg sessions until ctx is cancelled.
func (a *App) supervise(ctx context.Context) {
	backoff := a.cfg.Stream.ReconnectDelay.Duration()
	restarted := false
	for {
		if ctx.Err() != nil {
			return
		}
		if a.audio == nil {
			if !a.imageOK.Load() || a.lib.Size() == 0 {
				a.setMode(config.ModeFallback)
				a.pl.EnterFallback()
			} else {
				a.setMode(config.ModeNormal)
				// Restore the current track title before FFmpeg starts.
				a.pl.PrepareNowPlaying()
			}
		}
		if restarted {
			a.restarts.Add(1)
		}
		restarted = true

		in := streamer.BuildInput{
			Config:    a.cfg,
			Mode:      config.ModeNormal, // one video + PCM pipeline for both content modes
			FontFile:  a.font,
			TextFile:  a.overlay,
			Template:  a.templateText,
			OutputURL: a.outputURL,
		}
		if a.art != nil {
			in.Artwork = a.art.path
		}
		startedAt := time.Now()
		sess, err := a.runner.Start(in)
		if err != nil {
			a.stateMu.Lock()
			a.lastError = "ffmpeg_start_failed"
			a.stateMu.Unlock()
			a.log.Error("failed to start ffmpeg", "error", a.cfg.Redact(err.Error()))
			backoff = a.handleFailureWait(ctx, backoff)
			if backoff < 0 {
				return
			}
			continue
		}
		a.stateMu.Lock()
		a.session = sess
		a.stateMu.Unlock()
		a.log.Info("ffmpeg session started", "pid", sess.PID())

		oc := a.watchSession(ctx, sess)
		a.stateMu.Lock()
		a.session = nil
		a.lastError = ""
		if oc == outcomeFailure {
			a.lastError = "ffmpeg_exited"
			if sess.WatchdogFired() {
				a.lastError = "ffmpeg_stalled"
			}
		}
		a.stateMu.Unlock()
		ran := time.Since(startedAt)

		switch oc {
		case outcomeShutdown:
			return
		default:
			if ran >= stableSessionAfter {
				backoff = a.cfg.Stream.ReconnectDelay.Duration()
			}
			if sess.WatchdogFired() {
				a.log.Warn("ffmpeg session killed by progress watchdog", "ran", ran.Round(time.Second))
			} else {
				a.log.Warn("ffmpeg session ended unexpectedly",
					"error", a.cfg.Redact(fmt.Sprint(sess.Err())), "ran", ran.Round(time.Second), "stderr", sess.LastStderr())
			}
			backoff = a.handleFailureWait(ctx, backoff)
			if backoff < 0 {
				return
			}
		}
	}
}

// handleFailureWait sleeps according to the current backoff and advances the
// backoff for the next failure. It returns a negative backoff when the service
// must shut down.
func (a *App) handleFailureWait(ctx context.Context, backoff time.Duration) time.Duration {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return -1
	case <-timer.C:
		return nextBackoff(backoff, maxBackoff)
	}
}

func (a *App) watchSession(ctx context.Context, sess *streamer.Session) outcome {
	if a.audio != nil {
		return a.watchPCM(ctx, sess)
	}
	feedCtx, cancelFeed := context.WithCancel(ctx)
	defer cancelFeed()
	feedCh := make(chan error, 1)
	go func() {
		feedCh <- a.pl.FeedContinuous(feedCtx, sess.Stdin(), a.imageOK.Load, func(fallback bool) {
			if fallback {
				a.setMode(config.ModeFallback)
			} else {
				a.setMode(config.ModeNormal)
			}
		})
	}()

	// Cancellation stops the decoder; stopping FFmpeg releases a blocked
	// PCM write. Join before another session takes ownership of playback.
	select {
	case <-ctx.Done():
		cancelFeed()
		a.log.Info("stopping ffmpeg (shutdown)")
		sess.Stop(true)
		<-feedCh
		return outcomeShutdown
	case err := <-feedCh:
		if ctx.Err() != nil {
			sess.Stop(true)
			return outcomeShutdown
		}
		a.log.Warn("audio feed stopped", "error", a.cfg.Redact(err.Error()))
		sess.Stop(false)
		return outcomeFailure
	case <-sess.Done():
		cancelFeed()
		<-feedCh
		if ctx.Err() != nil {
			return outcomeShutdown
		}
		return outcomeFailure
	}
}

// Run starts the HTTP server, background workers and the stream supervisor
// and blocks until ctx is cancelled (SIGINT/SIGTERM).
func (a *App) Run(ctx context.Context) error {
	if err := a.cfg.HTTP.ValidateAdmin(a.cfg.Audio.StateFile); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", a.cfg.HTTP.Listen)
	if err != nil {
		return fmt.Errorf("http listen %s: %w", a.cfg.HTTP.Listen, err)
	}
	return a.runListener(ctx, ln)
}

func (a *App) runListener(ctx context.Context, ln net.Listener) error {
	if err := a.cfg.ValidateHTTPAudioBind(ln.Addr().String()); err != nil {
		_ = ln.Close()
		return err
	}
	srv := &http.Server{
		Handler:           a.httpHandler(ln.Addr().String()),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 16 << 10,
		ErrorLog:       slog.NewLogLogger(a.log.Handler(), slog.LevelError),
	}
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

	wg.Add(1)
	go func() {
		defer wg.Done()
		a.pl.RunCheckpoints(runCtx)
	}()
	if a.cfg.Audio.Processing.NormalizeLUFS != 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.pl.RunLoudness(runCtx)
		}()
	}

	if a.templateProgress != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.updateProgress(runCtx) }()
	}
	if a.loadTrackArtwork != nil {
		wg.Add(1)
		go func() { defer wg.Done(); a.updatePlaybackArtwork(runCtx) }()
	}
	if a.audio != nil {
		wg.Add(2)
		go func() { defer wg.Done(); a.playSharedPCM(runCtx) }()
		go func() { defer wg.Done(); a.serveAudio(runCtx) }()
		if !a.cfg.RTMP.Disabled {
			wg.Add(1)
			go func() { defer wg.Done(); a.superviseAudio(runCtx) }()
		}
	}

	superviseDone := make(chan struct{})
	go func() {
		defer close(superviseDone)
		if a.cfg.RTMP.Disabled {
			a.superviseAudio(runCtx)
		} else {
			a.supervise(runCtx)
		}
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
	if err := a.pl.Checkpoint(); err != nil {
		a.log.Warn("cannot save final player checkpoint", "error", a.cfg.Redact(err.Error()))
	}
	if !serveConsumed {
		<-serveErr
	}
	a.log.Info("service stopped")
	return runErr
}
