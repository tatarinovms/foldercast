//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDoctorUnprivilegedPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged UID; root can bypass mode bits")
	}
	ffmpeg, _ := localMediaTools(t)
	dir := t.TempDir()
	music := filepath.Join(dir, "private-library")
	state := filepath.Join(dir, "private-state")
	for _, d := range []string{music, state} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	track := filepath.Join(music, "private-track.wav")
	fallback := filepath.Join(dir, "private-fallback.wav")
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "0.3", track)
	wave, err := os.ReadFile(track)
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, fallback, wave)
	stateFile := filepath.Join(state, "private-checkpoint.json")
	const checkpoint = "existing bytes\n"
	// Atomic replacement needs directory write permission, not file write permission.
	if err := os.WriteFile(stateFile, []byte(checkpoint), 0o400); err != nil {
		t.Fatal(err)
	}
	yaml := filepath.Join(dir, "private-config.yaml")
	const destination = "rtmp://127.0.0.1:1/live/doctor-secret-fixture"
	image := filepath.Join(dir, "private-image.ppm")
	solidArtwork(t, image, []byte{30, 70, 95})
	fixtureFile(t, yaml, []byte(fmt.Sprintf(`rtmp: {full_url: %q}
audio: {folder: %q, fallback_file: %q, state_file: %q}
video: {image: %q, show_now_playing: false}
`, destination, music, fallback, stateFile, image)))

	for _, tc := range []struct {
		name, target, failed string
		mode                 os.FileMode
	}{
		{name: "read-only state file in writable directory"},
		{name: "library without read", target: music, mode: 0o100, failed: "audio.folder"},
		{name: "library without search", target: music, mode: 0o400, failed: "audio.folder"},
		{name: "unreadable media", target: fallback, mode: 0, failed: "audio.fallback_file"},
		{name: "unwritable state parent", target: state, mode: 0o500, failed: "audio.state_file"},
		{name: "unreadable existing state", target: stateFile, mode: 0, failed: "audio.state_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := []string{"audio.folder", "audio.folder.sample", "audio.fallback_file", "audio.state_file", "video.primary"}
			wantCode := 0
			if tc.target != "" {
				info, err := os.Stat(tc.target)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(tc.target, tc.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(tc.target, info.Mode().Perm()); err != nil {
						t.Error(err)
					}
				})
				wantCode = 1
			}
			var out, stderr bytes.Buffer
			got := doctorCommand(context.Background(), []string{"-config", yaml, "--fail-on-warnings"}, &out, &stderr)
			report := out.String() + stderr.String()
			for _, fragment := range []string{dir, "private-", destination, "doctor-secret-fixture"} {
				if strings.Contains(report, fragment) {
					t.Fatalf("doctor leaked fixture data: %s", report)
				}
			}
			if got != wantCode || !strings.Contains(report, "SKIP endpoints:") {
				t.Fatalf("doctor returned %d, want %d:\n%s", got, wantCode, report)
			}
			for _, check := range checks {
				level := "PASS "
				if check == tc.failed {
					level = "FAIL "
				} else if check == "audio.folder.sample" && tc.failed == "audio.folder" {
					if strings.Contains(report, check+":") {
						t.Error("doctor attempted to sample the denied library")
					}
					continue
				}
				if !strings.Contains(report, level+check+":") {
					t.Errorf("missing %s%s:\n%s", level, check, report)
				}
			}
		})
	}
	if b, err := os.ReadFile(stateFile); err != nil || string(b) != checkpoint {
		t.Fatalf("doctor modified checkpoint: %q, %v", b, err)
	}
}
