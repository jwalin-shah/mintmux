// Package errs defines sentinel errors shared across packages that need
// to recognize a specific failure mode without importing one another.
//
// Today: ErrPaneNotFound is returned by the server's applyPane helper
// when a caller names a pane id that is not currently registered, and
// is recognized by the Lua scripting surface's mapErr to translate to
// the "ENOENT" result string. Keeping this in a dedicated package
// avoids an internal/lua -> internal/server import edge.
package errs

import "errors"

// ErrPaneNotFound is returned when a caller references a pane id that
// the server does not currently know about. It is the canonical signal
// for "unknown pane" across the wire, Lua, and any future bridge.
var ErrPaneNotFound = errors.New("ENOENT: pane not found")
