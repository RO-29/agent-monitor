package main

import (
	"encoding/json"
	"net/http/httptest"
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
	// preToolUse never returns "ask"; terminal passthrough rewrites to "allow".
	ch := e.startHook("cursor", cursorPre("Write", map[string]any{"path": "/w/a", "contents": "x"}, nil))
	a := e.waitPending()
	if !a.Passable {
		t.Fatal("a CLI hook of a session with a terminal must be passable")
	}
	if code, body := e.decide(a.ID, map[string]any{"behavior": "terminal"}); code != 200 {
		t.Fatalf("decide %d %s", code, body)
	}
	if r := <-ch; r.body["permission"] != "allow" || r.body["decision"] != "allow" {
		t.Fatalf("preToolUse hook answered %+v, want allow (never ask)", r.body)
	}
	// beforeShellExecution accepts "ask" when handed back to the CLI terminal.
	ch = e.startHook("cursor", map[string]any{"hook_event_name": "beforeShellExecution", "conversation_id": "cli1", "command": "make", "cwd": "/w", "cursor_version": "2026.11.22-e9042b2"})
	a = e.waitPending()
	if !a.Passable {
		t.Fatal("a CLI beforeShellExecution hook with a terminal must be passable")
	}
	if code, body := e.decide(a.ID, map[string]any{"behavior": "terminal"}); code != 200 {
		t.Fatalf("decide %d %s", code, body)
	}
	if r := <-ch; r.body["permission"] != "ask" {
		t.Fatalf("beforeShellExecution hook answered %+v, want ask", r.body)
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
	for _, want := range []string{
		`'{"continue":true}'`, `'{"permission":"allow"}'`, "cursor-event", `"hook_event_name":"sessionEnd"`,
		"/api/approvals/hook/cursor?ppid=$PPID", "updated_input", "additional_context", `if [ "$HOOK_GATE" != "1" ]`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("script lacks %s", want)
		}
	}
}

func TestCursorPreToolMatcherAndOutWriterPassthrough(t *testing.T) {
	for _, want := range []string{
		"Write", "StrReplace", "Delete", "Read", "WebFetch", "WebSearch", "Task",
		"EditNotebook", "ApplyPatch", "AskQuestion", "SwitchMode", "CreatePlan",
		"ComputerUse", "GenerateImage", "CallMcpTool",
	} {
		if !strings.Contains("|"+cursorPreToolMatcher+"|", "|"+want+"|") {
			t.Fatalf("cursorPreToolMatcher lacks %q: %s", want, cursorPreToolMatcher)
		}
	}
	if name, _ := cursorToolOf("CallMcpTool", map[string]any{"server": "gh", "toolName": "list_prs"}); name != "mcp__gh__list_prs" {
		t.Fatalf("CallMcpTool mapped to %q", name)
	}
	if _, in := cursorToolOf("EditNotebook", map[string]any{"target_notebook": "/w/a.ipynb"}); in["file_path"] != "/w/a.ipynb" {
		t.Fatalf("EditNotebook input: %+v", in)
	}
	rec := httptest.NewRecorder()
	w := cursorOutWriter{rec}
	_, err := w.Write([]byte(`{"permission":"allow","updated_input":{"command":"ls -la"},"additional_context":"checked"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, rec.Body.String())
	}
	if got["decision"] != "allow" || got["additional_context"] != "checked" {
		t.Fatalf("cursorOutWriter dropped fields: %+v", got)
	}
	ui, _ := got["updated_input"].(map[string]any)
	if ui["command"] != "ls -la" {
		t.Fatalf("updated_input lost: %+v", got)
	}
}

func TestCursorDesktopPolicyWebFetchReadAndMergedConfigs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prevRules := cursorDesktopRulesFn
	t.Cleanup(func() { cursorDesktopRulesFn = prevRules })

	ws := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(ws, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsPayload := hookPayload{Cwd: ws, WorkspaceRoots: []string{ws}}

	rules := &cursorDesktopRules{
		Modes4:                       []cursorDesktopModeEntry{{ID: "agent", AutoRun: true, FullAutoRun: false}},
		AutoAcceptWebSearchTool:      true,
		WebFetchDomainAllowlist:      nil,
		YoloDotFilesDisabled:         true,
		YoloOutsideWorkspaceDisabled: true,
		YoloCommandAllowlist:         []string{"git status"},
	}
	cursorDesktopRulesFn = func() *cursorDesktopRules { return rules }

	// Empty WebFetch allowlist must not auto-allow.
	if got := cursorDesktopPolicyForPayload("WebFetch", map[string]any{"url": "https://example.com/a"}, wsPayload); got != "" {
		t.Fatalf("WebFetch with empty allowlist returned %q, want empty", got)
	}
	rules.WebFetchDomainAllowlist = []string{"docs.example.com"}
	if got := cursorDesktopPolicyForPayload("WebFetch", map[string]any{"url": "https://docs.example.com/a"}, wsPayload); got != "allow" {
		t.Fatalf("WebFetch allowlisted domain returned %q, want allow", got)
	}
	if got := cursorDesktopPolicyForPayload("WebFetch", map[string]any{"url": "https://other.example.com/a"}, wsPayload); got != "" {
		t.Fatalf("WebFetch non-allowlisted domain returned %q, want empty", got)
	}

	// Read respects YoloDotFilesDisabled and YoloOutsideWorkspaceDisabled.
	if got := cursorDesktopPolicyForPayload("Read", map[string]any{"file_path": filepath.Join(ws, "main.go")}, wsPayload); got != "allow" {
		t.Fatalf("Read inside workspace returned %q, want allow", got)
	}
	for _, dot := range []string{
		filepath.Join(ws, ".env"),
		filepath.Join(ws, ".git", "config"),
		filepath.Join(home, ".ssh", "id_rsa"),
		filepath.Join(home, ".aws", "credentials"),
	} {
		if got := cursorDesktopPolicyForPayload("Read", map[string]any{"file_path": dot}, wsPayload); got != "" {
			t.Fatalf("Read dotfile %q returned %q, want empty", dot, got)
		}
	}
	if got := cursorDesktopPolicyForPayload("Read", map[string]any{"file_path": "/etc/hosts"}, wsPayload); got != "" {
		t.Fatalf("Read outside workspace returned %q, want empty", got)
	}

	// Merge ~/.cursor/permissions.json into desktop and CLI policy.
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cursor", "permissions.json"),
		[]byte(`{"terminalAllowlist":["npm test"],"mcpAllowlist":["grafana:query"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cursorDesktopPolicyForPayload("Bash", map[string]any{"command": "npm test"}, wsPayload); got != "allow" {
		t.Fatalf("permissions.json terminalAllowlist desktop got %q, want allow", got)
	}
	if got := cursorDesktopPolicyForPayload("mcp__grafana__query", map[string]any{}, wsPayload); got != "allow" {
		t.Fatalf("permissions.json mcpAllowlist desktop got %q, want allow", got)
	}
	if got := cursorPolicy("Bash", map[string]any{"command": "npm test"}); got != "allow" {
		t.Fatalf("permissions.json terminalAllowlist CLI got %q, want allow", got)
	}
	if got := cursorPolicy("mcp__grafana__query", map[string]any{}); got != "allow" {
		t.Fatalf("permissions.json mcpAllowlist CLI got %q, want allow", got)
	}

	// Merge project .cursor/cli.json allow and deny rules.
	if err := os.WriteFile(filepath.Join(ws, ".cursor", "cli.json"),
		[]byte(`{"permissions":{"allow":["WebFetch(api.internal.test)"],"deny":["Bash(rm *)","Shell(rm *)","Read(**/secret.txt)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cursorDesktopPolicyForPayload("WebFetch", map[string]any{"url": "https://api.internal.test/v1"}, wsPayload); got != "allow" {
		t.Fatalf("project cli.json allow got %q, want allow", got)
	}
	if got := cursorDesktopPolicyForPayload("Read", map[string]any{"file_path": filepath.Join(ws, "secret.txt")}, wsPayload); got != "deny" {
		t.Fatalf("project cli.json deny got %q, want deny", got)
	}
	if got := cursorPolicy("Read", map[string]any{"file_path": filepath.Join(ws, "secret.txt")}); got != "deny" {
		t.Fatalf("project cli.json CLI deny got %q, want deny", got)
	}

	// fullAutoRun still allows WebFetch even with empty allowlist.
	rules.WebFetchDomainAllowlist = nil
	rules.Modes4 = []cursorDesktopModeEntry{{ID: "agent", AutoRun: true, FullAutoRun: true}}
	if got := cursorDesktopPolicyForPayload("WebFetch", map[string]any{"url": "https://example.com/a"}, wsPayload); got != "allow" {
		t.Fatalf("WebFetch under fullAutoRun got %q, want allow", got)
	}
}
