// Package api implements the service HTTP endpoints: /healthz and /status.
package api

import (
	"encoding/json"
	"io"
	"net/http"
)

// Status is the JSON document returned by GET /status.
type Status struct {
	Version          string  `json:"version"`
	Mode             string  `json:"mode"`
	CurrentTrack     string  `json:"current_track"`
	Jingle           bool    `json:"jingle"`
	PositionSeconds  float64 `json:"position_seconds"`
	PlaylistSize     int     `json:"playlist_size"`
	LastRescan       string  `json:"last_rescan"`
	FFmpegRestarts   int64   `json:"ffmpeg_restarts"`
	FFmpegActive     bool    `json:"ffmpeg_active"`
	NowPlaying       string  `json:"now_playing"`
	NowPlayingSource string  `json:"now_playing_source"`
}

// Handler returns the HTTP handler with two GET endpoints:
//
//	GET /healthz — 200 when the service is alive and FFmpeg is active, 503 otherwise;
//	GET /status  — JSON status document.
func Handler(status func() Status, healthy func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if healthy() {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "unhealthy: ffmpeg is not running\n")
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(status())
	})
	return mux
}
