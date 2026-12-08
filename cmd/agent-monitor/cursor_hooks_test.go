package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Payload shapes follow the Cursor hooks documentation; tool_input keys other than command are assumed.
func cursorPre(tool string, input map[string]any, extra map[string]any) map[string]any {
	m := map[string]any{"hook_event_name": "preToolUse", "conversation_id": "c1", "tool_name": tool, "tool_input": input,
		"tool_use_id": "tu1", "cwd": "/w", "workspace_roots": []string{"/w"}, "cursor_version": "2026.11.22-e9042b2"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func cursorHome(t *testing.T, cfg string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if cfg != "" {
		_ = os.MkdirAll(filepath.Join(home, ".cursor"), 0o755)
		_ = os.WriteFile(filepath.Join(home, ".cursor", "cli-config.json"), []byte(cfg), 0o644)
	}
}

func TestCursorPreToolUseWriteCard(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	ch := e.startHook("cursor", cursorPre("Write", map[string]any{"path": "/w/a.txt", "contents": "hello"}, nil))
	a := e.waitPending()
	if a.ToolName != "Write" || a.Summary != "/w/a.txt" || a.Input["file_path"] != "/w/a.txt" || a.Input["content"] != "hello" || a.Kind != "permission" {
		t.Fatalf("approval: %+v", a)
	}
	if a.Risk != "medium" || !a.AlwaysOK {
		t.Fatalf("risk %s always %v", a.Risk, a.AlwaysOK)
	}
	e.decide(a.ID, map[string]any{"behavior": "allow"})
	r := <-ch
	if r.body["permission"] != "allow" || r.body["decision"] != "allow" {
		t.Fatalf("reply: %+v", r)
	}
}

func TestCursorPreToolUseStrReplaceAndDelete(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	ch := e.startHook("cursor", cursorPre("StrReplace", map[string]any{"path": "/w/a.go", "old_string": "a", "new_string": "b"}, nil))
	a := e.waitPending()
	if a.ToolName != "StrReplace" || a.Input["old_string"] != "a" || a.Input["new_string"] != "b" || a.Summary != "/w/a.go" {
		t.Fatalf("StrReplace: %+v", a)
	}
	e.decide(a.ID, map[string]any{"behavior": "deny", "message": "no"})
	r := <-ch
	if r.body["permission"] != "deny" || r.body["decision"] != "deny" || r.body["reason"] != "no" || r.body["agent_message"] != "no" {
		t.Fatalf("deny reply: %+v", r.body)
	}
	ch = e.startHook("cursor", cursorPre("Delete", map[string]any{"path": "/w/old.txt"}, map[string]any{"tool_use_id": "tu2"}))
	a = e.waitPending()
	if a.ToolName != "Delete" || a.Summary != "/w/old.txt" || a.Risk == "low" {
		t.Fatalf("Delete: %+v", a)
	}
	e.decide(a.ID, map[string]any{"behavior": "allow"})
	<-ch
}

func TestCursorPreToolUseReadPolicy(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	r := <-e.startHook("cursor", cursorPre("Read", map[string]any{"path": "/w/src/a.go"}, nil))
	if r.body["permission"] != "allow" || len(e.s.pending) != 0 {
		t.Fatalf("a read inside the workspace waited: %+v", r)
	}
	ch := e.startHook("cursor", cursorPre("Read", map[string]any{"path": "/etc/hosts"}, nil))
	a := e.waitPending()
	if a.ToolName != "Read" || !a.noAutoAllow || !strings.Contains(strings.Join(a.Notes, " "), "outside the workspace") {
		t.Fatalf("outside read: %+v", a)
	}
	e.decide(a.ID, map[string]any{"behavior": "deny"})
	<-ch
}

func TestCursorPreToolUseWebAndTask(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	for _, tc := range []struct {
		tool string
		in   map[string]any
		want string
	}{
		{"WebFetch", map[string]any{"url": "https://example.com/x"}, "https://example.com/x"},
		{"WebSearch", map[string]any{"search_term": "go generics"}, "go generics"},
		{"Task", map[string]any{"description": "explore the repo"}, "explore the repo"},
		{"MCP:search", map[string]any{"q": "x"}, ""},
	} {
		ch := e.startHook("cursor", cursorPre(tc.tool, tc.in, nil))
		a := e.waitPending()
		if tc.want != "" && a.Summary != tc.want {
			t.Fatalf("%s summary %q", tc.tool, a.Summary)
		}
		if tc.tool == "MCP:search" && a.ToolName != "mcp__search" {
			t.Fatalf("mcp name %q", a.ToolName)
		}
		e.decide(a.ID, map[string]any{"behavior": "allow"})
		<-ch
	}
}

func TestCursorShellAndPreToolUseShareOneCard(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	pre := e.startHook("cursor", cursorPre("Shell", map[string]any{"command": "make deploy", "working_directory": "/w"}, nil))
	a := e.waitPending()
	if a.ToolName != "Bash" || a.Input["command"] != "make deploy" {
		t.Fatalf("shell: %+v", a)
	}
	before := e.startHook("cursor", map[string]any{"hook_event_name": "beforeShellExecution", "conversation_id": "c1",
		"command": "make deploy", "cwd": "/w", "workspace_roots": []string{"/w"}, "cursor_version": "2026.11.22-e9042b2"})
	time.Sleep(150 * time.Millisecond)
	e.s.mu.Lock()
	n := len(e.s.pending)
	e.s.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d cards for one call", n)
	}
	e.decide(a.ID, map[string]any{"behavior": "allow"})
	r1, r2 := <-pre, <-before
	if r1.body["permission"] != "allow" || r2.body["permission"] != "allow" {
		t.Fatalf("replies: %+v %+v", r1.body, r2.body)
	}
	if _, has := r2.body["decision"]; has {
		t.Fatalf("beforeShellExecution reply carries a preToolUse key: %+v", r2.body)
	}
	if r1.body["decision"] != "allow" {
		t.Fatalf("preToolUse reply lacks decision: %+v", r1.body)
	}
}

func TestCursorPolicyReadsToolRulesAndMode(t *testing.T) {
	cursorHome(t, `{"other":1,"approvalMode":"allowlist","sandbox":{"mode":"enabled","networkAccess":"user_config_only"},`+
		`"permissions":{"allow":["Write(/w/**)","Read(**)","WebFetch(docs.example.com)","WebSearch(*)","StrReplace(/w/**)"],"deny":["Delete(/w/keep/**)","Write(**/.env)"]}}`)
	in := func(k, v string) map[string]any { return map[string]any{k: v} }
	for _, tc := range []struct {
		tool string
		in   map[string]any
		want string
	}{
		{"Write", in("file_path", "/w/a.txt"), "allow"},
		{"Write", in("file_path", "/w/.env"), "deny"},
		{"Write", in("file_path", "/elsewhere/a.txt"), ""},
		{"StrReplace", in("file_path", "/w/a.go"), "allow"},
		{"Delete", in("file_path", "/w/keep/x"), "deny"},
		{"Delete", in("file_path", "/w/tmp/x"), ""},
		{"Read", in("file_path", "/anything"), "allow"},
		{"WebFetch", in("url", "https://docs.example.com/a"), "allow"},
		{"WebFetch", in("url", "https://other.example.com/a"), ""},
		{"WebSearch", in("search_term", "x"), "allow"},
		{"Task", in("description", "x"), ""},
	} {
		if got := cursorPolicy(tc.tool, tc.in); got != tc.want {
			t.Fatalf("%s %v: %q, want %q", tc.tool, tc.in, got, tc.want)
		}
	}
	if !readCursorConfig().sandboxOn() {
		t.Fatal("sandbox mode enabled not read")
	}
	if cursorCLIWillAsk("Bash", in("command", "make"), false) {
		t.Fatal("a sandboxed command runs without a Cursor prompt")
	}
	if !cursorCLIWillAsk("Bash", in("command", "make"), true) {
		t.Fatal("a sandbox escalation always prompts")
	}
	cursorHome(t, `{"approvalMode":"unrestricted"}`)
	if cursorPolicy("Write", in("file_path", "/x")) != "allow" {
		t.Fatal("unrestricted mode allows")
	}
	cursorHome(t, `{"sandbox":"enabled"}`)
	if !readCursorConfig().sandboxOn() {
		t.Fatal("sandbox as a string not read")
	}
}

func TestCursorPreToolUseAllowedByCursorListPassesThrough(t *testing.T) {
	cursorHome(t, `{"permissions":{"allow":["Write(/w/**)"],"deny":["Delete(**)"]}}`)
	e := newApprovalEnv(t)
	r := <-e.startHook("cursor", cursorPre("Write", map[string]any{"path": "/w/a.txt", "contents": "x"}, nil))
	if r.body["permission"] != "allow" || len(e.s.pending) != 0 {
		t.Fatalf("allowlisted write waited: %+v", r)
	}
	r = <-e.startHook("cursor", cursorPre("Delete", map[string]any{"path": "/w/a.txt"}, nil))
	if r.body["permission"] != "deny" || r.body["decision"] != "deny" {
		t.Fatalf("deny list: %+v", r)
	}
}

func TestCursorCardNotes(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	ch := e.startHook("cursor", cursorPre("Shell", map[string]any{"command": "curl https://example.com", "required_permissions": []string{"full_network"}},
		map[string]any{"smart_mode_approval_reason": "downloads and runs code"}))
	a := e.waitPending()
	all := strings.Join(a.Notes, "|")
	for _, want := range []string{"network access outside the Cursor sandbox", "Auto-review blocked this: downloads and runs code", "may still ask in its terminal"} {
		if !strings.Contains(all, want) {
			t.Fatalf("notes %q lack %q", all, want)
		}
	}
	e.decide(a.ID, map[string]any{"behavior": "deny"})
	<-ch
	ch = e.startHook("cursor", map[string]any{"hook_event_name": "beforeShellExecution", "conversation_id": "d1", "command": "make", "cwd": "/w", "cursor_version": "3.32.10"})
	a = e.waitPending()
	if !strings.Contains(strings.Join(a.Notes, "|"), "in its own window") {
		t.Fatalf("desktop notes: %q", a.Notes)
	}
	e.decide(a.ID, map[string]any{"behavior": "deny"})
	<-ch
}

func TestCursorCLIHookCanGoToTerminal(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	e.s.reachable = func(string) bool { return true }
	ch := e.startHook("cursor", cursorPre("Write", map[string]any{"path": "/w/a", "contents": "x"}, nil))
	a := e.waitPending()
	if !a.Passable {
		t.Fatal("a CLI hook of a session with a terminal must be passable")
	}
	if code, body := e.decide(a.ID, map[string]any{"behavior": "terminal"}); code != 200 {
		t.Fatalf("decide %d %s", code, body)
	}
	if r := <-ch; r.body["permission"] != "ask" {
		t.Fatalf("hook answered %+v, want ask", r.body)
	}
	ch = e.startHook("cursor", map[string]any{"hook_event_name": "beforeShellExecution", "conversation_id": "d2", "command": "make", "cwd": "/w", "cursor_version": "3.32.10"})
	a = e.waitPending()
	if a.Passable {
		t.Fatal("a desktop chat stays not passable")
	}
	e.decide(a.ID, map[string]any{"behavior": "deny"})
	<-ch
}

func TestCursorBeforeMCPInputIsParsed(t *testing.T) {
	cursorHome(t, "")
	e := newApprovalEnv(t)
	ch := e.startHook("cursor", map[string]any{"hook_event_name": "beforeMCPExecution", "conversation_id": "c9", "mcp_server_name": "gh",
		"tool_name": "create_issue", "tool_input": `{"title":"x"}`, "command": "npx gh", "cwd": "/w"})
	a := e.waitPending()
	if a.ToolName != "mcp__gh__create_issue" || a.Input["title"] != "x" {
		t.Fatalf("mcp approval: %+v", a)
	}
	e.decide(a.ID, map[string]any{"behavior": "allow"})
	<-ch
}

func TestCursorLifecycleEvents(t *testing.T) {
	prev := store
	t.Cleanup(func() { store = prev })
	t.Setenv("HOME", t.TempDir())
	store = NewStore()
	e := newApprovalEnv(t)
	send := func(ev string, extra map[string]any) {
		body := map[string]any{"hook_event_name": ev, "conversation_id": "L1", "workspace_roots": []string{"/w"}}
		for k, v := range extra {
			body[k] = v
		}
		if code, out := e.post("/api/approvals/hook/cursor-event", body); code != 200 || strings.TrimSpace(string(out)) != "{}" {
			t.Fatalf("%s: %d %s", ev, code, out)
		}
	}
	state := func() State {
		s := store.Get("cursor:L1")
		if s == nil {
			t.Fatal("no session")
		}
		return s.State
	}
	send("sessionStart", map[string]any{"session_id": "L1", "composer_mode": "agent", "is_background_agent": false})
	if state() != StateRunning {
		t.Fatalf("after sessionStart: %s", state())
	}
	send("stop", map[string]any{"status": "completed", "loop_count": 0})
	if state() != StateIdle {
		t.Fatalf("after stop: %s", state())
	}
	send("beforeSubmitPrompt", map[string]any{"prompt": "go on"})
	if state() != StateRunning {
		t.Fatalf("after beforeSubmitPrompt: %s", state())
	}
	send("subagentStart", map[string]any{"subagent_type": "explore"})
	send("subagentStop", map[string]any{"subagent_type": "explore", "status": "completed"})
	if state() != StateRunning {
		t.Fatalf("a subagent event changed the state: %s", state())
	}
	send("sessionEnd", map[string]any{"reason": "completed", "duration_ms": 10})
	if state() != StateCompleted {
		t.Fatalf("after sessionEnd: %s", state())
	}
	send("preCompact", nil) // not a lifecycle event of ours: answered, no effect
}

func TestCursorHookScriptRepliesAtOnce(t *testing.T) {
	b, err := os.ReadFile("../../bin/cursor-hook.sh")
	if err != nil {
		t.Skip("script not found")
	}
	src := string(b)
	for _, want := range []string{`'{"continue":true}'`, `'{"permission":"allow"}'`, "cursor-event", `"hook_event_name":"sessionEnd"`} {
		if !strings.Contains(src, want) {
			t.Fatalf("script lacks %s", want)
		}
	}
}
