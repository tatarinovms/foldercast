// Package streamer builds FFmpeg command lines and supervises the long-lived
// encoding process (stderr logging with secret redaction, progress watchdog,
// graceful stop).
package streamer

import (
	"fmt"
	"strconv"
	"strings"

	"folder-radio/internal/config"
	"folder-radio/internal/source"
)

// progressPipeFD is the child file descriptor of the FFmpeg -progress pipe.
const progressPipeFD = 3

// BuildInput describes one FFmpeg pipeline to build arguments for.
type BuildInput struct {
	Config    *config.Config
	Mode      string // config.ModeNormal or config.ModeFallback
	FontFile  string // absolute path to the resolved TTF font
	TextFile  string // optional private drawtext input
	OutputURL string // full RTMP URL including the stream key
	Artwork   string // optional private, atomically refreshed fixed-format JPEG
	Template  source.TemplateText
}

// BuildArgs returns the FFmpeg arguments (without the binary path) for the
// requested mode. Progress reporting options are appended by the Runner.
func BuildArgs(in BuildInput) []string {
	if in.Mode == config.ModeFallback {
		return buildFallbackArgs(in)
	}
	return buildNormalArgs(in)
}

func buildNormalArgs(in BuildInput) []string {
	c := in.Config
	fps := c.Video.FPS
	gop := strconv.Itoa(c.GOP())
	rate := strconv.Itoa(c.Stream.AudioSampleRate)
	vb := c.Stream.VideoBitrate

	iv := source.ImageVideo{
		Width:          c.Video.Width,
		Height:         c.Video.Height,
		FPS:            fps,
		ShowNowPlaying: c.Video.ShowNowPlaying,
		NowPlayingFile: c.Video.NowPlayingFile,
		FontFile:       in.FontFile,
		Position:       c.Video.NPPosition,
		Margin:         c.Video.NPMargin,
		FontSize:       c.Video.NPFontSize,
		FontColor:      c.Video.NPColor,
		Template:       in.Template,
	}
	if in.TextFile != "" {
		iv.NowPlayingFile = in.TextFile
	}

	args := []string{
		"-hide_banner", "-loglevel", "warning",
	}
	if in.Artwork != "" {
		// Limit probing as well as read-ahead: otherwise FFmpeg may cache
		// several seconds of the first image before the real-time loop.
		// Each new image2 packet reopens the stable path.
		args = append(args, "-re", "-thread_queue_size", "2", "-probesize", "32", "-fpsprobesize", "0", "-threads", "1",
			"-f", "image2", "-pattern_type", "none", "-loop", "1", "-framerate", strconv.Itoa(fps), "-i", in.Artwork)
	} else {
		args = append(args, "-loop", "1", "-framerate", strconv.Itoa(fps), "-i", c.Video.Image)
	}
	args = append(args,
		// Audio: raw PCM pushed by the service into stdin (the service paces
		// writes in real time). Probing is disabled so FFmpeg opens the RTMP
		// output immediately instead of first reading seconds of PCM.
		"-probesize", "32", "-analyzeduration", "0",
		"-f", source.PCMFormat, "-ar", strconv.Itoa(source.SampleRate), "-ac", strconv.Itoa(source.Channels), "-i", "pipe:0",
		"-map", "0:v:0", "-map", "1:a:0",
		"-vf", iv.Filter(),
		"-c:v", "libx264", "-preset", c.Stream.Preset, "-tune", "stillimage",
		"-profile:v", "high", "-pix_fmt", "yuv420p",
		"-b:v", vb, "-minrate", vb, "-maxrate", vb, "-bufsize", doubleBitrate(vb),
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
	)
	args = append(args, audioEncodeArgs(c, rate)...)
	args = append(args,
		"-f", "flv", "-flvflags", "no_duration_filesize",
		in.OutputURL,
	)
	return args
}

func buildFallbackArgs(in BuildInput) []string {
	c := in.Config
	gop := strconv.Itoa(c.GOP())
	rate := strconv.Itoa(c.Stream.AudioSampleRate)
	vb := c.Stream.VideoBitrate

	fv := source.FallbackVideo{
		Width:    c.Video.Width,
		Height:   c.Video.Height,
		FPS:      c.Video.FPS,
		FontFile: in.FontFile,
	}

	args := []string{
		"-hide_banner", "-loglevel", "warning",
		"-re", "-f", "lavfi", "-i", fv.Input(),
		"-re", "-f", "lavfi", "-i", source.FallbackAudioInput(source.SampleRate),
		"-map", "0:v:0", "-map", "1:a:0",
		"-vf", fv.Filter(),
		"-af", source.FallbackAudioFilter(),
		"-c:v", "libx264", "-preset", c.Stream.Preset,
		"-profile:v", "high", "-pix_fmt", "yuv420p",
		"-b:v", vb, "-minrate", vb, "-maxrate", vb, "-bufsize", doubleBitrate(vb),
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
	}
	args = append(args, audioEncodeArgs(c, rate)...)
	args = append(args,
		"-f", "flv", "-flvflags", "no_duration_filesize",
		in.OutputURL,
	)
	return args
}

func audioEncodeArgs(c *config.Config, rate string) []string {
	return []string{
		"-c:a", "aac", "-profile:a", "aac_low",
		"-b:a", c.Stream.AudioBitrate,
		"-ar", rate, "-ac", "2",
	}
}

// mp3Args emits a live stream without file-level seek headers and disables
// the bit reservoir so new listeners can decode from the next frame sync.
func mp3Args(rate int) []string {
	return []string{
		"-hide_banner", "-loglevel", "warning", "-nostdin",
		"-probesize", "32", "-analyzeduration", "0",
		"-f", source.PCMFormat, "-ar", strconv.Itoa(source.SampleRate), "-ac", strconv.Itoa(source.Channels), "-i", "pipe:0",
		"-c:a", "libmp3lame", "-b:a", "128k", "-ar", strconv.Itoa(rate), "-ac", "2", "-reservoir", "0",
		"-id3v2_version", "0", "-write_xing", "0", "-flush_packets", "1", "-f", "mp3", "pipe:1",
	}
}

// doubleBitrate returns twice the given bitrate string ("4000k" -> "8000k"),
// used for the CBR VBV buffer size.
func doubleBitrate(s string) string {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return s
	}
	n, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil {
		return s
	}
	return strconv.FormatInt(n*2, 10) + s[i:]
}

// withProgress inserts the -progress pipe:N and -nostats global options right
// before the output URL (the last argument).
func withProgress(args []string) []string {
	if len(args) == 0 {
		return args
	}
	out := make([]string, 0, len(args)+4)
	out = append(out, args[:len(args)-1]...)
	out = append(out, "-progress", fmt.Sprintf("pipe:%d", progressPipeFD), "-nostats", args[len(args)-1])
	return out
}
