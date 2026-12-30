package config

import (
	"fmt"
	"time"
)

// Processing controls playlist and jingle PCM. Each zero value disables its effect.
type Processing struct {
	NormalizeLUFS int      `yaml:"normalize_lufs"`
	LimiterDBFS   int      `yaml:"limiter_dbfs"`
	FadeDuration  Duration `yaml:"fade_duration"`
}

func (p Processing) validate() error {
	if p.NormalizeLUFS != 0 && (p.NormalizeLUFS < -30 || p.NormalizeLUFS > -5) {
		return fmt.Errorf("audio.processing.normalize_lufs must be 0 or an integer in -30..-5")
	}
	if p.LimiterDBFS != 0 && (p.LimiterDBFS < -12 || p.LimiterDBFS > -1) {
		return fmt.Errorf("audio.processing.limiter_dbfs must be 0 or an integer in -12..-1")
	}
	if fade := p.FadeDuration.Duration(); fade != 0 && (fade < time.Millisecond || fade > 100*time.Millisecond) {
		return fmt.Errorf("audio.processing.fade_duration must be 0 or in 1ms..100ms")
	}
	return nil
}
