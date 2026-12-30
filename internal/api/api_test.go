package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz(t *testing.T) {
	healthy := true
	h := Handler(func() Status { return Status{Mode: "normal"} }, func() bool { return healthy })

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("healthy code = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "ok\n" {
		t.Errorf("healthy body = %q", rec.Body.String())
	}

	healthy = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unhealthy code = %d, want 503", rec.Code)
	}
}

func TestStatus(t *testing.T) {
	want := Status{
		Mode:             "normal",
		CurrentTrack:     "sub/track.mp3",
		PositionSeconds:  12.5,
		PlaylistSize:     7,
		LastRescan:       "2026-12-27T10:00:00Z",
		FFmpegRestarts:   2,
		FFmpegActive:     true,
		NowPlaying:       "Кино — Группа крови",
		NowPlayingSource: "tags",
		StreamState:      "streaming",
		LastProgressAt:   "2026-12-27T10:00:01Z",
	}
	h := Handler(func() Status { return want }, func() bool { return true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	for _, field := range []string{
		"version", "mode", "current_track", "position_seconds", "playlist_size",
		"last_rescan", "ffmpeg_restarts", "ffmpeg_active", "jingle", "now_playing", "now_playing_source",
		"stream_state", "last_progress_at", "last_error",
	} {
		if _, ok := raw[field]; !ok {
			t.Errorf("status JSON missing field %q", field)
		}
	}
	if raw["now_playing"] != want.NowPlaying {
		t.Errorf("now_playing = %v", raw["now_playing"])
	}
	if raw["stream_state"] != want.StreamState || raw["last_progress_at"] != want.LastProgressAt || raw["last_error"] != "" {
		t.Errorf("unexpected stream status: %v", raw)
	}
	if raw["position_seconds"] != 12.5 {
		t.Errorf("position_seconds = %v", raw["position_seconds"])
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := Handler(func() Status { return Status{} }, func() bool { return true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/status", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /status code = %d, want 405", rec.Code)
	}
}
