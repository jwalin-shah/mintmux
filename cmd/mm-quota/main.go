package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"mintmux/internal/quota"
	"mintmux/internal/screen"
)

func main() {
	format := flag.String("format", "text", "output format: text|json|raw")
	width := flag.Int("width", 120, "terminal width")
	height := flag.Int("height", 50, "terminal height")
	timeout := flag.Int("timeout", 30, "max seconds to wait")
	flag.Parse()

	sessName := fmt.Sprintf("agy-capture-%d", time.Now().UnixNano())
	rawFile := fmt.Sprintf("/tmp/agy-capture-%d.raw", time.Now().UnixNano())
	defer os.Remove(rawFile)

	// 1. Create tmux session
	cmd := exec.Command("tmux", "new-session", "-d", "-s", sessName,
		"-x", fmt.Sprintf("%d", *width),
		"-y", fmt.Sprintf("%d", *height), "bash")
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tmux: %v\n", err)
		os.Exit(1)
	}
	defer exec.Command("tmux", "kill-session", "-t", sessName).Run()

	// 2. Pipe raw PTY output
	pipeCmd := exec.Command("tmux", "pipe-pane", "-t", sessName, "-o",
		fmt.Sprintf("cat >> %s", rawFile))
	pipeCmd.Run()
	defer exec.Command("tmux", "pipe-pane", "-t", sessName).Run()

	time.Sleep(200 * time.Millisecond)

	// 3. Start agy
	exec.Command("tmux", "send-keys", "-t", sessName, "agy", "Enter").Run()
	time.Sleep(4 * time.Second)

	// 4. Send /usage
	exec.Command("tmux", "send-keys", "-t", sessName, "/usage", "Enter").Run()

	// 5. Wait for response
	deadline := time.Now().Add(time.Duration(*timeout) * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(rawFile)
		if err == nil {
			s := string(data)
			if strings.Contains(s, "esc Close") || strings.Contains(s, "Close") {
				time.Sleep(1 * time.Second)
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}

	// 6. Stop pipe and read
	exec.Command("tmux", "pipe-pane", "-t", sessName).Run()
	time.Sleep(200 * time.Millisecond)

	raw, err := os.ReadFile(rawFile)
	if err != nil || len(raw) == 0 {
		fmt.Fprintln(os.Stderr, "No output captured")
		os.Exit(1)
	}

	// 7. Render and parse
	rendered := screen.Render(raw, *width, *height)
	groups := quota.Parse(rendered)

	switch *format {
	case "json":
		out, _ := json.MarshalIndent(groups, "", "  ")
		fmt.Println(string(out))
	case "raw":
		fmt.Print(rendered)
	default:
		fmt.Println(quota.Format(groups))
	}
}
