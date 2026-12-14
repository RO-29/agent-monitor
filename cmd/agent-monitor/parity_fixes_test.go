package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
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
	if len(f.typed) != 1 || f.typed[0] != "steer msg⏎" || len(f.sent) != 0 {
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
