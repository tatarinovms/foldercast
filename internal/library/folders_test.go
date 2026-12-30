package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNamedFoldersPartialFailureAndArtistCache(t *testing.T) {
	dir := t.TempDir()
	legacy, night := filepath.Join(dir, "legacy"), filepath.Join(dir, "night")
	for _, folder := range []string{legacy, night} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "same.wav"), []byte("synthetic fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	lib := NewFolders(legacy, map[string]string{"night": night}, Options{
		Extensions: []string{"wav"},
		ReadArtist: func(path string) string { reads++; return filepath.Base(filepath.Dir(path)) },
	})
	diff, err := lib.Rescan()
	if err != nil || len(diff.Added) != 2 || reads != 2 {
		t.Fatalf("initial scan: %+v, %v; artist reads = %d", diff, err, reads)
	}
	snap := lib.Snapshot()
	if snap[0].Rel != "same.wav" || snap[0].Folder != "" || snap[0].Artist != "legacy" ||
		snap[1].Rel != filepath.Join("night", "same.wav") || snap[1].Folder != "night" || snap[1].Artist != "night" {
		t.Fatalf("folder identities: %+v", snap)
	}
	if err := os.Rename(night, night+"-offline"); err != nil {
		t.Fatal(err)
	}
	diff, err = lib.Rescan()
	if err != nil || lib.Size() != 1 || len(diff.Removed) != 1 || len(diff.Warnings) != 1 {
		t.Fatalf("partial failure: %+v, %v, size=%d", diff, err, lib.Size())
	}
	if diff, err = lib.Rescan(); err != nil || diff.Changed || len(diff.Warnings) != 0 || reads != 2 {
		t.Fatalf("unchanged partial failure: %+v, %v; artist reads = %d", diff, err, reads)
	}
	if err := os.Rename(night+"-offline", night); err != nil {
		t.Fatal(err)
	}
	if diff, err = lib.Rescan(); err != nil || len(diff.Added) != 1 || reads != 3 {
		t.Fatalf("recovered root: %+v, %v; artist reads = %d", diff, err, reads)
	}
}
