// Command jsonl-watch tails agent-transcript JSONL files from multiple CLI
// providers and emits normalized records to stdout.
//
// Usage:
//
//	jsonl-watch [-provider cursor,claude,codex,opencode] [-interval 2s] [-from-start]
//
// Each output line is a JSON object:
//
//	{"ts":"...","provider":"cursor","session":"uuid","project":"name","role":"user","text":"..."}
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Record is the normalized output emitted to stdout.
type Record struct {
	Ts       string `json:"ts"`
	Provider string `json:"provider"`
	Session  string `json:"session"`
	Project  string `json:"project,omitempty"`
	Role     string `json:"role"`
	Text     string `json:"text"`
}

// Provider knows how to find and parse JSONL files for one agent CLI.
type Provider interface {
	Name() string
	Scan() []string                  // returns absolute paths to JSONL files
	Parse(path, line string) *Record // nil = skip
}

// -----------------------------------------------------------------------
// Cursor provider
// ~/.cursor/projects/<project>/agent-transcripts/<session-uuid>/<uuid>.jsonl
// -----------------------------------------------------------------------

type cursorProvider struct{}

func (cursorProvider) Name() string { return "cursor" }

func (cursorProvider) Scan() []string {
	root := os.ExpandEnv("$HOME/.cursor/projects")
	matches, _ := filepath.Glob(filepath.Join(root, "*", "agent-transcripts", "*", "*.jsonl"))
	return matches
}

func (cursorProvider) Parse(path, line string) *Record {
	var raw struct {
		Role    string `json:"role"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil || raw.Role == "" {
		return nil
	}
	text := extractCursorText(raw.Message.Content)
	if text == "" {
		return nil
	}
	// path: .../projects/<project>/agent-transcripts/<session>/<file>.jsonl
	parts := strings.Split(filepath.ToSlash(path), "/")
	session, project := "", ""
	if len(parts) >= 2 {
		session = parts[len(parts)-2]
	}
	// project is 3 levels up from the file: agent-transcripts/../<project>
	if len(parts) >= 5 {
		project = parts[len(parts)-5]
	}
	return &Record{
		Ts:       time.Now().UTC().Format(time.RFC3339),
		Provider: "cursor",
		Session:  session,
		Project:  project,
		Role:     raw.Role,
		Text:     text,
	}
}

func extractCursorText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// content can be a string or array of {type, text} objects
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return ""
	}
	var parts []string
	for _, item := range items {
		if item.Type == "text" && item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// -----------------------------------------------------------------------
// Claude Code provider
// ~/.claude/projects/<project>/<session-uuid>.jsonl
// -----------------------------------------------------------------------

type claudeProvider struct{}

func (claudeProvider) Name() string { return "claude" }

func (claudeProvider) Scan() []string {
	root := os.ExpandEnv("$HOME/.claude/projects")
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	return matches
}

func (claudeProvider) Parse(path, line string) *Record {
	var raw struct {
		Type      string          `json:"type"`
		Timestamp string          `json:"timestamp"`
		UUID      string          `json:"uuid"`
		Message   json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil
	}
	if raw.Type != "user" && raw.Type != "assistant" {
		return nil
	}
	text := extractClaudeText(raw.Message)
	if text == "" {
		return nil
	}
	dir := filepath.Dir(path)
	project := filepath.Base(dir)
	base := filepath.Base(path)
	session := strings.TrimSuffix(base, ".jsonl")
	ts := raw.Timestamp
	if ts == "" {
		ts = time.Now().UTC().Format(time.RFC3339)
	}
	return &Record{
		Ts:       ts,
		Provider: "claude",
		Session:  session,
		Project:  project,
		Role:     raw.Type,
		Text:     text,
	}
}

func extractClaudeText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Content) == 0 {
		return ""
	}
	// content is either a plain string or array of content blocks
	var s string
	if json.Unmarshal(msg.Content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// -----------------------------------------------------------------------
// Codex provider
// ~/.codex/sessions/YYYY/MM/DD/<session>.jsonl
// -----------------------------------------------------------------------

type codexProvider struct{}

func (codexProvider) Name() string { return "codex" }

func (codexProvider) Scan() []string {
	root := os.ExpandEnv("$HOME/.codex/sessions")
	var files []string
	// Walk 3 levels: year/month/day
	years, _ := filepath.Glob(filepath.Join(root, "*"))
	for _, y := range years {
		months, _ := filepath.Glob(filepath.Join(y, "*"))
		for _, m := range months {
			days, _ := filepath.Glob(filepath.Join(m, "*"))
			for _, d := range days {
				jls, _ := filepath.Glob(filepath.Join(d, "*.jsonl"))
				files = append(files, jls...)
			}
		}
	}
	return files
}

func (codexProvider) Parse(path, line string) *Record {
	var raw struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil
	}
	if raw.Type != "response_item" || raw.Payload.Type != "message" {
		return nil
	}
	var parts []string
	for _, c := range raw.Payload.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		return nil
	}
	base := filepath.Base(path)
	session := strings.TrimSuffix(base, ".jsonl")
	ts := raw.Timestamp
	if ts == "" {
		ts = time.Now().UTC().Format(time.RFC3339)
	}
	return &Record{
		Ts:       ts,
		Provider: "codex",
		Session:  session,
		Role:     raw.Payload.Role,
		Text:     text,
	}
}

// -----------------------------------------------------------------------
// OpenCode provider
// ~/.local/state/opencode/prompt-history.jsonl
// -----------------------------------------------------------------------

type opencodeProvider struct{}

func (opencodeProvider) Name() string { return "opencode" }

func (opencodeProvider) Scan() []string {
	p := os.ExpandEnv("$HOME/.local/state/opencode/prompt-history.jsonl")
	if _, err := os.Stat(p); err != nil {
		return nil
	}
	return []string{p}
}

func (opencodeProvider) Parse(_ string, line string) *Record {
	var raw struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil || raw.Input == "" {
		return nil
	}
	return &Record{
		Ts:       time.Now().UTC().Format(time.RFC3339),
		Provider: "opencode",
		Session:  "prompt-history",
		Role:     "user",
		Text:     raw.Input,
	}
}

// -----------------------------------------------------------------------
// Watcher
// -----------------------------------------------------------------------

var allProviders = []Provider{
	cursorProvider{},
	claudeProvider{},
	codexProvider{},
	opencodeProvider{},
}

func buildProviderSet(names string) []Provider {
	if names == "" {
		return allProviders
	}
	want := map[string]bool{}
	for _, n := range strings.Split(names, ",") {
		want[strings.TrimSpace(n)] = true
	}
	var out []Provider
	for _, p := range allProviders {
		if want[p.Name()] {
			out = append(out, p)
		}
	}
	return out
}

// offsets tracks how many bytes of each file we have consumed.
type watcher struct {
	providers []Provider
	offsets   map[string]int64
	fromStart bool
	enc       *json.Encoder
}

func newWatcher(providers []Provider, fromStart bool) *watcher {
	return &watcher{
		providers: providers,
		offsets:   make(map[string]int64),
		fromStart: fromStart,
		enc:       json.NewEncoder(os.Stdout),
	}
}

func (w *watcher) tick() {
	for _, p := range w.providers {
		for _, path := range p.Scan() {
			w.tail(p, path)
		}
	}
}

func (w *watcher) tail(p Provider, path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	offset, seen := w.offsets[path]
	if !seen {
		if w.fromStart {
			offset = 0
		} else {
			// start at end so we only emit new lines
			info, err := f.Stat()
			if err != nil {
				return
			}
			offset = info.Size()
		}
		w.offsets[path] = offset
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return
	}

	// Only complete (newline-terminated) lines are consumed. A line still being
	// written at poll time is left at the offset and read whole on a later poll.
	const maxLine = 4 * 1024 * 1024 // assistant messages can be large
	r := bufio.NewReaderSize(f, 64*1024)
	consumed := offset
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil { // io.EOF: tail has no newline yet; do not consume it
			break
		}
		consumed += int64(len(raw))
		if len(raw) > maxLine {
			continue // oversized: skip, but advance past it
		}
		line := strings.TrimRight(string(raw), "\r\n")
		if line == "" {
			continue
		}
		if rec := p.Parse(path, line); rec != nil {
			_ = w.enc.Encode(rec)
		}
	}
	w.offsets[path] = consumed
}

// -----------------------------------------------------------------------
// main
// -----------------------------------------------------------------------

func main() {
	providerFlag := flag.String("provider", "", "comma-separated providers: cursor,claude,codex,opencode (default: all)")
	interval := flag.Duration("interval", 2*time.Second, "poll interval")
	fromStart := flag.Bool("from-start", false, "read from beginning of each file instead of tailing")
	_ = flag.String("sock", "", "reserved for future mintmux integration")
	flag.Parse()

	providers := buildProviderSet(*providerFlag)
	if len(providers) == 0 {
		fmt.Fprintln(os.Stderr, "jsonl-watch: no providers matched; valid names: cursor,claude,codex,opencode")
		os.Exit(2)
	}

	w := newWatcher(providers, *fromStart)
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()

	// Run first tick immediately.
	w.tick()
	for range ticker.C {
		w.tick()
	}
}
