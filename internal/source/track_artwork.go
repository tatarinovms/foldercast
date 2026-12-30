package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"strconv"
	"time"
)

const MaxArtworkBytes = 16 << 20

// TrackArtwork reads only the first audio stream's duration and an attached
// JPEG/PNG picture. Bad or unavailable metadata is not an audio error.
func TrackArtwork(ctx context.Context, ffprobe, ffmpeg string, f *os.File, wantCover bool) (duration float64, cover []byte) {
	if ffprobe == "" {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// Restrict both protocols and demuxers. In particular, never interpret
	// the descriptor as a playlist, manifest, or concat script. MOV external
	// data references are disabled by default (do not enable them).
	input := []string{"-protocol_whitelist", "file,pipe", "-format_whitelist", "mp3,flac,ogg,wav,mov,aac,matroska,webm,aiff,ape,asf,wv,mpc,mpc8,tta,au,ac3,eac3,dts,dsf,dsdiff,amr,caf",
		"-max_alloc", "33554432", "-max_pixels", "4194304", "-threads", "1", "-max_streams", "32", "-probesize", "2097152", "-analyzeduration", "2000000", "-max_probe_packets", "128", "-i", "/proc/self/fd/3"}
	args := append([]string{"-v", "error"}, input...)
	args = append(args, "-show_entries", "stream=index,codec_type,codec_name,duration:stream_disposition=attached_pic:format=duration", "-of", "json")
	data := artworkCommand(ctx, ffprobe, f, 64<<10, args)
	var info struct {
		Streams []struct {
			Index       int
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Duration    string
			Disposition struct {
				Attached int `json:"attached_pic"`
			}
		}
		Format struct{ Duration string }
	}
	if json.Unmarshal(data, &info) != nil {
		return 0, nil
	}
	audio, coverIndex, otherTimed := false, -1, false
	for _, stream := range info.Streams {
		switch {
		case !audio && stream.Type == "audio":
			audio, duration = true, artworkDuration(stream.Duration)
		case stream.Type == "video" && stream.Disposition.Attached == 1:
			if coverIndex < 0 && (stream.Codec == "mjpeg" || stream.Codec == "png") {
				coverIndex = stream.Index
			}
		default:
			otherTimed = true
		}
	}
	if !audio {
		return 0, nil
	}
	if duration == 0 && !otherTimed {
		duration = artworkDuration(info.Format.Duration)
	}
	if wantCover && coverIndex >= 0 {
		args := append([]string{"-v", "error", "-nostdin"}, input...)
		args = append(args, "-map", "0:"+strconv.Itoa(coverIndex), "-frames:v", "1", "-c:v", "copy", "-f", "image2pipe", "pipe:1")
		cover = artworkCommand(ctx, ffmpeg, f, MaxArtworkBytes, args)
	}
	return duration, cover
}

func artworkDuration(s string) float64 {
	d, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 {
		return 0
	}
	return d
}

type artworkBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *artworkBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, errors.New("artwork output limit exceeded")
	}
	return b.buf.Write(p)
}

func artworkCommand(ctx context.Context, path string, f *os.File, limit int, args []string) []byte {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.ExtraFiles = []*os.File{f}
	cmd.WaitDelay = 200 * time.Millisecond
	out := artworkBuffer{limit: limit}
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil
	}
	return out.buf.Bytes()
}
