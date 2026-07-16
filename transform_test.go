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
