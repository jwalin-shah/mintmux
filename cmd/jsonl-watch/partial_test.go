package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// textProvider parses {"text":"..."} lines and nothing else, so a half-written
// line that is not yet valid JSON must not be emitted.
type textProvider struct{}

func (textProvider) Name() string   { return "text" }
func (textProvider) Scan() []string { return nil }
func (textProvider) Parse(path, line string) *Record {
	var v struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(line), &v); err != nil || v.Text == "" {
		return nil
	}
	return &Record{Provider: "text", Text: v.Text}
}

// texts decodes every record emitted so far into its text field.
func texts(t *testing.T, b *bytes.Buffer) []string {
	t.Helper()
	var got []string
	dec := json.NewDecoder(bytes.NewReader(b.Bytes()))
	for dec.More() {
		var r Record
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("bad output %q: %v", b.String(), err)
		}
		got = append(got, r.Text)
	}
	return got
}

func sameTexts(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

// A line still being written at poll time must be emitted once, complete,
// on a later poll. Before the fix the tail was consumed as a line and lost.
func TestTailKeepsLineWrittenAcrossPolls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	appendFile(t, path, "")

	var out bytes.Buffer
	w := newWatcher([]Provider{textProvider{}}, true)
	w.enc = json.NewEncoder(&out)

	appendFile(t, path, `{"text":"hel`)
	w.tail(textProvider{}, path)
	if got := texts(t, &out); len(got) != 0 {
		t.Fatalf("poll 1 emitted partial line: %q", got)
	}

	appendFile(t, path, `lo"}`+"\n")
	w.tail(textProvider{}, path)
	if got := texts(t, &out); !sameTexts(got, []string{"hello"}) {
		t.Fatalf("poll 2 output: %q", got)
	}

	// Nothing new: no duplicate.
	w.tail(textProvider{}, path)
	if got := texts(t, &out); !sameTexts(got, []string{"hello"}) {
		t.Fatalf("poll 3 duplicated output: %q", got)
	}
}

// Complete lines written in the same poll as a partial tail are emitted,
// and the tail waits for its newline.
func TestTailSplitsCompleteLinesFromPartialTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	appendFile(t, path, `{"text":"one"}`+"\n"+`{"text":"two`)

	var out bytes.Buffer
	w := newWatcher([]Provider{textProvider{}}, true)
	w.enc = json.NewEncoder(&out)

	w.tail(textProvider{}, path)
	if got := texts(t, &out); !sameTexts(got, []string{"one"}) {
		t.Fatalf("poll 1 output %q, want [one]", got)
	}

	appendFile(t, path, `"}`+"\n")
	w.tail(textProvider{}, path)
	if got := texts(t, &out); !sameTexts(got, []string{"one", "two"}) {
		t.Fatalf("poll 2 output %q, want [one two]", got)
	}
}
