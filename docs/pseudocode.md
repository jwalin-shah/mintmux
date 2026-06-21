# mintmux — Pseudocode (Step 2)

Language-agnostic. ~25 lines per component. Each block annotates which Step-1 invariant it satisfies.

## Data structures

```
PANE  { id, pid, fd_master, in_chan (cap 64), out_seq (atomic uint64),
        subs (map[client_id]struct{}), ring (RING_BYTES per sub),
        lua_handles (ref'd by Lua runtime), dead (atomic bool) }
WINDOW { id, panes []*PANE, focused *PANE }
SESSION { id, name, windows []*WINDOW, clients (map[client_id]*CLIENT) }
CLIENT  { id, conn (net.Conn over Unix sock), subs (map[pane_id]struct{}),
          out_buf (chan Event, cap 1024), ctrl (chan Cmd, cap 64) }
SERVER  { sessions map[session_name]*SESSION, sock_path string,
          lua *lua.LState, next_pane_id, next_session_id (atomic) }
EVENT   { kind: out|exit|overflow|resize|signal|send_ack|ctrl_ack,
          session, pane?, client?, seq, data?, sig?, cols?, rows?, code? }
CMD     { kind: new_session|kill_session|new_window|split_pane|
                kill_pane|send|resize|signal|subscribe|unsubscribe|attach,
          ...args }
```

## Per-pane reader goroutine (the heart)

```
for each PANE p:
    go func() {
        defer close(p.in_chan)                       // AX-005 (sync.Once)
        buf := make([]byte, 32KiB)
        for {
            n, err := syscall.Read(p.fd_master, buf)
            if n > 0:
                seq := atomic.AddUint64(&p.out_seq, 1)
                ev := EVENT{kind: out, pane: p.id, seq: seq, data: buf[:n]}
                ring_write_to_all_subs(p, ev)         // I2, I4
                emit_overflow_if_any(p)               // I4
            if err != nil (EOF or child exited):
                ev := EVENT{kind: exit, pane: p.id, code: wait_status(p.pid)}
                ring_write_to_all_subs(p, ev)
                atomic.Store(&p.dead, true)
                return
        }
    }()
```

Satisfies: I2 (per-pane FIFO via atomic seq), I4 (bounded ring), I5 (clean exit + sync.Once close).

## Per-pane writer goroutine

```
for each PANE p:
    go func() {
        for msg := range p.in_chan {                 // exits when reader closes
            if msg.kind == send:
                n, _ := syscall.Write(p.fd_master, msg.data)
                atomic.AddUint64(&p.bytes_written, uint64(n))   // AX-009/AX-010
                ev := EVENT{kind: send_ack, pane: p.id,
                            client: msg.client, seq: msg.seq}
                ring_write_to_all_subs(p, ev)         // I3 — all observers see same ack
            else if msg.kind == resize:
                ioctl(p.fd_master, TIOCSWINSZ, msg.cols, msg.rows)
                ev := EVENT{kind: resize, pane: p.id, cols, rows}
                ring_write_to_all_subs(p, ev)
            else if msg.kind == signal:
                kill(-p.pid, msg.sig)                 // negative PID = process group
                ev := EVENT{kind: signal, pane: p.id, sig: msg.sig}
                ring_write_to_all_subs(p, ev)
        }
    }()
```

Satisfies: I3 (FIFO + visible acks), counter wiring (AX-009/AX-010).

## Per-client goroutine

```
for each CLIENT c:
    go func() {
        defer close(c.conn)
        for {
            select {
            case ev := <-c.out_buf:
                json.NewEncoder(c.conn).Encode(ev)   // I1 — only subscribed panes
                if err != nil: return
            case cmd := <-c.ctrl:
                dispatch(c, cmd)                     // server-side handler
                json.NewEncoder(c.conn).Encode(CMD_ACK{cmd, result})
            }
        }
    }()
```

Satisfies: I1 (only subscribed panes routed into `out_buf`), I6 (separate channels).

## Server main loop

```
for each accepted conn on sock_path:
    c := new_client(conn)
    go read_cmds_from_client(c, server.ctrl_in)     // decodes CMD, enqueues to c.ctrl
    go write_events_to_client(c)                    // above
```

## Lua integration

```
lua = lua.NewState()
lua.SetGlobal("mm", luaMM)        // exposes: send, resize, signal, list_panes,
                                  //            new_session, kill_session, attach,
                                  //            on_event(callback)
```

`mm.on_event(fn)` registers a Lua callback invoked from the server event loop with each `EVENT`. Lua scripts run in their own goroutine with a buffered channel so a slow script can't block dispatch (I6).

## Invariant-to-block map

| Block                          | Invariants satisfied         |
|--------------------------------|------------------------------|
| Per-pane reader                | I2, I4, I5, AX-005           |
| Per-pane writer                | I3, I6, AX-009/AX-010        |
| Per-client writer              | I1, I6                       |
| Per-client reader              | (none — pure I/O)            |
| Lua callback dispatch          | I6 (isolated goroutine)      |

## Open questions to resolve before Step 4

1. Should `in_chan` be one shared channel per pane (current design, gives FIFO across senders) or one channel per client (gives per-client flow control at the cost of losing cross-client ordering for the same pane)? Current draft picks **shared** — sends from any client to a pane are serialized, matching tmux semantics.
2. `RING_BYTES` default — 64 KiB per subscriber per pane? 1 MiB? Will pick 64 KiB and make it a server flag.
3. Should Lua callbacks be able to `mm.send()` synchronously, or only enqueue async? Async (matches the rest of the API), with `mm.send_sync()` returning a chan for the ack if a script needs the result.
