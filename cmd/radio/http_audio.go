package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/fanout"
	"folder-radio/internal/streamer"
)

const audioListenerUnavailable = "http_audio_listener_unavailable"

type audioOutput struct {
	pcm, mp3  *fanout.Hub
	session   atomic.Pointer[streamer.Session]
	listening atomic.Bool
}

func (a *App) playSharedPCM(ctx context.Context) {
	a.pl.PrepareNowPlaying()
	// Keep the legacy artwork fallback policy with RTMP enabled. In
	// audio-only mode there is no artwork requirement at all.
	available := func() bool { return a.cfg.RTMP.Disabled || a.imageOK.Load() }
	err := a.pl.FeedContinuous(ctx, a.audio.pcm, available, func(fallback bool) {
		if fallback {
			a.setMode(config.ModeFallback)
		} else {
			a.setMode(config.ModeNormal)
		}
	})
	if ctx.Err() == nil && err != nil {
		a.log.Error("shared PCM feed stopped", "error", a.redact(err.Error()))
	}
}

func (a *App) watchPCM(ctx context.Context, sess *streamer.Session) outcome {
	sub := a.audio.pcm.Subscribe(false)
	if sub == nil {
		sess.Stop(false)
		return outcomeFailure
	}
	defer sub.Close()
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sess.Done():
				return
			case <-sub.Done():
				return
			case chunk := <-sub.Chunks():
				if n, err := sess.Stdin().Write(chunk); err != nil || n != len(chunk) {
					return
				}
			}
		}
	}()

	select {
	case <-ctx.Done():
	case <-sess.Done():
	case <-feedDone:
	case <-sub.Done():
		if ctx.Err() == nil {
			a.log.Warn("encoder PCM queue full; restarting only this encoder", "pid", sess.PID())
		}
	}
	// Stop also releases a feeder blocked in the kernel pipe write.
	shutdown := ctx.Err() != nil
	sess.Stop(shutdown)
	<-feedDone
	if shutdown {
		return outcomeShutdown
	}
	return outcomeFailure
}

func (a *App) superviseAudio(ctx context.Context) {
	base := a.cfg.Stream.ReconnectDelay.Duration()
	backoff := base
	for attempt := 0; ctx.Err() == nil; attempt++ {
		if attempt > 0 && a.cfg.RTMP.Disabled {
			a.restarts.Add(1)
		}
		started := time.Now()
		s, err := a.runner.StartMP3(a.cfg.Stream.AudioSampleRate, a.audio.mp3)
		if err != nil {
			a.setAudioState(nil, "ffmpeg_start_failed")
			a.log.Warn("cannot start HTTP audio encoder", "error", a.redact(err.Error()))
		} else {
			a.audio.session.Store(s)
			a.setAudioState(s, "")
			a.log.Info("HTTP audio encoder started", "pid", s.PID())
			oc := a.watchPCM(ctx, s)
			a.audio.mp3.Reset()
			a.audio.session.Store(nil)
			if oc == outcomeShutdown {
				a.setAudioState(nil, "")
				return
			}
			code := "ffmpeg_exited"
			if s.WatchdogFired() {
				code = "ffmpeg_stalled"
			}
			a.setAudioState(nil, code)
			a.log.Warn("HTTP audio encoder ended", "code", code, "stderr", s.LastStderr())
			if time.Since(started) >= stableSessionAfter {
				backoff = base
			}
		}
		backoff = a.handleFailureWait(ctx, backoff)
		if backoff < 0 {
			return
		}
	}
}

func (a *App) setAudioState(s *streamer.Session, code string) {
	if a.cfg.RTMP.Disabled {
		a.stateMu.Lock()
		a.session, a.lastError = s, code
		a.stateMu.Unlock()
	}
}

// The audio listener has its own lifecycle. A bind or accept error must not
// shut down the RTMP publisher or expose routes from the management server.
func (a *App) serveAudio(ctx context.Context) {
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp", a.cfg.HTTPAudio.Listen)
		if err == nil {
			a.log.Info("HTTP audio listening", "addr", ln.Addr().String(), "path", a.cfg.HTTPAudio.Path)
			a.audio.listening.Store(true)
			err = serveAudioListener(ctx, ln, audioHandler(a.cfg.HTTPAudio.Path, a.audio.mp3))
			a.audio.listening.Store(false)
		}
		if ctx.Err() != nil {
			return
		}
		a.log.Warn("HTTP audio listener unavailable", "error", a.redact(fmt.Sprint(err)))
		if a.handleFailureWait(ctx, 5*time.Second) < 0 {
			return
		}
	}
}

func serveAudioListener(ctx context.Context, ln net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10,
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	defer srv.Close()
	return srv.Serve(ln)
}

func audioHandler(path string, hub *fanout.Hub) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.URL.RawPath != "" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		sub := hub.Subscribe(true)
		if sub == nil {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "audio unavailable; retry shortly", http.StatusServiceUnavailable)
			return
		}
		defer sub.Close()
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodHead {
			return
		}
		// Close rather than keep a live stream's connection available for
		// another request after a queue overflow or write timeout.
		w.Header().Set("Connection", "close")
		rc := http.NewResponseController(w)
		deadline := func() error { return rc.SetWriteDeadline(time.Now().Add(3 * time.Second)) }
		if deadline() != nil || rc.Flush() != nil {
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case <-sub.Done():
				return
			case chunk := <-sub.Chunks():
				select {
				case <-sub.Done():
					return
				default:
				}
				if deadline() != nil {
					return
				}
				if _, err := w.Write(chunk); err != nil || rc.Flush() != nil {
					return
				}
			}
		}
	})
}
