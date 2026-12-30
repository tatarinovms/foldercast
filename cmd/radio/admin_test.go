package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/library"
	"folder-radio/internal/player"
)

const (
	adminFixtureToken = "synthetic-console-password-0123456789"
	adminFixtureRTMP  = "rtmp://127.0.0.1:1/live/synthetic-output-credential"
	adminFixtureKuma  = "http://127.0.0.1:1/push/synthetic-kuma-credential"
)

func fixtureAdminConfig(cfg *config.Config, dir string) {
	cfg.HTTP.AdminEnabled, cfg.HTTP.AdminToken = true, adminFixtureToken
	cfg.HTTP.Listen = "127.0.0.1:0"
	cfg.Audio.StateFile = filepath.Join(dir, "state.json")
	cfg.RTMP.FullURL, cfg.UptimeKuma.PushURL = adminFixtureRTMP, adminFixtureKuma
}

func adminRequest(t *testing.T, origin, method, path, body string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(method, origin+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.SetBasicAuth(config.AdminUser, adminFixtureToken)
	if method != "GET" && method != "HEAD" {
		r.Header.Set("Origin", origin)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	return r
}

func checkNoAdminSecrets(t *testing.T, raw string, r *http.Request) {
	t.Helper()
	for _, secret := range []string{adminFixtureToken, "synthetic-output-credential", "synthetic-kuma-credential",
		adminFixtureRTMP, adminFixtureKuma, strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")} {
		if secret != "" && strings.Contains(raw, secret) {
			t.Fatal("operator response or log exposed a fixture credential")
		}
	}
}

func TestAdminRouterProtectionValidationAndAssets(t *testing.T) {
	dir := t.TempDir()
	loaded, err := config.Load([]byte(`
rtmp:
  full_url: rtmp://127.0.0.1:1/live/synthetic
audio:
  timezone: UTC
  schedule:
    - days: [mon, tue, wed, thu, fri, sat, sun]
      start: "00:00"
      end: "24:00"
      priority: 2
      rotation: sequential
`), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	cfg := *loaded
	fixtureAdminConfig(&cfg, dir)
	cfg.Stream.VideoBitrate = adminFixtureKuma
	cfg.Stream.AudioBitrate = "https://unconfigured.invalid/opaque"
	music := filepath.Join(dir, "music")
	if err := os.Mkdir(music, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, filepath.Join(music, "<img onerror=x>-"+adminFixtureToken+".wav"), []byte("synthetic catalog only"))
	lib := library.New(music, library.Options{Extensions: []string{".wav"}})
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a := &App{cfg: &cfg, lib: lib, redact: cfg.Redactor(), mode: config.ModeNormal,
		startedAt: time.Now(), rescanRequest: make(chan struct{}, 1),
		log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{ReplaceAttr: redactAttr(cfg.Redactor())})),
		pl:  player.New(lib, player.Options{StateFile: cfg.Audio.StateFile})}
	const authority = "127.0.0.1:8080"
	const origin = "http://" + authority
	h := a.httpHandler(authority)
	check := func(method, path, body string, want int, tweak ...func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		r := adminRequest(t, origin, method, path, body)
		for _, f := range tweak {
			f(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body)
		}
		checkNoAdminSecrets(t, w.Body.String()+fmt.Sprint(w.Header()), r)
		return w
	}
	noAuth := func(r *http.Request) { r.Header.Del("Authorization") }
	for _, path := range []string{"/admin", "/admin/", "/admin/console.css", "/admin/console.js", "/api/admin/on-air", "/api/admin/library", "/api/admin/queue", "/api/admin/settings", "/api/admin/schedule", "/api/admin/history"} {
		w := check("GET", path, "", 401, noAuth)
		if w.Header().Get("WWW-Authenticate") == "" {
			t.Error("missing Basic challenge")
		}
		check("GET", path, "", 200)
	}
	check("GET", "/status", "", 200, noAuth)
	check("GET", "/healthz", "", 503, noAuth)
	check("GET", "/admin/", "", 401, func(r *http.Request) { r.SetBasicAuth("wrong", adminFixtureToken) })
	check("GET", "/admin/", "", 401, func(r *http.Request) { r.SetBasicAuth(config.AdminUser, "wrong") })
	check("GET", "/admin/", "", 403, func(r *http.Request) { r.Host = "not-the-bound-host.invalid" })
	check("GET", "/not-an-endpoint?x="+adminFixtureToken, "", 404, noAuth)
	for _, tc := range []struct{ method, route, body string }{
		{"POST", "skip", ""}, {"POST", "rescan", ""}, {"PUT", "queue", `{"ids":[]}`},
		{"PATCH", "settings", `{"audio.shuffle":true}`},
	} {
		p := "/api/admin/" + tc.route
		check(tc.method, p, tc.body, 401, noAuth)
		check(tc.method, p, tc.body, 403, func(r *http.Request) { r.Header.Del("Origin") })
		check(tc.method, p, tc.body, 403, func(r *http.Request) { r.Header.Set("Origin", "null") })
		check(tc.method, p, tc.body, 403, func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:8081") })
		check(tc.method, p, tc.body, 403, func(r *http.Request) { r.Header.Add("Origin", origin) })
	}
	if _, err := os.Stat(cfg.Audio.StateFile); !os.IsNotExist(err) || a.rescanPending.Load() {
		t.Fatal("denied mutation changed state")
	}
	check("OPTIONS", "/api/admin/queue", "", 403, func(r *http.Request) { r.Header.Set("Origin", "https://other.invalid") })
	check("OPTIONS", "/api/admin/queue", "", 405)
	check("GET", "/api/admin/skip", "", 405)
	check("POST", "/api/admin/skip", "", 409)
	check("POST", "/api/admin/rescan", "{}", 400)
	check("POST", "/api/admin/rescan", "", 202)
	check("POST", "/api/admin/rescan", "", 409)
	check("PUT", "/api/admin/settings", `{}`, 405)
	check("PATCH", "/api/admin/settings", `{"audio.shuffle":true}`, 503)
	check("PUT", "/api/admin/queue", `{"ids":[]}`, 415, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	check("PUT", "/api/admin/queue", `{"ids":null}`, 400)
	check("PUT", "/api/admin/queue", `{"ids":[]} {}`, 400)
	check("PUT", "/api/admin/queue", `{"ids":["/tmp/not-a-library-id"]}`, 400)
	check("PUT", "/api/admin/queue", `{"ids":[],"path":"`+adminFixtureToken+`"}`, 400)
	check("PUT", "/api/admin/queue", strings.Repeat(" ", 8200)+`{"ids":[]}`, 413)
	check("GET", "/api/admin/library?offset=-1", "", 400)
	w := check("GET", "/api/admin/library?q=onerror", "", 200)
	if strings.Contains(w.Body.String(), "<img") || !strings.Contains(w.Body.String(), `\u003cimg`) || strings.Contains(w.Body.String(), music) {
		t.Fatalf("library serialization was not escaped and relative: %s", w.Body)
	}
	w = check("GET", "/api/admin/schedule", "", 200)
	if !strings.Contains(w.Body.String(), `"active_rotation":"sequential"`) || !strings.Contains(w.Body.String(), `"end":"24:00"`) {
		t.Fatalf("schedule did not reflect the normalized weekly configuration: %s", w.Body)
	}
	w = check("GET", "/api/admin/settings", "", 200)
	if strings.Contains(w.Body.String(), "://") || !strings.Contains(w.Body.String(), `"editable":false`) {
		t.Fatalf("settings were not safe/read-only: %s", w.Body)
	}
	w = check("GET", "/admin/", "", 200)
	for _, expected := range []string{`name="viewport"`, "On Air", "Skip current", "Operator queue", "Weekly schedule", "pending restart", "Save for next restart"} {
		if !strings.Contains(w.Body.String(), expected) {
			t.Errorf("HTML missing %q", expected)
		}
	}
	if csp := w.Header().Get("Content-Security-Policy"); strings.Contains(csp, "unsafe-inline") || !strings.Contains(csp, "frame-ancestors 'none'") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unsafe panel headers: %v", w.Header())
	}
	w = check("GET", "/admin/console.css", "", 200)
	for _, expected := range []string{"prefers-color-scheme: dark", "max-width: 42rem", "grid-template-columns: 14rem"} {
		if !strings.Contains(w.Body.String(), expected) {
			t.Errorf("CSS missing %q", expected)
		}
	}
	w = check("GET", "/admin/console.js", "", 200)
	if strings.Contains(w.Body.String(), "innerHTML") || !strings.Contains(w.Body.String(), "textContent") {
		t.Fatal("console must render untrusted values as text")
	}

	// A configured but unwritable checkpoint must not result in a live-only edit.
	a.pl = player.New(lib, player.Options{StateFile: filepath.Join(dir, "missing-parent", "state.json")})
	h = a.httpHandler(authority)
	id := player.TrackID(lib.Snapshot()[0])
	check("PUT", "/api/admin/queue", fmt.Sprintf(`{"ids":[%q]}`, id), 503)
	if len(a.pl.OperatorQueue()) != 0 {
		t.Fatal("failed save published a queue edit")
	}

	a.log.Warn(adminFixtureKuma, "error", fmt.Errorf("destination %s", adminFixtureRTMP), "track", []string{adminFixtureToken})
	checkNoAdminSecrets(t, logs.String(), adminRequest(t, origin, "GET", "/admin/", ""))
	if strings.Contains(logs.String(), "://") {
		t.Fatal("log exposed a URL")
	}
	cfg.HTTP.AdminEnabled = false
	h = a.httpHandler(authority)
	check("GET", "/admin/", "", 404)
	check("GET", "/api/admin/settings", "", 404)
}

func TestAdminLiveOperationsAndPersistence(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	fixtureAdminConfig(&cfg, dir)
	makeTone := func(name string, hz int, metadata ...string) {
		t.Helper()
		args := []string{"-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=14", hz)}
		runMedia(t, ffmpeg, append(append(args, metadata...), filepath.Join(cfg.Audio.Folder, name))...)
	}
	makeTone("a-current.flac", 400, "-metadata", "title=Fixture track "+adminFixtureToken+" "+adminFixtureKuma+" https://test.invalid/unconfigured")
	makeTone("b-automatic.wav", 800)
	out := filepath.Join(dir, "admin-operations.flv")
	url, receiveDone := loopbackReceiver(t, ffmpeg, out)
	a := captureApp(t, &cfg, url)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origin := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() { defer close(done); runErr = a.runListener(ctx, ln) }()
	stop := func() {
		cancel()
		select {
		case <-done:
			if runErr != nil {
				t.Error(runErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("service did not stop")
		}
	}
	t.Cleanup(stop)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	hit := func(method, route, body string, status int, dest any) {
		t.Helper()
		r := adminRequest(t, origin, method, "/api/admin/"+route, body)
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("%s %s: %v, status %d, body %s", method, route, err, res.StatusCode, raw)
		}
		checkNoAdminSecrets(t, string(raw), r)
		if dest != nil && json.Unmarshal(raw, dest) != nil {
			t.Fatalf("invalid JSON for %s: %s", route, raw)
		}
	}
	waitFor(t, a, "initial synthetic playout", func() bool {
		return a.Healthy() && a.Status().CurrentTrack == "a-current.flac" && a.Status().PositionSeconds > 1.5
	})
	session := a.testSession()
	var air onAirView
	hit("GET", "on-air", "", 200, &air)
	if !air.OnAir || !air.CanSkip || air.UptimeSeconds < 1 || air.PositionSeconds < 1 || air.LastProgressAt == "" || air.NextTrack != "b-automatic.wav" {
		t.Fatalf("incomplete on-air snapshot: %+v", air)
	}
	if !strings.Contains(air.NowPlaying, "Fixture track") || strings.Contains(air.NowPlaying, "://") {
		t.Fatalf("fixture now-playing metadata was not sanitized: %q", air.NowPlaying)
	}
	legacy, err := client.Get(origin + "/status")
	if err != nil {
		t.Fatal(err)
	}
	legacyBody, err := io.ReadAll(legacy.Body)
	legacy.Body.Close()
	if err != nil || legacy.StatusCode != 200 {
		t.Fatalf("legacy status failed: %v, %d", err, legacy.StatusCode)
	}
	checkNoAdminSecrets(t, string(legacyBody), adminRequest(t, origin, "GET", "/status", ""))
	if strings.Contains(string(legacyBody), "://") || !strings.Contains(string(legacyBody), "Fixture track") {
		t.Fatal("legacy status did not display sanitized metadata")
	}
	makeTone("c-rescanned.wav", 1200)
	hit("POST", "rescan", "", 202, nil)
	waitFor(t, a, "operator-triggered scan", func() bool { return a.lib.Size() == 3 && !a.rescanPending.Load() })
	var catalog libraryView
	hit("GET", "library", "", 200, &catalog)
	if len(catalog.Tracks) != 3 || catalog.Tracks[2].Name != "c-rescanned.wav" {
		t.Fatalf("rescan catalog: %+v", catalog)
	}
	b, c := catalog.Tracks[1].ID, catalog.Tracks[2].ID
	hit("PUT", "queue", fmt.Sprintf(`{"ids":[%q,%q,%q]}`, b, c, b), 204, nil)
	hit("PUT", "queue", fmt.Sprintf(`{"ids":[%q,%q]}`, c, b), 204, nil)
	hit("GET", "on-air", "", 200, &air)
	if air.NextKind != "operator" || air.NextTrack != "c-rescanned.wav" || air.CurrentTrack != "a-current.flac" {
		t.Fatalf("queue edit interrupted current or did not change next: %+v", air)
	}
	if restored := player.New(a.lib, player.Options{StateFile: cfg.Audio.StateFile}).OperatorQueue(); len(restored) != 2 || restored[0] != c || restored[1] != b {
		t.Fatalf("saved replacement was not reloadable immediately: %v", restored)
	}
	before := session.Progress().OutTime()
	hit("POST", "skip", "", 202, nil)
	waitFor(t, a, "queue override audio and output progress", func() bool {
		return a.Status().CurrentTrack == "c-rescanned.wav" && a.Status().PositionSeconds > 1.5 && session.Progress().OutTime() > before+1_000_000
	})
	if a.testSession() != session || a.Status().FFmpegRestarts != 0 {
		t.Fatal("operator actions restarted the encoder")
	}
	stop()
	receiveDone()
	verifyPTS(t, ffprobe, out, "a:0", 0.08)
	var tones []int
	for pcm := capturePCM(t, ffmpeg, out); len(pcm) >= 2*pcmWindow; pcm = pcm[2*pcmWindow:] {
		tone := classifyTone(pcm[:2*pcmWindow])
		if tone == 800 {
			t.Fatal("automatic track played ahead of the queue override")
		}
		tones = append(tones, tone)
	}
	verifyRuns(t, "admin skip receiver audio Hz", tones, []int{400, 1200}, 8)
	fresh := captureApp(t, &cfg, filepath.Join(dir, "unused.flv"))
	h := fresh.httpHandler(ln.Addr().String())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, adminRequest(t, origin, "GET", "/api/admin/history", ""))
	var history []historyRow
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &history) != nil || len(history) != 2 || history[0].Name != "c-rescanned.wav" || history[1].Name != "a-current.flac" {
		t.Fatalf("history not restored on startup: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, adminRequest(t, origin, "GET", "/api/admin/queue", ""))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "b-automatic.wav") || strings.Contains(w.Body.String(), "c-rescanned.wav") {
		t.Fatalf("remaining queue not restored: %d %s", w.Code, w.Body)
	}
	t.Logf("skip, rescan, and queue edits kept encoder PID %d, with zero restarts; history and remaining queue reloaded", session.PID())
}
