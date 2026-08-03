# Design

> Produced / maintained via the `codebase-design` skill. Required by portfolio universal-pocock-policy (2026-07-30).

## Module map

| Module | Responsibility | May depend on |
|---|---|---|
| `cmd/mintmux` | Server daemon; Lua bridge host; integration test entry | internal/* |
| `cmd/mm-ctl` | Control: sessions, panes, send, capture, resize, signal | internal/proto |
| `cmd/mm-attach`, `cmd/mm-send` | Interactive attach; literal send+Enter | internal/proto |
| `cmd/jsonl-watch` | Poll agent-transcript JSONL; emit normalized records | internal/proto |
| `internal/proto` | JSONL wire protocol, frame limits | — |
| `internal/pane` | PTY lifecycle, ring buffer, fanout | creack/pty |
| `internal/server` | Sessions, client dispatch, control plane | internal/pane, internal/lua |
| `internal/lua` | gopher-lua `mm.*` table, send_blocking waiters | — |
| `internal/quota`, `internal/screen` | Token quota; screen renderer (no terminal output) | — |

## Dependency rules

- Allowed directions: cmd → internal; server → pane + lua; clients → proto only
- Forbidden: data-plane stall blocking control dispatch; send to closed pane without error; render terminal output in mintmux

## Interfaces / seams

- **Socket:** `/tmp/mintmux-<uid>.sock` (stable; TMPDIR ignored)
- **Wire:** JSONL frames, max 4 MiB (I-PROTO-1)
- **Lua:** `--script <path>`; only base/table/string/math/coroutine (I-LUA-1)
- **Invariants:** tensor equations in `docs/invariants.md`; oracle map in `docs/oracle-map.md`
- **Metrics:** AX-009/AX-010 counters wired only when delta > 0 observed in tests

## Test strategy

- `make test` — fast unit suite
- `make test-race` — all packages with -race (P0 gate step 1)
- `make test-integration` — boot real binary, dial unix socket (build tag `integration`)
- `make p0-gate` — build + test-race + test-integration
- Invariant violations are P1 blocks with line-level evidence

## Migration notes

- Go 1.26.4 required; integration tests excluded from plain `go test ./...`
- kill_session ACK semantics changed to synchronous lifecycle boundary for external supervisors
- Eleven CLI binaries under `cmd/`; see AGENTS.md for full list including mm-enforcer, mm-route, mm-review
