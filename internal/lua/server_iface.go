// server_iface.go declares the LuaServer interface and the PaneInfo value
// type. The server package implements this interface; the lua package depends
// only on the interface, so it builds standalone (cmd/mintmux may wire them
// together later). Keeping the boundary clean lets us iterate on each side
// without recompiling the other.
package lua

// PaneInfo is a minimal description of a pane returned to Lua by list_panes.
type PaneInfo struct {
	ID      uint64
	Session string
	Command string
}

// LuaServer is the surface the Lua runtime needs from the host server.
// Implementations are responsible for serialization and error mapping.
type LuaServer interface {
	// SendPane enqueues raw bytes on the pane's in_chan. From is the calling
	// client id; 0 is acceptable when the call originates from a Lua script.
	SendPane(paneID uint64, from uint64, data []byte) error
	// ResizePane sets the pane's PTY window size.
	ResizePane(paneID uint64, cols, rows uint16) error
	// SignalPane forwards a signal to the pane's process group.
	SignalPane(paneID uint64, sig int) error
	// ListPanes enumerates all live panes.
	ListPanes() []PaneInfo
	// NewSession creates a session running `cmd`. Returns the assigned
	// session name (which may differ from the requested name on collision).
	NewSession(name, cmd string) (string, error)
	// KillSession tears down a session and all of its panes.
	KillSession(name string) error
	// CapturePane returns the pane's recent scrollback bytes. maxBytes <= 0
	// returns the entire scrollback; otherwise the last maxBytes bytes.
	CapturePane(paneID uint64, maxBytes int) ([]byte, error)
	// CaptureScreen renders raw scrollback bytes through the VT parser,
	// returning the visible character grid as clean text (ANSI stripped).
	CaptureScreen(paneID uint64, cols, rows int) (string, error)
}
