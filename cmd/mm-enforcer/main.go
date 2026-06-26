package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mintmux/internal/proto"
)

var watchDirs = []string{
	"$HOME/.claude-a/projects",
	"$HOME/.claude-b/projects",
	"$HOME/.gemini/antigravity-cli/brain",
}

var bannedCommands = []string{"grep ", "cat ", "ls ", "find "}

// enforcer holds the state for the contract enforcer.
type enforcer struct {
	pane    uint64
	sock    string
	offsets map[string]int64
}

func main() {
	var (
		sock = flag.String("sock", proto.DefaultSock(), "unix socket path")
		pane = flag.Uint64("pane", 0, "pane id to send alerts to (required)")
	)
	flag.Parse()

	if *pane == 0 {
		fmt.Fprintln(os.Stderr, "usage: mm-enforcer -pane <id>")
		os.Exit(2)
	}

	enf := &enforcer{
		pane:    *pane,
		sock:    *sock,
		offsets: make(map[string]int64),
	}

	fmt.Println("Contract Enforcer booted. Watching for hallucinations and illegal tool usage...")

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	// Initialize offsets without processing old content
	enf.initOffsets()

	for range ticker.C {
		enf.tick()
	}
}

func (e *enforcer) initOffsets() {
	activeFiles := e.getLatestTranscripts()
	for _, fp := range activeFiles {
		if info, err := os.Stat(fp); err == nil {
			e.offsets[fp] = info.Size()
		}
	}
}

func (e *enforcer) getLatestTranscripts() []string {
	var files []string
	for _, rawDir := range watchDirs {
		dir := os.ExpandEnv(rawDir)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}

		filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if !info.IsDir() && strings.HasSuffix(info.Name(), ".jsonl") {
				if time.Since(info.ModTime()) < time.Hour {
					files = append(files, path)
				}
			}
			return nil
		})
	}
	return files
}

func (e *enforcer) tick() {
	activeFiles := e.getLatestTranscripts()
	for _, fp := range activeFiles {
		e.tail(fp)
	}
}

func (e *enforcer) tail(fp string) {
	info, err := os.Stat(fp)
	if err != nil {
		return
	}

	offset, seen := e.offsets[fp]
	if !seen {
		e.offsets[fp] = info.Size()
		return
	}

	if info.Size() <= offset {
		return
	}

	f, err := os.Open(fp)
	if err != nil {
		return
	}
	defer f.Close()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4*1024*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line != "" {
			e.processLine(fp, line)
		}
	}

	if pos, err := f.Seek(0, io.SeekCurrent); err == nil {
		e.offsets[fp] = pos
	}
}

func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	return ""
}

func (e *enforcer) processLine(fp, line string) {
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		return
	}

	content := strings.ToLower(getString(data, "content"))
	toolCalls := strings.ToLower(getString(data, "tool_calls"))

	for _, banned := range bannedCommands {
		if strings.Contains(content, banned) || strings.Contains(toolCalls, banned) {
			alertMsg := fmt.Sprintf("CONTRACT VIOLATION: Agent attempted to use banned legacy tool '%s'. Must use 'rtk' or 'llm-tldr'.\n", strings.TrimSpace(banned))
			e.sendAlert(alertMsg)
			fmt.Printf("[%s] %s (File: %s)\n", time.Now().Format(time.ANSIC), alertMsg, fp)
			e.logViolation(alertMsg)
		}
	}
}

func (e *enforcer) sendAlert(msg string) {
	conn, err := net.Dial("unix", e.sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial: %v\n", err)
		return
	}
	defer conn.Close()

	fr := proto.NewFrame(conn)

	if err := fr.WriteCmd(&proto.Cmd{Kind: "hello"}); err != nil {
		return
	}
	hello, err := fr.ReadEvent()
	if err != nil || (hello.Result != "" && hello.Result != proto.ResultOK) {
		return
	}

	if err := fr.WriteCmd(&proto.Cmd{Kind: "send", Pane: e.pane, Data: []byte(msg)}); err != nil {
		return
	}

	for {
		ev, err := fr.ReadEvent()
		if err != nil {
			return
		}
		if ev.Kind == "ctrl_ack" {
			return
		}
	}
}

func (e *enforcer) logViolation(msg string) {
	logPath := os.ExpandEnv("$HOME/.cache/mintmux-enforcer.log")
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s - %s\n", time.Now().Format(time.ANSIC), strings.TrimSpace(msg))
}
