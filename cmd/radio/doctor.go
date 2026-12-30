package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/source"
)

const (
	doctorRead   = 4
	doctorWrite  = 2
	doctorSearch = 1
)

type doctorReport struct {
	out    io.Writer
	lines  []string
	failed bool
}

// Only fixed messages, field names and generated indices reach the report.
// Config parser errors, paths, filenames, URLs and tool output are not safe.
func (r *doctorReport) check(level, check, detail string) {
	r.lines = append(r.lines, strings.ToLower(level)+" "+check)
	fmt.Fprintf(r.out, "%s %s: %s\n", level, check, detail)
	r.failed = r.failed || level == "FAIL"
}

func (r *doctorReport) require(ok bool, check, pass, fail string) {
	if ok {
		r.check("PASS", check, pass)
	} else {
		r.check("FAIL", check, fail)
	}
}

func doctorCommand(parent context.Context, args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("foldercast doctor", flag.ContinueOnError)
	path := fs.String("config", "config.yaml", "path to the YAML configuration file")
	failOn := fs.Bool("fail-on-warnings", false, "return failure when diagnostics contain warnings")
	// flag.Parse errors can include the original argument; don't echo it.
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if err != nil || fs.NArg() != 0 {
		fmt.Fprintln(errOut, "Usage: foldercast doctor [-config path] [--fail-on-warnings]")
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	r := doctorReport{out: out}
	cfg := r.configuration(*path)
	ffmpeg, _ := exec.LookPath("ffmpeg")
	r.tools(ctx, cfg, ffmpeg)
	if cfg != nil {
		r.files(ctx, cfg, ffmpeg)
	}
	if ctx.Err() != nil {
		r.check("FAIL", "diagnostics", "interrupted or diagnostic time budget exceeded")
	}
	r.check("SKIP", "endpoints", "no listener bind, DNS lookup, RTMP, HTTP or Kuma request attempted")
	if r.failed {
		return 1
	}
	if *failOn {
		for _, line := range r.lines {
			if strings.HasPrefix(line, "warn ") {
				return 1
			}
		}
	}
	return 0

}

func (r *doctorReport) configuration(path string) *config.Config {
	f, err := source.OpenLocalMedia(path)
	r.require(err == nil, "config.read", "readable nonempty regular file", "cannot open configuration as a nonempty regular file")
	if err != nil {
		return nil
	}
	defer f.Close()
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		r.check("FAIL", "config.validate", "could not read configuration within diagnostic size limit")
		return nil
	}
	cfg, err := config.Load(data, os.LookupEnv)
	if err != nil {
		r.check("FAIL", "config.validate", "invalid YAML, environment or startup configuration (details withheld)")
		return nil
	}
	if err := cfg.ValidateWritableOutputs(path); err != nil {
		// ValidateWritableOutputs returns only fixed diagnostics and field names.
		r.check("FAIL", "config.validate", err.Error())
		return nil
	}
	r.check("PASS", "config.validate", "YAML, environment overrides and startup validation passed")
	_, port, err := net.SplitHostPort(cfg.HTTP.Listen)
	r.require(err == nil && port != "", "http.listen", "host/port syntax valid", "expected a host and port")
	if !cfg.RTMP.Disabled {
		r.require(doctorRTMPScheme(cfg.OutputURL()) != "", "rtmp.output", "RTMP URL syntax valid", "expected an RTMP-family URL with host")
	}
	if cfg.UptimeKuma.Enabled {
		u, err := url.Parse(cfg.UptimeKuma.PushURL)
		r.require(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "", "uptime_kuma.push_url", "HTTP(S) URL syntax valid", "expected an HTTP(S) URL with host")
	}
	if cfg.HTTP.AdminEnabled && cfg.HTTP.AdminSettingsWrite {
		r.require(config.SettingsStorageAvailable(path, cfg, data) && doctorReplaceable(path), "http.admin_settings_write", "configuration meets Settings storage checks", "configuration does not meet Settings storage checks")
	}
	return cfg
}

func doctorRTMPScheme(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" && slices.Contains([]string{"rtmp", "rtmps", "rtmpt", "rtmpts", "rtmpe", "rtmpte"}, u.Scheme) {
		return u.Scheme
	}
	return ""
}

func doctorCmd(ctx context.Context, tool string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.WaitDelay = time.Second
	return cmd, cancel
}

func doctorCapabilities(ctx context.Context, tool, list string, required []string) bool {
	cmd, cancel := doctorCmd(ctx, tool, "-hide_banner", list)
	defer cancel()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	found := map[string]bool{}
	output := false
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if list == "-protocols" {
			if len(f) == 1 && f[0] == "Output:" {
				output = true
			} else if output && len(f) == 1 {
				found[f[0]] = true
			}
		} else if len(f) > 2 && f[1] != "=" {
			for _, name := range strings.Split(f[1], ",") {
				found[name] = true
			}
		}
	}
	for _, name := range required {
		if !found[name] {
			return false
		}
	}
	return true
}

func (r *doctorReport) tools(ctx context.Context, cfg *config.Config, ffmpeg string) {
	r.require(ffmpeg != "", "ffmpeg.path", "executable found in PATH", "install FFmpeg or fix PATH")
	if ffmpeg != "" && cfg != nil {
		encoders := []string{"pcm_s16le"}
		filters := []string{"anullsrc", "aformat", "aresample"}
		muxers := []string{"s16le", "null"}
		protocols := []string{"pipe", "file"}
		if !cfg.RTMP.Disabled {
			encoders = append(encoders, "libx264", "aac", "mjpeg")
			filters = append(filters, "drawtext", "smptehdbars", "scroll", "scale", "pad", "format", "setsar", "fps")
			muxers = append(muxers, "flv", "image2pipe")
			if scheme := doctorRTMPScheme(cfg.OutputURL()); scheme != "" {
				protocols = append(protocols, scheme)
			}
		}
		if cfg.HTTPAudio.Enabled {
			encoders = append(encoders, "libmp3lame")
			muxers = append(muxers, "mp3")
		}
		if cfg.Audio.Processing.NormalizeLUFS != 0 {
			filters = append(filters, "loudnorm")
		}
		for _, item := range []struct {
			name, option string
			required     []string
		}{
			{"encoders", "-encoders", encoders}, {"filters", "-filters", filters}, {"muxers", "-muxers", muxers},
			{"protocols", "-protocols", protocols},
		} {
			// These names are a static allowlist, including the validated scheme.
			r.require(doctorCapabilities(ctx, ffmpeg, item.option, item.required), "ffmpeg."+item.name, "required capabilities listed", "cannot list or missing one of: "+strings.Join(item.required, ", "))
		}
		// s16le and lavfi are equivalent synthetic-input sources; either is sufficient.
		r.require(doctorCapabilities(ctx, ffmpeg, "-demuxers", []string{"s16le"}) ||
			doctorCapabilities(ctx, ffmpeg, "-demuxers", []string{"lavfi"}), "ffmpeg.inputs",
			"synthetic input available", "cannot list or missing s16le/lavfi")
		r.smokeOutputs(ctx, cfg, ffmpeg)
	} else if ffmpeg != "" {
		cmd, cancel := doctorCmd(ctx, ffmpeg, "-version")
		r.require(cmd.Run() == nil, "ffmpeg.version", "executable runs", "executable failed to run")
		cancel()
		r.check("SKIP", "ffmpeg.capabilities", "requires valid configuration")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		r.check("WARN", "ffprobe", "optional executable not found")
		return
	}
	// Probe a tiny in-memory PCM WAV, not an operator-supplied URL or playlist.
	wave := make([]byte, 44+160)
	copy(wave, "RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data")
	binary.LittleEndian.PutUint32(wave[4:], uint32(len(wave)-8))
	binary.LittleEndian.PutUint32(wave[40:], uint32(len(wave)-44))
	cmd, cancel := doctorCmd(ctx, probe, "-v", "error", "-protocol_whitelist", "pipe", "-f", "wav", "-select_streams", "a:0", "-show_entries", "stream=codec_type", "-of", "csv=p=0", "pipe:0")
	defer cancel()
	cmd.Stdin = strings.NewReader(string(wave))
	out, err := cmd.Output()
	if err == nil && strings.TrimSpace(string(out)) == "audio" {
		r.check("PASS", "ffprobe", "identified a synthetic audio stream")
	} else {
		r.check("WARN", "ffprobe", "optional probe failed on synthetic audio")
	}
}

// Use bounded synthetic sources and encode to a discarded pipe, never the
// configured destination. drawtext is listed, not run (fontconfig may cache).
func (r *doctorReport) smokeOutputs(ctx context.Context, cfg *config.Config, tool string) {
	check := func(name string, args ...string) {
		common := []string{"-v", "error", "-nostdin", "-xerror", "-abort_on", "empty_output", "-protocol_whitelist", "pipe"}
		args = append(args, "pipe:1")
		cmd, cancel := doctorCmd(ctx, tool, append(common, args...)...)
		defer cancel()
		r.require(cmd.Run() == nil, name, "encoded a synthetic sample to a local pipe", "synthetic encode failed; check FFmpeg and encoder settings")
	}
	if !cfg.RTMP.Disabled {
		check("ffmpeg.local_flv", "-f", "lavfi", "-i", "smptehdbars=size=160x90:rate=25", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
			"-map", "0:v:0", "-map", "1:a:0", "-t", "0.12", "-pix_fmt", "yuv420p", "-threads", "1", "-c:v", "libx264", "-preset", cfg.Stream.Preset,
			"-b:v", cfg.Stream.VideoBitrate, "-c:a", "aac", "-b:a", cfg.Stream.AudioBitrate, "-ar", strconv.Itoa(cfg.Stream.AudioSampleRate), "-f", "flv")
	}
	if cfg.HTTPAudio.Enabled {
		check("ffmpeg.local_mp3", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "0.12", "-c:a", "libmp3lame", "-b:a", "128k", "-f", "mp3")
	}
}

func doctorReplaceable(path string) bool {
	dir := filepath.Dir(path)
	if !doctorAccess(dir, doctorWrite|doctorSearch) {
		return false
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !info.Mode().IsRegular() || !doctorAccess(path, doctorRead) {
		return false
	}
	parent, err := os.Stat(dir)
	return err == nil && parent.IsDir() && (parent.Mode()&os.ModeSticky == 0 || doctorOwns(parent) || doctorOwns(info))
}

func (r *doctorReport) files(ctx context.Context, cfg *config.Config, ffmpeg string) {
	r.require(doctorAccess(os.TempDir(), doctorWrite|doctorSearch), "runtime.temp", "temporary directory permits write and search", "temporary directory not writable/searchable")
	if cfg.Audio.StateFile != "" {
		r.require(doctorReplaceable(cfg.Audio.StateFile), "audio.state_file", "destination absent or readable; parent permits atomic replacement", "need a searchable writable parent and, if present, a readable regular file")
	}
	if cfg.Video.ShowNowPlaying {
		r.require(doctorReplaceable(cfg.Video.NowPlayingFile), "video.now_playing_file", "destination absent or readable; parent permits atomic replacement", "need a searchable writable parent and, if present, a readable regular file")
	}
	if cfg.Audio.Folder == "" && len(cfg.Audio.Folders) == 0 {
		r.check("WARN", "audio.library", "no folders configured; fallback only")
	}
	if cfg.Audio.Folder != "" {
		r.library(ctx, "audio.folder", cfg.Audio.Folder, cfg.Audio, ffmpeg)
	}
	names := make([]string, 0, len(cfg.Audio.Folders))
	for name := range cfg.Audio.Folders {
		names = append(names, name)
	}
	slices.Sort(names)
	for i, name := range names {
		r.library(ctx, "audio.folders["+strconv.Itoa(i+1)+"]", cfg.Audio.Folders[name].Path, cfg.Audio, ffmpeg)
	}
	if cfg.Audio.FallbackFile == "" {
		r.check("PASS", "audio.fallback_file", "built-in silence selected")
	} else {
		r.media(ctx, ffmpeg, "audio.fallback_file", cfg.Audio.FallbackFile, false)
	}
	if cfg.Audio.JingleEveryNTracks > 0 {
		r.media(ctx, ffmpeg, "audio.jingle", cfg.Audio.Jingle, false)
		for i, path := range cfg.Audio.Jingles {
			r.media(ctx, ffmpeg, "audio.jingles["+strconv.Itoa(i+1)+"]", path, false)
		}
	}
	for i, path := range cfg.Audio.HourlyJingles {
		r.media(ctx, ffmpeg, "audio.hourly_jingles["+strconv.Itoa(i+1)+"]", path, false)
	}
	if cfg.RTMP.Disabled {
		r.check("SKIP", "video.media", "RTMP disabled")
		return
	}
	if cfg.Video.PrimaryImage() == "" {
		r.check("WARN", "video.primary", "no primary image; fallback selected")
	} else {
		r.media(ctx, ffmpeg, "video.primary", cfg.Video.PrimaryImage(), true)
	}
	if cfg.Video.FallbackImage == "" {
		r.check("PASS", "video.fallback_image", "built-in test card selected")
	} else {
		r.media(ctx, ffmpeg, "video.fallback_image", cfg.Video.FallbackImage, true)
	}
	if cfg.Video.Template.Enabled {
		r.media(ctx, ffmpeg, "video.template.logo", cfg.Video.Template.Logo, true)
		r.media(ctx, ffmpeg, "video.template.cover", cfg.Video.Template.Cover, true)
	}
	if cfg.Video.FontPath != "" {
		f, err := source.OpenLocalMedia(cfg.Video.FontPath)
		if err == nil {
			f.Close()
		}
		r.require(err == nil, "video.font_path", "readable nonempty regular file", "cannot open font file")
	}
}

func (r *doctorReport) media(ctx context.Context, ffmpeg, name, path string, video bool) {
	if path == "" {
		return
	}
	f, err := source.OpenLocalMedia(path)
	if err != nil {
		r.check("FAIL", name, "cannot open configured media as a nonempty regular file")
		return
	}
	defer f.Close()
	if ffmpeg == "" {
		r.check("SKIP", name, "readable; decode requires FFmpeg")
		return
	}
	r.require(doctorDecode(ctx, ffmpeg, f, video), name, "decoded local media sample", "cannot decode local sample; check media format and integrity")
}

func doctorDecode(ctx context.Context, ffmpeg string, f *os.File, video bool) bool {
	// Allow harmless single-file containers only; never let playlists select
	// inputs. A seekable inherited descriptor works even for tail-indexed MP4.
	formats := "aac,ac3,aiff,alac,amr,ape,asf,au,avi,caf,dts,eac3,flac,flv,matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,mp3,mpc,mpc8,mpeg,mpegts,ogg,oma,rm,tta,wav,wv"
	if video {
		formats = "apng,bmp_pipe,gif,jpeg_pipe,jpegls_pipe,jpegxl_pipe,png_pipe,ppm_pipe,tiff_pipe,webp_pipe"
	}
	args := []string{"-v", "error", "-nostdin", "-xerror", "-abort_on", "empty_output", "-threads", "1", "-max_alloc", "67108864", "-max_pixels", "16777216", "-protocol_whitelist", "file,pipe", "-format_whitelist", formats, "-i", "/proc/self/fd/3"}
	if video {
		args = append(args, "-map", "0:v:0", "-frames:v", "1")
	} else {
		args = append(args, "-map", "0:a:0", "-t", "0.25")
	}
	args = append(args, "-f", "null", "-")
	cmd, cancel := doctorCmd(ctx, ffmpeg, args...)
	defer cancel()
	cmd.ExtraFiles = []*os.File{f}
	return cmd.Run() == nil
}

func (r *doctorReport) library(ctx context.Context, name, path string, audio config.Audio, ffmpeg string) {
	if !doctorAccess(path, doctorRead|doctorSearch) {
		r.check("FAIL", name, "directory not readable/searchable")
		return
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		r.check("FAIL", name, "cannot open directory")
		return
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !info.IsDir() {
		r.check("FAIL", name, "expected a directory")
		return
	}
	r.check("PASS", name, "directory readable/searchable")
	if ffmpeg == "" {
		r.check("SKIP", name+".sample", "requires FFmpeg")
		return
	}
	entries, samples := 512, 8
	var sample func(*os.File, string, int) bool
	sample = func(dir *os.File, path string, depth int) bool {
		for ctx.Err() == nil && entries > 0 && samples > 0 {
			entry, err := dir.ReadDir(1)
			if err != nil || len(entry) == 0 {
				return false
			}
			entries--
			e := entry[0]
			p := filepath.Join(path, e.Name())
			if e.IsDir() && audio.Recursive && depth < 16 && !strings.HasPrefix(e.Name(), ".") {
				if sub, err := os.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0); err == nil {
					ok := sample(sub, p, depth+1)
					sub.Close()
					if ok {
						return true
					}
				}
			}
			if !e.Type().IsRegular() || !slices.Contains(audio.Extensions, strings.ToLower(filepath.Ext(p))) {
				continue
			}
			samples--
			if f, err := source.OpenLocalMedia(p); err == nil {
				ok := doctorDecode(ctx, ffmpeg, f, false)
				f.Close()
				if ok {
					return true
				}
			}
		}
		return false
	}
	if sample(dir, path, 0) {
		r.check("PASS", name+".sample", "at least one library audio sample decoded")
	} else {
		r.check("WARN", name+".sample", "no decodable audio found in bounded sample; fallback may be used")
	}
}
