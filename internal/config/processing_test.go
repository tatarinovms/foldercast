package config

import (
	"strings"
	"testing"
	"time"
)

func TestProcessingConfig(t *testing.T) {
	empty := lookupFrom(nil)
	cfg, err := Load([]byte(minimalYAML("")), empty)
	if err != nil || cfg.Audio.Processing != (Processing{}) {
		t.Fatalf("effects must default to off: cfg=%v err=%v", cfg != nil, err)
	}
	const yaml = `
audio:
  processing:
    normalize_lufs: -16
    limiter_dbfs: -2
    fade_duration: 0.075
`
	cfg, err = Load([]byte(minimalYAML(yaml)), empty)
	if err != nil || cfg.Audio.Processing != (Processing{-16, -2, Duration(75 * time.Millisecond)}) {
		t.Fatalf("valid processing config not loaded: %v", err)
	}
	cfg, err = Load([]byte(minimalYAML(yaml)), lookupFrom(map[string]string{
		"RADIO_AUDIO_NORMALIZE_LUFS": "0",
		"RADIO_AUDIO_LIMITER_DBFS":   "-3",
		"RADIO_AUDIO_FADE_DURATION":  "10ms",
	}))
	if err != nil || cfg.Audio.Processing != (Processing{0, -3, Duration(10 * time.Millisecond)}) {
		t.Fatalf("processing overrides not loaded: %v", err)
	}
	for _, tc := range []struct{ field, value string }{
		{"normalize_lufs", "-31"}, {"normalize_lufs", "1"},
		{"limiter_dbfs", "-13"}, {"limiter_dbfs", "1"},
		{"fade_duration", "101ms"}, {"fade_duration", "500us"}, {"fade_duration", "-1ms"},
	} {
		_, err := Load([]byte(minimalYAML("audio:\n  processing:\n    "+tc.field+": "+tc.value+"\n")), empty)
		if err == nil || !strings.Contains(err.Error(), "audio.processing."+tc.field) {
			t.Errorf("invalid %s: %s: %v", tc.field, tc.value, err)
		}
	}
}
