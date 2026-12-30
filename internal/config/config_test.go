package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func minimalYAML(extra string) string {
	return `
rtmp:
  url: "rtmp://upload.rutube.ru/live"
  key: "secret-key-1234"
` + extra
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load([]byte(minimalYAML("")), nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Audio.JingleEveryNTracks != 3 {
		t.Errorf("JingleEveryNTracks = %d, want 3", cfg.Audio.JingleEveryNTracks)
	}
	if cfg.Audio.RescanInterval.Duration() != 60*time.Second {
		t.Errorf("RescanInterval = %v, want 60s", cfg.Audio.RescanInterval.Duration())
	}
	if cfg.Video.Width != 1280 || cfg.Video.Height != 720 || cfg.Video.FPS != 30 {
		t.Errorf("video defaults wrong: %+v", cfg.Video)
	}
	if cfg.Video.NPFormat != "{artist} — {title}" {
		t.Errorf("NPFormat = %q", cfg.Video.NPFormat)
	}
	if cfg.Stream.Preset != "veryfast" || cfg.Stream.VideoBitrate != "4000k" || cfg.Stream.AudioBitrate != "128k" {
		t.Errorf("stream defaults wrong: %+v", cfg.Stream)
	}
	if cfg.HTTP.Listen != "127.0.0.1:8080" || cfg.HTTP.AdminEnabled {
		t.Errorf("Listen = %q", cfg.HTTP.Listen)
	}
	if len(cfg.Audio.Extensions) != 5 {
		t.Errorf("extensions = %v", cfg.Audio.Extensions)
	}
	if cfg.OutputURL() != "rtmp://upload.rutube.ru/live/secret-key-1234" {
		t.Errorf("OutputURL = %q", cfg.OutputURL())
	}
}

func TestLoadEnvExpansion(t *testing.T) {
	yaml := minimalYAML(`
audio:
  folder: "${MUSIC_DIR}"
  jingle: ""
video:
  image: "/tmp/${IMG_NAME}/cover.png"
`)
	cfg, err := Load([]byte(yaml), lookupFrom(map[string]string{
		"RUTUBE_STREAM_KEY": "nope", // not referenced here
		"MUSIC_DIR":         "/music",
		"IMG_NAME":          "pics",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Audio.Folder != "/music" {
		t.Errorf("Folder = %q", cfg.Audio.Folder)
	}
	if cfg.Video.Image != "/tmp/pics/cover.png" {
		t.Errorf("Image = %q", cfg.Video.Image)
	}
}

func TestLoadEnvExpansionKey(t *testing.T) {
	yaml := `
rtmp:
  url: "rtmp://upload.rutube.ru/live"
  key: "${RUTUBE_STREAM_KEY}"
`
	cfg, err := Load([]byte(yaml), lookupFrom(map[string]string{"RUTUBE_STREAM_KEY": "abcd/efgh:ij"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RTMP.Key != "abcd/efgh:ij" {
		t.Errorf("Key = %q", cfg.RTMP.Key)
	}
}

func TestLoadEnvExpansionMissingVar(t *testing.T) {
	yaml := `
rtmp:
  url: "rtmp://upload.rutube.ru/live"
  key: "${RUTUBE_STREAM_KEY}"
`
	_, err := Load([]byte(yaml), lookupFrom(map[string]string{}))
	if err == nil || !strings.Contains(err.Error(), "RUTUBE_STREAM_KEY") {
		t.Fatalf("expected error mentioning RUTUBE_STREAM_KEY, got %v", err)
	}
}

func TestLoadEnvOverrides(t *testing.T) {
	env := map[string]string{
		"RADIO_RTMP_KEY":                    "override-key",
		"RADIO_AUDIO_FOLDER":                "/srv/music",
		"RADIO_AUDIO_JINGLE_EVERY_N_TRACKS": "7",
		"RADIO_AUDIO_RECURSIVE":             "true",
		"RADIO_AUDIO_SHUFFLE":               "1",
		"RADIO_AUDIO_RESCAN_INTERVAL":       "2m",
		"RADIO_VIDEO_WIDTH":                 "1920",
		"RADIO_VIDEO_HEIGHT":                "1080",
		"RADIO_VIDEO_FPS":                   "25",
		"RADIO_VIDEO_SHOW_NOW_PLAYING":      "false",
		"RADIO_STREAM_PRESET":               "ultrafast",
		"RADIO_STREAM_KEYFRAME_INTERVAL":    "2",
		"RADIO_STREAM_RECONNECT_DELAY":      "15s",
		"RADIO_KUMA_ENABLED":                "true",
		"RADIO_KUMA_PUSH_URL":               "https://kuma.example/api/push/token",
		"RADIO_HTTP_LISTEN":                 "127.0.0.1:9000",
		"RADIO_LOG_LEVEL":                   "DEBUG",
		"RADIO_AUDIO_EXTENSIONS":            "mp3, .FLAC ,ogg",
	}
	cfg, err := Load([]byte(minimalYAML("")), lookupFrom(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RTMP.Key != "override-key" {
		t.Errorf("Key = %q", cfg.RTMP.Key)
	}
	if cfg.Audio.Folder != "/srv/music" || cfg.Audio.JingleEveryNTracks != 7 || !cfg.Audio.Recursive || !cfg.Audio.Shuffle {
		t.Errorf("audio overrides wrong: %+v", cfg.Audio)
	}
	if cfg.Audio.RescanInterval.Duration() != 2*time.Minute {
		t.Errorf("RescanInterval = %v", cfg.Audio.RescanInterval.Duration())
	}
	if cfg.Video.Width != 1920 || cfg.Video.Height != 1080 || cfg.Video.FPS != 25 || cfg.Video.ShowNowPlaying {
		t.Errorf("video overrides wrong: %+v", cfg.Video)
	}
	if cfg.Stream.Preset != "ultrafast" || cfg.Stream.KeyframeInterval != 2 || cfg.Stream.ReconnectDelay.Duration() != 15*time.Second {
		t.Errorf("stream overrides wrong: %+v", cfg.Stream)
	}
	if !cfg.UptimeKuma.Enabled || cfg.UptimeKuma.PushURL != "https://kuma.example/api/push/token" {
		t.Errorf("kuma overrides wrong: %+v", cfg.UptimeKuma)
	}
	if cfg.HTTP.Listen != "127.0.0.1:9000" {
		t.Errorf("Listen = %q", cfg.HTTP.Listen)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("Log.Level = %q", cfg.Log.Level)
	}
	wantExt := []string{".mp3", ".flac", ".ogg"}
	if strings.Join(cfg.Audio.Extensions, ",") != strings.Join(wantExt, ",") {
		t.Errorf("extensions = %v, want %v", cfg.Audio.Extensions, wantExt)
	}
	if cfg.GOP() != 50 {
		t.Errorf("GOP = %d, want 50", cfg.GOP())
	}
}

func TestLoadEnvOverrideInvalid(t *testing.T) {
	_, err := Load([]byte(minimalYAML("")), lookupFrom(map[string]string{"RADIO_VIDEO_WIDTH": "abc"}))
	if err == nil || !strings.Contains(err.Error(), "RADIO_VIDEO_WIDTH") {
		t.Fatalf("expected error about RADIO_VIDEO_WIDTH, got %v", err)
	}
}

func TestFullURLVariant(t *testing.T) {
	yaml := `
rtmp:
  full_url: "rtmp://rtmp.example/live/abc/def/ghi"
`
	cfg, err := Load([]byte(yaml), lookupFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OutputURL() != "rtmp://rtmp.example/live/abc/def/ghi" {
		t.Errorf("OutputURL = %q", cfg.OutputURL())
	}
}

func TestRTMPValidation(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{"nothing", "{}"},
		{"url only", "rtmp:\n  url: rtmp://h/live\n"},
		{"key only", "rtmp:\n  key: abc\n"},
		{"bad full url", "rtmp:\n  full_url: not-a-url\n"},
	}
	for _, tc := range cases {
		if _, err := Load([]byte(tc.yaml), lookupFrom(nil)); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}

func TestFontPathValidation(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.ttf")
	_, err := Load([]byte(minimalYAML("video:\n  font_path: "+missing+"\n")), lookupFrom(nil))
	if err == nil || !strings.Contains(err.Error(), "font_path") {
		t.Fatalf("expected font_path error, got %v", err)
	}
	good := filepath.Join(dir, "font.ttf")
	if err := os.WriteFile(good, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load([]byte(minimalYAML("video:\n  font_path: "+good+"\n")), lookupFrom(nil))
	if err != nil {
		t.Fatalf("Load with existing font: %v", err)
	}
	if cfg.Video.FontPath != good {
		t.Errorf("FontPath = %q", cfg.Video.FontPath)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"odd width", "video:\n  width: 1281\n", "even"},
		{"bad fps", "video:\n  fps: 0\n", "fps"},
		{"bad position", "video:\n  np_position: middle\n", "np_position"},
		{"bad preset", "stream:\n  preset: ultra\n", "preset"},
		{"negative jingle", "audio:\n  jingle_every_n_tracks: -1\n", "jingle_every_n_tracks"},
		{"zero rescan", "audio:\n  rescan_interval: 0s\n", "rescan_interval"},
		{"kuma no url", "uptime_kuma:\n  enabled: true\n", "push_url"},
		{"bad log", "log:\n  level: verbose\n", "log.level"},
		{"empty now playing file", "video:\n  now_playing_file: \"\"\n", "now_playing_file"},
	}
	for _, tc := range cases {
		_, err := Load([]byte(minimalYAML(tc.extra)), lookupFrom(nil))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestNowPlayingFileParentMissing(t *testing.T) {
	yaml := minimalYAML("video:\n  now_playing_file: /nonexistent-dir-xyz/np.txt\n")
	if _, err := Load([]byte(yaml), lookupFrom(nil)); err == nil {
		t.Fatal("expected error for missing parent dir")
	}
}

func TestShowNowPlayingFalseAllowsEmptyFile(t *testing.T) {
	yaml := minimalYAML("video:\n  show_now_playing: false\n  now_playing_file: \"\"\n")
	if _, err := Load([]byte(yaml), lookupFrom(nil)); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

func TestDurationNumberSeconds(t *testing.T) {
	yaml := minimalYAML("audio:\n  rescan_interval: 30\nstream:\n  reconnect_delay: 2.5\n")
	cfg, err := Load([]byte(yaml), lookupFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Audio.RescanInterval.Duration() != 30*time.Second {
		t.Errorf("RescanInterval = %v", cfg.Audio.RescanInterval.Duration())
	}
	if cfg.Stream.ReconnectDelay.Duration() != 2500*time.Millisecond {
		t.Errorf("ReconnectDelay = %v", cfg.Stream.ReconnectDelay.Duration())
	}
}

func TestFallbackAlertDelayConfig(t *testing.T) {
	for _, tc := range []struct {
		body, override string
		want           time.Duration
	}{
		{"uptime_kuma:\n  enabled: true\n  push_url: http://127.0.0.1/api/push/fixture\n", "", 0},
		{"uptime_kuma:\n  fallback_alert_delay: 30s\n", "", 30 * time.Second},
		{"uptime_kuma:\n  fallback_alert_delay: 30s\n", "0s", 0},
		{"", "2m", 2 * time.Minute},
	} {
		env := map[string]string{}
		if tc.override != "" {
			env["RADIO_KUMA_FALLBACK_ALERT_DELAY"] = tc.override
		}
		cfg, err := Load([]byte(minimalYAML(tc.body)), lookupFrom(env))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.UptimeKuma.FallbackAlertDelay.Duration(); got != tc.want {
			t.Errorf("fallback alert delay = %s, want %s", got, tc.want)
		}
	}
	_, err := Load([]byte(minimalYAML("uptime_kuma:\n  fallback_alert_delay: -1s\n")), lookupFrom(nil))
	if err == nil {
		t.Fatal("negative fallback alert delay accepted")
	}
}

func TestRedactURLKey(t *testing.T) {
	cfg, err := Load([]byte(minimalYAML("")), lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	line := `rtmp://upload.rutube.ru/live/secret-key-1234: Input/output error (key=secret-key-1234)`
	got := cfg.Redact(line)
	if strings.Contains(got, "secret-key-1234") {
		t.Errorf("secret leaked: %q", got)
	}
	if !strings.Contains(got, "[redacted]") {
		t.Errorf("expected masked key in %q", got)
	}
}

func TestRedactFullURL(t *testing.T) {
	cfg := Default()
	cfg.RTMP.FullURL = "rtmp://fixture-user:fixture-pass@127.0.0.1/live/fixture%2Fkey?token=fixture-query"
	cfg.UptimeKuma.PushURL = "http://127.0.0.1/api/push/fixture-kuma"
	line := cfg.RTMP.FullURL + " Broken pipe: fixture-user fixture-pass fixture/key fixture%2Fkey fixture-query fixture-kuma"
	got := cfg.Redact(line)
	if strings.Contains(got, "fixture") || !strings.Contains(got, "Broken pipe") {
		t.Errorf("unexpected redaction of synthetic credentials: %q", got)
	}
}

func TestPersistenceAndFallbackConfig(t *testing.T) {
	cfg, err := Load([]byte(minimalYAML("")), lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.Audio.StateFile) || filepath.Base(cfg.Audio.StateFile) != "player_state.json" || cfg.Audio.FallbackFile != "" || cfg.Video.FallbackImage != "" {
		t.Fatalf("unexpected persistence/fallback defaults: %+v %+v", cfg.Audio, cfg.Video)
	}
	cfg, err = Load([]byte(minimalYAML("audio:\n  state_file: 'custom.json'\n  fallback_file: 'tone.wav'\nvideo:\n  fallback_image: 'bars.jpg'\n")), lookupFrom(map[string]string{
		"RADIO_AUDIO_STATE_FILE": "", "RADIO_AUDIO_FALLBACK_FILE": "override.wav", "RADIO_VIDEO_FALLBACK_IMAGE": "override.jpg",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Audio.StateFile != "" || !filepath.IsAbs(cfg.Audio.FallbackFile) || filepath.Base(cfg.Audio.FallbackFile) != "override.wav" || !filepath.IsAbs(cfg.Video.FallbackImage) || filepath.Base(cfg.Video.FallbackImage) != "override.jpg" {
		t.Fatalf("unexpected persistence/fallback overrides: %+v %+v", cfg.Audio, cfg.Video)
	}
	_, err = Load([]byte(minimalYAML("audio:\n  state_file: 'same.wav'\n  fallback_file: 'same.wav'\n")), lookupFrom(nil))
	if err == nil || !strings.Contains(err.Error(), "audio.state_file") {
		t.Fatalf("expected colliding state path to be rejected, got %v", err)
	}
}

func TestPathsConvertedToAbsolute(t *testing.T) {
	dir := t.TempDir()
	np := filepath.Join(dir, "np.txt")
	yaml := minimalYAML("audio:\n  folder: relative/music\nvideo:\n  image: cover.png\n  now_playing_file: " + np + "\n")
	cfg, err := Load([]byte(yaml), lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.Audio.Folder) || !strings.HasSuffix(cfg.Audio.Folder, filepath.Join("relative", "music")) {
		t.Errorf("Folder = %q", cfg.Audio.Folder)
	}
	if !filepath.IsAbs(cfg.Video.Image) {
		t.Errorf("Image = %q", cfg.Video.Image)
	}
}
