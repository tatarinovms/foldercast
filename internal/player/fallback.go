package player

import (
	"context"
	"errors"
	"time"

	"folder-radio/internal/source"
)

// The active fallback decoder can read at most two chunks ahead plus its
// pipe buffers. The writer never waits for it: missing, slow and broken files
// all leave the encoder receiving the same paced PCM silence.
type fallbackClip struct {
	chunks chan []byte
	cancel context.CancelFunc
	done   chan struct{}
}

func (f *fallbackClip) start(ctx context.Context, p *Player) {
	if p.opts.FallbackFile == "" {
		return
	}
	ctx, f.cancel = context.WithCancel(ctx)
	f.chunks, f.done = make(chan []byte, 2), make(chan struct{})
	go func(chunks chan<- []byte, done chan<- struct{}) {
		defer close(done)
		var previous string
		for ctx.Err() == nil {
			err := p.decodeFallback(ctx, chunks)
			if ctx.Err() != nil {
				return
			}
			msg := p.redactError(err)
			if msg != previous {
				p.opts.Logger.Warn("fallback audio unavailable; using silence", "error", msg)
				previous = msg
			}
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
	}(f.chunks, f.done)
}

func (f *fallbackClip) stop() {
	if f.cancel != nil {
		f.cancel()
		<-f.done
		*f = fallbackClip{}
	}
}

func (p *Player) decodeFallback(ctx context.Context, chunks chan<- []byte) error {
	file, err := source.OpenLocalMedia(p.opts.FallbackFile)
	if err != nil {
		return err
	}
	stream, err := source.OpenPCM(ctx, p.opts.FFmpeg, file, 0, true)
	_ = file.Close()
	if err != nil {
		return err
	}
	defer stream.Close()
	for {
		buf := make([]byte, feedChunkBytes)
		n, err := readPCM(stream, buf)
		if n > 0 {
			select {
			case chunks <- buf[:n]:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil {
			return errors.Join(errors.New("fallback decoder ended"), err, stream.Wait())
		}
	}
}
