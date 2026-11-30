package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

func TestBgStopEndsTheCommandThatHoldsTheFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "b1.output")
	out, err := os.Create(f)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "sleep 30; echo late")
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if n, _ := bgStop(f); n == 0 {
		cmd.Process.Kill()
		t.Fatal("bgStop found no process")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the command still runs after a stop")
	}
	if b, _ := os.ReadFile(f); strings.Contains(string(b), "late") {
		t.Fatal("the command finished instead of stopping")
	}
}

func TestBgOutputAgentLongLinesAndHandback(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a1.output")
	big := strings.Repeat("x", 200<<10)
	lines := []string{
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"gh api repos/x"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + big + `"}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"SubagentHandback","input":{"message":"Findings: the sidebar groups by project."}}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	txt, _, err := bgOutputTail(p, 24<<10)
	if err != nil || !strings.Contains(txt, "→ Bash gh api repos/x") || !strings.Contains(txt, "Findings: the sidebar groups by project.") {
		t.Fatalf("agent tail = %q, %v", txt, err)
	}
}
