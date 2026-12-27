package streamer

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"folder-radio/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	yaml := fmt.Sprintf(`
rtmp:
  url: "rtmp://example.test/live"
  key: "secret-key-1234"
audio:
  folder: %q
video:
  image: %q
  now_playing_file: %q
`, dir, filepath.Join(dir, "cover.png"), filepath.Join(dir, "now_playing.txt"))
	cfg, err := config.Load([]byte(yaml), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func indexOf(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}

func pairsContain(args []string, key, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == val {
			return true
		}
	}
	return false
}

func argAfter(args []string, key string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key {
			return args[i+1]
		}
	}
	return ""
}

func TestBuildNormalArgs(t *testing.T) {
	cfg := testConfig(t)
	in := BuildInput{
		Config:    cfg,
		Mode:      config.ModeNormal,
		FontFile:  "/tmp/font.ttf",
		OutputURL: cfg.OutputURL(),
	}
	args := BuildArgs(in)

	if args[len(args)-1] != cfg.OutputURL() {
		t.Errorf("last arg = %q, want output URL", args[len(args)-1])
	}
	checks := [][2]string{
		{"-loop", "1"},
		{"-framerate", "30"},
		{"-i", cfg.Video.Image},
		{"-f", "s16le"},
		{"-ar", "44100"},
		{"-ac", "2"},
		{"-i", "pipe:0"},
		{"-c:v", "libx264"},
		{"-preset", "veryfast"},
		{"-tune", "stillimage"},
		{"-profile:v", "high"},
		{"-pix_fmt", "yuv420p"},
		{"-b:v", "4000k"},
		{"-minrate", "4000k"},
		{"-maxrate", "4000k"},
		{"-bufsize", "8000k"},
		{"-g", "30"},
		{"-keyint_min", "30"},
		{"-sc_threshold", "0"},
		{"-c:a", "aac"},
		{"-profile:a", "aac_low"},
		{"-b:a", "128k"},
		{"-f", "flv"},
		{"-flvflags", "no_duration_filesize"},
	}
	for _, c := range checks {
		if !pairsContain(args, c[0], c[1]) {
			t.Errorf("args missing %s %s:\n%s", c[0], c[1], strings.Join(args, " "))
		}
	}
	// The PCM pipe input must not be probed: without probesize/analyzeduration
	// limits FFmpeg reads seconds of audio before opening the RTMP output.
	probeIdx, inIdx := indexOf(args, "-probesize"), indexOf(args, "pipe:0")
	if probeIdx < 0 || inIdx < 0 || probeIdx > inIdx {
		t.Errorf("-probesize not placed before pipe:0 input (probe=%d in=%d)", probeIdx, inIdx)
	}
	if !pairsContain(args, "-probesize", "32") || !pairsContain(args, "-analyzeduration", "0") {
		t.Errorf("missing probesize/analyzeduration limits for the PCM input:\n%s", strings.Join(args, " "))
	}
	if indexOf(args, "-re") >= 0 {
		t.Errorf("normal mode must not use -re: the service paces writes itself")
	}
	vf := argAfter(args, "-vf")
	if !strings.Contains(vf, "scale=1280:720:force_original_aspect_ratio=decrease:out_range=tv") {
		t.Errorf("vf = %s", vf)
	}
	if !strings.Contains(vf, "drawtext=fontfile=/tmp/font.ttf") {
		t.Errorf("vf missing drawtext: %s", vf)
	}
	if !strings.Contains(vf, "textfile="+cfg.Video.NowPlayingFile) {
		t.Errorf("vf missing textfile: %s", vf)
	}
	if !strings.Contains(vf, "reload=1") || !strings.Contains(vf, "boxcolor=black@0.4") {
		t.Errorf("vf missing reload/box: %s", vf)
	}
	if !strings.Contains(vf, "x=40:y=h-th-40") {
		t.Errorf("vf position wrong: %s", vf)
	}
}

func TestBuildNormalArgsGOPAndBitrates(t *testing.T) {
	cfg := testConfig(t)
	cfg.Video.FPS = 25
	cfg.Stream.KeyframeInterval = 2
	cfg.Stream.VideoBitrate = "6M"
	cfg.Video.NPPosition = "top-right"
	args := BuildArgs(BuildInput{Config: cfg, Mode: config.ModeNormal, FontFile: "/f.ttf", OutputURL: "rtmp://x/y"})
	if !pairsContain(args, "-g", "50") || !pairsContain(args, "-keyint_min", "50") {
		t.Errorf("GOP not computed from fps*interval: %v", args)
	}
	if !pairsContain(args, "-bufsize", "12M") {
		t.Errorf("bufsize not doubled: %v", args)
	}
	if vf := argAfter(args, "-vf"); !strings.Contains(vf, "x=w-tw-40:y=40") {
		t.Errorf("top-right position missing: %s", vf)
	}
}

func TestBuildNormalArgsNoDrawtext(t *testing.T) {
	cfg := testConfig(t)
	cfg.Video.ShowNowPlaying = false
	args := BuildArgs(BuildInput{Config: cfg, Mode: config.ModeNormal, FontFile: "/f.ttf", OutputURL: "rtmp://x/y"})
	vf := argAfter(args, "-vf")
	if strings.Contains(vf, "drawtext") {
		t.Errorf("drawtext present when show_now_playing=false: %s", vf)
	}
}

func TestBuildFallbackArgs(t *testing.T) {
	cfg := testConfig(t)
	args := BuildArgs(BuildInput{Config: cfg, Mode: config.ModeFallback, FontFile: "/tmp/font.ttf", OutputURL: cfg.OutputURL()})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "pipe:0") {
		t.Errorf("fallback must not read stdin: %s", joined)
	}
	if !strings.Contains(joined, "smptehdbars=size=1280x720:rate=30") {
		t.Errorf("missing smptehdbars input: %s", joined)
	}
	if !strings.Contains(joined, "sine=frequency=1000:sample_rate=44100") {
		t.Errorf("missing sine input: %s", joined)
	}
	if !pairsContain(args, "-af", "volume=-12dB") {
		t.Errorf("missing volume filter: %s", joined)
	}
	vf := argAfter(args, "-vf")
	for _, want := range []string{"scroll=horizontal=0.06", "text=NO SIGNAL", "text=folder-radio", "fontfile=/tmp/font.ttf", "box=1"} {
		if !strings.Contains(vf, want) {
			t.Errorf("fallback vf missing %q: %s", want, vf)
		}
	}
	if strings.Contains(vf, "textfile=") {
		t.Errorf("fallback vf must not use now-playing textfile: %s", vf)
	}
	checks := [][2]string{
		{"-c:v", "libx264"},
		{"-preset", "veryfast"},
		{"-profile:v", "high"},
		{"-pix_fmt", "yuv420p"},
		{"-b:v", "4000k"},
		{"-g", "30"},
		{"-keyint_min", "30"},
		{"-sc_threshold", "0"},
		{"-c:a", "aac"},
		{"-profile:a", "aac_low"},
		{"-b:a", "128k"},
		{"-f", "flv"},
		{"-flvflags", "no_duration_filesize"},
	}
	for _, c := range checks {
		if !pairsContain(args, c[0], c[1]) {
			t.Errorf("fallback args missing %s %s", c[0], c[1])
		}
	}
	if args[len(args)-1] != cfg.OutputURL() {
		t.Errorf("last arg = %q", args[len(args)-1])
	}
	if indexOf(args, "-tune") >= 0 {
		t.Errorf("fallback should not use stillimage tune")
	}
}

func TestWithProgressPlacement(t *testing.T) {
	args := []string{"-a", "b", "rtmp://out"}
	got := withProgress(args)
	want := []string{"-a", "b", "-progress", "pipe:3", "-nostats", "rtmp://out"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("withProgress = %v, want %v", got, want)
	}
}

func TestDoubleBitrate(t *testing.T) {
	cases := map[string]string{
		"4000k": "8000k",
		"6M":    "12M",
		"2500":  "5000",
		"abc":   "abc",
		"":      "",
	}
	for in, want := range cases {
		if got := doubleBitrate(in); got != want {
			t.Errorf("doubleBitrate(%q) = %q, want %q", in, got, want)
		}
	}
}
