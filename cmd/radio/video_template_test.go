package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func templatePNG(t *testing.T, path string, c color.NRGBA, halfAlpha bool) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			if !halfAlpha || x < 12 {
				img.SetNRGBA(x, y, c)
			}
		}
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLoopbackRTMPVideoTemplate(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.Video.NowPlayingFile = filepath.Join(dir, "public 'np': [1],%.txt")
	solidArtwork(t, cfg.Video.Image, []byte{160, 140, 20})
	v := &cfg.Video.Template
	v.Enabled, v.ShowArtist, v.ShowTitle, v.ShowProgress = true, true, true, true
	v.Background = filepath.Join(dir, "base 'bg': [1],%.ppm")
	v.Logo = filepath.Join(dir, "logo 'test': [2],%.png")
	v.Cover = filepath.Join(dir, "cover.png")
	solidArtwork(t, v.Background, []byte{20, 35, 155})
	templatePNG(t, v.Logo, color.NRGBA{R: 220, G: 35, B: 30, A: 255}, true)
	templatePNG(t, v.Cover, color.NRGBA{R: 20, G: 170, B: 35, A: 255}, false)
	const artist = "A: [%{1}]"
	const title = "T, 100% 'Q'"
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=400:duration=20",
		"-metadata", "artist="+artist, "-metadata", "title="+title, filepath.Join(cfg.Audio.Folder, "tagged.mp3"))
	out := filepath.Join(dir, "template.flv")
	url, receiveDone := loopbackReceiver(t, ffmpeg, out)
	a := captureApp(t, &cfg, url)
	stop := runAppTest(t, a)
	waitFor(t, a, "template fields and progress", func() bool {
		b, _ := os.ReadFile(a.templateText.Progress)
		return a.Healthy() && string(b) == "00:02"
	})
	for path, want := range map[string]string{a.templateText.Artist: artist, a.templateText.Title: title, cfg.Video.NowPlayingFile: artist + " — " + title} {
		b, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(b)) != want {
			t.Fatalf("%s: text %q, want %q (%v)", path, b, want, err)
		}
	}
	s := a.testSession()
	if err := os.Remove(v.Logo); err != nil {
		t.Fatal(err)
	}
	a.rescanOnce(context.Background())
	before := s.Progress().OutTime()
	waitFor(t, a, "video without optional logo", func() bool { return s.Progress().OutTime() > before+1600000 })
	if a.testSession() != s || a.Status().FFmpegRestarts != 0 {
		t.Fatal("template rescan restarted the RTMP encoder")
	}
	stop()
	receiveDone()
	verifyPTS(t, ffprobe, out, "v:0", 0.21)
	video := runMedia(t, ffmpeg, "-v", "error", "-i", out, "-map", "0:v:0", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
	const w, h = 160, 90
	const frameBytes = w * h * 3
	var withLogo, withoutLogo, textFrames int
	for len(video) >= frameBytes {
		pixel := func(x, y int) (r, g, b int) {
			i := (y*w + x) * 3
			return int(video[i]), int(video[i+1]), int(video[i+2])
		}
		ar, ag, ab := pixel(152, 12) // transparent half of the logo
		cr, cg, cb := pixel(25, 45)
		if ab > ar+60 && ab > ag+60 && cg > cr+60 && cg > cb+60 {
			r, g, b := pixel(141, 12) // near the left half, away from luma edges
			if r > g+60 && r > b+60 {
				withLogo++
			}
			if b > r+60 && b > g+60 {
				withoutLogo++
			}
			bright := func(x0, y0, x1, y1 int) int {
				n := 0
				for y := y0; y < y1; y++ {
					for x := x0; x < x1; x++ {
						r, g, b := pixel(x, y)
						if r > 170 && g > 170 && b > 170 {
							n++
						}
					}
				}
				return n
			}
			if bright(4, 64, 80, 74) > 5 && bright(4, 77, 80, 88) > 5 && bright(60, 4, 100, 14) > 5 {
				textFrames++
			}
		}
		video = video[frameBytes:]
	}
	if withLogo < 4 || withoutLogo < 4 || textFrames < 4 {
		t.Fatalf("decoded template: with logo %d, without %d, with all text layers %d", withLogo, withoutLogo, textFrames)
	}
	t.Logf("decoded %d frames with the logo, %d after removal and %d with all text layers; one RTMP session", withLogo, withoutLogo, textFrames)
}

func TestLoopbackRTMPTrackCoverAndProgress(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.Video.ShowNowPlaying = false
	v := &cfg.Video.Template
	if err := yaml.Unmarshal([]byte("enabled: true\ntrack_cover: true\nshow_progress_bar: true\n"), v); err != nil {
		t.Fatal(err)
	}
	v.Cover = filepath.Join(dir, "static.png")
	embedded := filepath.Join(dir, "embedded.png")
	templatePNG(t, v.Cover, color.NRGBA{G: 200, A: 255}, false)
	templatePNG(t, embedded, color.NRGBA{R: 220, A: 255}, false)
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=400:duration=12",
		"-i", embedded, "-map", "0:a", "-map", "1:v", "-c:v", "copy", "-disposition:v", "attached_pic", filepath.Join(cfg.Audio.Folder, "a.mp3"))
	broken := filepath.Join(cfg.Audio.Folder, "b.mp3")
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=800:duration=12",
		"-i", embedded, "-map", "0:a", "-map", "1:v", "-c:v", "copy", "-disposition:v", "attached_pic", broken)
	// Damage the picture data without removing the APIC tag or touching audio.
	pngData, err := os.ReadFile(embedded)
	if err != nil {
		t.Fatal(err)
	}
	mp3Data, err := os.ReadFile(broken)
	if err != nil {
		t.Fatal(err)
	}
	start, idat := bytes.Index(mp3Data, pngData), bytes.Index(pngData, []byte("IDAT"))
	if start < 0 || idat < 0 {
		t.Fatal("could not find embedded PNG data in synthetic MP3")
	}
	mp3Data[start+idat+4] ^= 0xff
	fixtureFile(t, broken, mp3Data)
	out := filepath.Join(dir, "dynamic.flv")
	url, receiveDone := loopbackReceiver(t, ffmpeg, out)
	a := captureApp(t, &cfg, url)
	stop := runAppTest(t, a)
	waitFor(t, a, "tagged track", func() bool {
		return a.Healthy() && a.Status().CurrentTrack == "a.mp3" && a.Status().PositionSeconds > 3
	})
	s := a.testSession()
	if !a.pl.Skip() {
		t.Fatal("could not skip tagged track")
	}
	waitFor(t, a, "static fallback for damaged cover after skip", func() bool {
		return a.Status().CurrentTrack == "b.mp3" && a.Status().PositionSeconds > 1.5
	})
	if err := os.Remove(v.Cover); err != nil {
		t.Fatal(err)
	}
	a.rescanOnce(context.Background())
	before := s.Progress().OutTime()
	waitFor(t, a, "continued output with no cover", func() bool { return s.Progress().OutTime() > before+1200000 })
	if a.testSession() != s || a.Status().FFmpegRestarts != 0 {
		t.Fatal("track artwork update restarted the encoder")
	}
	stop()
	receiveDone()
	verifyPTS(t, ffprobe, out, "v:0", 0.21)
	verifyPTS(t, ffprobe, out, "a:0", 0.08)
	var tones []int
	for pcm := capturePCM(t, ffmpeg, out); len(pcm) >= 2*pcmWindow; pcm = pcm[2*pcmWindow:] {
		tones = append(tones, classifyTone(pcm[:2*pcmWindow]))
	}
	verifyRuns(t, "tones with valid and damaged artwork", tones, []int{400, 800}, 8)
	frames := decodeTemplateFrames(t, ffmpeg, out)
	var colors []int
	var redMin, redMax, firstGreen = 160, 0, -1
	seenRed := false
	for _, frame := range frames {
		r, g, b := templatePixel(frame, 25, 45)
		c := 0
		switch {
		case r > g+90 && r > b+90:
			c, seenRed = 1, true
			width := templateBarWidth(frame)
			redMin, redMax = min(redMin, width), max(redMax, width)
		case g > r+90 && g > b+90:
			c = 2
			if seenRed && firstGreen == -1 {
				firstGreen = templateBarWidth(frame)
			}
		case b > r+70 && b > g+60:
			c = 3
		}
		if seenRed {
			colors = append(colors, c)
		}
	}
	if !seenRed {
		t.Fatal("no decoded frame shows the red embedded artwork")
	}
	verifyRuns(t, "cover (1=embedded, 2=static, 3=none)", colors, []int{1, 2, 3}, 4)
	if redMax < 25 || redMax-redMin < 15 || firstGreen < 0 || firstGreen > 12 {
		t.Fatalf("progress did not advance/reset: red %d..%dpx, first green %dpx", redMin, redMax, firstGreen)
	}
	t.Logf("embedded → static → none in one RTMP session; progress grew %d..%dpx then reset to %dpx", redMin, redMax, firstGreen)
}

func TestSkippedCoverLoadAndUnknownDuration(t *testing.T) {
	ffmpeg, _ := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.Video.ShowNowPlaying = false
	v := &cfg.Video.Template
	v.Enabled, v.TrackCover, v.ShowProgressBar = true, true, true
	for _, name := range []string{"a.wav", "b.wav"} {
		runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "anullsrc", "-t", "12", filepath.Join(cfg.Audio.Folder, name))
	}
	out := filepath.Join(dir, "unknown.flv")
	a := captureApp(t, &cfg, out)
	started, canceled, unknown := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a.loadTrackArtwork = func(ctx context.Context, f *os.File) trackArtwork {
		if filepath.Base(f.Name()) == "b.wav" {
			close(unknown)
			return trackArtwork{cover: flatTestCover(color.RGBA{G: 200, A: 255})}
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		// Simulate even a decoder that delivers successful output after cancellation.
		return trackArtwork{cover: flatTestCover(color.RGBA{R: 220, A: 255}), duration: 1}
	}
	stop := runAppTest(t, a)
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(4 * time.Second):
			t.Fatalf("waiting for %s", what)
		}
	}
	await(started, "first cover load")
	if !a.pl.Skip() {
		t.Fatal("could not skip while cover load was outstanding")
	}
	await(canceled, "old cover cancellation")
	await(unknown, "metadata for next track")
	waitFor(t, a, "unknown-duration output", func() bool {
		return a.Healthy() && a.Status().CurrentTrack == "b.wav" && a.Status().PositionSeconds > 2.5
	})
	stop()
	var green int
	for _, frame := range decodeTemplateFrames(t, ffmpeg, out) {
		r, g, b := templatePixel(frame, 25, 45)
		if r > g+90 && r > b+90 {
			t.Fatal("late result painted the skipped track's cover")
		}
		if g > r+90 && g > b+90 {
			green++
			r, g, b := templatePixel(frame, 130, 84)
			if templateBarWidth(frame) != 0 || b < r+65 || b < g+55 {
				t.Fatal("unknown duration drew a bar or its empty trough")
			}
		}
	}
	if green < 4 {
		t.Fatalf("only %d decoded frames show the unknown-duration track's cover", green)
	}
}

func flatTestCover(c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 45, 45))
	for y := 0; y < 45; y++ {
		for x := 0; x < 45; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func decodeTemplateFrames(t *testing.T, ffmpeg, path string) [][]byte {
	t.Helper()
	return splitTemplateFrames(runMedia(t, ffmpeg, templateFrameArgs(path)...))
}

func templateFrameArgs(path string) []string {
	return []string{"-v", "error", "-i", path, "-map", "0:v:0", "-pix_fmt", "rgb24", "-threads", "1", "-f", "rawvideo", "pipe:1"}
}

func splitTemplateFrames(video []byte) [][]byte {
	var frames [][]byte
	const frameBytes = 160 * 90 * 3
	for len(video) >= frameBytes {
		frames, video = append(frames, video[:frameBytes]), video[frameBytes:]
	}
	return frames
}

func templatePixel(frame []byte, x, y int) (r, g, b int) {
	i := (y*160 + x) * 3
	return int(frame[i]), int(frame[i+1]), int(frame[i+2])
}

func templateBarWidth(frame []byte) int {
	width := 0
	for x := 4; x < 156; x++ {
		r, g, b := templatePixel(frame, x, 84)
		if r > 165 && g > 165 && b > 165 {
			width++
		}
	}
	return width
}
