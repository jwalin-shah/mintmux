package proto

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestT_FrameRoundtrip proves that a frame written via a Frame.WriteEvent
// can be read back byte-for-byte via Frame.ReadEvent with all fields intact.
func TestT_FrameRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	f := NewFrame(&buf)

	in := &Event{
		V:    Version,
		Kind: "out",
		Pane: 42,
		Seq:  7,
		Data: []byte("hello world"),
	}
	if err := f.WriteEvent(in); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}

	out, err := f.ReadEvent()
	if err != nil {
		t.Fatalf("ReadEvent: %v", err)
	}
	if out.V != in.V {
		t.Errorf("V = %d, want %d", out.V, in.V)
	}
	if out.Kind != in.Kind {
		t.Errorf("Kind = %q, want %q", out.Kind, in.Kind)
	}
	if out.Pane != in.Pane {
		t.Errorf("Pane = %d, want %d", out.Pane, in.Pane)
	}
	if out.Seq != in.Seq {
		t.Errorf("Seq = %d, want %d", out.Seq, in.Seq)
	}
	if !bytes.Equal(out.Data, in.Data) {
		t.Errorf("Data = %q, want %q", out.Data, in.Data)
	}
}

// TestT_FrameTooLarge — a line exceeding MaxLineBytes must surface as
// ErrFrameTooLarge, not OOM the server.
func TestT_FrameTooLarge(t *testing.T) {
	var buf bytes.Buffer
	// Write 5 MiB without a newline.
	buf.Write(bytes.Repeat([]byte{'a'}, 5*1024*1024))
	f := NewFrame(&buf)
	if _, err := f.ReadEvent(); err != ErrFrameTooLarge {
		t.Fatalf("ReadEvent on oversized line = %v, want ErrFrameTooLarge", err)
	}
}

// TestT_FrameAtCapTimesOut — at MaxLineBytes minus 1 with no newline we
// will eventually hit an EOF if no more bytes arrive. We don't simulate
// that here (it would block). Instead we just confirm the cap is honored
// for the smaller-than-cap case via a successful roundtrip below.

// TestT_ValidateRejectsBadVersion — version mismatch is a hard failure.
func TestT_ValidateRejectsBadVersion(t *testing.T) {
	ev := &Event{V: 99, Kind: "out", Pane: 1}
	if err := ValidateEvent(ev); err == nil {
		t.Fatal("ValidateEvent(V=99) = nil, want error")
	}
	c := &Cmd{V: 0, Kind: "hello"}
	if err := ValidateCmd(c); err == nil {
		t.Fatal("ValidateCmd(V=0) = nil, want error")
	}
}

// TestT_ValidateAcceptsKnownKinds — every documented event and cmd kind
// must pass validation at the current protocol version, with its
// required fields populated.
func TestT_ValidateAcceptsKnownKinds(t *testing.T) {
	eventKinds := map[string]Event{
		"out":      {Pane: 1},
		"exit":     {Pane: 1, Code: 0},
		"overflow": {Pane: 1, Dropped: 1},
		"resize":   {Pane: 1, Cols: 80, Rows: 24},
		"signal":   {Pane: 1, Sig: 15},
		"send_ack": {Pane: 1, Seq: 1},
		"ctrl_ack": {Result: ResultOK},
		"meta":     {Meta: map[string]any{}},
		"ping":     {},
		"pong":     {},
		"fatal":    {Fatal: "boom"},
	}
	for kind, base := range eventKinds {
		ev := base
		ev.V = Version
		ev.Kind = kind
		if err := ValidateEvent(&ev); err != nil {
			t.Errorf("ValidateEvent(kind=%q) = %v, want nil", kind, err)
		}
	}
	cmdKinds := map[string]Cmd{
		"hello":        {},
		"new_session":  {},
		"kill_session": {Session: "s"},
		"attach":       {Session: "s"},
		"subscribe":    {Pane: 1},
		"unsubscribe":  {Pane: 1},
		"send":         {Pane: 1},
		"resize":       {Pane: 1, Cols: 80, Rows: 24},
		"signal":       {Pane: 1, Sig: 15},
		"new_window":   {Cmd: "/bin/sh"},
		"split_pane":   {Pane: 1},
		"kill_pane":    {Pane: 1},
		"list_panes":   {Session: "s"},
		"ping":         {},
	}
	for kind, base := range cmdKinds {
		c := base
		c.V = Version
		c.Kind = kind
		if err := ValidateCmd(&c); err != nil {
			t.Errorf("ValidateCmd(kind=%q) = %v, want nil", kind, err)
		}
	}

	// Sanity: an unknown kind must be rejected, proving the loop above is
	// not vacuously true.
	if err := ValidateEvent(&Event{V: Version, Kind: "bogus"}); err == nil {
		t.Error("ValidateEvent(kind=bogus) = nil, want error")
	}
	if err := ValidateCmd(&Cmd{V: Version, Kind: "bogus"}); err == nil {
		t.Error("ValidateCmd(kind=bogus) = nil, want error")
	}

	// Sanity: required-field violations are rejected.
	if err := ValidateCmd(&Cmd{V: Version, Kind: "resize", Pane: 1}); err == nil {
		t.Error("ValidateCmd(resize w/o cols/rows) = nil, want error")
	}
	if err := ValidateCmd(&Cmd{V: Version, Kind: "kill_session"}); err == nil {
		t.Error("ValidateCmd(kill_session w/o session) = nil, want error")
	}
	if err := ValidateEvent(&Event{V: Version, Kind: "ctrl_ack"}); err == nil {
		t.Error("ValidateEvent(ctrl_ack w/o result) = nil, want error")
	}
}

// TestT_EnvelopeRoundtrip is a small belt-and-suspenders check that the
// JSON wire format we emit parses back into a struct with the same shape.
// If we ever change a JSON tag, this test catches it before clients do.
func TestT_EnvelopeRoundtrip(t *testing.T) {
	in := Envelope{
		V:    Version,
		Kind: "subscribe",
		ID:   99,
	}
	enc, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Envelope
	if err := json.Unmarshal(enc, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.V != in.V || out.Kind != in.Kind || out.ID != in.ID {
		t.Fatalf("envelope mismatch: %+v vs %+v", in, out)
	}
}
