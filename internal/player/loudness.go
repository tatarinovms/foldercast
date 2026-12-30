package player

import (
	"container/list"
	"context"
	"sync"
	"time"

	"folder-radio/internal/source"
)

const (
	analysisTimeout = 10 * time.Second
	analysisQueue   = 8
	loudnessLimit   = 4096
	maxBoostDB      = 12
)

type measurement struct {
	id   string
	lufs float64
	ok   bool
}

type analysisJob struct{ path, slot, id string }

type loudnessCache struct {
	worker sync.Mutex // at most one worker, even across run contexts
	mu     sync.Mutex
	jobs   chan analysisJob
	queued map[string]bool
	byID   map[string]*list.Element
	lru    list.List // front is most recently used
}

func newLoudnessCache() *loudnessCache {
	return &loudnessCache{
		jobs: make(chan analysisJob, analysisQueue), queued: make(map[string]bool),
		byID: make(map[string]*list.Element),
	}
}

// gainDB uses the identity of the verified playback descriptor. On a miss,
// try to enqueue analysis but play this opening at its original level.
func (c *loudnessCache) gainDB(it *item, target int) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.byID[it.File]; e != nil {
		c.lru.MoveToFront(e)
		if m := e.Value.(measurement); m.ok {
			return min(maxBoostDB, float64(target)-m.lufs)
		}
		return 0
	}
	if !c.queued[it.File] {
		select {
		case c.jobs <- analysisJob{it.Path, it.Slot, it.File}:
			c.queued[it.File] = true
		default:
		}
	}
	return 0
}

func (c *loudnessCache) store(m measurement) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.queued, m.id)
	if c.lru.Len() >= loudnessLimit {
		oldest := c.lru.Back()
		delete(c.byID, oldest.Value.(measurement).id)
		c.lru.Remove(oldest)
	}
	c.byID[m.id] = c.lru.PushFront(m)
}

// RunLoudness processes demand-driven analysis jobs across encoder sessions.
// The feed never waits for a job to run or complete.
func (p *Player) RunLoudness(ctx context.Context) {
	c := p.loudness
	if c == nil || !c.worker.TryLock() {
		return
	}
	defer c.worker.Unlock()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case job := <-c.jobs:
			jobCtx, cancel := context.WithTimeout(ctx, analysisTimeout)
			lufs, ok := measureFile(jobCtx, p.opts.FFmpeg, job)
			ok = ok && jobCtx.Err() == nil
			cancel()
			if ctx.Err() != nil {
				c.mu.Lock()
				delete(c.queued, job.id)
				c.mu.Unlock()
				return
			}
			c.store(measurement{job.id, lufs, ok})
		}
	}
}

func measureFile(ctx context.Context, ffmpeg string, job analysisJob) (float64, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	f, err := source.OpenLocalMedia(job.path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || fileID(job.slot, st) != job.id {
		return 0, false
	}
	lufs, ok := source.IntegratedLUFS(ctx, ffmpeg, f)
	if !ok {
		return 0, false
	}
	st, err := f.Stat()
	return lufs, err == nil && fileID(job.slot, st) == job.id
}
