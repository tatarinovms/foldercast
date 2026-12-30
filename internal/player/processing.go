package player

import (
	"encoding/binary"
	"io"
	"math"
	"time"

	"folder-radio/internal/config"
	"folder-radio/internal/source"
)

// pcmEffects is per decoder opening. It changes samples, never frame counts.
type pcmEffects struct {
	gain     float64
	limiter  peakLimiter
	fade     int
	position int64
	look     []byte
	buffered int
	end      error
}

func newPCMEffects(cfg config.Processing, gainDB float64) *pcmEffects {
	fade := min(cfg.FadeDuration.Duration(), 100*time.Millisecond)
	frames := int(fade * source.SampleRate / time.Second)
	if frames < 2 && cfg.LimiterDBFS == 0 && gainDB == 0 {
		return nil
	}
	e := &pcmEffects{gain: math.Pow(10, gainDB/20)}
	if frames >= 2 {
		e.fade = frames
		e.look = make([]byte, feedChunkBytes+frames*source.BytesPerFrame)
	}
	if cfg.LimiterDBFS < 0 {
		e.limiter = peakLimiter{
			ceiling: math.Floor(32768 * math.Pow(10, float64(cfg.LimiterDBFS)/20)),
			gain:    1,
			release: math.Exp(-1.0 / (0.05 * source.SampleRate)),
		}
	}
	return e
}

// read reserves at most one fade's worth of frames in addition to the normal
// decoder block, so fade-out does not depend on container duration or sample
// rate. Read-ahead is not counted in the checkpoint until actually written.
func (e *pcmEffects) read(src io.Reader, buf []byte) (int, error) {
	if e.fade == 0 {
		n, err := readPCM(src, buf)
		e.apply(buf[:n], 0)
		return n, err
	}
	if e.end == nil {
		want := len(buf) + e.fade*source.BytesPerFrame
		n, err := readPCM(src, e.look[e.buffered:want])
		e.buffered += n
		e.end = err
	}
	n := copy(buf, e.look[:e.buffered])
	remaining := 0
	if e.end != nil {
		remaining = e.buffered / source.BytesPerFrame
	}
	e.apply(buf[:n], remaining)
	e.buffered = copy(e.look, e.look[n:e.buffered])
	if e.buffered == 0 {
		return n, e.end
	}
	return n, nil
}

func (e *pcmEffects) apply(pcm []byte, remaining int) {
	for i := 0; i < len(pcm); i += source.BytesPerFrame {
		scale := e.gain
		if e.fade > 0 {
			// Use the smaller of the two linear ramps on short items.
			edge := min(int64(e.fade-1), e.position)
			if remaining > 0 {
				edge = min(edge, int64(remaining-1-i/source.BytesPerFrame))
			}
			scale *= float64(edge) / float64(e.fade-1)
			e.position++
		}
		left := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) * scale
		right := float64(int16(binary.LittleEndian.Uint16(pcm[i+2:]))) * scale
		if e.limiter.ceiling > 0 {
			g := e.limiter.next(max(math.Abs(left), math.Abs(right)))
			left, right = left*g, right*g
		}
		binary.LittleEndian.PutUint16(pcm[i:], pcmSample(left))
		binary.LittleEndian.PutUint16(pcm[i+2:], pcmSample(right))
	}
}

func pcmSample(v float64) uint16 {
	return uint16(int16(min(32767, max(-32768, math.Round(v)))))
}

// peakLimiter links stereo channels, attacks immediately and releases
// exponentially (50 ms time constant). It has no lookahead or added frames.
type peakLimiter struct{ ceiling, gain, release float64 }

func (l *peakLimiter) next(peak float64) float64 {
	l.gain = 1 - (1-l.gain)*l.release
	if peak > l.ceiling {
		l.gain = min(l.gain, l.ceiling/peak)
	}
	return l.gain
}
