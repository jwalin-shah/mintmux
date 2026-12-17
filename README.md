# mintmux

A PTY multiplexer written in Go. Clients connect over a Unix domain socket,
spawn sessions, subscribe to pane output, send bytes, resize, and signal.
An embedded Lua runtime exposes an `mm.*` agent-scripting surface. Firstmate
uses it as the window-manager backend for crewmates (replacing tmux).

## Architecture & Dataflow

Each connected client runs **three cooperating goroutines** plus one
forwarder goroutine per subscribed pane (`internal/server/client.go`):

```
                    unix socket  ~/.cache/mintmux/mintmux-<uid>.sock
                    (TMPDIR intentionally ignored; override -sock)
                                │
                      ┌─────────▼─────────┐
   {v:1,kind:cmd}\n ─►│     readLoop      │ decodes JSONL cmds; malformed
                      └─────────┬─────────┘ JSON → ctrl_ack EPROTO (conn
                                │ stays open); invalid cmd → EPROTO+close
                                ▼
                          ctrlIn (chan *Cmd, cap 64)          CONTROL PLANE
                                │
                      ┌─────────▼─────────┐
                      │  dispatcherLoop   │ dispatch(): sessions, panes,
                      └─────────┬─────────┘ send, resize, signal, capture…
                                │
              ack-only replies  ▼
                        ackBuf (chan *Event, cap 16)  ──────┐
                                                            │ priority:
        ┌───────────────┐                                   │ ackBuf is
        │  pane (PTY)   │   sub.Out (per-subscriber chan)   │ drained
        │  one process  │────────► forwarder goroutine ──►  │ BEFORE
        │  per pane     │  deliverPaneEvent() — non-blocking,every outBuf
        └───────┬───────┘    drops + overflow event if full │ read (I6)
                │            ▼                              │
                │      outBuf (chan *Event, cap 1024) ──────┤  DATA PLANE
                │                                           │
                │                  ┌────────────▼─────────┐
                │   out/exit/meta──►      writeLoop        │──► {v:1,kind:ev}\n
                └──────────────────►  (Frame, 4 MiB cap)  │
                                     └────────────────────┘
```

- **Control plane (`ctrlIn` → dispatch → `ackBuf`).** Commands are decoded
  from the wire, dispatched synchronously, and acknowledged via `ackBuf`
  (cap 16). `writeLoop` checks `ackBuf` non-blockingly before *every*
  `outBuf` read, so control responses never queue behind pane output.
- **Data plane (pane → forwarder → `outBuf`).** Each subscription spawns a
  forwarder goroutine that pulls from the pane's `sub.Out` and pushes onto
  `outBuf` (cap 1024). `deliverPaneEvent` never blocks: on a full buffer it
  drops and emits an `overflow` event (I-PANE-2, non-blocking fanout).
- **Wire (`internal/proto`).** One UTF-8 JSON object per line, `\n`-
  terminated. Every frame carries `{v:1, ...}`. Frames are capped at
  `MaxLineBytes = 4 MiB` (I-PROTO-1) so a malformed or hostile "line" cannot
  grow memory unboundedly; PTY chunk payloads are ≤ 32 KiB. EVENT kinds:
  `out, exit, overflow, resize, signal, send_ack, ctrl_ack, meta, ping,
  pong, fatal, capture`. CMD kinds: `hello, new_session, kill_session,
  attach, subscribe, unsubscribe, send, resize, signal, new_window,
  split_pane, kill_pane, list_panes, ping, capture_pane`.

## Layout

- `cmd/mintmux` — the server binary (also hosts the integration test, build tag `integration`)
- `cmd/mm-attach`, `cmd/mm-ctl`, `cmd/mm-send` — thin CLI clients
- `cmd/mm-edit`, `cmd/mm-enforcer`, `cmd/mm-quota`, `cmd/mm-registry`, `cmd/mm-review`, `cmd/mm-route` — operator clients
- `cmd/jsonl-watch` — poll agent-transcript JSONL; emit normalized records
- `internal/proto` — JSONL wire protocol (envelope `{v:1, kind:...}`)
- `internal/pane` — PTY-backed pane (one process per pane, fanout to subscribers)
- `internal/server` — multiplexer (sessions, panes, client dispatch, Lua bridge)
- `internal/lua` — gopher-lua runtime; the `mm.*` table; `send_blocking` waiter table
- `internal/quota`, `internal/screen` — token quota; screen renderer (no terminal output)
- `internal/metrics` — AX-009/AX-010 counters; `internal/utils.go` — shared helpers (e.g. ParseMultiplexerConfig)
- `docs/` — design notes, tensor equation, pseudocode, oracle map

## Build

```bash
make build
```

Produces `cmd/mintmux/mintmux` (excluded from git). Go 1.26.4 (see `go.mod`).

## Engineering Decisions & Rejected Alternatives

### JSONL `{v:1, kind:...}` wire protocol instead of protobuf/gRPC

The multiplexer's wire is one JSON object per line with a versioned envelope.
This protocol is debuggable with `nc -U`, scriptable from `jq` and shell,
framed by a single `\n` with no length prefix, and versionable up front via
the `v` field without a schema ceremony. PTY workloads are dominated by
small frames (≤ 32 KiB chunks) on a local Unix socket, so protobuf's
serialization savings don't pay for a codegen toolchain, a `.proto` artifact
that can drift from the Go structs, and gRPC's HTTP/2 framing machinery —
which buys nothing on a trusted same-host socket and actively obstructs
hand-rolled debugging of stuck sessions. The 4 MiB frame cap and strict
`ValidateCmd`/`ValidateEvent` checks give the safety properties gRPC gets
from its transport.

### Embedded sandboxed gopher-lua instead of external RPC plugins

Agent scripting runs **inside the server process** via gopher-lua
(`internal/lua`), not via subprocess or network plugins. The Lua state is
created with `SkipOpenLibs: true` and then re-opened with only
`{base, table, string, math, coroutine}` (I-LUA-1) — no `io`, no `os`, no
package loading. The only effect surface is the `mm.*` table (`send`,
`send_blocking`, `resize`, `signal`, `list_panes`, `new_session`,
`kill_session`, `capture_pane`, `capture_screen`, `wait_for`, `run`,
`ping`), which is bridged onto the same in-process Server the wire protocol
uses, so scripts and clients share authorization, identity, and panic
boundaries. External RPC plugins would introduce a second trust boundary, a
second failure mode taxonomy (plugin crash ≠ server crash), and process
lifecycle coupling for what is fundamentally *call my own API with better
semantics*. `send_blocking` waits on a waiter channel that is closed exactly
once via `sync.Once` (I-LUA-6/AX-005).

### Control/data channel separation (I6 / I-CLIENT-3)

`ctrlIn`/`ackBuf` (control) and `outBuf` (data) are physically separate
channels with independent buffers (64/16 vs 1024) and a writer that
prioritizes acks. The failure mode being defended: a PTY spewing output to
a slow or dead subscriber must never delay a `kill_session` ack, a `ping`
response, or dispatch ordering for a *different*, healthy client. Data-plane
pressure is contained by non-blocking fanout (drop + `overflow` event);
control-plane requests are bounded by the socket read loop. The
alternative — one muxed channel with per-message priority — requires
heap-managing priorities inside a shared buffer and still lets a full
shared buffer stall everyone; separate fixed-size channels make each plane's
backpressure algebra obvious and testable (`internal/server/wire_test.go`).

### `kill_session` is a synchronous lifecycle boundary

The wire ACK for `kill_session` is sent only after every pane completes its
bounded SIGTERM/SIGKILL path and the child is reaped (`a28ded4`). External
supervisors can take OK to mean *no pane child is still running* — verified
via `list-panes` if paranoid, actionable even without it.

## Real Failures Found & Closed

All of the following were reproduced under `go test -race` and closed; the
fixes and their regression tests live in git history:

- **Slow data subscriber stalled the control plane.** The motivation for
  I6: output to a wedged client could backpressure dispatch for all
  clients. Closed by the ctrlIn/ackBuf/outBuf separation above plus
  non-blocking fanout that drops output and emits `overflow`
  (`deliverPaneEvent`, `internal/server/client.go`), never blocking the
  dispatcher or other clients.
- **Data race in `proto/frame.go` fanout.** `WriteEvent`/`WriteCmd` mutated
  `ev.V` in place while the same `*Event` was being fanned out to multiple
  subscribers' Frames — `TestWire_MultiClient` caught it under `-race`.
  Fixed by struct-copying before setting `Version` (`f6b9a46`); the
  copy-on-zero-version rule is now inscribed in the frame.go comments.
- **Auto-restart pane lifecycle (gnhf series).** The persistent-session
  auto-restart feature (`e13ddd0`) initially shipped with kill/restart
  races. Closed across eight `-race`-verified fixes: `new_window` dispatch
  dropping the Restart flag (`736a689`), restart-pane exit suppressing
  respawn on explicit kill via an atomic `explicitKill` flag (TOCTOU,
  `a9fa751`), forwarders torn down before delivering the exit event
  (`54c2cad`), orphaned panes respawning during server shutdown
  (`b6a3958`), incomplete forwarder cleanup on the respawnPane error path
  (`5bab82b`), wire-level restart-suppression regression test
  (TestWire_KillSessionSuppressesRestart, `331ff60`), and a Lua-side
  `mm.kill_session` TOCTOU that missed `MarkExplicitKill` and could spawn
  orphaned replacement panes (`9946be8`).
- **mm-route trusting undurable quota.** The router (DESIGN §3) reads
  subscriptions plus cached quota/router/rate-limit state. It historically
  could route on quota snapshots that were unknown, stale, or lost.
  Closed: fail closed when provider quota is unknown (`1a79130`), when the
  freshest snapshot is older than the 1-hour staleness threshold
  (`6427f7f`, `staleThreshold`), when the snapshot is not durable
  (`6ebfe20`, regression-tested in `cmd/mm-route/main_test.go`), when the
  route cache is schema-invalid (`7f6460f`), or when cache persistence
  itself errors (`c6ee517`). Updates to the shared rate-limit state are
  serialized (`524ee56`, `1bf1dbd`), provider credential absence fails
  closed (`836f934`), and routing output redacts credentials (`a35ca06`).

## Tests

```bash
make test              # fast unit suite  (go test ./...)
make test-race         # all packages with -race (GLOBAL.md P0 gate step 1)
make test-integration  # boot cmd/mintmux in a temp dir and dial the unix socket
make p0-gate           # build + test-race + test-integration
```

`test-integration` carries the build tag `integration` so plain
`go test ./...` stays fast. Verified on this branch: `go vet ./...` clean,
`go test ./...` passes (all packages; the `mm-route` routing suite is the
long pole at ~26 s).

## CI

`.github/workflows/ci.yml` runs Go (version pinned from `go.mod`), `go vet
./...`, and `go test ./...` on every push to `main` and every pull request.

## Lua bridge

```lua
-- pings pane 1 and waits up to 5s for the send_ack
result = mm.send_blocking(1, "hi\n", 5000)
assert(result == "OK")
```

The Lua runtime is constructed in `cmd/mintmux/main.go`, bridged into every
live pane via `Server.BridgeLua`, and drained by a dedicated goroutine
(`luaRT.Run(ctx)`). See `internal/server/lua_bridge.go` for the forwarder
goroutine and `internal/lua/lua.go` for the callback channel + Run loop.

## Invariants

Tracked in `docs/tensor-equation.md` (in-repo). The short version:

- I1: a client's outBuf only receives events from panes in `c.subs`.
- I6: control-plane (`ctrlIn`) and data-plane (`outBuf`) are separate
  channels; a slow data consumer cannot stall dispatch.
- AX-005: every `sync.Once`-protected close is idempotent.
- AX-009/AX-010: every counter is wired only when delta > 0 is observed in a test.
