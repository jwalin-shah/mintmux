// Package server implements the mintmux server: a goroutine-based
// multiplexer over a Unix domain socket. Clients connect, subscribe to
// panes, send bytes, and receive pane output as events.
//
// Invariants satisfied (from docs/tensor-equation.md):
//
//	I1: a client's outBuf only ever receives events from panes in c.subs.
//	I6: control-plane (ctrlIn) and data-plane (outBuf) are separate channels;
//	    a slow data consumer cannot stall dispatch.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mintmux/internal/metrics"
	"mintmux/internal/pane"
)

// Server is the mintmux multiplexer. Owns sessions, panes, and clients.
type Server struct {
	Sock string

	Sessions map[string]*Session
	panes    map[uint64]*pane.Pane
	clients  map[uint64]*Client

	Counters *metrics.Counters

	nextPane    atomic.Uint64
	nextClient  atomic.Uint64
	nextSession atomic.Uint64

	listener net.Listener

	closed    atomic.Bool
	closeOnce sync.Once

	mu        sync.RWMutex // protects Sessions, panes, clients
	clientsWg sync.WaitGroup

	luaB *luaBridge // Lua bridge; nil until BridgeLua is called
}

// New constructs a Server. Call Listen before Serve.
func New(sockPath string, c *metrics.Counters) *Server {
	if c == nil {
		c = metrics.New()
	}
	return &Server{
		Sock:     sockPath,
		Sessions: map[string]*Session{},
		panes:    map[uint64]*pane.Pane{},
		clients:  map[uint64]*Client{},
		Counters: c,
		luaB:     newLuaBridge(),
	}
}

// Listen binds the Unix socket. Permissions are 0600 so only the owning
// user can connect (mandatory for credential-bearing multiplexers).
func (s *Server) Listen(ctx context.Context) error {
	if s.listener != nil {
		return errors.New("server: already listening")
	}

	_ = os.Remove(s.Sock)
	oldUmask := syscall.Umask(0077)
	defer syscall.Umask(oldUmask)

	ln, err := net.Listen("unix", s.Sock)
	if err != nil {
		return fmt.Errorf("listen unix %q: %w", s.Sock, err)
	}
	s.listener = ln
	return nil
}

// Serve accepts connections until ctx is canceled or the listener is
// closed. Each accepted connection is handled in its own goroutine.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.RLock()
	ln := s.listener
	s.mu.RUnlock()
	if ln == nil {
		return errors.New("server: not listening")
	}

	// Close the listener when ctx is done. Serve's accept loop will then
	// unblock with an error and we return cleanly.
	go func() {
		<-ctx.Done()
		s.closeListener()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.closed.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return fmt.Errorf("accept: %w", err)
		}
		s.clientsWg.Add(1)
		go func() {
			defer s.clientsWg.Done()
			s.handleConn(conn)
		}()
	}
}

// StartHealthCheck periodically verifies that the Unix socket file still
// exists on disk. On macOS, periodic /tmp cleanup can delete socket files
// even while the listener holds the inode, breaking new client connections.
// If the socket file is missing, we exit so launchd's KeepAlive restarts us.
// This is a belt-and-suspenders measure now that the default socket lives
// under ~/.cache/mintmux, which macOS does not touch.
func (s *Server) StartHealthCheck(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := os.Stat(s.Sock); os.IsNotExist(err) {
					fmt.Fprintf(os.Stderr, "mintmux: socket %q disappeared; exiting so launchd restarts us\n", s.Sock)
					os.Exit(1)
				}
			}
		}
	}()
}

// Close terminates the server. Safe to call multiple times — sync.Once
// (AX-005). Closes the listener, all clients, and all panes in order.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.closeListener()

		// Snapshot clients under lock, then close them without holding it.
		s.mu.RLock()
		clients := make([]*Client, 0, len(s.clients))
		for _, c := range s.clients {
			clients = append(clients, c)
		}
		s.mu.RUnlock()
		for _, c := range clients {
			c.Close()
		}

		// Wait for handleConn goroutines to drain.
		s.clientsWg.Wait()

		// Snapshot panes under lock, then close without holding it.
		s.mu.RLock()
		panes := make([]*pane.Pane, 0, len(s.panes))
		for _, p := range s.panes {
			panes = append(panes, p)
		}
		s.mu.RUnlock()
		for _, p := range panes {
			p.Close()
		}
	})
}

// Shutdown is a context-aware wrapper around Close. Returns nil if ctx is
// cancelled or closes gracefully before the deadline; Close itself is
// sync.Once so callers can mix Shutdown + Close freely.
func (s *Server) Shutdown(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) closeListener() {
	s.mu.Lock()
	ln := s.listener
	s.listener = nil
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

func (s *Server) handleConn(conn net.Conn) {
	if err := verifyConnUID(conn); err != nil {
		fmt.Fprintf(os.Stderr, "Unauthorized connection attempt rejected: %v\n", err)
		_ = conn.Close()
		return
	}
	c := newClient(s, conn)
	s.registerClient(c)
	defer s.unregisterClient(c)
	c.Run()
}

// registerClient / unregisterClient manage s.clients under s.mu.

func (s *Server) registerClient(c *Client) {
	s.mu.Lock()
	s.clients[c.ID] = c
	s.mu.Unlock()
}

func (s *Server) unregisterClient(c *Client) {
	s.mu.Lock()
	delete(s.clients, c.ID)
	s.mu.Unlock()
}

// registerSession / unregisterSession manage s.Sessions under s.mu.

func (s *Server) registerSession(sess *Session) {
	s.mu.Lock()
	s.Sessions[sess.Name] = sess
	s.mu.Unlock()
}

func (s *Server) unregisterSession(name string) {
	s.mu.Lock()
	delete(s.Sessions, name)
	s.mu.Unlock()
}

// registerPane / unregisterPane manage s.panes under s.mu. They also
// notify the Lua bridge so any registered runtimes see new panes.

func (s *Server) registerPane(p *pane.Pane) {
	p.OnExit = func(pp *pane.Pane) { s.handlePaneExit(pp) }
	s.mu.Lock()
	s.panes[p.ID] = p
	s.mu.Unlock()
	if s.luaB != nil {
		s.onPaneRegistered(p)
	}
}

// handlePaneExit is called when a pane's process exits naturally (not via
// kill_pane/kill_session). It stops subscriber forwarders and removes the
// pane from the session window so list_panes no longer shows it. The pane
// intentionally stays in s.panes so capture_pane can still read scrollback
// from a completed pane; explicit kill_pane/kill_session removes it.
// A goroutine drives Close() to avoid deadlock (this callback runs on the
// pane's own reader goroutine which Close() would otherwise wait for).
//
// If the pane was created with Restart==true, instead of removing it we
// re-spawn a new pane with the same Config (but a new ID) and replace the
// old pane in the session window. This keeps the session alive for
// long-running orchestrators that expect a persistent PTY.
//
// Important: for Restart panes we do NOT call stopForwardersForPane before
// respawning. The forwarder goroutine naturally exits when it delivers the
// "exit" event (forwardEvents returns on ev.Kind=="exit"). Closing the
// done channel early races with event delivery and can prevent the client
// from ever seeing the exit event — without that transition signal the
// test times out waiting.
func (s *Server) handlePaneExit(p *pane.Pane) {
	cfg := p.RestartCfg()
	// p.IsExplicitKill() guards against kill_pane/kill_session racing the
	// reader goroutine: if the pane was explicitly killed, do not restart
	// even when Restart==true.  The kill handler calls MarkExplicitKill()
	// before Close(), so the reader goroutine sees it when OnExit fires.
	// Suppress restart during server shutdown to prevent orphaned panes:
	// Server.Close snapshots s.panes before calling p.Close on each; if
	// respawnPane adds a new pane after the snapshot it would never be
	// cleaned up. s.closed is set before Close iterates panes, so a
	// Load here is safe without a lock.
	if cfg.Restart && !p.IsExplicitKill() && !s.closed.Load() {
		s.respawnPane(p, cfg)
		return
	}

	s.stopForwardersForPane(p.ID)
	if sess, w, idx, found := s.findPaneLocation(p.ID); found {
		sess.removePaneAt(w, idx)
	}
	go p.Close()
}

// respawnPane creates a replacement pane with the same Config as the
// exited pane and swaps it into the session window. The old pane is
// closed asynchronously.
func (s *Server) respawnPane(old *pane.Pane, cfg pane.Config) {
	cfg.ID = s.nextPane.Add(1)
	newPane, err := pane.Spawn(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mintmux: restart pane %d (session %q) failed: %v\n", old.ID, cfg.Session, err)
		// Fall back to normal cleanup — stop forwarders, remove from
		// window, and close. Matches the non-restart branch of
		// handlePaneExit.
		s.stopForwardersForPane(old.ID)
		if sess, w, idx, found := s.findPaneLocation(old.ID); found {
			sess.removePaneAt(w, idx)
		}
		go old.Close()
		return
	}

	// Replace old pane with new pane in the session window.
	if sess, w, idx, found := s.findPaneLocation(old.ID); found {
		sess.replacePaneAt(w, idx, newPane)
	}
	s.registerPane(newPane)

	// Re-subscribe clients that were watching the old pane to the new
	// pane so they seamlessly continue receiving output. Without this,
	// each client's forwarder goroutine exits on the "exit" event from
	// the old pane and never sees the replacement.
	s.resubscribePaneClients(old.ID, newPane)

	go old.Close()
}

// resubscribePaneClients subscribes every client that was watching oldPaneID
// to newPane, then cleans up the old subscription. Used by respawnPane to make
// restart transparent to connected clients — without this, clients would
// receive an exit event from the old pane and never see output from the
// replacement.
func (s *Server) resubscribePaneClients(oldPaneID uint64, newPane *pane.Pane) {
	s.mu.RLock()
	clients := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.RUnlock()

	for _, c := range clients {
		c.subsMu.Lock()
		_, ok := c.subs[oldPaneID]
		c.subsMu.Unlock()
		if !ok {
			continue
		}
		// Clean up the old subscription: stopForwardersForPane already
		// closed the per-forwarder done channel; unsubscribePane drains
		// any remaining buffered events and removes the sub from the
		// old pane's subscriber list.
		c.unsubscribePane(oldPaneID)
		// Start a fresh forwarder for the replacement pane.
		c.subscribePane(newPane)
	}
}

func (s *Server) unregisterPane(id uint64) {
	s.mu.Lock()
	delete(s.panes, id)
	s.mu.Unlock()
	if s.luaB != nil {
		s.onPaneUnregistered(id)
	}
}

// paneByID looks up a pane. Returns (pane, true) on hit.
func (s *Server) paneByID(id uint64) (*pane.Pane, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.panes[id]
	return p, ok
}

// sessionByName looks up a session. Returns (session, true) on hit.
func (s *Server) sessionByName(name string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.Sessions[name]
	return sess, ok
}

// findPaneLocation locates a pane across all sessions/windows and returns
// (session, window, index, found). The returned pointers reference live
// structures; callers must re-verify before mutating, since sess.mu is not
// held across the call.
func (s *Server) findPaneLocation(paneID uint64) (*Session, *Window, int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sess := range s.Sessions {
		for _, w := range sess.Windows {
			for i, p := range w.Panes {
				if p.ID == paneID {
					return sess, w, i, true
				}
			}
		}
	}
	return nil, nil, 0, false
}

// stopForwardersForPane closes the per-forwarder done channel of every
// client currently subscribed to paneID. Safe to call multiple times.
func (s *Server) stopForwardersForPane(paneID uint64) {
	s.mu.RLock()
	clients := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.RUnlock()
	for _, c := range clients {
		c.stopForwarder(paneID)
	}
}
