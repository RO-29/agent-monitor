package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func resetClaudeDeskGlobals(t *testing.T) {
	t.Helper()
	prevStore := store
	prevOpen := openClaudeDesktopApp
	prevFront := claudeFrontBundleFn
	prevIdle := macIdle
	prevAlive := ownerPidAliveFn
	prevPS := psCommandsFn
	prevPanes := tmuxPanesFn

	t.Cleanup(func() {
		store = prevStore
		openClaudeDesktopApp = prevOpen
		claudeFrontBundleFn = prevFront
		macIdle = prevIdle
		ownerPidAliveFn = prevAlive
		psCommandsFn = prevPS
		tmuxPanesFn = prevPanes

		claudeDeskAX.Lock()
		claudeDeskAX.clients = map[string]*claudeDeskAXClient{}
		claudeDeskAX.waiters = map[string]chan claudeDeskAXResult{}
		claudeDeskAX.Unlock()

		claudeDeskQueue.Lock()
		claudeDeskQueue.loadedPath = ""
		claudeDeskQueue.q = map[string][]string{}
		claudeDeskQueue.draining = map[string]bool{}
		claudeDeskQueue.Unlock()

		claudeDeskDismissed.Lock()
		claudeDeskDismissed.loadedPath = ""
		claudeDeskDismissed.items = map[string]time.Time{}
		claudeDeskDismissed.ephemeral = map[string]time.Time{}
		claudeDeskDismissed.Unlock()
	})
}

func TestClaudeDesktopScanAndLookup(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	nowMs := time.Now().UnixMilli()
	ccDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "claude-code-sessions", "org1", "ws1")
	waitDir := filepath.Join(ccDir, "waiting-input")
	limitDir := filepath.Join(ccDir, "limit-held")
	laDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "local-agent-mode-sessions", "org1", "ws1")
	skipDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "local-agent-mode-sessions", "skills-plugin", "v1")
	for _, d := range []string{ccDir, waitDir, limitDir, laDir, skipDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeJSONFile := func(p string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeJSONFile(filepath.Join(ccDir, "local_desk_1.json"), map[string]any{
		"sessionId":                    "local_desk_1",
		"cliSessionId":                 "cli-uuid-1",
		"cwd":                          "/tmp/proj-a",
		"originCwd":                    "/tmp/proj-origin",
		"title":                        "Refactor auth middleware",
		"model":                        "claude-opus-4-6",
		"effort":                       "high",
		"permissionMode":               "acceptEdits",
		"isArchived":                   false,
		"createdAt":                    nowMs - 60000,
		"turnOpenAt":                   nowMs - 5000,
		"lastActivityAt":               nowMs - 1000,
		"lastFocusedAt":                nowMs - 1000,
		"interruptedAtPermissionsCard": true,
		"postTurnSummary": map[string]any{
			"status_category": "blocked",
			"headline":        "Needs shell approval",
		},
	})
	writeJSONFile(filepath.Join(waitDir, "local_desk_1.json"), map[string]any{
		"cliSessionId": "cli-uuid-1",
		"message":      "Allow git push?",
	})
	writeJSONFile(filepath.Join(limitDir, "local_desk_1.json"), map[string]any{"cliSessionId": "cli-uuid-1"})
	writeJSONFile(filepath.Join(laDir, "local_agent_1.json"), map[string]any{
		"sessionId":      "local_agent_1",
		"cliSessionId":   "cli-la-1",
		"cwd":            "/tmp/proj-b",
		"title":          "Local Agent Task",
		"model":          "claude-sonnet-4-6",
		"permissionMode": "default",
		"lastActivityAt": nowMs - 2000,
	})
	writeJSONFile(filepath.Join(skipDir, "local_ignored.json"), map[string]any{
		"sessionId":    "local_ignored",
		"cliSessionId": "cli-ignored",
	})

	meta := claudeDesktopMeta("cli-uuid-1")
	if meta == nil {
		t.Fatal("expected metadata for cli-uuid-1")
	}
	if meta.LocalID != "local_desk_1" || meta.Title != "Refactor auth middleware" || meta.Effort != "high" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if !meta.WaitingInput || meta.WaitingMessage != "Allow git push?" || !meta.LimitHeld || !meta.InterruptedAtPermissionsCard {
		t.Fatalf("expected waiting/limit/perm flags set: %+v", meta)
	}
	if claudeDesktopMeta("local_desk_1") == nil {
		t.Fatal("expected lookup by localId")
	}
	if claudeDesktopMeta("cli-ignored") != nil {
		t.Fatal("expected skills-plugin session to be skipped")
	}

	st := NewStore()
	store = st
	syncClaudeDesktopSessions(st)

	if !isClaudeDesktopSession("claude:cli-uuid-1") || !isClaudeDesktopSession("cli-la-1") {
		t.Fatal("expected Claude Desktop and local-agent sessions to be recognized")
	}
	if isClaudeDesktopSession("codex:cli-uuid-1") || isClaudeDesktopSession("claude:unknown-session") {
		t.Fatal("unexpected true from isClaudeDesktopSession")
	}
	got := st.Get("claude:cli-uuid-1")
	if got == nil {
		t.Fatal("expected synced session in store")
	}
	if got.Entrypoint != "claude-desktop" || got.Model != "claude-opus-4-6" || got.Mode != "acceptEdits" || got.State != StateAwaitingPermission {
		t.Fatalf("unexpected store session: %+v", got)
	}
	la := st.Get("claude:cli-la-1")
	if la == nil || la.Entrypoint != "local-agent" || la.Mode != "manual" {
		t.Fatalf("unexpected local-agent store session: %+v", la)
	}
}

func TestClaudeDeskNeedsYouAndAnswerWait(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	nowMs := time.Now().UnixMilli()
	ccDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "claude-code-sessions", "org1", "ws1")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"sessionId":                    "local_perm_1",
		"cliSessionId":                 "cli-perm-1",
		"cwd":                          "/tmp/work",
		"title":                        "Deploy check",
		"lastActivityAt":               nowMs,
		"interruptedAtPermissionsCard": true,
		"postTurnSummary":              map[string]any{"status_category": "blocked", "headline": "Waiting on Bash approval"},
	})
	if err := os.WriteFile(filepath.Join(ccDir, "local_perm_1.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	// Held sessions must be suppressed from needsYouClaudeDesktop.
	if items := needsYouClaudeDesktop(map[string]bool{"claude:cli-perm-1": true}); len(items) != 0 {
		t.Fatalf("expected held session to be skipped, got %d", len(items))
	}

	items := needsYouClaudeDesktop(map[string]bool{})
	if len(items) != 1 {
		t.Fatalf("expected 1 needs-you item, got %d", len(items))
	}
	item := items[0]
	if !strings.HasPrefix(item.PromptKey, "claude-wait:cli-perm-1:") || item.SessionID != "claude:cli-perm-1" {
		t.Fatalf("unexpected item: %+v", item)
	}
	if item.Answerable {
		t.Fatal("expected Answerable=false when bridge is disconnected")
	}

	// Wrong key for session returns 409 Conflict.
	if code, err := claudeDesktopAnswerWait("claude:cli-perm-1", "dismiss", "claude-wait:other:perm:1"); err == nil || code != http.StatusConflict {
		t.Fatalf("expected 409 conflict for mismatched key, got %d %v", code, err)
	}

	// Connect a fake AX bridge client to receive the accept op.
	client := &claudeDeskAXClient{axTrusted: true, appRunning: true, proto: 1, seen: time.Now(), wake: make(chan struct{}, 1)}
	claudeDeskAX.Lock()
	claudeDeskAX.clients["test-app"] = client
	claudeDeskAX.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := claudeDesktopAnswerWait("claude:cli-perm-1", "yes", item.PromptKey)
		done <- err
	}()

	select {
	case <-client.wake:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AX bridge op")
	}
	claudeDeskAX.Lock()
	if len(client.ops) != 1 || client.ops[0].Op != "accept" || client.ops[0].Mode != "once" {
		claudeDeskAX.Unlock()
		t.Fatalf("unexpected bridge ops: %+v", client.ops)
	}
	opID := client.ops[0].ID
	ch := claudeDeskAX.waiters[opID]
	claudeDeskAX.Unlock()
	ch <- claudeDeskAXResult{ok: true}

	if err := <-done; err != nil {
		t.Fatalf("expected nil error on accept, got %v", err)
	}
	// Answering must immediately dismiss the item.
	if after := needsYouClaudeDesktop(map[string]bool{}); len(after) != 0 {
		t.Fatalf("expected item to be dismissed after answer, got %d", len(after))
	}
}

func TestClaudeDeskBridgeRoutesAndQueue(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	st := NewStore()
	store = st
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "desk-chat-1", Cwd: "/tmp/repo", HasCwd: true,
		State: StateRunning, HasState: true, Entrypoint: "claude-desktop", HasEntrypoint: true,
		Model: "claude-opus-4-6", HasModel: true, Mode: "acceptEdits", HasMode: true,
	})

	mux := http.NewServeMux()
	registerClaudeDeskRoutes(mux)

	// Poll registers the bridge client and records a live pending card.
	pollBody := `{"appId":"desk-1","axTrusted":true,"appRunning":true,"proto":1,"wait":0,"pendingCard":{"windowTitle":"Deploy","summary":"Allow rm -rf?","buttons":["Allow once","Deny"]}}`
	req := httptest.NewRequest("POST", "/api/claude-desk/bridge/poll", strings.NewReader(pollBody))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Status reports ready.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/claude-desk/bridge/status", nil))
	var statusResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil || statusResp["ready"] != true {
		t.Fatalf("unexpected status response: %s", rec.Body.String())
	}

	// Send while running queues the message.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:desk-chat-1/send", strings.NewReader(`{"text":"follow up"}`)))
	var sendResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sendResp); err != nil || sendResp["status"] != "queued" {
		t.Fatalf("expected queued response, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Chat status matches exact JSON contract with queued slice populated.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/claude-desk/chat/claude:desk-chat-1", nil))
	var chatResp struct {
		SessionID     string   `json:"sessionId"`
		BridgeReady   bool     `json:"bridgeReady"`
		DeskConnected bool     `json:"deskConnected"`
		AXTrusted     bool     `json:"axTrusted"`
		AppRunning    bool     `json:"appRunning"`
		Running       bool     `json:"running"`
		CanSend       bool     `json:"canSend"`
		DeliveryMode  string   `json:"deliveryMode"`
		Queued        []string `json:"queued"`
		Model         string   `json:"model"`
		Mode          string   `json:"mode"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chatResp); err != nil {
		t.Fatalf("bad chat json: %v", err)
	}
	if chatResp.SessionID != "desk-chat-1" || !chatResp.BridgeReady || !chatResp.Running || chatResp.DeliveryMode != "queue" || len(chatResp.Queued) != 1 || chatResp.Queued[0] != "follow up" {
		t.Fatalf("unexpected chat status: %+v", chatResp)
	}

	// Clear empties the queue.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:desk-chat-1/clear", nil))
	if rec.Code != http.StatusOK || len(claudeDeskQueuedList("desk-chat-1")) != 0 {
		t.Fatalf("expected queue cleared, code=%d len=%d", rec.Code, len(claudeDeskQueuedList("desk-chat-1")))
	}

	// Direct send when idle dispatches AX op and resolves via /bridge/result.
	st.SetState(ToolClaude, "desk-chat-1", StateAwaitingInput, "")
	locked := `{"appId":"desk-1","axTrusted":true,"appRunning":true,"screenLocked":true,"proto":1}`
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/claude-desk/bridge/poll", strings.NewReader(locked)))
	state := claudeDeskChatState("desk-chat-1")
	if state["bridgeReady"] != false || state["canSend"] != true || state["deliveryMode"] != "queue-until-unlock" {
		t.Fatalf("locked bridge state: %+v", state)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/desk-chat-1/send", strings.NewReader(`{"text":"later"}`)))
	if rec.Code != 200 || len(claudeDeskQueuedList("desk-chat-1")) != 1 {
		t.Fatalf("locked send: %d %s", rec.Code, rec.Body.String())
	}
	unlock := strings.Replace(pollBody, `"wait":0`, `"wait":1`, 1)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/bridge/poll", strings.NewReader(unlock)))
	var released struct{ Ops []claudeDeskAXOp }
	if json.Unmarshal(rec.Body.Bytes(), &released) != nil || len(released.Ops) != 1 || released.Ops[0].Text != "later" || released.Ops[0].SessionID != "desk-chat-1" {
		t.Fatalf("unlock dispatch: %s", rec.Body.String())
	}
	ack, _ := json.Marshal(map[string]any{"id": released.Ops[0].ID, "ok": true})
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/claude-desk/bridge/result", bytes.NewReader(ack)))
	sendDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:desk-chat-1/send", strings.NewReader(`{"text":"hello now"}`)))
		sendDone <- rr
	}()

	var opID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		claudeDeskAX.Lock()
		c := claudeDeskAX.clients["desk-1"]
		if c != nil && len(c.ops) > 0 {
			opID = c.ops[0].ID
			c.ops = nil
		}
		claudeDeskAX.Unlock()
		if opID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if opID == "" {
		t.Fatal("expected send op on AX bridge")
	}

	resBody, _ := json.Marshal(map[string]any{"id": opID, "ok": true})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/bridge/result", bytes.NewReader(resBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("result status=%d", rec.Code)
	}

	finalRec := <-sendDone
	if finalRec.Code != http.StatusOK || !strings.Contains(finalRec.Body.String(), `"sent"`) {
		t.Fatalf("expected sent response, got %d %s", finalRec.Code, finalRec.Body.String())
	}

	// Open fallback when bridge is disconnected calls openClaudeDesktopApp.
	claudeDeskAX.Lock()
	claudeDeskAX.clients = map[string]*claudeDeskAXClient{}
	claudeDeskAX.Unlock()
	opened := false
	openClaudeDesktopApp = func() error { opened = true; return nil }
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:desk-chat-1/open", nil))
	if rec.Code != http.StatusOK || !opened {
		t.Fatalf("expected open fallback to run, code=%d opened=%v", rec.Code, opened)
	}
}

func TestClaudeDesktopInFront(t *testing.T) {
	resetClaudeDeskGlobals(t)
	claudeFrontBundleFn = func() (string, error) {
		return `"CFBundleIdentifier"="com.anthropic.claudefordesktop"`, nil
	}
	macIdle = func() time.Duration { return 5 * time.Second }
	if !claudeDesktopInFront("claude:abc") {
		t.Fatal("expected true when Claude Desktop is frontmost and idle < 30s")
	}
	macIdle = func() time.Duration { return 45 * time.Second }
	if claudeDesktopInFront("claude:abc") {
		t.Fatal("expected false when Mac idle >= 30s")
	}
	macIdle = func() time.Duration { return 2 * time.Second }
	claudeFrontBundleFn = func() (string, error) {
		return `"CFBundleIdentifier"="com.googlecode.iterm2"`, nil
	}
	if claudeDesktopInFront("claude:abc") {
		t.Fatal("expected false when another app is frontmost")
	}
}

func TestClaudeHooksElicitationAndStopFailure(t *testing.T) {
	st := NewStore()
	sidStr := "hook-test-1"
	handleHook(st, ToolClaude, ClaudeHookPayload{
		SessionID: sidStr, Cwd: "/tmp/p", HookEventName: "SessionStart", PermissionMode: "acceptEdits",
	})
	if s := st.Get("claude:" + sidStr); s == nil || s.Mode != "acceptEdits" || s.State != StateRunning {
		t.Fatalf("unexpected after SessionStart: %+v", s)
	}

	// Notification elicitation_dialog -> StateAwaitingPermission.
	handleHook(st, ToolClaude, ClaudeHookPayload{
		SessionID: sidStr, Cwd: "/tmp/p", HookEventName: "Notification", NotificationType: "elicitation_dialog", Message: "Provide token",
	})
	if s := st.Get("claude:" + sidStr); s.State != StateAwaitingPermission {
		t.Fatalf("expected StateAwaitingPermission on elicitation_dialog, got %s", s.State)
	}

	// SubagentStart / SubagentStop / PermissionDenied / PostToolUseFailure must not clobber StateAwaitingPermission.
	for _, ev := range []string{"SubagentStart", "SubagentStop", "PermissionDenied", "PostToolUseFailure"} {
		handleHook(st, ToolClaude, ClaudeHookPayload{SessionID: sidStr, Cwd: "/tmp/p", HookEventName: ev, ToolName: "Bash"})
		if s := st.Get("claude:" + sidStr); s.State != StateAwaitingPermission {
			t.Fatalf("event %s clobbered StateAwaitingPermission -> %s", ev, s.State)
		}
	}

	// ElicitationResult resumes StateRunning.
	handleHook(st, ToolClaude, ClaudeHookPayload{SessionID: sidStr, Cwd: "/tmp/p", HookEventName: "ElicitationResult"})
	if s := st.Get("claude:" + sidStr); s.State != StateRunning {
		t.Fatalf("expected StateRunning on ElicitationResult, got %s", s.State)
	}

	// Elicitation sets StateAwaitingPermission.
	handleHook(st, ToolClaude, ClaudeHookPayload{SessionID: sidStr, Cwd: "/tmp/p", HookEventName: "Elicitation", Message: "Pick environment"})
	if s := st.Get("claude:" + sidStr); s.State != StateAwaitingPermission {
		t.Fatalf("expected StateAwaitingPermission on Elicitation, got %s", s.State)
	}

	// StopFailure transitions to StateAwaitingInput.
	handleHook(st, ToolClaude, ClaudeHookPayload{SessionID: sidStr, Cwd: "/tmp/p", HookEventName: "StopFailure", Message: "rate limited"})
	if s := st.Get("claude:" + sidStr); s.State != StateAwaitingInput {
		t.Fatalf("expected StateAwaitingInput on StopFailure, got %s", s.State)
	}
}

func TestClaudeTailAgentNameAndSystemNonRunning(t *testing.T) {
	tmp := t.TempDir()
	tp := filepath.Join(tmp, "tail-sess-1.jsonl")
	if err := os.WriteFile(tp, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	st := NewStore()
	sessID := "tail-sess-1"
	fixedAt := time.Now().Add(-10 * time.Minute).UnixMilli()
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: sessID, Cwd: tmp, HasCwd: true,
		State: StateAwaitingInput, HasState: true, LastActivityAtOverride: fixedAt,
	})

	ensureClaudeTail(st, tp, sessID, tmp)
	t.Cleanup(func() {
		claudeTailMu.Lock()
		if closeFn := claudeTails[sessID]; closeFn != nil {
			closeFn()
			delete(claudeTails, sessID)
		}
		claudeTailMu.Unlock()
	})

	lines := strings.Join([]string{
		`{"type":"agent-name","agentName":"Billing Audit"}`,
		`{"type":"system","subtype":"turn_duration","durationMs":1200}`,
		`{"type":"system","subtype":"stop_hook_summary","hookErrors":[]}`,
		`{"type":"system","subtype":"informational","content":"saved"}`,
		`{"type":"system","subtype":"compact_boundary"}`,
	}, "\n") + "\n"
	f, err := os.OpenFile(tp, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(lines)
	_ = f.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := st.Get("claude:" + sessID); s != nil && s.Title == "Billing Audit" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)

	got := st.Get("claude:" + sessID)
	if got == nil {
		t.Fatal("missing session")
	}
	if got.Title != "Billing Audit" {
		t.Fatalf("expected title updated from agent-name, got %q", got.Title)
	}
	if got.State != StateAwaitingInput {
		t.Fatalf("expected state to stay awaiting_input (not flap to running), got %s", got.State)
	}
}

func TestClaudeLiveSessionFilesAndBundledDesktopProcess(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, ".claude"))

	sessDir := filepath.Join(tmp, ".claude", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	liveRec, _ := json.Marshal(map[string]any{
		"pid": 4242, "sessionId": "sess-live", "cwd": "/tmp/a",
		"entrypoint": "cli", "status": "running", "tmux": "work:@1.%9",
	})
	deadRec, _ := json.Marshal(map[string]any{
		"pid": 9999, "sessionId": "sess-dead", "cwd": "/tmp/b",
		"entrypoint": "cli", "status": "running",
	})
	_ = os.WriteFile(filepath.Join(sessDir, "4242.json"), liveRec, 0o600)
	_ = os.WriteFile(filepath.Join(sessDir, "9999.json"), deadRec, 0o600)

	ownerPidAliveFn = func(pid int) bool { return pid == 4242 || pid == 5151 }
	psCommandsFn = func() string {
		return "5151 /Users/rohit/Library/Application Support/Claude/claude-code/2.1.0/claude --resume sess-desk\n"
	}
	tmuxPanesFn = func() ([]TmuxPane, error) { return nil, nil }

	o := liveSessionOwner("claude:sess-live")
	if o == nil || o.Pid != 4242 || o.Tmux != "work" || o.Pane != "%9" || o.Entrypoint != "cli" || o.Status != "running" {
		t.Fatalf("unexpected live session file owner: %+v", o)
	}
	if dead := liveSessionOwner("claude:sess-dead"); dead != nil {
		t.Fatalf("expected dead pid session to be ignored, got %+v", dead)
	}
	desk := liveSessionOwner("claude:sess-desk")
	if desk == nil || desk.Pid != 5151 || desk.Kind != "claude-desktop" {
		t.Fatalf("expected claude-desktop process owner, got %+v", desk)
	}
}

func TestClaudeOrchAndParserAdditions(t *testing.T) {
	// Non-blocking hook error produces muted notice item instead of error card.
	notice := claudeErrorItem(&wClaudeLine{
		Attachment: &struct {
			Type        string          `json:"type"`
			Envelopes   []string        `json:"envelopes"`
			HookName    string          `json:"hookName"`
			Stderr      string          `json:"stderr"`
			Content     string          `json:"content"`
			Prompt      json.RawMessage `json:"prompt"`
			CommandMode string          `json:"commandMode"`
			Origin      *wOrigin        `json:"origin"`
		}{Type: "hook_non_blocking_error", HookName: "Stop", Stderr: "warning"},
	}, 1000)
	if notice == nil || notice.Kind != "other" || notice.Status != "completed" || notice.Command != "hook" {
		t.Fatalf("unexpected non-blocking hook item: %+v", notice)
	}

	// Elicitation schema -> questions and accept/decline/cancel replies.
	qs, types := claudeElicitationQuestions(map[string]any{
		"properties": map[string]any{
			"confirm": map[string]any{"type": "boolean", "title": "Confirm deploy"},
			"retries": map[string]any{"type": "integer", "title": "Retries"},
		},
	})
	if len(qs) != 2 {
		t.Fatalf("expected 2 elicitation questions, got %d", len(qs))
	}
	acc := claudeElicitationResponse(qs, types, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"confirm": "true", "retries": "3"},
	}, "decided")
	content, _ := acc["content"].(map[string]any)
	if acc["action"] != "accept" || content["confirm"] != true || content["retries"] != int64(3) {
		t.Fatalf("unexpected elicitation accept: %+v", acc)
	}
	if dec := claudeElicitationResponse(qs, types, approvalDecision{Behavior: "deny"}, "decided"); dec["action"] != "decline" {
		t.Fatalf("expected decline, got %+v", dec)
	}
	if can := claudeElicitationResponse(qs, types, approvalDecision{Behavior: "deny"}, "expired"); can["action"] != "cancel" {
		t.Fatalf("expected cancel on expired, got %+v", can)
	}

	// ExitPlanMode PlanMode -> updatedPermissions setMode.
	permResp := claudePermissionResponse(&Approval{ToolName: "ExitPlanMode", Kind: "plan"}, map[string]any{"plan": "Step 1"}, approvalDecision{
		Behavior: "allow", PlanMode: "acceptEdits",
	})
	perms, _ := permResp["updatedPermissions"].([]any)
	if len(perms) != 1 {
		t.Fatalf("expected 1 updatedPermission for PlanMode, got %+v", permResp)
	}

	// claudeArgs includes --forward-subagent-text and claudeAskRules includes the new tools.
	args := claudeArgs(&OThread{NativeID: "s1", PermissionMode: "manual"}, false, nil)
	if !slices.Contains(args, "--forward-subagent-text") {
		t.Fatalf("expected --forward-subagent-text in claudeArgs: %v", args)
	}
	ask := claudeAskRules(&OThread{}, "default", false)
	for _, tool := range []string{"Agent", "CronCreate", "RemoteTrigger", "Monitor", "PowerShell"} {
		if !slices.Contains(ask, tool) {
			t.Fatalf("expected %s in claudeAskRules: %v", tool, ask)
		}
	}

	// listAgentModels("claude") includes models with 5 effort options.
	models := listAgentModels("claude", "")
	if len(models) == 0 {
		t.Fatal("expected non-empty claude model list")
	}
	firstRow, _ := models[0].(map[string]any)
	efforts, _ := firstRow["efforts"].([]string)
	if !slices.Equal(efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("unexpected claude effort options: %+v", firstRow)
	}

	// transcriptPermissionMode recognizes all 6 Claude permission modes.
	tmp := t.TempDir()
	for _, tc := range []struct{ raw, want string }{
		{"acceptEdits", "acceptEdits"},
		{"auto", "auto"},
		{"bypassPermissions", "bypassPermissions"},
		{"manual", "manual"},
		{"default", "manual"},
		{"dontAsk", "dontAsk"},
		{"plan", "plan"},
	} {
		p := filepath.Join(tmp, tc.raw+".jsonl")
		_ = os.WriteFile(p, []byte(`{"type":"permission-mode","permissionMode":"`+tc.raw+`"}`+"\n"), 0o600)
		if got := transcriptPermissionMode(p); got != tc.want {
			t.Fatalf("transcriptPermissionMode(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestClaudeDeskNativeIdentity(t *testing.T) {
	id := "44444444-4444-4444-4444-444444444444"
	if claudeDeskNativeID(&claudeDesktopSession{CLISessionID: id}) != id {
		t.Fatal("lost native resume identity")
	}
	for _, m := range []*claudeDesktopSession{nil, {CLISessionID: "local_chat"}, {CLISessionID: id, IsArchived: true}, {CLISessionID: id, WaitingInput: true}, {CLISessionID: id, InterruptedAtPermissionsCard: true}, {CLISessionID: id, PermissionMode: "bypassPermissions"}} {
		if claudeDeskNativeID(m) != "" {
			t.Fatal("accepted unsafe native resume")
		}
	}
}
