package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunningBgTracksStartAndFinish(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	start := `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_a","name":"Bash","input":{"command":"sleep 99","description":"Wait for build","run_in_background":true}},{"type":"tool_use","id":"tu_b","name":"Bash","input":{"command":"make","run_in_background":true}}]}}` + "\n"
	if err := os.WriteFile(p, []byte(start), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(p)
	if len(got) != 2 || got[0].Label != "Wait for build" {
		t.Fatalf("after start: %+v", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"queue-operation","operation":"enqueue","content":"<task-notification> <task-id>x</task-id> <tool-use-id>tu_a</tool-use-id> <status>completed</status></task-notification>"}` + "\n")
	f.WriteString(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_b","is_error":true,"content":"denied"}]}}` + "\n")
	f.WriteString(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"partial`)
	f.Close()
	if got := runningBg(p); len(got) != 0 {
		t.Fatalf("after finish: %+v", got)
	}
}

func TestRunningBgDropsStoppedTask(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	lines := `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_s","name":"Bash","input":{"command":"sleep 600","run_in_background":true}},{"type":"tool_use","id":"tu_g","name":"Agent","input":{"prompt":"x","description":"Review","run_in_background":true}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_s","content":"Command running in background with ID: b123abc. Output is being written to: /tmp/x"},{"type":"tool_result","tool_use_id":"tu_g","content":[{"type":"text","text":"Async agent launched successfully. (note)\nagentId: a9f8e7 (internal ID)"}]}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_x","content":"{\"message\":\"Successfully stopped task: b123abc (sleep 600)\",\"task_id\":\"b123abc\"}"}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(p)
	if len(got) != 1 || got[0].ID != "tu_g" {
		t.Fatalf("after stop: %+v", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_y","content":"{\"message\":\"Successfully stopped task: a9f8e7\",\"task_id\":\"a9f8e7\"}"}]}}` + "\n")
	f.Close()
	if got := runningBg(p); len(got) != 0 {
		t.Fatalf("after agent stop: %+v", got)
	}
}

// nowTS keeps starts inside bgMaxAge whenever the test runs.
func nowTS() string { return time.Now().UTC().Format(time.RFC3339) }

func TestRunningBgIgnoresAPIRequestReplay(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	start := `{"type":"assistant","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_a","name":"Bash","input":{"command":"sleep 9","run_in_background":true}}]}}` + "\n"
	done := `{"type":"queue-operation","operation":"enqueue","content":"<task-notification>\n<tool-use-id>tu_a</tool-use-id>\n<status>completed</status></task-notification>"}` + "\n"
	replay := `{"type":"api-request-blob","timestamp":"` + nowTS() + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_a","name":"Bash","input":{"command":"sleep 9","run_in_background":true}}]}}` + "\n"
	if err := os.WriteFile(p, []byte(start+done+replay), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runningBg(p); len(got) != 0 {
		t.Fatalf("a replayed start reopened a finished task: %+v", got)
	}
}

func TestBgEndedOnlyForLongFreshTasks(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ts := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	lines := `{"type":"assistant","timestamp":"` + ts(-3*time.Minute) + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_long","name":"Bash","input":{"command":"make","description":"Build all","run_in_background":true}}]}}
{"type":"assistant","timestamp":"` + ts(-10*time.Second) + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_short","name":"Bash","input":{"command":"ls","run_in_background":true}}]}}
`
	note := func(id, status string) string {
		return `{"type":"queue-operation","operation":"enqueue","timestamp":"` + ts(0) + `","content":"<task-notification>\n<tool-use-id>` + id + `</tool-use-id>\n<status>` + status + `</status>\n<summary>Build all failed with exit code 2</summary>\n</task-notification>"}` + "\n"
	}
	os.WriteFile(p, []byte(lines+note("tu_long", "failed")+note("tu_long", "failed")+note("tu_short", "completed")), 0o644)
	runningBg(p)
	got := takeBgEnded(p)
	if len(got) != 1 || got[0].Run.Label != "Build all" || got[0].Status != "failed" || got[0].Summary != "Build all failed with exit code 2" {
		t.Fatalf("ended = %+v", got)
	}
	if again := takeBgEnded(p); len(again) != 0 {
		t.Fatalf("a second take returned %+v", again)
	}
}

func TestBgTaskDoneRecordsStatus(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	lines := `{"type":"assistant","timestamp":"` + ts + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_a","name":"Bash","input":{"command":"make","run_in_background":true}}]}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_a","content":"Command running in background with ID: bk1"}]}}
`
	os.WriteFile(p, []byte(lines), 0o644)
	if _, ok := bgTaskDone(p, "bk1"); ok {
		t.Fatal("a running task reads as done")
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"queue-operation","timestamp":"` + ts + `","content":"<task-notification>\n<task-id>bk1</task-id>\n<tool-use-id>tu_a</tool-use-id>\n<status>failed</status>\n<summary>make failed with exit code 144</summary>\n</task-notification>"}` + "\n")
	f.Close()
	d, ok := bgTaskDone(p, "bk1")
	if !ok || d.Status != "failed" || d.Summary != "make failed with exit code 144" {
		t.Fatalf("done = %+v %v", d, ok)
	}
}

func TestRunningBgVirtualToolUseResult(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ts := nowTS()
	lines := `{"type":"assistant","timestamp":"` + ts + `","cwd":"/tmp/w","message":{"role":"assistant","content":[{"type":"tool_use","id":"repl_1","name":"Bash","input":{"command":"rg foo > out.txt","timeout":240000}}]}}
{"type":"user","timestamp":"` + ts + `","cwd":"/tmp/w","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"repl_1","content":"","is_error":false}]},"toolUseResult":{"backgroundTaskId":"bdtud4xly","backgroundOutputPath":"/private/tmp/claude-1/-w/s/tasks/bdtud4xly.output"}}
{"type":"assistant","timestamp":"` + ts + `","cwd":"/tmp/w","message":{"role":"assistant","content":[{"type":"tool_use","id":"repl_2","name":"Agent","input":{"description":"Security review","prompt":"Check auth"}}]}}
{"type":"user","timestamp":"` + ts + `","cwd":"/tmp/w","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"repl_2","content":"","is_error":false}]},"toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"a22c399896c312f36","description":"Security review"}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(p)
	if len(got) != 2 {
		t.Fatalf("virtual launches = %+v", got)
	}
	byTask := map[string]BgRun{}
	for _, r := range got {
		byTask[r.Task] = r
	}
	if byTask["bdtud4xly"].Tool != "Bash" || byTask["a22c399896c312f36"].Tool != "Agent" || byTask["a22c399896c312f36"].Label != "Security review" {
		t.Fatalf("unexpected runs: %+v", byTask)
	}
	meta := bgTaskMeta(p, "bdtud4xly")
	if meta.Command != "rg foo > out.txt" || meta.Cwd != "/tmp/w" || !strings.HasSuffix(meta.OutputPath, "bdtud4xly.output") {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestRunningBgQueuedCommandAndBlockArrayNotifications(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ts := nowTS()
	lines := `{"type":"assistant","timestamp":"` + ts + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"sleep 10","run_in_background":true}},{"type":"tool_use","id":"tu_2","name":"Bash","input":{"command":"sleep 20","run_in_background":true}}]}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"Command running in background with ID: bq1"},{"type":"tool_result","tool_use_id":"tu_2","content":"Command running in background with ID: bq2"}]}}
{"type":"attachment","timestamp":"` + ts + `","attachment":{"type":"prompt_snapshot","systemPrompt":["<task-notification><task-id>bq1</task-id><tool-use-id>tu_1</tool-use-id><status>completed</status></task-notification>"]}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_other","content":"<task-notification><task-id>bq1</task-id><tool-use-id>tu_1</tool-use-id><status>completed</status></task-notification>"}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runningBg(p); len(got) != 2 {
		t.Fatalf("prompt_snapshot or tool_result must not end tasks: %+v", got)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"attachment","timestamp":"` + ts + `","attachment":{"type":"queued_command","prompt":"<task-notification>\n<task-id>bq1</task-id>\n<tool-use-id>tu_1</tool-use-id>\n<status>completed</status>\n<summary>bq1 ok</summary>\n</task-notification>"}}` + "\n")
	f.WriteString(`{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"text","text":"<task-notification>\n<task-id>bq2</task-id>\n<tool-use-id>tu_2</tool-use-id>\n<status>failed</status>\n<summary>bq2 failed</summary>\n</task-notification>"}]}}` + "\n")
	f.Close()
	if got := runningBg(p); len(got) != 0 {
		t.Fatalf("queued_command and user block array must end tasks: %+v", got)
	}
	if d, ok := bgTaskDone(p, "bq1"); !ok || d.Status != "completed" || d.Summary != "bq1 ok" {
		t.Fatalf("bq1 done = %+v %v", d, ok)
	}
	if d, ok := bgTaskDone(p, "bq2"); !ok || d.Status != "failed" || d.Summary != "bq2 failed" {
		t.Fatalf("bq2 done = %+v %v", d, ok)
	}
}

func TestRunningBgTaskStatusAndSiblingFinish(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "s1.jsonl")
	sub := filepath.Join(dir, "s1", "subagents")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	ts := nowTS()
	statusLine := `{"type":"attachment","timestamp":"` + ts + `","cwd":"/tmp/work","attachment":{"type":"task_status","taskId":"bstat1","taskType":"local_bash","description":"Tail recovery","status":"running","outputFilePath":"/private/tmp/claude-1/-w/s1/tasks/bstat1.output","shell":{"command":"run > log.txt","kind":"bash","toolUseId":"tu_stat"}}}` + "\n"
	if err := os.WriteFile(parent, []byte(statusLine), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runningBg(parent)
	if len(got) != 1 || got[0].Task != "bstat1" || got[0].Label != "Tail recovery" {
		t.Fatalf("task_status recovery = %+v", got)
	}
	if m := bgTaskMeta(parent, "bstat1"); m.Command != "run > log.txt" || m.Cwd != "/tmp/work" {
		t.Fatalf("task_status meta = %+v", m)
	}
	subLine := `{"type":"assistant","isSidechain":true,"timestamp":"` + ts + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_sub","name":"Bash","input":{"command":"echo hi","run_in_background":true}}]}}` + "\n" +
		`{"type":"user","isSidechain":true,"timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_sub","content":"Command running in background with ID: bsubdone"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(sub, "agent-a1.jsonl"), []byte(subLine), 0o644); err != nil {
		t.Fatal(err)
	}
	// Finish bsubdone in parent only, and finish bstat1 via task_status; neither should remain open.
	f, _ := os.OpenFile(parent, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"queue-operation","operation":"enqueue","timestamp":"` + ts + `","content":"<task-notification><task-id>bsubdone</task-id><tool-use-id>tu_sub</tool-use-id><status>completed</status></task-notification>"}` + "\n")
	f.WriteString(`{"type":"attachment","timestamp":"` + ts + `","attachment":{"type":"task_status","taskId":"bstat1","status":"queued","description":"Non-terminal must not close"}}` + "\n")
	f.Close()
	if got := bgRunsOf(parent); len(got) != 1 || got[0].Task != "bstat1" {
		t.Fatalf("non-terminal status closed running task: %+v", got)
	}
	f, _ = os.OpenFile(parent, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"type":"attachment","timestamp":"` + ts + `","attachment":{"type":"task_status","taskId":"bstat1","status":"completed","description":"Tail recovery"}}` + "\n")
	f.WriteString(`{"type":"attachment","timestamp":"` + ts + `","cwd":"/tmp/stale","attachment":{"type":"task_status","taskId":"bstat1","taskType":"local_bash","description":"Stale","status":"running","outputFilePath":"/private/tmp/claude-1/-w/s1/tasks/bstat1.output","shell":{"command":"wrong > bad.txt","kind":"bash","toolUseId":"tu_stat"}}}` + "\n")
	f.Close()
	if got := bgRunsOf(parent); len(got) != 0 {
		t.Fatalf("completed tasks must stay closed: %+v", got)
	}
	if m := bgTaskMeta(parent, "bstat1"); m.Command != "run > log.txt" || m.Cwd != "/tmp/work" {
		t.Fatalf("stale running status overwrote metadata: %+v", m)
	}
}

func TestRunningBgRejectsQuotedOrIncompleteUserNotification(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	ts := nowTS()
	lines := `{"type":"assistant","timestamp":"` + ts + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"sleep 30","run_in_background":true}}]}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"Command running in background with ID: bqkeep"}]}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":"Why did this say <task-notification><task-id>bqkeep</task-id><status>completed</status></task-notification>?"}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":"<task-notification><task-id>bqkeep</task-id><status>completed</status>"}}
{"type":"user","timestamp":"` + ts + `","message":{"role":"user","content":"<task-notification><task-id>bqkeep</task-id></task-notification>"}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runningBg(p); len(got) != 1 || got[0].Task != "bqkeep" {
		t.Fatalf("quoted or incomplete notification falsely ended task: %+v", got)
	}
}
