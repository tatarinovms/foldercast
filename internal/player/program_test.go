package player

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/library"
	"folder-radio/internal/source"
)

func playBoundary(t *testing.T, p *Player, want string) {
	t.Helper()
	it := p.acquireNext()
	if it == nil || filepath.Base(it.Path) != want {
		t.Fatalf("next item = %+v, want %s", it, want)
	}
	p.beginItem(*it, false)
	frames, we, re := p.copyPCM(context.Background(), countWriter{}, bytes.NewReader(make([]byte, source.BytesPerFrame)),
		make([]byte, feedChunkBytes), &pacer{start: time.Now().Add(-time.Second)}, nil, nil, nil)
	if frames != 1 || we != nil || re != nil {
		t.Fatalf("PCM: %d frames, write=%v, read=%v", frames, we, re)
	}
	p.markDone()
}

func TestRandomCheckpointRestoresFullPendingOrderWithMissingSubset(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3", "d.mp3", "e.mp3", "f.mp3"}, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
		o.Intn = func(int) int { return 0 }
		o.Programming.Choose = func(time.Time) (config.Rotation, []string) { return config.Random, nil }
	})
	playBoundary(t, h.player, "b.mp3") // swapping all indices with 0 rotates the sorted list left
	if err := h.player.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	c, err := loadCheckpoint(h.player.opts.StateFile)
	if err != nil || len(c.Rotation.Pending) != 5 || len(c.History) != 1 {
		t.Fatalf("checkpoint pending/history: %+v, %v", c, err)
	}
	for _, stale := range []string{"c.mp3", "e.mp3"} {
		if err := os.Remove(filepath.Join(h.lib.Folder(), stale)); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(h.lib.Folder(), "new.mp3"), []byte("fixture"))
	lib := library.New(h.lib.Folder(), library.Options{Extensions: []string{"mp3"}, Shuffle: true})
	lib.Shuffle = func(n int, swap func(i, j int)) { swap(0, n-1) }
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	opts := h.player.opts
	opts.Intn = func(int) int {
		t.Fatal("RNG was called before restored queue drained")
		return 0
	}
	p := New(lib, opts)
	for _, want := range []string{"d.mp3", "f.mp3", "a.mp3"} {
		playBoundary(t, p, want)
	}
	if got := p.History(); len(got) != 4 || got[0] != c.History[0] {
		t.Fatalf("restored history: %+v", got)
	}
	p.opts.Intn = func(n int) int { return n - 1 }
	for _, want := range []string{"a.mp3", "b.mp3", "d.mp3", "f.mp3", "new.mp3"} {
		playBoundary(t, p, want)
	}
}

func TestCheckpointDoesNotTruncateLargePendingPass(t *testing.T) {
	names := make([]string, 120)
	for i := range names {
		names[i] = fmt.Sprintf("%03d.mp3", i)
	}
	h := newHarness(t, names, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
	})
	playBoundary(t, h.player, names[0])
	if err := h.player.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(h.player.opts.StateFile)
	if err != nil || st.Size() <= checkpointLimitV1 {
		t.Fatalf("fixture did not exceed the old checkpoint limit: %v, %v", st, err)
	}
	p := New(h.lib, h.player.opts)
	for _, name := range names[1:] {
		playBoundary(t, p, name)
	}
	if len(p.rotation.Pending) != 0 {
		t.Fatal("restored pass did not drain")
	}
}

func TestEmptyScheduledPoolFallsBackUntilItsFolderReturns(t *testing.T) {
	h := newHarness(t, []string{"day.mp3"}, nil)
	night := filepath.Join(h.dir, "night")
	lib := library.NewFolders(h.lib.Folder(), map[string]string{"night": night}, library.Options{Extensions: []string{"mp3"}})
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	opts := h.player.opts
	opts.Programming.Choose = func(time.Time) (config.Rotation, []string) { return config.Sequential, []string{"night"} }
	p := New(lib, opts)
	if it := p.acquireNext(); it != nil {
		t.Fatalf("empty scheduled pool played out-of-program content: %+v", it)
	}
	writeFile(t, filepath.Join(night, "night.mp3"), []byte("fixture"))
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	playBoundary(t, p, "night.mp3")
}

func TestMigrateV1CheckpointKeepsSeekAndAnchors(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3", "d.mp3"}, nil)
	opts := h.player.opts
	opts.StateFile = filepath.Join(h.dir, "state.json")
	interrupted := newItem(filepath.Join(h.lib.Folder(), "a.mp3"), "a.mp3", false).savedItem
	interrupted.Frames = 42
	old := struct {
		Version int        `json:"version"`
		Next    string     `json:"next"`
		Last    string     `json:"last"`
		Current *savedItem `json:"current"`
	}{1, digest(filepath.Join(h.lib.Folder(), "c.mp3")), interrupted.Slot, &interrupted}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, opts.StateFile, data)
	p := New(h.lib, opts)
	if it := p.acquireNext(); it == nil || it.Frames != 42 || it.Rel != "a.mp3" {
		t.Fatalf("restored v1 item: %+v", it)
	}
	p.markDone()
	playBoundary(t, p, "c.mp3")
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	c, err := loadCheckpoint(opts.StateFile)
	if err != nil || c.Version != 2 || len(c.Rotation.Pending) != 3 {
		t.Fatalf("v1 wasn't upgraded: %+v, %v", c, err)
	}
	p = New(h.lib, opts)
	for _, want := range []string{"d.mp3", "a.mp3", "b.mp3"} {
		playBoundary(t, p, want)
	}
}

func TestArtistAndTrackRepeatGuardsWithTinyLibraries(t *testing.T) {
	t.Run("sequential artist guard and persisted history", func(t *testing.T) {
		h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3", "z.mp3"}, nil)
		lib := library.New(h.lib.Folder(), library.Options{Extensions: []string{"mp3"}, ReadArtist: func(path string) string {
			return map[string]string{"a.mp3": " ALPHA ", "b.mp3": "alpha", "c.mp3": "beta", "z.mp3": "gamma"}[filepath.Base(path)]
		}})
		if _, err := lib.Rescan(); err != nil {
			t.Fatal(err)
		}
		opts := h.player.opts
		opts.StateFile = filepath.Join(h.dir, "state.json")
		opts.Programming.ArtistRepeatGap = 1
		p := New(lib, opts)
		playBoundary(t, p, "a.mp3")
		if err := p.Checkpoint(); err != nil {
			t.Fatal(err)
		}
		p = New(lib, opts)
		for _, want := range []string{"c.mp3", "b.mp3", "z.mp3", "a.mp3", "c.mp3"} {
			playBoundary(t, p, want)
		}
		history := p.History()
		if history[0].Artist != history[2].Artist || history[0].Artist == "" {
			t.Fatalf("artist identity: %+v", history)
		}
	})
	t.Run("relax artist first then track", func(t *testing.T) {
		h := newHarness(t, []string{"A - a.mp3", "a - b.mp3"}, func(o *Options, _ string) {
			o.Programming.TrackRepeatGap = 1
			o.Programming.ArtistRepeatGap = 10
			o.Programming.Choose = func(time.Time) (config.Rotation, []string) { return config.Weighted, nil }
			o.Intn = func(int) int { return 0 }
		})
		p := h.player
		for _, want := range []string{"A - a.mp3", "a - b.mp3", "A - a.mp3", "a - b.mp3"} {
			playBoundary(t, p, want)
		}
		if err := os.Remove(filepath.Join(h.lib.Folder(), "a - b.mp3")); err != nil {
			t.Fatal(err)
		}
		if _, err := h.lib.Rescan(); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			playBoundary(t, p, "A - a.mp3")
		}
	})
}

func TestWeightedDrawsInfluenceFrequencyAndRestorePending(t *testing.T) {
	h := newHarness(t, []string{"legacy.mp3"}, nil)
	heavy := filepath.Join(h.dir, "heavy")
	writeFile(t, filepath.Join(heavy, "heavy.mp3"), []byte("fixture"))
	lib := library.NewFolders(h.lib.Folder(), map[string]string{"heavy": heavy}, library.Options{Extensions: []string{"mp3"}})
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	opts := h.player.opts
	opts.StateFile = filepath.Join(h.dir, "state.json")
	opts.Programming.Choose = func(time.Time) (config.Rotation, []string) { return config.Weighted, nil }
	opts.Programming.Weights = map[string]int{"heavy": 5}
	draw := 0
	opts.Intn = func(n int) int {
		if n != 6 {
			t.Fatalf("total draw weight: %d, want 6", n)
		}
		defer func() { draw++ }()
		return draw % n
	}
	p := New(lib, opts)
	for i := range 12 {
		name := "heavy.mp3"
		if i%6 == 5 {
			name = "legacy.mp3"
		}
		playBoundary(t, p, name)
		if i == 4 {
			if err := p.Checkpoint(); err != nil {
				t.Fatal(err)
			}
			p = New(lib, opts)
		}
	}
	if draw != 12 {
		t.Fatalf("planned draws: %d, want 12", draw)
	}
}

func TestHourlyJingleRestartAndMultipleCountJingles(t *testing.T) {
	loc := time.FixedZone("test +05:30", 5*3600+30*60)
	now := time.Date(2025, 1, 1, 8, 59, 0, 0, loc)
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
		o.JingleEveryN = 2
		o.Jingle = filepath.Join(dir, "legacy.mp3")
		o.Programming.Jingles = []string{filepath.Join(dir, "count.mp3")}
		o.Programming.HourlyJingles = []string{filepath.Join(dir, "hour-1.mp3"), filepath.Join(dir, "hour-2.mp3")}
		for _, path := range append(append([]string{o.Jingle}, o.Programming.Jingles...), o.Programming.HourlyJingles...) {
			writeFile(t, path, []byte("fixture"))
		}
		o.Now = func() time.Time { return now }
		o.Programming.Location = loc
	})
	p, opts := h.player, h.player.opts
	playBoundary(t, p, "a.mp3")
	playBoundary(t, p, "b.mp3")
	checkpoint := func() {
		t.Helper()
		if err := p.Checkpoint(); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint()
	now = now.Add(time.Minute)
	opts.Opener = func(context.Context, string, bool) (source.Stream, error) {
		return &fakeStream{data: make([]byte, 2*feedChunkBytes)}, nil
	}
	p = New(h.lib, opts)
	if err := p.Feed(context.Background(), &failWriter{failAt: 2}); err == nil {
		t.Fatal("expected interruption")
	}
	checkpoint()
	p = New(h.lib, opts)
	it := p.acquireNext()
	if it == nil || filepath.Base(it.Path) != "hour-1.mp3" || it.Frames != feedChunkBytes/source.BytesPerFrame {
		t.Fatalf("hourly jingle didn't resume at its checkpoint: %+v", it)
	}
	p.markDone()
	checkpoint()
	p = New(h.lib, opts)
	for _, want := range []string{"legacy.mp3", "a.mp3", "b.mp3", "count.mp3", "a.mp3"} {
		playBoundary(t, p, want)
	}
	checkpoint()
	now = now.Add(3 * time.Hour)
	p = New(h.lib, opts)
	for _, want := range []string{"hour-2.mp3", "b.mp3", "legacy.mp3"} {
		playBoundary(t, p, want)
	}
	now = now.Add(-time.Hour)
	playBoundary(t, p, "a.mp3")
	if len(p.History()) != 7 {
		t.Fatalf("jingles entered playback history: %+v", p.History())
	}
}

func TestHourlyJingleRepeatedDSTHour(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2024, 11, 3, 4, 30, 0, 0, time.UTC) // 00:30 EDT
	h := newHarness(t, []string{"a.mp3"}, func(o *Options, dir string) {
		o.Now = func() time.Time { return now }
		o.Programming.Location = loc
		path := filepath.Join(dir, "hour.mp3")
		writeFile(t, path, []byte("fixture"))
		o.Programming.HourlyJingles = []string{path}
	})
	playBoundary(t, h.player, "a.mp3")
	for range 2 { // 01:30 EDT then 01:30 EST
		now = now.Add(time.Hour)
		playBoundary(t, h.player, "hour.mp3")
		playBoundary(t, h.player, "a.mp3")
	}
}

func TestPlaybackHistoryBoundAndSkipsDecoderFailures(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
	})
	p := h.player
	for i := range historyLimit + 1 {
		playBoundary(t, p, []string{"a.mp3", "b.mp3"}[i%2])
	}
	want := p.History()
	if len(want) != historyLimit || want[0].Track != digest(filepath.Join(h.lib.Folder(), "b.mp3")) {
		t.Fatalf("unexpected history size/oldest entry: %d", len(want))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.opts.Opener = func(_ context.Context, path string, _ bool) (source.Stream, error) {
		if filepath.Base(path) == "a.mp3" {
			cancel()
		}
		return nil, errors.New("synthetic decoder error")
	}
	if err := p.Feed(ctx, countWriter{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	p = New(h.lib, p.opts)
	if got := p.History(); !slices.Equal(got, want) {
		t.Fatalf("decoder failures changed played history or history didn't restore")
	}
}
