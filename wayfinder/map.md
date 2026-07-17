# mintmux — Wayfinder Map

Label: `wayfinder:map`
Created: 2026-07-17

## What It Is

Go PTY multiplexer with Lua scripting bridge. Unix socket protocol, pane
management, session persistence, auto-restart pane support. Bridge's
runtime dependency for agent session management (shellout via mm-ctl).

## Current State

- **Branch:** `main` — clean
- **Build:** ✅ go build, go test, go vet all pass
- **Tests:** All packages pass, race detector clean
- **CI:** None configured
- **Deployed:** Yes — LaunchAgent managed, PID 4744
- **Last commit:** `d473d76` (2026-07-16) docs/gofmt

## Architecture

- 11 CLI binaries: mintmux (server), mm-ctl (client), mm-lua, mm-info, etc.
- Unix socket: `~/.cache/mintmux/mintmux-$(id -u).sock`
- Lua scripting bridge for programmatic pane control
- Auto-restart pane feature (July 2026) + 10 race/leak fixes

## Tickets

### 🔴 Active

1. **Add CI** — mintmux has no GitHub Actions. Add `go test -race` and `go vet` on push.

### 🟡 Next

2. **Document Lua scripting API** — the bridge is functional but undocumented. What are the available Lua functions?

### 🔵 Future

3. **golangci-lint** — Makefile has a lint target but golangci-lint isn't installed. Worth adding or removing the target.
