package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"folder-radio/internal/config"
)

func localMediaTools(t *testing.T) (string, string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	return ffmpeg, ffprobe
}

func fixtureFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func solidArtwork(t *testing.T, path string, rgb []byte) {
	t.Helper()
	fixtureFile(t, path, append([]byte("P6\n160 90\n255\n"), bytes.Repeat(rgb, 160*90)...))
}

func mediaConfig(t *testing.T) (config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Audio.Folder = filepath.Join(dir, "tones")
	cfg.Audio.StateFile = ""
	if err := os.Mkdir(cfg.Audio.Folder, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Video.Image = filepath.Join(dir, "primary.ppm")
	solidArtwork(t, cfg.Video.Image, []byte{20, 40, 130})
	cfg.Video.Width, cfg.Video.Height, cfg.Video.FPS = 160, 90, 10
	cfg.Video.NowPlayingFile = filepath.Join(dir, "np.txt")
	cfg.Video.NPMargin, cfg.Video.NPFontSize = 4, 18
	cfg.Stream.Preset, cfg.Stream.VideoBitrate = "ultrafast", "300k"
	cfg.HTTP.Listen = "127.0.0.1:0"
	return cfg, dir
}

func captureApp(t *testing.T, cfg *config.Config, out string) *App {
	t.Helper()
	a, err := newApp(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.outputURL = out
	return a
}

func runAppTest(t *testing.T, a *App) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() { defer close(done); runErr = a.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
			if runErr != nil {
				t.Error(runErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("app did not shut down")
		}
	}
	t.Cleanup(stop)
	return stop
}

func TestAppCheckpointRestartSeeksRealFFmpeg(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.Audio.Processing = config.Processing{NormalizeLUFS: -16, LimiterDBFS: -2, FadeDuration: config.Duration(50 * time.Millisecond)}
	cfg.Stream.AudioSampleRate = 48000
	cfg.Audio.StateFile = filepath.Join(dir, "state.json")
	cfg.Video.ShowNowPlaying = false
	if err := yaml.Unmarshal([]byte("enabled: true\nshow_progress_bar: true\n"), &cfg.Video.Template); err != nil {
		t.Fatal(err)
	}
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=400:duration=0.75",
		"-f", "lavfi", "-i", "sine=frequency=800:duration=14", "-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1", filepath.Join(cfg.Audio.Folder, "step.wav"))

	a := captureApp(t, &cfg, filepath.Join(dir, "before.flv"))
	stop := runAppTest(t, a)
	waitFor(t, a, "periodic checkpoint during real playback", func() bool {
		_, err := os.Stat(cfg.Audio.StateFile)
		return err == nil && a.Healthy() && a.Status().PositionSeconds > 1.5
	})
	periodic, err := os.ReadFile(cfg.Audio.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	// Let the final shutdown checkpoint advance beyond the periodic write.
	position := a.Status().PositionSeconds
	waitFor(t, a, "additional position before graceful shutdown", func() bool {
		return a.Status().PositionSeconds > position+0.3
	})
	position = a.Status().PositionSeconds
	stop()
	final, err := os.ReadFile(cfg.Audio.StateFile)
	if err != nil || bytes.Equal(periodic, final) {
		t.Fatalf("shutdown did not save new checkpoint: %v", err)
	}

	out := filepath.Join(dir, "after.flv")
	b := captureApp(t, &cfg, out)
	// Make the test capture readable before shutdown. The encoder normally
	// buffers this small local FLV; flushing packets changes only its I/O.
	encoder := filepath.Join(dir, "flush-encoder")
	if err := os.WriteFile(encoder, []byte(`#!/bin/bash
exec ffmpeg "${@:1:$#-1}" -flush_packets 1 "${@: -1}"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	b.runner.FFmpegPath = encoder
	// Keep the real duration probe, but withhold its result until the original
	// audio/health wait has succeeded. That wait alone cannot guarantee video.
	load := b.loadTrackArtwork
	releaseMetadata := make(chan struct{})
	b.loadTrackArtwork = func(ctx context.Context, f *os.File) trackArtwork {
		metadata := load(ctx, f)
		select {
		case <-releaseMetadata:
			return metadata
		case <-ctx.Done():
			return trackArtwork{}
		}
	}
	stop = runAppTest(t, b)
	waitFor(t, b, "restored position and advancing output", func() bool {
		return b.Healthy() && b.Status().CurrentTrack == "step.wav" && b.Status().PositionSeconds > position+0.5
	})
	close(releaseMetadata)
	waitForCheckpointBar(t, b, ffmpeg, out)
	resumed := b.Status().PositionSeconds
	stop()
	rate := runMedia(t, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=sample_rate", "-of", "csv=p=0", out)
	if got := strings.TrimSpace(string(rate)); got != "48000" {
		t.Fatalf("output sample rate with processing enabled = %q, want 48000", got)
	}
	pcm := capturePCM(t, ffmpeg, out)
	if len(pcm) < 6*2*pcmWindow {
		t.Fatalf("too little restarted audio: %d bytes", len(pcm))
	}
	if got := classifyTone(pcm[2*pcmWindow : 4*pcmWindow]); got != 800 {
		t.Fatalf("restart decoded %d Hz near beginning of FLV; want 800 Hz from after the file's 400 Hz intro", got)
	}
	firstBar := firstTemplateBar(decodeTemplateFrames(t, ffmpeg, out))
	if firstBar == 0 || firstBar < int(position/14.75*152)-10 || firstBar > int((position+1.5)/14.75*152)+5 {
		t.Fatalf("first visible progress bar is %dpx; expected resumed position %.3fs into 14.75s", firstBar, position)
	}
	t.Logf("periodic and final checkpoints differed; shutdown at ~%.3fs, restored session at %.3fs; decoded 800 Hz after seek and initial bar %dpx", position, resumed, firstBar)
}

func waitForCheckpointBar(t *testing.T, a *App, ffmpeg, out string) {
	t.Helper()
	var checkedFrames int64
	waitFor(t, a, "encoded progress bar in restarted FLV", func() bool {
		// Use the encoder's frame count only to pace decoding attempts. Neither
		// a published JPEG nor FFmpeg's output clock proves it sampled that JPEG.
		session := a.testSession()
		if session == nil {
			return false
		}
		frames := session.Progress().Frames()
		if frames <= checkedFrames {
			return false
		}
		checkedFrames = frames
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		video, _ := exec.CommandContext(ctx, ffmpeg, templateFrameArgs(out)...).Output()
		// A growing FLV can end mid-packet. Use only complete decoded frames
		// here; the finalized FLV is decoded again with strict error handling.
		return firstTemplateBar(splitTemplateFrames(video)) > 0
	})
}

func firstTemplateBar(frames [][]byte) int {
	for _, frame := range frames {
		if width := templateBarWidth(frame); width > 0 {
			return width
		}
	}
	return 0
}

func loopbackReceiver(t *testing.T, ffmpeg, out string) (string, func()) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "rtmp://" + l.Addr().String() + "/live/synthetic"
	_ = l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-listen", "1", "-timeout", "10", "-i", url, "-map", "0", "-c", "copy", "-f", "flv", out)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	// Don't probe by connecting: FFmpeg accepts one client only. App startup
	// renders/probes test assets before it publishes, giving the listener time.
	return url, func() {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("loopback receiver: %v: %s", err, &stderr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("loopback receiver did not finish after encoder closed")
		}
	}
}

func TestLoopbackRTMPArtworkAndFallbackAudioContinuity(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.Audio.Processing = config.Processing{LimiterDBFS: -2, FadeDuration: config.Duration(50 * time.Millisecond)}
	cfg.Video.FallbackImage = filepath.Join(dir, "alternate.ppm")
	cfg.Audio.FallbackFile = filepath.Join(dir, "fallback.wav")
	fixtureFile(t, cfg.Audio.FallbackFile, []byte("not a decodable audio file"))
	solidArtwork(t, cfg.Video.FallbackImage, []byte{20, 140, 30})
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=400:duration=25", filepath.Join(cfg.Audio.Folder, "primary.wav"))
	repaired := filepath.Join(dir, "repaired.wav")
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=1200:sample_rate=48000:duration=0.38", repaired)
	out := filepath.Join(dir, "received.flv")
	url, receiveDone := loopbackReceiver(t, ffmpeg, out)
	a := captureApp(t, &cfg, url)
	stop := superviseTest(t, a)
	waitFor(t, a, "primary media", func() bool {
		s := a.testSession()
		return s != nil && s.Progress().OutTime() > 1_100_000 && a.Status().StreamState == "streaming"
	})
	session := a.testSession()
	checkTitle := func(want string) {
		t.Helper()
		data, err := os.ReadFile(cfg.Video.NowPlayingFile)
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Fatalf("now playing: %q, want %q (%v)", data, want, err)
		}
	}
	advance := func(label, mode string, delta int64) {
		t.Helper()
		before := session.Progress().OutTime()
		waitFor(t, a, label, func() bool {
			return a.Status().StreamState == mode && session.Progress().OutTime() > before+delta
		})
		if a.testSession() != session || a.Status().FFmpegRestarts != 0 {
			t.Fatalf("encoder changed at %s", label)
		}
	}
	checkTitle("primary")
	offline := cfg.Video.Image + "-offline"
	if err := os.Rename(cfg.Video.Image, offline); err != nil {
		t.Fatal(err)
	}
	a.rescanOnce(context.Background())
	img, err := jpeg.Decode(bytes.NewReader(a.art.published))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(80, 45).RGBA()
	if g <= r || g <= b {
		t.Fatalf("expected published green fallback JPEG, got (%d,%d,%d); artwork error: %s", r, g, b, a.lastFallbackErr)
	}
	advance("alternate artwork with silence for broken audio", "fallback", 1_300_000)
	checkTitle("")

	fixtureFile(t, cfg.Video.FallbackImage, []byte("not a decodable image"))
	if err := os.Rename(repaired, cfg.Audio.FallbackFile); err != nil {
		t.Fatal(err)
	}
	a.rescanOnce(context.Background())
	advance("built-in card and looping repaired fallback audio", "fallback", 3_000_000)

	position := a.pl.State().PositionSeconds
	if position != 0 {
		t.Fatalf("fallback exposed track position: %.3f", position)
	}
	if err := os.Rename(offline, cfg.Video.Image); err != nil {
		t.Fatal(err)
	}
	a.rescanOnce(context.Background())
	advance("primary media recovery", "streaming", 1_400_000)
	checkTitle("primary")
	stop()
	receiveDone()

	// Verify the receiver got correctly timed audio/video, not just status.
	verifyPTS(t, ffprobe, out, "a:0", 0.08)
	verifyPTS(t, ffprobe, out, "v:0", 0.21)
	pcm := capturePCM(t, ffmpeg, out)
	wantAudio := []int{400, 0, 1200, 400}
	var audio []int
	for len(pcm) >= 2*pcmWindow {
		audio = append(audio, classifyTone(pcm[:2*pcmWindow]))
		pcm = pcm[2*pcmWindow:]
	}
	verifyRuns(t, "audio Hz per 50ms", audio, wantAudio, 8)
	frames := runMedia(t, ffmpeg, "-v", "error", "-i", out, "-map", "0:v:0", "-vf", "scale=8:4", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
	var video []int
	const frameBytes = 8 * 4 * 3
	for len(frames) >= frameBytes {
		var green, blue int
		for i := 0; i < frameBytes; i += 3 {
			r, g, b := int(frames[i]), int(frames[i+1]), int(frames[i+2])
			if g > r+50 && g > b+50 {
				green++
			}
			if b > r+50 && b > g+50 {
				blue++
			}
		}
		class := 0 // bars, not a solid artwork color
		if green >= 23 {
			class = 2
		} else if blue >= 20 {
			class = 1
		}
		video = append(video, class)
		frames = frames[frameBytes:]
	}
	verifyRuns(t, "video (1=primary, 2=alternate, 0=card)", video, []int{1, 2, 0, 1}, 4)
	t.Logf("one RTMP session (PID %d, no restarts), output clock %.3fs", session.PID(), float64(session.Progress().OutTime())/1e6)
}

const pcmWindow = 44100 / 20

func capturePCM(t *testing.T, ffmpeg, out string) []byte {
	t.Helper()
	return runMedia(t, ffmpeg, "-v", "error", "-i", out, "-map", "0:a:0", "-ac", "1", "-ar", "44100", "-f", "s16le", "pipe:1")
}

func classifyTone(pcm []byte) int {
	var prev, crossings, peak int
	for len(pcm) >= 2 {
		s := int(int16(binary.LittleEndian.Uint16(pcm)))
		pcm = pcm[2:]
		peak = max(peak, s, -s)
		if prev <= 0 && s > 0 {
			crossings++
		}
		prev = s
	}
	if peak < 40 {
		return 0
	}
	for _, hz := range []int{400, 800, 1200} {
		if crossings >= hz/20-2 && crossings <= hz/20+2 {
			return hz
		}
	}
	return -1
}

func verifyRuns(t *testing.T, label string, samples, want []int, minRun int) {
	t.Helper()
	stage := 0
	var runs []string
	for i := 0; i < len(samples); {
		j := i + 1
		for j < len(samples) && samples[j] == samples[i] {
			j++
		}
		runs = append(runs, fmt.Sprintf("%d×%d", samples[i], j-i))
		if stage < len(want) && samples[i] == want[stage] && j-i >= minRun {
			stage++
		}
		i = j
	}
	if stage != len(want) {
		t.Fatalf("%s: only %d/%d stages with at least %d samples: %v", label, stage, len(want), minRun, runs)
	}
	t.Logf("%s: %v", label, runs)
}

func verifyPTS(t *testing.T, ffprobe, file, stream string, maxGap float64) {
	t.Helper()
	pts := strings.Fields(string(runMedia(t, ffprobe, "-v", "error", "-select_streams", stream,
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", file)))
	if len(pts) < 20 {
		t.Fatalf("%s: too few packets (%d)", stream, len(pts))
	}
	prev, largest := -1.0, 0.0
	for _, field := range pts {
		v, err := strconv.ParseFloat(field, 64)
		if err != nil || (prev >= 0 && (v <= prev || v-prev > maxGap)) {
			t.Fatalf("%s: non-continuous PTS %.3f -> %.3f (%v)", stream, prev, v, err)
		}
		if prev >= 0 {
			largest = max(largest, v-prev)
		}
		prev = v
	}
	t.Logf("%s: %d monotonically timestamped packets, largest gap %.3fs", stream, len(pts), largest)
}
