# Oracle Map — mintmux to orbit research

Each mintmux subsystem maps to one or more orbit oracles at `~/projects/orbit/docs/research/`.
Oracles provide the canonical invariant structure, enforcement patterns, and proof strategies.

---

## How to Use This Map

1. Identify the subsystem you are working on.
2. Read the mapped oracle(s) from the orbit repo.
3. Consult the invariant equations in `docs/invariants.md`.
4. Write or verify TestAX tests against the equations.
5. Run the P0 gate: `make p0-gate`.

---

## 1. PTY Lifecycle

**Files:** `internal/pane/pane.go`, `internal/pane/syscall.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/pty.md` | PTY lifecycle ordering | I-PTY-1 |
| | Signal propagation (SIGHUP/SIGWINCH/SIGINT) | I-PTY-2 |
| | EIO on master close | I-PTY-3 |
| | raw mode, process group, TIOCSWINSZ | I-PTY-1, I-PTY-2 |

**Key mappings:**
- `pty.md` §1 "PTY lifecycle" → I-PTY-1 (master → slave → child → master close → slave close)
- `pty.md` §2 "Signal propagation" → I-PTY-2 (SIGWINCH on resize, SIGHUP on master close, SIGINT on ^C)
- `pty.md` §5 "EIO on master close" → I-PTY-3 (slave reads return EIO after master close)
- `pty.md` §6 "Resize handling" → pane.writer handles TIOCSWINSZ ioctl
- `pty.md` "Go enforcement" → sync.Once for idempotent close; syscall.TIOCSWINSZ for resize
- `pty.md` "mintmux test patterns" → TestAX_PaneLifecycle, TestAX_PaneSendCloseNoPanic, TestAX_LuaWakeupNoPanic

---

## 2. Idempotent Close (sync.Once)

**Files:** `internal/pane/pane.go`, `internal/server/client.go`, `internal/server/server.go`, `internal/lua/lua.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/owicki-gries-oracle.md` | Interference freedom for concurrent close | I-CLOSE-1 through I-CLOSE-5 |
| `oracle/pty.md` | sync.Once pattern for pane close | I-CLOSE-1 |

**Key mappings:**
- `pty.md` §8 "Go enforcement" sync.Once → all I-CLOSE* equations
- `owicki-gries-oracle.md` §2 "Interference Freedom" → proof that `Close` goroutine and `Send` goroutine do not interfere. Specifically: the `closeMu` in Pane serializes the `Send` ↔ `Close` TOCTOU window (pane.go:224-238). In Owicki-Gries terms: the assertion `{p.closed == false}` in `Send` is not invalidated by `Close`'s mutation of `p.closed` because `closeMu` provides mutual exclusion.

---

## 3. Pane Management (Concurrent Access)

**Files:** `internal/pane/pane.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/owicki-gries-oracle.md` | Sequential correctness + interference freedom of subscriber map | I-PANE-1 through I-PANE-4 |

**Key mappings:**
- `owicki-gries-oracle.md` §1 "Sequential Correctness" → each goroutine (reader, writer, fanout) is correct in isolation
- `owicki-gries-oracle.md` §2 "Interference Freedom" → `muSubs` serializes all map accesses; `closeMu` serializes send/close window. Cross-goroutine obligations:
  - reader goroutine (writes scrollback, calls fanout) × writer goroutine (calls fanout via in_chan dispatch) → `muSubs` prevents concurrent map mutation
  - fanout goroutine (reads subs map) × Close goroutine (sets closed, calls Unsubscribe) → `muSubs` + `closeMu`
- `owicki-gries-oracle.md` "Go enforcement" → mutex-protected sections are atomic statements in O-G terms

---

## 4. Ring Buffer

**Files:** `internal/pane/ring.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ostep-oracle.md` | Bounded buffer, fixed-size circular FIFO | I-RING-1 through I-RING-5 |

**Key mappings:**
- `ostep-oracle.md` §3 "Concurrency" bounded buffer → I-RING-1 (capacity is RingBytes)
- `ostep-oracle.md` §3 FIFO queue semantics → I-RING-4 (Bytes returns chronological order)
- `ostep-oracle.md` §3 mutex enforcement → I-RING-5 (Ring.mu serializes write/read)
- `ostep-oracle.md` §3 "Producer-consumer" → pane.fanout produces, ScrollbackBytes consumes

---

## 5. Client Multiplexer

**Files:** `internal/server/client.go`, `internal/server/control.go`, `internal/server/server.go`, `internal/server/dispatcher.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ousterhout-oracle.md` | Deep module design, information hiding | I-CLIENT-1 through I-CLIENT-5 |
| `oracle/ostep-oracle.md` | Concurrency: bounded buffers, goroutine lifecycle | I-CLIENT-2, I-CLIENT-3 |

**Key mappings:**
- `ousterhout-oracle.md` §1 "Deep Modules" → Server is deep (3 public methods: Listen, Serve, Close). Client is deep (1 public method: Run, plus Close). The three-goroutine architecture (readLoop, writeLoop, dispatcherLoop) is hidden; callers only see `Run()`.
- `ousterhout-oracle.md` §2 "Information Hiding" → Secrets hidden: per-pane forwarder goroutines, synchronous-fair select in writeLoop, pane event fanout, subscriber management.
- `ostep-oracle.md` §3 bounded buffers → outBuf (1024 capacity), ctrlIn (64 capacity), ackBuf (16 capacity). All are bounded so backpressure is explicit and measurable.
- `owicki-gries-oracle.md` → forwardEvents (goroutine per subscribed pane), its done channel, and the subscriber map. Interference freedom: stopForwarder closes done; forwardEvents must observe this and exit. The priority-check and re-check pattern (client.go:207-209, 224-226) is an Owicki-Gries interference-freedom fix for the P1 "stray event after unsubscribe" race.

---

## 6. Session/Window Management

**Files:** `internal/server/session.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ousterhout-oracle.md` | Simple data structures, minimal interface | I-SESS-1 through I-SESS-4 |

**Key mappings:**
- `ousterhout-oracle.md` §1 "Deep Modules" → Session operations are few (addWindow, addPane, removePaneAt, replacePaneAt, eachPane, Panes). The implementation is simple (mutex-protected slice operations) but the ergonomic benefit is large (callers don't manage window structures directly).
- `ousterhout-oracle.md` §2 "Information Hiding" → The window/pane layout is hidden behind Session. Callers use named sessions and pane IDs, not window indices.

---

## 7. Lua Sandbox

**Files:** `internal/lua/lua.go`, `internal/lua/mm_table.go`, `internal/server/lua_bridge.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/gvisor.md` | Sandbox safety, library whitelisting | I-LUA-1, I-LUA-2 |
| `oracle/saltzer-schroeder-oracle.md` | Economy of mechanism, fail-safe defaults, least privilege | I-LUA-1 |
| `oracle/owicki-gries-oracle.md` | Dispatch producer/consumer correctness | I-LUA-3, I-LUA-6 |
| `oracle/pty.md` | Lua wakeup test patterns | I-LUA-6 |

**Key mappings:**
- `gvisor.md` §7 "Resource bounding" → I-LUA-2 (330ms Lua execution timeout via `lua.NewOptions{Timeout: ...}`). gVisor uses cgroups/rlimits for CPU bounding; we use the Lua interpreter timeout.
- `gvisor.md` Key finding "L1-L7 defense layers" → I-LUA-1. The Lua sandbox is a language-level sandbox (equivalent to gVisor L7). Unlike gVisor it does not have seccomp (L1/L2) or filesystem isolation (L4) — the Lua sandbox cannot touch the OS, so those layers are unnecessary for the language runtime. Every mm.* function that touches the OS must be explicitly registered in `registerMM()`.
- `saltzer-schroeder-oracle.md` §1 "Economy of Mechanism" → The Lua bridge is minimal: `registerMM` creates exactly 15 functions on the `mm` table. The callback dispatch is a single function (`dispatchOne`).
- `saltzer-schroeder-oracle.md` §2 "Fail-Safe Defaults" → I-LUA-1. Default deny: no libraries are opened. Only explicitly whitelisted libraries (base, table, string, math, coroutine) are available.
- `saltzer-schroeder-oracle.md` §3 "Least Privilege" → The mm.* functions expose only what agent scripts need: send, send_blocking, resize, signal, list_panes, new_session, kill_session, capture_pane, capture_screen, wait_for, run, on_event, off_event, ping. Nothing else.
- `owicki-gries-oracle.md` → dispatchOne (event → Lua callbacks) is correct in isolation. Interference freedom: Producer goroutines (forwardLua, dispatchOne's callback invocations) do not interfere with each other because the LState is single-threaded (r.mu). The dispatchWg + closed double-check (lua.go:195-210) ensures Close does not close cbCh while a producer is mid-send.

---

## 8. Protocol / Wire Format

**Files:** `internal/proto/frame.go`, `internal/proto/proto.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ostep-oracle.md` | Bounded memory, concurrency | I-PROTO-1, I-PROTO-5 |
| `oracle/kernighan-plaughter-oracle.md` | Simplicity, clarity, wire format design | I-PROTO-2, I-PROTO-3, I-PROTO-4 |

**Key mappings:**
- `ostep-oracle.md` §2 bounded buffer → I-PROTO-1 (MaxLineBytes = 4 MiB). Prevents unbounded memory from oversized frames.
- `kernighan-plaughter-oracle.md` §1 "Simplicity" → I-PROTO-2, I-PROTO-3. JSONL wire format: one JSON object per line, `\n`-terminated. Validation is an exhaustive switch on Kind (simplicity over generality).
- `kernighan-plaughter-oracle.md` §3 "Clarity" → I-PROTO-4. Copy-on-zero-V pattern: `ev2 := *ev` before mutation prevents data races on shared Event pointers. Clear, explicit, boring.
- `ostep-oracle.md` §3 "Concurrency" → I-PROTO-5. Write mutex: `f.mu` serializes Write+Flush.

---

## 9. Quota Management

**Files:** `internal/quota/quota.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ostep-oracle.md` | Bounded resource contract | I-QUOTA-1, I-QUOTA-2 |

**Key mappings:**
- `ostep-oracle.md` §7 resource contracts → I-QUOTA-1 (non-negative balance), I-QUOTA-2 (bounded spend). Tokens are a bounded resource; Deduct enforces the invariant atomically.

---

## 10. Screen Rendering

**Files:** `internal/screen/renderer.go`

### Primary Oracle

| File | Invariant | Coverage |
|---|---|---|
| `oracle/ousterhout-oracle.md` | Information hiding | I-SCREEN-1 |

**Key mappings:**
- `ousterhout-oracle.md` §2 "Information Hiding" → I-SCREEN-1. Rendering is a secret known only to clients. mintmux does not interpret ANSI escape sequences, track cursor position, or manage alternate screens. This is a design choice that keeps the mintmux interface deep: raw bytes in, structured events out.

---

## Summary Table

| mintmux Subsystem | Primary Oracle | Secondary Oracles | Invariant Prefix |
|---|---|---|---|
| PTY lifecycle | `pty.md` | — | I-PTY-* |
| Idempotent close | `owicki-gries-oracle.md` | `pty.md` | I-CLOSE-* |
| Pane management | `owicki-gries-oracle.md` | — | I-PANE-* |
| Ring buffer | `ostep-oracle.md` | — | I-RING-* |
| Client multiplexer | `ousterhout-oracle.md` | `ostep-oracle.md`, `owicki-gries-oracle.md` | I-CLIENT-* |
| Session/window | `ousterhout-oracle.md` | — | I-SESS-* |
| Lua sandbox | `gvisor.md` | `saltzer-schroeder-oracle.md`, `owicki-gries-oracle.md` | I-LUA-* |
| Protocol | `kernighan-plaughter-oracle.md` | `ostep-oracle.md` | I-PROTO-* |
| Quota | `ostep-oracle.md` | — | I-QUOTA-* |
| Screen | `ousterhout-oracle.md` | — | I-SCREEN-* |
