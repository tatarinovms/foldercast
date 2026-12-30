//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"folder-radio/internal/config"
	"folder-radio/internal/library"
	"folder-radio/internal/player"
)

func TestSettingsREST(t *testing.T) {
	t.Setenv("RADIO_HTTP_ADMIN_TOKEN", adminFixtureToken)
	t.Setenv("SYNTHETIC_KUMA_URL", adminFixtureKuma)
	t.Setenv("RADIO_VIDEO_FPS", "24")
	dir := t.TempDir()
	path := filepath.Join(dir, "radio.yaml")
	state := filepath.Join(dir, "state.json")
	startup := []byte(fmt.Sprintf(`# fixture comment
rtmp:
  full_url: %s # preserve this too
http_audio: {enabled: true}
http:
  admin_enabled: true
  admin_settings_write: true
  listen: 127.0.0.1:8080
  admin_https_origin: https://radio.example.test:8443
uptime_kuma: {push_url: '${SYNTHETIC_KUMA_URL}'}
audio:
  state_file: %q
  jingle: local-jingle.wav
video:
  fps: 30
  show_now_playing: false
unknown_legacy: {keep: yes}
`, adminFixtureRTMP, state))
	if err := os.WriteFile(path, startup, 0640); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, store, err := config.LoadFileWithSettings(path)
	if err != nil || store == nil {
		t.Fatalf("settings store unavailable: %v", err)
	}
	lib := library.New("", library.Options{})
	app := &App{cfg: cfg, settings: store, lib: lib, pl: player.New(lib, player.Options{})}
	service := httptest.NewServer(app.httpHandler(cfg.HTTP.Listen))
	defer service.Close()
	const local = "http://127.0.0.1:8080"
	const httpsOrigin = "https://radio.example.test:8443"
	// Exercise the real HTTP handler over local TCP with a TLS-terminating
	// proxy. The original authority, Origin and auth reach the upstream.
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := http.NewRequestWithContext(r.Context(), r.Method, service.URL+r.URL.RequestURI(), r.Body)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		up.Host, up.Header = r.Host, r.Header.Clone()
		resp, err := service.Client().Do(up)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	read := func() []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	call := func(method, route, body string, want int, throughTLS bool, tweak ...func(*http.Request)) []byte {
		t.Helper()
		origin, base, client := local, service.URL, service.Client()
		if throughTLS {
			origin, base, client = httpsOrigin, proxy.URL, proxy.Client()
		}
		r := adminRequest(t, origin, method, route, body)
		r.Host, r.URL.Host = r.URL.Host, strings.SplitN(base, "://", 2)[1]
		for _, f := range tweak {
			f(r)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d: %s (%v)", method, route, resp.StatusCode, want, b, err)
		}
		checkNoAdminSecrets(t, string(b)+fmt.Sprint(resp.Header), r)
		return b
	}
	const route = "/api/admin/settings"
	decode := func(b []byte, editable, pending bool) config.SettingsView {
		t.Helper()
		var view config.SettingsView
		if err := json.Unmarshal(b, &view); err != nil || view.PendingRestart != pending || view.Editable != editable || view.Apply != "restart_required" || !view.Locked["video.fps"] {
			t.Fatalf("unexpected view: %s (%v)", b, err)
		}
		return view
	}
	decode(call("GET", route, "", 200, false), true, false)
	call("GET", "/admin/", "", 200, true)
	call("GET", "/admin/console.js", "", 200, true)
	call("PATCH", route, `{"audio.shuffle":true}`, 401, true, func(r *http.Request) { r.Header.Del("Authorization") })
	call("PATCH", route, `{"audio.shuffle":true}`, 403, true, func(r *http.Request) { r.Header.Set("Origin", local) })
	call("PATCH", route, `{"audio.shuffle":true}`, 403, true, func(r *http.Request) {
		r.Host = "not-configured.example.test"
		r.Header.Set("X-Forwarded-Host", "radio.example.test:8443")
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	call("PATCH", route, `{"audio.shuffle":true}`, 403, false, func(r *http.Request) { r.Header.Set("Origin", httpsOrigin) })
	call("PATCH", route, `{"audio.shuffle":true}`, 415, false, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	call("PATCH", route, strings.Repeat(" ", 8200)+`{}`, 413, false)
	for _, invalid := range []string{
		`{}`, `[]`, `null`, `{"audio.shuffle":null}`, `{"audio.shuffle":1}`, `{"audio.shuffle":true,"audio.shuffle":false}`,
		`{"audio.shuffle":true} {}`, `{"Audio.shuffle":true}`, `{"video.width":641}`, `{"video.height":4000}`,
		`{"audio.rescan_interval":"1ms"}`, `{"uptime_kuma.interval":30}`, `{"uptime_kuma.timeout":"31s"}`,
		`{"audio.jingle_every_n_tracks":-1}`, `{"audio.processing.normalize_lufs":-4}`,
		`{"rtmp.full_url":"` + adminFixtureRTMP + `"}`, `{"uptime_kuma.push_url":"` + adminFixtureKuma + `"}`,
		`{"rtmp.key":"` + adminFixtureToken + `"}`, `{"http.admin_token":"` + adminFixtureToken + `"}`,
		`{"audio.jingle":"/tmp/no-media"}`, `{"video.image":"/tmp/no-image"}`, `{"http.listen":"0.0.0.0:8080"}`,
	} {
		call("PATCH", route, invalid, 400, false)
	}
	call("PATCH", route, `{"audio.shuffle":true,"video.fps":24}`, 409, false)
	if !bytes.Equal(startup, read()) {
		t.Fatal("denied writes changed YAML")
	}
	body := call("PATCH", route, `{"audio.shuffle":true,"audio.jingle_every_n_tracks":5,"audio.processing.fade_duration":"30ms","rtmp.disabled":true,"video.width":640,"uptime_kuma.enabled":true,"uptime_kuma.interval":"30s"}`, 200, true)
	v := decode(body, true, true)
	if v.Values["audio.shuffle"] != true || v.Values["video.width"] != float64(640) || v.Values["rtmp.disabled"] != true || cfg.RTMP.Disabled || cfg.Audio.Shuffle || cfg.Video.Width != 1280 || cfg.UptimeKuma.Enabled {
		t.Fatal("save failed to update only the pending config")
	}
	decode(call("GET", route, "", 200, false), true, true)
	persisted := read()
	for _, expected := range []string{"# fixture comment", "# preserve this too", adminFixtureRTMP, "${SYNTHETIC_KUMA_URL}", "local-jingle.wav", "fps: 30", "unknown_legacy: {keep: yes}"} {
		if !bytes.Contains(persisted, []byte(expected)) {
			t.Fatal("lost untouched YAML content")
		}
	}
	if bytes.Contains(persisted, []byte(adminFixtureKuma)) || bytes.Contains(persisted, []byte(adminFixtureToken)) {
		t.Fatal("persisted resolved credentials")
	}
	updated, err := os.Stat(path)
	if err != nil || os.SameFile(original, updated) || updated.Mode().Perm() != original.Mode().Perm() {
		t.Fatalf("expected atomic replacement with same mode: %v", err)
	}
	a, b := original.Sys().(*syscall.Stat_t), updated.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid || a.Gid != b.Gid {
		t.Fatal("replacement changed ownership")
	}
	restarted, nextStore, err := config.LoadFileWithSettings(path)
	if err != nil || nextStore == nil || !restarted.RTMP.Disabled || restarted.Audio.JingleEveryNTracks != 5 ||
		restarted.Audio.Processing.FadeDuration.Duration().String() != "30ms" || !restarted.UptimeKuma.Enabled || restarted.UptimeKuma.PushURL != adminFixtureKuma || nextStore.View(restarted).PendingRestart {
		t.Fatalf("restart did not load persisted config: %v", err)
	}
	decode(call("PATCH", route, `{"audio.shuffle":false,"audio.jingle_every_n_tracks":3,"audio.processing.fade_duration":"0s","rtmp.disabled":false,"video.width":1280,"uptime_kuma.enabled":false,"uptime_kuma.interval":"1m"}`, 200, false), true, false)
}
