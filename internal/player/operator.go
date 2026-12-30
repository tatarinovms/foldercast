package player

import (
	"context"
	"errors"
	"slices"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/library"
)

const MaxOperatorQueue = 100

var (
	ErrInvalidQueue = errors.New("queue requires up to 100 IDs from the current library")
	errOperatorSkip = errors.New("operator skip")
)

// TrackID identifies a catalog slot without accepting or disclosing a path.
func TrackID(t library.Track) string { return digest(t.Path) }

func (p *Player) CanSkip() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.itemCancel != nil
}

// Skip cancels only the active decoder attempt, not the PCM feeder or encoder.
func (p *Player) Skip() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.itemCancel == nil {
		return false
	}
	p.itemCancel(errOperatorSkip)
	p.itemCancel = nil
	return true
}

func (p *Player) finishAttempt(ctx context.Context, cancel context.CancelCauseFunc) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.itemCancel = nil
	cause := context.Cause(ctx)
	cancel(nil)
	if cause == errOperatorSkip {
		p.current, p.resume = nil, nil
	}
	return cause
}

func (p *Player) OperatorQueue() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.operatorQueue)
}

// ReplaceOperatorQueue replaces the upcoming overrides, never the active item.
// Save before publishing. PCM can continue consuming the previous queue during
// the write, just as it can advance beyond any ordinary checkpoint snapshot.
func (p *Player) ReplaceOperatorQueue(ids []string) error {
	if len(ids) > MaxOperatorQueue {
		return ErrInvalidQueue
	}
	if p.opts.StateFile == "" {
		return errors.New("operator queue requires checkpoint persistence")
	}
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !validID(id) {
			return ErrInvalidQueue
		}
		wanted[id] = true
	}
	for _, t := range p.lib.Snapshot() {
		if len(wanted) == 0 {
			break
		}
		delete(wanted, TrackID(t))
	}
	if len(wanted) != 0 {
		return ErrInvalidQueue
	}
	c := p.checkpointSnapshot()
	c.OperatorQueue = slices.Clone(ids)
	if err := p.saveSnapshot(c); err != nil {
		return err
	}
	p.mu.Lock()
	p.operatorQueue = c.OperatorQueue
	p.mu.Unlock()
	return nil
}

func sameSnapshot(a, b []library.Track) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func (p *Player) operatorCatalogLocked(snap []library.Track) map[string]library.Track {
	if !sameSnapshot(p.operatorSnapshot, snap) {
		p.operatorSnapshot = snap
		p.operatorCatalog = make(map[string]library.Track, len(snap))
		for _, t := range snap {
			id := TrackID(t)
			if _, present := p.operatorCatalog[id]; !present {
				p.operatorCatalog[id] = t
			}
		}
	}
	return p.operatorCatalog
}

func (p *Player) takeOperatorLocked(snap []library.Track) *item {
	if len(p.operatorQueue) == 0 {
		return nil
	}
	catalog := p.operatorCatalogLocked(snap)
	for len(p.operatorQueue) > 0 {
		id := p.operatorQueue[0]
		p.operatorQueue = p.operatorQueue[1:]
		if t, ok := catalog[id]; ok {
			it := newItem(t.Path, t.Rel, false)
			if it.File != "" {
				it.Artist = artistID(t)
				return it
			}
		}
	}
	return nil
}

func (p *Player) programAt(now time.Time) (config.Rotation, []string) {
	if choose := p.opts.Programming.Choose; choose != nil {
		return choose(now)
	}
	return "", nil
}

// Next is a preview using the schedule and library as they stand now. A new
// random/weighted batch is deliberately not drawn by a monitoring request.
func (p *Player) Next() (kind, rel string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := p.lib.Snapshot()
	if len(snap) == 0 {
		return "unavailable", ""
	}
	if p.current == nil && p.resume != nil {
		if it := p.resumeItemLocked(snap); it != nil {
			if it.Jingle {
				return "jingle", ""
			}
			return "resume", it.Rel
		}
	}
	if len(p.operatorQueue) != 0 {
		catalog := p.operatorCatalogLocked(snap)
		for _, id := range p.operatorQueue {
			if t, ok := catalog[id]; ok {
				return "operator", t.Rel
			}
		}
	}
	now := p.opts.Now()
	mode, folders := p.programAt(now)
	pool := p.selectPoolLocked(snap, mode, folders, true)
	if len(pool.ordered) == 0 {
		return "unavailable", ""
	}
	if paths := p.opts.Programming.HourlyJingles; len(paths) > 0 && p.jingles.Hour != nil &&
		localHour(now, p.opts.Programming.Location) > *p.jingles.Hour && p.findJingle(paths, p.jingles.HourlyLast, false) != nil {
		return "jingle", ""
	}
	if p.opts.JingleEveryN > 0 && p.tracksSinceJingle >= p.opts.JingleEveryN &&
		p.findJingle(p.everyJingles(), p.jingles.EveryLast, false) != nil {
		return "jingle", ""
	}
	if p.rotation.Program == pool.program {
		for i, id := range p.rotation.Pending {
			if first, ok := pool.byID[id]; ok {
				s, _ := p.preferredLocked(pool, p.rotation.Pending[i:], first)
				return "rotation", s.Rel
			}
		}
	}
	if mode == config.Random || mode == config.Weighted {
		return "at_boundary", ""
	}
	start := 0
	if p.migrateAnchors && mode == "" {
		start = p.legacyStartLocked(pool.ordered)
	}
	first := pool.ordered[start]
	tier := p.guard(p.history)
	best := tier(first)
	for i := 1; best > 0 && i < len(pool.ordered); i++ {
		if candidate := pool.ordered[(start+i)%len(pool.ordered)]; tier(candidate) < best {
			first, best = candidate, tier(candidate)
		}
	}
	return "rotation", first.Rel
}
