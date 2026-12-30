//go:build linux

package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const editorYAML = `rtmp: {disabled: true}
http_audio: {enabled: true}
http: {admin_enabled: true, admin_settings_write: true}
video: {show_now_playing: false}
`

func settingsFixture(t *testing.T, data string) string {
	t.Helper()
	t.Setenv("RADIO_HTTP_ADMIN_TOKEN", "synthetic-test-settings-token-1234567")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func patchFixture(t *testing.T, raw string) SettingsPatch {
	t.Helper()
	var p SettingsPatch
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSettingsRefusesUnsafeFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(path string) (string, error)
	}{
		{"read-only config", func(p string) (string, error) { return p, os.Chmod(p, 0400) }},
		{"read-only directory", func(p string) (string, error) { return p, os.Chmod(filepath.Dir(p), 0500) }},
		{"shared writable directory", func(p string) (string, error) { return p, os.Chmod(filepath.Dir(p), 0777) }},
		{"shared writable config", func(p string) (string, error) { return p, os.Chmod(p, 0660) }},
		{"symlink", func(p string) (string, error) { return p + ".link", os.Symlink(p, p+".link") }},
		{"symlink parent", func(p string) (string, error) {
			link := filepath.Join(t.TempDir(), "parent")
			return filepath.Join(link, filepath.Base(p)), os.Symlink(filepath.Dir(p), link)
		}},
		{"hard link", func(p string) (string, error) { return p, os.Link(p, p+".hard") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := settingsFixture(t, editorYAML)
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0700) })
			unsafe, err := tc.modify(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg, store, err := LoadFileWithSettings(unsafe)
			if err != nil || store != nil || store.View(cfg).Editable {
				t.Fatalf("unsafe config must be usable read-only: %v", err)
			}
			if err := store.Save(patchFixture(t, `{"audio.shuffle":true}`)); !errors.Is(err, ErrSettingsStorage) {
				t.Fatalf("saved to unsafe config: %v", err)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != editorYAML {
				t.Fatal("unsafe operation changed YAML")
			}
		})
	}
}

func TestSettingsRejectsOutOfBandFileChanges(t *testing.T) {
	for _, change := range []string{"content", "replacement", "symlink", "mode", "missing"} {
		t.Run(change, func(t *testing.T) {
			path := settingsFixture(t, editorYAML)
			cfg, store, err := LoadFileWithSettings(path)
			if err != nil || store == nil {
				t.Fatalf("no settings store: %v", err)
			}
			want := editorYAML
			switch change {
			case "content":
				want += "# external edit\n"
				err = os.WriteFile(path, []byte(want), 0600)
			case "replacement", "symlink":
				if err := os.WriteFile(path+".other", []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
				if change == "replacement" {
					err = os.Rename(path+".other", path)
				} else if err = os.Remove(path); err == nil {
					err = os.Symlink(path+".other", path)
				}
			case "mode":
				err = os.Chmod(path, 0400)
			case "missing":
				err = os.Remove(path)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(patchFixture(t, `{"audio.shuffle":true}`)); !errors.Is(err, ErrSettingsStorage) || store.View(cfg).Editable {
				t.Fatalf("external edit not detected: %v", err)
			}
			b, err := os.ReadFile(path)
			if change == "missing" && !os.IsNotExist(err) || change != "missing" && (err != nil || string(b) != want) {
				t.Fatal("external edit was not preserved")
			}
		})
	}
}

func TestSettingsYAMLAndPrecedence(t *testing.T) {
	t.Setenv("SETTINGS_FIXTURE_DURATION", "31s")
	data := editorYAML + `defaults: &audio_defaults {shuffle: true}
audio: {<<: *audio_defaults}
uptime_kuma: {interval: '${SETTINGS_FIXTURE_DURATION}', push_url: 'file:///tmp/not-an-endpoint'}
`
	path := settingsFixture(t, data)
	cfg, store, err := LoadFileWithSettings(path)
	if err != nil || store == nil {
		t.Fatalf("no settings store: %v", err)
	}
	v := store.View(cfg)
	if !v.Locked["audio.shuffle"] || !v.Locked["uptime_kuma.interval"] || v.Locked["video.width"] {
		t.Fatal("incorrect YAML locks")
	}
	for _, tc := range []struct {
		raw string
		err error
	}{
		{`{"video.width":640,"audio.shuffle":false}`, ErrSettingsLocked},
		{`{"video.width":640,"uptime_kuma.interval":"1m"}`, ErrSettingsLocked},
		{`{"uptime_kuma.enabled":true}`, ErrSettingsInvalid},
		{`{"rtmp.disabled":false}`, ErrSettingsInvalid},
	} {
		if err := store.Save(patchFixture(t, tc.raw)); !errors.Is(err, tc.err) {
			t.Fatalf("expected %v, got %v", tc.err, err)
		}
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != data {
		t.Fatal("failed patch was not all-or-nothing")
	}
	if err := store.Save(patchFixture(t, `{"video.width":640}`)); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "&audio_defaults") || !strings.Contains(string(b), "*audio_defaults") || !strings.Contains(string(b), "${SETTINGS_FIXTURE_DURATION}") {
		t.Fatal("unrelated YAML semantics were not preserved")
	}
}

func TestSettingsCannotDisableOnlyOutput(t *testing.T) {
	path := settingsFixture(t, strings.ReplaceAll(strings.ReplaceAll(editorYAML, "disabled: true", "full_url: rtmp://127.0.0.1:1/live/synthetic"), "http_audio: {enabled: true}", ""))
	_, store, err := LoadFileWithSettings(path)
	if err != nil || store == nil {
		t.Fatalf("no settings store: %v", err)
	}
	if err := store.Save(patchFixture(t, `{"rtmp.disabled":true}`)); !errors.Is(err, ErrSettingsInvalid) {
		t.Fatalf("unexpected result: %v", err)
	}
}
