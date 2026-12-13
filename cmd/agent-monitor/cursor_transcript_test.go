package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCursorTranscriptItems(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-transcripts", "abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "abc.jsonl")
	body := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Wednesday, Nov 18, 2026, 11:55 AM (UTC+5:30)</timestamp>\n<user_query>\nfix the bug\n</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"<think>look first</think>Reading it."},{"type":"tool_use","name":"Read","input":{"path":"/x/a.go"}},{"type":"tool_use","name":"StrReplace","input":{"path":"/x/a.go"}}]}}
{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Shell","input":{"command":"go test ./..."}}]}}
{"type":"turn_ended","status":"success"}
{"role":"user","message":{"content":[{"type":"text","text":"<user_info>OS Version: darwin</user_info>"}]}}
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isCursorTranscript(path) {
		t.Fatal("path not seen as a transcript")
	}
	items, runs, err := cursorTranscriptItems("cursor:abc", path)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Prompt != "fix the bug" || runs[0].Status != "completed" || runs[0].StartedAt != 1794983100000 {
		t.Fatalf("runs %+v", runs[0])
	}
	want := []string{"user", "reasoning", "agent", "other", "fileChange", "command"}
	if len(items) != len(want) {
		t.Fatalf("got %d items, want %d", len(items), len(want))
	}
	for i, k := range want {
		if items[i].Kind != k || items[i].RunID != runs[0].ID || items[i].Status != "completed" {
			t.Fatalf("item %d = %+v, want kind %s", i, items[i], k)
		}
	}
	if f := items[4].Files; len(f) != 1 || f[0].Path != "/x/a.go" || f[0].Kind != "update" {
		t.Fatalf("edit files %+v", f)
	}
	if items[5].Command != "go test ./..." {
		t.Fatalf("command %q", items[5].Command)
	}
}

func TestCursorTranscriptTurnStatus(t *testing.T) {
	user := `{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nq\n</user_query>"}]}}` + "\n"
	for _, c := range []struct{ end, status, errText string }{
		{`{"type":"turn_ended","status":"success"}`, "completed", ""},
		{`{"type":"turn_ended"}`, "completed", ""},
		{`{"type":"turn_ended","status":"error","error":"rate limit hit"}`, "failed", "rate limit hit"},
		{`{"type":"turn_ended","status":"aborted"}`, "interrupted", ""},
		{``, "completed", ""},
	} {
		body := user + c.end + "\n" + user
		_, runs := cursorTranscriptBuild("cursor:x", bufio.NewScanner(strings.NewReader(body)), 0)
		if len(runs) != 2 || runs[0].Status != c.status {
			t.Fatalf("%q: runs %+v", c.end, runs)
		}
		items, runs := cursorTranscriptBuild("cursor:x", bufio.NewScanner(strings.NewReader(user+c.end+"\n")), 5)
		var errText string
		for _, it := range items {
			if it.Kind == "error" {
				errText = it.Text
			}
		}
		if errText != c.errText || (c.end == "" && runs[0].Status != "running") || (c.end != "" && runs[0].EndedAt == 0) {
			t.Fatalf("%q: err %q runs %+v", c.end, errText, runs[0])
		}
	}
}
