package main

import (
	"os"
	"path/filepath"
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
