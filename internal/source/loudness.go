package source

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// IntegratedLUFS measures the first audio stream on the same stereo PCM format
// used by playback. It never writes to the input or returns a partial result.
// The caller bounds the measurement with ctx.
func IntegratedLUFS(ctx context.Context, ffmpegPath string, f *os.File) (float64, bool) {
	filter := "aformat=sample_fmts=s16:sample_rates=" + strconv.Itoa(SampleRate) + ":channel_layouts=stereo,loudnorm=print_format=json"
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-nostdin", "-nostats", "-loglevel", "info", "-xerror",
		"-filter_threads", "1", "-protocol_whitelist", "file,pipe", "-threads", "1", "-i", "/proc/self/fd/3",
		"-map", "0:a:0", "-vn", "-sn", "-dn", "-af", filter, "-c:a", "pcm_s16le", "-threads", "1", "-f", "null", "-")
	cmd.ExtraFiles = []*os.File{f}
	cmd.WaitDelay = 250 * time.Millisecond
	tail := &tailBuffer{max: 4096}
	cmd.Stderr = tail
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		return 0, false
	}
	return parseIntegratedLUFS(tail.String())
}

func parseIntegratedLUFS(log string) (float64, bool) {
	i := strings.LastIndexByte(log, '{')
	if i < 0 {
		return 0, false
	}
	var result struct {
		InputI string `json:"input_i"`
	}
	// FFmpeg versions differ on whether the muxing summary follows the JSON.
	if json.NewDecoder(strings.NewReader(log[i:])).Decode(&result) != nil {
		return 0, false
	}
	lufs, err := strconv.ParseFloat(result.InputI, 64)
	// The absolute R128 gate is -70 LUFS. Silence and clips too short
	// to measure report -inf, not a gain to apply.
	return lufs, err == nil && !math.IsNaN(lufs) && lufs >= -70 && lufs <= 10
}
