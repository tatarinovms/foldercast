// Package nowplaying reads audio tags and manages the atomic text file that
// FFmpeg's drawtext filter displays on the video stream.
package nowplaying

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"folder-radio/internal/source"

	"github.com/dhowden/tag"
)

// Meta holds the display-relevant tags of a track.
type Meta struct {
	Artist string
	Title  string
}

// ReadMeta opens path read-only just long enough to read its metadata tags.
func ReadMeta(path string) (Meta, error) {
	f, err := source.OpenLocalMedia(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return Meta{}, err
	}
	return Meta{
		Artist: strings.TrimSpace(m.Artist()),
		Title:  strings.TrimSpace(m.Title()),
	}, nil
}

// sanitize makes text safe for a single drawtext line: line breaks and control
// characters are replaced with spaces.
func sanitize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f {
			r = ' '
		}
		if r == ' ' || r == '\u00a0' {
			if lastSpace || b.Len() == 0 {
				continue
			}
			lastSpace = true
			b.WriteByte(' ')
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func nameFromPath(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// BuildText builds the now-playing string and its source.
//
// Priority:
//  1. artist/title tags formatted by format ({artist}, {title}, {filename});
//  2. if only one of artist/title is present, that value is shown;
//  3. without tags (or with empty tags) the file name without extension.
//
// Source is "tags" when tag values contributed to the text, "filename"
// otherwise.
func BuildText(format string, meta Meta, path string) (text, source string) {
	artist := sanitize(meta.Artist)
	title := sanitize(meta.Title)
	name := sanitize(nameFromPath(path))

	if artist == "" && title == "" {
		return name, "filename"
	}
	usesTags := strings.Contains(format, "{artist}") || strings.Contains(format, "{title}")
	if !usesTags {
		t := strings.NewReplacer("{filename}", name).Replace(format)
		t = sanitize(t)
		if t == "" {
			return name, "filename"
		}
		return t, "filename"
	}
	switch {
	case artist == "":
		if title != "" {
			return title, "tags"
		}
		return name, "filename"
	case title == "":
		return artist, "tags"
	}
	t := strings.NewReplacer(
		"{artist}", artist,
		"{title}", title,
		"{filename}", name,
	).Replace(format)
	t = sanitize(t)
	if t == "" {
		return name, "filename"
	}
	return t, "tags"
}

// Result is the resolved now-playing text for one file.
type Result struct {
	Text   string `json:"text"`
	Source string `json:"source"`
	Artist string `json:"-"`
	Title  string `json:"-"`
}

// Resolver resolves now-playing text for track paths with an in-memory cache
// and logs tag read problems only once per file.
type Resolver struct {
	format string
	logger *slog.Logger

	mu     sync.Mutex
	cache  map[string]Result
	warned map[string]bool
}

// NewResolver creates a Resolver using format (e.g. "{artist} — {title}").
func NewResolver(format string, logger *slog.Logger) *Resolver {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if format == "" {
		format = "{artist} — {title}"
	}
	return &Resolver{
		format: format,
		logger: logger,
		cache:  make(map[string]Result),
		warned: make(map[string]bool),
	}
}

// Resolve returns the now-playing text for path. Broken tags fall back to the
// file name; a warning is logged at most once per file.
func (r *Resolver) Resolve(path string) Result {
	r.mu.Lock()
	if res, ok := r.cache[path]; ok {
		r.mu.Unlock()
		return res
	}
	r.mu.Unlock()

	meta, err := ReadMeta(path)
	var res Result
	if err != nil {
		// ErrNoTagsFound and io.EOF (files too short to carry tags, e.g. WAV)
		// are normal and not worth a warning.
		if !errors.Is(err, tag.ErrNoTagsFound) && !errors.Is(err, io.EOF) {
			r.warnOnce(path, err)
		}
		name := sanitize(nameFromPath(path))
		res = Result{Text: name, Source: "filename", Title: name}
	} else {
		text, source := BuildText(r.format, meta, path)
		title := sanitize(meta.Title)
		if title == "" {
			title = sanitize(nameFromPath(path))
		}
		res = Result{Text: text, Source: source, Artist: sanitize(meta.Artist), Title: title}
	}

	r.mu.Lock()
	r.cache[path] = res
	r.mu.Unlock()
	return res
}

// Forget removes a cached result (e.g. after a file changed on disk).
func (r *Resolver) Forget(path string) {
	r.mu.Lock()
	delete(r.cache, path)
	delete(r.warned, path)
	r.mu.Unlock()
}

func (r *Resolver) warnOnce(path string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warned[path] {
		return
	}
	r.warned[path] = true
	r.logger.Warn("failed to read audio tags; falling back to file name", "path", path, "error", err)
}

// WriteAtomic writes text to path via a temporary file in the same directory
// followed by rename, so readers (FFmpeg drawtext reload=1) never observe a
// partially written file.
func WriteAtomic(path, text string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".now-playing-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.WriteString(text); err != nil {
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}

// Writer atomically maintains the now-playing text file. It is safe for
// concurrent use and nil-safe: a nil Writer ignores all calls.
type Writer struct {
	path string

	mu          sync.Mutex
	last        string
	initialized bool
}

// NewWriter creates a Writer for path.
func NewWriter(path string) *Writer {
	return &Writer{path: path}
}

// Path returns the managed file path.
func (w *Writer) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// Set writes text to the now-playing file. Repeated identical values are
// skipped. An empty string clears the text (drawtext then draws nothing).
func (w *Writer) Set(text string) error {
	if w == nil {
		return nil
	}
	text = sanitize(text)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.initialized && w.last == text {
		return nil
	}
	if err := WriteAtomic(w.path, text); err != nil {
		return err
	}
	w.last = text
	w.initialized = true
	return nil
}

// Clear sets the now-playing file to an empty string.
func (w *Writer) Clear() error {
	return w.Set("")
}

// Last returns the last successfully written text.
func (w *Writer) Last() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last
}
