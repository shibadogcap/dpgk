package main

import (
	"bytes"
	"io"
	"testing"
	"time"
)

func TestRainbowTransformerResize(t *testing.T) {
	var dst bytes.Buffer
	transform := NewRainbowTransformer(&dst, 0, 20, 1, 3, 0)
	defer transform.Close()

	if _, err := transform.Write([]byte("ab")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	transform.Resize(1, 5)

	if _, err := transform.Write([]byte("cd")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	if transform.scrRows != 1 || transform.scrCols != 5 {
		t.Fatalf("screen size = %dx%d, want 1x5", transform.scrRows, transform.scrCols)
	}
	if got := string([]rune{
		transform.cells[0].ch,
		transform.cells[1].ch,
		transform.cells[2].ch,
		transform.cells[3].ch,
	}); got != "abcd" {
		t.Fatalf("screen contents = %q, want %q", got, "abcd")
	}

	transform.Resize(2, 2)

	if transform.scrRows != 2 || transform.scrCols != 2 {
		t.Fatalf("screen size = %dx%d, want 2x2", transform.scrRows, transform.scrCols)
	}
	if len(transform.cells) != 4 {
		t.Fatalf("screen buffer length = %d, want 4", len(transform.cells))
	}
	if transform.cells[0].ch != 'a' || transform.cells[1].ch != 'b' {
		t.Fatalf("preserved row = %q%q, want %q", transform.cells[0].ch, transform.cells[1].ch, "ab")
	}
	if transform.curRow != 0 || transform.curCol != 1 {
		t.Fatalf("cursor = (%d, %d), want (0, 1)", transform.curRow, transform.curCol)
	}
}

func TestRainbowTransformerResizeDuringRedraw(t *testing.T) {
	transform := NewRainbowTransformer(io.Discard, 0, 20, 1, 1, 0)
	transform.altScreen = true
	transform.idleSince = time.Now().Add(-4 * time.Second)
	transform.cells[0] = cell{ch: 'a', valid: true}

	done := make(chan struct{})
	go func() {
		transform.animLoop(1000)
		close(done)
	}()

	deadline := time.Now().Add(10 * time.Millisecond)
	for time.Now().Before(deadline) {
		transform.Resize(1, 1)
		transform.Resize(2, 2)
	}

	transform.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("animLoop did not stop")
	}
}

func TestRainbowTransformerBypassSequences(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "Sixel (DCS) bypass",
			input: "abc\x1bP1;2;3#0;2;0;0;0#1;2;100;100;100~~~\x1b\\def",
			// "abc" and "def" are rainbowified (wrapped with color sequences).
			// The Sixel sequence "\x1bP...~~~\x1b\\" must be bypassed exactly as-is without any rainbow colors inserted.
		},
		{
			name:  "Kitty Graphics (APC) bypass",
			input: "xyz\x1b_Gi=1,a=d,q=1,f=24;aGVsbG8=\x1b\\abc",
		},
		{
			name:  "iTerm2 Image (OSC) streaming bypass",
			input: "foo\x1b]1337;File=inline=1:c29tZSBkYXRh\a-bar-\x1b]1337;File=inline=1:c29tZSBkYXRh\x1b\\baz",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var dst bytes.Buffer
			// Create transformer with freq=0 to disable spatial color changes, keeping comparison simple.
			transform := NewRainbowTransformer(&dst, 0, 0, 24, 80, 0)
			defer transform.Close()

			_, err := transform.Write([]byte(tc.input))
			if err != nil {
				t.Fatalf("Write() error = %v", err)
			}

			got := dst.String()
			stripped := stripRainbow(got)
			if stripped != tc.input {
				t.Errorf("got stripped %q, want %q\n(Original output: %q)", stripped, tc.input, got)
			}
		})
	}
}

func stripRainbow(s string) string {
	var res []byte
	for i := 0; i < len(s); i++ {
		if i+2 < len(s) && s[i] == '\x1b' && s[i+1] == '[' {
			end := i + 2
			for end < len(s) && s[end] != 'm' {
				end++
			}
			if end < len(s) && s[end] == 'm' {
				content := s[i+2 : end]
				isSGR := true
				for _, c := range content {
					if !((c >= '0' && c <= '9') || c == ';') {
						isSGR = false
						break
					}
				}
				if isSGR {
					i = end
					continue
				}
			}
		}
		res = append(res, s[i])
	}
	return string(res)
}

func TestRainbowTransformerSGROverwrite(t *testing.T) {
	var dst bytes.Buffer
	// We want to test if writing pending foreground truecolor SGR followed by standard SGR
	// causes the standard SGR params to be overwritten.
	transform := NewRainbowTransformer(&dst, 0, 0, 24, 80, 0)
	defer transform.Close()

	_, err := transform.Write([]byte("\x1b[38;2;255;0;0m"))
	if err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	// Write standard SGR with style parameters. This will cause flushPendingSGR to be called in handleCSI.
	// Since flushPendingSGR parses pendingSGR, it overwrites t.csiParamsBuf.
	// We must check if the style attribute (\x1b[1m) is correctly preserved.
	_, err = transform.Write([]byte("\x1b[1;31m"))
	if err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	got := dst.String()
	if !bytes.Contains([]byte(got), []byte("\x1b[1m")) {
		t.Errorf("Expected output to contain style reset \\x1b[1m, but got: %q", got)
	}
}

func TestParseCSIParams(t *testing.T) {
	tests := []struct {
		seq  string
		want []int
	}{
		{seq: "\x1b[38;2;255;0;0m", want: []int{38, 2, 255, 0, 0}},
		{seq: "\x1b[?1049h", want: []int{1049}},
		{seq: "\x1b[1;31m", want: []int{1, 31}},
		{seq: "\x1b[38:2::255:0:0m", want: []int{38, 2, 0, 255, 0, 0}},
	}

	for _, tc := range tests {
		var buf [32]int
		got := parseCSIParams([]byte(tc.seq), buf[:])
		if len(got) != len(tc.want) {
			t.Errorf("parseCSIParams(%q) length got %d, want %d (got: %v, want: %v)", tc.seq, len(got), len(tc.want), got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("parseCSIParams(%q) got %v, want %v", tc.seq, got, tc.want)
				break
			}
		}
	}
}


