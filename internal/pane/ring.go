package pane

import (
	"sync"
)

// Ring is a fixed-capacity byte ring for I4 (bounded per-subscriber history).
// It is NOT goroutine-safe; the owning subscriber's dispatcher goroutine is
// the only writer/reader. Multiple writers would race — protected at the
// pane.fanout level by a serialized goroutine.
type Ring struct {
	mu   sync.Mutex
	buf  []byte
	cap  int
	head int // next write index
	size int
}

// NewRing constructs a ring of capacity cap bytes. cap must be > 0.
func NewRing(cap int) Ring {
	return Ring{buf: make([]byte, cap), cap: cap}
}

// Write appends b, overwriting the oldest bytes if needed.
func (r *Ring) Write(b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(b) >= r.cap {
		// larger than ring — keep only the last r.cap bytes
		copy(r.buf, b[len(b)-r.cap:])
		r.head = 0
		r.size = r.cap
		return
	}
	// Two cases: enough room without wrap, or wrap.
	if r.head+len(b) <= r.cap {
		copy(r.buf[r.head:], b)
		r.head = (r.head + len(b)) % r.cap
		if r.size < r.cap {
			r.size += len(b)
		}
		return
	}
	first := r.cap - r.head
	copy(r.buf[r.head:], b[:first])
	copy(r.buf[:len(b)-first], b[first:])
	r.head = (r.head + len(b)) % r.cap
	r.size = r.cap
}

// Bytes returns the ring contents in chronological order.
func (r *Ring) Bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size < r.cap {
		out := make([]byte, r.size)
		copy(out, r.buf[:r.size])
		return out
	}
	out := make([]byte, r.cap)
	copy(out, r.buf[r.head:])
	copy(out[r.cap-r.head:], r.buf[:r.head])
	return out
}
