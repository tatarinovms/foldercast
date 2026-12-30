package library

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Diff describes changes between two playlist snapshots.
type Diff struct {
	Added          []Track
	Removed        []Track
	Changed        bool
	Warnings       []string
	SkippedSubdirs int
}

// Library owns the music folder configuration and the current playlist
// snapshot. The snapshot slice is never mutated in place: a rescan replaces it
// atomically under a write lock, so readers using Snapshot never observe
// intermediate states.
type Library struct {
	folder  string
	folders []folderRoot
	opts    Options
	scanMu  sync.Mutex

	mu         sync.RWMutex
	snapshot   []Track
	lastRescan time.Time

	probeMu    sync.Mutex
	probeCache map[string]probeCacheEntry
	probeSeen  map[string]bool

	warnMu sync.Mutex
	warned map[string]struct{}

	// Shuffle is injectable for deterministic tests; defaults to rand.Shuffle.
	Shuffle func(n int, swap func(i, j int))
}

type probeCacheEntry struct {
	size    int64
	modTime time.Time
	errText string
	artist  string
}

type folderRoot struct{ name, path string }

// New creates a Library for folder. A folder unreadable on Rescan yields an
// error and an empty snapshot (the service falls back to fallback mode).
func New(folder string, opts Options) *Library {
	return NewFolders(folder, nil, opts)
}

// NewFolders scans the legacy root first, then named roots in name order.
func NewFolders(legacy string, named map[string]string, opts Options) *Library {
	folders := make([]folderRoot, 0, len(named)+1)
	if legacy != "" {
		folders = append(folders, folderRoot{path: legacy})
	}
	for name, path := range named {
		folders = append(folders, folderRoot{name, path})
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].name < folders[j].name })
	return &Library{
		folder:     legacy,
		folders:    folders,
		opts:       opts,
		probeCache: make(map[string]probeCacheEntry),
		warned:     make(map[string]struct{}),
		Shuffle:    rand.Shuffle,
	}
}

// Folder returns the configured music folder (may be empty).
func (l *Library) Folder() string { return l.folder }

// Snapshot returns the current playlist. The returned slice must not be
// modified by callers; it is replaced as a whole on rescan.
func (l *Library) Snapshot() []Track {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.snapshot
}

// Size returns the number of tracks in the current snapshot.
func (l *Library) Size() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.snapshot)
}

// LastRescan returns the time of the last rescan attempt.
func (l *Library) LastRescan() time.Time {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastRescan
}

func (l *Library) cachedProbe(ctx context.Context, path string, size int64, mtime time.Time) error {
	l.probeMu.Lock()
	if l.probeSeen == nil {
		l.probeSeen = make(map[string]bool)
	}
	l.probeSeen[path] = true
	if entry, ok := l.probeCache[path]; ok && entry.size == size && entry.modTime.Equal(mtime) {
		l.probeMu.Unlock()
		if entry.errText != "" {
			return errors.New(entry.errText)
		}
		return nil
	}
	l.probeMu.Unlock()

	var err error
	if l.opts.ProbeContext != nil {
		err = l.opts.ProbeContext(ctx, path, size, mtime)
	} else if l.opts.Probe != nil {
		err = l.opts.Probe(path, size, mtime)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	errText := ""
	if err != nil {
		errText = err.Error()
	}

	var artist string
	if err == nil && l.opts.ReadArtist != nil {
		artist = l.opts.ReadArtist(path)
	}
	l.probeMu.Lock()
	l.probeCache[path] = probeCacheEntry{size: size, modTime: mtime, errText: errText, artist: artist}
	l.probeMu.Unlock()
	if err != nil {
		return errors.New(errText)
	}
	return nil
}

func (l *Library) filterWarnings(all []string) []string {
	l.warnMu.Lock()
	defer l.warnMu.Unlock()
	current := make(map[string]struct{}, len(all))
	for _, w := range all {
		current[w] = struct{}{}
	}
	// Forget warnings that disappeared so they are logged again if the
	// condition returns later.
	for w := range l.warned {
		if _, ok := current[w]; !ok {
			delete(l.warned, w)
		}
	}
	var fresh []string
	for _, w := range all {
		if _, seen := l.warned[w]; seen {
			continue
		}
		l.warned[w] = struct{}{}
		fresh = append(fresh, w)
	}
	return fresh
}

func (l *Library) resetProbeSeen() {
	l.probeMu.Lock()
	l.probeSeen = make(map[string]bool)
	l.probeMu.Unlock()
}

func (l *Library) pruneProbeCache() {
	l.probeMu.Lock()
	defer l.probeMu.Unlock()
	for path := range l.probeCache {
		if !l.probeSeen[path] {
			delete(l.probeCache, path)
		}
	}
}

// Rescan rescans the music folder, validates new or modified files (using a
// per path+size+mtime probe cache), atomically replaces the playlist snapshot
// and reports the diff. Warnings are deduplicated: each distinct warning is
// returned only once until the condition disappears.
func (l *Library) Rescan() (Diff, error) {
	return l.RescanContext(context.Background())
}

// RescanContext leaves the last published snapshot intact on cancellation.
func (l *Library) RescanContext(ctx context.Context) (Diff, error) {
	l.scanMu.Lock()
	defer l.scanMu.Unlock()
	if ctx.Err() != nil {
		return Diff{}, ctx.Err()
	}
	now := time.Now()
	if len(l.folders) == 0 {
		l.mu.Lock()
		l.lastRescan = now
		l.mu.Unlock()
		return Diff{}, nil
	}

	l.resetProbeSeen()
	var newTracks []Track
	var warnings []string
	var scanErrors []error
	var skipped int
	for _, root := range l.folders {
		out, err := ScanContext(ctx, root.path, Options{
			Extensions:   l.opts.Extensions,
			Recursive:    l.opts.Recursive,
			ProbeContext: l.cachedProbe,
		})
		if ctx.Err() != nil {
			return Diff{}, ctx.Err()
		}
		if err != nil {
			scanErrors = append(scanErrors, err)
			continue
		}
		for _, w := range out.Warnings {
			if root.name != "" {
				w = fmt.Sprintf("%s: %s", root.name, w)
			}
			warnings = append(warnings, w)
		}
		skipped += out.SkippedSubdirs
		l.probeMu.Lock()
		for _, t := range out.Tracks {
			t.Artist = l.probeCache[t.Path].artist
			t.Folder = root.name
			if root.name != "" {
				t.Rel = filepath.Join(root.name, t.Rel)
			}
			newTracks = append(newTracks, t)
		}
		l.probeMu.Unlock()
	}
	var err error
	if len(scanErrors) == len(l.folders) {
		err = errors.Join(scanErrors...)
	} else {
		for _, scanErr := range scanErrors {
			warnings = append(warnings, scanErr.Error())
		}
		l.pruneProbeCache()
	}
	warnings = l.filterWarnings(warnings)

	l.mu.Lock()
	old := l.snapshot
	var diff Diff
	if err != nil {
		// Folder unreadable/missing: playlist becomes empty so the service
		// drops to fallback mode.
		diff.Changed = len(old) > 0
		diff.Removed = append([]Track(nil), old...)
		l.snapshot = nil
	} else {
		added, removed := diffTracks(old, newTracks)
		diff.Added = added
		diff.Removed = removed
		diff.Changed = len(added) > 0 || len(removed) > 0
		if diff.Changed {
			if l.opts.Shuffle && l.Shuffle != nil && len(newTracks) > 1 {
				l.Shuffle(len(newTracks), func(i, j int) { newTracks[i], newTracks[j] = newTracks[j], newTracks[i] })
			}
			l.snapshot = newTracks
		}
	}
	l.lastRescan = now
	l.mu.Unlock()

	diff.Warnings = warnings
	diff.SkippedSubdirs = skipped
	return diff, err
}

// diffTracks compares old and new snapshots by path, size and mtime.
func diffTracks(old, new []Track) (added, removed []Track) {
	oldByPath := make(map[string]Track, len(old))
	for _, t := range old {
		oldByPath[t.Path] = t
	}
	newByPath := make(map[string]Track, len(new))
	for _, t := range new {
		newByPath[t.Path] = t
	}
	for _, t := range new {
		o, ok := oldByPath[t.Path]
		if !ok || o.Size != t.Size || !o.ModTime.Equal(t.ModTime) {
			added = append(added, t)
		}
	}
	for _, t := range old {
		n, ok := newByPath[t.Path]
		if !ok || n.Size != t.Size || !n.ModTime.Equal(t.ModTime) {
			removed = append(removed, t)
		}
	}
	return added, removed
}
