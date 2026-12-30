package player

import (
	"math/rand"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/library"
)

const (
	historyLimit = config.MaxRepeatGap
	// Weighted rotation draws with replacement. This many future draws at
	// most form one logical batch; no RNG state is needed to restore it.
	weightedBatch = 64
)

// Programming describes automatic selection, not an operator-editable queue.
// Choose runs at item boundaries, after any interrupted item has resumed.
type Programming struct {
	Choose          func(time.Time) (config.Rotation, []string)
	Location        *time.Location
	Weights         map[string]int // keyed by library folder name (empty for legacy)
	TrackRepeatGap  int
	ArtistRepeatGap int
	Jingles         []string
	HourlyJingles   []string
}

type rotationState struct {
	Program string   `json:"program"`
	Pending []string `json:"pending"`
}

// HistoryEntry records a track that actually wrote PCM. IDs, rather than
// paths or raw tags, are persisted. Jingles and silence do not count.
type HistoryEntry struct {
	Track  string    `json:"track"`
	Artist string    `json:"artist,omitempty"`
	At     time.Time `json:"at"`
}

func appendHistory(history []HistoryEntry, entry HistoryEntry) []HistoryEntry {
	if len(history) == historyLimit {
		copy(history, history[1:])
		history = history[:historyLimit-1]
	}
	return append(history, entry)
}

// History returns a copy in playback order, oldest first.
func (p *Player) History() []HistoryEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.history)
}

type slot struct {
	library.Track
	id, artist string
	weight     int
}

type trackPool struct {
	snapshot []library.Track
	program  string
	ordered  []slot
	byID     map[string]slot
}

func artistID(t library.Track) string {
	artist := strings.TrimSpace(t.Artist)
	if artist == "" {
		base := filepath.Base(t.Path)
		var found bool
		artist, _, found = strings.Cut(strings.TrimSuffix(base, filepath.Ext(base)), " - ")
		if !found {
			return ""
		}
	}
	if artist = strings.ToLower(strings.Join(strings.Fields(artist), " ")); artist == "" {
		return ""
	}
	return digest(artist)
}

func (p *Player) selectPoolLocked(snap []library.Track, mode config.Rotation, folders []string, preview bool) *trackPool {
	// Config normalizes folder names and order. The key distinguishes
	// selections without embedding paths in a checkpoint.
	var key strings.Builder
	key.WriteString(string(mode) + "\x00")
	for _, folder := range folders {
		key.WriteString(folder + "\x00")
	}
	key.WriteByte(0)
	if mode == config.Weighted {
		names := make([]string, 0, len(p.opts.Programming.Weights))
		for name := range p.opts.Programming.Weights {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			key.WriteString(name + ":" + strconv.Itoa(p.opts.Programming.Weights[name]) + "\x00")
		}
	}
	program := digest(key.String())
	cached := &p.pool
	match := func(pool *trackPool) bool {
		return sameSnapshot(pool.snapshot, snap) && pool.program == program
	}
	if match(cached) {
		return cached
	}
	if preview {
		cached = &p.previewPool
		if match(cached) {
			return cached
		}
	} else if match(&p.previewPool) {
		*cached = p.previewPool
		p.previewPool = trackPool{}
		return cached
	}
	selected := make(map[string]bool, len(folders))
	for _, folder := range folders {
		if folder == config.LegacyFolder {
			folder = ""
		}
		selected[folder] = true
	}
	pool := trackPool{snapshot: snap, program: program, byID: make(map[string]slot)}
	for _, t := range snap {
		if len(selected) != 0 && !selected[t.Folder] {
			continue
		}
		s := slot{Track: t, id: digest(t.Path), artist: artistID(t), weight: max(1, p.opts.Programming.Weights[t.Folder])}
		if _, present := pool.byID[s.id]; !present {
			pool.byID[s.id] = s
			pool.ordered = append(pool.ordered, s)
		}
	}
	if mode != "" {
		slices.SortFunc(pool.ordered, func(a, b slot) int {
			if order := strings.Compare(a.Rel, b.Rel); order != 0 {
				return order
			}
			return strings.Compare(a.Path, b.Path)
		})
	}
	*cached = pool
	return cached
}

func (p *Player) pickPlanLocked(pool *trackPool, mode config.Rotation, start int) []string {
	candidates := pool.ordered
	if mode == config.Random {
		candidates = slices.Clone(candidates)
		for i := len(candidates) - 1; i > 0; i-- {
			j := p.opts.Intn(i + 1)
			candidates[i], candidates[j] = candidates[j], candidates[i]
		}
	} else if start != 0 {
		candidates = append(slices.Clone(candidates[start:]), candidates[:start]...)
	}

	if mode != config.Weighted {
		pending := make([]string, 0, len(candidates))
		for _, s := range candidates {
			pending = append(pending, s.id)
		}
		return pending
	}
	pending := make([]string, 0, min(len(candidates), weightedBatch))
	recent := slices.Clone(p.history)
	for len(pending) < cap(pending) {
		s := p.drawWeighted(candidates, p.guard(recent))
		pending = append(pending, s.id)
		recent = appendHistory(recent, HistoryEntry{Track: s.id, Artist: s.artist})
	}
	return pending
}

// Prefer candidates satisfying both guards, then those satisfying just the
// track guard, then any candidate. For a sequential/random pass, consumed
// slots aren't candidates until the next pass.
func (p *Player) guard(recent []HistoryEntry) func(slot) int {
	trackGap := p.opts.Programming.TrackRepeatGap
	artistGap := p.opts.Programming.ArtistRepeatGap
	tracks, artists := make(map[string]bool), make(map[string]bool)
	for i := 0; i < min(len(recent), max(trackGap, artistGap)); i++ {
		h := recent[len(recent)-1-i]
		if i < trackGap {
			tracks[h.Track] = true
		}
		if i < artistGap && h.Artist != "" {
			artists[h.Artist] = true
		}
	}
	return func(s slot) int {
		if tracks[s.id] {
			return 2
		}
		if artists[s.artist] {
			return 1
		}
		return 0
	}
}

func (p *Player) drawWeighted(candidates []slot, tier func(slot) int) slot {
	var totals [3]int
	for _, s := range candidates {
		totals[tier(s)] += s.weight
	}
	for best, total := range totals {
		if total == 0 {
			continue
		}
		n := p.opts.Intn(total)
		for _, s := range candidates {
			if tier(s) == best {
				n -= s.weight
				if n < 0 {
					return s
				}
			}
		}
	}
	panic("weighted rotation called with an empty pool or invalid RNG")
}

func (p *Player) takeTrackLocked(pool *trackPool, mode config.Rotation) *item {
	if p.rotation.Program != pool.program {
		p.rotation = rotationState{Program: pool.program}
	}
	for {
		if len(p.rotation.Pending) == 0 {
			start := 0
			if p.migrateAnchors && mode == "" {
				start = p.legacyStartLocked(pool.ordered)
			}
			p.migrateAnchors = false
			p.rotation.Pending = p.pickPlanLocked(pool, mode, start)
		}
		pending := p.rotation.Pending
		s, ok := pool.byID[pending[0]]
		if !ok {
			p.rotation.Pending = pending[1:]
			continue
		}
		s, idx := p.preferredLocked(pool, pending, s)
		if idx == 0 {
			p.rotation.Pending = pending[1:]
		} else {
			p.rotation.Pending = slices.Delete(pending, idx, idx+1)
		}
		p.last, p.next = s.id, pool.ordered[0].id
		if len(p.rotation.Pending) > 0 {
			p.next = p.rotation.Pending[0]
		}
		it := newItem(s.Path, s.Rel, false)
		it.Artist = s.artist
		return it
	}
}

func (p *Player) preferredLocked(pool *trackPool, pending []string, first slot) (s slot, idx int) {
	s = first
	if p.opts.Programming.TrackRepeatGap > 0 || p.opts.Programming.ArtistRepeatGap > 0 {
		tier := p.guard(p.history)
		best := tier(s)
		for i := 1; best > 0 && i < len(pending); i++ {
			if candidate, ok := pool.byID[pending[i]]; ok && tier(candidate) < best {
				s, idx, best = candidate, i, tier(candidate)
			}
		}
	}
	return s, idx
}

func (p *Player) legacyStartLocked(slots []slot) int {
	last := -1
	for i, s := range slots {
		if s.id == p.next {
			return i
		}
		if s.id == p.last {
			last = i
		}
	}
	if last >= 0 {
		return (last + 1) % len(slots)
	}
	return p.cursor % len(slots)
}

func (p *Player) withDefaults() {
	if p.opts.Now == nil {
		p.opts.Now = time.Now
	}
	if p.opts.Intn == nil {
		p.opts.Intn = rand.Intn
	}
	if p.opts.Programming.Location == nil {
		p.opts.Programming.Location = time.UTC
	}
}
