package main

import "testing"

func TestCursorSubagentParent(t *testing.T) {
	val := `{"name":"Neon US prod Firestore audit","subagentInfo":{"subagentType":3,"parentComposerId":"p-123"}}`
	n, p := cursorSubagentParent(val)
	if n != "Neon US prod Firestore audit" || p != "p-123" {
		t.Fatalf("got %q %q", n, p)
	}
	if _, p := cursorSubagentParent(`{"name":"top"}`); p != "" {
		t.Fatalf("parent %q", p)
	}
	if n, p := cursorSubagentParent(`not json`); n != "" || p != "" {
		t.Fatal("bad json")
	}
}
