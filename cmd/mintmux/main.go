// Command mintmux is the mintmux server. It listens on a Unix socket,
// dispatches commands to panes, fans out PTY events to subscribed clients,
// and exits cleanly on SIGINT/SIGTERM.
//
// SIG: server.New(sockPath, counters) returns *server.Server with
// Listen(ctx)/Serve(ctx)/Close().
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"mintmux/internal/lua"
	"mintmux/internal/metrics"
	"mintmux/internal/server"
)

func main() {
	var (
		sock    = flag.String("sock", defaultSock(), "unix socket path to listen on")
		logPath = flag.String("log", "", "log file (default: stderr)")
	)
	flag.Parse()

	logger, closer, err := openLogger(*logPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open log:", err)
		os.Exit(1)
	}
	defer closer()

	counters := metrics.New()
	srv := server.New(*sock, counters)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Lua scripting surface. The runtime is alive but idle (no script
	// is loaded by default); agents can wire scripts in via a future
	// -script flag. BridgeLua wires pane events into the runtime's
	// on_event channel; luaRT.Run drains it on its own goroutine.
	luaRT := lua.New(srv, counters)
	srv.BridgeLua(luaRT)
	go luaRT.Run(ctx)
	defer luaRT.Close()

	if err := srv.Listen(ctx); err != nil {
		logger.Fatalf("listen: %v", err)
	}

	if err := srv.Serve(ctx); err != nil && err != context.Canceled {
		logger.Printf("serve: %v", err)
	}
	srv.Close()
}

func defaultSock() string {
	if d := os.Getenv("TMPDIR"); d != "" {
		return d + "mintmux.sock"
	}
	return "/tmp/mintmux.sock"
}

func openLogger(path string) (*log.Logger, func(), error) {
	if path == "" {
		return log.New(os.Stderr, "", log.LstdFlags), func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return log.New(f, "", log.LstdFlags), func() { f.Close() }, nil
}
