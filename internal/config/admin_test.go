package config

import (
	"strings"
	"testing"
)

func TestAdminConfig(t *testing.T) {
	const token = "fixture-operator-password-0123456789"
	const enabled = "\nhttp:\n  admin_enabled: true\n"
	for _, tc := range []struct {
		name, listen, password, state string
		ok                            bool
	}{
		{"ipv4 loopback", "127.0.0.1:8080", token, "state.json", true},
		{"ipv6 loopback", "[::1]:8080", token, "state.json", true},
		{"wildcard", ":8080", token, "state.json", false},
		{"all IPv4", "0.0.0.0:8080", token, "state.json", false},
		{"hostname", "localhost:8080", token, "state.json", false},
		{"missing token", "127.0.0.1:8080", "", "state.json", false},
		{"short token", "127.0.0.1:8080", "short", "state.json", false},
		{"unsafe token", "127.0.0.1:8080", token + ":\n", "state.json", false},
		{"no persistence", "127.0.0.1:8080", token, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load([]byte(minimalYAML(enabled)), lookupFrom(map[string]string{
				"RADIO_HTTP_LISTEN": tc.listen, "RADIO_HTTP_ADMIN_TOKEN": tc.password, "RADIO_AUDIO_STATE_FILE": tc.state,
			}))
			if (err == nil) != tc.ok || (err == nil && (!cfg.HTTP.AdminEnabled || cfg.HTTP.AdminToken != token)) {
				t.Fatalf("unexpected result: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Fatal("validation exposed a secret")
			}
		})
	}
	if _, err := Load([]byte(minimalYAML(enabled+"  admin_token: "+token+"\n")), lookupFrom(nil)); err == nil {
		t.Fatal("accepted admin token from YAML")
	}
	cfg, err := Load([]byte(minimalYAML("")), lookupFrom(map[string]string{
		"RADIO_HTTP_ADMIN_ENABLED": "true", "RADIO_HTTP_ADMIN_TOKEN": token,
	}))
	if err != nil || !cfg.HTTP.AdminEnabled || cfg.HTTP.Listen != "127.0.0.1:8080" || cfg.HTTP.AdminHTTPSOrigin != "" || cfg.HTTP.AdminSettingsWrite {
		t.Fatalf("could not opt in via environment, or opt-in defaults changed: %v", err)
	}
}

func TestAdminHTTPSOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		ok     bool
	}{
		{"https://radio.example.test", true}, {"https://radio.example.test:8443", true}, {"https://10.77.0.10", true},
		{"http://radio.example.test", false}, {"https://user:password@radio.example.test", false},
		{"https://radio.example.test/", false}, {"https://radio.example.test/ap", false},
		{"https://radio.example.test?query", false}, {"https://radio.example.test#", false},
		{"https://RADIO.example.test", false}, {"https://radio.example.test:443", false},
		{"https://radio.example.test:", false}, {"https://radio.example.test:0", false},
		{"https://radio.example.test:08443", false}, {"https://127.1:8443", false},
	} {
		cfg, err := Load([]byte(minimalYAML("")), lookupFrom(map[string]string{
			"RADIO_HTTP_ADMIN_ENABLED": "true", "RADIO_HTTP_ADMIN_TOKEN": "synthetic-test-settings-token-1234567",
			"RADIO_HTTP_ADMIN_HTTPS_ORIGIN": tc.origin, "RADIO_HTTP_ADMIN_SETTINGS_WRITE": "1",
		}))
		if (err == nil) != tc.ok || err == nil && (cfg.HTTP.AdminHTTPSOrigin != tc.origin || !cfg.HTTP.AdminSettingsWrite) {
			t.Errorf("unexpected validation for %q: %v", tc.origin, err)
		}
	}
}
