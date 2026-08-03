# Domain context

> Produced / maintained via the `domain-modeling` skill. Required by portfolio universal-pocock-policy (2026-07-30).

## Purpose

Mintmux is a **PTY multiplexer** written in Go. Clients connect over a Unix domain socket to spawn sessions, subscribe to pane output, send bytes, resize, and signal. Firstmate uses it as the window-manager backend for crewmates (replacing tmux). An embedded Lua runtime exposes `mm.*` for agent scripting.

## Ubiquitous language

| Term | Meaning |
|---|---|
| Session | Named group of panes under multiplexer control |
| Pane | PTY-backed process with fanout to subscribers |
| Client | Unix-socket peer with separate control and data channels |
| Frame | JSONL wire envelope `{v:1, kind:...}` capped at MaxLineBytes |
| send_blocking | Lua call that waits for send_ack with timeout |
| kill_session | Synchronous lifecycle boundary; OK only after child reap |

## Entities

| Entity | Invariants | Owner |
|---|---|---|
| Server (`cmd/mintmux`) | Listens `/tmp/mintmux-<uid>.sock`; TMPDIR ignored | mintmux |
| Pane | One process per pane; non-blocking fanout (drops on full channel) | internal/pane |
| Client | ctrlIn/ackBuf separate from outBuf (I6) | internal/server |
| Lua runtime | Sandboxed libs only; send_blocking waiter closed once | internal/lua |
| Quota | balance >= 0 after every operation | internal/quota |

## Boundaries

- **In scope:** multiplexer server, CLI clients, JSONL protocol, Lua bridge, jsonl-watch transcript poller
- **Out of scope:** terminal rendering (mintmux does NOT render output), cross-platform validation (macOS first)
- **Upstream dependencies:** creack/pty, gopher-lua, golang.org/x/sys
- **Downstream consumers:** firstmate crewmate sessions, orbit oracle verification (`docs/oracle-map.md`)

## Events / lifecycle

1. Server boots → binds unix socket → accepts clients
2. Client subscribes to pane → receives events on outBuf only for subscribed panes (I1)
3. Pane close → sync.Once idempotent close path (AX-005)
4. kill_session → bounded SIGTERM/SIGKILL → reap → wire ACK

## Open questions

- Cross-platform socket and PTY behavior beyond macOS
- mm-enforcer, mm-quota, mm-registry integration with running-machine grants
