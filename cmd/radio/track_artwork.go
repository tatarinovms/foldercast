package main

import (
	"bytes"
	"context"
	"image"
	"os"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/player"
	"folder-radio/internal/source"
)

type trackArtwork struct {
	cover    *image.RGBA
	duration float64
}

type trackArtworkLoader func(context.Context, *os.File) trackArtwork

func newTrackArtworkLoader(cfg config.VideoTemplate, art *artwork, ffprobe string) trackArtworkLoader {
	return func(ctx context.Context, f *os.File) trackArtwork {
		duration, data := source.TrackArtwork(ctx, ffprobe, art.ffmpeg, f, cfg.TrackCover)
		var cover *image.RGBA
		if ctx.Err() == nil && len(data) != 0 {
			cover, _ = decodeTemplateLayer(data, max(1, art.width/3), max(1, art.height/2))
		}
		return trackArtwork{cover, duration}
	}
}

type playbackFrame struct {
	scene   *artworkScene
	attempt uint64
	cover   *image.RGBA
	bar     int
}

func (a *App) updatePlaybackArtwork(ctx context.Context) {
	art, cfg := a.art, a.cfg.Video.Template
	tick := time.NewTicker(125 * time.Millisecond)
	defer tick.Stop()
	var active, requested uint64
	var metadata trackArtwork
	var read *playbackArtworkRead
	defer func() {
		if read != nil {
			read.cancel()
			<-read.result
		}
	}()
	var last playbackFrame
	var nextBar time.Time
	lastErr := ""
	for ctx.Err() == nil {
		playback, scene := a.pl.VideoPlayback(), art.scene.Load()
		if scene != nil {
			id := playback.Attempt
			if !scene.primary {
				id = 0
			}
			if id != active {
				active, requested, metadata = id, 0, trackArtwork{}
				if read != nil {
					read.cancel()
				}
			}
			if read != nil {
				select {
				case result := <-read.result:
					if id != 0 && id == requested {
						metadata = result
					}
					read.cancel()
					read = nil
				default:
				}
			}
			if read == nil && id != 0 && id != requested {
				requested = id
				read = a.startPlaybackArtworkRead(ctx, playback)
			}

			frame := playbackFrame{scene, playback.Attempt, metadata.cover, -1}
			if cfg.ShowProgressBar && metadata.duration > 0 {
				width := art.width - 2*(min(art.width, art.height)/20)
				frame.bar = int(min(1, playback.Position/metadata.duration) * float64(width))
			}
			now := time.Now()
			// Update at most four times a second for movement of the bar alone.
			// Changes of track, layer, or duration availability bypass that limit.
			urgent := frame.scene != last.scene || frame.attempt != last.attempt || frame.cover != last.cover || (frame.bar < 0) != (last.bar < 0)
			if frame != last && (urgent || !now.Before(nextBar)) {
				ok, err := a.publishPlaybackFrame(ctx, frame)
				if err != nil {
					msg := a.redact(err.Error())
					if msg != lastErr {
						a.log.Warn("cannot publish playback artwork", "error", msg)
					}
					lastErr = msg
				} else if ok {
					last, nextBar, lastErr = frame, now.Add(250*time.Millisecond), ""
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type playbackArtworkRead struct {
	cancel context.CancelFunc
	result <-chan trackArtwork
}

func (a *App) startPlaybackArtworkRead(ctx context.Context, playback player.VideoPlayback) *playbackArtworkRead {
	readCtx, cancel := context.WithCancel(ctx)
	out := make(chan trackArtwork, 1)
	go func() {
		var result trackArtwork
		f, err := playback.Open()
		if err == nil {
			result = a.loadTrackArtwork(readCtx, f)
			_ = f.Close()
		}
		out <- result
	}()
	return &playbackArtworkRead{cancel, out}
}

func (a *App) publishPlaybackFrame(ctx context.Context, frame playbackFrame) (bool, error) {
	art, scene := a.art, frame.scene
	data := scene.static
	if frame.cover != nil || frame.bar >= 0 {
		cover := frame.cover
		if cover == nil {
			cover = scene.cover
		}
		var err error
		data, err = composeTemplate(scene.base, scene.logo, cover, frame.bar, art.width, art.height)
		if err != nil {
			return false, err
		}
	}
	if bytes.Equal(art.published, data) {
		return true, nil
	}
	path, err := art.stage(data)
	if err != nil {
		return false, err
	}
	defer os.Remove(path)
	if ctx.Err() != nil || art.scene.Load() != scene {
		return false, nil
	}
	return a.pl.CommitVideo(frame.attempt, func() error { return art.commit(path, data) })
}
