package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

func TestBgOutputStripsNullBytes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bnul.output")
	if err := os.WriteFile(p, []byte("done 90\n\x00\x00\x00\x00objects 60\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	txt, _, err := bgOutputTail(p, 1<<10)
	if err != nil || strings.Contains(txt, "\x00") || !strings.Contains(txt, "objects 60") {
		t.Fatalf("tail = %q, %v", txt, err)
	}
}

func TestBgRedirectTargetsParsing(t *testing.T) {
	got := bgRedirectTargets(
		`cd /tmp/work/pr1335 && ( timeout 900 cursor-agent -p --trust --mode ask --output-format text "$(cat prompt2.md)" > cursor-neon-review-v2.txt 2> cursor-neon-review-v2.err; echo "exit $?" >> cursor-neon-review-v2.err )`,
		"/tmp/other",
	)
	want := []string{"/tmp/work/pr1335/cursor-neon-review-v2.txt", "/tmp/work/pr1335/cursor-neon-review-v2.err"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("cursor-agent redirect = %v, want %v", got, want)
	}

	got = bgRedirectTargets(
		"cd /tmp/work && O=inventory/out.txt; : > $O\nfor d in 1 2; do echo $d >> \"$O\"; done",
		"/tmp",
	)
	if len(got) != 1 || got[0] != "/tmp/work/inventory/out.txt" {
		t.Fatalf("var redirect = %v", got)
	}

	got = bgRedirectTargets(
		"cd /tmp/work && wc -l < diff.txt; echo 'a > b' >/dev/null 2>&1\ncat > script.sh <<'EOF'\necho hi > ignored.txt\nEOF\nbash script.sh > real.log 2>&1",
		"/tmp",
	)
	if len(got) != 1 || got[0] != "/tmp/work/real.log" {
		t.Fatalf("heredoc/quoted/stdin redirect = %v", got)
	}

	got = bgRedirectTargets("( cd /tmp/sub && cmd > a.log ) && cmd2 > b.log", "/tmp/base")
	if strings.Join(got, "|") != "/tmp/sub/a.log|/tmp/base/b.log" {
		t.Fatalf("subshell cd redirect = %v", got)
	}

	// Shell edge cases: quoted tilde, FD 3, multiline quoted '>', subshell var scope, unresolved var reset, dead false && branch.
	got = bgRedirectTargets(`cmd > "~/quoted.log"; cmd 3> fd3.log; false && cmd > dead.log; false && (cmd > dead2.log); echo 'multi
> notredir.log'; ( O=sub.log; cmd > $O ); O=first.log; O=$(mktemp); cmd > $O`, "/tmp/base")
	if strings.Join(got, "|") != "/tmp/base/~/quoted.log|/tmp/base/sub.log" {
		t.Fatalf("edge redirect = %v", got)
	}

	// Exponential variable expansion must be bounded and never blow up memory.
	bomb := "A=0123456789abcdef; B=$A$A; C=$B$B; D=$C$C; E=$D$D; F=$E$E; G=$F$F; H=$G$G; cmd > $H"
	if got := bgRedirectTargets(bomb, "/tmp/base"); len(got) != 0 {
		t.Fatalf("var bomb must be rejected, got %v", got)
	}
}

func TestBgTailSliceLongLineAndUTF8(t *testing.T) {
	// Long single line ending with \n must not be discarded when off > 0.
	got := bgTailSlice([]byte("abcdef\n"), 100)
	if got != "abcdef\n" {
		t.Fatalf("long single line = %q", got)
	}
	// Leading continuation bytes from mid-rune slice must be trimmed cleanly.
	runeBytes := []byte("éok")
	got = bgTailSlice(runeBytes[1:], 10)
	if got != "ok" {
		t.Fatalf("utf8 align = %q", got)
	}
}

func TestBgOutputRedirectFallbackAndSubagentFallback(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	oldRoots, oldGlob, oldHome, oldStore := bgTempRoots, taskOutputGlob, bgHomeDir, store
	bgTempRoots = func() []string { return []string{root} }
	taskOutputGlob = func() string { return filepath.Join(root, "claude-0", "*", "*", "tasks", "*.output") }
	bgHomeDir = func() (string, error) { return root, nil }
	store = NewStore()
	t.Cleanup(func() {
		bgTempRoots, taskOutputGlob, bgHomeDir, store = oldRoots, oldGlob, oldHome, oldStore
	})

	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(workDir, "review.txt")
	errFile := filepath.Join(workDir, "review.err")
	staleFile := filepath.Join(workDir, "stale.txt")
	secretDir := filepath.Join(root, ".ssh")
	_ = os.MkdirAll(secretDir, 0o700)
	_ = os.WriteFile(filepath.Join(secretDir, "id_rsa"), []byte("PRIVATE"), 0o600)
	_ = os.WriteFile(outFile, nil, 0o644)
	_ = os.WriteFile(errFile, nil, 0o644)
	_ = os.WriteFile(staleFile, []byte("yesterday output\n"), 0o644)
	oldTime := time.Now().Add(-time.Hour)
	_ = os.Chtimes(staleFile, oldTime, oldTime)

	projDir := filepath.Join(root, "proj")
	subDir := filepath.Join(projDir, "sess-r1", "subagents")
	_ = os.MkdirAll(subDir, 0o755)
	transcript := filepath.Join(projDir, "sess-r1.jsonl")
	tasksDir := filepath.Join(root, "claude-"+strconv.Itoa(os.Getuid()), "-w", "sess-r1", "tasks")
	_ = os.MkdirAll(tasksDir, 0o700)
	otherTasksDir := filepath.Join(root, "claude-"+strconv.Itoa(os.Getuid()), "-w", "sess-other", "tasks")
	_ = os.MkdirAll(otherTasksDir, 0o700)
	primaryOut := filepath.Join(tasksDir, "bredir1.output")
	_ = os.WriteFile(primaryOut, nil, 0o600)
	staleOut := filepath.Join(tasksDir, "bstale1.output")
	_ = os.WriteFile(staleOut, nil, 0o600)
	secOut := filepath.Join(tasksDir, "bsec1.output")
	_ = os.WriteFile(secOut, nil, 0o600)
	otherOut := filepath.Join(otherTasksDir, "bcross1.output")
	_ = os.WriteFile(otherOut, []byte("OTHER SESSION SECRET\n"), 0o600)
	escapeTarget := filepath.Join(workDir, "escaped.txt")
	_ = os.WriteFile(escapeTarget, []byte("ESCAPED\n"), 0o600)
	_ = os.Symlink(escapeTarget, filepath.Join(tasksDir, "bescape1.output"))
	_ = syscall.Mkfifo(filepath.Join(tasksDir, "bfifo1.output"), 0o600)

	subPath := filepath.Join(subDir, "agent-asub99.jsonl")
	_ = os.WriteFile(subPath, []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Subagent finished cleanly"}]}}`+"\n"), 0o644)
	subLinkPath := filepath.Join(subDir, "agent-asublink.jsonl")
	_ = os.WriteFile(subLinkPath, []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Linked subagent reply"}]}}`+"\n"), 0o644)
	_ = os.Symlink(subLinkPath, filepath.Join(tasksDir, "asublink.output"))

	ts := time.Now().UTC().Format(time.RFC3339Nano)
	lines := `{"type":"assistant","timestamp":"` + ts + `","cwd":` + strconv.Quote(workDir) + `,"message":{"role":"assistant","content":[` +
		`{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"cursor-agent -p > review.txt 2> review.err","run_in_background":true}},` +
		`{"type":"tool_use","id":"tu_2","name":"Bash","input":{"command":"cmd > stale.txt","run_in_background":true}},` +
		`{"type":"tool_use","id":"tu_3","name":"Bash","input":{"command":"cmd > ` + filepath.Join(secretDir, "id_rsa") + `","run_in_background":true}},` +
		`{"type":"tool_use","id":"tu_4","name":"Bash","input":{"command":"echo cross","run_in_background":true}}]}}` + "\n" +
		`{"type":"user","timestamp":"` + ts + `","cwd":` + strconv.Quote(workDir) + `,"message":{"role":"user","content":[` +
		`{"type":"tool_result","tool_use_id":"tu_1","content":"Command running in background with ID: bredir1. Output is being written to: ` + primaryOut + `"},` +
		`{"type":"tool_result","tool_use_id":"tu_2","content":"Command running in background with ID: bstale1. Output is being written to: ` + staleOut + `"},` +
		`{"type":"tool_result","tool_use_id":"tu_3","content":"Command running in background with ID: bsec1. Output is being written to: ` + secOut + `"},` +
		`{"type":"tool_result","tool_use_id":"tu_4","content":"Command running in background with ID: bcross1. Output is being written to: ` + otherOut + `"}]}}` + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "sess-r1", TranscriptPath: transcript, HasTranscript: true, Cwd: workDir, HasCwd: true, State: StateRunning, HasState: true})

	mux := http.NewServeMux()
	registerBgOutputRoute(mux)
	get := func(task string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/bg/output?session=claude:sess-r1&task="+task, nil))
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}

	// 1. Both primary and redirected files empty -> reports redirectedTo so UI explains why output is empty.
	code, m := get("bredir1")
	if code != 200 || m["text"] != "" {
		t.Fatalf("empty redirect: %d %+v", code, m)
	}
	if redirs, _ := m["redirectedTo"].([]any); len(redirs) != 2 || redirs[0] != "review.txt" || redirs[1] != "review.err" {
		t.Fatalf("redirectedTo = %+v", m["redirectedTo"])
	}

	// 2. Primary has only exit footer while redirected file has content -> serves redirected output + source.
	_ = os.WriteFile(primaryOut, []byte("\n[exited with code 0]\n"), 0o600)
	_ = os.WriteFile(outFile, []byte("Summary Verdicts: OK\n"), 0o644)
	code, m = get("bredir1")
	if code != 200 || !strings.Contains(m["text"].(string), "Summary Verdicts: OK") || m["source"] != "review.txt" {
		t.Fatalf("redirect fallback: %d %+v", code, m)
	}

	// 3. Stale file older than task start is never shown.
	code, m = get("bstale1")
	if code != 200 || m["text"] != "" || m["source"] != nil {
		t.Fatalf("stale redirect leaked: %d %+v", code, m)
	}

	// 4. Sensitive path is refused.
	code, m = get("bsec1")
	if code != 200 || m["text"] != "" || m["redirectedTo"] != nil {
		t.Fatalf("sensitive redirect leaked: %d %+v", code, m)
	}

	// 5. Missing /tmp symlink for async subagent falls back to subagents/agent-<task>.jsonl.
	code, m = get("asub99")
	if code != 200 || !strings.Contains(m["text"].(string), "Subagent finished cleanly") {
		t.Fatalf("subagent fallback: %d %+v", code, m)
	}

	// 6. Permitted subagent symlink works on GET output, while arbitrary symlink, FIFO, and cross-session metadata are refused.
	code, m = get("asublink")
	if code != 200 || !strings.Contains(m["text"].(string), "Linked subagent reply") {
		t.Fatalf("subagent symlink: %d %+v", code, m)
	}
	for _, bad := range []string{"bescape1", "bfifo1", "bcross1"} {
		code, m = get(bad)
		if code != 404 {
			t.Fatalf("task %s must be refused with 404, got %d %+v", bad, code, m)
		}
	}
	// Stop must also reject subagent symlink and cross-session output path.
	for _, bad := range []string{"asublink", "bescape1", "bcross1"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/bg/stop", strings.NewReader(`{"session":"claude:sess-r1","task":"`+bad+`"}`)))
		if rec.Code != 404 {
			t.Fatalf("stop %s must return 404, got %d %s", bad, rec.Code, rec.Body.String())
		}
	}
}
