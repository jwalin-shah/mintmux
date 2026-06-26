// Command mm-attach is the interactive mintmux client. It connects to a
// running server over a Unix socket, attaches to a session, subscribes to
// its panes, and forwards:
//   - PTY output to stdout
//   - stdin lines (one per newline) to the pane as send commands
//
// Wire-format note: proto.Event.Data is []byte which JSON encodes as base64.
// For "out" events we decode the base64 and write raw bytes. Use --detach
// to leave the session alive after EOF.
//
// SIG: server accepts hello/attach/subscribe/send/unsubscribe/kill_session.
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"mintmux/internal/proto"
)

func main() {
	var (
		sock    = flag.String("sock", proto.DefaultSock(), "unix socket path")
		session = flag.String("session", "", "session name (required)")
		detach  = flag.Bool("detach", false, "don't kill the session on EOF")
	)
	flag.Parse()
	if *session == "" {
		fmt.Fprintln(os.Stderr, "--session is required")
		os.Exit(2)
	}

	conn, err := net.Dial("unix", *sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	defer conn.Close()
	fr := proto.NewFrame(conn)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	clientID, err := handshake(fr)
	if err != nil {
		die("hello:", err)
	}
	if err := attach(fr, *session); err != nil {
		die("attach:", err)
	}
	meta, err := fr.ReadEvent()
	if err != nil || meta.Kind != "meta" {
		die("attach meta:", err)
	}
	fmt.Fprintf(os.Stderr, "attached client=%d session=%s\n", clientID, *session)
	for _, pid := range extractPaneIDs(meta.Meta) {
		if err := fr.WriteCmd(&proto.Cmd{Kind: "subscribe", Pane: pid}); err != nil {
			die("subscribe:", err)
		}
	}

	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	var wg sync.WaitGroup
	wg.Add(2)
	go pumpEvents(fr, clientID, out, &wg)
	go pumpStdin(fr, &wg)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-ctx.Done():
	case <-done:
	}

	_ = fr.WriteCmd(&proto.Cmd{Kind: "unsubscribe"})
	if !*detach {
		_ = fr.WriteCmd(&proto.Cmd{Kind: "kill_session", Session: *session})
	}
}

// handshake sends hello and returns the server-assigned client id.
func handshake(fr *proto.Frame) (uint64, error) {
	if err := fr.WriteCmd(&proto.Cmd{Kind: "hello"}); err != nil {
		return 0, err
	}
	ack, err := readAck(fr)
	if err != nil {
		return 0, err
	}
	if !okResult(ack) {
		return 0, fmt.Errorf("rejected: %s", ack.Result)
	}
	return ack.Client, nil
}

// attach sends the attach cmd and verifies the ack.
func attach(fr *proto.Frame, session string) error {
	if err := fr.WriteCmd(&proto.Cmd{Kind: "attach", Session: session}); err != nil {
		return err
	}
	ack, err := readAck(fr)
	if err != nil {
		return err
	}
	if !okResult(ack) {
		return fmt.Errorf("rejected: %s", ack.Result)
	}
	return nil
}

// pumpEvents forwards server events to w until the connection closes.
func pumpEvents(fr *proto.Frame, clientID uint64, w io.Writer, wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		ev, err := fr.ReadEvent()
		if err != nil {
			if err != io.EOF {
				fmt.Fprintln(os.Stderr, "read:", err)
			}
			return
		}
		// Suppress our own non-data acks so they don't clutter stdout.
		if ev.Client == clientID && ev.Kind != "out" {
			continue
		}
		writeEvent(w, ev)
	}
}

// pumpStdin reads lines from stdin and emits one send Cmd per line.
func pumpStdin(fr *proto.Frame, wg *sync.WaitGroup) {
	defer wg.Done()
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scan.Scan() {
		line := append(scan.Bytes(), '\n')
		if err := fr.WriteCmd(&proto.Cmd{Kind: "send", Data: line}); err != nil {
			fmt.Fprintln(os.Stderr, "send:", err)
			return
		}
	}
}

func readAck(fr *proto.Frame) (*proto.Event, error) {
	ev, err := fr.ReadEvent()
	if err != nil {
		return nil, err
	}
	if ev.Kind != "ctrl_ack" {
		return ev, fmt.Errorf("expected ctrl_ack, got %q", ev.Kind)
	}
	return ev, nil
}

func okResult(ev *proto.Event) bool { return ev.Result == "" || ev.Result == proto.ResultOK }

// writeEvent formats one Event for human consumption on stdout.
func writeEvent(w io.Writer, ev *proto.Event) {
	switch ev.Kind {
	case "out":
		raw, err := base64.StdEncoding.DecodeString(string(ev.Data))
		if err != nil {
			fmt.Fprintf(w, "[malformed out: %v]\n", err)
			return
		}
		w.Write(raw)
	case "exit":
		fmt.Fprintf(w, "\n[exit code=%d]\n", ev.Code)
	case "resize":
		fmt.Fprintf(w, "[resize cols=%d rows=%d]\n", ev.Cols, ev.Rows)
	case "overflow":
		fmt.Fprintf(w, "[overflow dropped=%d]\n", ev.Dropped)
	case "send_ack":
		fmt.Fprintf(w, "[ack client=%d result=%s]\n", ev.Client, ev.Result)
	case "signal":
		fmt.Fprintf(w, "[signal sig=%d]\n", ev.Sig)
	case "fatal":
		fmt.Fprintf(w, "[fatal %s]\n", ev.Fatal)
	}
}

func die(prefix string, args ...interface{}) {
	fmt.Fprintln(os.Stderr, prefix, fmt.Sprint(args...))
	os.Exit(1)
}

// extractPaneIDs walks the opaque meta payload and returns any pane IDs it
// can find. Accepts both {"panes":[1,2]} and {"panes":[{"id":1},...]} for
// forward compatibility with the server's exact meta shape.
func extractPaneIDs(meta any) []uint64 {
	m, _ := meta.(map[string]any)
	raw, _ := m["panes"].([]any)
	out := make([]uint64, 0, len(raw))
	for _, item := range raw {
		switch n := item.(type) {
		case float64:
			out = append(out, uint64(n))
		case map[string]any:
			if id, ok := n["id"].(float64); ok {
				out = append(out, uint64(id))
			}
		}
	}
	return out
}
