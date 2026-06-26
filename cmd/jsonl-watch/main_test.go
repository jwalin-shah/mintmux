package main

import (
	"testing"
)

func TestCursorParse(t *testing.T) {
	p := cursorProvider{}
	path := "/home/u/.cursor/projects/my-app/agent-transcripts/sess-uuid/sess-uuid.jsonl"

	t.Run("text content array", func(t *testing.T) {
		line := `{"role":"user","message":{"content":[{"type":"text","text":"hello cursor"}]}}`
		rec := p.Parse(path, line)
		if rec == nil {
			t.Fatal("expected record")
		}
		if rec.Role != "user" {
			t.Errorf("role: got %q want %q", rec.Role, "user")
		}
		if rec.Text != "hello cursor" {
			t.Errorf("text: got %q", rec.Text)
		}
		if rec.Provider != "cursor" {
			t.Errorf("provider: %q", rec.Provider)
		}
	})

	t.Run("no role skipped", func(t *testing.T) {
		line := `{"message":{"content":[{"type":"text","text":"hi"}]}}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil")
		}
	})

	t.Run("empty text skipped", func(t *testing.T) {
		line := `{"role":"assistant","message":{"content":[{"type":"image"}]}}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for empty text")
		}
	})

	t.Run("assistant role", func(t *testing.T) {
		line := `{"role":"assistant","message":{"content":[{"type":"text","text":"reply"}]}}`
		rec := p.Parse(path, line)
		if rec == nil || rec.Role != "assistant" {
			t.Fatalf("expected assistant record: %v", rec)
		}
	})
}

func TestClaudeParse(t *testing.T) {
	p := claudeProvider{}
	path := "/home/u/.claude/projects/my-proj/abc123.jsonl"

	t.Run("user string content", func(t *testing.T) {
		line := `{"type":"user","timestamp":"2026-06-26T10:00:00.000Z","uuid":"abc","message":{"role":"user","content":"say hi"}}`
		rec := p.Parse(path, line)
		if rec == nil {
			t.Fatal("expected record")
		}
		if rec.Role != "user" {
			t.Errorf("role: %q", rec.Role)
		}
		if rec.Text != "say hi" {
			t.Errorf("text: %q", rec.Text)
		}
		if rec.Session != "abc123" {
			t.Errorf("session: %q", rec.Session)
		}
		if rec.Project != "my-proj" {
			t.Errorf("project: %q", rec.Project)
		}
	})

	t.Run("assistant array content", func(t *testing.T) {
		line := `{"type":"assistant","timestamp":"2026-06-26T10:00:01.000Z","uuid":"def","message":{"role":"assistant","content":[{"type":"text","text":"hello there"}]}}`
		rec := p.Parse(path, line)
		if rec == nil {
			t.Fatal("expected record")
		}
		if rec.Text != "hello there" {
			t.Errorf("text: %q", rec.Text)
		}
	})

	t.Run("non-message type skipped", func(t *testing.T) {
		line := `{"type":"last-prompt","leafUuid":"x","sessionId":"y"}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for last-prompt type")
		}
	})

	t.Run("mode skipped", func(t *testing.T) {
		line := `{"type":"mode","mode":"normal","sessionId":"y"}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for mode type")
		}
	})
}

func TestCodexParse(t *testing.T) {
	p := codexProvider{}
	path := "/home/u/.codex/sessions/2026/06/26/rollout-abc.jsonl"

	t.Run("response_item message", func(t *testing.T) {
		line := `{"timestamp":"2026-06-26T10:00:00.000Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"do the thing"}]}}`
		rec := p.Parse(path, line)
		if rec == nil {
			t.Fatal("expected record")
		}
		if rec.Role != "developer" {
			t.Errorf("role: %q", rec.Role)
		}
		if rec.Text != "do the thing" {
			t.Errorf("text: %q", rec.Text)
		}
		if rec.Provider != "codex" {
			t.Errorf("provider: %q", rec.Provider)
		}
		if rec.Session != "rollout-abc" {
			t.Errorf("session: %q", rec.Session)
		}
	})

	t.Run("session_meta skipped", func(t *testing.T) {
		line := `{"timestamp":"2026-06-26T10:00:00.000Z","type":"session_meta","payload":{"id":"x"}}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for session_meta")
		}
	})

	t.Run("response_item non-message skipped", func(t *testing.T) {
		line := `{"timestamp":"2026-06-26T10:00:00.000Z","type":"response_item","payload":{"type":"function_call","role":"tool","content":[]}}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for non-message payload")
		}
	})
}

func TestOpencodeParse(t *testing.T) {
	p := opencodeProvider{}
	path := "/home/u/.local/state/opencode/prompt-history.jsonl"

	t.Run("user prompt", func(t *testing.T) {
		line := `{"input":"what does it mean preexisting config issue","parts":[{"type":"text","text":"..."}]}`
		rec := p.Parse(path, line)
		if rec == nil {
			t.Fatal("expected record")
		}
		if rec.Role != "user" {
			t.Errorf("role: %q", rec.Role)
		}
		if rec.Text != "what does it mean preexisting config issue" {
			t.Errorf("text: %q", rec.Text)
		}
		if rec.Session != "prompt-history" {
			t.Errorf("session: %q", rec.Session)
		}
	})

	t.Run("empty input skipped", func(t *testing.T) {
		line := `{"input":"","parts":[]}`
		if p.Parse(path, line) != nil {
			t.Fatal("expected nil for empty input")
		}
	})
}

func TestBuildProviderSet(t *testing.T) {
	all := buildProviderSet("")
	if len(all) != 4 {
		t.Errorf("expected 4 providers, got %d", len(all))
	}

	subset := buildProviderSet("cursor,codex")
	if len(subset) != 2 {
		t.Errorf("expected 2 providers, got %d", len(subset))
	}
	if subset[0].Name() != "cursor" || subset[1].Name() != "codex" {
		t.Errorf("wrong providers: %v %v", subset[0].Name(), subset[1].Name())
	}

	empty := buildProviderSet("nonexistent")
	if len(empty) != 0 {
		t.Errorf("expected 0 providers for unknown name")
	}
}
