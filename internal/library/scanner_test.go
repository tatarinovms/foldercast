package library

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var testExts = []string{".mp3", ".flac", ".ogg", ".wav", ".m4a"}

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func rels(tracks []Track) []string {
	out := make([]string, len(tracks))
	for i, t := range tracks {
		out[i] = t.Rel
	}
	return out
}

func TestScanNonRecursive(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "b.mp3"), 10)
	writeFile(t, filepath.Join(root, "A.MP3"), 10)
	writeFile(t, filepath.Join(root, "notes.txt"), 10)
	writeFile(t, filepath.Join(root, "empty.mp3"), 0)
	writeFile(t, filepath.Join(root, "sub", "c.mp3"), 10)
	writeFile(t, filepath.Join(root, ".hidden", "d.mp3"), 10)
	if err := os.Symlink(filepath.Join(root, "b.mp3"), filepath.Join(root, "link.mp3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}

	out, err := Scan(root, Options{Extensions: testExts, Recursive: false})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	got := strings.Join(rels(out.Tracks), ",")
	if got != "A.MP3,b.mp3" {
		t.Errorf("tracks = %q, want \"A.MP3,b.mp3\"", got)
	}
	if out.SkippedSubdirs != 2 {
		t.Errorf("SkippedSubdirs = %d, want 2 (sub and .hidden)", out.SkippedSubdirs)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "empty.mp3") {
		t.Errorf("warnings = %v, want one about empty.mp3", out.Warnings)
	}
}

func TestScanRecursive(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "b.mp3"), 10)
	writeFile(t, filepath.Join(root, "a.mp3"), 10)
	writeFile(t, filepath.Join(root, "sub", "c.ogg"), 10)
	writeFile(t, filepath.Join(root, "Музыка", "Песня.flac"), 10)
	writeFile(t, filepath.Join(root, "sub", "nested", "d.wav"), 10)
	writeFile(t, filepath.Join(root, ".hidden", "e.mp3"), 10)
	writeFile(t, filepath.Join(root, "sub", ".hiddensub", "f.mp3"), 10)
	if err := os.Symlink(root, filepath.Join(root, "sub", "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a.mp3"), filepath.Join(root, "sub", "link.mp3")); err != nil {
		t.Fatal(err)
	}

	out, err := Scan(root, Options{Extensions: testExts, Recursive: true})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	got := rels(out.Tracks)
	want := []string{
		"a.mp3",
		"b.mp3",
		"sub/c.ogg",
		filepath.Join("sub", "nested", "d.wav"),
		filepath.Join("Музыка", "Песня.flac"),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("tracks = %v, want %v", got, want)
	}
	for _, tr := range out.Tracks {
		if strings.Contains(tr.Rel, ".hidden") {
			t.Errorf("hidden directory leaked into playlist: %s", tr.Rel)
		}
	}
}

func TestScanSymlinkOnlyRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	writeFile(t, filepath.Join(real, "a.mp3"), 10)
	writeFile(t, filepath.Join(base, "outside.mp3"), 10)
	link := filepath.Join(real, "outside-link.mp3")
	if err := os.Symlink(filepath.Join(base, "outside.mp3"), link); err != nil {
		t.Fatal(err)
	}
	out, err := Scan(real, Options{Extensions: testExts, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Tracks) != 1 || out.Tracks[0].Rel != "a.mp3" {
		t.Errorf("tracks = %v, want only a.mp3", rels(out.Tracks))
	}
}

func TestScanPermissionDeniedSubdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, chmod 000 does not block access")
	}
	if runtime.GOOS == "windows" {
		t.Skip("chmod semantics differ on windows")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), 10)
	secret := filepath.Join(root, "secret")
	writeFile(t, filepath.Join(secret, "b.mp3"), 10)
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o755) })

	out, err := Scan(root, Options{Extensions: testExts, Recursive: true})
	if err != nil {
		t.Fatalf("Scan must not fail on unreadable subdir: %v", err)
	}
	got := rels(out.Tracks)
	if len(got) != 1 || got[0] != "a.mp3" {
		t.Errorf("tracks = %v, want [a.mp3]", got)
	}
	found := false
	for _, w := range out.Warnings {
		if strings.Contains(w, "cannot read directory") && strings.Contains(w, "secret") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected permission warning about secret dir, got %v", out.Warnings)
	}
}

func TestScanBadRoot(t *testing.T) {
	if _, err := Scan(filepath.Join(t.TempDir(), "missing"), Options{Extensions: testExts}); err == nil {
		t.Error("expected error for missing root")
	}
	file := filepath.Join(t.TempDir(), "file.mp3")
	writeFile(t, file, 10)
	if _, err := Scan(file, Options{Extensions: testExts}); err == nil {
		t.Error("expected error when root is a file")
	}
}

func TestScanProbeFiltersBroken(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "good.mp3"), 10)
	writeFile(t, filepath.Join(root, "broken.mp3"), 20)
	probe := func(path string, size int64, _ time.Time) error {
		if strings.Contains(path, "broken") {
			return errors.New("invalid data found when processing input")
		}
		return nil
	}
	out, err := Scan(root, Options{Extensions: testExts, Probe: probe})
	if err != nil {
		t.Fatal(err)
	}
	if got := rels(out.Tracks); len(got) != 1 || got[0] != "good.mp3" {
		t.Errorf("tracks = %v", got)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "broken.mp3") {
		t.Errorf("warnings = %v", out.Warnings)
	}
}
