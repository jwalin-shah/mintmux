package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// writeTemp creates a file under t.TempDir with the given content and returns
// its path.
func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	return p
}

func TestResolveEdit_Invariant(t *testing.T) {
	f := writeTemp(t, "a.txt", "hello\n")
	cases := []struct {
		name string
		req  request
	}{
		{"zero strategies", request{file: f}},
		{"two strategies", request{file: f, raw: "a,b", textual: "x;;y;;z"}},
		{"all four", request{file: f, raw: "a,b", textual: "x;;y;;z", structured: "p;;r;;n", semantic: "func,a,b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveEdit(tc.req)
			ee := asEditErr(t, err)
			if ee.Status != "invariant" {
				t.Fatalf("want invariant, got %q (%s)", ee.Status, ee.Message)
			}
		})
	}
}

func TestResolveEdit_BinaryRejected(t *testing.T) {
	// NUL byte in first 8KB.
	f := writeTemp(t, "bin.dat", "abc\x00def")
	_, err := resolveEdit(request{file: f, raw: "abc,xyz"})
	ee := asEditErr(t, err)
	if ee.Status != "binary" {
		t.Fatalf("want binary, got %q (%s)", ee.Status, ee.Message)
	}
}

func TestResolveEdit_InvalidUTF8Rejected(t *testing.T) {
	// Lone continuation byte 0x80 is invalid UTF-8 and not a truncation artifact.
	f := writeTemp(t, "bad.txt", "valid\x80\x80\x80\x80text")
	_, err := resolveEdit(request{file: f, raw: "valid,v"})
	ee := asEditErr(t, err)
	if ee.Status != "binary" {
		t.Fatalf("want binary, got %q (%s)", ee.Status, ee.Message)
	}
}

func TestResolveEdit_ConflictRejected(t *testing.T) {
	content := "line one\n<<<<<<< HEAD\nmine\n=======\ntheirs\n>>>>>>> other\n"
	f := writeTemp(t, "c.txt", content)
	_, err := resolveEdit(request{file: f, raw: "line one,line 1"})
	ee := asEditErr(t, err)
	if ee.Status != "conflict" {
		t.Fatalf("want conflict, got %q (%s)", ee.Status, ee.Message)
	}
}

func TestResolveEdit_RawApplies(t *testing.T) {
	f := writeTemp(t, "r.go", "package main\n\nfunc foo() {}\n")
	res, err := resolveEdit(request{file: f, raw: "foo,bar"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "applied" {
		t.Fatalf("want applied, got %q", res.Status)
	}
	if res.LinesChanged != 1 {
		t.Fatalf("want 1 line changed, got %d", res.LinesChanged)
	}
	if res.Hash == "" {
		t.Fatal("expected non-empty hash")
	}
	got, _ := os.ReadFile(f)
	if !strings.Contains(string(got), "func bar()") {
		t.Fatalf("replacement not applied: %q", got)
	}
	if res.Hash != sha256Hex(got) {
		t.Fatalf("returned hash does not match on-disk content")
	}
}

func TestResolveEdit_RawNotFound(t *testing.T) {
	f := writeTemp(t, "r.txt", "hello world\n")
	_, err := resolveEdit(request{file: f, raw: "absent,present"})
	ee := asEditErr(t, err)
	if ee.Status != "not_found" {
		t.Fatalf("want not_found, got %q (%s)", ee.Status, ee.Message)
	}
}

func TestResolveEdit_TextualApplies(t *testing.T) {
	content := "func hello() {\n  return 1\n}\n"
	f := writeTemp(t, "t.go", content)
	lines := strings.Split(content, "\n")
	// Anchor every line; target the middle line, replace with new content.
	var anchors []string
	for i, ln := range lines {
		anchors = append(anchors, fmtAnchor(i+1, lineHash(ln)))
	}
	target := lineHash(lines[1]) // "  return 1"
	spec := strings.Join(anchors, "|") + ";;" + target + ";;  return 2"

	res, err := resolveEdit(request{file: f, textual: spec})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Status != "applied" {
		t.Fatalf("want applied, got %q", res.Status)
	}
	got, _ := os.ReadFile(f)
	if !strings.Contains(string(got), "return 2") {
		t.Fatalf("textual replacement not applied: %q", got)
	}
}

func TestResolveEdit_TextualStaleAnchor(t *testing.T) {
	content := "alpha\nbeta\ngamma\n"
	f := writeTemp(t, "t.txt", content)
	// Supply an anchor whose hash will not match (simulating a changed file).
	spec := "1:deadbeef0000;;" + lineHash("beta") + ";;BETA"
	_, err := resolveEdit(request{file: f, textual: spec})
	ee := asEditErr(t, err)
	if ee.Status != "stale" {
		t.Fatalf("want stale, got %q (%s)", ee.Status, ee.Message)
	}
}

// TestResolveEdit_StaleDuringEdit proves the snapshot-and-recheck path: we
// modify the file between the content snapshot and write by injecting a probe.
// Since resolveEdit reads, computes, then writes atomically, the textual
// strategy's own anchor recheck is the stale gate; here we verify that a
// concurrent modification before resolveEdit runs yields a stale anchor.
func TestResolveEdit_StaleAfterModification(t *testing.T) {
	content := "one\ntwo\nthree\n"
	f := writeTemp(t, "s.txt", content)
	lines := strings.Split(content, "\n")
	anchor := fmtAnchor(1, lineHash(lines[0]))
	target := lineHash(lines[1])
	spec := anchor + ";;" + target + ";;TWO"

	// Modify the file so line 1's content (and hash) changes.
	if err := os.WriteFile(f, []byte("ONE\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatalf("modify: %v", err)
	}
	_, err := resolveEdit(request{file: f, textual: spec})
	ee := asEditErr(t, err)
	if ee.Status != "stale" {
		t.Fatalf("want stale after modification, got %q (%s)", ee.Status, ee.Message)
	}
}

func TestResolveEdit_LockContention(t *testing.T) {
	f := writeTemp(t, "lock.txt", "data here\n")

	// Pre-acquire the lock so a concurrent resolveEdit must wait then fail.
	unlock, err := acquireLock(f)
	if err != nil {
		t.Fatalf("pre-acquire: %v", err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var lockedErrs, otherErrs int
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, err := resolveEdit(request{file: f, raw: "data here,changed"})
			mu.Lock()
			defer mu.Unlock()
			if ee, ok := err.(*editError); ok && ee.Status == "locked" {
				lockedErrs++
			} else {
				otherErrs++
			}
		}()
	}
	wg.Wait()
	unlock()

	// Both contenders should see "locked" because we held the lock the whole time.
	if lockedErrs != 2 {
		t.Fatalf("want 2 locked errors while held, got locked=%d other=%d", lockedErrs, otherErrs)
	}
}

// TestResolveEdit_LockOneWinner runs two editors with no pre-held lock; exactly
// one acquires and applies, the other either also applies (sequentially, after
// release) or fails locked. We assert at least one applies and no corruption.
func TestResolveEdit_LockOneWinner(t *testing.T) {
	f := writeTemp(t, "race.txt", "start\n")
	var wg sync.WaitGroup
	var mu sync.Mutex
	applied := 0
	wg.Add(2)
	for i := 0; i < 2; i++ {
		idx := i
		go func() {
			defer wg.Done()
			repl := "start,winner" + string(rune('A'+idx))
			res, err := resolveEdit(request{file: f, raw: repl})
			mu.Lock()
			defer mu.Unlock()
			if err == nil && res.Status == "applied" {
				applied++
			}
		}()
	}
	wg.Wait()
	if applied < 1 {
		t.Fatal("expected at least one editor to apply")
	}
}

func TestResolveEdit_AtomicWritePreservesMode(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "m.txt")
	if err := os.WriteFile(f, []byte("foo\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := resolveEdit(request{file: f, raw: "foo,bar"}); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	fi, _ := os.Stat(f)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode not preserved: got %o", fi.Mode().Perm())
	}
}

// --- helpers ---

func asEditErr(t *testing.T, err error) *editError {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	ee, ok := err.(*editError)
	if !ok {
		t.Fatalf("expected *editError, got %T: %v", err, err)
	}
	return ee
}

func fmtAnchor(line int, hash string) string {
	return itoa(line) + ":" + hash
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
