package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Synthetic transcripts only.

func noticeText(task, toolUse, summary, status string, interim bool) string {
	s := "<task-notification>\n<task-id>" + task + "</task-id>\n"
	if toolUse != "" {
		s += "<tool-use-id>" + toolUse + "</tool-use-id>\n"
	}
	s += "<status>" + status + "</status>\n<summary>" + summary + "</summary>\n"
	if interim {
		s += "<note>This agent stopped with background work of its own still running. It may resume.</note>\n"
	}
	return s + "</task-notification>"
}

func bgAgentParent(t *testing.T, recs ...any) (watchedRef, string) {
	t.Helper()
	home := childEnv(t)
	proj := filepath.Join(home, ".claude-work", "projects", "-w")
	parent := filepath.Join(proj, "p1.jsonl")
	sub := filepath.Join(proj, "p1", "subagents")
	_ = os.MkdirAll(sub, 0o755)
	launch := claudeRec("user", 3, map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "Async agent launched successfully."}}},
		map[string]any{"toolUseResult": map[string]any{"isAsync": true, "status": "async_launched", "agentId": "a1"}})
	all := append([]any{cUser(1, "Go"), cAsst(2, "m1", "tool_use", cToolUse("t1", "Agent", map[string]any{"description": "Audit", "prompt": "Read it"})), launch}, recs...)
	jsonl(t, parent, all...)
	jsonl(t, filepath.Join(sub, "agent-a1.jsonl"),
		claudeRec("user", 3, map[string]any{"role": "user", "content": "Read it"}, map[string]any{"isSidechain": true, "agentId": "a1"}),
		claudeRec("assistant", 45, map[string]any{"id": "s2", "role": "assistant", "model": "claude-haiku-5", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "Report"}}}, map[string]any{"isSidechain": true}))
	writeMeta(t, filepath.Join(sub, "agent-a1.meta.json"), map[string]any{"agentType": "general-purpose", "description": "Audit", "toolUseId": "t1", "requestShape": "background"})
	return watchedRef{ID: "claude:p1", Tool: ToolClaude, RawID: "p1", Path: parent, Cwd: "/w", Resolved: true}, parent
}

func TestChildBackgroundAgentRepeatNoticeEndsIt(t *testing.T) {
	interim := cUser(40, noticeText("a1", "t1", "Agent is waiting on its own background work", "completed", true))
	final := map[string]any{"type": "attachment", "timestamp": tsAt(50), "attachment": map[string]any{"type": "queued_command", "prompt": noticeText("a1", "", "Agent finished", "completed", false)}}
	ref, _ := bgAgentParent(t, interim, final)
	res, err := sessionChildren(ref)
	if err != nil {
		t.Fatal(err)
	}
	c := childByKey(t, res, "t1")
	if c.Status != "completed" || c.EndedAt != parseTimestamp(tsAt(50)) || !c.HasTranscript || !c.Background {
		t.Fatalf("a repeat notice that names only the task id must end the agent: %+v", c)
	}
}

func TestChildBackgroundAgentInterimNoticeKeepsItRunning(t *testing.T) {
	interim := cUser(40, noticeText("a1", "t1", "Agent is waiting on its own background work", "completed", true))
	ref, _ := bgAgentParent(t, interim)
	res, err := sessionChildren(ref)
	if err != nil {
		t.Fatal(err)
	}
	if c := childByKey(t, res, "t1"); c.Status != "running" || c.EndedAt != 0 {
		t.Fatalf("an interim notice is not the end: %+v", c)
	}
}

func TestRunningBgAsyncAgentWithoutFlagAndRepeatNotice(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_g","name":"Agent","input":{"prompt":"x","description":"Review"}}]}}
{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_g","content":[{"type":"text","text":"Async agent launched successfully. (note)\nagentId: a9f8e7 (internal ID)"}]}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(p)
	if len(got) != 1 || got[0].ID != "tu_g" || got[0].Task != "a9f8e7" || got[0].Label != "Review" || got[0].Tool != "Agent" {
		t.Fatalf("an async agent started without the flag must be a run: %+v", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"queue-operation","operation":"enqueue","timestamp":"` + nowTS() + `","content":` + strconv.Quote(noticeText("a9f8e7", "tu_g", "waiting", "completed", true)) + `}` + "\n")
	f.Close()
	if got := runningBg(p); len(got) != 1 {
		t.Fatalf("an interim notice must not end the run: %+v", got)
	}
	if _, ok := bgTaskDone(p, "a9f8e7"); ok {
		t.Fatal("an interim notice must not mark the task done")
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"queue-operation","operation":"enqueue","timestamp":"` + nowTS() + `","content":` + strconv.Quote(noticeText("a9f8e7", "", "Agent finished", "completed", false)) + `}` + "\n")
	f.Close()
	if got := runningBg(p); len(got) != 0 {
		t.Fatalf("the final notice names the task only and must end the run: %+v", got)
	}
	if d, ok := bgTaskDone(p, "a9f8e7"); !ok || d.Summary != "Agent finished" {
		t.Fatalf("done = %+v %v", d, ok)
	}
}

func TestRunningBgMovedCommandsAndBang(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	tool := func(id, cmd string) string {
		return `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"` + cmd + `","description":"` + cmd + `"}}]}}` + "\n"
	}
	res := func(id, text string) string {
		return `{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":` + strconv.Quote(text) + `}]}}` + "\n"
	}
	lines := tool("tu_1", "make a") + res("tu_1", "Command was moved to the background (ID: bmsg1) so that a message that arrived while it was running can reach you; it was not interrupted. Output is being written to: /private/tmp/claude-1/-w/s/tasks/bmsg1.output. You will be notified when it completes.") +
		tool("tu_2", "make b") + res("tu_2", "Command was moved to the background (ID: bslow2) after running for 180s. Output is being written to: /private/tmp/claude-1/-w/s/tasks/bslow2.output.") +
		tool("tu_3", "make c") + res("tu_3", "plain output") +
		`{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":"<bash-input>make deploy</bash-input>"}}` + "\n" +
		`{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":"<bash-stdout>Command did not complete within its 120s timeout and was moved to the background (ID: bbang3). Output is being written to: /private/tmp/claude-1/-w/s/tasks/bbang3.output.</bash-stdout><bash-stderr></bash-stderr>"}}` + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(p)
	tasks := map[string]string{}
	for _, r := range got {
		tasks[r.Task] = r.Label
	}
	if len(got) != 3 || tasks["bmsg1"] != "make a" || tasks["bslow2"] != "make b" || tasks["bbang3"] != "make deploy" {
		t.Fatalf("moved commands: %+v", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":` + strconv.Quote(noticeText("bbang3", "uuid:inner", "Background command \"make deploy\" completed (exit code 0)", "completed", false)) + `}}` + "\n")
	f.Close()
	got = runningBg(p)
	if len(got) != 2 {
		t.Fatalf("the notice of a ! command names a made-up tool-use id and must end it by task id: %+v", got)
	}
}

func TestRunningBgReplMovedTask(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_r","name":"REPL","input":{"code":"await sh('x')","description":"deploy"}}]}}
{"type":"user","timestamp":"` + nowTS() + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_r","content":"<log>$ x: moved to the background before it finished, so its result doesn't have the output. It went on as task bre1, writing to /private/tmp/claude-1/-w/s/tasks/bre1.output.</log>"}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runningBg(p); len(got) != 1 || got[0].Task != "bre1" {
		t.Fatalf("repl task: %+v", got)
	}
}

func TestBgRunsOfIncludesSubagentTranscripts(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "s1.jsonl")
	sub := filepath.Join(dir, "s1", "subagents")
	_ = os.MkdirAll(sub, 0o755)
	if err := os.WriteFile(parent, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","isSidechain":true,"timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_s","name":"Bash","input":{"command":"sleep 99","run_in_background":true}}]}}` + "\n" +
		`{"type":"user","isSidechain":true,"timestamp":"` + nowTS() + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_s","content":"Command running in background with ID: bsub1. Output is being written to: /tmp/x"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(sub, "agent-a1.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	got := bgRunsOf(parent)
	if len(got) != 1 || got[0].Task != "bsub1" {
		t.Fatalf("a subagent's background command must be listed: %+v", got)
	}
}

func TestBgOutputUnderTempRootsAndGoneState(t *testing.T) {
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	old, oldGlob := bgTempRoots, taskOutputGlob
	bgTempRoots = func() []string { return []string{root} }
	taskOutputGlob = func() string { return filepath.Join(t.TempDir(), "claude-0", "*", "*", "tasks", "*.output") }
	t.Cleanup(func() { bgTempRoots, taskOutputGlob = old, oldGlob })
	dir := filepath.Join(root, "claude-"+strconv.Itoa(os.Getuid()), "-w", "sess-9", "tasks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bok.output"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := bgOutputPath("claude:sess-9", "bok"); p == "" {
		t.Fatal("a file under a temp root is not found")
	}
	mux := http.NewServeMux()
	registerBgOutputRoute(mux)
	get := func(task string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/bg/output?session=claude:sess-9&task="+task, nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := get("bok"); code != 200 || !strings.Contains(body, "hello") {
		t.Fatalf("live output: %d %s", code, body)
	}
	if code, body := get("bgone"); code != 404 || !strings.Contains(body, `"gone":true`) || !strings.Contains(body, "no longer on disk") {
		t.Fatalf("a deleted output must say so: %d %s", code, body)
	}
	_ = os.Symlink(filepath.Join(root, "missing.jsonl"), filepath.Join(dir, "adead.output"))
	if code, body := get("adead"); code != 404 || !strings.Contains(body, `"gone":true`) {
		t.Fatalf("a dangling link must say gone: %d %s", code, body)
	}
}

func TestBgMovedWordingsAndGoneBangOutput(t *testing.T) {
	for _, txt := range []string{
		"Command was moved to the background (ID: b1). Output is being written to: /private/tmp/claude-1/-w/s/tasks/b1.output. You will be notified",
		"Command was moved to the background (ID: b1) after running for 180s. Output is being written to: /private/tmp/claude-1/-w/s/tasks/b1.output.",
		"Command was moved to the background (ID: b1) so that a message that arrived while it was running can reach you; it was not interrupted. Output is being written to: /private/tmp/claude-1/-w/s/tasks/b1.output. You will",
	} {
		m := reBgMoved.FindStringSubmatch(txt)
		if m == nil || m[1] != "b1" || m[2] != "/private/tmp/claude-1/-w/s/tasks/b1.output" {
			t.Fatalf("reBgMoved missed %q: %v", txt, m)
		}
	}
	_, out := bgFixture(t)
	setBgNow(t, 130)
	path := filepath.Join(t.TempDir(), "gone.jsonl")
	jsonl(t, path, cUser(1, "Go"), cUser(3, "<bash-input>make</bash-input>"), bgMoved(123, out))
	res, err := watchedItemsFor(refFor("claude:gone", path, ToolClaude), -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if b := userCmds(res.Items); len(b) != 1 || b[0].Output != bgGoneText {
		t.Fatalf("a deleted output file must show the gone text: %+v", b)
	}
}
