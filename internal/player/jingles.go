package player

import (
	"slices"
	"time"
)

type jingleState struct {
	EveryLast  string `json:"every_last,omitempty"`
	HourlyLast string `json:"hourly_last,omitempty"`
	Hour       *int64 `json:"hour,omitempty"` // high-water mark, including missed boundaries
}

func (p *Player) everyJingles() []string {
	paths := p.opts.Programming.Jingles
	if p.opts.Jingle == "" {
		return paths
	}
	out := []string{p.opts.Jingle}
	for _, path := range paths {
		if path != p.opts.Jingle {
			out = append(out, path)
		}
	}
	return out
}

// localHour is an instant-based key for the observed local date/hour/offset.
// This distinguishes both occurrences of a repeated civil hour and supports
// time zones with non-integral offsets and half-hour DST transitions.
func localHour(now time.Time, loc *time.Location) int64 {
	local := now.In(loc)
	return local.Unix() - int64(local.Minute()*60+local.Second())
}

func (p *Player) nextJingleLocked(now time.Time) *item {
	if hourly := p.opts.Programming.HourlyJingles; len(hourly) != 0 {
		hour := localHour(now, p.opts.Programming.Location)
		switch {
		case p.jingles.Hour == nil:
			p.jingles.Hour = &hour // don't insert at a cold start
		case hour > *p.jingles.Hour:
			p.jingles.Hour = &hour // coalesce elapsed hours; never catch up in bursts
			if it := p.rotateJingles(hourly, &p.jingles.HourlyLast); it != nil {
				return it
			}
		}
	}
	if p.opts.JingleEveryN > 0 && p.tracksSinceJingle >= p.opts.JingleEveryN {
		if paths := p.everyJingles(); len(paths) > 0 {
			p.tracksSinceJingle = 0
			return p.rotateJingles(paths, &p.jingles.EveryLast)
		}
	}
	return nil
}

func (p *Player) rotateJingles(paths []string, last *string) *item {
	it := p.findJingle(paths, *last, true)
	if it != nil {
		*last = it.Slot
	}
	return it
}

func (p *Player) findJingle(paths []string, last string, warn bool) *item {
	start := 0
	if i := slices.IndexFunc(paths, func(path string) bool { return digest(path) == last }); i >= 0 {
		start = (i + 1) % len(paths)
	}
	for i := range paths {
		path := paths[(start+i)%len(paths)]
		it := newItem(path, "", true)
		if it.File != "" {
			return it
		}
		if warn {
			p.opts.Logger.Warn("jingle is not usable; insertion skipped", "path", path)
		}
	}
	return nil
}

func (p *Player) resumeJingleLocked(id string) *item {
	lists := [][]string{p.opts.Programming.HourlyJingles}
	if p.opts.JingleEveryN > 0 {
		lists = append(lists, p.everyJingles())
	}
	for _, paths := range lists {
		for _, path := range paths {
			if digest(path) == id {
				return newItem(path, "", true)
			}
		}
	}
	return nil
}
