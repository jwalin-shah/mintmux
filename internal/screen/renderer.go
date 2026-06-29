// Package screen renders raw PTY bytes (with ANSI/VT escape sequences) into
// a clean character grid. It implements a lightweight VT100/xterm parser
// that tracks cursor position, handles line feeds, carriage returns, and
// common CSI sequences, and strips all styling/protocol overhead.
//
// This is the piece that lets mm-ctl capture --screen and Lua agent scripts
// read what a user actually sees on screen — including alternate-screen
// content that standard scrollback capture can't reconstruct.
package screen

import (
	"strings"
	"unicode"
)

// Render is a convenience wrapper: creates a Renderer, feeds data, returns text.
func Render(data []byte, cols, rows int) string {
	r := New(cols, rows)
	r.Feed(data)
	return r.String()
}

// Renderer is a VT100 state machine that builds a character grid from raw
// PTY output. It tracks cursor position, handles scrolling, skips DCS/OSC
// payloads, and maintains a flat character grid.
type Renderer struct {
	grid         [][]rune
	cx, cy       int // cursor column, row (0-indexed)
	cols, rows   int // viewport dimensions
	savedCX      int // DECSC saved cursor column
	savedCY      int // DECSC saved cursor row
}

// New constructs a Renderer with the given viewport size. cols/rows default
// to 80x24 if <= 0.
func New(cols, rows int) *Renderer {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	grid := make([][]rune, rows)
	for i := range grid {
		grid[i] = make([]rune, cols)
		for x := range grid[i] {
			grid[i][x] = ' '
		}
	}
	return &Renderer{
		grid: grid,
		cols: cols,
		rows: rows,
	}
}

// Feed processes a chunk of raw PTY bytes through the VT state machine.
// Safe to call multiple times with progressive chunks.
func (r *Renderer) Feed(data []byte) {
	i := 0
	for i < len(data) {
		b := data[i]
		i++

		switch {
		case b == 0x1B: // ESC — start of escape sequence
			n := r.parseEscapeSeq(data[i:])
			i += n

		case b == '\n':
			r.cx = 0
			r.cy++
			if r.cy >= r.rows {
				r.scrollUp()
				r.cy = r.rows - 1
			}

		case b == '\r':
			r.cx = 0

		case b == '\t':
			r.cx = (r.cx + 8) & ^7 // next 8-col tab stop
			if r.cx >= r.cols {
				r.cx = r.cols - 1
			}

		case b == '\b':
			if r.cx > 0 {
				r.cx--
			}

		case b == '\a': // BEL — ignore
		case b == 0x0B, b == 0x0C: // VT, FF — treat as newline
			r.cx = 0
			r.cy++
			if r.cy >= r.rows {
				r.scrollUp()
				r.cy = r.rows - 1
			}

		case b >= 0x20 && b <= 0x7E:
			// Printable ASCII
			if r.cx < r.cols && r.cy < r.rows {
				r.grid[r.cy][r.cx] = rune(b)
				r.cx++
				if r.cx >= r.cols {
					r.cx = r.cols - 1
				}
			}

		case b >= 0xC0 && b <= 0xFD:
			// UTF-8 multi-byte sequence start byte.
			// Decode the full rune and place it in the grid.
			seqLen := utf8ByteLen(b)
			if seqLen > 1 && i+seqLen <= len(data) {
				rn, _ := decodeRune(data[i-1 : i+seqLen-1])
				// Advance i past the continuation bytes (they were already consumed)
				i += seqLen - 1
				if rn != 0xFFFD && r.cx < r.cols && r.cy < r.rows {
					r.grid[r.cy][r.cx] = rn
					r.cx++
					if r.cx >= r.cols {
						r.cx = r.cols - 1
					}
				}
			}
			// If decoding fails, we still consumed the continuation bytes

		default:
			// Non-printable or continuation byte — ignore
		}
	}
}

// String returns the full rendered grid as text. Each row has trailing
// whitespace stripped and rows are joined by newlines.

// utf8ByteLen returns the number of bytes in a UTF-8 sequence given the
// leading byte. Returns 1 for ASCII (should not be called for those).
func utf8ByteLen(b byte) int {
	switch {
	case b >= 0xFC:
		return 6
	case b >= 0xF8:
		return 5
	case b >= 0xF0:
		return 4
	case b >= 0xE0:
		return 3
	case b >= 0xC0:
		return 2
	default:
		return 1
	}
}

// decodeRune decodes a single UTF-8 rune from data (which must start at a
// valid leading byte). Returns the rune and its byte length.
func decodeRune(data []byte) (rune, int) {
	if len(data) == 0 {
		return 0xFFFD, 1
	}
	b0 := data[0]
	switch {
	case b0 < 0xC0:
		return rune(b0), 1
	case b0 < 0xE0:
		if len(data) < 2 {
			return 0xFFFD, 1
		}
		return rune(b0&0x1F)<<6 | rune(data[1]&0x3F), 2
	case b0 < 0xF0:
		if len(data) < 3 {
			return 0xFFFD, 1
		}
		return rune(b0&0x0F)<<12 | rune(data[1]&0x3F)<<6 | rune(data[2]&0x3F), 3
	case b0 < 0xF8:
		if len(data) < 4 {
			return 0xFFFD, 1
		}
		return rune(b0&0x07)<<18 | rune(data[1]&0x3F)<<12 | rune(data[2]&0x3F)<<6 | rune(data[3]&0x3F), 4
	default:
		return 0xFFFD, 1
	}
}


func (r *Renderer) String() string {
	lines := r.Lines()
	return strings.Join(lines, "\n")
}

// Lines returns each rendered row as a string. Trailing whitespace is
// trimmed from each row.
func (r *Renderer) Lines() []string {
	out := make([]string, r.rows)
	for y := 0; y < r.rows; y++ {
		s := strings.TrimRightFunc(string(r.grid[y]), unicode.IsSpace)
		out[y] = s
	}
	return out
}

// Reset clears the grid and resets cursor.
func (r *Renderer) Reset() {
	for y := 0; y < r.rows; y++ {
		for x := 0; x < r.cols; x++ {
			r.grid[y][x] = ' '
		}
	}
	r.cx, r.cy = 0, 0
	r.savedCX, r.savedCY = 0, 0
}

// --- internal helpers ---

func (r *Renderer) scrollUp() {
	copy(r.grid, r.grid[1:])
	r.grid[r.rows-1] = make([]rune, r.cols)
	for x := range r.grid[r.rows-1] {
		r.grid[r.rows-1][x] = ' '
	}
}

func (r *Renderer) scrollDown() {
	copy(r.grid[1:], r.grid)
	r.grid[0] = make([]rune, r.cols)
	for x := range r.grid[0] {
		r.grid[0][x] = ' '
	}
}

// parseEscapeSeq handles everything after ESC (0x1B). data starts at the byte
// immediately after ESC. Returns the number of bytes consumed from data.
func (r *Renderer) parseEscapeSeq(data []byte) int {
	if len(data) == 0 {
		return 0
	}

	switch data[0] {
	case '[': // CSI
		return r.parseCSI(data[1:]) + 1
	case 'P': // DCS — skip to ST
		return r.skipToST(data[1:]) + 1
	case ']': // OSC — skip to ST or BEL
		return r.parseOsc(data[1:]) + 1
	case 'X', '^', '_': // SOS, PM, APC
		return r.skipToST(data[1:]) + 1
	case '7': // DECSC
		r.savedCX, r.savedCY = r.cx, r.cy
		return 1
	case '8': // DECRC
		r.cx, r.cy = r.savedCX, r.savedCY
		return 1
	case '=', '>': // DECKPAM/DECKPNM — ignore
		return 1
	case 'M': // RI — reverse index
		if r.cy > 0 {
			r.cy--
		} else {
			r.scrollDown()
		}
		return 1
	case 'D': // IND — index (like newline, no CR)
		r.cy++
		if r.cy >= r.rows {
			r.scrollUp()
			r.cy = r.rows - 1
		}
		return 1
	case 'E': // NEL — next line (CR + LF)
		r.cx = 0
		r.cy++
		if r.cy >= r.rows {
			r.scrollUp()
			r.cy = r.rows - 1
		}
		return 1
	case 'H': // HTS — tab set (ignore)
		return 1
	case 'c': // RIS — full reset
		r.Reset()
		return 1
	case ' ': // ESC SP F/G — charset (ignore)
		if len(data) >= 2 {
			return 2
		}
		return 1
	case '%': // ESC % G — charset (ignore)
		if len(data) >= 2 {
			return 2
		}
		return 1
	case '(', ')', '*', '+': // G0-G3 charset (ignore)
		if len(data) >= 2 {
			return 2
		}
		return 1
	default:
		return 1
	}
}

// parseCSI handles everything after ESC [. data starts at the byte after '['.
func (r *Renderer) parseCSI(data []byte) int {
	if len(data) == 0 {
		return 0
	}

	i := 0
	// Check for private prefix: ? > !
	prefix := byte(0)
	if len(data) > i && (data[i] == '?' || data[i] == '>' || data[i] == '!') {
		prefix = data[i]
		i++
	}

	// Parse parameter list: digits separated by ';'
	params := []int{}
	accum := 0
	hasParam := false

	for i < len(data) {
		b := data[i]
		if b >= '0' && b <= '9' {
			accum = accum*10 + int(b-'0')
			hasParam = true
			i++
			continue
		}
		if b == ';' || b == ':' {
			if hasParam {
				params = append(params, accum)
				accum = 0
				hasParam = false
			} else {
				params = append(params, -1) // sentinel for default
			}
			i++
			continue
		}
		break
	}
	if hasParam {
		params = append(params, accum)
	}

	if i < len(data) {
		final := data[i]
		if final >= 0x40 && final <= 0x7E {
			r.execCSI(prefix, params, final)
			return i + 1
		}
		return i + 1
	}

	return i
}

// execCSI dispatches a fully-parsed CSI command.
func (r *Renderer) execCSI(prefix byte, params []int, final byte) {
	switch final {
	case 'H', 'f': // CUP — cursor position (1-indexed)
		r.cy = clamp(paramOrDefault(params, 0, 1)-1, 0, r.rows-1)
		r.cx = clamp(paramOrDefault(params, 1, 1)-1, 0, r.cols-1)

	case 'A': // CUU — cursor up
		r.cy = clamp(r.cy-paramOrDefault(params, 0, 1), 0, r.rows-1)

	case 'B': // CUD — cursor down
		r.cy = clamp(r.cy+paramOrDefault(params, 0, 1), 0, r.rows-1)

	case 'C': // CUF — cursor forward
		r.cx = clamp(r.cx+paramOrDefault(params, 0, 1), 0, r.cols-1)

	case 'D': // CUB — cursor back
		r.cx = clamp(r.cx-paramOrDefault(params, 0, 1), 0, r.cols-1)

	case 'E': // CNL — cursor next line (down N, col 1)
		r.cy = clamp(r.cy+paramOrDefault(params, 0, 1), 0, r.rows-1)
		r.cx = 0

	case 'F': // CPL — cursor previous line (up N, col 1)
		r.cy = clamp(r.cy-paramOrDefault(params, 0, 1), 0, r.rows-1)
		r.cx = 0

	case 'G': // CHA — cursor horizontal absolute
		r.cx = clamp(paramOrDefault(params, 0, 1)-1, 0, r.cols-1)

	case 'd': // VPA — vertical position absolute
		r.cy = clamp(paramOrDefault(params, 0, 1)-1, 0, r.rows-1)

	case 'K': // EL — erase in line
		r.eraseLine(paramOrDefault(params, 0, 0))

	case 'J': // ED — erase in display
		r.eraseDisplay(paramOrDefault(params, 0, 0))

	case 'm': // SGR — strip all styling
		// No-op

	case 'h': // SM — set mode
		if prefix == '?' {
			r.handlePrivateMode(params, true)
		}

	case 'l': // RM — reset mode
		if prefix == '?' {
			r.handlePrivateMode(params, false)
		}

	case 'r': // DECSTBM — ignored
	case 's': // DECSC (private variant)
		r.savedCX, r.savedCY = r.cx, r.cy
	case 'u': // DECRC (private variant)
		r.cx, r.cy = r.savedCX, r.savedCY
	case 't': // XTWINOPS — ignored
	case 'n': // DSR — ignored
	}
}

func (r *Renderer) eraseLine(mode int) {
	if r.cy >= r.rows {
		return
	}
	switch mode {
	case 0:
		for x := r.cx; x < r.cols; x++ {
			r.grid[r.cy][x] = ' '
		}
	case 1:
		for x := 0; x <= r.cx && x < r.cols; x++ {
			r.grid[r.cy][x] = ' '
		}
	case 2:
		for x := 0; x < r.cols; x++ {
			r.grid[r.cy][x] = ' '
		}
	}
}

func (r *Renderer) eraseDisplay(mode int) {
	switch mode {
	case 0:
		r.eraseLine(0)
		for y := r.cy + 1; y < r.rows; y++ {
			for x := 0; x < r.cols; x++ {
				r.grid[y][x] = ' '
			}
		}
	case 1:
		for y := 0; y < r.cy; y++ {
			for x := 0; x < r.cols; x++ {
				r.grid[y][x] = ' '
			}
		}
		for x := 0; x <= r.cx && x < r.cols; x++ {
			r.grid[r.cy][x] = ' '
		}
	case 2, 3:
		r.Reset()
	}
}

func (r *Renderer) handlePrivateMode(params []int, set bool) {
	for _, p := range params {
		if p == 1049 {
			_ = set // tracked, no action needed
		}
	}
}

// skipToST scans forward for ST (ESC \) and returns bytes consumed from data.
func (r *Renderer) skipToST(data []byte) int {
	for i := 0; i < len(data); i++ {
		if data[i] == 0x1B && i+1 < len(data) && data[i+1] == '\\' {
			return i + 2
		}
	}
	return len(data)
}

// parseOsc handles OSC (ESC ] ... ST/BEL). data starts after ']'.
func (r *Renderer) parseOsc(data []byte) int {
	for i := 0; i < len(data); i++ {
		switch {
		case data[i] == '\a':
			return i + 1
		case data[i] == 0x1B && i+1 < len(data) && data[i+1] == '\\':
			return i + 2
		}
	}
	return len(data)
}

func paramOrDefault(params []int, i, def int) int {
	if i < len(params) && params[i] != -1 {
		return params[i]
	}
	return def
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
