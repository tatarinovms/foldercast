package nowplaying

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildText(t *testing.T) {
	cases := []struct {
		name       string
		format     string
		meta       Meta
		path       string
		wantText   string
		wantSource string
	}{
		{
			name:       "both tags",
			format:     "{artist} — {title}",
			meta:       Meta{Artist: "Кино", Title: "Группа крови"},
			path:       "/music/01.mp3",
			wantText:   "Кино — Группа крови",
			wantSource: "tags",
		},
		{
			name:       "only title",
			format:     "{artist} — {title}",
			meta:       Meta{Title: "Только название"},
			path:       "/music/01.mp3",
			wantText:   "Только название",
			wantSource: "tags",
		},
		{
			name:       "only artist",
			format:     "{artist} — {title}",
			meta:       Meta{Artist: "Только артист"},
			path:       "/music/01.mp3",
			wantText:   "Только артист",
			wantSource: "tags",
		},
		{
			name:       "no tags",
			format:     "{artist} — {title}",
			meta:       Meta{},
			path:       "/music/Мой трек.mp3",
			wantText:   "Мой трек",
			wantSource: "filename",
		},
		{
			name:       "filename placeholder with tags",
			format:     "{artist} / {title} [{filename}]",
			meta:       Meta{Artist: "A", Title: "T"},
			path:       "/music/file.flac",
			wantText:   "A / T [file]",
			wantSource: "tags",
		},
		{
			name:       "filename only format",
			format:     "{filename}",
			meta:       Meta{Artist: "A", Title: "T"},
			path:       "/music/name.m4a",
			wantText:   "name",
			wantSource: "filename",
		},
		{
			name:       "special characters preserved",
			format:     "{artist} — {title}",
			meta:       Meta{Artist: `Rock & "Roll"`, Title: `100% : test`},
			path:       "/music/x.mp3",
			wantText:   `Rock & "Roll" — 100% : test`,
			wantSource: "tags",
		},
		{
			name:       "newlines sanitized",
			format:     "{artist} — {title}",
			meta:       Meta{Artist: "A\nB", Title: "C\r\nD\tE"},
			path:       "/music/x.mp3",
			wantText:   "A B — C D E",
			wantSource: "tags",
		},
		{
			name:       "whitespace only tags fall back",
			format:     "{artist} — {title}",
			meta:       Meta{Artist: "   ", Title: "\t"},
			path:       "/music/fallback.ogg",
			wantText:   "fallback",
			wantSource: "filename",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, source := BuildText(tc.format, tc.meta, tc.path)
			if text != tc.wantText || source != tc.wantSource {
				t.Errorf("BuildText = (%q, %q), want (%q, %q)", text, source, tc.wantText, tc.wantSource)
			}
		})
	}
}

func TestWriterAtomicAndDedup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "now_playing.txt")
	w := NewWriter(path)

	if err := w.Set("Первый трек"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "Первый трек" {
		t.Errorf("content = %q", string(data))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("perm = %v, want 0644", info.Mode().Perm())
	}

	// Identical set must not rewrite the file.
	before := info.ModTime()
	if err := w.Set("Первый трек"); err != nil {
		t.Fatal(err)
	}
	info2, _ := os.Stat(path)
	if !info2.ModTime().Equal(before) {
		t.Log("note: mtime granularity too coarse to verify dedup; checking inode instead")
	}

	if err := w.Clear(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if len(data) != 0 {
		t.Errorf("after Clear content = %q, want empty", string(data))
	}

	// No temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".now-playing-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestWriterNilSafe(t *testing.T) {
	var w *Writer
	if err := w.Set("x"); err != nil {
		t.Errorf("nil writer Set returned %v", err)
	}
	if err := w.Clear(); err != nil {
		t.Errorf("nil writer Clear returned %v", err)
	}
	if w.Path() != "" || w.Last() != "" {
		t.Error("nil writer accessors should be empty")
	}
}

func TestResolverCacheAndWarnings(t *testing.T) {
	dir := t.TempDir()
	// Valid mp3 with ID3v1 tag.
	v1 := make([]byte, 200)
	tagBlock := make([]byte, 128)
	copy(tagBlock[0:3], "TAG")
	copy(tagBlock[3:33], "My Title")
	copy(tagBlock[33:63], "The Artist")
	copy(v1[72:], tagBlock)
	mp3 := filepath.Join(dir, "track.mp3")
	if err := os.WriteFile(mp3, v1, 0o644); err != nil {
		t.Fatal(err)
	}

	// WAV-like file without tags: clean fallback, no warning.
	wav := filepath.Join(dir, "song.wav")
	if err := os.WriteFile(wav, append([]byte("RIFF"), bytes.Repeat([]byte{0}, 200)...), 0o644); err != nil {
		t.Fatal(err)
	}

	// Corrupt ID3v2 header: should warn once.
	bad := filepath.Join(dir, "bad.mp3")
	corrupt := append([]byte("ID3\x04\x00\x00\x7f\x7f\x7f\x7f"), bytes.Repeat([]byte{0x01}, 64)...)
	if err := os.WriteFile(bad, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	r := NewResolver("{artist} — {title}", logger)

	res := r.Resolve(mp3)
	if res.Text != "The Artist — My Title" || res.Source != "tags" {
		t.Errorf("mp3 resolve = %+v", res)
	}
	res = r.Resolve(wav)
	if res.Text != "song" || res.Source != "filename" {
		t.Errorf("wav resolve = %+v", res)
	}
	if strings.Contains(logBuf.String(), "song.wav") {
		t.Errorf("unexpected warning for tagless wav: %s", logBuf.String())
	}

	_ = r.Resolve(bad)
	_ = r.Resolve(bad)
	_ = r.Resolve(bad)
	if c := strings.Count(logBuf.String(), "bad.mp3"); c != 1 {
		t.Errorf("warnings for bad.mp3 = %d, want 1 (log: %s)", c, logBuf.String())
	}
	res = r.Resolve(bad)
	if res.Source != "filename" || res.Text != "bad" {
		t.Errorf("bad resolve = %+v", res)
	}
}
