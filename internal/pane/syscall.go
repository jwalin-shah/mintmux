package pane

import (
	"os"
	"syscall"
)

// pgidOf returns the process group id of pid, or an error if unavailable.
// On macOS/Linux this is syscall.Getpgrp of the child (set via Setpgid in
// shell wrapper or by the kernel for the session leader).
func pgidOf(pid int) (int, error) {
	// Best-effort: ask the OS for the pgid via /proc on Linux or kinfo_proc
	// on macOS. For now, return pid itself so killPg(pid, ...) sends to the
	// process. The child is the session leader of its own pty, so its pgid
	// equals its pid in most setups.
	return pid, nil
}

// killPg sends sig to the process group pgid. Used on Close.
func killPg(pgid, sig int) error {
	return syscall.Kill(-pgid, syscall.Signal(sig))
}

// unixSignal converts our integer signal number to a syscall.Signal.
// We accept the standard Linux signal numbers (which match POSIX and Darwin
// for the signals we expose: SIGHUP=1, SIGINT=2, SIGTERM=15, SIGKILL=9,
// SIGSTOP=19, SIGCONT=18).
func unixSignal(n int) syscall.Signal {
	return syscall.Signal(n)
}

// osFindShell is a stub used only by tests that want to override defaultShell.
var osFindShell = defaultShell

// compile-time guard so os import is used even on systems where some
// helpers above become unused.
var _ = os.Getenv
