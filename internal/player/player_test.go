package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"folder-radio/internal/library"
	"folder-radio/internal/nowplaying"
	"folder-radio/internal/source"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type fakeStream struct {
	data    []byte
	pos     int
	readErr error
	waitErr error
}

func (f *fakeStream) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		if f.readErr != nil {
			return 0, f.readErr
		}
		return 0, io.EOF
	}
	n := copy(p, f.data[f.pos:])
	f.pos += n
	return n, nil
}

func (f *fakeStream) Wait() error  { return f.waitErr }
func (f *fakeStream) Close() error { return nil }

type failWriter struct {
	calls  int
	failAt int
	buf    bytes.Buffer
}

func (w *failWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.failAt > 0 && w.calls >= w.failAt {
		return 0, errors.New("broken pipe")
	}
	return w.buf.Write(p)
}

type countWriter struct{}

func (countWriter) Write(p []byte) (int, error) { return len(p), nil }

type harness struct {
	t        *testing.T
	dir      string
	lib      *library.Library
	player   *Player
	npPath   string
	npWriter *nowplaying.Writer
	logBuf   *bytes.Buffer
	logMu    *sync.Mutex
}

func newHarness(t *testing.T, tracks []string, setup func(o *Options, dir string)) *harness {
	t.Helper()
	dir := t.TempDir()
	music := filepath.Join(dir, "music")
	if err := os.MkdirAll(music, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range tracks {
		writeFile(t, filepath.Join(music, name), []byte("data-"+name))
	}
	lib := library.New(music, library.Options{Extensions: []string{".mp3"}, Recursive: true})
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	npPath := filepath.Join(dir, "now_playing.txt")
	npWriter := nowplaying.NewWriter(npPath)
	logBuf := &bytes.Buffer{}
	logMu := &sync.Mutex{}
	logger := slog.New(slog.NewTextHandler(lockedWriter{mu: logMu, w: logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	resolver := nowplaying.NewResolver("{artist} — {title}", logger)
	opts := Options{
		NowPlaying:   npWriter,
		Resolver:     resolver,
		Logger:       logger,
		JingleEveryN: 3,
	}
	if setup != nil {
		setup(&opts, dir)
	}
	p := New(lib, opts)
	return &harness{t: t, dir: dir, lib: lib, player: p, npPath: npPath, npWriter: npWriter, logBuf: logBuf, logMu: logMu}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (h *harness) logs() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.logBuf.String()
}

func (h *harness) npContent() string {
	data, err := os.ReadFile(h.npPath)
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

// runFeed runs Feed with a recording opener until maxOpens opens happened and
// cancels the context on the last one.
func (h *harness) runFeed(maxOpens int, w io.Writer) (opened []string, states []string, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var opens []string
	var npAtOpen []string
	opener := func(ctx context.Context, path string, jingle bool) (source.Stream, error) {
		mu.Lock()
		opens = append(opens, filepath.Base(path))
		npAtOpen = append(npAtOpen, h.npContent())
		n := len(opens)
		mu.Unlock()
		if n >= maxOpens {
			cancel()
		}
		return &fakeStream{data: bytes.Repeat([]byte{1}, 4096)}, nil
	}
	h.player.opts.Opener = opener
	err = h.player.Feed(ctx, w)
	mu.Lock()
	defer mu.Unlock()
	return opens, npAtOpen, err
}

func TestFeedOrderWithJingle(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3"}, func(o *Options, dir string) {
		jingle := filepath.Join(dir, "jingle.mp3")
		writeFile(t, jingle, []byte("jingle-data"))
		o.Jingle = jingle
		o.JingleEveryN = 3
	})
	opened, np, err := h.runFeed(6, countWriter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Feed err = %v, want context.Canceled", err)
	}
	want := []string{"a.mp3", "b.mp3", "c.mp3", "jingle.mp3", "a.mp3", "b.mp3"}
	if strings.Join(opened, ",") != strings.Join(want, ",") {
		t.Fatalf("opened = %v, want %v", opened, want)
	}
	// Now playing at the moment each source is opened: titles for tracks,
	// empty during the jingle.
	wantNP := []string{"a", "b", "c", "", "a", "b"}
	if strings.Join(np, "|") != strings.Join(wantNP, "|") {
		t.Errorf("now_playing at open = %q, want %q", np, wantNP)
	}
}

func TestFeedJingleDisabledVariants(t *testing.T) {
	// jingle_every_n_tracks: 0 => never inserted.
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		jingle := filepath.Join(dir, "jingle.mp3")
		writeFile(t, jingle, []byte("jingle"))
		o.Jingle = jingle
		o.JingleEveryN = 0
	})
	opened, _, _ := h.runFeed(4, countWriter{})
	if strings.Join(opened, ",") != "a.mp3,b.mp3,a.mp3,b.mp3" {
		t.Errorf("every=0 opened = %v", opened)
	}

	// Empty jingle path with every=N => never inserted.
	h2 := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.Jingle = ""
		o.JingleEveryN = 1
	})
	opened, _, _ = h2.runFeed(3, countWriter{})
	if strings.Join(opened, ",") != "a.mp3,b.mp3,a.mp3" {
		t.Errorf("empty jingle opened = %v", opened)
	}
}

func TestFeedJingleMissingSkippedWithWarning(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3"}, func(o *Options, dir string) {
		o.Jingle = filepath.Join(dir, "missing-jingle.mp3")
		o.JingleEveryN = 2
	})
	opened, _, _ := h.runFeed(4, countWriter{})
	if strings.Join(opened, ",") != "a.mp3,b.mp3,c.mp3,a.mp3" {
		t.Errorf("opened = %v", opened)
	}
	if c := strings.Count(h.logs(), "jingle is not usable"); c != 1 {
		t.Errorf("expected 1 jingle warning, got %d: %s", c, h.logs())
	}
}

func TestQueueContinuationAfterRescan(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3"}, func(o *Options, dir string) {
		o.JingleEveryN = 0
	})
	p := h.player
	nextBase := func() string {
		it := p.acquireNext()
		if it == nil {
			return ""
		}
		p.markDone()
		return filepath.Base(it.Path)
	}
	if got := nextBase(); got != "a.mp3" {
		t.Fatalf("first = %q", got)
	}
	if got := nextBase(); got != "b.mp3" {
		t.Fatalf("second = %q", got)
	}
	// Remove a and b while b is considered playing; c stays.
	music := h.lib.Folder()
	_ = os.Remove(filepath.Join(music, "a.mp3"))
	_ = os.Remove(filepath.Join(music, "b.mp3"))
	if _, err := h.lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if got := nextBase(); got != "c.mp3" {
		t.Errorf("after removing current, next = %q, want c.mp3", got)
	}
	// Remove everything: queue is empty.
	_ = os.Remove(filepath.Join(music, "c.mp3"))
	if _, err := h.lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if got := nextBase(); got != "" {
		t.Errorf("empty playlist returned %q", got)
	}
	// Add new files: playback resumes from the new playlist.
	writeFile(t, filepath.Join(music, "d.mp3"), []byte("d"))
	writeFile(t, filepath.Join(music, "e.mp3"), []byte("e"))
	if _, err := h.lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if got := nextBase(); got != "d.mp3" {
		t.Errorf("after refill next = %q, want d.mp3", got)
	}
	if got := nextBase(); got != "e.mp3" {
		t.Errorf("after refill second = %q, want e.mp3", got)
	}
}

func TestFeedEmptyPlaylistReturnsErr(t *testing.T) {
	h := newHarness(t, nil, nil)
	err := h.player.Feed(context.Background(), countWriter{})
	if !errors.Is(err, ErrPlaylistEmpty) {
		t.Fatalf("Feed err = %v, want ErrPlaylistEmpty", err)
	}
}

func TestFeedResumeAfterEncoderFailure(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.JingleEveryN = 0
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var opened []string
	counter := 0
	opener := func(ctx context.Context, path string, jingle bool) (source.Stream, error) {
		mu.Lock()
		opened = append(opened, filepath.Base(path))
		counter++
		n := counter
		mu.Unlock()
		if n <= 2 {
			return &fakeStream{data: bytes.Repeat([]byte{1}, 2*feedChunkBytes)}, nil
		}
		if n == 3 {
			cancel()
		}
		return &fakeStream{data: bytes.Repeat([]byte{1}, 4096)}, nil
	}
	h.player.opts.Opener = opener

	// First session: writer fails on the second PCM chunk.
	w := &failWriter{failAt: 2}
	err := h.player.Feed(ctx, w)
	if err == nil || !strings.Contains(err.Error(), "write PCM to encoder") {
		t.Fatalf("Feed err = %v, want write PCM error", err)
	}
	if st := h.player.State(); st.TrackRel != "a.mp3" {
		t.Errorf("state after failure = %+v, want track a.mp3", st)
	}
	// Now-playing text must be restored before the encoder restarts.
	h.npWriter.Clear()
	h.player.PrepareNowPlaying()
	if got := h.npContent(); got != "a" {
		t.Errorf("PrepareNowPlaying content = %q, want \"a\"", got)
	}

	// Second session starts at the last accepted PCM frame.
	resumed := &failWriter{}
	err = h.player.Feed(ctx, resumed)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("second Feed err = %v, want context.Canceled", err)
	}
	if resumed.buf.Len() != feedChunkBytes {
		t.Fatalf("resumed bytes = %d, want %d", resumed.buf.Len(), feedChunkBytes)
	}
	mu.Lock()
	got := append([]string(nil), opened...)
	mu.Unlock()
	want := []string{"a.mp3", "a.mp3", "b.mp3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("opened = %v, want %v", got, want)
	}
}

func TestFeedDecoderFailureSkipsToNext(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.JingleEveryN = 0
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var opened []string
	opener := func(ctx context.Context, path string, jingle bool) (source.Stream, error) {
		mu.Lock()
		opened = append(opened, filepath.Base(path))
		n := len(opened)
		mu.Unlock()
		if n >= 3 {
			cancel()
		}
		if filepath.Base(path) == "a.mp3" && n == 1 {
			return &fakeStream{waitErr: errors.New("invalid data")}, nil
		}
		return &fakeStream{data: []byte{1, 2, 3, 4}}, nil
	}
	h.player.opts.Opener = opener
	err := h.player.Feed(ctx, countWriter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Feed err = %v", err)
	}
	mu.Lock()
	got := append([]string(nil), opened...)
	mu.Unlock()
	if strings.Join(got, ",") != "a.mp3,b.mp3,a.mp3" {
		t.Errorf("opened = %v, want a.mp3,b.mp3,a.mp3", got)
	}
	if !strings.Contains(h.logs(), "audio source failed") {
		t.Errorf("expected warning about failed source, logs: %s", h.logs())
	}
}

func TestContinuousFeedFallsBackWhenEveryDecoderFails(t *testing.T) {
	h := newHarness(t, []string{"broken.mp3"}, func(o *Options, _ string) {
		o.Opener = func(context.Context, string, bool) (source.Stream, error) {
			return &fakeStream{waitErr: errors.New("synthetic decoder error")}, nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var pcm bytes.Buffer
	var modes []bool
	err := h.player.FeedContinuous(ctx, &pcm, nil, func(fallback bool) {
		modes = append(modes, fallback)
		cancel()
	})
	if !errors.Is(err, context.Canceled) || len(modes) != 1 || !modes[0] || !bytes.Equal(pcm.Bytes(), make([]byte, feedChunkBytes)) {
		t.Fatalf("expected fallback silence and cancellation: %v, %v, %d bytes", err, modes, pcm.Len())
	}
}

func TestFeedOpenErrorSkipsToNext(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.JingleEveryN = 0
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var opened []string
	opener := func(ctx context.Context, path string, jingle bool) (source.Stream, error) {
		opened = append(opened, filepath.Base(path))
		if len(opened) == 1 {
			return nil, errors.New("no such file")
		}
		cancel()
		return &fakeStream{data: []byte{1}}, nil
	}
	h.player.opts.Opener = opener
	err := h.player.Feed(ctx, countWriter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Feed err = %v", err)
	}
	if strings.Join(opened, ",") != "a.mp3,b.mp3" {
		t.Errorf("opened = %v", opened)
	}
}

func TestPrepareNowPlayingClearsWithoutResume(t *testing.T) {
	h := newHarness(t, []string{"a.mp3"}, nil)
	if err := h.npWriter.Set("stale title"); err != nil {
		t.Fatal(err)
	}
	h.player.PrepareNowPlaying()
	if got := h.npContent(); got != "" {
		t.Errorf("PrepareNowPlaying with no resume wrote %q, want empty", got)
	}
}

func TestEnterFallbackAndState(t *testing.T) {
	h := newHarness(t, []string{"a.mp3"}, nil)
	p := h.player
	p.beginItem(item{Path: "/music/a.mp3", Rel: "a.mp3", Title: "Artist — Title", Source: "tags", savedItem: savedItem{Frames: source.SampleRate}}, true)
	st := p.State()
	if st.TrackRel != "a.mp3" || st.Title != "Artist — Title" || st.Source != "tags" || st.Jingle {
		t.Errorf("state = %+v", st)
	}
	if st.PositionSeconds < 0.99 || st.PositionSeconds > 1.01 {
		t.Errorf("position = %v, want ~1.0", st.PositionSeconds)
	}

	p.beginItem(item{Path: "/music/jingle.mp3", Jingle: true}, true)
	st = p.State()
	if !st.Jingle || st.Title != "" || st.Source != "" || st.TrackRel != "" {
		t.Errorf("jingle state = %+v", st)
	}

	p.EnterFallback()
	if st := p.State(); st != (State{}) {
		t.Errorf("state after fallback = %+v, want zero", st)
	}
}

func TestStateVisibleDuringFeed(t *testing.T) {
	h := newHarness(t, []string{"a.mp3"}, func(o *Options, dir string) {
		o.JingleEveryN = 0
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	pause := make(chan struct{})
	var once sync.Once
	opens := 0
	opener := func(ctx context.Context, path string, jingle bool) (source.Stream, error) {
		opens++
		if opens > 1 {
			cancel()
			return &fakeStream{data: []byte{1}}, nil
		}
		once.Do(func() { close(started) })
		<-pause
		return &fakeStream{data: bytes.Repeat([]byte{7}, int(source.BytesPerSecond/10))}, nil
	}
	h.player.opts.Opener = opener
	done := make(chan error, 1)
	go func() { done <- h.player.Feed(ctx, countWriter{}) }()
	<-started
	if st := h.player.State(); st.TrackRel != "a.mp3" || st.Title != "a" || st.Source != "filename" {
		t.Errorf("state during open = %+v", st)
	}
	close(pause)
	time.Sleep(20 * time.Millisecond)
	cancel()
	<-done
}
