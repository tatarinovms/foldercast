package player

import (
	"errors"
	"os"

	"folder-radio/internal/source"
)

// VideoPlayback is a snapshot of the active music decoder attempt. It is not
// part of public status and never supplies paths to the encoder filtergraph.
type VideoPlayback struct {
	Attempt          uint64
	Position         float64
	path, slot, file string
}

func (p *Player) videoAttemptLocked() uint64 {
	if p.current == nil || p.current.Jingle || p.itemCancel == nil || p.current.File == "" {
		return 0
	}
	return p.videoAttempt
}

func (p *Player) VideoPlayback() VideoPlayback {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.videoAttemptLocked()
	if id == 0 {
		return VideoPlayback{}
	}
	it := p.current
	return VideoPlayback{id, float64(it.Frames) / source.SampleRate, it.Path, it.Slot, it.File}
}

// Open returns the same local file identity accepted by the audio decoder,
// not a replacement that appeared at the same path after playback began.
func (v VideoPlayback) Open() (*os.File, error) {
	f, err := source.OpenLocalMedia(v.path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || v.file != fileID(v.slot, st) {
		_ = f.Close()
		return nil, errors.New("audio file changed before reading artwork")
	}
	return f, nil
}

// CommitVideo serializes only the final atomic rename with Skip and decoder
// transitions. The caller must stage the file before entering this method.
func (p *Player) CommitVideo(attempt uint64, rename func() error) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.videoAttemptLocked() != attempt {
		return false, nil
	}
	return true, rename()
}
