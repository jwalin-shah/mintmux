// Command mm-edit is the unified edit tool from the Mintmux design (Section 2).
//
// The agent specifies intent via exactly one strategy flag; the tool picks and
// applies the anchoring strategy, defended by guard layers (binary, conflict,
// lock, stale). All output is JSON on stdout. Exit is non-zero on any error
// status so callers (fm-orchestrate) can branch on the process result as well
// as parse the structured payload.
//
// Usage:
//
//	mm-edit --file=<path> --raw=<oldString>,<newString>
//	mm-edit --file=<path> --textual=<anchorHashes>,<targetHash>,<newContent>
//	mm-edit --file=<path> --structured=<pattern>,<replace>
//	mm-edit --file=<path> --semantic=<kind>,<symbol>,<newName>
//
// Exactly one of --semantic, --structured, --textual, --raw must be supplied.
//
// JSON output contract:
//
//	success: {"status":"applied","lines_changed":N,"hash":"<sha256-hex>"}
//	error:   {"status":"<binary|conflict|locked|stale|not_found|invariant|error>",
//	          "message":"<human readable>"}
//
// Exit codes: 0 = applied, 1 = error status, 2 = usage error.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	binaryScanBytes = 8 * 1024
	lockTimeout     = 5 * time.Second
	lockPoll        = 50 * time.Millisecond
	anchorHexLen    = 12 // per-line SHA-256 truncated to 12 hex chars (48 bits)
)

// lockDir returns the per-user advisory lock directory. Uses ~/.cache so
// macOS periodic /tmp cleanup never wipes active locks.
func lockDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "/tmp/mintmux-locks"
	}
	d := filepath.Join(home, ".cache", "mintmux", "locks")
	_ = os.MkdirAll(d, 0700)
	return d
}

// Result is the JSON contract emitted on stdout. On success Status=="applied"
// and LinesChanged/Hash are populated; on error Status is the guard/strategy
// failure and Message explains it.
type Result struct {
	Status       string `json:"status"`
	Message      string `json:"message,omitempty"`
	LinesChanged int    `json:"lines_changed,omitempty"`
	Hash         string `json:"hash,omitempty"`
}

// editError carries a structured status alongside the Go error so the resolver
// can short-circuit and main can render the right JSON.
type editError struct {
	Status  string
	Message string
}

func (e *editError) Error() string { return e.Status + ": " + e.Message }

func errf(status, format string, args ...any) *editError {
	return &editError{Status: status, Message: fmt.Sprintf(format, args...)}
}

func main() {
	fs := flag.NewFlagSet("mm-edit", flag.ContinueOnError)
	file := fs.String("file", "", "path to the file to edit (required)")
	semantic := fs.String("semantic", "", "semantic edit: <kind>,<symbol>,<newName>")
	structured := fs.String("structured", "", "structured edit: <pattern>,<replace>")
	textual := fs.String("textual", "", "textual edit: <anchorHashes>,<targetHash>,<newContent>")
	raw := fs.String("raw", "", "raw edit: <oldString>,<newString>")
	if err := fs.Parse(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	if *file == "" {
		fmt.Fprintln(os.Stderr, "usage: mm-edit --file=<path> (--semantic=|--structured=|--textual=|--raw=)<spec>")
		os.Exit(2)
	}

	req := request{
		file:       *file,
		semantic:   *semantic,
		structured: *structured,
		textual:    *textual,
		raw:        *raw,
	}

	res, err := resolveEdit(req)
	if err != nil {
		var ee *editError
		if errors.As(err, &ee) {
			emit(Result{Status: ee.Status, Message: ee.Message})
		} else {
			emit(Result{Status: "error", Message: err.Error()})
		}
		os.Exit(1)
	}
	emit(res)
}

// emit writes a Result as a single compact JSON line to stdout.
func emit(r Result) {
	b, err := json.Marshal(r)
	if err != nil {
		// json.Marshal of Result cannot realistically fail; fall back to a
		// hand-built error payload rather than panicking on a caller.
		fmt.Fprintf(os.Stdout, `{"status":"error","message":%q}`+"\n", err.Error())
		return
	}
	os.Stdout.Write(b)
	os.Stdout.Write([]byte{'\n'})
}

// request is the parsed CLI invocation.
type request struct {
	file       string
	semantic   string
	structured string
	textual    string
	raw        string
}

// resolveEdit implements the resolve_edit algorithm from DESIGN.md Section 2 in
// the exact order: invariant check, binary guard, conflict guard, lock guard,
// content snapshot, strategy selection (with degradation), stale check, atomic
// write. The lock is always released via defer on every exit path.
func resolveEdit(req request) (Result, error) {
	// Invariant: exactly one non-empty strategy group.
	groups := 0
	for _, g := range []string{req.semantic, req.structured, req.textual, req.raw} {
		if g != "" {
			groups++
		}
	}
	if groups != 1 {
		return Result{}, errf("invariant",
			"exactly one of --semantic/--structured/--textual/--raw required, got %d", groups)
	}

	// 1. BINARY GUARD: first 8KB must be valid UTF-8 with no NUL bytes.
	if err := binaryGuard(req.file); err != nil {
		return Result{}, err
	}

	// 2. CONFLICT GUARD: reject unresolved merge markers.
	if err := conflictGuard(req.file); err != nil {
		return Result{}, err
	}

	// 3. LOCK GUARD: per-file advisory lock, block up to 5s.
	unlock, err := acquireLock(req.file)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	// CONFLICT GUARD (post-lock): re-check under lock to catch
	// markers injected between the pre-lock check and acquisition.
	if err := conflictGuard(req.file); err != nil {
		return Result{}, err
	}

	// 4. CONTENT SNAPSHOT: read full content, compute initial hash.
	orig, err := os.ReadFile(req.file)
	if err != nil {
		return Result{}, errf("error", "read file: %v", err)
	}
	initialHash := sha256Hex(orig)

	// 5. STRATEGY SELECTION (with degradation per the Section 2 table).
	var newContent []byte
	var usedTreeSitter bool
	switch {
	case req.semantic != "":
		newContent, usedTreeSitter, err = applySemantic(req.file, orig, req.semantic)
	case req.structured != "":
		newContent, usedTreeSitter, err = applyStructured(req.file, orig, req.structured)
	case req.textual != "":
		newContent, err = applyTextual(orig, req.textual)
	case req.raw != "":
		newContent, err = applyRaw(orig, req.raw)
	}
	if err != nil {
		return Result{}, err
	}

	// 6. STALE CHECK (tree-sitter path only): the semantic/structured paths may
	// shell out to external processes that read the file independently, so
	// re-hash before writing to catch concurrent modification.
	if usedTreeSitter {
		current, rerr := os.ReadFile(req.file)
		if rerr != nil {
			return Result{}, errf("error", "re-read file: %v", rerr)
		}
		if sha256Hex(current) != initialHash {
			return Result{}, errf("stale", "file changed during edit (hash mismatch)")
		}
		// External tools may have already written the file in place. Re-read the
		// post-edit content so we report an accurate hash and line delta.
		if newContent == nil {
			newContent = current
		}
	}

	linesChanged := lineDelta(orig, newContent)

	// 7. WRITE atomically (temp + rename). For tree-sitter tools that already
	// wrote in place, newContent already equals the on-disk content, so the
	// atomic rewrite is idempotent and still validates a clean write.
	if err := atomicWrite(req.file, newContent); err != nil {
		return Result{}, errf("error", "write file: %v", err)
	}

	return Result{
		Status:       "applied",
		LinesChanged: linesChanged,
		Hash:         sha256Hex(newContent),
	}, nil
}

// binaryGuard reads the first 8KB and rejects NUL bytes or invalid UTF-8.
func binaryGuard(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return errf("error", "open file: %v", err)
	}
	defer f.Close()
	buf := make([]byte, binaryScanBytes)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		// Empty file (io.EOF with n==0) is a valid text file.
		return nil
	}
	buf = buf[:n]
	for _, b := range buf {
		if b == 0 {
			return errf("binary", "file contains NUL bytes, cannot edit text")
		}
	}
	if !utf8.Valid(buf) {
		// A truncated trailing multibyte rune at the 8KB boundary is acceptable;
		// trim up to 3 bytes and re-validate before declaring the file binary.
		trimmed := buf
		for i := 0; i < 3 && len(trimmed) > 0 && !utf8.Valid(trimmed); i++ {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if !utf8.Valid(trimmed) {
			return errf("binary", "file is not valid UTF-8, cannot edit text")
		}
	}
	return nil
}

// conflictGuard rejects files containing unresolved git merge markers.
func conflictGuard(path string) error {
	content, err := os.ReadFile(path)
	if err != nil {
		return errf("error", "read file: %v", err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasPrefix(line, "<<<<<<<") {
			return errf("conflict", "file has unresolved merge conflicts, resolve manually")
		}
	}
	return nil
}

// acquireLock takes a per-file advisory lock via an atomic O_CREATE|O_EXCL
// lockfile in ~/.cache/mintmux/locks/ whose contents are this process's pid. It
// blocks up to lockTimeout, then returns a "locked" error. The returned func
// releases the lock and must be deferred by the caller.
func acquireLock(target string) (func(), error) {
	dir := lockDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, errf("error", "create lock dir: %v", err)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		abs = target
	}
	name := lockName(abs)
	lockPath := filepath.Join(dir, name)

	deadline := time.Now().Add(lockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			var once bool
			return func() {
				if once {
					return
				}
				once = true
				os.Remove(lockPath)
			}, nil
		}
		if !os.IsExist(err) {
			return nil, errf("error", "acquire lock: %v", err)
		}
		if pidStr := readLockPid(lockPath); !pidIsAlive(pidStr) {
			os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			pid := readLockPid(lockPath)
			return nil, errf("locked", "file locked by another agent (pid %s)", pid)
		}
		time.Sleep(lockPoll)
	}
}

// lockName derives a filesystem-safe lock filename from an absolute path by
// hashing it; this avoids collisions and path-separator issues.
func lockName(abs string) string {
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:16]) + ".lock"
}

func readLockPid(lockPath string) string {
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(b))
}

func pidIsAlive(pidStr string) bool {
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// applyRaw performs an exact-string match replacement. Spec: --raw=old,new.
// Returns a "not_found" error if old is absent.
func applyRaw(orig []byte, spec string) ([]byte, error) {
	fields, _, ok := splitSpec(spec, 2)
	if !ok {
		return nil, errf("error", "raw spec must be <oldString>,<newString>")
	}
	old, repl := fields[0], fields[1]
	n := strings.Count(string(orig), old)
	if n == 0 {
		return nil, errf("not_found", "oldString not found in current file content")
	}
	if n > 1 {
		return nil, errf("ambiguous", "oldString found %d times in file (exact match requires a single occurrence)", n)
	}
	return []byte(strings.ReplaceAll(string(orig), old, repl)), nil
}

// applyTextual implements hash anchoring (the "hasline" method). Spec:
// --textual=<anchorHashes>;<targetHash>;<newContent> where anchorHashes is a
// pipe-separated list of "<lineno>:<hash12>" tags the agent read, targetHash is
// the 12-hex anchor of the line being replaced, and newContent is the
// replacement text for that line. If any anchor hash no longer matches the
// current file content, the edit is rejected as stale.
func applyTextual(orig []byte, spec string) ([]byte, error) {
	parts := splitTextualSpec(spec)
	if len(parts) != 3 {
		return nil, errf("error", "textual spec must be <anchors>|<targetHash>|<newContent> (use ;; separator)")
	}
	anchorSpec, targetHash, newContent := parts[0], parts[1], parts[2]

	lines := strings.Split(string(orig), "\n")
	hashes := make([]string, len(lines))
	for i, ln := range lines {
		hashes[i] = lineHash(ln)
	}

	// Verify every supplied anchor still matches the current content.
	for _, anchor := range strings.Split(anchorSpec, "|") {
		anchor = strings.TrimSpace(anchor)
		if anchor == "" {
			continue
		}
		lineNoStr, want, ok := strings.Cut(anchor, ":")
		if !ok {
			return nil, errf("error", "anchor %q must be <lineno>:<hash12>", anchor)
		}
		idx, err := atoi(lineNoStr)
		if err != nil || idx < 1 || idx > len(lines) {
			return nil, errf("stale", "anchor line %s out of range (file changed?)", lineNoStr)
		}
		if hashes[idx-1] != want {
			return nil, errf("stale", "file changed since read (hash mismatch at line %d)", idx)
		}
	}

	// Locate the target line by its anchor hash and replace it.
	target := -1
	for i, h := range hashes {
		if h == targetHash {
			target = i
			break
		}
	}
	if target < 0 {
		return nil, errf("stale", "target line (hash %s) not found in current content", targetHash)
	}
	lines[target] = newContent
	return []byte(strings.Join(lines, "\n")), nil
}

// applyStructured attempts a tree-sitter pattern match. The installed
// fastedit/llm-tldr toolchain on this host exposes no usable structural
// pattern-replace primitive for arbitrary patterns (fastedit edit requires a
// model backend; tldr has no replace), so per the Section 2 degradation table
// (Structured -> Textual on parse fail) we downgrade to the textual hash-anchor
// path. The structured spec reuses the textual spec shape after downgrade.
func applyStructured(file string, orig []byte, spec string) ([]byte, bool, error) {
	// Probe parseability via llm-tldr structure on the file's directory. If the
	// language is unsupported / parse fails, we still degrade to textual, so the
	// probe is advisory only.
	_ = probeParseable(file)
	// No structural replace primitive available in the toolchain -> downgrade.
	out, err := applyTextual(orig, spec)
	return out, false, err
}

// applySemantic shells out to fastedit for tree-sitter rename. Spec:
// --semantic=<kind>,<symbol>,<newName>. fastedit rename takes
// <file> <old_name> <new_name>; kind is accepted for forward-compatibility but
// fastedit infers it from the AST. fastedit writes the file in place on
// success, so usedTreeSitter is true and the resolver performs the stale check
// and re-reads the post-edit content.
//
// NOTE: on this host fastedit's rename path depends on `tldr references`, a
// subcommand absent from the installed llm-tldr (1.5.2). When fastedit fails we
// surface its error so the agent can fall back (Semantic -> Structured ->
// Textual per the degradation table) at the call site.
func applySemantic(file string, orig []byte, spec string) ([]byte, bool, error) {
	fields, _, ok := splitSpec(spec, 3)
	if !ok {
		return nil, false, errf("error", "semantic spec must be <kind>,<symbol>,<newName>")
	}
	symbol, newName := fields[1], fields[2]

	bin, err := exec.LookPath("fastedit")
	if err != nil {
		return nil, false, errf("error", "fastedit not found on PATH (semantic strategy unavailable): %v", err)
	}
	cmd := exec.Command(bin, "rename", file, symbol, newName)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		return nil, false, errf("error", "fastedit rename failed (degrade to structured/textual): %s",
			strings.TrimSpace(string(out)))
	}
	// fastedit rewrote the file in place; signal tree-sitter path so the
	// resolver runs the stale check and re-reads on-disk content.
	return nil, true, nil
}

// probeParseable asks llm-tldr whether the file's directory parses; advisory.
func probeParseable(file string) bool {
	bin, err := exec.LookPath("llm-tldr")
	if err != nil {
		return false
	}
	dir := filepath.Dir(file)
	cmd := exec.Command(bin, "structure", dir)
	if err := cmd.Run(); err != nil {
		return false
	}
	return true
}

// --- helpers ---

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// lineHash is the per-line SHA-256 truncated to 12 hex chars (the hasline anchor).
func lineHash(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:])[:anchorHexLen]
}

// lineDelta counts how many lines differ between old and new content. It is a
// conservative symmetric measure: the number of positions where lines differ
// plus any trailing line count difference.
func lineDelta(oldB, newB []byte) int {
	if string(oldB) == string(newB) {
		return 0
	}
	oldL := strings.Split(string(oldB), "\n")
	newL := strings.Split(string(newB), "\n")
	changed := 0
	max := len(oldL)
	if len(newL) > max {
		max = len(newL)
	}
	for i := 0; i < max; i++ {
		var o, n string
		if i < len(oldL) {
			o = oldL[i]
		}
		if i < len(newL) {
			n = newL[i]
		}
		if o != n {
			changed++
		}
	}
	return changed
}

// atomicWrite writes content to a temp file in the same directory then renames
// it over the target, preserving the original file mode when discoverable.
func atomicWrite(path string, content []byte) error {
	dir := filepath.Dir(path)
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, ".mm-edit-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// splitSpec splits a comma-separated spec into exactly n fields. It returns the
// fields, an unused secondary value (kept for call-site symmetry), and ok.
func splitSpec(spec string, n int) ([]string, string, bool) {
	parts := strings.SplitN(spec, ",", n)
	if len(parts) != n {
		return nil, "", false
	}
	return parts, "", true
}

// splitTextualSpec splits the textual spec on ";;" so that anchor lists (which
// may contain commas) and newContent (which may contain commas) are preserved.
func splitTextualSpec(spec string) []string {
	return strings.SplitN(spec, ";;", 3)
}

func atoi(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a number")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}
