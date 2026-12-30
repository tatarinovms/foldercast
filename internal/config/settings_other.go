//go:build !linux

package config

func openSettingsFile(string) (settingsFile, error) { return nil, ErrSettingsStorage }
