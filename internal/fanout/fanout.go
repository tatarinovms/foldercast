// Package fanout distributes immutable chunks to a bounded number of consumers.
package fanout

import (
	"bytes"
	"sync"
)

const chunkSize = 8192

type Hub struct {
	mu           sync.Mutex
	subs         map[*Subscription]bool // true while accepting chunks
	ready        bool
	limit, depth int
}

type Subscription struct {
	hub    *Hub
	chunks chan []byte
	done   chan struct{}
}

func New(limit, depth int) *Hub {
	return &Hub{subs: make(map[*Subscription]bool), limit: limit, depth: depth}
}

// Subscribe joins at the live edge (no replay). A consumer must Close even
// when evicted: a blocked consumer still counts against the resource cap.
func (h *Hub) Subscribe(requireReady bool) *Subscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) >= h.limit || requireReady && !h.ready {
		return nil
	}
	s := &Subscription{hub: h, chunks: make(chan []byte, h.depth), done: make(chan struct{})}
	h.subs[s] = true
	return s
}

func (s *Subscription) Chunks() <-chan []byte { return s.chunks }
func (s *Subscription) Done() <-chan struct{} { return s.done }

func (s *Subscription) Close() {
	h := s.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stop(s)
	delete(h.subs, s)
}

func (h *Hub) stop(s *Subscription) {
	if h.subs[s] {
		h.subs[s] = false
		close(s.done)
	}
}

// Reset ends all current streams and bars requireReady joins until the next
// write. Call only once the old producer has stopped writing.
func (h *Hub) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = false
	for s := range h.subs {
		h.stop(s)
	}
}

// Write never waits for a consumer. Evict on queue overflow rather than
// silently deleting bytes from the middle of an encoded or PCM stream.
func (h *Hub) Write(p []byte) (int, error) {
	for offset := 0; offset < len(p); {
		end := min(offset+chunkSize, len(p))
		h.publish(p[offset:end])
		offset = end
	}
	return len(p), nil
}

func (h *Hub) publish(p []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = true
	var chunk []byte
	for s, active := range h.subs {
		if !active {
			continue
		}
		if chunk == nil {
			chunk = bytes.Clone(p) // producer can reuse p as soon as Write returns
		}
		select {
		case s.chunks <- chunk:
		default:
			h.stop(s)
		}
	}
}
