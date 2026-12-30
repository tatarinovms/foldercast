package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/nowplaying"
	"folder-radio/internal/source"
)

type templateArtwork struct {
	logo, cover templateLayer
	err         error
}

type templateLayer struct {
	stat os.FileInfo
	img  *image.RGBA
}

// Read and scale optional PNG/JPEG layers only during artwork rescans. Keep
// just the small scaled images, and never put user paths in a filtergraph.
func (l *templateLayer) load(path string, maxW, maxH int) (err error) {
	if path == "" {
		*l = templateLayer{}
		return nil
	}
	defer func() {
		if err != nil {
			*l = templateLayer{}
		}
	}()
	f, err := source.OpenLocalMedia(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if sameArtworkFile(st, l.stat) {
		return nil
	}
	const maxFile = source.MaxArtworkBytes
	if st.Size() > maxFile {
		return fmt.Errorf("image exceeds 16 MiB")
	}
	// Use a single bounded snapshot: the same bytes must pass both the
	// dimension check and the full decode, even if a file is edited in place.
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return err
	}
	if len(data) > maxFile {
		return fmt.Errorf("image exceeds 16 MiB")
	}
	out, err := decodeTemplateLayer(data, maxW, maxH)
	if err != nil {
		return err
	}
	*l = templateLayer{stat: st, img: out}
	return nil
}

func decodeTemplateLayer(data []byte, maxW, maxH int) (*image.RGBA, error) {
	const maxPixels = 4 << 20
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxPixels/cfg.Height {
		return nil, fmt.Errorf("expected a PNG or JPEG with at most %d pixels", maxPixels)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	scale := min(float64(maxW)/float64(b.Dx()), float64(maxH)/float64(b.Dy()))
	w, h := max(1, int(scale*float64(b.Dx()))), max(1, int(scale*float64(b.Dy())))
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			out.Set(x, y, img.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/h))
		}
	}
	return out, nil
}

func (t *templateArtwork) load(cfg config.VideoTemplate, w, h int) {
	if err := t.logo.load(cfg.Logo, max(1, w/5), max(1, h/5)); err != nil {
		t.err = fmt.Errorf("logo: %w", err)
	}
	if err := t.cover.load(cfg.Cover, max(1, w/3), max(1, h/2)); err != nil {
		t.err = errors.Join(t.err, fmt.Errorf("cover: %w", err))
	}
}

// A negative fill width omits the entire bar, not just its filled portion.
func composeTemplate(base []byte, logo, cover *image.RGBA, bar int, w, h int) ([]byte, error) {
	if logo == nil && cover == nil && bar < 0 {
		return base, nil
	}
	bg, err := jpeg.Decode(bytes.NewReader(base))
	if err != nil {
		return nil, err
	}
	canvas := image.NewRGBA(bg.Bounds())
	draw.Draw(canvas, canvas.Bounds(), bg, bg.Bounds().Min, draw.Src)
	margin := min(w, h) / 20
	if cover != nil {
		draw.Draw(canvas, cover.Bounds().Add(image.Pt(margin, (h-cover.Bounds().Dy())/2)), cover, image.Point{}, draw.Over)
	}
	if logo != nil {
		draw.Draw(canvas, logo.Bounds().Add(image.Pt(w-margin-logo.Bounds().Dx(), margin)), logo, image.Point{}, draw.Over)
	}
	if bar >= 0 {
		trough := image.Rect(margin, h-margin-max(2, h/30), w-margin, h-margin)
		draw.Draw(canvas, trough, image.NewUniform(color.RGBA{R: 32, G: 32, B: 32, A: 255}), image.Point{}, draw.Src)
		trough.Max.X = trough.Min.X + bar
		draw.Draw(canvas, trough, image.White, image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func templateWriters(dir string, cfg config.VideoTemplate) (artist, title, progress *nowplaying.Writer, err error) {
	for _, field := range []struct {
		show bool
		name string
		out  **nowplaying.Writer
	}{
		{cfg.ShowArtist, "artist.txt", &artist},
		{cfg.ShowTitle, "title.txt", &title},
		{cfg.ShowProgress, "progress.txt", &progress},
	} {
		if field.show {
			w := nowplaying.NewWriter(filepath.Join(dir, field.name))
			if err := w.Clear(); err != nil {
				return nil, nil, nil, fmt.Errorf("initialize private template text: %w", err)
			}
			*field.out = w
		}
	}
	return artist, title, progress, nil
}

func (a *App) updateProgress(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	lastError := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			text := ""
			if state := a.pl.State(); state.TrackRel != "" && a.streamState().mode == config.ModeNormal {
				seconds := int(state.PositionSeconds)
				text = fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
			}
			if err := a.templateProgress.Set(text); err != nil {
				msg := a.redact(err.Error())
				if msg != lastError {
					a.log.Warn("cannot update template progress", "error", msg)
				}
				lastError = msg
			} else {
				lastError = ""
			}
		}
	}
}
