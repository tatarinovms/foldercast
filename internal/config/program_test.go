package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func programConfig(t *testing.T, audio string) Audio {
	t.Helper()
	cfg, err := Load([]byte("rtmp:\n  full_url: rtmp://127.0.0.1/live/synthetic\nvideo:\n  show_now_playing: false\naudio:\n"+audio), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Audio
}

func TestWeeklyScheduleOvernightAndPriority(t *testing.T) {
	a := programConfig(t, `  timezone: America/New_York
  folder: ./legacy-audio
  folders:
    night: {path: ./night, weight: 5}
    special: {path: ./special}
  rotation: sequential
  schedule:
    - {days: [fri], start: '22:00', end: '02:00', folders: [night], rotation: random}
    - {days: [sat], start: '01:00', end: '01:30', folders: [special], rotation: weighted, priority: 2}
    - {days: [sat], start: '01:00', end: '01:30', folders: [legacy], priority: 2}
    - {days: [sat], start: '14:00', end: '24:00', folders: [legacy]}
`)
	if a.Folders["night"].Weight != 5 || a.Folders["special"].Weight != 1 {
		t.Fatalf("folder weights: %+v", a.Folders)
	}
	for _, tc := range []struct {
		utc, folder string
		mode        Rotation
	}{
		{"2024-01-06T02:59:59Z", "", Sequential},
		{"2024-01-06T03:00:00Z", "night", Random},
		{"2024-01-06T05:30:00Z", "night", Random},
		{"2024-01-06T06:00:00Z", "special", Weighted},
		{"2024-01-06T06:30:00Z", "night", Random},
		{"2024-01-06T07:00:00Z", "", Sequential},
		{"2024-01-07T04:59:59Z", "legacy", Sequential},
		{"2024-01-07T05:00:00Z", "", Sequential},
		{"2024-01-07T06:30:00Z", "", Sequential},
	} {
		t.Run(tc.utc, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.utc)
			if err != nil {
				t.Fatal(err)
			}
			mode, folders := a.ProgramAt(now)
			var want []string
			if tc.folder != "" {
				want = []string{tc.folder}
			}
			if mode != tc.mode || !slices.Equal(folders, want) {
				t.Fatalf("got %s %v, want %s %v", mode, folders, tc.mode, want)
			}
		})
	}
}

func TestWeeklyScheduleDSTUsesCivilTime(t *testing.T) {
	a := programConfig(t, `  timezone: America/New_York
  schedule:
    - {days: [sun], start: '01:15', end: '01:45', rotation: random}
    - {days: [sun], start: '02:00', end: '02:59', rotation: weighted}
`)
	for _, tc := range []struct {
		utc  string
		want Rotation
	}{
		{"2024-11-03T05:30:00Z", Random}, // first 01:30
		{"2024-11-03T05:45:00Z", ""},
		{"2024-11-03T06:30:00Z", Random}, // second 01:30
		{"2024-11-03T07:30:00Z", Weighted},
		{"2024-03-10T06:59:59Z", ""},
		{"2024-03-10T07:00:00Z", ""}, // skips 02:00..02:59
	} {
		now, _ := time.Parse(time.RFC3339, tc.utc)
		if got, _ := a.ProgramAt(now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.utc, got, tc.want)
		}
	}
}

func TestInvalidProgrammingConfig(t *testing.T) {
	for _, tc := range []struct{ field, yaml string }{
		{"timezone", "  timezone: Bad/Zone\n"},
		{"rotation", "  rotation: modulo\n"},
		{"gaps", "  artist_repeat_gap: 101\n"},
		{"days", "  schedule: [{days: [nope], start: '00:00', end: '24:00'}]\n"},
		{"start", "  schedule: [{days: [mon], start: '9:00', end: '24:00'}]\n"},
		{"end", "  schedule: [{days: [mon], start: '10:00', end: '10:00'}]\n"},
		{"unknown folder", "  schedule: [{days: [mon], start: '10:00', end: '11:00', folders: [lost]}]\n"},
		{"separate roots", "  folder: music\n  folders: {a: {path: music/sub}}\n"},
		{"weight", "  folders: {x: {path: ./a, weight: -1}}\n"},
		{"jingles", "  hourly_jingles: [./a.wav, a.wav]\n"},
		{"state_file", "  state_file: a.wav\n  jingles: [./a.wav]\n"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, err := Load([]byte("rtmp: {full_url: 'rtmp://127.0.0.1/live/synthetic'}\nvideo: {show_now_playing: false}\naudio:\n"+tc.yaml), func(string) (string, bool) { return "", false })
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("got %v, want error mentioning %q", err, tc.field)
			}
		})
	}
}
