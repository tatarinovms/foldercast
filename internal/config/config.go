// Package config loads, normalizes and validates the folder-radio YAML
// configuration. String values support ${ENV_VAR} substitution and every
// setting can be overridden with a RADIO_* environment variable.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Stream modes reported by /status and used to pick the FFmpeg pipeline.
const (
	ModeNormal   = "normal"
	ModeFallback = "fallback"
)

// Duration is a time.Duration that unmarshals from YAML strings like "60s"
// (or plain numbers meaning seconds).
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	switch node.Tag {
	case "!!int", "!!float":
		var secs float64
		if err := node.Decode(&secs); err != nil {
			return fmt.Errorf("invalid duration %q: %w", node.Value, err)
		}
		*d = Duration(secs * float64(time.Second))
		return nil
	default:
		var s string
		if err := node.Decode(&s); err != nil {
			return fmt.Errorf("invalid duration %q: %w", node.Value, err)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return fmt.Errorf("empty duration")
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
}

// Duration returns the value as a time.Duration.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// RTMP holds the output address: either url+key or full_url.
type RTMP struct {
	URL     string `yaml:"url"`
	Key     string `yaml:"key"`
	FullURL string `yaml:"full_url"`
}

// Audio holds playlist and rescan settings.
type Audio struct {
	Folder             string   `yaml:"folder"`
	Jingle             string   `yaml:"jingle"`
	JingleEveryNTracks int      `yaml:"jingle_every_n_tracks"`
	RescanInterval     Duration `yaml:"rescan_interval"`
	Extensions         []string `yaml:"extensions"`
	Recursive          bool     `yaml:"recursive"`
	Shuffle            bool     `yaml:"shuffle"`
}

// Video holds the static image and now-playing overlay settings.
type Video struct {
	Image          string `yaml:"image"`
	Width          int    `yaml:"width"`
	Height         int    `yaml:"height"`
	FPS            int    `yaml:"fps"`
	ShowNowPlaying bool   `yaml:"show_now_playing"`
	NowPlayingFile string `yaml:"now_playing_file"`
	NPFormat       string `yaml:"np_format"`
	NPPosition     string `yaml:"np_position"`
	NPMargin       int    `yaml:"np_margin"`
	NPFontSize     int    `yaml:"np_font_size"`
	NPColor        string `yaml:"np_color"`
	FontPath       string `yaml:"font_path"`
}

// Stream holds encoder and reconnect settings.
type Stream struct {
	VideoBitrate     string   `yaml:"video_bitrate"`
	AudioBitrate     string   `yaml:"audio_bitrate"`
	AudioSampleRate  int      `yaml:"audio_sample_rate"`
	Preset           string   `yaml:"preset"`
	ReconnectDelay   Duration `yaml:"reconnect_delay"`
	KeyframeInterval int      `yaml:"keyframe_interval"`
}

// UptimeKuma holds push-monitor settings.
type UptimeKuma struct {
	Enabled  bool     `yaml:"enabled"`
	PushURL  string   `yaml:"push_url"`
	Interval Duration `yaml:"interval"`
	Timeout  Duration `yaml:"timeout"`
}

// HTTP holds the service HTTP listener address.
type HTTP struct {
	Listen string `yaml:"listen"`
}

// Log holds logging settings (optional extension of the spec).
type Log struct {
	Level string `yaml:"level"`
}

// Config is the full normalized configuration.
type Config struct {
	RTMP       RTMP       `yaml:"rtmp"`
	Audio      Audio      `yaml:"audio"`
	Video      Video      `yaml:"video"`
	Stream     Stream     `yaml:"stream"`
	UptimeKuma UptimeKuma `yaml:"uptime_kuma"`
	HTTP       HTTP       `yaml:"http"`
	Log        Log        `yaml:"log"`
}

// Default returns a Config with the documented defaults pre-filled.
func Default() Config {
	return Config{
		Audio: Audio{
			JingleEveryNTracks: 3,
			RescanInterval:     Duration(60 * time.Second),
			Extensions:         []string{".mp3", ".flac", ".ogg", ".wav", ".m4a"},
		},
		Video: Video{
			Width:          1280,
			Height:         720,
			FPS:            30,
			ShowNowPlaying: true,
			NowPlayingFile: "now_playing.txt",
			NPFormat:       "{artist} — {title}",
			NPPosition:     "bottom-left",
			NPMargin:       40,
			NPFontSize:     32,
			NPColor:        "white",
		},
		Stream: Stream{
			VideoBitrate:     "4000k",
			AudioBitrate:     "128k",
			AudioSampleRate:  44100,
			Preset:           "veryfast",
			ReconnectDelay:   Duration(5 * time.Second),
			KeyframeInterval: 1,
		},
		UptimeKuma: UptimeKuma{
			Interval: Duration(60 * time.Second),
			Timeout:  Duration(5 * time.Second),
		},
		HTTP: HTTP{Listen: ":8080"},
		Log:  Log{Level: "info"},
	}
}

// LoadFile reads, expands and validates a YAML config file.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Load(data, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Load parses YAML data using lookup for ${ENV} expansion and RADIO_* overrides.
func Load(data []byte, lookup func(string) (string, bool)) (*Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		if err := expandEnv(&doc, lookup); err != nil {
			return nil, err
		}
	}
	cfg := Default()
	if doc.Kind != 0 && len(doc.Content) > 0 {
		if err := doc.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("decode yaml: %w", err)
		}
	}
	if err := applyEnvOverrides(&cfg, lookup); err != nil {
		return nil, err
	}
	if err := cfg.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// envRef matches ${NAME} tokens.
type envRef struct {
	start, end int
	name       string
}

func findEnvRefs(s string) []envRef {
	var refs []envRef
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) || s[i+1] != '{' {
			continue
		}
		j := i + 2
		for j < len(s) && s[j] != '}' {
			j++
		}
		if j >= len(s) {
			break
		}
		name := s[i+2 : j]
		if isEnvName(name) {
			refs = append(refs, envRef{start: i, end: j + 1, name: name})
		}
		i = j
	}
	return refs
}

func isEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func expandEnv(n *yaml.Node, lookup func(string) (string, bool)) error {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag != "!!str" || !strings.Contains(n.Value, "${") {
			return nil
		}
		refs := findEnvRefs(n.Value)
		if len(refs) == 0 {
			return nil
		}
		var b strings.Builder
		prev := 0
		for _, r := range refs {
			val, ok := lookup(r.name)
			if !ok {
				return fmt.Errorf("environment variable %s referenced in config is not set", r.name)
			}
			b.WriteString(n.Value[prev:r.start])
			b.WriteString(val)
			prev = r.end
		}
		b.WriteString(n.Value[prev:])
		n.Value = b.String()
	case yaml.DocumentNode, yaml.MappingNode, yaml.SequenceNode:
		for _, c := range n.Content {
			if err := expandEnv(c, lookup); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyEnvOverrides(cfg *Config, lookup func(string) (string, bool)) error {
	var firstErr error
	fail := func(name string, err error) {
		if firstErr == nil && err != nil {
			firstErr = fmt.Errorf("env %s: %w", name, err)
		}
	}
	str := func(name string, dst *string) {
		if v, ok := lookup(name); ok {
			*dst = v
		}
	}
	integer := func(name string, dst *int) {
		if v, ok := lookup(name); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				fail(name, fmt.Errorf("invalid integer %q", v))
				return
			}
			*dst = n
		}
	}
	boolean := func(name string, dst *bool) {
		if v, ok := lookup(name); ok {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				fail(name, fmt.Errorf("invalid boolean %q", v))
				return
			}
			*dst = b
		}
	}
	dur := func(name string, dst *Duration) {
		if v, ok := lookup(name); ok {
			d, err := time.ParseDuration(strings.TrimSpace(v))
			if err != nil {
				fail(name, fmt.Errorf("invalid duration %q", v))
				return
			}
			*dst = Duration(d)
		}
	}

	str("RADIO_RTMP_URL", &cfg.RTMP.URL)
	str("RADIO_RTMP_KEY", &cfg.RTMP.Key)
	str("RADIO_RTMP_FULL_URL", &cfg.RTMP.FullURL)

	str("RADIO_AUDIO_FOLDER", &cfg.Audio.Folder)
	str("RADIO_AUDIO_JINGLE", &cfg.Audio.Jingle)
	integer("RADIO_AUDIO_JINGLE_EVERY_N_TRACKS", &cfg.Audio.JingleEveryNTracks)
	dur("RADIO_AUDIO_RESCAN_INTERVAL", &cfg.Audio.RescanInterval)
	boolean("RADIO_AUDIO_RECURSIVE", &cfg.Audio.Recursive)
	boolean("RADIO_AUDIO_SHUFFLE", &cfg.Audio.Shuffle)
	if v, ok := lookup("RADIO_AUDIO_EXTENSIONS"); ok {
		var exts []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				exts = append(exts, p)
			}
		}
		cfg.Audio.Extensions = exts
	}

	str("RADIO_VIDEO_IMAGE", &cfg.Video.Image)
	integer("RADIO_VIDEO_WIDTH", &cfg.Video.Width)
	integer("RADIO_VIDEO_HEIGHT", &cfg.Video.Height)
	integer("RADIO_VIDEO_FPS", &cfg.Video.FPS)
	boolean("RADIO_VIDEO_SHOW_NOW_PLAYING", &cfg.Video.ShowNowPlaying)
	str("RADIO_VIDEO_NOW_PLAYING_FILE", &cfg.Video.NowPlayingFile)
	str("RADIO_VIDEO_NP_FORMAT", &cfg.Video.NPFormat)
	str("RADIO_VIDEO_NP_POSITION", &cfg.Video.NPPosition)
	integer("RADIO_VIDEO_NP_MARGIN", &cfg.Video.NPMargin)
	integer("RADIO_VIDEO_NP_FONT_SIZE", &cfg.Video.NPFontSize)
	str("RADIO_VIDEO_NP_COLOR", &cfg.Video.NPColor)
	str("RADIO_VIDEO_FONT_PATH", &cfg.Video.FontPath)

	str("RADIO_STREAM_VIDEO_BITRATE", &cfg.Stream.VideoBitrate)
	str("RADIO_STREAM_AUDIO_BITRATE", &cfg.Stream.AudioBitrate)
	integer("RADIO_STREAM_AUDIO_SAMPLE_RATE", &cfg.Stream.AudioSampleRate)
	str("RADIO_STREAM_PRESET", &cfg.Stream.Preset)
	dur("RADIO_STREAM_RECONNECT_DELAY", &cfg.Stream.ReconnectDelay)
	integer("RADIO_STREAM_KEYFRAME_INTERVAL", &cfg.Stream.KeyframeInterval)

	boolean("RADIO_KUMA_ENABLED", &cfg.UptimeKuma.Enabled)
	str("RADIO_KUMA_PUSH_URL", &cfg.UptimeKuma.PushURL)
	dur("RADIO_KUMA_INTERVAL", &cfg.UptimeKuma.Interval)
	dur("RADIO_KUMA_TIMEOUT", &cfg.UptimeKuma.Timeout)

	str("RADIO_HTTP_LISTEN", &cfg.HTTP.Listen)
	str("RADIO_LOG_LEVEL", &cfg.Log.Level)

	return firstErr
}

var validPresets = map[string]bool{
	"ultrafast": true, "superfast": true, "veryfast": true, "faster": true,
	"fast": true, "medium": true, "slow": true, "slower": true, "veryslow": true,
	"placebo": true,
}

var validPositions = map[string]bool{
	"top-left": true, "top-right": true, "bottom-left": true, "bottom-right": true,
}

func (c *Config) normalizeAndValidate() error {
	// Paths are resolved to absolute paths so worker goroutines and FFmpeg
	// never depend on a later working-directory change.
	var err error
	if c.Audio.Folder, err = absOrEmpty(c.Audio.Folder); err != nil {
		return fmt.Errorf("audio.folder: %w", err)
	}
	if c.Audio.Jingle, err = absOrEmpty(c.Audio.Jingle); err != nil {
		return fmt.Errorf("audio.jingle: %w", err)
	}
	if c.Video.Image, err = absOrEmpty(c.Video.Image); err != nil {
		return fmt.Errorf("video.image: %w", err)
	}
	if c.Video.FontPath, err = absOrEmpty(c.Video.FontPath); err != nil {
		return fmt.Errorf("video.font_path: %w", err)
	}
	if c.Video.ShowNowPlaying {
		if strings.TrimSpace(c.Video.NowPlayingFile) == "" {
			return fmt.Errorf("video.now_playing_file must not be empty when show_now_playing is true")
		}
		if c.Video.NowPlayingFile, err = absOrEmpty(c.Video.NowPlayingFile); err != nil {
			return fmt.Errorf("video.now_playing_file: %w", err)
		}
		dir := filepath.Dir(c.Video.NowPlayingFile)
		if st, statErr := os.Stat(dir); statErr != nil || !st.IsDir() {
			return fmt.Errorf("video.now_playing_file: directory %q does not exist", dir)
		}
	}

	// RTMP: either full_url or url+key.
	hasFull := strings.TrimSpace(c.RTMP.FullURL) != ""
	hasURL := strings.TrimSpace(c.RTMP.URL) != ""
	hasKey := strings.TrimSpace(c.RTMP.Key) != ""
	if hasFull {
		if !strings.Contains(c.RTMP.FullURL, "://") {
			return fmt.Errorf("rtmp.full_url must be a full rtmp:// URL")
		}
	} else {
		if !hasURL || !hasKey {
			return fmt.Errorf("rtmp: set either rtmp.full_url or both rtmp.url and rtmp.key")
		}
		if !strings.Contains(c.RTMP.URL, "://") {
			return fmt.Errorf("rtmp.url must be a full rtmp:// URL")
		}
	}

	if c.Audio.JingleEveryNTracks < 0 {
		return fmt.Errorf("audio.jingle_every_n_tracks must be >= 0")
	}
	if c.Audio.RescanInterval.Duration() <= 0 {
		return fmt.Errorf("audio.rescan_interval must be > 0")
	}
	c.Audio.Extensions = normalizeExtensions(c.Audio.Extensions)
	if len(c.Audio.Extensions) == 0 {
		return fmt.Errorf("audio.extensions must not be empty")
	}

	if c.Video.Width <= 0 || c.Video.Height <= 0 {
		return fmt.Errorf("video.width and video.height must be > 0")
	}
	if c.Video.Width%2 != 0 || c.Video.Height%2 != 0 {
		return fmt.Errorf("video.width and video.height must be even (yuv420p H.264)")
	}
	if c.Video.FPS <= 0 || c.Video.FPS > 120 {
		return fmt.Errorf("video.fps must be in 1..120")
	}
	if !validPositions[c.Video.NPPosition] {
		return fmt.Errorf("video.np_position must be one of top-left, top-right, bottom-left, bottom-right")
	}
	if c.Video.NPMargin < 0 {
		return fmt.Errorf("video.np_margin must be >= 0")
	}
	if c.Video.NPFontSize <= 0 {
		return fmt.Errorf("video.np_font_size must be > 0")
	}
	if strings.TrimSpace(c.Video.NPColor) == "" {
		return fmt.Errorf("video.np_color must not be empty")
	}
	if c.Video.FontPath != "" {
		st, statErr := os.Stat(c.Video.FontPath)
		if statErr != nil {
			return fmt.Errorf("video.font_path %q is not readable: %w", c.Video.FontPath, statErr)
		}
		if st.IsDir() {
			return fmt.Errorf("video.font_path %q is a directory, expected a TTF file", c.Video.FontPath)
		}
	}

	if strings.TrimSpace(c.Stream.VideoBitrate) == "" {
		return fmt.Errorf("stream.video_bitrate must not be empty")
	}
	if strings.TrimSpace(c.Stream.AudioBitrate) == "" {
		return fmt.Errorf("stream.audio_bitrate must not be empty")
	}
	if c.Stream.AudioSampleRate <= 0 {
		return fmt.Errorf("stream.audio_sample_rate must be > 0")
	}
	if !validPresets[c.Stream.Preset] {
		return fmt.Errorf("stream.preset %q is not a valid libx264 preset", c.Stream.Preset)
	}
	if c.Stream.ReconnectDelay.Duration() <= 0 {
		return fmt.Errorf("stream.reconnect_delay must be > 0")
	}
	if c.Stream.KeyframeInterval < 1 {
		return fmt.Errorf("stream.keyframe_interval must be >= 1")
	}

	if c.UptimeKuma.Enabled {
		if strings.TrimSpace(c.UptimeKuma.PushURL) == "" {
			return fmt.Errorf("uptime_kuma.push_url must be set when uptime_kuma.enabled is true")
		}
		if c.UptimeKuma.Interval.Duration() <= 0 {
			return fmt.Errorf("uptime_kuma.interval must be > 0")
		}
		if c.UptimeKuma.Timeout.Duration() <= 0 {
			return fmt.Errorf("uptime_kuma.timeout must be > 0")
		}
	}

	if strings.TrimSpace(c.HTTP.Listen) == "" {
		return fmt.Errorf("http.listen must not be empty")
	}

	c.Log.Level = strings.ToLower(strings.TrimSpace(c.Log.Level))
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	case "":
		c.Log.Level = "info"
	default:
		return fmt.Errorf("log.level must be one of debug, info, warn, error")
	}
	return nil
}

func absOrEmpty(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	return filepath.Abs(p)
}

func normalizeExtensions(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range in {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out
}

// OutputURL returns the final RTMP URL (with the real stream key) to pass to FFmpeg.
func (c *Config) OutputURL() string {
	if strings.TrimSpace(c.RTMP.FullURL) != "" {
		return c.RTMP.FullURL
	}
	return strings.TrimRight(c.RTMP.URL, "/") + "/" + c.RTMP.Key
}

// MaskSecret masks a secret keeping only its first four characters.
func MaskSecret(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 4 {
		return "***"
	}
	return string(r[:4]) + "***"
}

// MaskedOutputURL returns the RTMP URL with the secret part masked.
func (c *Config) MaskedOutputURL() string {
	if strings.TrimSpace(c.RTMP.FullURL) != "" {
		full := c.RTMP.FullURL
		schemeEnd := strings.Index(full, "://")
		if schemeEnd < 0 {
			return MaskSecret(full)
		}
		hostStart := schemeEnd + 3
		pathStart := strings.Index(full[hostStart:], "/")
		if pathStart < 0 {
			return full
		}
		cut := hostStart + pathStart + 1
		return full[:cut] + MaskSecret(full[cut:])
	}
	return strings.TrimRight(c.RTMP.URL, "/") + "/" + MaskSecret(c.RTMP.Key)
}

// Redact replaces any occurrence of the stream secret in s with its masked form.
func (c *Config) Redact(s string) string {
	type pair struct{ secret, masked string }
	var pairs []pair
	add := func(secret, masked string) {
		if secret == "" || secret == masked {
			return
		}
		pairs = append(pairs, pair{secret, masked})
	}
	if strings.TrimSpace(c.RTMP.FullURL) != "" {
		full := c.RTMP.FullURL
		add(full, c.MaskedOutputURL())
		if i := strings.LastIndex(full, "/"); i >= 0 && i+1 < len(full) {
			tail := full[i+1:]
			add(tail, MaskSecret(tail))
		}
	} else {
		add(c.RTMP.Key, MaskSecret(c.RTMP.Key))
		add(c.OutputURL(), c.MaskedOutputURL())
	}
	if len(pairs) == 0 {
		return s
	}
	sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].secret) > len(pairs[j].secret) })
	rules := make([]string, 0, len(pairs)*2)
	for _, p := range pairs {
		rules = append(rules, p.secret, p.masked)
	}
	return strings.NewReplacer(rules...).Replace(s)
}

// GOP returns the keyframe interval in frames: fps * keyframe_interval.
func (c *Config) GOP() int {
	g := c.Video.FPS * c.Stream.KeyframeInterval
	if g < 1 {
		g = 1
	}
	return g
}
