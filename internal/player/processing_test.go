package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/source"
)

func TestPCMEffectsFades(t *testing.T) {
	cfg := config.Processing{FadeDuration: config.Duration(100 * time.Millisecond)}
	fade := source.SampleRate / 10
	// Includes EOF on an exact lookahead fill, EOF inside a chunk, and
	// overlapping ramps on an item shorter than either fade.
	for _, frames := range []int{1, fade / 2, fade + feedChunkBytes/source.BytesPerFrame, 3*fade + 37} {
		input := make([]byte, frames*source.BytesPerFrame)
		for i := 0; i < frames; i++ {
			// Nyquist square tone with opposite phase in the other channel.
			v := 12000 * (1 - 2*(i%2))
			binary.LittleEndian.PutUint16(input[4*i:], uint16(int16(v)))
			binary.LittleEndian.PutUint16(input[4*i+2:], uint16(int16(-v)))
		}
		got := effectBytes(t, bytes.NewReader(input), newPCMEffects(cfg, 0))
		if len(got) != len(input) {
			t.Fatalf("%d-frame tone changed length to %d bytes", frames, len(got))
		}
		for i := 0; i < frames; i++ {
			scale := float64(min(fade-1, i, frames-1-i)) / float64(fade-1)
			want := int16(math.Round(float64(pcmAt(input, i, 0)) * scale))
			if l, r := pcmAt(got, i, 0), pcmAt(got, i, 1); l != want || r != -want {
				t.Fatalf("%d-frame tone, frame %d: got (%d,%d), want (%d,%d)", frames, i, l, r, want, -want)
			}
		}
	}
}

func TestPCMEffectsLimiter(t *testing.T) {
	input := tonePCM(source.SampleRate, source.SampleRate/5, .8)
	for i := 0; i < len(input); i += source.BytesPerFrame {
		left := int16(binary.LittleEndian.Uint16(input[i:]))
		binary.LittleEndian.PutUint16(input[i+2:], uint16(left/2))
	}
	got := effectBytes(t, bytes.NewReader(input), newPCMEffects(config.Processing{LimiterDBFS: -6}, 6))
	ceiling := int16(math.Floor(32768 * math.Pow(10, -6.0/20)))
	var peak int16
	for i := 0; i < len(input)/source.BytesPerFrame; i++ {
		l, r := pcmAt(got, i, 0), pcmAt(got, i, 1)
		peak = max(peak, l)
		if l > ceiling || l < -ceiling || math.Abs(float64(int(l)-2*int(r))) > 3 {
			t.Fatalf("limiter ceiling or stereo linkage failed at frame %d: (%d,%d)", i, l, r)
		}
	}
	if len(got) != len(input) || peak != ceiling {
		t.Fatalf("limited %d bytes, peak %d; want %d bytes at peak %d", len(got), peak, len(input), ceiling)
	}
}

func TestLoudnessFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	p := New(nil, Options{FFmpeg: ffmpeg, Processing: config.Processing{NormalizeLUFS: -16}})
	disabled := New(nil, Options{FFmpeg: ffmpeg})
	if disabled.loudness != nil || newPCMEffects(disabled.opts.Processing, 0) != nil {
		t.Fatal("disabled processing allocated a cache or effects")
	}

	quiet, loud, silent := filepath.Join(dir, "quiet.wav"), filepath.Join(dir, "loud.wav"), filepath.Join(dir, "silent.wav")
	quietWAV := wave(tonePCM(44100, 2*44100, .07), 44100)
	writeFile(t, quiet, quietWAV)
	writeFile(t, loud, wave(tonePCM(48000, 2*48000, .5), 48000))
	writeFile(t, silent, wave(tonePCM(44100, 44100, 0), 44100))
	raw := make(map[string][]byte)
	for _, path := range []string{quiet, loud, silent} {
		original, db := openPCMForTest(t, ctx, disabled, newItem(path, path, false))
		first, pendingDB := openPCMForTest(t, ctx, p, newItem(path, path, false))
		if db != 0 || pendingDB != 0 || !bytes.Equal(first, original) {
			t.Fatalf("not-yet-analyzed playback of %s did not match disabled playback", path)
		}
		raw[path] = original
	}

	done := make(chan struct{})
	go func() { defer close(done); p.RunLoudness(ctx) }()
	defer func() { cancel(); <-done }()
	for _, path := range []string{quiet, loud, silent} {
		it := newItem(path, path, false)
		m := waitMeasurement(t, ctx, p.loudness, it.File)
		out, db := openPCMForTest(t, ctx, p, it)
		if path == silent {
			if m.ok || db != 0 || !bytes.Equal(out, raw[path]) {
				t.Fatal("silence should remain unmodified")
			}
			continue
		}
		if !m.ok || (path == quiet && db <= 0) || (path == loud && db >= 0) {
			t.Fatalf("measurement of %s: %+v gain %f dB", path, m, db)
		}
		if len(out) != 2*source.BytesPerSecond || len(out) != len(raw[path]) {
			t.Fatalf("mixed-rate playback did not preserve 44.1 kHz PCM duration: %d bytes", len(out))
		}
		processed := filepath.Join(dir, "processed.wav")
		writeFile(t, processed, wave(out, source.SampleRate))
		processedItem := newItem(processed, processed, false)
		got, ok := measureFile(ctx, ffmpeg, analysisJob{processed, processedItem.Slot, processedItem.File})
		if !ok || math.Abs(got+16) > .3 {
			t.Fatalf("normalized %s measured %.2f LUFS (valid=%v); want -16 LUFS", path, got, ok)
		}
	}
	if before, err := os.ReadFile(quiet); err != nil || !bytes.Equal(before, quietWAV) {
		t.Fatal("processing changed the source file", err)
	}
	// Change contents in place, keeping size, inode and mtime identical.
	old := newItem(quiet, quiet, false)
	st, err := os.Stat(quiet)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, quiet, wave(tonePCM(44100, 2*44100, .5), 44100))
	if err := os.Chtimes(quiet, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	changed := newItem(quiet, quiet, false)
	if changed.File == old.File {
		t.Fatal("unchanged size/mtime hid an in-place edit")
	}
	if _, ok := measureFile(ctx, ffmpeg, analysisJob{quiet, old.Slot, old.File}); ok {
		t.Fatal("stale job measured a different file version")
	}
	if _, db := openPCMForTest(t, ctx, p, changed); db != 0 {
		t.Fatalf("used stale gain: %f", db)
	}
	if m := waitMeasurement(t, ctx, p.loudness, changed.File); !m.ok || m.lufs < -16 {
		t.Fatalf("edited file was not reanalyzed: %+v", m)
	}
	if err := os.Remove(quiet); err != nil {
		t.Fatal(err)
	}
	if _, ok := measureFile(ctx, ffmpeg, analysisJob{quiet, changed.Slot, changed.File}); ok {
		t.Fatal("missing file yielded a measurement")
	}
	bad := filepath.Join(dir, "truncated.wav")
	writeFile(t, bad, quietWAV[:45])
	badItem := newItem(bad, bad, false)
	if _, ok := measureFile(ctx, ffmpeg, analysisJob{bad, badItem.Slot, badItem.File}); ok {
		t.Fatal("truncated file yielded a measurement")
	}
}

func TestLoudnessQueueAndCacheBounds(t *testing.T) {
	c := newLoudnessCache()
	for i := 0; i < analysisQueue+2; i++ {
		it := &item{savedItem: savedItem{File: string(rune(i + 1))}}
		if c.gainDB(it, -16) != 0 || c.gainDB(it, -16) != 0 {
			t.Fatal("uncached item had gain")
		}
	}
	if len(c.jobs) != analysisQueue || len(c.queued) != analysisQueue {
		t.Fatal("queue capacity or in-flight deduplication broken")
	}
	for i := 0; i < loudnessLimit; i++ {
		c.store(measurement{id: string(rune(i + 1)), lufs: -68, ok: true})
	}
	if db := c.gainDB(&item{savedItem: savedItem{File: "\x01"}}, -16); db != maxBoostDB {
		t.Fatalf("boost not capped: %f", db)
	}
	c.store(measurement{id: "new"})
	if len(c.byID) != loudnessLimit || c.lru.Len() != loudnessLimit || c.byID["\x01"] == nil || c.byID["\x02"] != nil {
		t.Fatal("result cache not bounded by access-order eviction")
	}
}

func waitMeasurement(t *testing.T, ctx context.Context, c *loudnessCache, id string) measurement {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		c.mu.Lock()
		if e := c.byID[id]; e != nil {
			m := e.Value.(measurement)
			c.mu.Unlock()
			return m
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			t.Fatal("no loudness analysis result", ctx.Err())
		case <-ticker.C:
		}
	}
}

func openPCMForTest(t *testing.T, ctx context.Context, p *Player, it *item) ([]byte, float64) {
	t.Helper()
	stream, db, err := p.open(ctx, it)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	pcm := effectBytes(t, stream, newPCMEffects(p.opts.Processing, db))
	if err := stream.Wait(); err != nil {
		t.Fatal(err)
	}
	return pcm, db
}

func effectBytes(t *testing.T, r io.Reader, e *pcmEffects) []byte {
	t.Helper()
	var out []byte
	buf := make([]byte, feedChunkBytes)
	for {
		var n int
		var err error
		if e == nil {
			n, err = readPCM(r, buf)
		} else {
			n, err = e.read(r, buf)
		}
		out = append(out, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func pcmAt(pcm []byte, frame, channel int) int16 {
	return int16(binary.LittleEndian.Uint16(pcm[frame*source.BytesPerFrame+2*channel:]))
}

func tonePCM(rate, frames int, amplitude float64) []byte {
	pcm := make([]byte, frames*source.BytesPerFrame)
	for i := 0; i < frames; i++ {
		v := int16(math.Round(32767 * amplitude * math.Sin(2*math.Pi*1000*float64(i)/float64(rate))))
		binary.LittleEndian.PutUint16(pcm[4*i:], uint16(v))
		binary.LittleEndian.PutUint16(pcm[4*i+2:], uint16(v))
	}
	return pcm
}

func wave(pcm []byte, rate int) []byte {
	header := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x02\x00" +
		"\x00\x00\x00\x00\x00\x00\x00\x00\x04\x00\x10\x00data\x00\x00\x00\x00")
	binary.LittleEndian.PutUint32(header[4:], uint32(36+len(pcm)))
	binary.LittleEndian.PutUint32(header[24:], uint32(rate))
	binary.LittleEndian.PutUint32(header[28:], uint32(rate*source.BytesPerFrame))
	binary.LittleEndian.PutUint32(header[40:], uint32(len(pcm)))
	return append(header, pcm...)
}
