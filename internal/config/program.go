package config

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // make IANA schedules independent of host tzdata installation
)

const (
	LegacyFolder = "legacy" // schedule name of audio.folder
	MaxRepeatGap = 100
	maxWeight    = 1000
)

type Rotation string

const (
	Sequential Rotation = "sequential"
	Random     Rotation = "random"
	Weighted   Rotation = "weighted"
)

type AudioFolder struct {
	Path   string `yaml:"path"`
	Weight int    `yaml:"weight"` // omitted/zero means 1
}

type ScheduleBlock struct {
	Days     []string `yaml:"days"`
	Start    string   `yaml:"start"`
	End      string   `yaml:"end"`
	Priority int      `yaml:"priority"`
	Folders  []string `yaml:"folders"`
	Rotation Rotation `yaml:"rotation"`

	days       uint8
	start, end int
}

// ProgramAt selects the rotation at an item boundary. Empty folders means all
// folders. Blocks use local civil time, including on DST transition days.
func (a Audio) ProgramAt(now time.Time) (Rotation, []string) {
	now = now.In(a.ScheduleLocation())
	var winner *ScheduleBlock
	for i := range a.Schedule {
		b := &a.Schedule[i]
		if (winner == nil || b.Priority > winner.Priority) && b.matches(now) {
			winner = b
		}
	}
	if winner == nil {
		return a.Rotation, nil
	}
	if winner.Rotation == "" {
		return a.Rotation, winner.Folders
	}
	return winner.Rotation, winner.Folders
}

func (a Audio) ScheduleLocation() *time.Location {
	if a.location != nil {
		return a.location
	}
	return time.UTC
}

func (b ScheduleBlock) matches(now time.Time) bool {
	day, minute := now.Weekday(), now.Hour()*60+now.Minute()
	if b.end < b.start && minute < b.end {
		day = (day + 6) % 7
		return b.days&(1<<day) != 0
	}
	return b.days&(1<<day) != 0 && minute >= b.start && (b.end < b.start || minute < b.end)
}

func clockMinute(s string, end bool) (int, error) {
	if end && s == "24:00" {
		return 24 * 60, nil
	}
	t, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return 0, fmt.Errorf("invalid clock time %q (expected HH:MM)", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func validRotation(r Rotation) bool {
	return r == "" || r == Sequential || r == Random || r == Weighted
}

func (a *Audio) normalizeProgram() error {
	zone := strings.TrimSpace(a.Timezone)
	if zone == "" {
		zone = "UTC"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		return fmt.Errorf("audio.timezone: expected UTC or an IANA timezone, got %q", zone)
	}
	a.Timezone, a.location = zone, loc
	if !validRotation(a.Rotation) {
		return fmt.Errorf("audio.rotation: expected sequential, random or weighted")
	}
	if a.TrackRepeatGap < 0 || a.TrackRepeatGap > MaxRepeatGap || a.ArtistRepeatGap < 0 || a.ArtistRepeatGap > MaxRepeatGap {
		return fmt.Errorf("audio repeat gaps must be in 0..%d", MaxRepeatGap)
	}

	known := map[string]string{}
	if a.Folder != "" {
		known[LegacyFolder] = a.Folder
	}
	names := make([]string, 0, len(a.Folders))
	for name := range a.Folders {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := a.Folders[name]
		if name == "" || name == LegacyFolder || strings.IndexFunc(name, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) >= 0 {
			return fmt.Errorf("audio.folders: invalid or reserved name %q", name)
		}
		f.Path, err = absOrEmpty(f.Path)
		if err != nil || f.Path == "" {
			return fmt.Errorf("audio.folders.%s.path: expected a local folder path", name)
		}
		for other, path := range known {
			if pathWithin(path, f.Path) || pathWithin(f.Path, path) {
				return fmt.Errorf("audio.folders: %q and %q must have separate roots", name, other)
			}
		}
		if f.Weight < 0 || f.Weight > maxWeight {
			return fmt.Errorf("audio.folders.%s.weight must be in 1..%d (0 uses 1)", name, maxWeight)
		}
		if f.Weight == 0 {
			f.Weight = 1
		}
		a.Folders[name], known[name] = f, f.Path
	}
	weekdays := map[string]time.Weekday{
		"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
		"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
	}
	for i := range a.Schedule {
		b := &a.Schedule[i]
		if !validRotation(b.Rotation) {
			return fmt.Errorf("audio.schedule[%d].rotation: expected sequential, random or weighted", i)
		}
		b.days = 0
		for _, day := range b.Days {
			weekday, ok := weekdays[strings.ToLower(day)]
			if !ok {
				return fmt.Errorf("audio.schedule[%d].days: invalid weekday %q", i, day)
			}
			b.days |= 1 << weekday
		}
		if b.days == 0 {
			return fmt.Errorf("audio.schedule[%d].days must not be empty", i)
		}
		if b.start, err = clockMinute(b.Start, false); err != nil {
			return fmt.Errorf("audio.schedule[%d].start: %w", i, err)
		}
		if b.end, err = clockMinute(b.End, true); err != nil {
			return fmt.Errorf("audio.schedule[%d].end: %w", i, err)
		}
		if b.start == b.end {
			return fmt.Errorf("audio.schedule[%d]: start and end must differ", i)
		}
		sort.Strings(b.Folders)
		for j, folder := range b.Folders {
			if _, ok := known[folder]; !ok {
				return fmt.Errorf("audio.schedule[%d].folders: unknown folder %q", i, folder)
			}
			if j > 0 && folder == b.Folders[j-1] {
				return fmt.Errorf("audio.schedule[%d].folders: duplicate folder %q", i, folder)
			}
		}
	}
	for _, paths := range [][]string{a.Jingles, a.HourlyJingles} {
		seen := map[string]bool{}
		for i, path := range paths {
			paths[i], err = absOrEmpty(path)
			if err != nil || paths[i] == "" || seen[paths[i]] {
				return fmt.Errorf("audio.jingles and audio.hourly_jingles require nonempty, unique paths per list")
			}
			seen[paths[i]] = true
		}
	}
	return nil
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
