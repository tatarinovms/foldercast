package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"folder-radio/internal/api"
	"folder-radio/internal/config"
	"folder-radio/internal/library"
	"folder-radio/internal/player"
	"folder-radio/internal/streamer"
)

func testApp(cfg *config.Config, ffmpeg, output string) *App {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	lib := library.New(cfg.Audio.Folder, library.Options{Extensions: cfg.Audio.Extensions})
	return &App{cfg: cfg, log: log, lib: lib, mode: config.ModeFallback, outputURL: output,
		pl:     player.New(lib, player.Options{FFmpeg: ffmpeg}),
		runner: &streamer.Runner{FFmpegPath: ffmpeg, Redact: cfg.Redact}}
}

func superviseTest(t *testing.T, a *App) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.supervise(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			t.Error("supervisor did not shut down")
		}
	}
	t.Cleanup(stop)
	return stop
}

func (a *App) testSession() *streamer.Session {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.session
}

func waitFor(t *testing.T, a *App, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := a.testSession(); s != nil {
		t.Logf("output clock: %d; FFmpeg stderr: %s", s.Progress().OutTime(), s.LastStderr())
	}
	t.Fatalf("waiting for %s: %+v", what, a.Status())
}

func requireHealth(t *testing.T, a *App, code int) {
	t.Helper()
	w := httptest.NewRecorder()
	api.Handler(a.Status, a.Healthy).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != code {
		t.Fatalf("healthz = %d, want %d; %+v", w.Code, code, a.Status())
	}
}

func TestReconnectNeedsFreshProgress(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-ffmpeg")
	// File gates make the first failure and second session's progress explicit.
	script := fmt.Sprintf(`#!/bin/sh
cd %q || exit 1
if [ ! -e started ]; then
  touch started
  printf 'out_time_us=8000000\nprogress=continue\n' >&3
  while [ ! -e fail ]; do sleep 0.02; done
  exit 1
fi
while [ ! -e advance ]; do
  echo progress=continue >&3
  sleep 0.02
done
printf 'out_time_us=1000\nprogress=continue\n' >&3
exec sleep 30
`, dir)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	gate := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.Stream.ReconnectDelay = config.Duration(400 * time.Millisecond)
	a := testApp(&cfg, path, filepath.Join(dir, "out.flv"))
	a.runner.GracefulTimeout = 100 * time.Millisecond
	requireHealth(t, a, http.StatusServiceUnavailable)
	superviseTest(t, a)
	waitFor(t, a, "first session output", a.Healthy)
	requireHealth(t, a, http.StatusOK)
	if got := a.Status(); got.StreamState != "fallback" || got.LastProgressAt == "" {
		t.Fatalf("first session: %+v", got)
	}
	if status, msg := a.kumaState(); status != "up" || msg != "fallback" {
		t.Fatalf("legacy Kuma fallback = %s/%s", status, msg)
	}
	// Configure a positive delay and test the threshold without sleeping.
	cfg.UptimeKuma.FallbackAlertDelay = config.Duration(time.Minute)
	if status, _ := a.kumaState(); status != "up" {
		t.Fatalf("Kuma before alert delay = %s", status)
	}
	a.stateMu.Lock()
	a.fallbackSince = time.Now().Add(-time.Minute)
	a.stateMu.Unlock()
	if status, msg := a.kumaState(); status != "down" || msg != "fallback" {
		t.Fatalf("Kuma after alert delay = %s/%s", status, msg)
	}

	gate("fail")
	waitFor(t, a, "failure diagnosis", func() bool { return a.Status().LastError == "ffmpeg_exited" })
	requireHealth(t, a, http.StatusServiceUnavailable)
	waitFor(t, a, "FFmpeg restarted without output", func() bool {
		st := a.Status()
		return st.FFmpegRestarts == 1 && st.FFmpegActive && st.StreamState == "reconnecting" && st.LastProgressAt == ""
	})
	requireHealth(t, a, http.StatusServiceUnavailable)
	gate("advance")
	waitFor(t, a, "new session output at a lower timestamp", a.Healthy)
	requireHealth(t, a, http.StatusOK)
	if got := a.Status(); got.LastError != "" || got.StreamState != "fallback" {
		t.Fatalf("recovered status: %+v", got)
	}
}

func runMedia(t *testing.T, path string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("synthetic fixture command %v: %v: %s", args, err, &stderr)
	}
	return out
}

func TestImageSessionSurvivesFolderOutageWithMixedRates(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	dir := t.TempDir()
	folder := filepath.Join(dir, "tones")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, fixture := range []struct{ hz, rate int }{{400, 44100}, {800, 48000}} {
		wave := fmt.Sprintf("sine=frequency=%d:sample_rate=%d:duration=0.6", fixture.hz, fixture.rate)
		runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", wave, filepath.Join(folder, fmt.Sprintf("%d.wav", i)))
	}
	image := filepath.Join(dir, "image.ppm")
	if err := os.WriteFile(image, append([]byte("P6\n160 90\n255\n"), bytes.Repeat([]byte{32, 96, 128}, 160*90)...), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.flv")
	cfg := config.Default()
	cfg.Audio.Folder = folder
	cfg.Video.Image = image
	cfg.Video.Width, cfg.Video.Height, cfg.Video.FPS = 160, 90, 10
	// Also lose the public now-playing file with the folder; the encoder
	// must use its private overlay input and continue broadcasting.
	cfg.Video.NowPlayingFile = filepath.Join(folder, "now-playing.txt")
	cfg.Stream.Preset, cfg.Stream.VideoBitrate = "ultrafast", "300k"
	const rate = 48000
	cfg.Stream.AudioSampleRate = rate
	cfg.Audio.StateFile = ""
	a, err := newApp(context.Background(), &cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.outputURL = out
	stop := superviseTest(t, a)
	waitFor(t, a, "audio and video output", func() bool {
		s := a.testSession()
		return s != nil && s.Progress().OutTime() > 1_300_000 && a.Status().StreamState == "streaming"
	})
	session := a.testSession()

	rename := func(from, to string) {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		a.rescanOnce(context.Background())
	}
	offline := folder + "-offline"
	rename(folder, offline)
	waitFor(t, a, "empty-library fallback", func() bool { return a.Status().StreamState == "fallback" })
	before := session.Progress().OutTime()
	waitFor(t, a, "advancing output in the original session during silence", func() bool {
		return session.Progress().OutTime() > before+1_200_000
	})
	if st := a.Status(); st.Mode != config.ModeFallback || st.PlaylistSize != 0 || st.CurrentTrack != "" || st.FFmpegRestarts != 0 || a.testSession() != session {
		t.Fatalf("outage status: %+v", st)
	}
	requireHealth(t, a, http.StatusOK)

	rename(offline, folder)
	before = session.Progress().OutTime()
	waitFor(t, a, "streaming recovery in the original session", func() bool {
		return a.Status().StreamState == "streaming" && session.Progress().OutTime() > before+1_400_000
	})
	if a.testSession() != session || a.Status().FFmpegRestarts != 0 {
		t.Fatal("encoder restarted across folder outage")
	}
	stop()
	gotRate := runMedia(t, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=sample_rate", "-of", "csv=p=0", out)
	if strings.TrimSpace(string(gotRate)) != strconv.Itoa(rate) {
		t.Fatalf("output sample rate = %s", gotRate)
	}
	pcm := runMedia(t, ffmpeg, "-v", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-f", "s16le", "pipe:1")
	// Classify 50 ms audio windows by peak and positive crossings. This
	// verifies actual frequency, duration, silence, and resumed output.
	const window = rate / 20
	var runs []struct{ hz, n int }
	for len(pcm) >= 2*window {
		var crossings, peak, prev int
		for i := 0; i < window; i++ {
			sample := int(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
			peak = max(peak, sample, -sample)
			if prev <= 0 && sample > 0 {
				crossings++
			}
			prev = sample
		}
		pcm = pcm[2*window:]
		hz := -1
		switch {
		case peak < 40:
			hz = 0
		case crossings >= 19 && crossings <= 21:
			hz = 400
		case crossings >= 39 && crossings <= 41:
			hz = 800
		}
		if n := len(runs); n > 0 && runs[n-1].hz == hz {
			runs[n-1].n++
		} else {
			runs = append(runs, struct{ hz, n int }{hz, 1})
		}
	}
	stage := 0
	for _, r := range runs {
		switch {
		case stage == 0 && r.hz == 400 && r.n >= 10 && r.n <= 13:
			stage++
		case stage == 1 && r.hz == 800 && r.n >= 10 && r.n <= 13:
			stage++
		case stage == 2 && r.hz == 0 && r.n >= 18:
			stage++
		case stage == 3 && (r.hz == 400 || r.hz == 800) && r.n >= 10:
			stage++
		}
	}
	if stage != 4 {
		t.Fatalf("expected 0.6 s of each tone, sustained silence, then tone again; 50 ms runs (Hz, count): %v", runs)
	}
}

// chdirForTest changes the process-wide working directory; use only in nonparallel tests.
func chdirForTest(t *testing.T, dir string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("change working directory to %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(wd); err != nil {
			t.Errorf("restore working directory to %q: %v", wd, err)
		}
	})
}

func TestConfigFileWritableOutputAliases(t *testing.T) {
	for _, tc := range []struct{ name, field string }{
		{"lexical", "audio.state_file"},
		{"checkpoint-symlink", "audio.state_file"},
		{"config-symlink", "audio.state_file"},
		{"aliased-parent", "audio.state_file"},
		{"hardlink", "audio.state_file"},
		{"default-checkpoint", "audio.state_file"},
		{"now-playing-alias", "video.now_playing_file"},
		{"new-checkpoint", ""},
		{"missing-parent", ""},
		{"dangling-config", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			chdirForTest(t, root)
			if err := os.Mkdir("real", 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("real", "private-config.yaml")
			loadPath, output := path, "private-checkpoint.json"
			link := func(old, new string) {
				t.Helper()
				if err := os.Symlink(old, new); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "lexical":
				output = path
			case "checkpoint-symlink", "now-playing-alias":
				link(path, output)
			case "config-symlink":
				loadPath, output = "private-config-link.yaml", path
				link(path, loadPath)
			case "aliased-parent":
				link("real", "alias")
				output = filepath.Join("alias", filepath.Base(path))
			case "default-checkpoint":
				path = "player_state.json"
				loadPath = "private-config-link.yaml"
				link(path, loadPath)
			case "missing-parent":
				output = "missing/state.json"
			case "dangling-config":
				loadPath = "private-config-link.yaml"
				link("missing.yaml", loadPath)
			}
			const syntheticSecret = "fixture-rtmp-secret"
			data := fmt.Sprintf("rtmp: {full_url: 'rtmp://127.0.0.1:1/live/%s'}\n", syntheticSecret)
			if tc.name != "default-checkpoint" && tc.field != "video.now_playing_file" {
				data += fmt.Sprintf("audio: {state_file: %q}\n", filepath.ToSlash(output))
			}
			if tc.field == "video.now_playing_file" {
				data += fmt.Sprintf("video: {show_now_playing: true, now_playing_file: %q}\n", output)
			}
			fixtureFile(t, path, []byte(data))
			if tc.name == "hardlink" {
				if err := os.Link(path, output); err != nil {
					t.Fatal(err)
				}
			}
			var diagnostics bytes.Buffer
			report := doctorReport{out: &diagnostics}
			if tc.name == "dangling-config" {
				if _, _, err := config.LoadFileWithSettings(loadPath); err == nil || report.configuration(loadPath) != nil || !report.failed {
					t.Fatal("startup or doctor accepted a missing configuration")
				}
				return
			}
			_, _, err := config.LoadFileWithSettings(loadPath)
			checked := report.configuration(loadPath)
			if tc.field == "" {
				if err != nil || checked == nil || report.failed {
					t.Fatalf("startup or doctor config check rejected an absent output: %v / %s", err, &diagnostics)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.field) || checked != nil || !report.failed || !strings.Contains(diagnostics.String(), tc.field) {
				t.Errorf("startup or doctor did not reject %s collision: %v / %s", tc.field, err, &diagnostics)
			}
			for _, fragment := range []string{root, "private-", syntheticSecret} {
				if strings.Contains(fmt.Sprint(err)+diagnostics.String(), fragment) {
					t.Error("configuration collision diagnostics disclosed fixture data")
				}
			}
		})
	}
}

func TestSampleConfigWithReadOnlyMediaAndWritableState(t *testing.T) {
	ffmpeg, _ := localMediaTools(t)
	sample, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	state, media := filepath.Join(root, "state"), filepath.Join(root, "read-only-media")
	music := filepath.Join(media, "music")
	if err := os.MkdirAll(music, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(media, "cover.ppm")
	solidArtwork(t, image, []byte{30, 70, 95})
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "0.3", filepath.Join(music, "fixture.wav"))
	path := filepath.Join(media, "config.yaml")
	// Substitute only operator-provisioned inputs, not either writable output.
	synthetic := strings.NewReplacer(
		"/home/dietpi/folder-radio/music", filepath.ToSlash(music),
		"/home/dietpi/folder-radio/cover.jpg", filepath.ToSlash(image),
		"<адрес-сервера-из-студии>", "127.0.0.1:1",
		"${RUTUBE_STREAM_KEY}", "fixture-rtmp-key",
	).Replace(string(sample))
	fixtureFile(t, path, []byte(synthetic))
	for _, dir := range []string{root, media, music} {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	chdirForTest(t, state)
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Audio.StateFile != filepath.Join(state, "player_state.json") || cfg.Video.NowPlayingFile != filepath.Join(state, "now_playing.txt") {
		t.Fatal("sample writable outputs must resolve under the state directory")
	}
	var out, stderr bytes.Buffer
	if code := doctorCommand(context.Background(), []string{"-config", path}, &out, &stderr); code != 0 {
		t.Fatalf("sample doctor exit=%d:\n%s%s", code, &out, &stderr)
	}
}

func TestDoctorSyntheticMediaAndExitCodes(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	root := t.TempDir()
	music := filepath.Join(root, "music")
	if err := os.MkdirAll(music, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, frequency string) string {
		path := filepath.Join(root, name)
		cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency="+frequency+":duration=0.1",
			"-ac", "1", "-ar", "44100", path)
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return path
	}
	mk("music.wav", "400")
	silence := mk("silence.wav", "100")
	if err := os.Rename(silence, filepath.Join(root, "silence.mp3")); err != nil {
		// ffmpeg output extension does not affect decoding, but rename is enough
		// here because the format is inferred from the stream, not the suffix.
	}
	image := filepath.Join(root, "cover.jpg")
	card := filepath.Join(root, "card.jpg")
	for _, path := range []string{image, card} {
		cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "color=c=red:s=160x90:d=1", "-frames:v", "1", path)
		if err := cmd.Run(); err != nil {
			t.Fatalf("cover: %v", err)
		}
	}
	cfg := fmt.Sprintf(`rtmp:
  url: "rtmp://upload.rutube.ru/live"
  key: "secret-key-1234"
audio:
  folder: %q
  state_file: %q
  fallback_file: %q
  extensions: [".wav"]
video:
  image: %q
  fallback_image: %q
  show_now_playing: false
`, music, filepath.Join(root, "state.json"), filepath.Join(root, "silence.mp3"), image, card)
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if got := doctorCommand(context.Background(), []string{"-config", cfgPath}, &out, &errOut); got != 0 {
		t.Fatalf("doctor exit=%d output=%s stderr=%s", got, out.String(), errOut.String())
	}
	for _, want := range []string{"PASS config.validate", "PASS ffmpeg.inputs", "PASS audio.folder"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in doctor output:\n%s", want, out.String())
		}
	}
	if got := doctorCommand(context.Background(), []string{"-config", filepath.Join(root, "missing.yaml")}, &out, &errOut); got != 1 {
		t.Fatalf("missing config exit=%d, want 1", got)
	}
	if strings.Contains(errOut.String(), "missing.yaml") {
		t.Fatalf("doctor leaked path in stderr: %s", errOut.String())
	}

	// An empty library is a warning, not a hard failure, unless --fail-on-warnings.
	emptyRoot := filepath.Join(root, "empty")
	if err := os.MkdirAll(filepath.Join(emptyRoot, "music"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(emptyRoot, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyImage := filepath.Join(emptyRoot, "cover.jpg")
	if err := os.WriteFile(emptyImage, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyCfg := fmt.Sprintf(`rtmp:
  url: "rtmp://upload.rutube.ru/live"
  key: "secret-key-1234"
audio:
  folder: %q
  state_file: %q
  fallback_file: %q
  extensions: [".wav"]
video:
  image: %q
  fallback_image: %q
  show_now_playing: false
`, filepath.Join(emptyRoot, "music"), filepath.Join(emptyRoot, "state.json"), filepath.Join(root, "silence.mp3"), image, card)
	emptyPath := filepath.Join(emptyRoot, "config.yaml")
	if err := os.WriteFile(emptyPath, []byte(emptyCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if got := doctorCommand(context.Background(), []string{"-config", emptyPath}, &out, &errOut); got != 0 {
		t.Fatalf("empty library exit=%d, want warning-only 0: %s", got, out.String())
	}
	if !strings.Contains(out.String(), "WARN audio.folder.sample") {
		t.Fatalf("expected empty-library warning:\n%s", out.String())
	}
	if got := doctorCommand(context.Background(), []string{"-config", emptyPath, "--fail-on-warnings"}, &out, &errOut); got != 1 {
		t.Fatalf("--fail-on-warnings exit=%d, want 1", got)
	}
}
