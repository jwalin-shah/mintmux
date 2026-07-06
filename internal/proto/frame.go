package proto

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// MaxLineBytes caps the size of a single JSONL frame read off the wire.
// Without this cap, a malicious or buggy client could feed a multi-GB
// "line" with no newline, causing unbounded memory growth in the server.
// 4 MiB is well above any legitimate out/resize/event payload (PTY chunks
// are ≤32 KiB per MaxEventBytes; meta blobs from list_panes are small).
const MaxLineBytes = 4 * 1024 * 1024

// ErrFrameTooLarge is returned by ReadEvent/ReadCmd when the line being
// read exceeds MaxLineBytes before a newline is seen. The connection is
// unrecoverable; the reader should close it.
var ErrFrameTooLarge = errors.New("proto: frame exceeds MaxLineBytes")

// Frame is the wire-level framing layer. One JSON object per line.
//
// Frame is safe for concurrent use from many goroutines; it serializes
// access to the underlying writer. Read methods are NOT goroutine-safe and
// must be called from a single reader goroutine.
type Frame struct {
	w    *bufio.Writer
	mu   sync.Mutex // guards w only
	r    *bufio.Reader
	conn net.Conn // optional back-reference for SetReadDeadline; nil if unknown
}

// NewFrame wraps a connection. Each Write produces one JSONL line.
// Each Read consumes one JSONL line. If rw also satisfies net.Conn, its
// read deadline can be set via SetReadDeadline.
func NewFrame(rw io.ReadWriter) *Frame {
	f := &Frame{
		w: bufio.NewWriter(rw),
		r: bufio.NewReader(rw),
	}
	if c, ok := rw.(net.Conn); ok {
		f.conn = c
	}
	return f
}

// SetReadDeadline applies a deadline to the underlying connection's read
// side, if the Frame was constructed from a net.Conn. A zero t clears the
// deadline. Returns nil if no conn is set (e.g. tests using bytes.Buffer).
func (f *Frame) SetReadDeadline(t time.Time) error {
	if f.conn == nil {
		return nil
	}
	return f.conn.SetReadDeadline(t)
}

// WriteEvent encodes ev as a single JSONL line. Mutex scope is reduced
// to the actual shared-state window (Encode + Flush) so JSON encoding
// CPU work happens without holding the writer lock.
//
// If ev.V is zero, WriteEvent copies the Event before setting V to Version,
// avoiding a data race when the same *Event is fanned out to multiple
// subscribers (each of which calls WriteEvent via its own Frame).
func (f *Frame) WriteEvent(ev *Event) error {
	if ev.V == 0 {
		ev2 := *ev
		ev2.V = Version
		ev = &ev2
	}
	if err := ValidateEvent(ev); err != nil {
		return err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.w.Write(line); err != nil {
		return err
	}
	return f.w.Flush()
}

// WriteCmd encodes c as a single JSONL line. Same copy-on-zero-V pattern
// as WriteEvent to prevent data races on shared Cmd pointers.
func (f *Frame) WriteCmd(c *Cmd) error {
	if c.V == 0 {
		c2 := *c
		c2.V = Version
		c = &c2
	}
	if err := ValidateCmd(c); err != nil {
		return err
	}
	line, err := json.Marshal(c)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.w.Write(line); err != nil {
		return err
	}
	return f.w.Flush()
}

// readLineBytes reads bytes up to and including the next '\n', enforcing
// MaxLineBytes. Returns ErrFrameTooLarge if the line exceeds the cap.
func (f *Frame) readLineBytes() ([]byte, error) {
	var buf []byte
	for {
		b, err := f.r.ReadByte()
		if err != nil {
			return nil, err
		}
		buf = append(buf, b)
		if len(buf) > MaxLineBytes {
			return nil, ErrFrameTooLarge
		}
		if b == '\n' {
			return buf, nil
		}
	}
}

// ReadEvent reads one JSONL line and decodes as Event.
func (f *Frame) ReadEvent() (*Event, error) {
	line, err := f.readLineBytes()
	if err != nil {
		return nil, err
	}
	var ev Event
	if err := json.Unmarshal(line, &ev); err != nil {
		return nil, fmt.Errorf("malformed event frame: %w", err)
	}
	if err := ValidateEvent(&ev); err != nil {
		return nil, err
	}
	return &ev, nil
}

// ReadCmd reads one JSONL line and decodes as Cmd.
func (f *Frame) ReadCmd() (*Cmd, error) {
	line, err := f.readLineBytes()
	if err != nil {
		return nil, err
	}
	var c Cmd
	if err := json.Unmarshal(line, &c); err != nil {
		return nil, fmt.Errorf("malformed cmd frame: %w", err)
	}
	if err := ValidateCmd(&c); err != nil {
		return nil, err
	}
	return &c, nil
}
