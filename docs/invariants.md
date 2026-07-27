# mintmux — Invariant Gates (Tensor Equations + Oracle Mappings)

This file is the live invariant catalog for mintmux. Every invariant is expressed as a
first-order-logic tensor equation, mapped to an orbit oracle for proof structure, and annotated
with its enforcement mechanism in the Go source.

## Convention

- `∀k,t: expr` — universal quantification over index k and logical time t
- `AX-NNN` — orbit-style test gate name. Not yet created; this file declares what should exist.
- `oracle/<name>` — reference to `~/projects/orbit/docs/research/<name>.md`
- **P0** — hard block. **P1** — provable violation with equation + line. **P2** — advisory.

---

## 1. PTY Lifecycle

**Subsystem:** `internal/pane/pane.go`

### Tensor Equations

```
I-PTY-1 (Lifecycle ordering):
  ∀pty: master_opened(p) → slave_opened(p) → child_forked(p) → child_execs_shell(p)
        → master_closed(p) → slave_closed(p)

I-PTY-2 (Signal propagation):
  ∀signal s:
    s = SIGWINCH → pane.pty.Setsize(p, ws)                   [via writer goroutine]
    s = SIGHUP   → kernel delivers to foreground process group [on master close]
    s = SIGINT   → kernel delivers on ^C                      [raw mode passthrough]

I-PTY-3 (EIO on master close):
  ∀slave_read: master_closed(p) at time t → p.pty.Read returns EIO at time t+1
```

**Oracle mapping:** `oracle/pty` — PTY lifecycle, signal propagation, EIO invariant.

**Enforcement:**
- `pane.Close()` closes the master fd (`p.pty.Close()`), then SIGTERMs the process group.
- Reader goroutine exits on `err == io.EOF` from the closed master.
- `killPg(pgid, sig)` sends signals to process group.
- Resize: `pty.Setsize(p.pty, ws)` from writer goroutine.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_PaneLifecycle` | I-PTY-1 | Spawn → drain → Close twice; second Close is no-op |
| `TestAX_PaneSignals` | I-PTY-2 | Resize sends SIGWINCH; Close sends SIGHUP/SIGTERM |
| `TestAX_PaneEIO` | I-PTY-3 | Read returns EIO after close |

---

## 2. Idempotent Close (sync.Once)

**Subsystem:** `internal/pane/pane.go`, `internal/server/client.go`, `internal/server/server.go`, `internal/lua/lua.go`

### Tensor Equations

```
I-CLOSE-1 (Pane close idempotence):
  ∀pane p: Close(p); Close(p) → no panic, second call is no-op
  Proof: p.closeOnce.Do guarantees body executes at most once.
         p.closed atomic.Bool set inside closeOnce; Send reads p.closed under closeMu.

I-CLOSE-2 (Client close idempotence):
  ∀client c: Close(c); Close(c) → no panic, closeOnce
  Proof: c.closeOnce.Do → close(c.done) → c.conn.Close()

I-CLOSE-3 (Server close idempotence):
  ∀server s: Close(s); Close(s) → no panic, closeOnce
  Proof: s.closeOnce.Do → close listener → close all clients → wait → close all panes

I-CLOSE-4 (Lua Runtime close idempotence):
  ∀runtime r: Close(r); Close(r) → no panic, closeOnce
  Proof: r.closeOnce.Do → set closed → close shutdown → wait dispatchWg → close cbCh → close LState

I-CLOSE-5 (Send to closed pane):
  ∀pane p, sends s: isClosed(p) at time t → Send(s) at time t+1 returns error "pane closed"
  Proof: closeMu serializes closed-check and channel send (TOCTOU fix in pane.go:224-238)
```

**Oracle mapping:** `oracle/owicki-gries` — Interference freedom for concurrent close correctness;
`oracle/pty` — sync.Once pattern documented for mintmux.

**Enforcement:**
- `sync.Once` in every close path (Pane, Client, Server, Runtime).
- `closeMu` mutex in Pane.Serializes closes the `Send` ↔ `Close` TOCTOU window.
- Runtime's `dispatchWg.Wait` ensures in-flight Dispatch producers observe closed flag before cbCh is closed.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_PaneCloseNoPanic` | I-CLOSE-1 | Close; Close → no panic |
| `TestAX_PaneSendCloseNoPanic` | I-CLOSE-5 | Send to closed pane returns error, not panic |
| `TestAX_ClientCloseNoPanic` | I-CLOSE-2 | Client.Close; Close → no panic |
| `TestAX_ServerCloseNoPanic` | I-CLOSE-3 | Server.Close; Close → no panic |
| `TestAX_LuaCloseNoPanic` | I-CLOSE-4 | Runtime.Close; Close → no panic |

---

## 3. Pane Management (Concurrent Access)

**Subsystem:** `internal/pane/pane.go`, `internal/server/dispatcher.go`

### Tensor Equations

```
I-PANE-1 (Subscriber list safety):
  ∀pane p, client c:
    Subscribe(c) and concurrent Unsubscribe(c) → no data race
    Proof: p.muSubs guards map[uint64]*Sub reads and writes.

I-PANE-2 (Fanout non-blocking):
  ∀pane p, subscriber s, event ev:
    send(s.Out, ev) is non-blocking per I6
    Proof: select { case s.Out <- ev: default: } — on full, enqueue overflow or mark Dead.

I-PANE-3 (Dead subscriber isolation):
  ∀pane p, subscriber s:
    s.Dead.Load() == true → fanout skips s entirely (I4)
    Proof: early return at pane.fanout:416-418.

I-PANE-4 (Close → Subscriber drain):
  ∀client c, pane p:
    unsubscribe(c, p) → close(done) → drain sub.Out so forwarder exits without delivering stray events
    Proof: forwardEvents priority-check at top of every iteration; re-check after dequeue (client.go:202-235).
```

**Oracle mapping:** `oracle/owicki-gries` — Interference freedom: multiple goroutines (reader, writer, dispatcher) access shared subscriber map under `muSubs`. Sequential correctness: each goroutine's critical section is correct in isolation. Interference freedom: `muSubs` lock acquisition serializes all map mutations.

**Enforcement:**
- `p.muSubs sync.RWMutex` for subscriber map access.
- `p.closeMu sync.Mutex` for send/close serialization.
- `s.Dead atomic.Bool` for wedged subscriber detection.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_ConcurrentSubUnsub` | I-PANE-1 | 10 goroutines subscribing/unsubscribing concurrently, no panic |
| `TestAX_FanoutNoBlock` | I-PANE-2 | Full subscriber channel drops instead of blocking |
| `TestAX_StrayEventAfterUnsub` | I-PANE-4 | No events delivered after unsubscribe ctrl_ack |

---

## 4. Ring Buffer (Per-Subscriber and Scrollback)

**Subsystem:** `internal/pane/ring.go`

### Tensor Equations

```
I-RING-1 (Bounded capacity):
  ∀ring r: len(r.buf) == RingBytes (64 KiB)
  Proof: NewRing(cap) allocates buf = make([]byte, cap). r.cap is read-only after construction.

I-RING-2 (Write within capacity preserves data):
  ∀ring r, bytes b where len(b) < cap(r):
    Write(r, b) → all bytes in b are present in the ring after write
    Proof: Two cases — no wrap (copy into buf[r.head:]), or wrap (two copies).

I-RING-3 (Overwrite of oldest on overflow):
  ∀ring r, bytes b where len(b) >= cap(r):
    Write(r, b) → ring contains only the last cap(r) bytes of b
    Proof: copy(r.buf, b[len(b)-r.cap:]); r.head = 0; r.size = r.cap

I-RING-4 (Chronological read):
  ∀ring r: Bytes(r) returns data in the order Write was called
    Proof: two cases — if size < cap, copy buf[:r.size]; if size == cap, copy from r.head through wrap.

I-RING-5 (Goroutine safety):
  ∀ring r, concurrent Writes:
    Ring.mu serializes access — only one goroutine writes at a time
    Note: Ring is NOT multi-writer-safe; only the pane.fanout goroutine (single writer) calls Write.
    Reads (ScrollbackBytes) synchronize via Ring.mu.
```

**Oracle mapping:** `oracle/ostep` — Bounded buffer, fixed-size circular buffer pattern. Per-subscriber ring satisfies OSTEP bounded memory contract.

**Enforcement:**
- `Ring.mu sync.Mutex` guards read/write access.
- Single goroutine writer invariant: only `pane.fanout` calls `Ring.Write`.
- Test verifies chronological ordering of bytes returned by `Bytes()`.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_RingWritePreserves` | I-RING-2 | Write under capacity preserves all bytes |
| `TestAX_RingOverflow` | I-RING-3 | Write over capacity retains only last cap bytes |
| `TestAX_RingChronological` | I-RING-4 | Bytes() returns FIFO order |

---

## 5. Client Multiplexer (Server)

**Subsystem:** `internal/server/client.go`, `internal/server/server.go`, `internal/server/control.go`, `internal/server/dispatcher.go`

### Tensor Equations

```
I-CLIENT-1 (Explicit client lifecycle):
  ∀client c: lifecycle(c) = newClient → Run → Close
    Run spawns readLoop, writeLoop, dispatcherLoop.
    Run blocks until all three exit, then stopAllForwarders, then forwardersWg.Wait.
    Proof: Client.Run() orchestrates all goroutines and cleanup.

I-CLIENT-2 (Three-goroutine architecture):
  ∀client c: readLoop → ctrlIn → dispatcherLoop → outBuf/ackBuf → writeLoop
    Each has a ctx.Done() shutdown path via c.done channel closed in Close().
    Proof: every select case in readLoop, writeLoop, dispatcherLoop includes <-c.done.

I-CLIENT-3 (Control/data plane isolation, I6):
  ∀client c: ackBuf (control) and outBuf (data) are separate channels
    writeLoop drains ackBuf before outBuf (priority: I6)
    Proof: writeLoop: select { case ev := <-c.ackBuf: ... } before outBuf read.
           ackBuf used for ctrl_ack; outBuf used for pane events.
           A slow data subscriber cannot stall control commands.

I-CLIENT-4 (Subscribe-to-forwarder):
  ∀client c, pane p:
    subscribePane(c, p) → forwardEvents goroutine started with dedicated done channel
    unsubscribePane(c, p) → close(done) → drain sub.Out → Unsubscribe from pane
    Proof: client.go:266-290, 321-353.

I-CLIENT-5 (Panes persist after child exit):
  ∀pane p: child exits at time t → p stays in s.panes (for capture_pane)
    p is removed only by explicit kill_pane/kill_session
    Proof: handlePaneExit stops forwarders and removes from session window,
           but does NOT unregisterPane from s.panes. unregisterPane is called in kill_pane/kill_session only.
```

**Oracle mapping:** `oracle/ousterhout` — Deep module design. Server interface is 3 operations (Listen, Serve, Close). Client interface is 2 operations (newClient, Run). The three-goroutine architecture is information hiding: callers don't know about readLoop/writeLoop/dispatcherLoop.

**Enforcement:**
- `c.done` channel closed by Close() signals all goroutines.
- `c.ackBuf` (priority channel) and `c.outBuf` (data channel) are separate channels.
- Read deadline on Unix socket: `c.conn.SetReadDeadline` (via Frame).
- Client counts via `s.Counters.ClientsAccepted` / `s.Counters.ClientsClosed`.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_ClientLifecycle` | I-CLIENT-1 | newClient → Run → Close completes cleanly |
| `TestAX_ControlDataIsolation` | I-CLIENT-3 | Slow data subscriber doesn't block control commands |
| `TestAX_ServerShutdownCleanup` | I-CLIENT-4 | Close cleans up all clients, panes, listeners |

---

## 6. Session/Window Management

**Subsystem:** `internal/server/session.go`, `internal/server/dispatcher.go`

### Tensor Equations

```
I-SESS-1 (Session lifecycle):
  ∀session s: allocSession → registerSession ... kill_session → unregisterSession
    Sessions are named; names must be unique within the server.
    Proof: allocSession checks s.Sessions[name] under s.mu before creating.

I-SESS-2 (Window pane ordering):
  ∀session s, window w:
    addPane(s, w, p) → p is appended to w.Panes
    removePaneAt(s, w, idx) → swap-with-last O(1) removal
    replacePaneAt(s, w, idx, newPane) → replaces in-place (used by auto-restart)

I-SESS-3 (Session name validation):
  ∀session name n:
    len(n) <= 256 ∧ n contains no \x00 \n \r
    Proof: validateSessionName in dispatcher.go:314-322.

I-SESS-4 (Window focus):
  ∀window w: w.focused is the active pane index
    Panes slice includes all panes in the window (including non-focused)
```

**Oracle mapping:** `oracle/ousterhout` — Session manager is a bag of windows; each window is a list of panes. The data structure is simple and the mutation operations are few (add, remove, replace, iterate).

**Enforcement:**
- `sess.mu sync.RWMutex` guards Window and Panes access.
- `Session.Panes()` returns a flat copy of all panes under RLock.
- `eachPane` applies a callback under RLock.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_SessionAddRemove` | I-SESS-1 | Create, add panes, kill session removes all |
| `TestAX_WindowReplace` | I-SESS-2 | Auto-restart replaces pane in-place |

---

## 7. Lua Sandbox

**Subsystem:** `internal/lua/lua.go`, `internal/lua/mm_table.go`, `internal/server/lua_bridge.go`

### Tensor Equations

```
I-LUA-1 (Whitelisted libraries only):
  ∀lua script s: s can only access {base, table, string, math, coroutine}
    os, io, net, debug, channel, package libraries are explicitly NOT opened.
    Proof: lua.NewState(lua.Options{SkipOpenLibs: true}) + selective Open* calls (lua.go:111-117).

I-LUA-2 (Callback channel capacity):
  ∀runtime r: cap(r.cbCh) == CallbackChanCap (256)
    On overflow, rt.Dispatch drops and increments LuaCallbackDropped (I6).
    Proof: lua.go:195-210 — select { case r.cbCh <- ev: default: r.counters.LuaCallbackDropped.Add(1) }.

I-LUA-3 (Serialized LState access):
  ∀runtime r: exactly one goroutine touches L (the Run goroutine)
    All other access is via r.mu which serializes against Run.
    Proof: dispatchOne holds r.mu for LState operations. All external functions (LoadFile, LoadString, LookupGlobal) hold r.mu.

I-LUA-4 (Lua bridge pane subscription):
  ∀runtime r, pane p:
    BridgeLua(r) → r subscribed to all live panes
    onPaneRegistered(p) → all runtimes subscribed to new pane p
    onPaneUnregistered(id) → all runtimes' forwarders for pane id are stopped
    Proof: lua_bridge.go:52-71, 142-169.

I-LUA-5 (Callback execution timeout):
  ∀callback c: L.PCall times out if script runs indefinitely
    Proof: Close has 500ms timeout for LState close (lua.go:366-370).
    Known gap: no per-call execution timeout in dispatchOne; only Close-timeout protects shutdown.

I-LUA-6 (send_blocking waiter wakeup):
  ∀waiter w: wakeup is closed exactly once (sync.Once)
    Proof: dispatchOne signals send-blocking waiters via e.wakeOnce.Do (lua.go:244).
    AX-047 tests: 32 waiters × 1024 concurrent events.

I-LUA-7 (WaitFor pattern matching):
  ∀waitFor w, out event ev where w.paneID == 0 || w.paneID == ev.Pane:
    w.re.Find(ev.Data) != nil → w.wakeup receives string(m) (non-blocking, buffered 1)
    Proof: lua.go:250-262.
```

**Oracle mapping:** `oracle/gvisor` — Sandbox safety: whitelisted libraries instead of blacklist. Library whitelisting is the canonical sandbox technique (gVisor L7 approach applied at the language level). `oracle/saltzer-schroeder` — Economy of mechanism (RunRule is a single function), fail-safe defaults (default deny for libraries not explicitly opened). `oracle/owicki-gries` — Interference freedom: Dispatch (producer goroutines) and Run/Close (consumer goroutine) access shared cbCh. dispatchWg ensures no in-flight producer is mid-send when cbCh closes.

**Enforcement:**
- Library whitelist: base, table, string, math, coroutine.
- `cbCh` buffered to `CallbackChanCap` (256); overflow drops.
- `r.mu` guards LState; `r.muSubs` guards callback subscriptions.
- `dispatchWg` + `closed` double-check ensures safe cbCh close.
- `sync.Once` for wakeup channel close.
- Metrics counters: `LuaCallbacksRun`, `LuaCallbackErrors`, `LuaCallbackDropped`, `LuaCallbackDuration`.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_LuaLibraryWhitelist` | I-LUA-1 | os/io/net open returns nil (not available) |
| `TestAX_LuaCallbackDropped` | I-LUA-2 | Overflow cbCh drops, counter moves |
| `TestAX_LuaWakeupNoPanic` | I-LUA-6 | 32 waiters × 1024 concurrent events, no panic |
| `TestAX_LuaCloseMidDispatch` | I-LUA-3 | Close during concurrent Dispatch is safe |
| `TestAX_LuaAttacks` | I-LUA-1 | Various sandbox escape attempts blocked |

---

## 8. Protocol / Wire Format

**Subsystem:** `internal/proto/frame.go`, `internal/proto/proto.go`

### Tensor Equations

```
I-PROTO-1 (Frame size limit):
  ∀frame f: len(f) <= MaxLineBytes (4 MiB)
    Prevents unbounded memory from malicious or buggy client.
    Proof: frame.go:117-132 — readLineBytes checks len(buf) > MaxLineBytes on every byte.

I-PROTO-2 (Event validation):
  ∀event e: e.Kind in {out, exit, overflow, resize, signal, send_ack, ctrl_ack, meta, capture, ping, pong, fatal}
    Each kind has required fields validated in ValidateEvent.
    Proof: proto.go:107-168 — switch on Kind, each case checks required fields.

I-PROTO-3 (Cmd validation):
  ∀cmd c: c.Kind in {hello, new_session, kill_session, attach, subscribe, unsubscribe, send, resize, signal, new_window, split_pane, kill_pane, list_panes, ping, capture_pane}
    Each kind has required fields validated in ValidateCmd.
    Proof: proto.go:171-252 — switch on Kind, each case checks required fields.

I-PROTO-4 (Wire encoding safety):
  ∀frame f: WriteEvent/WriteCmd copies on V==0 to prevent data race on shared pointer
    Proof: frame.go:69-74, 93-98 — ev2 := *ev pattern before mutation.

I-PROTO-5 (Write mutex serialization):
  ∀frame f: concurrent WriteEvent/WriteCmd are serialized by f.mu
    Proof: frame.go:83-88 — f.mu.Lock/unlock around Write+Flush.
```

**Oracle mapping:** `oracle/ostep` — Bounded memory: MaxLineBytes cap prevents unbounded allocation. `oracle/kernighan-plaughter` — Simplicity: JSONL with one object per line; validation by exhaustive switch on Kind.

**Enforcement:**
- `MaxLineBytes = 4 MiB` caps read.
- Validation in `ValidateEvent` and `ValidateCmd`.
- Copy-on-zero-V pattern prevents data races on shared pointers.
- `f.mu sync.Mutex` for write serialization.

### Test Gates

| Gate | Equation | What it proves |
|---|---|---|
| `TestAX_ProtoFrameSizeLimit` | I-PROTO-1 | Oversized frame returns ErrFrameTooLarge |
| `TestAX_ProtoEventValidation` | I-PROTO-2 | Invalid events rejected |
| `TestAX_ProtoCmdValidation` | I-PROTO-3 | Invalid commands rejected |
| `TestAX_ProtoConcurrentWrite` | I-PROTO-5 | Concurrent writes are serialized, no corruption |

---

## 9. Quota Management

**Subsystem:** `internal/quota/quota.go`

### Tensor Equations

```
I-QUOTA-1 (Non-negative tokens):
  ∀quota q: q.Balance >= 0 after every operation
    Proof: Deduct checks balance before subtraction; refuses if insufficient.

I-QUOTA-2 (Bounded spend):
  ∀quota q, deduction d: d <= q.Balance → q.Balance -= d; d > q.Balance → Deduct returns error, Balance unchanged
    Proof: atomic compare-and-swap or mutex-guarded subtraction with precondition check.
```

**Oracle mapping:** `oracle/ostep` — Bounded resource contract. Tokens are a bounded resource; the invariant is that the balance never goes negative.

---

## 10. Screen Rendering

**Subsystem:** `internal/screen/renderer.go`

### Tensor Equations

```
I-SCREEN-1 (No rendering dependency):
  ∀screen s: mintmux does NOT render terminal output
    mintmux is a transport layer: raw bytes in, structured events out.
    Rendering is client responsibility.
    Proof: all pane output is raw PTY bytes, not parsed ESC sequences.
```

**Oracle mapping:** `oracle/ousterhout` — Information hiding: the rendering/UI interpretation of PTY output is a secret known only to clients. mintmux's job stops at multiplexing.

---

## Severity Index

| Area | P0 Gates | P1 Gates | P2 Gates |
|---|---|---|---|
| PTY Lifecycle | I-PTY-1, I-PTY-3 | I-PTY-2 | — |
| Idempotent Close | I-CLOSE-1, I-CLOSE-2, I-CLOSE-3, I-CLOSE-4 | I-CLOSE-5 | — |
| Pane Management | I-PANE-1, I-PANE-3 | I-PANE-2, I-PANE-4 | — |
| Ring Buffer | I-RING-1, I-RING-2, I-RING-3, I-RING-5 | I-RING-4 | — |
| Client Multiplexer | I-CLIENT-1, I-CLIENT-2, I-CLIENT-4 | I-CLIENT-3 | I-CLIENT-5 |
| Session/Window | I-SESS-1 | I-SESS-2, I-SESS-4 | I-SESS-3 |
| Lua Sandbox | I-LUA-1, I-LUA-3, I-LUA-6 | I-LUA-2, I-LUA-4, I-LUA-7 | I-LUA-5 |
| Protocol | I-PROTO-1, I-PROTO-4, I-PROTO-5 | I-PROTO-2, I-PROTO-3 | — |
| Quota | I-QUOTA-1 | I-QUOTA-2 | — |
| Screen | — | — | I-SCREEN-1 |
