package main

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// ─── ANSI state machine ─────────────────────────────────────────────────

type escState int

const (
	stateText escState = iota
	stateESC
	stateESCCollect // ESC followed by a prefix char like ( ) * + that needs one more byte
	stateCSI
	stateOSC
	stateESCInOSC
	stateBypass
	stateESCInBypass
)

// ─── screen cell ────────────────────────────────────────────────────────

type cell struct {
	ch      rune
	valid   bool
	fgColor []byte
}

// ─── RainbowTransformer ─────────────────────────────────────────────────

type RainbowTransformer struct {
	mu  sync.Mutex
	dst io.Writer

	// Animation
	phase     atomic.Int64 // fixed-point degrees * 1000
	freq      float64      // hue degrees per column
	ticker    *time.Ticker
	done      chan struct{}
	closeOnce sync.Once

	// ANSI state
	state  escState
	escBuf bytes.Buffer

	// UTF-8 sequence buffer
	utfBuf [utf8.UTFMax]byte
	utfLen int
	utfPos int

	// writeBuf is reused across Write calls to reduce allocation pressure.
	writeBuf bytes.Buffer

	// Cursor tracking (0-based)
	curRow int
	curCol int

	// Saved cursor position (DECSC / \0337)
	saveRow int
	saveCol int

	// Alternate screen tracking
	altScreen bool

	// Screen buffer (flat, row-major)
	scrRows int
	scrCols int
	cells   []cell

	// Animation mode (static content redraw)
	idleSince   time.Time
	animRunning atomic.Bool

	// Stateful SGR pending (for Unicode placeholders)
	pendingSGR bytes.Buffer
	hasPending bool

	// Buffer to reuse for parsing CSI parameters without heap allocation
	csiParamsBuf        [32]int
	pendingCsiParamsBuf [32]int
}

func NewRainbowTransformer(dst io.Writer, speedHz, freq float64, rows, cols int, redrawHz float64) *RainbowTransformer {
	t := &RainbowTransformer{
		dst:     dst,
		freq:    freq,
		done:    make(chan struct{}),
		scrRows: rows,
		scrCols: cols,
		cells:   make([]cell, rows*cols),
	}
	if rows == 0 || cols == 0 {
		t.scrRows, t.scrCols = 24, 80
		t.cells = make([]cell, 24*80)
	}
	if speedHz > 0 {
		period := time.Duration(float64(time.Second) / speedHz)
		t.ticker = time.NewTicker(period)
		go t.animate()
	}
	// Screen buffer redraw for static-content animation.
	// Disabled by default (redrawHz == 0) to avoid flicker with TUI apps like vim.
	if redrawHz > 0 {
		go t.animLoop(redrawHz)
	}
	return t
}

func (t *RainbowTransformer) Close() {
	t.closeOnce.Do(func() {
		if t.ticker != nil {
			t.ticker.Stop()
		}
		close(t.done)
	})
}

// Resize updates the tracked screen size while preserving visible cells.
func (t *RainbowTransformer) Resize(rows, cols int) {
	if rows <= 0 || cols <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if rows == t.scrRows && cols == t.scrCols {
		return
	}

	cells := make([]cell, rows*cols)
	copyRows := min(rows, t.scrRows)
	copyCols := min(cols, t.scrCols)
	for row := 0; row < copyRows; row++ {
		oldStart := row * t.scrCols
		newStart := row * cols
		copy(cells[newStart:newStart+copyCols], t.cells[oldStart:oldStart+copyCols])
	}

	t.scrRows = rows
	t.scrCols = cols
	t.cells = cells
	t.curRow = clamp(t.curRow, 0, rows-1)
	t.curCol = clamp(t.curCol, 0, cols-1)
	t.saveRow = clamp(t.saveRow, 0, rows-1)
	t.saveCol = clamp(t.saveCol, 0, cols-1)
}

// ─── animation goroutines ───────────────────────────────────────────────

func (t *RainbowTransformer) animate() {
	for {
		select {
		case <-t.ticker.C:
			t.phase.Add(1000) // +1 degree per tick
		case <-t.done:
			return
		}
	}
}

func (t *RainbowTransformer) getPhase() float64 {
	p := t.phase.Load()
	return float64(p%360000) / 1000.0
}

// animLoop periodically redraws the screen buffer when the child is idle.
func (t *RainbowTransformer) animLoop(redrawHz float64) {
	period := time.Duration(float64(time.Second) / redrawHz)
	tick := time.NewTicker(period)
	defer tick.Stop()

	for {
		select {
		case <-tick.C:
			// Require a longer idle period (3s) before redrawing,
			// so actively-edited TUI apps like vim don't flicker.
			t.mu.Lock()
			shouldRedraw := time.Since(t.idleSince) > 3*time.Second &&
				t.altScreen &&
				t.scrRows > 0 && t.scrCols > 0 &&
				t.hasAnyCell()

			if shouldRedraw {
				t.animRunning.Store(true)
				t.redrawLocked()
			} else {
				t.animRunning.Store(false)
			}
			t.mu.Unlock()
		case <-t.done:
			return
		}
	}
}

// redrawLocked re-renders the entire screen buffer with current rainbow hues.
// Expects t.mu to be held by the caller.
func (t *RainbowTransformer) redrawLocked() {
	if !t.hasAnyCell() {
		return
	}

	phase := t.getPhase()
	var buf bytes.Buffer

	// Save cursor position (DECSC).
	buf.WriteString("\x1b7")

	rows, cols := t.scrRows, t.scrCols
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			cell := t.cells[r*cols+c]
			if !cell.valid {
				continue
			}
			hue := phase + t.freq*(float64(r)*0.6+float64(c))
			buf.WriteString(fmt.Sprintf("\x1b[%d;%dH", r+1, c+1))
			isPlaceholder := isPlaceholder(cell.ch)
			if isPlaceholder && len(cell.fgColor) > 0 {
				buf.Write(cell.fgColor)
			} else if cell.ch != ' ' && !isPlaceholder {
				buf.WriteString(rainbowSeq(hue))
			}
			buf.WriteRune(cell.ch)
		}
	}

	// Restore cursor position (DECRC).
	buf.WriteString("\x1b8")

	_, _ = buf.WriteTo(t.dst)
}

func (t *RainbowTransformer) hasAnyCell() bool {
	for _, c := range t.cells {
		if c.valid {
			return true
		}
	}
	return false
}

// ─── main Write ─────────────────────────────────────────────────────────

func (t *RainbowTransformer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.idleSince = time.Now()
	t.animRunning.Store(false)

	t.writeBuf.Reset()
	out := &t.writeBuf
	phase := t.getPhase()

	for i := 0; i < len(p); i++ {
		b := p[i]

		// Finish any in-progress UTF-8 sequence first.
		if t.utfLen > 0 {
			t.utfBuf[t.utfPos] = b
			t.utfPos++
			if t.utfPos >= t.utfLen {
				r, _ := utf8.DecodeRune(t.utfBuf[:t.utfLen])
				t.emitText(out, phase, r)
				t.utfLen = 0
				t.utfPos = 0
			}
			continue
		}

		switch t.state {
		case stateText:
			t.handleTextByte(out, phase, b)
		case stateESC:
			t.escBuf.WriteByte(b)
			handled := true
			switch b {
			case '[':
				t.state = stateCSI
				handled = false
			case ']':
				t.flushPendingSGR(out)
				out.Write(t.escBuf.Bytes())
				t.state = stateOSC
				handled = false
			case 'P', '_': // DCS or APC – bypass directly to output (ST terminated)
				t.flushPendingSGR(out)
				out.Write(t.escBuf.Bytes())
				t.state = stateBypass
				handled = false
			case '7': // DECSC – save cursor
				t.saveRow, t.saveCol = t.curRow, t.curCol
			case '8': // DECRC – restore cursor
				t.curRow, t.curCol = t.saveRow, t.saveCol
			case '(', ')', '*', '+', '-', '.', '/', '%', '"', '#', ' ':
				// Prefix that expects one following byte to complete the escape.
				t.state = stateESCCollect
				handled = false
			case 'M': // RI – reverse index (scroll down)
				if t.curRow == 0 {
					t.scrollDown(1)
				} else {
					t.curRow--
				}
			case 'D': // IND – index (scroll up)
				if t.curRow >= t.scrRows-1 {
					t.scrollUp(1)
				} else {
					t.curRow++
				}
			default:
				// do nothing, handled is true
			}
			if handled {
				out.Write(t.escBuf.Bytes())
				t.state = stateText
			}

		case stateESCCollect:
			t.escBuf.WriteByte(b)
			out.Write(t.escBuf.Bytes())
			t.state = stateText

		case stateCSI:
			t.escBuf.WriteByte(b)
			if b >= 0x40 && b <= 0x7E {
				t.handleCSI(out, t.escBuf.Bytes(), b)
				t.state = stateText
			}

		case stateOSC:
			if b == '\x1b' {
				out.WriteByte('\x1b')
				t.state = stateESCInOSC
			} else if b == '\a' {
				out.WriteByte(b)
				t.state = stateText
			} else {
				out.WriteByte(b)
			}

		case stateESCInOSC:
			if b == '\\' {
				out.WriteByte('\\')
				t.state = stateText
			} else {
				out.WriteByte(b)
				t.state = stateOSC
			}

		case stateBypass:
			// Per VT510, DCS/APC strings can be terminated by ST (0x9C or ESC \),
			// CAN (0x18), or SUB (0x1A). Handle all of them to avoid unbounded
			// bypass on Windows where ConPTY may emit these terminators.
			if b == 0x9c || b == 0x18 || b == 0x1a {
				out.WriteByte(b)
				t.state = stateText
			} else if b == '\x1b' {
				out.WriteByte('\x1b')
				t.state = stateESCInBypass
			} else {
				out.WriteByte(b)
			}

		case stateESCInBypass:
			if b == '\\' {
				out.WriteByte('\\')
				t.state = stateText
			} else {
				out.WriteByte(b)
				t.state = stateBypass
			}
		}
	}

	_, err := out.WriteTo(t.dst)
	return len(p), err
}

// ─── text handling ──────────────────────────────────────────────────────

func (t *RainbowTransformer) handleTextByte(out *bytes.Buffer, phase float64, b byte) {
	if (b < 0x20 && b != '\x1b') || b == 0x7f {
		t.flushPendingSGR(out)
	}

	switch b {
	case '\n':
		if t.curRow >= t.scrRows-1 {
			t.scrollUp(1)
		} else {
			t.curRow++
		}
		t.curCol = 0
		// Write \r before \n because DISABLE_NEWLINE_AUTO_RETURN (set by
		// console.EnableVT on Windows) suppresses the implicit carriage return
		// that normally follows \n. Without \r, the terminal cursor stays at the
		// same column, causing subsequent characters to appear far right.
		out.WriteByte('\r')
		out.WriteByte(b)
	case '\r':
		t.curCol = 0
		out.WriteByte(b)
	case '\t':
		tab := 8 - (t.curCol % 8)
		for j := 0; j < tab; j++ {
			if t.curCol < t.scrCols {
				t.putCell(' ', nil)
				hue := phase + t.freq*(float64(t.curRow)*0.6+float64(t.curCol))
				out.WriteString(rainbowSeq(hue))
				out.WriteByte(' ')
				t.curCol++
			}
		}
	case '\x1b':
		t.escBuf.Reset()
		t.escBuf.WriteByte(b)
		t.state = stateESC
	case '\b':
		if t.curCol > 0 {
			t.curCol--
		}
		out.WriteByte(b)
	case '\x7f':
		out.WriteByte(b)
	default:
		if b < 0x20 {
			out.WriteByte(b)
			return
		}
		// UTF-8 multi-byte start?
		if b >= 0xC0 {
			switch {
			case b&0xF8 == 0xF0:
				t.utfLen = 4
			case b&0xF0 == 0xE0:
				t.utfLen = 3
			default:
				t.utfLen = 2
			}
			t.utfBuf[0] = b
			t.utfPos = 1
			return
		}
		// ASCII printable.
		t.emitText(out, phase, rune(b))
	}
}

func (t *RainbowTransformer) emitText(out *bytes.Buffer, phase float64, r rune) {
	if isZeroWidth(r) {
		out.WriteRune(r)
		return
	}

	if t.curCol >= t.scrCols {
		if t.curRow >= t.scrRows-1 {
			t.scrollUp(1)
		} else {
			t.curRow++
		}
		t.curCol = 0
	}
	isPlaceholder := isPlaceholder(r)

	var fg []byte
	if t.hasPending {
		if isPlaceholder {
			fg = bytes.Clone(t.pendingSGR.Bytes())
			out.Write(fg)
			t.pendingSGR.Reset()
			t.hasPending = false
		} else {
			t.flushPendingSGR(out)
		}
	}
	t.putCell(r, fg)

	if r != ' ' && !isPlaceholder {
		hue := phase + t.freq*(float64(t.curRow)*0.6+float64(t.curCol))
		out.WriteString(rainbowSeq(hue))
	}
	out.WriteRune(r)
	t.curCol += runeWidth(r)
}

// putCell stores a character in the screen buffer at (curRow, curCol).
func (t *RainbowTransformer) putCell(r rune, fg []byte) {
	if t.curRow < 0 || t.curRow >= t.scrRows || t.curCol < 0 || t.curCol >= t.scrCols {
		return
	}
	idx := t.curRow*t.scrCols + t.curCol
	t.cells[idx] = cell{ch: r, valid: true, fgColor: fg}
}

// ─── scroll / erase helpers ─────────────────────────────────────────────

func (t *RainbowTransformer) scrollUp(n int) {
	if n <= 0 || t.scrRows == 0 || t.scrCols == 0 {
		return
	}
	copy(t.cells, t.cells[n*t.scrCols:])
	clear := t.cells[(t.scrRows-n)*t.scrCols:]
	for i := range clear {
		clear[i] = cell{}
	}
}

func (t *RainbowTransformer) scrollDown(n int) {
	if n <= 0 || t.scrRows == 0 || t.scrCols == 0 {
		return
	}
	copy(t.cells[n*t.scrCols:], t.cells)
	clear := t.cells[:n*t.scrCols]
	for i := range clear {
		clear[i] = cell{}
	}
}

func (t *RainbowTransformer) eraseDisplay(mode int) {
	cols := t.scrCols
	switch mode {
	case 0: // cursor → end
		start := t.curRow*cols + t.curCol
		for i := start; i < len(t.cells); i++ {
			t.cells[i] = cell{}
		}
	case 1: // start → cursor
		end := t.curRow*cols + t.curCol + 1
		for i := 0; i < end && i < len(t.cells); i++ {
			t.cells[i] = cell{}
		}
	case 2: // all
		for i := range t.cells {
			t.cells[i] = cell{}
		}
	}
}

func (t *RainbowTransformer) eraseLine(mode int) {
	cols := t.scrCols
	start := t.curRow * cols
	switch mode {
	case 0: // cursor → end
		for i := start + t.curCol; i < start+cols && i < len(t.cells); i++ {
			t.cells[i] = cell{}
		}
	case 1: // start → cursor
		for i := start; i <= start+t.curCol && i < len(t.cells); i++ {
			t.cells[i] = cell{}
		}
	case 2: // entire line
		for i := start; i < start+cols && i < len(t.cells); i++ {
			t.cells[i] = cell{}
		}
	}
}

func (t *RainbowTransformer) insertLine(n int) {
	if n <= 0 {
		return
	}
	cols := t.scrCols
	rowStart := t.curRow * cols
	copy(t.cells[rowStart+n*cols:], t.cells[rowStart:])
	for i := 0; i < n*cols && rowStart+i < len(t.cells); i++ {
		t.cells[rowStart+i] = cell{}
	}
}

func (t *RainbowTransformer) deleteLine(n int) {
	if n <= 0 {
		return
	}
	cols := t.scrCols
	rowStart := t.curRow * cols
	copy(t.cells[rowStart:], t.cells[rowStart+n*cols:])
	clear := t.cells[len(t.cells)-n*cols:]
	for i := range clear {
		clear[i] = cell{}
	}
}

// ─── CSI handler ────────────────────────────────────────────────────────

func (t *RainbowTransformer) handleCSI(out *bytes.Buffer, seq []byte, final byte) {
	params := parseCSIParams(seq, t.csiParamsBuf[:])

	// Only flush SGR for erase/insert/delete CSI sequences (J, K, L, M) that clear screen cells,
	// preserving pending SGR across cursor moves (H, A, B, C, etc.) and DECSET/DECRST mode changes.
	if final == 'J' || final == 'K' || final == 'L' || final == 'M' {
		t.flushPendingSGR(out)
	}

	switch final {
	case 'A': // CUU – Cursor Up
		n := param(params, 0, 1)
		t.curRow = max(0, t.curRow-n)
		out.Write(seq)

	case 'B': // CUD – Cursor Down
		n := param(params, 0, 1)
		t.curRow = min(t.scrRows-1, t.curRow+n)
		out.Write(seq)

	case 'C': // CUF – Cursor Forward
		n := param(params, 0, 1)
		t.curCol = min(t.scrCols-1, t.curCol+n)
		out.Write(seq)

	case 'D': // CUB – Cursor Back
		n := param(params, 0, 1)
		t.curCol = max(0, t.curCol-n)
		out.Write(seq)

	case 'H', 'f': // CUP / HVP – Cursor Position
		r := param(params, 0, 1) - 1
		c := param(params, 1, 1) - 1
		t.curRow = clamp(r, 0, t.scrRows-1)
		t.curCol = clamp(c, 0, t.scrCols-1)
		out.Write(seq)

	case 'G': // CHA – Cursor Horizontal Absolute
		c := param(params, 0, 1) - 1
		t.curCol = clamp(c, 0, t.scrCols-1)
		out.Write(seq)

	case 'd': // VPA – Vertical Position Absolute
		r := param(params, 0, 1) - 1
		t.curRow = clamp(r, 0, t.scrRows-1)
		out.Write(seq)

	case 'E': // CNL – Cursor Next Line
		n := param(params, 0, 1)
		t.curRow = min(t.scrRows-1, t.curRow+n)
		t.curCol = 0
		out.Write(seq)

	case 'F': // CPL – Cursor Previous Line
		n := param(params, 0, 1)
		t.curRow = max(0, t.curRow-n)
		t.curCol = 0
		out.Write(seq)

	case 'J': // ED – Erase in Display
		mode := param(params, 0, 0)
		t.eraseDisplay(mode)
		out.Write(seq)

	case 'K': // EL – Erase in Line
		mode := param(params, 0, 0)
		t.eraseLine(mode)
		out.Write(seq)

	case 'L': // IL – Insert Line
		n := param(params, 0, 1)
		t.insertLine(n)
		out.Write(seq)

	case 'M': // DL – Delete Line
		n := param(params, 0, 1)
		t.deleteLine(n)
		out.Write(seq)

	case 'S': // SU – Scroll Up
		n := param(params, 0, 1)
		t.scrollUp(n)
		out.Write(seq)

	case 'T': // SD – Scroll Down
		n := param(params, 0, 1)
		t.scrollDown(n)
		out.Write(seq)

	case 'h': // DECSET – set mode
		seqStr := string(seq)
		if strings.Contains(seqStr, "?1049") || strings.Contains(seqStr, "?1047") {
			t.altScreen = true
			// Clear buffer when entering alt screen.
			for i := range t.cells {
				t.cells[i] = cell{}
			}
		}
		out.Write(seq)

	case 'l': // DECRST – reset mode
		seqStr := string(seq)
		if strings.Contains(seqStr, "?1049") || strings.Contains(seqStr, "?1047") {
			t.altScreen = false
			for i := range t.cells {
				t.cells[i] = cell{}
			}
		}
		out.Write(seq)

	case 'm': // SGR – Only defer/buffer foreground truecolor SGR sequences
		if isForegroundTruecolorSGR(params) {
			t.flushPendingSGR(out)
			t.pendingSGR.Write(seq)
			t.hasPending = true
		} else {
			t.flushPendingSGR(out)
			if len(params) == 0 {
				out.Write(seq)
			} else if filtered := filterSGRParams(params); filtered != "" {
				out.WriteString("\x1b[")
				out.WriteString(filtered)
				out.WriteByte('m')
			}
		}

	default:
		out.Write(seq)
	}
}

// ─── CSI parameter helpers ──────────────────────────────────────────────

func parseCSIParams(seq []byte, buf []int) []int {
	if len(seq) < 3 {
		return nil
	}
	body := seq[2 : len(seq)-1]
	if len(body) > 0 && (body[0] >= '<' && body[0] <= '?') {
		body = body[1:]
	}
	if len(body) == 0 {
		return nil
	}

	out := buf[:0]

	current := 0
	for _, b := range body {
		if b == ';' || b == ':' {
			out = append(out, current)
			current = 0
		} else if b >= '0' && b <= '9' {
			current = current*10 + int(b-'0')
		}
	}
	out = append(out, current)
	return out
}

func param(params []int, idx, def int) int {
	if idx < len(params) {
		v := params[idx]
		if v > 0 {
			return v
		}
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

// filterSGRParams removes color-related SGR parameters but keeps style ones.
func filterSGRParams(params []int) string {
	if len(params) == 0 {
		return ""
	}
	var kept []int
	i := 0
	for i < len(params) {
		p := params[i]
		switch {
		case p == 0 || (p >= 1 && p <= 9) || (p >= 21 && p <= 29) || (p >= 51 && p <= 59):
			kept = append(kept, p) // keep resets, styles (bold, dim, italic, underline, etc.), and their resets
		case p == 38 || p == 48:
			// Extended color: skip parameters (38;5;N or 38;2;R;G;B)
			i++
			if i < len(params) {
				mode := params[i]
				i++
				if mode == 5 && i < len(params) {
					i++ // skip palette index N
				} else if mode == 2 {
					i += 3 // skip R;G;B
				}
			}
			continue
		case p == 39 || p == 49 || (p >= 30 && p <= 37) || (p >= 40 && p <= 47) ||
			(p >= 90 && p <= 97) || (p >= 100 && p <= 107):
			// standard/bright foreground/background colors – strip
		default:
			kept = append(kept, p) // pass through unknown params
		}
		i++
	}
	if len(kept) == 0 {
		return ""
	}
	var sb strings.Builder
	for idx, v := range kept {
		if idx > 0 {
			sb.WriteByte(';')
		}
		sb.WriteString(strconv.Itoa(v))
	}
	return sb.String()
}

// runeWidth returns the terminal display width of a rune.
// CJK and fullwidth characters occupy 2 columns; most others occupy 1.
func runeWidth(r rune) int {
	if isZeroWidth(r) {
		return 0
	}
	if r >= 0x1100 &&
		(r <= 0x115F || r == 0x2329 || r == 0x232A ||
			(r >= 0x2E80 && r <= 0xA4CF) ||
			(r >= 0xAC00 && r <= 0xD7AF) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0xFE10 && r <= 0xFE19) ||
			(r >= 0xFE30 && r <= 0xFE6F) ||
			(r >= 0xFF01 && r <= 0xFF60) ||
			(r >= 0xFFE0 && r <= 0xFFE6) ||
			(r >= 0x1B000 && r <= 0x1B0FF) ||
			(r >= 0x1D000 && r <= 0x1F1FF) ||
			(r >= 0x20000 && r <= 0x2FFFF) ||
			(r >= 0x30000 && r <= 0x3FFFF)) {
		return 2
	}
	return 1
}

func (t *RainbowTransformer) flushPendingSGR(out *bytes.Buffer) {
	if !t.hasPending {
		return
	}
	params := parseCSIParams(t.pendingSGR.Bytes(), t.pendingCsiParamsBuf[:])
	filtered := filterSGRParams(params)
	if filtered != "" {
		out.WriteString("\x1b[")
		out.WriteString(filtered)
		out.WriteByte('m')
	}
	t.pendingSGR.Reset()
	t.hasPending = false
}

func isForegroundTruecolorSGR(params []int) bool {
	i := 0
	for i < len(params) {
		p := params[i]
		if p == 38 {
			if i+1 < len(params) && params[i+1] == 2 {
				return true
			}
		}
		if p == 38 || p == 48 {
			i++
			if i < len(params) {
				mode := params[i]
				i++
				if mode == 5 && i < len(params) {
					i++
				} else if mode == 2 {
					i += 3
				}
			}
			continue
		}
		i++
	}
	return false
}

func isZeroWidth(r rune) bool {
	return (r >= 0x0300 && r <= 0x036F) ||
		(r >= 0x1AB0 && r <= 0x1AFF) ||
		(r >= 0x1DC0 && r <= 0x1DFF) ||
		(r >= 0x20D0 && r <= 0x20FF) ||
		(r >= 0xFE20 && r <= 0xFE2F) ||
		(r >= 0xFE00 && r <= 0xFE0F) ||
		(r >= 0xE0100 && r <= 0xE01EF) ||
		(r >= 0x200B && r <= 0x200F) || // ZWSP, ZWNJ, ZWJ, LRM, RLM
		r == 0xFEFF // BOM
}

// isPlaceholder checks if a rune is the special Kitty image placeholder character.
// Kitty Graphics Protocol specifically uses U+10EEEE (IMAGE_PLACEHOLDER_CHAR)
// to anchor images, which completely avoids conflicts with Nerd Font icons.
// See: https://github.com/kovidgoyal/kitty/blob/master/kitty/data-types.h
func isPlaceholder(r rune) bool {
	return r == 0x10EEEE
}
