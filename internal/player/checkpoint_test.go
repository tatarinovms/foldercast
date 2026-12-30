package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"folder-radio/internal/library"
	"folder-radio/internal/source"
)

func interruptedPlayer(t *testing.T, every int) (*harness, *failWriter) {
	t.Helper()
	h := newHarness(t, []string{"a.mp3", "b.mp3", "c.mp3"}, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
		o.Jingle = filepath.Join(dir, "jingle.mp3")
		o.JingleEveryN = every
		writeFile(t, o.Jingle, []byte("synthetic fixture"))
	})
	h.player.opts.Opener = func(context.Context, string, bool) (source.Stream, error) {
		return &fakeStream{data: append(bytes.Repeat([]byte{1}, feedChunkBytes), bytes.Repeat([]byte{2}, feedChunkBytes)...)}, nil
	}
	w := &failWriter{failAt: 2}
	if err := h.player.Feed(context.Background(), w); err == nil {
		t.Fatal("expected encoder failure")
	}
	if err := h.player.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	return h, w
}

func TestCheckpointRestartRestoresFrameQueueAndJingle(t *testing.T) {
	h, _ := interruptedPlayer(t, 2)
	opts := h.player.opts
	st, err := os.Stat(opts.StateFile)
	if err != nil || st.Mode().Perm() != 0o600 || st.Size() > checkpointLimit {
		t.Fatalf("checkpoint file: %v, %v", st, err)
	}
	data, err := os.ReadFile(opts.StateFile)
	if err != nil || bytes.Contains(data, []byte(h.dir)) || bytes.Contains(data, []byte("a.mp3")) {
		t.Fatalf("checkpoint contains a pathname or was unreadable: %v", err)
	}

	// Fresh process state and a differently ordered library, with the same files.
	lib := library.New(h.lib.Folder(), library.Options{Extensions: []string{".mp3"}, Shuffle: true})
	lib.Shuffle = func(_ int, swap func(i, j int)) { swap(1, 2) }
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if lib.Snapshot()[1].Rel != "c.mp3" {
		t.Fatal("fixture did not reorder the library")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var opened []string
	opts.Opener = func(_ context.Context, path string, _ bool) (source.Stream, error) {
		opened = append(opened, filepath.Base(path))
		switch len(opened) {
		case 1:
			return h.player.opts.Opener(ctx, path, false)
		case 4:
			cancel()
		}
		return &fakeStream{data: []byte{3, 3, 3, 3}}, nil
	}
	p := New(lib, opts)
	p.PrepareNowPlaying()
	if h.npContent() != "a" {
		t.Fatalf("restored title: %q", h.npContent())
	}
	var pcm bytes.Buffer
	if err := p.Feed(ctx, &pcm); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got := strings.Join(opened, ","); got != "a.mp3,b.mp3,jingle.mp3,c.mp3" {
		t.Fatalf("restored order: %s", got)
	}
	if pcm.Len() != feedChunkBytes+8 || !bytes.Equal(pcm.Bytes()[:feedChunkBytes], bytes.Repeat([]byte{2}, feedChunkBytes)) {
		t.Fatalf("did not resume at the stored PCM frame; got %d bytes", pcm.Len())
	}
}

func TestCheckpointRestoresInterruptedJingle(t *testing.T) {
	h := newHarness(t, []string{"a.mp3", "b.mp3"}, func(o *Options, dir string) {
		o.StateFile = filepath.Join(dir, "state.json")
		o.Jingle = filepath.Join(dir, "jingle.mp3")
		writeFile(t, o.Jingle, []byte("synthetic fixture"))
		o.JingleEveryN = 1
	})
	p := h.player
	if it := p.acquireNext(); it == nil || it.Rel != "a.mp3" {
		t.Fatalf("initial track: %+v", it)
	}
	p.markDone()
	p.opts.Opener = func(_ context.Context, _ string, jingle bool) (source.Stream, error) {
		if !jingle {
			t.Fatal("expected jingle")
		}
		return &fakeStream{data: bytes.Repeat([]byte{7}, 2*feedChunkBytes)}, nil
	}
	if err := p.Feed(context.Background(), &failWriter{failAt: 2}); err == nil {
		t.Fatal("expected interrupted jingle")
	}
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	p = New(h.lib, p.opts)
	if it := p.acquireNext(); it == nil || !it.Jingle || it.Frames != feedChunkBytes/source.BytesPerFrame {
		t.Fatalf("restored jingle = %+v", it)
	}
	p.markDone()
	if it := p.acquireNext(); it == nil || it.Rel != "b.mp3" || it.Frames != 0 {
		t.Fatalf("next after restored jingle = %+v", it)
	}
}

func TestCheckpointSurvivesUnavailableFolderAndRejectsReplacement(t *testing.T) {
	h, _ := interruptedPlayer(t, 0)
	dir := h.lib.Folder()
	if err := os.Rename(dir, dir+"-offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.lib.Rescan(); err == nil {
		t.Fatal("expected missing folder")
	}
	p := New(h.lib, h.player.opts)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var pcm bytes.Buffer
	err := p.FeedContinuous(ctx, &pcm, nil, func(fallback bool) {
		if !fallback {
			t.Error("expected fallback")
		}
		cancel()
	})
	if !errors.Is(err, context.Canceled) || !bytes.Equal(pcm.Bytes(), make([]byte, feedChunkBytes)) {
		t.Fatalf("expected paced silence and cancellation; got %d bytes, %v", pcm.Len(), err)
	}
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"-offline", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := h.lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	p = New(h.lib, h.player.opts)
	if it := p.acquireNext(); it == nil || it.Rel != "a.mp3" || it.Frames != feedChunkBytes/source.BytesPerFrame {
		t.Fatalf("recovered item = %+v", it)
	}

	// Replace the inode but retain the same name, size and mtime.
	track := filepath.Join(dir, "a.mp3")
	st, err := os.Stat(track)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, "replacement")
	writeFile(t, replacement, bytes.Repeat([]byte{9}, int(st.Size())))
	if err := os.Chtimes(replacement, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, track); err != nil {
		t.Fatal(err)
	}
	p = New(h.lib, h.player.opts)
	if it := p.acquireNext(); it == nil || it.Rel != "b.mp3" || it.Frames != 0 {
		t.Fatalf("replacement should not be sought; next = %+v", it)
	}
}

func TestCheckpointInvalidOrUnavailableDoesNotBlockPlayback(t *testing.T) {
	cases := map[string]func(*testing.T, string){
		"missing": func(*testing.T, string) {},
		"corrupt": func(t *testing.T, path string) { writeFile(t, path, []byte("{")) },
		"version": func(t *testing.T, path string) { writeFile(t, path, []byte(`{"version":999}`)) },
		"oversize": func(t *testing.T, path string) {
			writeFile(t, path, nil)
			if err := os.Truncate(path, checkpointLimit+1); err != nil {
				t.Fatal(err)
			}
		},
		"unsafe queue": func(t *testing.T, path string) {
			writeFile(t, path, []byte(fmt.Sprintf(`{"version":2,"rotation":{"program":%q,"pending":["../outside"]}}`, digest("program"))))
			if _, err := loadCheckpoint(path); err == nil {
				t.Fatal("accepted a path in the v2 queue")
			}
		},
		"unsafe item": func(t *testing.T, path string) {
			writeFile(t, path, []byte(`{"version":1,"current":{"slot":"../outside","frames":15}}`))
		},
		"fifo": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"unwritable": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, []string{"a.mp3"}, nil)
			opts := h.player.opts
			opts.StateFile = filepath.Join(h.dir, "state.json")
			prepare(t, opts.StateFile)
			h.player = New(h.lib, opts)
			if err := h.player.Checkpoint(); (err != nil) != (name == "unwritable") {
				t.Fatalf("checkpoint write = %v", err)
			}
			opened, _, err := h.runFeed(2, countWriter{})
			if strings.Join(opened, ",") != "a.mp3,a.mp3" || !errors.Is(err, context.Canceled) {
				t.Fatalf("initial state blocked playback: %v, %v", opened, err)
			}
		})
	}
}

func TestCheckpointConcurrentPlaybackReadersAndWriters(t *testing.T) {
	h, _ := interruptedPlayer(t, 0)
	p := New(h.lib, h.player.opts)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	errs := make(chan error, 6)
	var wg sync.WaitGroup
	for worker := 0; worker < 5; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if worker < 2 {
					if err := p.Checkpoint(); err != nil {
						errs <- err
						return
					}
				} else {
					p.State()
					c, err := loadCheckpoint(p.opts.StateFile)
					if err != nil || (c.Current != nil && c.Current.Slot != c.Last) || c.Last == "" || c.Next == "" {
						errs <- fmt.Errorf("torn snapshot: %+v, %v", c, err)
						return
					}
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	if err := p.Feed(ctx, countWriter{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
