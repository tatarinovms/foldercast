// Package library scans the music folder, validates audio files and maintains
// the thread-safe playlist snapshot used by the player.
package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Track describes one audio file in the playlist.
type Track struct {
	Path    string    `json:"path"`
	Rel     string    `json:"rel"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"-"`
	Folder  string    `json:"-"` // empty for the legacy root
	Artist  string    `json:"-"`
}

// ProbeFunc validates that an audio file is decodable. Returning an error
// excludes the file from the playlist.
type ProbeFunc func(path string, size int64, modTime time.Time) error

// ContextProbeFunc is the cancellable form of ProbeFunc.
type ContextProbeFunc func(ctx context.Context, path string, size int64, modTime time.Time) error

// Options controls a directory scan.
type Options struct {
	Extensions   []string
	Recursive    bool
	Shuffle      bool
	Probe        ProbeFunc
	ProbeContext ContextProbeFunc         // preferred when set
	ReadArtist   func(path string) string // optional, cached by Library
}

// Outcome is the result of a single directory scan.
type Outcome struct {
	Tracks         []Track
	SkippedSubdirs int
	Warnings       []string
}

// FFprobeProber returns a ProbeFunc backed by ffprobe. It checks that the file
// has at least one audio stream.
func FFprobeProber(ffprobe string, timeout time.Duration) func(path string) error {
	return func(path string) error {
		return probeWithFFprobe(context.Background(), ffprobe, timeout, path, "a:0", "stream=codec_type")
	}
}

// FFprobeContextProber ties the decoder check to both the rescan and timeout.
func FFprobeContextProber(ffprobe string, timeout time.Duration) ContextProbeFunc {
	return func(ctx context.Context, path string, _ int64, _ time.Time) error {
		return probeWithFFprobe(ctx, ffprobe, timeout, path, "a:0", "stream=codec_type")
	}
}

// FFprobeImageProber returns a validator for image files: it checks that the
// file has a video stream with a known codec.
func FFprobeImageProber(ffprobe string, timeout time.Duration) func(path string) error {
	return func(path string) error {
		return probeWithFFprobe(context.Background(), ffprobe, timeout, path, "v:0", "stream=codec_name")
	}
}

func probeWithFFprobe(ctx context.Context, ffprobe string, timeout time.Duration, path, stream, entries string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffprobe,
		"-v", "error", "-protocol_whitelist", "file,pipe",
		"-select_streams", stream,
		"-show_entries", entries,
		"-of", "csv=p=0",
		path,
	)
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("ffprobe timed out after %s", timeout)
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			msg := strings.TrimSpace(string(ee.Stderr))
			if nl := strings.IndexByte(msg, '\n'); nl > 0 {
				msg = msg[:nl]
			}
			return fmt.Errorf("ffprobe: %s", msg)
		}
		return fmt.Errorf("ffprobe: %w", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		return errors.New("no matching stream found")
	}
	return nil
}

// Scan walks root and returns the matching audio files sorted by relative path.
//
// Rules:
//   - extensions are matched case-insensitively;
//   - symbolic links (both file and directory links) are never followed nor
//     included;
//   - hidden directories (name starting with '.') are skipped;
//   - with Recursive=false only files directly inside root are considered and
//     the number of skipped subdirectories is reported;
//   - unreadable subdirectories produce a warning and do not abort the scan;
//   - files with size <= 0 and files rejected by Probe are skipped with a
//     warning.
//
// Scan returns a non-nil error only when the root directory itself is missing
// or unreadable.
func Scan(root string, opts Options) (Outcome, error) {
	return ScanContext(context.Background(), root, opts)
}

// ScanContext stops between filesystem entries and can cancel context-aware probes.
func ScanContext(ctx context.Context, root string, opts Options) (Outcome, error) {
	var out Outcome
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	st, err := os.Stat(root)
	if err != nil {
		return out, fmt.Errorf("folder %q: %w", root, err)
	}
	if !st.IsDir() {
		return out, fmt.Errorf("folder %q is not a directory", root)
	}
	// Root must be readable too; nested ReadDir errors only warn.
	entries, err := os.ReadDir(root)
	if err != nil {
		return out, fmt.Errorf("folder %q: %w", root, err)
	}

	exts := make(map[string]bool, len(opts.Extensions))
	for _, e := range opts.Extensions {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		exts[e] = true
	}

	processFile := func(path, rel string, info os.FileInfo) {
		if info.Size() <= 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("empty file skipped: %s", rel))
			return
		}
		var probeErr error
		if opts.ProbeContext != nil {
			probeErr = opts.ProbeContext(ctx, path, info.Size(), info.ModTime())
		} else if opts.Probe != nil {
			probeErr = opts.Probe(path, info.Size(), info.ModTime())
		}
		if probeErr != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("broken file skipped: %s: %v", rel, probeErr))
			return
		}
		out.Tracks = append(out.Tracks, Track{
			Path:    path,
			Rel:     rel,
			Size:    info.Size(),
			ModTime: info.ModTime(),
		})
	}

	var walk func(dir, relDir string, entries []os.DirEntry)
	walk = func(dir, relDir string, entries []os.DirEntry) {
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 {
				// Never follow or include symlinks.
				continue
			}
			if entry.IsDir() {
				if !opts.Recursive {
					out.SkippedSubdirs++
					continue
				}
				if strings.HasPrefix(name, ".") {
					continue
				}
				sub := filepath.Join(dir, name)
				subRel := filepath.Join(relDir, name)
				subEntries, err := os.ReadDir(sub)
				if err != nil {
					out.Warnings = append(out.Warnings, fmt.Sprintf("cannot read directory %s: %v", subRel, err))
					continue
				}
				walk(sub, subRel, subEntries)
				continue
			}
			if !entry.Type().IsRegular() {
				continue
			}
			if !exts[strings.ToLower(filepath.Ext(name))] {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("cannot stat %s: %v", filepath.Join(relDir, name), err))
				continue
			}
			processFile(filepath.Join(dir, name), filepath.Join(relDir, name), info)
		}
	}

	walk(root, "", entries)
	if ctx.Err() != nil {
		return Outcome{}, ctx.Err()
	}

	sort.SliceStable(out.Tracks, func(i, j int) bool { return out.Tracks[i].Rel < out.Tracks[j].Rel })
	return out, nil
}
