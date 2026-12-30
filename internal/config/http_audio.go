package config

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// HTTPAudio is an optional, separate listener for the live MP3 stream.
type HTTPAudio struct {
	Enabled  bool   `yaml:"enabled"`
	Listen   string `yaml:"listen"`
	Path     string `yaml:"path"`
	AllowLAN bool   `yaml:"allow_lan"`
}

var audioPath = regexp.MustCompile(`^/[a-zA-Z0-9_-]+(?:/[a-zA-Z0-9_-]+)*(?:\.mp3)?$`)

func (c *Config) ValidateOutputs() error {
	h := c.HTTPAudio
	if !h.Enabled {
		if c.RTMP.Disabled {
			return fmt.Errorf("rtmp.disabled requires http_audio.enabled")
		}
		return nil
	}
	a, err := netip.ParseAddrPort(h.Listen)
	if err != nil || a.Addr().Zone() != "" || a.Addr().Is4In6() ||
		!(a.Addr().IsLoopback() || h.AllowLAN && a.Addr().IsPrivate()) {
		return fmt.Errorf("http_audio.listen requires a literal loopback IP and numeric port (or a private IP with allow_lan)")
	}
	if !audioPath.MatchString(h.Path) || len(h.Path) > 128 {
		return fmt.Errorf("http_audio.path requires a simple absolute path with optional .mp3 suffix")
	}
	if err := c.ValidateHTTPAudioBind(c.HTTP.Listen); err != nil {
		return err
	}
	switch c.Stream.AudioSampleRate {
	case 16000, 22050, 24000, 32000, 44100, 48000:
	default:
		return fmt.Errorf("http_audio requires stream.audio_sample_rate of 16000, 22050, 24000, 32000, 44100 or 48000 Hz")
	}
	return nil
}

// ValidateHTTPAudioBind checks whether a management address overlaps the MP3
// bind. For hostnames or service names the effective address is checked at
// startup after binding; config validation and doctor never resolve names.
func (c *Config) ValidateHTTPAudioBind(management string) error {
	if !c.HTTPAudio.Enabled {
		return nil
	}
	audio, audioErr := netip.ParseAddrPort(c.HTTPAudio.Listen)
	host, port, err := net.SplitHostPort(management)
	if audioErr != nil || err != nil || audio.Port() == 0 {
		return nil
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(port, "+"), 10, 16)
	if err != nil || uint16(n) != audio.Port() {
		return nil
	}
	addr, err := netip.ParseAddr(host)
	addr = addr.Unmap().WithZone("")
	// Go's tcp wildcard listeners can be dual-stack, even for 0.0.0.0.
	if host == "" || (err == nil && (addr.IsUnspecified() || addr == audio.Addr())) {
		return fmt.Errorf("http_audio.listen must be separate from http.listen")
	}
	return nil
}
