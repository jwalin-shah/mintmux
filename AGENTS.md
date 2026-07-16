# AGENTS.md — Mintmux

PTY multiplexer in Go. Clients connect over a Unix domain socket, spawn sessions,
subscribe to pane output, send bytes, resize, and signal. Used by firstmate as the
window manager backend for all crewmates (replaces tmux).

- **Language/stack:** Go 1.26.4, gopher-lua, creack/pty, golang.org/x/sys
- **Default branch:** `main`
- **Remote:** https://github.com/jwalin-shah/mintmux.git
- **Socket:** Unix domain socket at `/tmp/mintmux-<uid>.sock` (stable path; TMPDIR ignored)

## Build & Test [tags: build, test]

**Build:**
```bash
make build              # produces cmd/mintmux/mintmux (gitignored binary)
go build ./...          # or direct Go build
```

**Tests:**
```bash
make test               # fast unit suite
make test-race          # all packages with -race (required before milestone)
make test-integration   # boot real binary in temp dir, dial unix socket
make p0-gate            # build + test-race + test-integration (full gate)
make lint               # golangci-lint (optional, skip if not installed)
```

## Architecture [tags: architecture, overview]

Eleven CLI binaries under `cmd/`:
- `cmd/mintmux` — server daemon; listens on unix socket, dispatches commands, fans out PTY events.
- `cmd/mm-ctl` — control client: new-session, kill-session, kill-pane, list-panes, send, capture, resize, signal, ping.
- `cmd/mm-attach` — interactive attach client.
- `cmd/mm-send` — send literal text + Enter to a pane.
- `cmd/mm-edit` — edit a pane's scrollback buffer.
- `cmd/mm-enforcer` — policy enforcement agent.
- `cmd/mm-quota` — token quota tracking client.
- `cmd/mm-registry` — service registry client.
- `cmd/mm-review` — code review client.
- `cmd/mm-route` — request routing client.
- `cmd/jsonl-watch` — polls agent-transcript JSONL files from Cursor, Claude Code, Codex, and OpenCode; emits normalized records to stdout.

Internal packages:
- `internal/proto` — JSONL wire protocol.
- `internal/pane` — PTY-backed pane: one process per pane, fanout to subscribers.
- `internal/server` — multiplexer: sessions, panes, client dispatch, Lua bridge.
- `internal/lua` — gopher-lua runtime; mm.* table; send_blocking waiter table.

## Lua Bridge [tags: lua, scripting]

Embedded gopher-lua runtime exposes mm.* functions:

```lua
result = mm.send_blocking(1, "hi\n", 5000)
assert(result == "OK")
```

See internal/lua/lua.go and internal/server/lua_bridge.go. Start with --script <path>.

## Design Invariants [tags: invariants]

- I1: outBuf only receives events from subscribed panes.
- I6: ctrlIn and outBuf are separate channels; slow data won't stall dispatch.
- AX-005: sync.Once-protected close is idempotent.

## Known Quirks [tags: quirks]

- Integration tests are build-tagged: go test -tags integration ./cmd/mintmux/...
- go 1.26.4 required.
- macOS first, cross-platform not validated.
- Socket path is `/tmp/mintmux-<uid>.sock`; TMPDIR is intentionally ignored (macOS per-boot random dir).
- External deps: gopher-lua, creack/pty, golang.org/x/sys.

## Agent skills

### Issue tracker

Issues live as GitHub issues at https://github.com/jwalin-shah/mintmux. See `docs/agents/issue-tracker.md`.

### Triage labels

Uses the canonical five-role label vocabulary (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context layout: one `CONTEXT.md` + `docs/adr/` at the repo root (not yet created). See `docs/agents/domain.md`.
