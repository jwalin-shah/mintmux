# mintmux

A PTY multiplexer written in Go. Clients connect over a Unix domain socket,
spawn sessions, subscribe to pane output, send bytes, resize, and signal.
An embedded Lua runtime exposes an `mm.*` agent-scripting surface.

## Layout

- `cmd/mintmux` — the server binary (also hosts the integration test, build tag `integration`)
- `cmd/mm-attach`, `cmd/mm-ctl`, `cmd/mm-send` — thin CLI clients
- `internal/proto` — JSONL wire protocol (envelope `{v:1, kind:...}`)
- `internal/pane` — PTY-backed pane (one process per pane, fanout to subscribers)
- `internal/server` — multiplexer (sessions, panes, client dispatch, Lua bridge)
- `internal/lua` — gopher-lua runtime; the `mm.*` table; `send_blocking` waiter table
- `internal/errs` — sentinel errors shared across packages
- `internal/metrics` — counters (AX-009/AX-010 wiring)
- `docs/` — design notes, tensor equation, pseudocode

## Build

```bash
make build
```

Produces `cmd/mintmux/mintmux` (excluded from git).

## Tests

```bash
make test           # fast unit suite
make test-race      # all packages with -race (GLOBAL.md P0 gate step 1)
make test-integration  # boot cmd/mintmux in a temp dir and dial the unix socket
make p0-gate        # build + test-race + test-integration
```

`test-integration` carries the build tag `integration` so plain `go test ./...`
stays fast.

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
