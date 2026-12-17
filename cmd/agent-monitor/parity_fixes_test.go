package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func seedParityCodexDriver(t *testing.T, e *orchEnv, sandbox string) (*codexDriver, *codexConn, <-chan string) {
	t.Helper()
	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	runID := orchID("or_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: thID, Kind: "driven", Agent: "codex", Title: "parity",
			Cwd: e.cwd, Workspace: sandbox, Sandbox: sandbox, Status: "running", NativeID: "thr_parity",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tx.putRun(&ORun{ID: runID, ThreadID: thID, Index: 1, Prompt: "test", Status: "running", StartedAt: now, TurnID: "turn_1"})
	}); err != nil {
		t.Fatal(err)
	}
	d := &codexDriver{
		orchBase: orchBase{m: e.m, id: thID},
		nativeID: "thr_parity",
		runID:    runID,
		turnID:   "turn_1",
		turnRuns: map[string]string{"turn_1": runID},
		waits:    map[string]*orchWait{},
	}
	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}}
	d.conn = conn
	replies := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			replies <- sc.Text()
		}
		close(replies)
	}()
	t.Cleanup(func() {
		close(conn.done)
		_ = w.Close()
		_ = r.Close()
	})
	return d, conn, replies
}

func waitPendingParityApproval(t *testing.T, s *ApprovalStore) *Approval {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, p := range s.pending {
			snap := copyApproval(p.a)
			s.mu.Unlock()
			return snap
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for pending approval")
	return nil
}

func readParityReply(t *testing.T, replies <-chan string) map[string]any {
	t.Helper()
	select {
	case line, ok := <-replies:
		if !ok {
			t.Fatal("reply stream closed")
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("bad reply json %q: %v", line, err)
		}
		res, _ := msg["result"].(map[string]any)
		return res
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for rpc reply")
		return nil
	}
}

func TestParityCodexElicitationApproval(t *testing.T) {
	e := newOrchEnv(t)
	d, conn, replies := seedParityCodexDriver(t, e, "workspace-write")

	// Schema elicitation maps fields to Approval.Questions with id, isSecret, and isOther.
	params, _ := json.Marshal(map[string]any{
		"threadId":   "thr_parity",
		"turnId":     "turn_1",
		"serverName": "github",
		"message":    "Provide deploy settings",
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"api_key": map[string]any{"type": "string", "format": "password", "description": "API token"},
				"env":     map[string]any{"type": "string", "enum": []string{"stg", "prd"}, "description": "Target env"},
				"retries": map[string]any{"type": "integer", "description": "Retry count"},
				"confirm": map[string]any{"type": "boolean", "description": "Proceed?"},
			},
		},
	})
	d.onRequest(conn, json.RawMessage(`10`), "mcpServer/elicitation/request", params)
	a := waitPendingParityApproval(t, e.appr)
	if a.Kind != "question" || len(a.Questions) != 4 {
		t.Fatalf("elicitation approval: kind=%q questions=%+v", a.Kind, a.Questions)
	}
	byID := map[string]map[string]any{}
	for _, q := range a.Questions {
		byID[str(q["id"])] = q
	}
	if byID["api_key"]["isSecret"] != true || byID["api_key"]["isOther"] != true {
		t.Fatalf("api_key question: %+v", byID["api_key"])
	}
	if byID["env"]["isOther"] != false {
		t.Fatalf("env enum question should set isOther=false: %+v", byID["env"])
	}
	if _, code, err := e.appr.decide(a.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"api_key": "tok_123", "env": "prd", "retries": "3", "confirm": "true"},
	}); err != nil {
		t.Fatalf("decide elicitation: %d %v", code, err)
	}
	res := readParityReply(t, replies)
	if res["action"] != "accept" {
		t.Fatalf("elicitation reply: %+v", res)
	}
	content, _ := res["content"].(map[string]any)
	if content["api_key"] != "tok_123" || content["env"] != "prd" || content["retries"] != float64(3) || content["confirm"] != true {
		t.Fatalf("elicitation content: %+v", content)
	}

	// Empty schema uses permission confirm and supports cancel and decline.
	emptyParams, _ := json.Marshal(map[string]any{
		"threadId": "thr_parity", "turnId": "turn_1", "serverName": "github", "message": "Open OAuth?", "mode": "url", "url": "https://example.test/auth",
	})
	d.onRequest(conn, json.RawMessage(`11`), "mcpServer/elicitation/request", emptyParams)
	a = waitPendingParityApproval(t, e.appr)
	if a.Kind != "permission" {
		t.Fatalf("empty schema kind=%q, want permission", a.Kind)
	}
	if _, _, err := e.appr.decide(a.ID, approvalDecision{OptionID: "cancel"}); err != nil {
		t.Fatalf("cancel elicitation: %v", err)
	}
	if res := readParityReply(t, replies); res["action"] != "cancel" {
		t.Fatalf("cancel reply: %+v", res)
	}

	d.onRequest(conn, json.RawMessage(`12`), "mcpServer/elicitation/request", emptyParams)
	a = waitPendingParityApproval(t, e.appr)
	if _, _, err := e.appr.decide(a.ID, approvalDecision{Behavior: "deny"}); err != nil {
		t.Fatalf("decline elicitation: %v", err)
	}
	if res := readParityReply(t, replies); res["action"] != "decline" {
		t.Fatalf("decline reply: %+v", res)
	}
}

func TestParityCodexFileChangeDiffAndReadOnlyAudit(t *testing.T) {
	e := newOrchEnv(t)
	e.appr.mu.Lock()
	beforeRules := len(e.appr.rules)
	e.appr.mu.Unlock()
	d, conn, replies := seedParityCodexDriver(t, e, "workspace-write")

	started, _ := json.Marshal(map[string]any{
		"threadId": "thr_parity", "turnId": "turn_1",
		"item": map[string]any{
			"type": "fileChange", "id": "fc1", "status": "inProgress",
			"changes": []any{map[string]any{
				"path": "a.go", "kind": map[string]any{"type": "update"},
				"diff": "@@ -1,1 +1,1 @@\n-old\n+new\n",
			}},
		},
	})
	d.onNotify(conn, "item/started", started)

	req, _ := json.Marshal(map[string]any{"threadId": "thr_parity", "turnId": "turn_1", "itemId": "fc1"})
	d.onRequest(conn, json.RawMessage(`20`), "item/fileChange/requestApproval", req)
	a := waitPendingParityApproval(t, e.appr)
	patch := str(a.Input["patch"])
	if !strings.Contains(patch, "-old") || !strings.Contains(patch, "+new") {
		t.Fatalf("fileChange approval lost diff hunks: %q", patch)
	}
	if str(a.Input["file_path"]) != "a.go" {
		t.Fatalf("file_path = %q, want a.go", str(a.Input["file_path"]))
	}
	if chs, ok := a.Input["changes"].([]map[string]any); !ok || len(chs) != 1 || str(chs[0]["diff"]) == "" {
		t.Fatalf("changes = %#v", a.Input["changes"])
	}
	if _, _, err := e.appr.decide(a.ID, approvalDecision{OptionID: "acceptForSession"}); err != nil {
		t.Fatalf("acceptForSession: %v", err)
	}
	if res := readParityReply(t, replies); res["decision"] != "acceptForSession" {
		t.Fatalf("fileChange reply: %+v", res)
	}
	e.appr.mu.Lock()
	nRules := len(e.appr.rules)
	e.appr.mu.Unlock()
	if nRules != beforeRules {
		t.Fatalf("Codex acceptForSession must not create a permanent global rule: before=%d after=%d", beforeRules, nRules)
	}

	// Read-only auto-denial records an audit entry via recordFinal instead of dropping silently.
	ro, roConn, roReplies := seedParityCodexDriver(t, e, "read-only")
	ro.onRequest(roConn, json.RawMessage(`21`), "item/fileChange/requestApproval", req)
	if res := readParityReply(t, roReplies); res["decision"] != "decline" {
		t.Fatalf("read-only reply: %+v", res)
	}
	recs, err := e.appr.audit(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recs {
		if r.DrivenID == ro.id && r.State == "auto-denied" && r.DecidedBy == "read-only" && r.RootID != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("read-only auto-denial missing from audit: %+v", recs)
	}
}

func TestParityCodexUserInputAndAmendments(t *testing.T) {
	e := newOrchEnv(t)
	d, conn, replies := seedParityCodexDriver(t, e, "workspace-write")

	isOther := false
	req, _ := json.Marshal(map[string]any{
		"threadId": "thr_parity", "turnId": "turn_1", "itemId": "q1",
		"questions": []any{map[string]any{
			"id": "secret_token", "header": "Token", "question": "Enter token",
			"isOther": isOther, "isSecret": true,
			"options": []any{map[string]any{"label": "default", "description": "Use default"}},
		}},
	})
	d.onRequest(conn, json.RawMessage(`30`), "item/tool/requestUserInput", req)
	a := waitPendingParityApproval(t, e.appr)
	if len(a.Questions) != 1 || a.Questions[0]["id"] != "secret_token" || a.Questions[0]["isOther"] != false || a.Questions[0]["isSecret"] != true {
		t.Fatalf("requestUserInput questions: %+v", a.Questions)
	}
	if _, _, err := e.appr.decide(a.ID, approvalDecision{Behavior: "allow", Answers: map[string]string{"secret_token": "xyz"}}); err != nil {
		t.Fatal(err)
	}
	res := readParityReply(t, replies)
	ans, _ := res["answers"].(map[string]any)
	entry, _ := ans["secret_token"].(map[string]any)
	if list, _ := entry["answers"].([]any); len(list) != 1 || list[0] != "xyz" {
		t.Fatalf("requestUserInput reply: %+v", res)
	}

	// Execpolicy, network policy, acceptForSession, and permissions session scope.
	pExec := codexApprovalParams{ProposedExecpolicyAmendment: []string{"git", "status"}}
	rExec := codexApprovalResponse("item/commandExecution/requestApproval", approvalDecision{Behavior: "allow", OptionID: "acceptWithExecpolicyAmendment"}, pExec).(map[string]any)
	if _, ok := rExec["decision"].(map[string]any)["acceptWithExecpolicyAmendment"]; !ok {
		t.Fatalf("execpolicy response: %+v", rExec)
	}
	pNet := codexApprovalParams{ProposedNetworkPolicyAmendments: []map[string]any{
		{"host": "a.test", "action": "deny"},
		{"host": "api.github.com", "action": "allow"},
	}}
	rNet := codexApprovalResponse("item/commandExecution/requestApproval", approvalDecision{Behavior: "allow", OptionID: "applyNetworkPolicyAmendment"}, pNet).(map[string]any)
	netInner := rNet["decision"].(map[string]any)["applyNetworkPolicyAmendment"].(map[string]any)["network_policy_amendment"].(map[string]any)
	if netInner["host"] != "api.github.com" {
		t.Fatalf("network amendment response: %+v", rNet)
	}
	// Empty proposed amendments must fall back cleanly without panicking.
	rEmpty := codexApprovalResponse("item/commandExecution/requestApproval", approvalDecision{Behavior: "allow", OptionID: "applyNetworkPolicyAmendment"}, codexApprovalParams{}).(map[string]any)
	if rEmpty["decision"] != "accept" {
		t.Fatalf("empty network fallback: %+v", rEmpty)
	}
	pPerm := codexApprovalParams{Permissions: json.RawMessage(`{"network":{"enabled":true}}`)}
	rPerm := codexApprovalResponse("item/permissions/requestApproval", approvalDecision{Behavior: "allow", Always: true}, pPerm).(map[string]any)
	if rPerm["scope"] != "session" {
		t.Fatalf("permissions always scope = %v, want session", rPerm["scope"])
	}
}

func TestParityCodexStartupInterrupt(t *testing.T) {
	e := newOrchEnv(t)
	d, conn, _ := seedParityCodexDriver(t, e, "workspace-write")
	startCtx, startCancel := context.WithCancel(context.Background())
	d.mu.Lock()
	// Keep conn non-nil while turnID is empty (established process with turn/start in flight).
	d.turnID = ""
	d.startCancel = startCancel
	d.mu.Unlock()

	if err := d.interrupt(); err != nil {
		t.Fatalf("interrupt during startup failed: %v", err)
	}
	if startCtx.Err() == nil {
		t.Fatal("startCancel was not invoked")
	}
	d.mu.Lock()
	stillConn := d.conn
	d.mu.Unlock()
	if stillConn != nil || conn == nil {
		t.Fatalf("interrupt during turn/start must clear d.conn: %v", stillConn)
	}
	detail := e.detail(d.id)
	if len(detail.Runs) != 1 || detail.Runs[0].Status != "interrupted" {
		t.Fatalf("startup interrupt runs: %+v", detail.Runs)
	}
}

func TestParityWatchedCodexExecAndRequestUserInput(t *testing.T) {
	if !codexShellTools["exec"] {
		t.Fatal(`"exec" missing from codexShellTools`)
	}
	it := codexToolOItem("exec", `{"cmd":"echo hi","workdir":"/w"}`, "/w")
	if it.Kind != "command" || it.Command != "echo hi" {
		t.Fatalf("codexToolOItem(exec) = %+v", it)
	}

	path := filepath.Join(t.TempDir(), "rollout-q.jsonl")
	jsonl(t, path,
		codexResp(1, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "deploy"}}}),
		codexResp(2, map[string]any{"type": "function_call", "name": "request_user_input", "call_id": "q1",
			"arguments": `{"questions":[{"id":"env","header":"Env","question":"Which environment?"}]}`}),
		codexResp(3, map[string]any{"type": "function_call_output", "call_id": "q1",
			"output": `{"answers":{"env":{"answers":["staging"]}}}`}),
		codexResp(4, map[string]any{"type": "function_call", "name": "request_user_input_async", "call_id": "q2",
			"arguments": `{"questions":[{"id":"confirm","question":"Proceed?"}]}`}),
		codexResp(5, map[string]any{"type": "function_call_output", "call_id": "q2",
			"output": `{"answers":{"confirm":"yes"}}`}),
	)
	ref := watchedRef{ID: "codex:q", Tool: ToolCodex, RawID: "q", Path: path, Resolved: true}
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	var ask []*OItem
	for _, item := range res.Items {
		if item.Command == "AskUserQuestion" {
			ask = append(ask, item)
		}
	}
	if len(ask) != 2 {
		t.Fatalf("expected 2 AskUserQuestion items, got %d (%+v)", len(ask), res.Items)
	}
	if !strings.Contains(ask[0].Text, "Which environment?") || ask[0].Output != "env: staging" {
		t.Fatalf("request_user_input item = %+v", ask[0])
	}
	if !strings.Contains(ask[1].Text, "Proceed?") || ask[1].Output != "confirm: yes" {
		t.Fatalf("request_user_input_async item = %+v", ask[1])
	}
}

func TestParityTerminalInputBoxQueueAndStatusLine(t *testing.T) {
	claudeScr := cliScreen("fix tests", "")
	codexScr := "output\n› draft line\n\ngpt-5.4 · 90% left · ~/repo\n"
	cursorScr := "output\n┌─ follow-ups ─┐\n│ • check logs │\n│ • run tests  │\n└──────────────┘\n│ → cursor draft │\n  Gemini 3.8 Flash · 4.1%\n  ~/repo · main\n"
	cursorBusy := " ⠰⠰ Working\n  → Add a follow-up                         ctrl+c to stop\n  Gemini 3.8 Flash · 4.1%\n"

	if got := terminalInputBox(ToolClaude, claudeScr); !strings.Contains(got, "fix tests") {
		t.Fatalf("claude terminalInputBox = %q", got)
	}
	if got := terminalInputBox(ToolCodex, codexScr); got != "draft line" {
		t.Fatalf("codex terminalInputBox = %q", got)
	}
	if got := terminalInputBox(ToolCursor, cursorScr); got != "cursor draft" {
		t.Fatalf("cursor terminalInputBox = %q", got)
	}
	if !boxDraftFor(ToolCodex, codexScr) || !boxDraftFor(ToolCursor, cursorScr) {
		t.Fatal("boxDraftFor missed Codex or Cursor draft")
	}
	if boxDraftFor(ToolCodex, "› Ask Codex to do anything\n\ngpt-5.4\n") || boxDraftFor(ToolCursor, "  → Add a follow-up\n  Gemini\n") {
		t.Fatal("boxDraftFor treated placeholder as draft")
	}

	// Cursor follow-ups queue, status line, activity, and phase.
	if got := strings.Join(cursorFollowUps(cursorScr), "|"); got != "check logs|run tests" {
		t.Fatalf("cursorFollowUps = %q", got)
	}
	if got := strings.Join(tuiQueued(cursorScr), "|"); got != "check logs|run tests" {
		t.Fatalf("tuiQueued cursor = %q", got)
	}
	if st := paneStatusLine(ToolCursor, cursorScr); len(st) != 2 || !strings.Contains(st[0], "Gemini 3.8 Flash") {
		t.Fatalf("cursorStatusLine idle = %q", st)
	}
	if st := paneStatusLine(ToolCursor, cursorBusy); len(st) != 1 || !strings.Contains(st[0], "Gemini 3.8 Flash") {
		t.Fatalf("cursorStatusLine busy = %q", st)
	}
	if act := paneActivity(cursorBusy); act != "Working" {
		t.Fatalf("paneActivity cursor Braille = %q, want Working", act)
	}
	if act := paneActivity("  → Add a follow-up   ctrl+c to stop\n"); act != "Working…" {
		t.Fatalf("paneActivity ctrl+c to stop = %q, want Working…", act)
	}
	if ph := watchedPhaseOf(&Session{Tool: ToolCursor}, true, cursorScr); ph != "ready" {
		t.Fatalf("cursor ready phase = %q", ph)
	}
	if ph := watchedPhaseOf(&Session{Tool: ToolCursor}, true, cursorBusy); ph != "busy" {
		t.Fatalf("cursor busy phase = %q", ph)
	}

	// Codex CLI view: draft, TUI queued messages, and Tab (queue) vs Enter (steer).
	_, f := setupCLITest(t)
	codexID := "codex:0199aaaa-bbbb-7ccc-8ddd-eeeeffff1111"
	codexQueuedScr := "Working (4s • esc to interrupt)\n↳ first queued\n↳ second queued\n› my codex draft\n\ngpt-5.4 · 80% left\n"
	f.screens = []string{codexQueuedScr}
	f.sess = &Session{Tool: ToolCodex, State: StateRunning}
	v, _, err := cliQueueView(codexID, false)
	if err != nil {
		t.Fatalf("codex cliQueueView: %v", err)
	}
	if v.Draft != "my codex draft" || strings.Join(qtexts(v.Items), "|") != "first queued|second queued" {
		t.Fatalf("codex view: draft=%q items=%+v", v.Draft, v.Items)
	}
	f.screens, f.n = []string{"Working (4s • esc to interrupt)\n› Ask Codex to do anything\n\ngpt-5.4\n"}, 0
	if _, err := cliSendMode(codexID, "queued msg", "queue"); err != nil {
		t.Fatalf("codex queue send: %v", err)
	}
	if len(f.typed) != 1 || f.typed[0] != "queued msg" || len(f.sent) != 1 || f.sent[0][0] != "Tab" {
		t.Fatalf("codex queue keys: typed=%v sent=%v", f.typed, f.sent)
	}
	f.typed, f.sent, f.n = nil, nil, 0
	if _, err := cliSendMode(codexID, "steer msg", "steer"); err != nil {
		t.Fatalf("codex steer send: %v", err)
	}
	if len(f.typed) != 1 || f.typed[0] != "steer msg" || len(f.sent) != 1 || f.sent[0][0] != "Enter" {
		t.Fatalf("codex steer keys: typed=%v sent=%v", f.typed, f.sent)
	}

	// Multi-item Claude CLI remove re-submits remaining items in order.
	id, cf := setupCLITest(t, qop("enqueue", "one"), qop("enqueue", "two"))
	cf.screens = []string{scrQueued, scrQueued, scrQueued, scrPulled, scrEmpty, scrQueued}
	cv := cliGet(id, "")
	if len(cv.Items) != 2 || !cv.CanRemove {
		t.Fatalf("multi-item view: %+v", cv)
	}
	if code, _ := cliPost(id, "remove", `{"id":"`+cv.Items[0].ID+`"}`); code != 200 {
		t.Fatalf("multi-item remove code = %d", code)
	}
	if len(cf.typed) != 1 || cf.typed[0] != "two⏎" {
		t.Fatalf("multi-item remove re-submit = %v, want [two⏎]", cf.typed)
	}

	// Cancel key selection per tool and signal query.
	if got := cancelKeyFor("claude:abc", ""); got != "Escape" {
		t.Fatalf("claude cancel default = %q", got)
	}
	if got := cancelKeyFor("claude:abc", "sigint"); got != "C-c" {
		t.Fatalf("claude cancel sigint = %q", got)
	}
	if got := cancelKeyFor("claude:abc", "background"); got != "C-b" {
		t.Fatalf("claude cancel background = %q", got)
	}
	if got := cancelKeyFor("codex:abc", ""); got != "C-c" {
		t.Fatalf("codex cancel = %q", got)
	}
	if got := cancelKeyFor("cursor:abc", ""); got != "C-c" {
		t.Fatalf("cursor cancel = %q", got)
	}
}

func TestParityAgentRegistryHooks(t *testing.T) {
	e := newWenv(t)
	claudeDoc := "{\n  \"model\": \"x\"\n}\n"
	e.write(".claude/settings.json", claudeDoc, 0o600)
	wantAction(t, e.one("claude", "hook"), "added")
	gotClaude := e.read(".claude/settings.json")
	for _, ev := range []string{
		"PostToolUse", "PostToolUseFailure", "Elicitation", "ElicitationResult",
		"PermissionDenied", "SubagentStart", "StopFailure",
	} {
		if !strings.Contains(gotClaude, `"`+ev+`"`) {
			t.Fatalf("claude settings missing %q:\n%s", ev, gotClaude)
		}
	}
	wantAction(t, e.one("claude", "hook"), "unchanged")
	e.unwire("claude")
	if e.read(".claude/settings.json") != claudeDoc {
		t.Fatalf("claude unwire did not restore:\n%s", e.read(".claude/settings.json"))
	}

	codexDoc := "{}\n"
	e.write(".codex/hooks.json", codexDoc, 0o644)
	wantAction(t, e.one("codex", "hook"), "needs trust in Codex")
	gotCodex := e.read(".codex/hooks.json")
	for _, ev := range []string{"PermissionRequest", "PreToolUse", "PostToolUse", "SubagentStart"} {
		if !strings.Contains(gotCodex, `"`+ev+`"`) {
			t.Fatalf("codex hooks missing %q:\n%s", ev, gotCodex)
		}
	}
	var parsedCodex map[string]map[string][]struct {
		Hooks []struct {
			Timeout int `json:"timeout"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(gotCodex), &parsedCodex); err != nil {
		t.Fatalf("bad codex hooks json: %v", err)
	}
	for _, ev := range []string{"PermissionRequest", "PreToolUse"} {
		if len(parsedCodex["hooks"][ev]) == 0 || parsedCodex["hooks"][ev][0].Hooks[0].Timeout != 150 {
			t.Fatalf("codex %s timeout != 150: %+v", ev, parsedCodex["hooks"][ev])
		}
	}
	wantAction(t, e.one("codex", "hook"), "unchanged")
	e.unwire("codex")
	if e.read(".codex/hooks.json") != codexDoc {
		t.Fatalf("codex unwire did not restore:\n%s", e.read(".codex/hooks.json"))
	}
	if _, err := os.Stat(filepath.Join(e.home, ".codex/hooks.json")); err != nil {
		t.Fatal(err)
	}
}

func startMockRPCResponder(t *testing.T, r *io.PipeReader, conn *codexConn, handle func(method string, params map[string]any) (any, *rpcError)) <-chan map[string]any {
	t.Helper()
	seen := make(chan map[string]any, 32)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			seen <- map[string]any{"id": req.ID, "method": req.Method, "params": req.Params}
			res, rerr := handle(req.Method, req.Params)
			var rawRes json.RawMessage
			if res != nil {
				rawRes, _ = json.Marshal(res)
			}
			conn.pmu.Lock()
			ch := conn.pending[req.ID]
			delete(conn.pending, req.ID)
			conn.pmu.Unlock()
			if ch != nil {
				ch <- rpcMsg{Result: rawRes, Error: rerr}
			}
		}
		close(seen)
	}()
	return seen
}

func TestCodexLiveSettingsUpdateAndFallback(t *testing.T) {
	t.Run("live thread/settings/update and thread/settings/updated notification", func(t *testing.T) {
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		thID := orchID("ot_")
		if err := e.store.write(func(tx *orchTx) error {
			return tx.putThread(&OThread{
				ID: thID, Kind: "driven", Agent: "codex", Title: "codex-live",
				Cwd: e.cwd, Sandbox: "workspace-write", ApprovalPolicy: "on-request",
				Model: "gpt-5.3", Status: "idle", NativeID: "thr_live",
				CreatedAt: now, UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}}
		d := &codexDriver{
			orchBase: orchBase{m: e.m, id: thID},
			conn:     conn,
			nativeID: "thr_live",
			turnRuns: map[string]string{},
			waits:    map[string]*orchWait{},
		}
		e.m.mu.Lock()
		e.m.drivers[thID] = d
		e.m.mu.Unlock()
		t.Cleanup(func() { close(conn.done); _ = w.Close(); _ = r.Close() })

		var mu sync.Mutex
		var calls []map[string]any
		startMockRPCResponder(t, r, conn, func(method string, params map[string]any) (any, *rpcError) {
			mu.Lock()
			calls = append(calls, map[string]any{"method": method, "params": params})
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		})

		mux := http.NewServeMux()
		e.m.routes(mux)
		srv := httptest.NewServer(mux)
		defer srv.Close()

		if code, _ := postJSON(t, srv.URL+"/api/orch/threads/"+thID+"/model", `{"value":"gpt-5.4"}`); code != 200 {
			t.Fatalf("model status = %d", code)
		}
		if code, _ := postJSON(t, srv.URL+"/api/orch/threads/"+thID+"/mode", `{"value":"plan"}`); code != 200 {
			t.Fatalf("mode status = %d", code)
		}
		if code, out := postJSON(t, srv.URL+"/api/orch/threads/"+thID+"/effort", `{"effort":"xhigh"}`); code != 200 || out["effort"] != "xhigh" {
			t.Fatalf("effort status=%d out=%v", code, out)
		}
		if code, _ := postJSON(t, srv.URL+"/api/orch/threads/"+thID+"/mode", `{"value":"acceptEdits"}`); code != 200 {
			t.Fatalf("acceptEdits status = %d", code)
		}

		mu.Lock()
		gotCalls := append([]map[string]any(nil), calls...)
		mu.Unlock()
		if len(gotCalls) != 4 {
			t.Fatalf("expected 4 thread/settings/update calls, got %d: %+v", len(gotCalls), gotCalls)
		}

		// Verify structured readOnly sandboxPolicy and collaborationMode on plan mode update.
		planParams, _ := gotCalls[1]["params"].(map[string]any)
		if _, hasPerm := planParams["permissions"]; hasPerm {
			t.Fatalf("thread/settings/update must never combine permissions with sandboxPolicy: %+v", planParams)
		}
		planSP, _ := planParams["sandboxPolicy"].(map[string]any)
		if planSP["type"] != "readOnly" || planSP["networkAccess"] != false {
			t.Fatalf("plan sandboxPolicy mismatch: %+v", planParams["sandboxPolicy"])
		}
		planCM, _ := planParams["collaborationMode"].(map[string]any)
		planCMSettings, _ := planCM["settings"].(map[string]any)
		if planCM["mode"] != "plan" || planCMSettings["model"] != "gpt-5.4" || planCMSettings["reasoning_effort"] != nil || planCMSettings["developer_instructions"] != nil {
			t.Fatalf("plan collaborationMode mismatch: %+v", planParams["collaborationMode"])
		}

		// Verify structured workspaceWrite sandboxPolicy and collaborationMode with reasoning_effort.
		wsParams, _ := gotCalls[3]["params"].(map[string]any)
		if _, hasPerm := wsParams["permissions"]; hasPerm {
			t.Fatalf("workspaceWrite update must not send permissions: %+v", wsParams)
		}
		wsSP, _ := wsParams["sandboxPolicy"].(map[string]any)
		wsRoots, _ := wsSP["writableRoots"].([]any)
		if wsSP["type"] != "workspaceWrite" || len(wsRoots) != 1 || wsRoots[0] != e.cwd ||
			wsSP["excludeSlashTmp"] != false || wsSP["excludeTmpdirEnvVar"] != false || wsSP["networkAccess"] != false {
			t.Fatalf("workspaceWrite sandboxPolicy mismatch: %+v", wsParams["sandboxPolicy"])
		}
		wsCM, _ := wsParams["collaborationMode"].(map[string]any)
		wsCMSettings, _ := wsCM["settings"].(map[string]any)
		if wsCM["mode"] != "default" || wsCMSettings["model"] != "gpt-5.4" || wsCMSettings["reasoning_effort"] != "xhigh" || wsCMSettings["developer_instructions"] != nil {
			t.Fatalf("workspaceWrite collaborationMode mismatch: %+v", wsParams["collaborationMode"])
		}

		th, err := e.store.Thread(thID)
		if err != nil {
			t.Fatal(err)
		}
		if th.Model != "gpt-5.4" || th.Sandbox != "workspace-write" || th.PermissionMode != "acceptEdits" {
			t.Fatalf("thread not persisted after settings update: %+v", th)
		}
		if d.effort != "xhigh" {
			t.Fatalf("driver effort = %q want xhigh", d.effort)
		}

		// Mismatched threadId notification must be ignored.
		wrongNotif, _ := json.Marshal(map[string]any{
			"threadId": "thr_other",
			"threadSettings": map[string]any{
				"model":          "wrong-model",
				"effort":         "low",
				"approvalPolicy": "untrusted",
				"sandboxPolicy":  map[string]any{"type": "readOnly", "networkAccess": false},
			},
		})
		d.onNotify(conn, "thread/settings/updated", wrongNotif)
		thCheck, _ := e.store.Thread(thID)
		if thCheck.Model != "gpt-5.4" || d.effort != "xhigh" {
			t.Fatalf("mismatched threadId mutated state: th=%+v effort=%q", thCheck, d.effort)
		}

		// Server push thread/settings/updated uses {threadId, threadSettings} envelope.
		notif, _ := json.Marshal(map[string]any{
			"threadId": "thr_live",
			"threadSettings": map[string]any{
				"model":          "gpt-5.4-mini",
				"effort":         "medium",
				"approvalPolicy": "never",
				"sandboxPolicy":  map[string]any{"type": "workspaceWrite", "writableRoots": []string{e.cwd}, "excludeSlashTmp": false, "excludeTmpdirEnvVar": false, "networkAccess": false},
				"collaborationMode": map[string]any{
					"mode": "default",
					"settings": map[string]any{
						"model":                  "gpt-5.4-mini",
						"reasoning_effort":       "medium",
						"developer_instructions": nil,
					},
				},
			},
		})
		d.onNotify(conn, "thread/settings/updated", notif)
		th2, _ := e.store.Thread(thID)
		if th2.Model != "gpt-5.4-mini" || th2.ApprovalPolicy != "never" || th2.Sandbox != "workspace-write" || th2.PermissionMode != "auto" {
			t.Fatalf("thread not synchronized after thread/settings/updated: %+v", th2)
		}
		if d.effort != "medium" {
			t.Fatalf("driver effort after notification = %q want medium", d.effort)
		}
	})

	t.Run("method-not-found falls back to turn/start overrides", func(t *testing.T) {
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		thID := orchID("ot_")
		if err := e.store.write(func(tx *orchTx) error {
			return tx.putThread(&OThread{
				ID: thID, Kind: "driven", Agent: "codex", Title: "codex-fallback",
				Cwd: e.cwd, Sandbox: "workspace-write", ApprovalPolicy: "on-request",
				Status: "idle", NativeID: "thr_fb", CreatedAt: now, UpdatedAt: now,
			})
		}); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}}
		d := &codexDriver{
			orchBase: orchBase{m: e.m, id: thID},
			conn:     conn,
			nativeID: "thr_fb",
			turnRuns: map[string]string{},
			waits:    map[string]*orchWait{},
		}
		e.m.mu.Lock()
		e.m.drivers[thID] = d
		e.m.mu.Unlock()
		t.Cleanup(func() { close(conn.done); _ = w.Close(); _ = r.Close() })

		turnCh := make(chan map[string]any, 1)
		startMockRPCResponder(t, r, conn, func(method string, params map[string]any) (any, *rpcError) {
			if method == "thread/settings/update" {
				return nil, &rpcError{Code: -32601, Message: "Method not found"}
			}
			if method == "turn/start" {
				turnCh <- params
				return map[string]any{"turn": map[string]any{"id": "turn_fb_1"}}, nil
			}
			return map[string]any{}, nil
		})

		if err := d.setModel("gpt-5.4"); err != nil {
			t.Fatalf("setModel fallback err: %v", err)
		}
		if err := d.setMode("plan"); err != nil {
			t.Fatalf("setMode fallback err: %v", err)
		}
		if err := d.setEffort("high"); err != nil {
			t.Fatalf("setEffort fallback err: %v", err)
		}
		if _, err := d.send("run with overrides", nil); err != nil {
			t.Fatalf("send err: %v", err)
		}
		select {
		case tp := <-turnCh:
			if _, hasPerm := tp["permissions"]; hasPerm {
				t.Fatalf("turn/start fallback must not combine permissions with sandboxPolicy: %+v", tp)
			}
			sp, _ := tp["sandboxPolicy"].(map[string]any)
			cm, _ := tp["collaborationMode"].(map[string]any)
			cmSettings, _ := cm["settings"].(map[string]any)
			if tp["model"] != "gpt-5.4" || tp["effort"] != "high" || tp["approvalPolicy"] != "on-request" ||
				sp["type"] != "readOnly" || sp["networkAccess"] != false ||
				cm["mode"] != "plan" || cmSettings["model"] != "gpt-5.4" || cmSettings["reasoning_effort"] != "high" || cmSettings["developer_instructions"] != nil {
				t.Fatalf("turn/start structured fallback overrides mismatch: %+v", tp)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn/start")
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if runs := e.runs(thID); len(runs) == 1 && runs[0].TurnID == "turn_fb_1" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func TestEffortRouteAndACPBuiltins(t *testing.T) {
	// Verify Hermes and Phase 6 ACP builtins are registered.
	byID := map[string]acpAgent{}
	for _, a := range acpBuiltins {
		byID[a.ID] = a
	}
	for _, id := range []string{"hermes", "goose", "kiro", "grok", "qwen", "crush"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("acpBuiltins missing %q", id)
		}
	}
	if byID["hermes"].Command != "hermes" || len(byID["hermes"].Args) != 1 || byID["hermes"].Args[0] != "acp" {
		t.Fatalf("hermes builtin mismatch: %+v", byID["hermes"])
	}

	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	claudeID := orchID("ot_")
	acpID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{ID: claudeID, Kind: "driven", Agent: "claude", Title: "cl", Cwd: e.cwd, Status: "idle", CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return tx.putThread(&OThread{ID: acpID, Kind: "driven", Agent: "cursor", Title: "ac", Cwd: e.cwd, Status: "idle", NativeID: "ses_eff", CreatedAt: now, UpdatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}

	// Attach a live mock ACP connection to verify session/set_config_option.
	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
	ad := newACPDriver(orchBase{m: e.m, id: acpID}, &OThread{ID: acpID, NativeID: "ses_eff", Status: "idle"})
	ad.conn = conn
	e.m.mu.Lock()
	e.m.drivers[acpID] = ad
	e.m.mu.Unlock()
	t.Cleanup(func() { close(conn.done); _ = w.Close(); _ = r.Close() })

	cfgCh := make(chan map[string]any, 1)
	startMockRPCResponder(t, r, conn, func(method string, params map[string]any) (any, *rpcError) {
		if method == "session/set_config_option" {
			cfgCh <- params
		}
		return map[string]any{}, nil
	})

	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Claude offline effort sets wantThinkingTokens and returns ok.
	if code, out := postJSON(t, srv.URL+"/api/orch/threads/"+claudeID+"/effort", `{"effort":"high"}`); code != 200 || out["ok"] != true || out["effort"] != "high" {
		t.Fatalf("claude effort: code=%d out=%v", code, out)
	}

	// ACP effort calls session/set_config_option("effort", "medium").
	if code, out := postJSON(t, srv.URL+"/api/orch/threads/"+acpID+"/effort", `{"value":"medium"}`); code != 200 || out["ok"] != true || out["effort"] != "medium" {
		t.Fatalf("acp effort: code=%d out=%v", code, out)
	}
	select {
	case cp := <-cfgCh:
		if cp["sessionId"] != "ses_eff" || cp["configId"] != "effort" || cp["value"] != "medium" {
			t.Fatalf("unexpected set_config_option params: %+v", cp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session/set_config_option")
	}
}

func TestForkFromCheckpointAndRevertFile(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	writeT(t, filepath.Join(repo, "app.txt"), "v1\n")
	gitT(t, repo, "add", "app.txt")
	gitT(t, repo, "commit", "-q", "-m", "v1")
	sha1 := gitT(t, repo, "rev-parse", "HEAD")

	now := time.Now().UnixMilli()
	parentID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{
			ID: parentID, Kind: "driven", Agent: "claude", Title: "main task",
			Cwd: repo, Model: "claude-opus-4-6", PermissionMode: "acceptEdits",
			Status: "idle", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	// Create a checkpoint ref at v1, then advance HEAD to v2.
	gitT(t, repo, "update-ref", cpPrefix(parentID)+"1-end", sha1)
	writeT(t, filepath.Join(repo, "app.txt"), "v2\n")
	gitT(t, repo, "add", "app.txt")
	gitT(t, repo, "commit", "-q", "-m", "v2")

	// Avoid picking up a real git-cow-worktree script inside tests.
	e.m.git.look = func(name string) (string, error) { return "", os.ErrNotExist }

	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Fork worktree from checkpoint 1-end.
	code, out := postJSON(t, srv.URL+"/api/orch/threads/"+parentID+"/fork", `{"checkpoint":"1-end","strategy":"worktree","name":"try-alt"}`)
	if code != 200 {
		t.Fatalf("fork worktree failed: code=%d out=%v", code, out)
	}
	wtPath, _ := out["path"].(string)
	branch, _ := out["branch"].(string)
	childID := field(out, "thread", "id")
	if childID == "" || wtPath == "" || branch != "am/try-alt" {
		t.Fatalf("fork response mismatch: %v", out)
	}
	if got := readT(t, filepath.Join(wtPath, "app.txt")); got != "v1\n" {
		t.Fatalf("forked worktree should be at checkpoint v1, got %q", got)
	}
	child, err := e.store.Thread(childID)
	if err != nil || child.ParentID != parentID || child.Depth != 1 || child.Worktree == nil {
		t.Fatalf("child thread mismatch: %+v err=%v", child, err)
	}

	// Fork branch strategy from HEAD.
	code, out2 := postJSON(t, srv.URL+"/api/orch/threads/"+parentID+"/fork", `{"strategy":"branch","name":"exp-branch"}`)
	if code != 200 || out2["branch"] != "am/exp-branch" {
		t.Fatalf("fork branch failed: code=%d out=%v", code, out2)
	}
	if curBr := gitT(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); curBr != "am/exp-branch" {
		t.Fatalf("expected repo on am/exp-branch, got %q", curBr)
	}

	// Revert modified tracked file with matching fingerprint from diff.
	writeT(t, filepath.Join(repo, "app.txt"), "dirty edit\n")
	diffOut, err := WatchedDiff(repo, "head", "worktree", "app.txt")
	if err != nil || len(diffOut.Files) != 1 || diffOut.Files[0].Fingerprint == "" {
		t.Fatalf("WatchedDiff missing fingerprint: err=%v diff=%+v", err, diffOut)
	}
	if code, res := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+parentID+`","path":"app.txt","fingerprint":"`+diffOut.Files[0].Fingerprint+`"}`); code != 200 || res["ok"] != true {
		t.Fatalf("revert tracked file: code=%d res=%v", code, res)
	}
	if got := readT(t, filepath.Join(repo, "app.txt")); got != "v2\n" {
		t.Fatalf("tracked file not restored: %q", got)
	}

	// Revert untracked file inside nested subdir removes file and empty parent.
	nested := filepath.Join(repo, "tmp_sub", "scratch.txt")
	writeT(t, nested, "untracked")
	untrackedFP := fileStateFingerprint(repo, "tmp_sub/scratch.txt")
	if untrackedFP == "" {
		t.Fatal("expected non-empty fingerprint for untracked file")
	}
	if code, res := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+parentID+`","path":"tmp_sub/scratch.txt","fingerprint":"`+untrackedFP+`"}`); code != 200 || res["ok"] != true {
		t.Fatalf("revert untracked file: code=%d res=%v", code, res)
	}
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatalf("untracked file should be removed, stat err=%v", err)
	}

	// Path traversal and .git paths are rejected.
	for _, bad := range []string{"../escape.txt", "/etc/passwd", ".git/config", "-flag"} {
		if code, _ := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+parentID+`","path":"`+bad+`","fingerprint":"dummy"}`); code != 400 {
			t.Fatalf("bad path %q returned %d want 400", bad, code)
		}
	}
}

func TestCrossAgentContinueAndHandoffPrompt(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	writeT(t, filepath.Join(repo, "README.md"), "hello\n")
	gitT(t, repo, "add", "README.md")
	gitT(t, repo, "commit", "-q", "-m", "init")
	writeT(t, filepath.Join(repo, "README.md"), "hello modified\n")

	// Seed a source driven Claude thread with recent turns and hand it off to Codex.
	now := time.Now().UnixMilli()
	srcID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: srcID, Kind: "driven", Agent: "claude", Title: "Refactor parser",
			Cwd: repo, Model: "claude-opus-4-6", Status: "idle", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := tx.putItem(&OItem{ID: "i1", ThreadID: srcID, RunID: "r1", Kind: "user", Status: "completed", Text: "Split lexer from parser", StartedAt: now, EndedAt: now}); err != nil {
			return err
		}
		return tx.putItem(&OItem{ID: "i2", ThreadID: srcID, RunID: "r1", Kind: "agent", Status: "completed", Text: "Moved lexer into lexer.go", StartedAt: now, EndedAt: now})
	}); err != nil {
		t.Fatal(err)
	}

	// Install a fake codex driver that records the sent handoff prompt without spawning a binary.
	e.m.watched = func(id string) (*orchWatched, error) {
		if id == "opencode:oc-1" {
			return &orchWatched{Agent: "opencode", NativeID: "oc-1", SessionID: "opencode:oc-1", Cwd: repo, Title: "OC debug"}, nil
		}
		return nil, errOrchNotFound
	}
	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Point codex command at a non-existent binary so beginRun records the prompt cleanly and fails fast.
	e.m.command = func(th *OThread, extra []string) *exec.Cmd { return exec.Command("/nonexistent-codex-test-bin") }

	code, out := postJSON(t, srv.URL+"/api/orch/continue", `{"sessionId":"`+srcID+`","targetAgent":"codex","model":"gpt-5.4","mode":"plan","followUp":"Finish parser tests"}`)
	if code != http.StatusCreated {
		t.Fatalf("cross-agent continue: code=%d out=%v", code, out)
	}
	e.waitRunEnd()
	newID := field(out, "thread", "id")
	th, err := e.store.Thread(newID)
	if err != nil || th.Agent != "codex" || th.Model != "gpt-5.4" || th.Sandbox != "read-only" {
		t.Fatalf("handed-off thread mismatch: %+v err=%v", th, err)
	}
	runs := e.runs(newID)
	if len(runs) != 1 {
		t.Fatalf("expected 1 handoff run, got %d", len(runs))
	}
	prompt := runs[0].Prompt
	for _, want := range []string{"Refactor parser", repo, "README.md", "Split lexer from parser", "Moved lexer into lexer.go", "Finish parser tests"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("handoff prompt missing %q:\n%s", want, prompt)
		}
	}

	// OpenCode watched session also synthesizes a handoff thread.
	code2, out2 := postJSON(t, srv.URL+"/api/orch/continue", `{"sessionId":"opencode:oc-1","targetAgent":"codex","followUp":"Check open issues"}`)
	if code2 != http.StatusCreated || field(out2, "thread", "agent") != "codex" {
		t.Fatalf("opencode handoff: code=%d out=%v", code2, out2)
	}
	e.waitRunEnd()
}

func TestNotificationMetadataPopulated(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	n, err := openNotifier(dir, func() NotifySettings { return NotifySettings{BatchSec: &zero} })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.db.Close() })

	prevNotifier, prevStore := notifier, store
	notifier = n
	store = NewStore()
	t.Cleanup(func() { notifier, store = prevNotifier, prevStore })

	// 1. Driven approval and question notifications carry subkind, sessionId, approvalId.
	e := newOrchEnv(t)
	e.m.notifier = n.Emit
	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	_ = e.store.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{ID: thID, Kind: "driven", Agent: "claude", Title: "Deploy", Cwd: e.cwd, Status: "running", CreatedAt: now, UpdatedAt: now})
	})
	e.m.notifyNeedsYou(thID, &Approval{ID: "ap_tool_1", SessionID: "claude:s1", Kind: "approval", ToolName: "Bash", Summary: "rm -rf build"})
	e.m.notifyNeedsYou(thID, &Approval{ID: "ap_q_1", SessionID: "claude:s1", Kind: "question", Summary: "Choose region"})

	// 2. Watched approval carries sessionId and approvalId.
	notifyWatchedApproval(&Approval{ID: "ap_watch_1", SessionID: "codex:c1", Kind: "question", Cwd: e.cwd, Summary: "Pick port"})

	// 3. Cursor-stopped notification carries subkind="cursor-stopped", sessionId, promptKey, and resolves on clear.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur-err-1", Title: "Fix CSS", HasTitle: true})
	notifyCursorStopped("cur-err-1", cursorStopInfo{Status: "error", Reason: "Rate limit hit", At: now})

	items, _, err := n.List(0, 20)
	if err != nil {
		t.Fatal(err)
	}
	byAppr := map[string]ONotification{}
	var cursorStop *ONotification
	for _, it := range items {
		if it.ApprovalID != "" {
			byAppr[it.ApprovalID] = it
		}
		if it.Subkind == "cursor-stopped" {
			cp := it
			cursorStop = &cp
		}
	}
	if a := byAppr["ap_tool_1"]; a.Subkind != "approval" || a.SessionID != "claude:s1" || a.ApprovalID != "ap_tool_1" {
		t.Fatalf("driven approval meta mismatch: %+v", a)
	}
	if q := byAppr["ap_q_1"]; q.Subkind != "question" || q.SessionID != "claude:s1" || q.ApprovalID != "ap_q_1" {
		t.Fatalf("driven question meta mismatch: %+v", q)
	}
	if w := byAppr["ap_watch_1"]; w.Subkind != "question" || w.SessionID != "codex:c1" || w.ApprovalID != "ap_watch_1" {
		t.Fatalf("watched question meta mismatch: %+v", w)
	}
	wantStopKey := cursorResumeKey("cur-err-1", cursorStopInfo{At: now})
	if cursorStop == nil || cursorStop.SessionID != "cursor:cur-err-1" || cursorStop.PromptKey != wantStopKey || cursorStop.Resolved {
		t.Fatalf("cursor-stopped meta mismatch: %+v", cursorStop)
	}

	n.Resolve("cursor-err:cur-err-1")
	items2, _, _ := n.List(0, 20)
	for _, it := range items2 {
		if it.PromptKey == wantStopKey && !it.Resolved {
			t.Fatalf("expected cursor-stopped notification to resolve: %+v", it)
		}
	}
}

func authOrchServer(t *testing.T, e *orchEnv) (http.Handler, map[string]string) {
	t.Helper()
	prevStore, prevPw := deviceStore, authPassword
	ds, err := openDeviceStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	deviceStore, authPassword = ds, ""
	t.Cleanup(func() { ds.Close(); deviceStore, authPassword = prevStore, prevPw })
	tok := map[string]string{}
	for _, g := range []struct{ name, level string }{{"control", "control"}, {"admin", "admin"}} {
		_, tk, err := ds.CreateGrant(g.name, "device", g.level)
		if err != nil {
			t.Fatal(err)
		}
		tok[g.name] = tk
	}
	mux := http.NewServeMux()
	e.m.routes(mux)
	return authMiddleware(mux), tok
}

func postAuthedJSON(h http.Handler, path, token, body string) (int, map[string]any) {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.RemoteAddr = "100.64.0.9:40000"
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestContinueControlBypassDenied(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	now := time.Now().UnixMilli()
	srcID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{
			ID: srcID, Kind: "driven", Agent: "claude", Title: "claude-src",
			Cwd: repo, Model: "claude-opus-4-6", Status: "idle", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	e.m.command = func(th *OThread, extra []string) *exec.Cmd { return exec.Command("/nonexistent-codex-test-bin") }

	h, tok := authOrchServer(t, e)
	for _, mode := range []string{
		"full-auto", " auto ", "auto", " never ", "bypassPermissions", " bypassPermissions ", "danger-full-access", " danger-full-access ",
	} {
		body, _ := json.Marshal(map[string]any{
			"sessionId":   srcID,
			"targetAgent": "codex",
			"mode":        mode,
			"followUp":    "continue work",
		})
		code, out := postAuthedJSON(h, "/api/orch/continue", tok["control"], string(body))
		if code != http.StatusForbidden {
			t.Fatalf("control continue mode %q into codex: code=%d want 403 out=%v", mode, code, out)
		}
	}

	// Non-bypass mode succeeds for a Control client.
	okBody, _ := json.Marshal(map[string]any{
		"sessionId":   srcID,
		"targetAgent": "codex",
		"mode":        "plan",
		"followUp":    "inspect repo",
	})
	code, out := postAuthedJSON(h, "/api/orch/continue", tok["control"], string(okBody))
	if code != http.StatusCreated {
		t.Fatalf("control continue plan mode: code=%d want 201 out=%v", code, out)
	}
	e.waitRunEnd()
}

func TestForkRequiresAdminForBranchAndWorktree(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	writeT(t, filepath.Join(repo, "f.txt"), "v1\n")
	gitT(t, repo, "add", "f.txt")
	gitT(t, repo, "commit", "-q", "-m", "v1")
	e.m.git.look = func(name string) (string, error) { return "", os.ErrNotExist }

	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{
			ID: thID, Kind: "driven", Agent: "claude", Title: "fork-auth",
			Cwd: repo, Status: "idle", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	h, tok := authOrchServer(t, e)
	path := "/api/orch/threads/" + thID + "/fork"

	for _, strat := range []string{"branch", "worktree"} {
		body := `{"strategy":"` + strat + `","name":"ctrl-` + strat + `"}`
		if code, out := postAuthedJSON(h, path, tok["control"], body); code != http.StatusForbidden {
			t.Fatalf("control fork %s: code=%d want 403 out=%v", strat, code, out)
		}
	}
	for _, strat := range []string{"worktree", "branch"} {
		body := `{"strategy":"` + strat + `","name":"adm-` + strat + `"}`
		if code, out := postAuthedJSON(h, path, tok["admin"], body); code != http.StatusOK {
			t.Fatalf("admin fork %s: code=%d want 200 out=%v", strat, code, out)
		}
	}
}

func TestRevertFileFingerprintActiveRunAndObjectTypes(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	writeT(t, filepath.Join(repo, "src", "main.go"), "package main\n// v1\n")
	gitT(t, repo, "add", "src/main.go")
	gitT(t, repo, "commit", "-q", "-m", "init")
	headSHA := gitT(t, repo, "rev-parse", "HEAD")

	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	otherID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: thID, Kind: "driven", Agent: "claude", Title: "rev",
			Cwd: repo, Status: "idle", CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tx.putThread(&OThread{
			ID: otherID, Kind: "driven", Agent: "claude", Title: "other",
			Cwd: repo, Status: "idle", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	writeT(t, filepath.Join(repo, "src", "main.go"), "package main\n// v2\n")
	diffOut, err := WatchedDiff(repo, "head", "worktree", "src/main.go")
	if err != nil || len(diffOut.Files) != 1 || diffOut.Files[0].Fingerprint == "" {
		t.Fatalf("WatchedDiff missing fingerprint: err=%v diff=%+v", err, diffOut)
	}
	fpV2 := diffOut.Files[0].Fingerprint

	// Missing fingerprint -> 400.
	if code, _ := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go"}`); code != http.StatusBadRequest {
		t.Fatalf("missing fingerprint: code=%d want 400", code)
	}

	// Directory path -> 400.
	if code, _ := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src","fingerprint":"`+fpV2+`"}`); code != http.StatusBadRequest {
		t.Fatalf("directory path src: code=%d want 400", code)
	}

	// Stale fingerprint after worktree edit -> 409, and new edit is preserved.
	writeT(t, filepath.Join(repo, "src", "main.go"), "package main\n// v3-newer\n")
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go","fingerprint":"`+fpV2+`"}`); code != http.StatusConflict {
		t.Fatalf("stale worktree fingerprint: code=%d want 409 out=%v", code, out)
	}
	if got := readT(t, filepath.Join(repo, "src", "main.go")); !strings.Contains(got, "v3-newer") {
		t.Fatalf("stale revert clobbered newer edit: %q", got)
	}

	// Stale fingerprint after index edit (git add) -> 409.
	fpV3 := fileStateFingerprint(repo, "src/main.go")
	gitT(t, repo, "add", "src/main.go")
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go","fingerprint":"`+fpV3+`"}`); code != http.StatusConflict {
		t.Fatalf("stale index fingerprint: code=%d want 409 out=%v", code, out)
	}

	// Active run on thread -> 409.
	fpStaged := fileStateFingerprint(repo, "src/main.go")
	_ = e.store.write(func(tx *orchTx) error {
		th, err := tx.thread(thID)
		if err != nil {
			return err
		}
		th.Status = "running"
		return tx.putThread(th)
	})
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go","fingerprint":"`+fpStaged+`"}`); code != http.StatusConflict {
		t.Fatalf("active thread run: code=%d want 409 out=%v", code, out)
	}
	_ = e.store.write(func(tx *orchTx) error {
		th, err := tx.thread(thID)
		if err != nil {
			return err
		}
		th.Status = "idle"
		if err := tx.putThread(th); err != nil {
			return err
		}
		other, err := tx.thread(otherID)
		if err != nil {
			return err
		}
		other.Status = "running"
		return tx.putThread(other)
	})
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go","fingerprint":"`+fpStaged+`"}`); code != http.StatusConflict {
		t.Fatalf("repoBusy active run: code=%d want 409 out=%v", code, out)
	}
	_ = e.store.write(func(tx *orchTx) error {
		other, err := tx.thread(otherID)
		if err != nil {
			return err
		}
		other.Status = "idle"
		return tx.putThread(other)
	})

	// Gitlink (mode 160000) -> 400.
	gitT(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+headSHA+",submod")
	gitlinkFP := fileStateFingerprint(repo, "submod")
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"submod","fingerprint":"`+firstOf(gitlinkFP, "dummy")+`"}`); code != http.StatusBadRequest {
		t.Fatalf("gitlink path: code=%d want 400 out=%v", code, out)
	}
	gitT(t, repo, "rm", "--cached", "submod")

	// Matching fingerprint -> 200 and restores HEAD content.
	if code, out := postJSON(t, srv.URL+"/api/orch/git/revert-file", `{"threadId":"`+thID+`","path":"src/main.go","fingerprint":"`+fpStaged+`"}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("matching fingerprint revert: code=%d out=%v", code, out)
	}
	if got := readT(t, filepath.Join(repo, "src", "main.go")); got != "package main\n// v1\n" {
		t.Fatalf("file not restored to HEAD: %q", got)
	}
}

func TestNotifyGroupedMultiRequestClearsActionFields(t *testing.T) {
	cfg := &NotifySettings{BatchSec: intPtr(2)}
	n := newTestNotifier(t, cfg)
	n.unit = 100 * time.Millisecond
	live, cancel := n.subscribe()
	defer cancel()

	// First event delivers immediately and preserves single-request metadata.
	n.Emit(notifyEvent{
		Kind:       "needs-you",
		Subkind:    "approval",
		ThreadID:   "claude:s1",
		SessionID:  "claude:s1",
		ApprovalID: "ap_solo",
		Title:      "Bash needs approval",
		Keys:       []string{"ap_solo"},
	})
	first := recvNote(t, live)
	if first.Subkind != "approval" || first.SessionID != "claude:s1" || first.ApprovalID != "ap_solo" {
		t.Fatalf("single request lost metadata: %+v", first)
	}

	// Next two distinct approvals on the same session fold together and clear single-request fields.
	n.Emit(notifyEvent{
		Kind:       "needs-you",
		Subkind:    "approval",
		ThreadID:   "claude:s1",
		SessionID:  "claude:s1",
		ApprovalID: "ap_group_1",
		Title:      "Edit needs approval",
		Keys:       []string{"ap_group_1"},
	})
	n.Emit(notifyEvent{
		Kind:       "needs-you",
		Subkind:    "approval",
		ThreadID:   "claude:s1",
		SessionID:  "claude:s1",
		ApprovalID: "ap_group_2",
		Title:      "Write needs approval",
		Keys:       []string{"ap_group_2"},
	})
	folded := recvNote(t, live)
	if folded.Count != 2 {
		t.Fatalf("expected folded count 2: %+v", folded)
	}
	if folded.Subkind != "" || folded.SessionID != "" || folded.ApprovalID != "" || folded.PromptKey != "" {
		t.Fatalf("multi-request folded notification must clear action fields: %+v", folded)
	}

	// Resolving both underlying keys still resolves the grouped notification.
	n.Resolve("ap_group_1")
	if cur, _ := n.get(folded.ID); cur.Resolved {
		t.Fatalf("grouped notice resolved after only one key ended: %+v", cur)
	}
	n.Resolve("ap_group_2")
	if cur, _ := n.get(folded.ID); !cur.Resolved {
		t.Fatalf("grouped notice did not resolve after both keys ended: %+v", cur)
	}

	// Direct multi-prompt delivery also clears PromptKey, Subkind, SessionID, and ApprovalID.
	n.deliver(foldEvents("needs-you", []notifyEvent{
		{Kind: "needs-you", Subkind: "question", ThreadID: "claude:s1", SessionID: "claude:s1", PromptKey: "tp:claude:s1", Title: "Q1", Keys: []string{"tp:claude:s1"}},
		{Kind: "needs-you", Subkind: "question", ThreadID: "claude:s1", SessionID: "claude:s1", PromptKey: "tp:claude:s2", Title: "Q2", Keys: []string{"tp:claude:s2"}},
	}))
	multiPrompt := recvNote(t, live)
	if multiPrompt.Subkind != "" || multiPrompt.SessionID != "" || multiPrompt.ApprovalID != "" || multiPrompt.PromptKey != "" {
		t.Fatalf("multi-prompt folded notification kept action fields: %+v", multiPrompt)
	}
}
