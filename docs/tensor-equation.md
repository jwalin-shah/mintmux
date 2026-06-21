# mintmux — Tensor Equation (Step 1)

The core invariant expressed as a Domingos TensorLog equation.

## Sets

- `P`: panes. Each pane `p ∈ P` has a child PTY master file descriptor `fd_p` and a child PID `pid_p`.
- `S`: sessions. Each session `s ∈ S` is a named bag of panes: `panes(s) ⊆ P`.
- `C`: clients. Each client `c ∈ C` connects over a Unix socket and holds a per-pane subscription set `subs(c) ⊆ P`.
- `N`: natural numbers (event/logical time).

## Output stream

`out : P × N → Byte* ∪ {exit(p, code)}` is a total function per pane: the PTY reader goroutine for `p` produces either a finite byte sequence `b ∈ Byte*` or a terminal `exit(p, code)` event, strictly increasing in `N` per pane. No byte from `out(p, n)` is observable to any client before logical time `n`.

Causality: for any fixed `p`, the sequence `out(p, 0), out(p, 1), …` is observed in order by every subscriber.

## Client view

`view : C × P × N → Byte*` defined as:

```
view(c, p, t) = out(p, t)                          if t ≥ join(c, p)
                = ε                                otherwise
```

where `join(c, p)` is the logical time at which client `c` subscribed to pane `p`. Clients never observe bytes from a pane they have not subscribed to. Clients may join/leave at any logical time.

## Input stream

`sends : C × P × N → Byte*` — send operations. Each send is delivered through a per-pane channel `in_p`, which is a serialized FIFO. The server guarantees:

1. For any two sends `(c1, p, b1)` and `(c2, p, b2)` (same pane, possibly different clients), the order they appear on `fd_p` is the order they were popped from `in_p`.
2. Every send emits a `send-ack(c, p, seq)` event broadcast to all subscribed clients, so all observers agree on the interleaving.
3. Cross-pane ordering is NOT guaranteed: send to pane 1 then pane 2 may arrive at the child in either order. Cross-pane causal ordering is the client's responsibility (wait for ack before next send). Lua provides `mm.send_blocking(p, b)` for this.

## Interaction model (any client → any pane it can address)

- **Subscribe**: client `c` may add `p` to `subs(c)` at any logical time; from that point `view(c, p, ·)` becomes non-empty.
- **Send**: any subscribed client may push `b ∈ Byte*` into `in_p`. Bytes are written to `fd_p` in FIFO order across all senders. If `in_p` is full, send returns `EBUSY`; client decides retry vs drop. `in_p` has bounded capacity (e.g. 64 messages) so a stuck child cannot OOM the server.
- **Resize**: client sends `resize(p, cols, rows)`; server calls `TIOCSWINSZ` on `fd_p`; child sees SIGWINCH; all observers of `p` receive a `resize(p, cols, rows)` event in their view (so downstream consumers can update geometry assumptions even though mintmux itself doesn't render).
- **Signal**: client sends `signal(p, sig)` for `sig ∈ {SIGHUP, SIGINT, SIGTERM, SIGKILL, SIGSTOP, SIGCONT}`; server forwards to `pid_p`'s process group.
- **Backpressure isolation**: data-plane `out_p` and control-plane channels are independent. A slow data subscriber does not block send, resize, or signal; a slow controller does not block data flow (I6).

## Composability (Einstein summation form)

Treating panes, sessions, and clients as index dimensions:

```
events(s, c) = Σ_{p ∈ panes(s)} Σ_{t ≥ join(c, p)} out(p, t)    [for subscribed c]
send_log(s)  = Σ_{c ∈ clients(s)} Σ_{p ∈ subs(c)} sends(c, p, ·) [serialized per p]
```

The contraction `Σ_{p}` is the multiplex. The cross-product terms over `(c, p)` produce the per-client view; the per-pane terms in `send_log` produce the serialized input ordering. Both must commute: the view any client sees of the send-ack stream must be identical to what every other subscribed client sees.

## Invariants (provable from the above)

- **I1 (No leakage)**: `view(c, p, ·) = ε` if `p ∉ subs(c)`. No client can observe another's pane bytes.
- **I2 (Per-pane FIFO)**: For any client `c` with `p ∈ subs(c)`, the bytes `view(c, p, t)` for `t = join(c, p), join(c, p)+1, …` appear in the same order as `out(p, ·)`.
- **I3 (Send serialization)**: For any pane `p`, the bytes written to `fd_p` are a permutation of `sends(·, p, ·)` such that two sends are ordered the same way they were dequeued from `in_p`, and every other client sees the same ordering via `send-ack`.
- **I4 (Bounded memory)**: For each pane `p`, the per-subscriber ring buffer of recent bytes is bounded by a configurable `RING_BYTES`; overflow drops the oldest bytes and emits `overflow(p, dropped_bytes)` to subscribers.
- **I5 (Clean shutdown)**: When a pane's child exits, `out(p, ·)` terminates with `exit(p, code)`; the reader goroutine closes `in_p` with `sync.Once` (AX-005); no further sends are accepted; all subscribers receive the exit event.
- **I6 (Control plane isolation)**: Control-plane messages (new-window, split-pane, kill-pane, resize, subscribe) and data-plane bytes are on separate channels. A slow data consumer cannot block control commands from any client, including itself.

## What mintmux is NOT (scope)

No alt-screen, no cursor addressing, no rendering, no status line, no copy mode, no mouse, no keystroke → bytes translation, no terminfo parsing. Clients send raw bytes; clients receive raw bytes plus structured metadata (pane-id, session-id, monotonic seq, kind).
