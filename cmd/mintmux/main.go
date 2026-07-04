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
	"mintmux/internal/proto"
	"mintmux/internal/server"
)

func main() {
	var (
		sock    = flag.String("sock", defaultSock(), "unix socket path to listen on")
		logPath = flag.String("log", "", "log file (default: stderr)")
		script  = flag.String("script", "", "Lua script to run at startup (optional)")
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

	luaRT := lua.New(srv, counters)
	srv.BridgeLua(luaRT)
	go luaRT.Run(ctx)
	defer luaRT.Close()

	if *script != "" {
		if err := luaRT.LoadFile(*script); err != nil {
			fmt.Fprintln(os.Stderr, "script:", err)
			os.Exit(1)
		}
	}

	if err := srv.Listen(ctx); err != nil {
		logger.Fatalf("listen: %v", err)
	}

	// Belt-and-suspenders: periodically verify the socket file exists.
	// If macOS /tmp cleanup deletes it, we exit and launchd restarts us.
	srv.StartHealthCheck(ctx)

	if err := srv.Serve(ctx); err != nil && err != context.Canceled {
		logger.Printf("serve: %v", err)
	}
	srv.Close()
}

func defaultSock() string {
	return proto.DefaultSock()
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
