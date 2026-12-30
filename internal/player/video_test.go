package player

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"folder-radio/internal/source"
)

func TestVideoCommitRejectsSkippedAndRepeatedAttempt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "track.wav")
	if err := os.WriteFile(path, []byte("synthetic fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(nil, Options{})
	it := newItem(path, "track.wav", false)
	it.Frames = 2 * source.SampleRate // resumed attempt
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	p.beginItem(*it, false, cancel)
	old := p.VideoPlayback()
	if old.Attempt == 0 || old.Position != 2 {
		t.Fatalf("initial video snapshot: attempt %d, position %.3f", old.Attempt, old.Position)
	}
	if !p.Skip() || p.VideoPlayback().Attempt != 0 {
		t.Fatal("skip did not invalidate the attempt before decoder exit")
	}
	commit := func(id uint64, want bool) {
		t.Helper()
		called := false
		ok, err := p.CommitVideo(id, func() error { called = true; return nil })
		if ok != want || called != want || err != nil {
			t.Fatalf("attempt %d: committed %t, called %t, err %v; want %t", id, ok, called, err, want)
		}
	}
	commit(old.Attempt, false) // a frame staged just before Skip cannot rename
	commit(0, true)
	p.finishAttempt(ctx, cancel)
	_, nextCancel := context.WithCancelCause(context.Background())
	defer nextCancel(nil)
	it.Frames = 0
	p.beginItem(*it, false, nextCancel) // same file/slot, different playback
	current := p.VideoPlayback()
	if current.Attempt == old.Attempt || current.Position != 0 {
		t.Fatalf("repeated track: attempt %d, position %.3f", current.Attempt, current.Position)
	}
	commit(old.Attempt, false)
	commit(current.Attempt, true)

	replacement := path + ".replacement"
	if err := os.WriteFile(replacement, []byte("different contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if f, err := current.Open(); err == nil {
		_ = f.Close()
		t.Fatal("metadata opened a replacement at the same path")
	}
}
