package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	ErrSettingsInvalid = errors.New("invalid_settings")
	ErrSettingsLocked  = errors.New("settings_locked")
	ErrSettingsStorage = errors.New("settings_storage_unavailable")
)

const settingsFileLimit = 1 << 20

// SettingsPatch holds only explicitly submitted, validated fields. Its wire format
// is a flat object of dotted YAML keys with strict JSON scalar types.
type SettingsPatch struct {
	values map[string]any
}

func (p *SettingsPatch) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return ErrSettingsInvalid
	}
	values := make(map[string]any)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		f, known := settingsFields[key]
		if err != nil || !ok || !known || values[key] != nil {
			return ErrSettingsInvalid
		}
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil || bytes.Equal(raw, []byte("null")) {
			return ErrSettingsInvalid
		}
		v, ok := f.parse(raw)
		if !ok {
			return ErrSettingsInvalid
		}
		values[key] = v
	}
	if _, err := d.Token(); err != nil || len(values) == 0 {
		return ErrSettingsInvalid
	}
	p.values = values
	return nil
}

type settingField struct {
	env   string
	get   func(*Config) any
	parse func(json.RawMessage) (any, bool)
}

func setting[T comparable](env string, get func(*Config) T, normalize func(T) (T, bool)) settingField {
	return settingField{env: "RADIO_" + env, get: func(c *Config) any { return get(c) }, parse: func(raw json.RawMessage) (any, bool) {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, false
		}
		if normalize != nil {
			return normalize(v)
		}
		return v, true
	}}
}

func intRange(min, max int, even, allowZero bool) func(int) (int, bool) {
	return func(n int) (int, bool) {
		return n, (allowZero && n == 0) || (n >= min && n <= max && (!even || n%2 == 0))
	}
}

func durationSetting(env string, get func(*Config) Duration, min, max time.Duration, allowZero bool) settingField {
	return setting(env, func(c *Config) string { return get(c).Duration().String() }, func(s string) (string, bool) {
		d, err := time.ParseDuration(s)
		return d.String(), err == nil && (allowZero && d == 0 || d >= min && d <= max)
	})
}

var settingsFields = map[string]settingField{
	"rtmp.disabled":                    setting("RTMP_DISABLED", func(c *Config) bool { return c.RTMP.Disabled }, nil),
	"audio.shuffle":                    setting("AUDIO_SHUFFLE", func(c *Config) bool { return c.Audio.Shuffle }, nil),
	"audio.rescan_interval":            durationSetting("AUDIO_RESCAN_INTERVAL", func(c *Config) Duration { return c.Audio.RescanInterval }, 5*time.Second, 24*time.Hour, false),
	"audio.jingle_every_n_tracks":      setting("AUDIO_JINGLE_EVERY_N_TRACKS", func(c *Config) int { return c.Audio.JingleEveryNTracks }, intRange(0, 1000, false, false)),
	"audio.processing.normalize_lufs":  setting("AUDIO_NORMALIZE_LUFS", func(c *Config) int { return c.Audio.Processing.NormalizeLUFS }, intRange(-30, -5, false, true)),
	"audio.processing.limiter_dbfs":    setting("AUDIO_LIMITER_DBFS", func(c *Config) int { return c.Audio.Processing.LimiterDBFS }, intRange(-12, -1, false, true)),
	"audio.processing.fade_duration":   durationSetting("AUDIO_FADE_DURATION", func(c *Config) Duration { return c.Audio.Processing.FadeDuration }, time.Millisecond, 100*time.Millisecond, true),
	"video.width":                      setting("VIDEO_WIDTH", func(c *Config) int { return c.Video.Width }, intRange(160, 1920, true, false)),
	"video.height":                     setting("VIDEO_HEIGHT", func(c *Config) int { return c.Video.Height }, intRange(120, 1080, true, false)),
	"video.fps":                        setting("VIDEO_FPS", func(c *Config) int { return c.Video.FPS }, intRange(1, 60, false, false)),
	"uptime_kuma.enabled":              setting("KUMA_ENABLED", func(c *Config) bool { return c.UptimeKuma.Enabled }, nil),
	"uptime_kuma.interval":             durationSetting("KUMA_INTERVAL", func(c *Config) Duration { return c.UptimeKuma.Interval }, 10*time.Second, 24*time.Hour, false),
	"uptime_kuma.timeout":              durationSetting("KUMA_TIMEOUT", func(c *Config) Duration { return c.UptimeKuma.Timeout }, time.Second, 30*time.Second, false),
	"uptime_kuma.fallback_alert_delay": durationSetting("KUMA_FALLBACK_ALERT_DELAY", func(c *Config) Duration { return c.UptimeKuma.FallbackAlertDelay }, time.Second, 24*time.Hour, true),
}

// SettingsView exposes fixed keys and only booleans, integers and formatted durations.
type SettingsView struct {
	Editable       bool            `json:"editable"`
	Apply          string          `json:"apply"`
	PendingRestart bool            `json:"pending_restart"`
	Values         map[string]any  `json:"values"`
	Locked         map[string]bool `json:"locked"`
}

// SettingsStore serializes panel edits. It never mutates the running Config.
type SettingsStore struct {
	mu   sync.Mutex
	path string
	data []byte
	info os.FileInfo
	last *Config
}

// LoadFileWithSettings binds panel writes to the very YAML used at startup. An
// unsuitable backing file doesn't prevent normal playout or read-only Settings.
func LoadFileWithSettings(path string) (*Config, *SettingsStore, error) {
	cfg, data, err := loadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return cfg, settingsForFile(path, cfg, data), nil
}

// SettingsStorageAvailable checks the same storage prerequisites as startup,
// without saving changes. data is the YAML already read and validated by the caller.
func SettingsStorageAvailable(path string, cfg *Config, data []byte) bool {
	return settingsForFile(path, cfg, data) != nil
}

func settingsForFile(path string, cfg *Config, data []byte) *SettingsStore {
	if !cfg.HTTP.AdminEnabled || !cfg.HTTP.AdminSettingsWrite || len(data) > settingsFileLimit {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	f, err := openSettingsFile(abs)
	if err != nil {
		return nil
	}
	defer f.Close()
	actual, info, err := f.read()
	original, statErr := os.Stat(path)
	if err != nil || statErr != nil || !os.SameFile(info, original) || !bytes.Equal(data, actual) || settingsDocument(data) == nil {
		return nil
	}
	return &SettingsStore{path: abs, data: data, info: info, last: cfg}
}

func (s *SettingsStore) View(running *Config) SettingsView {
	v := SettingsView{Apply: "restart_required", Values: make(map[string]any), Locked: make(map[string]bool)}
	last := running
	var doc *yaml.Node
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		last = s.last
		if f, err := s.currentFile(); err == nil {
			f.Close()
			doc = settingsDocument(s.data)
		}
	}
	for key, field := range settingsFields {
		v.Values[key] = field.get(last)
		v.PendingRestart = v.PendingRestart || v.Values[key] != field.get(running)
		if !canEditSetting(doc, key, field) {
			v.Locked[key] = true
		} else {
			v.Editable = true
		}
	}
	return v
}

func (s *SettingsStore) currentFile() (settingsFile, error) {
	f, err := openSettingsFile(s.path)
	if err != nil {
		return nil, ErrSettingsStorage
	}
	data, info, err := f.read()
	if err != nil || !os.SameFile(info, s.info) || !bytes.Equal(data, s.data) {
		f.Close()
		return nil, ErrSettingsStorage
	}
	return f, nil
}

func (s *SettingsStore) Save(p SettingsPatch) error {
	if s == nil {
		return ErrSettingsStorage
	}
	if len(p.values) == 0 {
		return ErrSettingsInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.currentFile()
	if err != nil {
		return err
	}
	defer f.Close()
	doc := settingsDocument(s.data)
	changed := false
	keys := make([]string, 0, len(p.values))
	for key := range p.values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value, field := p.values[key], settingsFields[key]
		if !canEditSetting(doc, key, field) {
			return ErrSettingsLocked
		}
		if field.get(s.last) == value {
			continue
		}
		target := settingNode(doc, key, true)
		var scalar yaml.Node
		if err := scalar.Encode(value); err != nil {
			return ErrSettingsInvalid
		}
		target.Kind, target.Tag, target.Value, target.Style = scalar.Kind, scalar.Tag, scalar.Value, scalar.Style
		changed = true
	}
	if !changed {
		return nil
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil || enc.Close() != nil || out.Len() > settingsFileLimit {
		return ErrSettingsInvalid
	}
	cfg, err := Load(out.Bytes(), os.LookupEnv)
	if err != nil || cfg.ValidateWritableOutputs(s.path) != nil {
		return ErrSettingsInvalid
	}
	// Never contact an endpoint during validation. An enable operation may only
	// activate a previously provisioned destination using the expected protocol.
	if (p.values["rtmp.disabled"] == false && !validSettingsURL(cfg.OutputURL(), "rtmp", "rtmps")) ||
		(p.values["uptime_kuma.enabled"] == true && !validSettingsURL(cfg.UptimeKuma.PushURL, "http", "https")) {
		return ErrSettingsInvalid
	}
	for key, field := range settingsFields {
		if requested, ok := p.values[key]; ok {
			if field.get(cfg) != requested {
				return ErrSettingsLocked
			}
		} else if field.get(cfg) != field.get(s.last) {
			return ErrSettingsLocked
		}
	}
	info, err := f.replace(s.path, s.data, out.Bytes(), s.info)
	if err != nil {
		return ErrSettingsStorage
	}
	s.data, s.info, s.last = out.Bytes(), info, cfg
	return nil
}

func validSettingsURL(raw, plain, tls string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && (u.Scheme == plain || u.Scheme == tls)
}

func settingsDocument(data []byte) *yaml.Node {
	var doc, extra yaml.Node
	d := yaml.NewDecoder(bytes.NewReader(data))
	if d.Decode(&doc) != nil || d.Decode(&extra) != io.EOF || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	return doc.Content[0]
}

func canEditSetting(doc *yaml.Node, key string, f settingField) bool {
	_, overridden := os.LookupEnv(f.env)
	return !overridden && settingNode(doc, key, false) != nil
}

// Follow only direct mappings. Don't edit anything inherited from or exported
// as an alias/merge, or replace a scalar that's an environment reference.
func settingNode(doc *yaml.Node, key string, create bool) *yaml.Node {
	parts := strings.Split(key, ".")
	for i, part := range parts {
		if doc == nil || doc.Kind != yaml.MappingNode || doc.Tag != "!!map" || doc.Anchor != "" {
			return nil
		}
		var value *yaml.Node
		for j := 0; j < len(doc.Content); j += 2 {
			k := doc.Content[j]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || k.Anchor != "" || len(findEnvRefs(k.Value)) > 0 {
				return nil
			}
			if k.Value == part {
				if value != nil {
					return nil
				}
				value = doc.Content[j+1]
			}
		}
		if value == nil {
			if !create {
				return &yaml.Node{} // absent; defaults may be overridden
			}
			value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: part}, value)
			if i == len(parts)-1 {
				return value
			}
		}
		doc = value
	}
	if doc.Kind != yaml.ScalarNode || doc.Anchor != "" || len(findEnvRefs(doc.Value)) > 0 {
		return nil
	}
	return doc
}

type settingsFile interface {
	Close()
	read() ([]byte, os.FileInfo, error)
	replace(path string, old, updated []byte, expected os.FileInfo) (os.FileInfo, error)
}
