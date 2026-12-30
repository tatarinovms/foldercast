package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestLib(folder string, probe ProbeFunc) *Library {
	return New(folder, Options{Extensions: testExts, Recursive: true, Probe: probe})
}

func TestRescanCancellationKeepsSnapshotAndDoesNotCacheFailure(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), 10)
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lib := New(root, Options{Extensions: testExts, ProbeContext: func(probeCtx context.Context, path string, _ int64, _ time.Time) error {
		if filepath.Base(path) == "b.mp3" && probeCtx == ctx {
			close(started)
			<-probeCtx.Done()
			return probeCtx.Err()
		}
		return nil
	}})
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "b.mp3"), 10)
	done := make(chan error, 1)
	go func() { _, err := lib.RescanContext(ctx); done <- err }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("rescan never entered probe")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || lib.Size() != 1 {
			t.Fatalf("canceled rescan: %v, snapshot len=%d", err, lib.Size())
		}
	case <-time.After(time.Second):
		t.Fatal("canceled rescan did not finish")
	}
	if _, err := lib.Rescan(); err != nil || lib.Size() != 2 {
		t.Fatalf("recovery rescan: %v, snapshot len=%d", err, lib.Size())
	}
}

func TestRescanAddRemove(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), 10)
	writeFile(t, filepath.Join(root, "b.mp3"), 10)

	lib := newTestLib(root, nil)
	diff, err := lib.Rescan()
	if err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if !diff.Changed || len(diff.Added) != 2 || len(diff.Removed) != 0 {
		t.Fatalf("first rescan diff = %+v", diff)
	}
	if lib.Size() != 2 {
		t.Fatalf("Size = %d", lib.Size())
	}
	snap1 := lib.Snapshot()
	if snap1[0].Rel != "a.mp3" || snap1[1].Rel != "b.mp3" {
		t.Errorf("order = %v", rels(snap1))
	}
	if lib.LastRescan().IsZero() {
		t.Error("LastRescan is zero")
	}

	// Unchanged rescan keeps the very same snapshot slice.
	snapBefore := lib.Snapshot()
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if diff.Changed || len(diff.Added) != 0 || len(diff.Removed) != 0 {
		t.Errorf("unchanged rescan diff = %+v", diff)
	}
	if &lib.Snapshot()[0] != &snapBefore[0] {
		t.Error("snapshot was replaced without changes")
	}

	// Add a file.
	writeFile(t, filepath.Join(root, "c.mp3"), 10)
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if !diff.Changed || len(diff.Added) != 1 || diff.Added[0].Rel != "c.mp3" || len(diff.Removed) != 0 {
		t.Errorf("add diff = %+v", diff)
	}
	if lib.Size() != 3 {
		t.Errorf("Size = %d, want 3", lib.Size())
	}

	// Remove a file.
	if err := os.Remove(filepath.Join(root, "a.mp3")); err != nil {
		t.Fatal(err)
	}
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if !diff.Changed || len(diff.Added) != 0 || len(diff.Removed) != 1 || diff.Removed[0].Rel != "a.mp3" {
		t.Errorf("remove diff = %+v", diff)
	}
	if got := rels(lib.Snapshot()); strings.Join(got, ",") != "b.mp3,c.mp3" {
		t.Errorf("snapshot = %v", got)
	}

	// Remove everything.
	_ = os.Remove(filepath.Join(root, "b.mp3"))
	_ = os.Remove(filepath.Join(root, "c.mp3"))
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if !diff.Changed || len(diff.Removed) != 2 || lib.Size() != 0 {
		t.Errorf("empty diff = %+v size=%d", diff, lib.Size())
	}
}

func TestRescanModifiedFile(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.mp3")
	writeFile(t, p, 10)
	lib := newTestLib(root, nil)
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, 25)
	diff, err := lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if len(diff.Added) != 1 || len(diff.Removed) != 1 || !diff.Changed {
		t.Errorf("modified diff = %+v", diff)
	}
}

func TestRescanMissingFolderClearsPlaylist(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), 10)
	lib := newTestLib(root, nil)
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	diff, err := lib.Rescan()
	if err == nil {
		t.Fatal("expected error for deleted folder")
	}
	if !diff.Changed || len(diff.Removed) != 1 {
		t.Errorf("diff = %+v", diff)
	}
	if lib.Size() != 0 {
		t.Errorf("Size = %d, want 0", lib.Size())
	}
	// Folder comes back.
	writeFile(t, filepath.Join(root, "new.mp3"), 10)
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatalf("rescan after folder recreated: %v", err)
	}
	if len(diff.Added) != 1 || diff.Added[0].Rel != "new.mp3" {
		t.Errorf("diff = %+v", diff)
	}
}

func TestRescanEmptyFolderConfig(t *testing.T) {
	lib := newTestLib("", nil)
	diff, err := lib.Rescan()
	if err != nil {
		t.Fatalf("Rescan: %v", err)
	}
	if diff.Changed || lib.Size() != 0 {
		t.Errorf("diff = %+v", diff)
	}
}

func TestRescanProbeCache(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a.mp3")
	writeFile(t, p, 10)
	var calls atomic.Int32
	probe := func(path string, size int64, _ time.Time) error {
		calls.Add(1)
		return nil
	}
	lib := newTestLib(root, probe)
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Errorf("probe calls = %d, want 1 (cached)", calls.Load())
	}
	writeFile(t, p, 30)
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("probe calls = %d, want 2 after modification", calls.Load())
	}
}

func TestRescanBrokenFileExcludedAndWarnedOnce(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "good.mp3"), 10)
	writeFile(t, filepath.Join(root, "broken.mp3"), 30)
	writeFile(t, filepath.Join(root, "zero.mp3"), 0)
	probe := func(path string, _ int64, _ time.Time) error {
		if strings.Contains(path, "broken") {
			return errors.New("corrupt")
		}
		return nil
	}
	lib := newTestLib(root, probe)
	diff, err := lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if lib.Size() != 1 {
		t.Errorf("Size = %d, want 1", lib.Size())
	}
	if len(diff.Warnings) != 2 {
		t.Errorf("warnings = %v, want 2", diff.Warnings)
	}
	diff, err = lib.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if len(diff.Warnings) != 0 {
		t.Errorf("warnings on second rescan = %v, want none (dedup)", diff.Warnings)
	}
}

func TestRescanShuffle(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.mp3", "b.mp3", "c.mp3"} {
		writeFile(t, filepath.Join(root, n), 10)
	}
	lib := New(root, Options{Extensions: testExts, Recursive: true, Shuffle: true})
	lib.Shuffle = func(n int, swap func(i, j int)) {
		for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
			swap(i, j)
		}
	}
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	got := rels(lib.Snapshot())
	if strings.Join(got, ",") != "c.mp3,b.mp3,a.mp3" {
		t.Errorf("shuffled order = %v", got)
	}
	// Unchanged rescan keeps shuffled order.
	if _, err := lib.Rescan(); err != nil {
		t.Fatal(err)
	}
	if got2 := rels(lib.Snapshot()); strings.Join(got2, ",") != strings.Join(got, ",") {
		t.Errorf("order changed on unchanged rescan: %v", got2)
	}
}
