// Command mm-ctl issues one-shot control commands to a running mintmux
// server. It dials the unix socket, sends a single Cmd, prints the resulting
// ctrl_ack or meta, and exits.
//
// Subcommands:
//
//	mintmux ctl new-session <name> [--cmd "shell"] [--dir <cwd>]
//	mintmux ctl kill-session <name>
//	mintmux ctl kill-pane <pane-id>
//	mintmux ctl list-panes [--session <name>]
//	mintmux ctl send <pane-id> <text>
//	mintmux ctl resize <pane-id> --cols N --rows N
//	mintmux ctl signal <pane-id> --sig N
//	mintmux ctl ping
//
// Exit codes: 0 = OK, 1 = protocol/server error, 2 = usage error.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"mintmux/internal/proto"
	"mintmux/internal/screen"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	switch sub {
	case "new-session":
		runNewSession(args)
	case "kill-session":
		runKillSession(args)
	case "kill-pane":
		runKillPane(args)
	case "list-panes":
		runListPanes(args)
	case "send":
		runSend(args)
	case "capture":
		runCapture(args)
	case "resize":
		runResize(args)
	case "signal":
		runSignal(args)
	case "ping":
		runPing(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand:", sub)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: mintmux ctl <subcommand> [args]")
	fmt.Fprintln(os.Stderr, "subcommands: new-session, kill-session, kill-pane, list-panes, send, capture, resize, signal, ping")
}

// runOne is the shared dial/send/recv/print loop.
func runOne(sock string, c *proto.Cmd, readEvents int, captureBuf *[]byte) {
	conn, err := dialUnix(sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	defer conn.Close()
	fr := proto.NewFrame(conn)

	// Always start with hello so the server assigns us a client id.
	if err := fr.WriteCmd(&proto.Cmd{Kind: "hello"}); err != nil {
		fmt.Fprintln(os.Stderr, "hello:", err)
		os.Exit(1)
	}
	hello, err := fr.ReadEvent()
	if err != nil {
		fmt.Fprintln(os.Stderr, "hello ack:", err)
		os.Exit(1)
	}
	if hello.Result != "" && hello.Result != proto.ResultOK {
		fmt.Fprintln(os.Stderr, "hello rejected:", hello.Result)
		os.Exit(1)
	}

	if err := fr.WriteCmd(c); err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(1)
	}
	for i := 0; i < readEvents; i++ {
		ev, err := fr.ReadEvent()
		if err != nil {
			fmt.Fprintln(os.Stderr, "recv:", err)
			os.Exit(1)
		}
		if ev.Kind == "ctrl_ack" {
			if ev.Result != "" && ev.Result != proto.ResultOK {
				fmt.Fprintln(os.Stderr, "error:", ev.Result)
				os.Exit(1)
			}
			fmt.Println(ev.Result)
			return
		}
		// capture_pane: server sends a "capture" event then ctrl_ack.
		// Dump the bytes to stdout so callers can pipe them.
		if ev.Kind == "capture" {
			os.Stdout.Write(ev.Data)
			continue
		}
		// Non-ack event: print compactly. list-panes uses this to dump panes.
		fmt.Printf("%s %v\n", ev.Kind, ev.Meta)
	}
}

func runNewSession(args []string) {
	fs := flag.NewFlagSet("new-session", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	cmd := fs.String("cmd", "", "shell command to run in the initial pane")
	dir := fs.String("dir", "", "working directory for the spawned pane")
	restart := fs.Bool("restart", false, "auto-restart pane when process exits")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: new-session <name> [--cmd \"shell\"] [--dir <cwd>] [--restart]")
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "new_session", Session: rest[0], Cmd: *cmd, Dir: *dir, Restart: *restart}, 1, nil)
}

func runKillSession(args []string) {
	fs := flag.NewFlagSet("kill-session", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: kill-session <name>")
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "kill_session", Session: rest[0]}, 1, nil)
}

func runListPanes(args []string) {
	fs := flag.NewFlagSet("list-panes", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	session := fs.String("session", "", "filter by session name")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	// list-panes may return a meta payload + a trailing ctrl_ack.
	runOne(*sock, &proto.Cmd{Kind: "list_panes", Session: *session}, 32, nil)
}

func runCapture(args []string) {
	fs := flag.NewFlagSet("capture", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	maxBytes := fs.Uint64("bytes", 0, "max bytes (0 = all)")
	screenFlag := fs.Bool("screen", false, "render through VT parser to recover visible text")
	cols := fs.Int("cols", 80, "terminal columns for screen render (with --screen)")
	rows := fs.Int("rows", 24, "terminal rows for screen render (with --screen)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: capture <pane-id> [--bytes N] [--screen] [--cols N] [--rows N]")
		os.Exit(2)
	}
	if *screenFlag {
		var captured []byte
		runOne(*sock, &proto.Cmd{Kind: "capture_pane", Pane: parsePane(rest[0]), Bytes: *maxBytes}, 2, &captured)
		text := screen.Render(captured, *cols, *rows)
		fmt.Print(text)
	} else {
		runOne(*sock, &proto.Cmd{Kind: "capture_pane", Pane: parsePane(rest[0]), Bytes: *maxBytes}, 2, nil)
	}
}

func runResize(args []string) {
	fs := flag.NewFlagSet("resize", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	cols := fs.Uint("cols", 0, "new column count")
	rows := fs.Uint("rows", 0, "new row count")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 || *cols == 0 || *rows == 0 {
		fmt.Fprintln(os.Stderr, "usage: resize <pane-id> --cols N --rows N")
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "resize", Pane: parsePane(rest[0]), Cols: uint16(*cols), Rows: uint16(*rows)}, 1, nil)
}

func runSignal(args []string) {
	fs := flag.NewFlagSet("signal", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	sig := fs.Int("sig", 0, "signal number (1=HUP, 2=INT, 9=KILL, 15=TERM)")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 || *sig == 0 {
		fmt.Fprintln(os.Stderr, "usage: signal <pane-id> --sig N")
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "signal", Pane: parsePane(rest[0]), Sig: *sig}, 1, nil)
}

func runKillPane(args []string) {
	fs := flag.NewFlagSet("kill-pane", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintln(os.Stderr, "usage: kill-pane <pane-id>")
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "kill_pane", Pane: parsePane(rest[0])}, 1, nil)
}

func runSend(args []string) {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	noNewline := fs.Bool("no-newline", false, "omit trailing newline")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	rest := fs.Args()
	if len(rest) < 2 {
		fmt.Fprintln(os.Stderr, "usage: send <pane-id> <text>")
		os.Exit(2)
	}
	text := strings.Join(rest[1:], " ")
	if !*noNewline {
		text += "\n"
	}
	runOne(*sock, &proto.Cmd{Kind: "send", Pane: parsePane(rest[0]), Data: []byte(text)}, 1, nil)
}

func runPing(args []string) {
	fs := flag.NewFlagSet("ping", flag.ContinueOnError)
	sock := fs.String("sock", defaultSock(), "unix socket path")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	runOne(*sock, &proto.Cmd{Kind: "ping"}, 1, nil)
}

func defaultSock() string {
	return proto.DefaultSock()
}

// dialUnix opens a unix-domain socket connection.
func dialUnix(path string) (interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}, error) {
	return net.Dial("unix", path)
}

// parsePane accepts both decimal "3" and hex "0x3".
func parsePane(s string) uint64 {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, _ := strconv.ParseUint(s[2:], 16, 64)
		return v
	}
	v, _ := strconv.ParseUint(s, 10, 64)
	return v
}
