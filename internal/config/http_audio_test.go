package config

import (
	"strings"
	"testing"
)

func TestHTTPAudioConfig(t *testing.T) {
	lookup := func(string) (string, bool) { return "", false }
	for _, tc := range []struct{ name, yaml, wantErr string }{
		{"legacy", "rtmp: {full_url: 'rtmp://127.0.0.1/live/synthetic'}", ""},
		{"audio-only", "rtmp: {disabled: true}\nhttp_audio: {enabled: true}", ""},
		{"must-opt-in", "rtmp: {disabled: true}", "requires http_audio.enabled"},
		{"wildcard", "http_audio: {enabled: true, listen: '0.0.0.0:8090', allow_lan: true}", "literal loopback"},
		{"lan-opt-in", "http_audio: {enabled: true, listen: '192.168.10.2:8090'}", "literal loopback"},
		{"lan", "rtmp: {disabled: true}\nhttp_audio: {enabled: true, listen: '192.168.10.2:8090', allow_lan: true}", ""},
		{"ipv6", "rtmp: {disabled: true}\nhttp_audio: {enabled: true, listen: '[::1]:8090'}", ""},
		{"path", "http_audio: {enabled: true, path: '/x/../radio.mp3'}", "http_audio.path"},
		{"distinct", "http_audio: {enabled: true, listen: '127.0.0.1:8080'}", "separate"},
		{"management-any", "rtmp: {disabled: true}\nhttp: {listen: ':8090'}\nhttp_audio: {enabled: true}", "separate"},
		{"management-ipv4-any", "rtmp: {disabled: true}\nhttp: {listen: '0.0.0.0:08090'}\nhttp_audio: {enabled: true}", "separate"},
		{"management-ipv6-any", "rtmp: {disabled: true}\nhttp: {listen: '[::]:8090'}\nhttp_audio: {enabled: true}", "separate"},
		{"management-ipv6-any-ipv6-audio", "rtmp: {disabled: true}\nhttp: {listen: '[::]:8090'}\nhttp_audio: {enabled: true, listen: '[::1]:8090'}", "separate"},
		{"management-mapped", "rtmp: {disabled: true}\nhttp: {listen: '[::ffff:127.0.0.1]:8090'}\nhttp_audio: {enabled: true}", "separate"},
		{"different-ips", "rtmp: {disabled: true}\nhttp: {listen: '127.0.0.2:8090'}\nhttp_audio: {enabled: true}", ""},
		{"management-ipv4-any-ipv6-audio", "rtmp: {disabled: true}\nhttp: {listen: '0.0.0.0:8090'}\nhttp_audio: {enabled: true, listen: '[::1]:8090'}", "separate"},
		{"ephemeral", "rtmp: {disabled: true}\nhttp: {listen: '127.0.0.1:0'}\nhttp_audio: {enabled: true, listen: '127.0.0.1:0'}", ""},
		{"rate", "http_audio: {enabled: true}\nstream: {audio_sample_rate: 96000}", "audio_sample_rate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Load([]byte(tc.yaml), lookup)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "legacy" && (c.RTMP.Disabled || c.HTTPAudio.Enabled) {
				t.Fatal("legacy output defaults changed")
			}
			if c.RTMP.Disabled && c.OutputURL() != "" {
				t.Fatal("unexpected RTMP URL in audio-only mode")
			}
		})
	}
}
