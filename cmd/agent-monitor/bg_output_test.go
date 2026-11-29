package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBgOutputFindsTaskFileAndRefusesTraversal(t *testing.T) {
	base := t.TempDir()
	old := taskOutputGlob
	taskOutputGlob = func() string { return filepath.Join(base, "*", "*", "tasks", "*.output") }
	t.Cleanup(func() { taskOutputGlob = old })
	dir := filepath.Join(base, "-Users-x", "sess-1", "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "b123.output"), []byte("building\n\x1b[32mok\x1b[0m done\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "a9.output"), []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Reading the files"},{"type":"tool_use","name":"Bash","input":{"description":"run tests"}}]}}`+"\n"), 0o644)
	p := bgOutputPath("claude:sess-1", "b123")
	if p == "" {
		t.Fatal("no path for a real task")
	}
	txt, _, err := bgOutputTail(p, 1<<10)
	if err != nil || !strings.Contains(txt, "ok done") || strings.Contains(txt, "\x1b") {
		t.Fatalf("tail = %q, %v", txt, err)
	}
	txt, _, _ = bgOutputTail(bgOutputPath("claude:sess-1", "a9"), 1<<10)
	if !strings.Contains(txt, "Reading the files") || !strings.Contains(txt, "→ Bash run tests") {
		t.Fatalf("agent tail = %q", txt)
	}
	for _, bad := range [][2]string{{"claude:../x", "b123"}, {"claude:sess-1", "../b123"}, {"claude:*", "b123"}} {
		if bgOutputPath(bad[0], bad[1]) != "" {
			t.Fatalf("%v gave a path", bad)
		}
	}
}
