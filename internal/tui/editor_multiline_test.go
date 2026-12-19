package tui

import "testing"

func TestEditorMultilineUpDown(t *testing.T) {
	e := NewEditor(nil)
	e.SetValue("one\ntwo\nthree")
	if line, col := e.CursorLineCol(); line != 2 || col != 5 {
		t.Fatalf("initial cursor = (%d,%d), want (2,5)", line, col)
	}
	e.Handle(Key{Type: KeyUp})
	if line, col := e.CursorLineCol(); line != 1 || col != 3 {
		t.Fatalf("after Up cursor = (%d,%d), want (1,3)", line, col)
	}
	if e.Value() != "one\ntwo\nthree" {
		t.Fatalf("Up changed the text to %q", e.Value())
	}
	e.Handle(Key{Type: KeyUp})
	if line, col := e.CursorLineCol(); line != 0 || col != 3 {
		t.Fatalf("after second Up cursor = (%d,%d), want (0,3)", line, col)
	}
	e.Handle(Key{Type: KeyDown})
	e.Handle(Key{Type: KeyDown})
	if line, col := e.CursorLineCol(); line != 2 || col != 3 {
		t.Fatalf("after Down Down cursor = (%d,%d), want (2,3)", line, col)
	}
	if e.Value() != "one\ntwo\nthree" {
		t.Fatalf("Down changed the text to %q", e.Value())
	}
}

func TestEditorSingleLineStillUsesHistory(t *testing.T) {
	e := NewEditor([]string{"first", "second"})
	e.Handle(Key{Type: KeyUp})
	if e.Value() != "second" {
		t.Fatalf("history previous = %q, want second", e.Value())
	}
	e.Handle(Key{Type: KeyUp})
	if e.Value() != "first" {
		t.Fatalf("history previous = %q, want first", e.Value())
	}
	e.Handle(Key{Type: KeyDown})
	if e.Value() != "second" {
		t.Fatalf("history next = %q, want second", e.Value())
	}
}
