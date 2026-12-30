package player

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"folder-radio/internal/source"
)

const (
	checkpointVersion = 2
	checkpointLimitV1 = 4096
	checkpointLimit   = 64 << 20 // full logical order, still a bounded local file
	checkpointPeriod  = 5 * time.Second
	maxPositionFrames = int64(7 * 24 * 60 * 60 * source.SampleRate)
)

type savedItem struct {
	Slot   string `json:"slot"`
	File   string `json:"file"`
	Jingle bool   `json:"jingle,omitempty"`
	Frames int64  `json:"frames"`
}

type checkpoint struct {
	Version       int            `json:"version"`
	Last          string         `json:"last,omitempty"`
	Next          string         `json:"next,omitempty"`
	Cursor        int            `json:"cursor"`
	Jingles       int            `json:"tracks_since_jingle"`
	Current       *savedItem     `json:"current,omitempty"`
	Rotation      rotationState  `json:"rotation,omitempty"`
	JingleState   jingleState    `json:"jingle_state,omitempty"`
	History       []HistoryEntry `json:"history,omitempty"`
	OperatorQueue []string       `json:"operator_queue,omitempty"`
}

func digest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// Include the filesystem identity and change time, in addition to the size
// and mtime. A replacement with the same spelling, size and mtime isn't safe
// to seek into. This is intentionally local to the same filesystem.
func fileID(slot string, st os.FileInfo) string {
	s := st.Sys().(*syscall.Stat_t)
	return digest(fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d", slot, s.Dev, s.Ino, st.Size(),
		st.ModTime().UnixNano(), s.Ctim.Sec, s.Ctim.Nsec))
}

func validID(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func loadCheckpoint(path string) (checkpoint, error) {
	var c checkpoint
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return c, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > checkpointLimit {
		return c, errors.New("not a bounded regular checkpoint file")
	}
	data, err := io.ReadAll(io.LimitReader(f, checkpointLimit+1))
	if err != nil {
		return c, err
	}
	if len(data) > checkpointLimit || json.Unmarshal(data, &c) != nil ||
		(c.Version != checkpointVersion && (c.Version != 1 || len(data) > checkpointLimitV1)) ||
		c.Cursor < 0 || c.Jingles < 0 || (c.Last != "" && !validID(c.Last)) || (c.Next != "" && !validID(c.Next)) {
		return checkpoint{}, errors.New("invalid or unsupported checkpoint")
	}
	if it := c.Current; it != nil && (!validID(it.Slot) || !validID(it.File) || it.Frames < 0 || it.Frames > maxPositionFrames) {
		return checkpoint{}, errors.New("invalid checkpoint item")
	}
	if c.Version == 1 {
		c.Rotation, c.JingleState, c.History, c.OperatorQueue = rotationState{}, jingleState{}, nil, nil
		return c, nil
	}
	if (c.Rotation.Program != "" || len(c.Rotation.Pending) > 0) && !validID(c.Rotation.Program) ||
		(c.JingleState.EveryLast != "" && !validID(c.JingleState.EveryLast)) ||
		(c.JingleState.HourlyLast != "" && !validID(c.JingleState.HourlyLast)) || len(c.History) > historyLimit {
		return checkpoint{}, errors.New("invalid checkpoint rotation or history")
	}
	for _, id := range c.Rotation.Pending {
		if !validID(id) {
			return checkpoint{}, errors.New("invalid checkpoint queue slot")
		}
	}
	if len(c.OperatorQueue) > MaxOperatorQueue {
		return checkpoint{}, errors.New("invalid checkpoint operator queue size")
	}
	for _, id := range c.OperatorQueue {
		if !validID(id) {
			return checkpoint{}, errors.New("invalid checkpoint operator queue slot")
		}
	}
	for _, h := range c.History {
		if !validID(h.Track) || (h.Artist != "" && !validID(h.Artist)) {
			return checkpoint{}, errors.New("invalid checkpoint history entry")
		}
	}
	return c, nil
}

func saveCheckpoint(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".foldercast-state-*") // 0600; rename on the same filesystem
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Checkpoint writes a consistent playback snapshot. Writes are serialized,
// and disk I/O never holds the playback mutex. One service owns each path.
func (p *Player) Checkpoint() error {
	if p.opts.StateFile == "" {
		return nil
	}
	p.checkpointMu.Lock()
	defer p.checkpointMu.Unlock()
	return p.saveSnapshot(p.checkpointSnapshot())
}

// checkpointSnapshot and saveSnapshot are called under checkpointMu.
func (p *Player) checkpointSnapshot() checkpoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := checkpoint{Version: checkpointVersion, Last: p.last, Next: p.next,
		Cursor: p.cursor, Jingles: p.tracksSinceJingle, JingleState: p.jingles,
		Rotation: rotationState{Program: p.rotation.Program, Pending: slices.Clone(p.rotation.Pending)},
		History:  slices.Clone(p.history), OperatorQueue: slices.Clone(p.operatorQueue)}
	if p.resume != nil {
		it := *p.resume
		c.Current = &it
	}
	return c
}

func (p *Player) saveSnapshot(c checkpoint) error {
	data, err := json.Marshal(c)
	if err != nil || bytes.Equal(p.saved, data) {
		return err
	}
	if len(data) > checkpointLimit {
		return errors.New("player checkpoint exceeds size limit")
	}
	if err := saveCheckpoint(p.opts.StateFile, data); err != nil {
		// A failed directory sync can occur after rename. Force the next
		// checkpoint to reconcile disk with live state rather than dedupe it.
		p.saved = nil
		return err
	}
	p.saved = data
	return nil
}

// RunCheckpoints saves periodically, off the PCM path. Call Checkpoint once
// more after joining the feed on graceful shutdown.
func (p *Player) RunCheckpoints(ctx context.Context) {
	if p.opts.StateFile == "" {
		return
	}
	ticker := time.NewTicker(checkpointPeriod)
	defer ticker.Stop()
	var previous string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := p.Checkpoint(); err != nil {
				msg := p.redactError(err)
				if msg != previous {
					p.opts.Logger.Warn("cannot save player checkpoint", "error", msg)
				}
				previous = msg
			} else {
				previous = ""
			}
		}
	}
}
