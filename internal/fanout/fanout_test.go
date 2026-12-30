package fanout

import (
	"bytes"
	"testing"
)

func TestHubBoundedLiveSubscribers(t *testing.T) {
	h := New(2, 1)
	if h.Subscribe(true) != nil {
		t.Fatal("ready before production")
	}
	slow, fast := h.Subscribe(false), h.Subscribe(false)
	defer fast.Close()
	p := []byte{1, 2, 3, 4}
	_, _ = h.Write(p)
	p[0] = 9
	if got := <-fast.Chunks(); !bytes.Equal(got, []byte{1, 2, 3, 4}) {
		t.Fatalf("chunk aliased producer: %v", got)
	}
	_, _ = h.Write(p)
	select {
	case <-slow.Done():
	default:
		t.Fatal("full subscriber was not evicted")
	}
	if got := <-fast.Chunks(); !bytes.Equal(got, p) {
		t.Fatalf("fast subscriber missed bytes: %v", got)
	}
	if h.Subscribe(true) != nil {
		t.Fatal("overflowed but unclosed subscriber did not count against the cap")
	}
	slow.Close()
	join := h.Subscribe(true)
	if join == nil {
		t.Fatal("subscriber did not release its slot")
	}
	defer join.Close()
	select {
	case <-join.Chunks():
		t.Fatal("live-edge join replayed stale bytes")
	default:
	}
	h.Reset()
	select {
	case <-join.Done():
	default:
		t.Fatal("reset did not terminate old generation")
	}
	join.Close()
	if h.Subscribe(true) != nil {
		t.Fatal("reset kept readiness")
	}
}
