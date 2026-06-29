package screen

import (
	"strings"
	"testing"
)

func TestRenderPlainText(t *testing.T) {
	r := Render([]byte("hello world"), 80, 24)
	rows := strings.Split(r, "\n")
	if len(rows) != 24 {
		t.Fatalf("expected 24 rows, got %d", len(rows))
	}
	if rows[0] != "hello world" {
		t.Fatalf("first row: got %q", rows[0])
	}
	for i := 1; i < 24; i++ {
		if rows[i] != "" {
			t.Fatalf("row %d should be empty, got %q", i+1, rows[i])
		}
	}
}

func TestRenderNewlines(t *testing.T) {
	// Real PTY output uses \r\n (ONLCR), so test with \r\n pairs
	r := Render([]byte("line1\r\nline2\r\nline3"), 80, 24)
	rows := strings.Split(r, "\n")
	if rows[0] != "line1" || rows[1] != "line2" || rows[2] != "line3" {
		t.Fatalf("rows 1-3: got %q, %q, %q", rows[0], rows[1], rows[2])
	}
}

func TestRenderCR(t *testing.T) {
	r := Render([]byte("abc\rX"), 80, 24)
	rows := strings.Split(r, "\n")
	if rows[0] != "Xbc" {
		t.Fatalf("CR: first row got %q, want %q", rows[0], "Xbc")
	}
}

func TestRenderCUP(t *testing.T) {
	input := []byte("\x1b[12;5Hhello")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[11][4:9] != "hello" {
		t.Fatalf("CUP: row 12 col 5 should be 'hello', got rows[11]=%q", rows[11])
	}
}

func TestRenderCUPOverwrite(t *testing.T) {
	input := []byte("Hello World!\r\n\x1b[6;1HGoodbye")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[0] != "Hello World!" {
		t.Fatalf("line 1: got %q", rows[0])
	}
	if rows[5] != "Goodbye" {
		t.Fatalf("line 6 (idx 5): got %q", rows[5])
	}
}

func TestSGRStripped(t *testing.T) {
	input := []byte("\x1b[38;5;39mHello\x1b[0m World!")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "Hello World!" {
		t.Fatalf("SGR stripped: got %q", rows[0])
	}
}

func TestEL0(t *testing.T) {
	// EL with no params defaults to mode 0 = clear to EOL
	input := []byte("Hello World\x1b[6G\x1b[K") // CHA to col 6, then clear to EOL
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "Hello" {
		t.Fatalf("EL 0: got %q, want %q", rows[0], "Hello")
	}
}

func TestEL2(t *testing.T) {
	input := []byte("Hello World!\r\x1b[2KNew")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "New" {
		t.Fatalf("EL 2: got %q", rows[0])
	}
}

func TestED2(t *testing.T) {
	input := []byte("Line1\r\nLine2\r\n\x1b[2JFresh")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[0] != "Fresh" {
		t.Fatalf("ED 2: rows[0] got %q", rows[0])
	}
}

func TestDCSskipped(t *testing.T) {
	input := []byte("before\x1bP@Gabcdef1234\x1b\\after")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "beforeafter" {
		t.Fatalf("DCS skip: got %q", rows[0])
	}
}

func TestOscSkipped(t *testing.T) {
	input := []byte("\x1b]0;My Title\x07Hello")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "Hello" {
		t.Fatalf("OSC skip: got %q", rows[0])
	}
}

func TestAltScreenEntryExit(t *testing.T) {
	input := []byte("\x1b[?1049h\x1b[H\x1b[J" +
		"\x1b[12;5HAlt Content" +
		"\x1b[?1049l\r\nAfter")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if len(rows[11]) < 10 || rows[11][4:10] != "Alt Co" {
		t.Fatalf("alt content row 12: got %q", rows[11])
	}
	// After \r\n, "After" is on the next line at col 0
	if rows[12] != "After" {
		t.Fatalf("row 13 'After': got %q", rows[12])
	}
}

func TestCursorCHA(t *testing.T) {
	input := []byte("\x1b[5GX") // CHA to column 5 (1-indexed), print X
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[0][4] != 'X' {
		t.Fatalf("CHA: col 5 should be 'X', got rows[0]=%q", rows[0])
	}
}

func TestTabs(t *testing.T) {
	input := []byte("a\tb")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[0][0] != 'a' || rows[0][8] != 'b' {
		t.Fatalf("tab: got rows[0]=%q", rows[0])
	}
}

func TestBackspace(t *testing.T) {
	input := []byte("abc\bd")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "abd" {
		t.Fatalf("backspace: got %q", rows[0])
	}
}

func TestReverseIndex(t *testing.T) {
	// 3 newlines (with CR reset via \n), then RI to move up, write
	input := []byte("\r\n\r\n\r\n\x1bMtest")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[2] != "test" {
		t.Fatalf("RI: row 3 (idx 2) should be 'test', got %q", rows[2])
	}
}

func TestScroll(t *testing.T) {
	ren := New(80, 3)
	for i := 0; i < 5; i++ {
		ren.Feed([]byte("line\r\n"))
	}
	rows := ren.Lines()
	if rows[0] != "line" || rows[1] != "line" || rows[2] != "" {
		t.Fatalf("scroll: got %q", rows)
	}
}

func TestCUForward(t *testing.T) {
	input := []byte("ab\x1b[2Ccd")
	ren := New(80, 24)
	ren.Feed(input)
	if rows := ren.Lines(); rows[0] != "ab  cd" {
		t.Fatalf("CUF: got %q", rows[0])
	}
}

func TestNUPClearScreen(t *testing.T) {
	input := []byte(
		"\x1b[H\x1b[J" + // home + clear
			"\x1b[38;5;39m" + // blue fg
			"\x1b[12;5HModels & Quota" +
			"\x1b[0m" +
			"\x1b[38;5;32m" + // green fg
			"\x1b[13;5HGemini 2.5 Pro" +
			"\x1b[0m" +
			"\x1b[14;5H97.19%")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	// CUP is 1-indexed: row 12, col 5 → grid[11][4]
	if rows[11] != "    Models & Quota" {
		t.Fatalf("TUI line 12 (idx 11): got %q, want %q",
			rows[11], "    Models & Quota")
	}
	if rows[12] != "    Gemini 2.5 Pro" {
		t.Fatalf("TUI line 13 (idx 12): got %q", rows[12])
	}
	if rows[13] != "    97.19%" {
		t.Fatalf("TUI line 14 (idx 13): got %q", rows[13])
	}
}

func TestMultipleRenderers(t *testing.T) {
	r1 := Render([]byte("first"), 80, 24)
	r2 := Render([]byte("second"), 80, 24)
	rows1 := strings.Split(r1, "\n")
	rows2 := strings.Split(r2, "\n")
	if rows1[0] != "first" {
		t.Fatalf("r1: got %q", rows1[0])
	}
	if rows2[0] != "second" {
		t.Fatalf("r2: got %q", rows2[0])
	}
}

func TestNEL(t *testing.T) {
	// ESC E = NEL (next line) = CR + LF
	input := []byte("abc\x1bEdef")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	if rows[0] != "abc" || rows[1] != "def" {
		t.Fatalf("NEL: got %q, %q", rows[0], rows[1])
	}
}

func TestDECSC_DECRC(t *testing.T) {
	// Save cursor at col 2 after 'A', move to (5,10), print 'X', restore, print 'B'
	// After restore, cursor is back at (0, 1) — so 'B' overwrites row 0 col 1
	input := []byte("A\x1b7\x1b[5;10HX\x1b8B")
	ren := New(80, 24)
	ren.Feed(input)
	rows := ren.Lines()
	// Row 0: "A" at col 0, then 'B' overwrites col 1
	if rows[0] != "AB" {
		t.Fatalf("DECSC/DECRC row 0: got %q, want %q", rows[0], "AB")
	}
}
