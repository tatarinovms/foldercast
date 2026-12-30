package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"folder-radio/internal/config"
)

func TestLoopbackRTMPScheduleAndHourlyJingleContinuity(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	night := filepath.Join(dir, "night")
	if err := os.Mkdir(night, 0o700); err != nil {
		t.Fatal(err)
	}
	hourly := filepath.Join(dir, "hour.wav")
	for _, tone := range []struct{ path, source string }{
		{filepath.Join(cfg.Audio.Folder, "day.wav"), "sine=frequency=400:duration=2.8"},
		{filepath.Join(night, "night.wav"), "sine=frequency=800:duration=2.8"},
		{hourly, "sine=frequency=1200:duration=0.65"},
	} {
		runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", tone.source, tone.path)
	}
	out := filepath.Join(dir, "schedule.flv")
	url, receiveDone := loopbackReceiver(t, ffmpeg, out)
	loaded, err := config.Load([]byte(fmt.Sprintf(`rtmp: {full_url: %q}
audio:
  folder: %q
  state_file: ''
  folders: {night: {path: %q}}
  timezone: UTC
  hourly_jingles: [%q]
  schedule:
    - {days: [fri], start: '22:00', end: '02:00', priority: 10, folders: [night], rotation: random}
    - {days: [fri, sat], start: '00:00', end: '24:00', folders: [legacy], rotation: sequential}
`, url, cfg.Audio.Folder, night, hourly)), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	cfg.RTMP, cfg.Audio = loaded.RTMP, loaded.Audio
	var clock atomic.Int64
	clock.Store(time.Date(2025, 1, 3, 21, 59, 0, 0, time.UTC).Unix())
	a, err := newAppWithClock(context.Background(), &cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time {
		return time.Unix(clock.Load(), 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	stop := superviseTest(t, a)
	waitFor(t, a, "day track on RTMP", func() bool {
		s := a.testSession()
		return s != nil && s.Progress().OutTime() > 900_000 && a.Status().CurrentTrack == "day.wav"
	})
	session := a.testSession()
	before := session.Progress().OutTime()
	clock.Add(60)
	waitFor(t, a, "scheduled night track on the same connection", func() bool {
		return a.Status().CurrentTrack == filepath.Join("night", "night.wav") && session.Progress().OutTime() > before+1_500_000
	})
	if a.testSession() != session || a.Status().FFmpegRestarts != 0 {
		t.Fatal("schedule boundary restarted the encoder")
	}
	// Cross the end of the overnight schedule while the night track plays.
	// Elapsed hours coalesce to one jingle at the boundary, not a burst.
	before = session.Progress().OutTime()
	clock.Add(4 * 3600)
	waitFor(t, a, "return to daytime with advancing RTMP", func() bool {
		st := a.Status()
		return st.CurrentTrack == "day.wav" && st.PositionSeconds > 1 && session.Progress().OutTime() > before+1_500_000
	})
	if a.testSession() != session || a.Status().FFmpegRestarts != 0 {
		t.Fatal("overnight schedule end restarted the encoder")
	}
	stop()
	receiveDone()

	verifyPTS(t, ffprobe, out, "a:0", 0.08)
	verifyPTS(t, ffprobe, out, "v:0", 0.21)
	pcm := capturePCM(t, ffmpeg, out)
	var audio []int
	for len(pcm) >= 2*pcmWindow {
		audio = append(audio, classifyTone(pcm[:2*pcmWindow]))
		pcm = pcm[2*pcmWindow:]
	}
	verifyRuns(t, "scheduled audio Hz per 50ms", audio, []int{400, 1200, 800, 1200, 400}, 6)
	t.Logf("one RTMP session (PID %d, no restarts), output clock %.3fs", session.PID(), float64(session.Progress().OutTime())/1e6)
}
