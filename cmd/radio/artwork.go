package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/source"
)

// FFmpeg's image2 demuxer reopens a looping single image for each packet.
// Publish only complete, identically formatted JPEGs at its private input
// path. No pipe/queue of raw frames and no dependency on the operator's image
// remaining accessible once a frame has been published.
type artwork struct {
	path, ffmpeg    string
	width, height   int
	card            []byte
	cardTextErr     error
	main, alternate cachedImage
	template        templateArtwork
	published       []byte
	scene           atomic.Pointer[artworkScene]
}

// Immutable after publication by the rescan loop. In playback-artwork mode,
// only the playback artwork worker writes frame.jpg after startup.
type artworkScene struct {
	base, static []byte
	logo, cover  *image.RGBA
	primary      bool
}

type cachedImage struct {
	stat os.FileInfo
	jpeg []byte
}

func newArtwork(ctx context.Context, dir string, cfg *config.Config, ffmpeg, font string) (*artwork, error) {
	// Cap the intermediate JPEG at 1280x720. The encoder still scales to
	// the configured output resolution and draws now-playing at that size.
	w, h := cfg.Video.Width, cfg.Video.Height
	if w > 1280 || h > 720 {
		ratio := min(1280/float64(w), 720/float64(h))
		w, h = max(2, int(float64(w)*ratio)&^1), max(2, int(float64(h)*ratio)&^1)
	}
	a := &artwork{path: filepath.Join(dir, "frame.jpg"), ffmpeg: ffmpeg, width: w, height: h}
	card := source.FallbackVideo{Width: w, Height: h, FPS: 1, FontFile: font}
	var err error
	a.card, err = a.render(ctx, nil, card.Input(), card.Filter())
	if err != nil && ctx.Err() == nil {
		// If this FFmpeg/font cannot draw the labels, bare bars still give
		// a usable fallback frame, including when now-playing is disabled.
		a.cardTextErr = err
		a.card, err = a.render(ctx, nil, card.Input(), "setsar=1")
	}
	if err != nil {
		return nil, fmt.Errorf("render built-in test card: %w", err)
	}
	if err := a.publish(a.card); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *artwork) render(ctx context.Context, file *os.File, input, filter string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-nostdin", "-filter_threads", "1", "-max_alloc", "67108864"}
	if file == nil {
		args = append(args, "-f", "lavfi", "-i", input)
	} else {
		args = append(args, "-protocol_whitelist", "file,pipe", "-threads", "1", "-max_pixels", "16777216", "-i", "/proc/self/fd/3")
	}
	args = append(args, "-map", "0:v:0", "-frames:v", "1", "-vf", filter,
		"-an", "-c:v", "mjpeg", "-threads", "1", "-pix_fmt", "yuvj420p", "-q:v", "3", "-f", "image2pipe", "pipe:1")
	cmd := exec.CommandContext(ctx, a.ffmpeg, args...)
	if file != nil {
		cmd.ExtraFiles = []*os.File{file}
	}
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("no decodable video frame")
	}
	return data, nil
}

func (a *artwork) load(ctx context.Context, path string, cache *cachedImage) ([]byte, error) {
	f, err := source.OpenLocalMedia(path)
	if err != nil {
		*cache = cachedImage{}
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		*cache = cachedImage{}
		return nil, err
	}
	if sameArtworkFile(st, cache.stat) {
		return cache.jpeg, nil
	}
	w, h := strconv.Itoa(a.width), strconv.Itoa(a.height)
	data, err := a.render(ctx, f, "", "scale="+w+":"+h+":force_original_aspect_ratio=decrease:force_divisible_by=2,pad="+w+":"+h+":(ow-iw)/2:(oh-ih)/2,setsar=1")
	if err != nil {
		*cache = cachedImage{}
		return nil, err
	}
	*cache = cachedImage{stat: st, jpeg: data}
	return data, nil
}

func sameArtworkFile(st, prev os.FileInfo) bool {
	return prev != nil && os.SameFile(st, prev) && st.Size() == prev.Size() &&
		st.ModTime().Equal(prev.ModTime()) && st.Sys().(*syscall.Stat_t).Ctim == prev.Sys().(*syscall.Stat_t).Ctim
}

func (a *artwork) publish(data []byte) error {
	if bytes.Equal(a.published, data) {
		return nil
	}
	path, err := a.stage(data)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	return a.commit(path, data)
}

func (a *artwork) stage(data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(a.path), ".frame-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (a *artwork) commit(path string, data []byte) error {
	if err := os.Rename(path, a.path); err != nil {
		return err
	}
	a.published = data
	return nil
}

func (a *artwork) refresh(ctx context.Context, video config.Video) (primary bool, primaryErr, fallbackErr error) {
	a.template.err = nil
	if path := video.PrimaryImage(); path != "" {
		data, err := a.load(ctx, path, &a.main)
		if err == nil {
			scene := artworkScene{base: data, static: data, primary: true}
			if video.Template.Enabled {
				a.template.load(video.Template, a.width, a.height)
				scene.logo, scene.cover = a.template.logo.img, a.template.cover.img
			}
			err = a.refreshScene(video.Template, &scene)
			if err == nil {
				return true, nil, nil
			}
		}
		primaryErr = err
	}
	data := a.card
	if video.FallbackImage != "" {
		if alt, err := a.load(ctx, video.FallbackImage, &a.alternate); err == nil {
			data = alt
		} else {
			fallbackErr = err
		}
	}
	if err := a.refreshScene(video.Template, &artworkScene{base: data, static: data}); err != nil {
		fallbackErr = err
	}
	return false, primaryErr, fallbackErr
}

func (a *artwork) refreshScene(cfg config.VideoTemplate, scene *artworkScene) error {
	prev := a.scene.Load()
	if prev != nil && prev.primary == scene.primary && prev.logo == scene.logo && prev.cover == scene.cover && bytes.Equal(prev.base, scene.base) {
		scene = prev
	} else {
		data, err := composeTemplate(scene.base, scene.logo, scene.cover, -1, a.width, a.height)
		if err != nil {
			a.template.err = errors.Join(a.template.err, err)
		} else {
			scene.static = data
		}
		a.scene.Store(scene)
	}
	if cfg.PlaybackArtwork() {
		// Seed the encoder input before the worker starts. Later rescans
		// only hand it a scene; a video-layer error must not gate PCM.
		if prev == nil {
			a.template.err = errors.Join(a.template.err, a.publish(scene.static))
		}
		return nil
	}
	return a.publish(scene.static)
}
