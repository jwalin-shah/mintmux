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

`kill_session` is a synchronous lifecycle boundary for external supervisors. The
wire acknowledgement is sent only after each pane completes its bounded
SIGTERM/SIGKILL close path and child reap. Callers may still confirm that the
session name is absent with `list-panes`, but an OK acknowledgement must not be
issued while the pane child is still running.
- `internal/lua` — gopher-lua runtime; mm.* table; send_blocking waiter table.

## Lua Bridge [tags: lua, scripting]

Embedded gopher-lua runtime exposes mm.* functions:

```lua
result = mm.send_blocking(1, "hi\n", 5000)
assert(result == "OK")
```

See internal/lua/lua.go and internal/server/lua_bridge.go. Start with --script <path>.

## Design Invariants [tags: invariants]

All invariants are expressed as tensor equations in `docs/invariants.md` and mapped to
orbit oracles in `docs/oracle-map.md`. The orbit oracle system lives at
`~/projects/orbit/docs/research/`.

### Invariant index

| Prefix | Subsystem | File | Primary Oracle |
|---|---|---|---|
| I-PTY-* | PTY lifecycle | `internal/pane/pane.go` | `pty.md` |
| I-CLOSE-* | Idempotent close (sync.Once) | `internal/pane/pane.go`, `internal/server/client.go`, `internal/server/server.go`, `internal/lua/lua.go` | `owicki-gries-oracle.md` |
| I-PANE-* | Pane management (concurrent access) | `internal/pane/pane.go` | `owicki-gries-oracle.md` |
| I-RING-* | Ring buffer | `internal/pane/ring.go` | `ostep-oracle.md` |
| I-CLIENT-* | Client multiplexer | `internal/server/client.go`, `internal/server/control.go`, `internal/server/server.go` | `ousterhout-oracle.md` |
| I-SESS-* | Session/window management | `internal/server/session.go` | `ousterhout-oracle.md` |
| I-LUA-* | Lua sandbox | `internal/lua/lua.go`, `internal/server/lua_bridge.go` | `gvisor.md` |
| I-PROTO-* | Protocol/wire format | `internal/proto/frame.go`, `internal/proto/proto.go` | `kernighan-plaughter-oracle.md` |
| I-QUOTA-* | Quota management | `internal/quota/quota.go` | `ostep-oracle.md` |
| I-SCREEN-* | Screen rendering | `internal/screen/renderer.go` | `ousterhout-oracle.md` |

### Key invariants (quick reference)

- **I-PTY-1**: `∀pty: master_opened → slave_opened → child_forked → master_closed → slave_closed`
- **I-CLOSE-1**: `∀pane: Close(); Close() → no panic` (sync.Once)
- **I-CLOSE-5**: `∀pane: send_to_closed_pane → error, not panic` (closeMu serialization)
- **I-PANE-2**: `∀subscriber: fanout is non-blocking; full channel drops`
- **I-RING-4**: `∀ring: Bytes() returns FIFO order`
- **I-CLIENT-3**: `∀client: ctrlIn/ackBuf (control) and outBuf (data) are separate channels` (I6)
- **I-LUA-1**: `∀script: only {base,table,string,math,coroutine} available`
- **I-LUA-6**: `∀waiter: wakeup channel closed exactly once` (sync.Once)
- **I-PROTO-1**: `∀frame: len ≤ MaxLineBytes (4 MiB)`
- **I-QUOTA-1**: `∀quota: balance >= 0 after every operation`
- **I-SCREEN-1**: `∀screen: mintmux does NOT render terminal output`

### P0 gate (before milestone)

```bash
make p0-gate   # build + test-race + test-integration
```

All invariant equations must be provably satisfied by the source. Any violation
is a P1 block with line-level evidence.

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
Added ParseMultiplexerConfig utility to internal/utils.go
