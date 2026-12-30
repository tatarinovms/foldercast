package main

import (
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"folder-radio/internal/api"
	"folder-radio/internal/config"
	"folder-radio/internal/library"
	"folder-radio/internal/player"
)

func (a *App) httpHandler(authority string) http.Handler {
	legacy := api.Handler(a.Status, a.Healthy)
	if !a.cfg.HTTP.AdminEnabled {
		return legacy
	}
	// Browsers omit the default HTTP port from both Host and Origin.
	if host, port, err := net.SplitHostPort(authority); err == nil && port == "80" {
		authority = host
		if strings.Contains(host, ":") {
			authority = "[" + host + "]"
		}
	}
	return api.WithAdmin(legacy, api.Admin{
		Authority: authority, HTTPSOrigin: a.cfg.HTTP.AdminHTTPSOrigin, User: config.AdminUser, Token: a.cfg.HTTP.AdminToken,
		OnAir: a.adminOnAir, Library: a.adminLibrary, Queue: a.adminQueue,
		Schedule: a.adminSchedule, History: a.adminHistory, Settings: a.adminSettings,
		SaveSettings: a.settings.Save,
		Skip:         a.pl.Skip, Rescan: a.requestRescan, ReplaceQueue: a.replaceQueue,
	})
}

func (a *App) safeText(value string) string {
	if a.redact != nil {
		return a.redact(value)
	}
	return a.cfg.Redact(value)
}

func (a *App) safeStrings(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = a.safeText(v)
	}
	return out
}

type onAirView struct {
	api.Status
	OnAir         bool   `json:"on_air"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	NextKind      string `json:"next_kind"`
	NextTrack     string `json:"next_track"`
	CanSkip       bool   `json:"can_skip"`
	RescanPending bool   `json:"rescan_pending"`
	ScanError     string `json:"scan_error"`
}

func (a *App) adminOnAir() any {
	status := a.Status()
	if scan := a.lib.LastRescan(); !scan.IsZero() {
		status.LastRescan = scan.UTC().Format(time.RFC3339Nano)
	}
	kind, rel := a.pl.Next()
	v := onAirView{Status: status, OnAir: status.StreamState == "streaming" || status.StreamState == "fallback",
		UptimeSeconds: int64(time.Since(a.startedAt) / time.Second), NextKind: kind, NextTrack: a.safeText(rel),
		CanSkip: a.pl.CanSkip(), RescanPending: a.rescanPending.Load()}
	if a.scanFailed.Load() {
		v.ScanError = "library_scan_failed"
	}
	return v
}

func (a *App) requestRescan() bool {
	if !a.rescanPending.CompareAndSwap(false, true) {
		return false
	}
	a.rescanRequest <- struct{}{}
	return true
}

func (a *App) replaceQueue(ids []string) int {
	if err := a.pl.ReplaceOperatorQueue(ids); err != nil {
		if errors.Is(err, player.ErrInvalidQueue) {
			return http.StatusBadRequest
		}
		a.log.Warn("cannot persist operator queue")
		return http.StatusServiceUnavailable
	}
	return http.StatusNoContent
}

type catalogTrack struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
}

type catalogSnapshot struct {
	source  []library.Track
	entries []catalogTrack
	byID    map[string]string
}

func (a *App) adminCatalog() catalogSnapshot {
	a.catalogMu.Lock()
	defer a.catalogMu.Unlock()
	snap := a.lib.Snapshot()
	cached := a.catalog
	if cached.byID != nil && len(snap) == len(cached.source) && (len(snap) == 0 || &snap[0] == &cached.source[0]) {
		return cached
	}
	out := catalogSnapshot{source: snap, entries: make([]catalogTrack, 0, len(snap)), byID: make(map[string]string, len(snap))}
	for _, t := range snap {
		id := player.TrackID(t)
		if _, present := out.byID[id]; present {
			continue
		}
		folder := t.Folder
		if folder == "" {
			folder = config.LegacyFolder
		}
		name := a.safeText(t.Rel)
		out.entries = append(out.entries, catalogTrack{id, name, a.safeText(folder)})
		out.byID[id] = name
	}
	slices.SortStableFunc(out.entries, func(a, b catalogTrack) int { return strings.Compare(a.Name, b.Name) })
	a.catalog = out
	return out
}

const adminLibraryPage = 50

type libraryView struct {
	Tracks   []catalogTrack `json:"tracks"`
	Total    int            `json:"total"`
	Offset   int            `json:"offset"`
	PageSize int            `json:"page_size"`
}

func (a *App) adminLibrary(offset int, search string) any {
	v := libraryView{Tracks: make([]catalogTrack, 0, adminLibraryPage), Offset: offset, PageSize: adminLibraryPage}
	search = strings.ToLower(strings.TrimSpace(search))
	for _, t := range a.adminCatalog().entries {
		if search != "" && !strings.Contains(strings.ToLower(t.Name), search) && !strings.Contains(strings.ToLower(t.Folder), search) {
			continue
		}
		if v.Total >= offset && len(v.Tracks) < adminLibraryPage {
			v.Tracks = append(v.Tracks, t)
		}
		v.Total++
	}
	return v
}

type queueEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"` // empty if no longer indexed
}

func (a *App) adminQueue() any {
	ids := a.pl.OperatorQueue()
	out := make([]queueEntry, 0, len(ids))
	names := a.adminCatalog().byID
	for _, id := range ids {
		out = append(out, queueEntry{id, names[id]})
	}
	return struct {
		Entries []queueEntry `json:"entries"`
		Limit   int          `json:"limit"`
	}{out, player.MaxOperatorQueue}
}

type historyRow struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

func (a *App) adminHistory() any {
	entries := a.pl.History()
	out := make([]historyRow, 0, len(entries))
	names := a.adminCatalog().byID
	for i := len(entries) - 1; i >= 0; i-- {
		out = append(out, historyRow{names[entries[i].Track], entries[i].At})
	}
	return out
}

type scheduleRow struct {
	Days     []string `json:"days"`
	Start    string   `json:"start"`
	End      string   `json:"end"`
	Priority int      `json:"priority"`
	Folders  []string `json:"folders"`
	Rotation string   `json:"rotation"`
}

func (a *App) adminSchedule() any {
	cfg := a.cfg.Audio
	rows := make([]scheduleRow, 0, len(cfg.Schedule))
	for _, b := range cfg.Schedule {
		rows = append(rows, scheduleRow{a.safeStrings(b.Days), b.Start, b.End, b.Priority, a.safeStrings(b.Folders), string(b.Rotation)})
	}
	mode, folders := cfg.ProgramAt(time.Now())
	return struct {
		Timezone       string        `json:"timezone"`
		ActiveRotation string        `json:"active_rotation"`
		ActiveFolders  []string      `json:"active_folders"`
		Week           []scheduleRow `json:"week"`
	}{a.safeText(cfg.Timezone), string(mode), a.safeStrings(folders), rows}
}

// Deliberate allowlist: don't marshal Config (which contains paths and secrets).
func (a *App) adminSettings() any {
	c := a.cfg
	return struct {
		config.SettingsView
		Audio      map[string]any `json:"audio"`
		Video      map[string]any `json:"video"`
		Encoder    map[string]any `json:"encoder"`
		Monitoring map[string]any `json:"monitoring"`
	}{
		SettingsView: a.settings.View(c),
		Audio: map[string]any{
			"extensions": a.safeStrings(c.Audio.Extensions), "recursive": c.Audio.Recursive, "shuffle": c.Audio.Shuffle,
			"rescan_interval": c.Audio.RescanInterval.Duration().String(), "rotation": c.Audio.Rotation,
			"track_repeat_gap": c.Audio.TrackRepeatGap, "artist_repeat_gap": c.Audio.ArtistRepeatGap,
			"normalize_lufs": c.Audio.Processing.NormalizeLUFS, "limiter_dbfs": c.Audio.Processing.LimiterDBFS,
			"fade_duration": c.Audio.Processing.FadeDuration.Duration().String(), "checkpoint_enabled": c.Audio.StateFile != "",
		},
		Video: map[string]any{
			"width": c.Video.Width, "height": c.Video.Height, "fps": c.Video.FPS, "show_now_playing": c.Video.ShowNowPlaying,
			"artwork_configured": c.Video.Image != "", "fallback_artwork_configured": c.Video.FallbackImage != "",
		},
		Encoder: map[string]any{
			"audio_bitrate": a.safeText(c.Stream.AudioBitrate), "video_bitrate": a.safeText(c.Stream.VideoBitrate),
			"audio_sample_rate": c.Stream.AudioSampleRate, "preset": c.Stream.Preset, "reconnect_delay": c.Stream.ReconnectDelay.Duration().String(),
		},
		Monitoring: map[string]any{"kuma_enabled": c.UptimeKuma.Enabled, "admin_enabled": c.HTTP.AdminEnabled},
	}
}
