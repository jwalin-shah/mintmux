// Command mm-send sends a single byte payload to a pane over a unix socket.
// Intended for scripting: pipe bytes or hex-escape (\xNN) without spinning up
// an interactive attach.
//
//	mm-send --pane 3 --data "ls\n"
//	mm-send --pane 3 --data '\x07'         # bell
//	mm-send --pane 3 --data 'ls' --no-newline
//
// Exit codes: 0 = OK, 1 = server error, 2 = usage error.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"

	"mintmux/internal/proto"
)

func main() {
	var (
		sock = flag.String("sock", proto.DefaultSock(), "unix socket path")
		pane = flag.Uint64("pane", 0, "pane id (required)")
		data = flag.String("data", "", "payload bytes (supports \\xNN hex escapes)")
		noNL = flag.Bool("no-newline", false, "do not append \\n to the payload")
	)
	flag.Parse()
	if *pane == 0 || *data == "" {
		fmt.Fprintln(os.Stderr, "usage: mm-send --pane N --data \"...\" [--no-newline]")
		os.Exit(2)
	}

	payload, err := unescape(*data)
	if err != nil {
		fmt.Fprintln(os.Stderr, "data:", err)
		os.Exit(2)
	}
	if !*noNL {
		payload = append(payload, '\n')
	}

	conn, err := dialUnix(*sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dial:", err)
		os.Exit(1)
	}
	defer conn.Close()
	fr := proto.NewFrame(conn)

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

	if err := fr.WriteCmd(&proto.Cmd{Kind: "send", Pane: *pane, Data: payload}); err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(1)
	}
	// Drain ctrl_ack.
	for {
		ev, err := fr.ReadEvent()
		if err != nil {
			fmt.Fprintln(os.Stderr, "recv:", err)
			os.Exit(1)
		}
		if ev.Kind == "ctrl_ack" {
			if ev.Result != "" && ev.Result != proto.ResultOK {
				fmt.Fprintln(os.Stderr, "send rejected:", ev.Result)
				os.Exit(1)
			}
			fmt.Println(ev.Result)
			return
		}
		// Otherwise discard (e.g. echo of our own data plane event).
	}
}

// unescape decodes \xNN and \n/\r/\t escapes in s.
// Unknown escapes are passed through literally.
func unescape(s string) ([]byte, error) {
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			out = append(out, s[i])
			continue
		}
		switch s[i+1] {
		case 'x':
			if i+3 >= len(s) {
				return nil, fmt.Errorf("truncated \\xNN at offset %d", i)
			}
			v, err := strconv.ParseUint(s[i+2:i+4], 16, 8)
			if err != nil {
				return nil, fmt.Errorf("bad \\xNN at offset %d: %w", i, err)
			}
			out = append(out, byte(v))
			i += 3
		case 'n':
			out = append(out, '\n')
			i++
		case 'r':
			out = append(out, '\r')
			i++
		case 't':
			out = append(out, '\t')
			i++
		case '\\':
			out = append(out, '\\')
			i++
		default:
			out = append(out, s[i])
		}
	}
	return out, nil
}

// dialUnix opens a unix-domain socket connection.
func dialUnix(path string) (interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}, error) {
	return net.Dial("unix", path)
}
