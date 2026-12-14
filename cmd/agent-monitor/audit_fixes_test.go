package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreTickConcurrentRace(t *testing.T) {
	s := NewStore()
	unsub := s.Subscribe(func(ev ServerEvent) {
		if ev.Session != nil {
			_ = len(ev.Session.RecentEvents)
		}
	})
	defer unsub()

	old := time.Now().Add(-3 * time.Hour).UnixMilli()
	for i := 0; i < 20; i++ {
		id := "s" + string(rune('a'+i))
		s.Upsert(UpsertInput{
			Tool: ToolClaude, SessionID: id, State: StateRunning, HasState: true,
			EventKind: "test", EventText: "init", LastActivityAtOverride: old,
		})
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id := "s" + string(rune('a'+(i%20)))
				s.Upsert(UpsertInput{
					Tool: ToolClaude, SessionID: id, State: StateRunning, HasState: true,
					EventKind: "tick", EventText: "msg",
				})
				s.SetOrigin(ToolClaude, id, "this Mac")
				s.tick()
			}
		}(g)
	}
	wg.Wait()
}

func TestStoreTouchPathMostRecent(t *testing.T) {
	s := NewStore()
	p := "/tmp/shared-transcript.jsonl"
	now := time.Now().UnixMilli()
	s.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "older", State: StateIdle, HasState: true,
		TranscriptPath: p, HasTranscript: true, LastActivityAtOverride: now - 60_000,
	})
	s.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "newer", State: StateIdle, HasState: true,
		TranscriptPath: p, HasTranscript: true, LastActivityAtOverride: now - 5_000,
	})
	var got []string
	unsub := s.Subscribe(func(ev ServerEvent) {
		if ev.Kind == "upsert" && ev.Session != nil {
			got = append(got, ev.Session.ID)
		}
	})
	defer unsub()
	s.Touch("path:" + p)
	if len(got) != 1 || got[0] != "claude:newer" {
		t.Fatalf("Touch(path:...) broadcast %v, want [claude:newer]", got)
	}
}

func writeCursorStateDB(t *testing.T, home, storageJSON string) {
	t.Helper()
	dir := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "state.vscdb")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO ItemTable (key, value) VALUES (?, ?)`,
		"src.vs.platform.reactivestorage.browser.reactiveStorageServiceImpl.persistentStorage.applicationUser", storageJSON); err != nil {
		t.Fatal(err)
	}
}

func TestCursorDesktopModes4HookGate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))

	writeCursorStateDB(t, home, `{"composerState":{"modes4":[{"id":"agent","autoRun":true,"fullAutoRun":true}]}}`)
	if !cursorDesktopFullAuto() {
		t.Fatal("expected fullAutoRun=true from modes4")
	}
	marker := filepath.Join(home, ".agent-monitor", "cursor-hook-gate")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected hook-gate marker file, err=%v", err)
	}

	// Hook-Gate mode holds Cursor desktop approvals (does not auto-allow) and marks shell Passable.
	e := newApprovalEnv(t)
	cursorDesktopRulesFn = readCursorDesktopRules
	ch := e.startHook("cursor", map[string]any{
		"hook_event_name": "beforeShellExecution",
		"conversation_id": "hg1",
		"command":         "git status",
		"cwd":             "/w",
		"cursor_version":  "3.32.10",
	})
	a := e.waitPending()
	e.decide(a.ID, map[string]any{"behavior": "allow"})
	r := <-ch
	if !a.Passable {
		t.Fatal("Hook-Gate shell card must be passable")
	}
	if strings.Contains(strings.Join(a.Notes, "|"), "in its own window") {
		t.Fatalf("Hook-Gate card should not show classic window warning: %q", a.Notes)
	}
	if r.body["permission"] != "allow" {
		t.Fatalf("expected allow reply, got %+v", r.body)
	}

	// Turning fullAutoRun off removes the marker file after cache reset.
	cursorDesktopRulesCache.Lock()
	cursorDesktopRulesCache.at = time.Time{}
	cursorDesktopRulesCache.Unlock()
	writeCursorStateDB(t, home, `{"composerState":{"modes4":[{"id":"agent","autoRun":false,"fullAutoRun":false}]}}`)
	if cursorDesktopFullAuto() {
		t.Fatal("expected fullAutoRun=false")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected hook-gate marker removed, err=%v", err)
	}
}

func TestCursorStopAbortedClearsQueue(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	away := true
	old := cursorAway
	cursorAway = func(string) bool { return away }
	defer func() { cursorAway = old }()

	cursorTake("c_abort")
	cursorQueue("c_abort", "drop me")
	if got := stopCall(t, `{"conversation_id":"c_abort","status":"aborted"}`); len(got) != 0 {
		t.Fatalf("aborted turn must return empty, got %v", got)
	}
	q, _ := cursorChatState("c_abort")["queued"].([]string)
	if len(q) != 1 || q[0] != "drop me" {
		t.Fatalf("aborted desktop turn must keep queued message: %v", q)
	}
	cursorTake("c_abort")
}

func TestCursorDeskAXBridgeRoundTrip(t *testing.T) {
	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)

	pollDone := make(chan struct{})
	var gotOp deskAXOp
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"test-app","axTrusted":true,"cursorRunning":true,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err == nil && len(resp.Ops) > 0 {
			gotOp = resp.Ops[0]
			resBody, _ := json.Marshal(map[string]any{"id": gotOp.ID, "ok": true})
			resRec := httptest.NewRecorder()
			mux.ServeHTTP(resRec, httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(resBody)))
		}
	}()

	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX client never registered")
	}

	st, code, err := cursorSend("idle-ax-1", "hello glass")
	if err != nil || code != 200 || st != "sent" {
		t.Fatalf("cursorSend via desk AX failed: st=%q code=%d err=%v", st, code, err)
	}
	<-pollDone
	if gotOp.Op != "send" || gotOp.ComposerID != "idle-ax-1" || gotOp.Text != "hello glass" {
		t.Fatalf("unexpected op: %+v", gotOp)
	}

	// Clean up test client so other tests see no active desk AX bridge.
	deskAX.Lock()
	delete(deskAX.clients, "test-app")
	deskAX.Unlock()
}

func TestCursorHandoffPrompt(t *testing.T) {
	items := []*OItem{
		{Kind: "user", Text: "fix the login bug"},
		{Kind: "tool", Text: "should be skipped"},
		{Kind: "agent", Text: "I checked auth.go and found the bug."},
	}
	p := buildCursorHandoffPrompt("Login Fix", items, "now add a unit test")
	for _, want := range []string{"Login Fix", "User:\nfix the login bug", "Assistant:\nI checked auth.go", "New request:\nnow add a unit test"} {
		if !strings.Contains(p, want) {
			t.Fatalf("handoff prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "should be skipped") {
		t.Fatalf("tool output leaked into handoff prompt")
	}
}

func TestCursorDesktopModes4AutoRunPolicy(t *testing.T) {
	old := cursorDesktopRulesFn
	defer func() { cursorDesktopRulesFn = old }()

	cursorDesktopRulesFn = func() *cursorDesktopRules {
		return &cursorDesktopRules{
			UseYoloMode:                  false,
			AutoAcceptWebSearchTool:      true,
			WebFetchDomainAllowlist:      []string{"docs.example.com"},
			YoloCommandAllowlist:         []string{"cd", "git status", "git log"},
			YoloCommandDenylist:          []string{"rm -rf"},
			YoloMcpToolsDisabled:         false,
			MCPAllowedTools:              []string{"code-review-graph:semantic_search_nodes"},
			YoloDotFilesDisabled:         true,
			YoloOutsideWorkspaceDisabled: true,
			YoloDeleteFileDisabled:       false,
			Modes4:                       []cursorDesktopModeEntry{{ID: "agent", AutoRun: true, FullAutoRun: false}},
		}
	}

	wsPayload := hookPayload{Cwd: "/w", WorkspaceRoots: []string{"/w"}}
	cases := []struct {
		name string
		tool string
		in   map[string]any
		p    hookPayload
		want string
	}{
		{"read in workspace", "Read", map[string]any{"file_path": "/w/src/a.go"}, wsPayload, "allow"},
		{"read outside workspace blocked", "Read", map[string]any{"file_path": "/Users/rohit/.claude/skills/x.md"}, wsPayload, ""},
		{"web search auto-accept", "WebSearch", map[string]any{"search_term": "go"}, wsPayload, "allow"},
		{"web fetch allowlisted", "WebFetch", map[string]any{"url": "https://docs.example.com/guide"}, wsPayload, "allow"},
		{"web fetch unlisted blocked", "WebFetch", map[string]any{"url": "https://grafana.com/docs"}, wsPayload, ""},
		{"task subagent", "Task", map[string]any{"description": "explore"}, wsPayload, "allow"},
		{"in-workspace edit", "StrReplace", map[string]any{"file_path": "/w/src/a.go"}, wsPayload, "allow"},
		{"dotfile edit blocked", "Write", map[string]any{"file_path": "/w/.env"}, wsPayload, ""},
		{"outside workspace edit blocked", "Write", map[string]any{"file_path": "/other/a.go"}, wsPayload, ""},
		{"in-workspace delete", "Delete", map[string]any{"file_path": "/w/tmp.txt"}, wsPayload, "allow"},
		{"compound allowlisted shell", "Bash", map[string]any{"command": "cd /w && git status && git log -n 5"}, wsPayload, "allow"},
		{"semicolon shell rejected", "Bash", map[string]any{"command": "git status; rm -rf /"}, wsPayload, ""},
		{"background ampersand rejected", "Bash", map[string]any{"command": "git status & whoami"}, wsPayload, ""},
		{"escalated shell rejected", "Bash", map[string]any{"command": "git status", "required_permissions": []any{"all"}}, wsPayload, ""},
		{"auto-review blocked shell rejected", "Bash", map[string]any{"command": "git status"}, hookPayload{Cwd: "/w", raw: map[string]any{"smart_mode_approval_reason": "risky"}}, ""},
		{"allowed mcp", "mcp__code-review-graph__semantic_search_nodes", map[string]any{}, wsPayload, "allow"},
		{"unlisted mcp", "mcp__grafana__query", map[string]any{}, wsPayload, ""},
	}
	for _, tc := range cases {
		if got := cursorDesktopPolicyForPayload(tc.tool, tc.in, tc.p); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestCursorDesktopDeskAXBridgePassesNonDeniedHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))
	writeCursorStateDB(t, home, `{"composerState":{"modes4":[{"id":"agent","autoRun":true,"fullAutoRun":false}]}}`)

	e := newApprovalEnv(t)
	cursorDesktopRulesFn = readCursorDesktopRules
	if _, err := e.s.upsertRule(Rule{Action: "deny", Tool: "Bash", Pattern: "sudo *", Note: "no sudo"}); err != nil {
		t.Fatal(err)
	}

	deskAX.Lock()
	deskAX.clients["bridge-test"] = &deskAXClient{axTrusted: true, cursorRunning: true, seen: time.Now(), wake: make(chan struct{}, 1)}
	deskAX.Unlock()
	defer func() {
		deskAX.Lock()
		delete(deskAX.clients, "bridge-test")
		deskAX.Unlock()
	}()

	// Non-denied desktop tools pass with "allow" so Cursor's own native gate decides without phantom prompts.
	readReq := map[string]any{
		"hook_event_name": "preToolUse",
		"conversation_id": "d_ax",
		"cursor_version":  "3.32.10",
		"tool_name":       "Read",
		"tool_input":      map[string]any{"file_path": "/etc/hosts"},
		"cwd":             "/w",
		"workspace_roots": []string{"/w"},
	}
	if r := <-e.startHook("cursor", readReq); r.body["permission"] != "allow" || len(e.s.pending) != 0 {
		t.Fatalf("desktop Read should pass with allow when desk AX is ready: %+v", r)
	}

	// Deny rules still block before passing to Cursor.
	denyReq := map[string]any{
		"hook_event_name": "beforeShellExecution",
		"conversation_id": "d_ax",
		"cursor_version":  "3.32.10",
		"command":         "sudo rm -rf /",
		"cwd":             "/w",
	}
	if r := <-e.startHook("cursor", denyReq); r.body["permission"] != "deny" {
		t.Fatalf("deny rule bypassed with desk AX ready: %+v", r)
	}
}

func TestCursorNativeQueueAndRemoveRoute(t *testing.T) {
	raw := []byte(`[
		{"id":"q1","query":"run tests next","queuedAtMs":1000,"contextOverride":{"selectedImages":[{"uuid":"i1"}]}},
		{"id":"q2","query":"","richText":"{\"type\":\"doc\",\"content\":[{\"type\":\"paragraph\",\"content\":[{\"type\":\"text\",\"text\":\"from rich text\"}]}]}","queuedAtMs":2000},
		{"id":"q3","query":"","contextOverride":{"selectedImages":[{"uuid":"i2"},{"uuid":"i3"}]}}
	]`)
	got := parseCursorNativeQueue(raw)
	if len(got) != 3 {
		t.Fatalf("expected 3 items, got %+v", got)
	}
	if got[0].Text != "run tests next" || got[0].Images != 1 || got[0].QueuedAtMs != 1000 {
		t.Fatalf("item 0: %+v", got[0])
	}
	if got[1].Text != "from rich text" || got[1].Images != 0 {
		t.Fatalf("item 1: %+v", got[1])
	}
	if got[2].Text != "" || got[2].Images != 2 {
		t.Fatalf("item 2: %+v", got[2])
	}

	// Verify POST /api/cursor/chat/{id}/remove validates text so concurrent shifts never delete the wrong item.
	mux := http.NewServeMux()
	registerCursorSendRoutes(mux)
	cursorTake("qrem1")
	cursorQueue("qrem1", "first")
	cursorQueue("qrem1", "second")
	cursorQueue("qrem1", "third")
	defer cursorTake("qrem1")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/cursor/chat/cursor:qrem1/remove", bytes.NewBufferString(`{"index":0,"text":"second"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("shifted remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	q, _ := cursorChatState("qrem1")["queued"].([]string)
	if len(q) != 2 || q[0] != "first" || q[1] != "third" {
		t.Fatalf("unexpected queue after shifted remove: %v", q)
	}
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest("POST", "/api/cursor/chat/cursor:qrem1/remove", bytes.NewBufferString(`{"index":0,"text":"gone"}`)))
	if rec2.Code != http.StatusConflict {
		t.Fatalf("missing text should return 409, got %d", rec2.Code)
	}
}

func TestCursorDesktopHoldAllTimeoutDoesNotAutoAllow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))
	writeCursorStateDB(t, home, `{"composerState":{"modes4":[{"id":"agent","autoRun":true,"fullAutoRun":false}]}}`)

	e := newApprovalEnv(t)
	e.s.mu.Lock()
	e.s.settings.HoldSeconds = 1
	e.s.settings.ApprovalsMode = approvalsModeHold
	e.s.settings.ModeSet = true
	e.s.mu.Unlock()
	cursorDesktopRulesFn = readCursorDesktopRules
	req := map[string]any{
		"hook_event_name": "beforeShellExecution",
		"conversation_id": "d_hold_exp",
		"cursor_version":  "3.32.10",
		"command":         "git status",
		"cwd":             "/w",
	}
	res := <-e.startHook("cursor", req)
	if res.body["permission"] != "ask" {
		t.Fatalf("holdAll timeout must fall back to ask, not allow: %+v", res)
	}
}

func TestCursorAnswerWaitDismissesPromptImmediately(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	now := time.Now().UnixMilli()
	cid := "ans-chat-1"

	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"Answer test"}')`,
		cid, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?), (?, ?)`,
		"composerConvHeaders:"+cid+":000000", `[{"bubbleId":"b1","type":2}]`,
		"bubbleId:"+cid+":b1", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-ans-1","rawArgs":"{\"command\":\"python3 check.py\"}","additionalData":{"status":"pending","reviewData":{"status":"Requested"}}}}`,
	); err != nil {
		t.Fatal(err)
	}
	clearCursorWaitCache()
	t.Cleanup(func() {
		cancelCursorAfter(cid)
		clearCursorWaitCache()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, cid)
		delete(cursorDismissed.at, cid)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+cid+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "ans-bridge")
		deskAX.Unlock()
	})

	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	var opCount int
	var newerGen uint64
	var opMu sync.Mutex
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"ans-bridge","axTrusted":true,"cursorRunning":true,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
			for _, op := range resp.Ops {
				// Simulate a newer hook worker registering while manual answer A is in flight.
				cursorAfterMu.Lock()
				cursorAfterMu.seq++
				g := cursorAfterMu.seq
				cursorAfterMu.gen[cid] = g
				cursorAfterMu.Unlock()
				opMu.Lock()
				opCount++
				newerGen = g
				opMu.Unlock()
				rb, _ := json.Marshal(map[string]any{"id": op.ID, "ok": true})
				mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
			}
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX client did not register")
	}

	pushed := make(chan string, 4)
	unsub := v3Bus.subscribe(func(e V3Event) {
		if k, _ := e["kind"].(string); k == "needs-you" {
			select {
			case pushed <- k:
			default:
			}
		}
	})
	defer unsub()

	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 || items[0].SessionID != "cursor:"+cid {
		t.Fatalf("needsYouCursor before answer = %+v", items)
	}
	key := items[0].PromptKey
	code, err := cursorAnswerWait("cursor:"+cid, "yes", key)
	if err != nil || code != http.StatusOK {
		t.Fatalf("cursorAnswerWait failed: code=%d err=%v", code, err)
	}
	<-pollDone

	// Completing answer A must preserve newer cursorAfterDecision generations registered while A was in flight.
	opMu.Lock()
	wantGen := newerGen
	opMu.Unlock()
	cursorAfterMu.Lock()
	gotGen := cursorAfterMu.gen[cid]
	cursorAfterMu.Unlock()
	if wantGen == 0 || gotGen != wantGen {
		t.Fatalf("cursorAnswerWait cancelled newer cursorAfterDecision gen: got=%d want=%d", gotGen, wantGen)
	}

	// While state.vscdb still shows the bubble as pending, needsYouCursor must stay empty.
	if after := needsYouCursor(map[string]bool{}); len(after) != 0 {
		t.Fatalf("needsYouCursor still surfaced answered prompt: %+v", after)
	}
	select {
	case <-pushed:
	default:
		t.Fatal("expected needs-you V3 push after cursorAnswerWait")
	}

	// Even after the 10s promptAnswered window expires, the dismissed bubble must return 409 without another AX call.
	promptAnswerMu.Lock()
	delete(promptAnswered, "cursor:"+cid+"\x00"+key)
	promptAnswerMu.Unlock()
	if code2, err2 := cursorAnswerWait("cursor:"+cid, "yes", key); code2 != http.StatusConflict || err2 == nil {
		t.Fatalf("repeat cursorAnswerWait = (%d, %v), want 409 conflict", code2, err2)
	}
	opMu.Lock()
	gotOps := opCount
	opMu.Unlock()
	if gotOps != 1 {
		t.Fatalf("expected 1 AX op, got %d", gotOps)
	}
}

func TestCursorPendingBubbleIgnoresNonApprovalTools(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	put := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)`, k, b); err != nil {
			t.Fatal(err)
		}
	}

	// task_v2 running without ReviewData must not surface as a human approval card.
	put("composerConvHeaders:chat-task:0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	put("bubbleId:chat-task:b1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "tc-t1",
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	if _, _, ok := cursorPendingBubble(db, "chat-task"); ok {
		t.Fatal("task_v2 without ReviewData must not report pending approval")
	}

	// task with non-pending ReviewData must not surface.
	put("composerConvHeaders:chat-task-none:0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	put("bubbleId:chat-task-none:b1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task", "status": "loading", "toolCallId": "tc-t2",
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "none"}},
		},
	})
	if _, _, ok := cursorPendingBubble(db, "chat-task-none"); ok {
		t.Fatal("task with reviewData.status=none must not report pending approval")
	}

	// Already-approved shell command still in status=loading must not surface.
	put("composerConvHeaders:chat-approved:0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	put("bubbleId:chat-approved:b1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "toolCallId": "tc-sh-done",
			"rawArgs":        `{"command":"sleep 5"}`,
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "Approved"}},
		},
	})
	if _, _, ok := cursorPendingBubble(db, "chat-approved"); ok {
		t.Fatal("shell command with reviewData.status=Approved must not report pending approval")
	}

	// Parallel turn: skip running task_v2 and still catch real pending run_terminal_command_v2.
	put("composerConvHeaders:chat-parallel:0", []cursorBubbleHead{
		{BubbleID: "b1", Type: 2},
		{BubbleID: "b2", Type: 2},
	})
	put("bubbleId:chat-parallel:b1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "toolCallId": "tc-sh-live",
			"rawArgs":        `{"command":"python3 probe.py"}`,
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "Requested"}},
		},
	})
	put("bubbleId:chat-parallel:b2", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "tc-t-live",
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	bkey, msg, ok := cursorPendingBubble(db, "chat-parallel")
	if !ok || bkey == "" || !strings.Contains(msg, "python3 probe.py") {
		t.Fatalf("expected pending shell approval behind task_v2, got ok=%v bkey=%q msg=%q", ok, bkey, msg)
	}
}

func TestCursorAfterDecisionDismissesAcceptedBubble(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	home := os.Getenv("HOME")
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))
	writeCursorStateDB(t, home, `{"composerState":{"modes4":[{"id":"agent","autoRun":true,"fullAutoRun":false}]}}`)
	cursorDesktopRulesCache.Lock()
	cursorDesktopRulesCache.at = time.Time{}
	cursorDesktopRulesCache.Unlock()

	now := time.Now().UnixMilli()
	cid := "after-chat-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"After decision test"}')`,
		cid, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?), (?, ?)`,
		"composerConvHeaders:"+cid+":000000", `[{"bubbleId":"b1","type":2}]`,
		"bubbleId:"+cid+":b1", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-after-1","rawArgs":"{\"command\":\"python3 run.py\"}","additionalData":{"status":"pending","reviewData":{"status":"Requested"}}}}`,
	); err != nil {
		t.Fatal(err)
	}
	bkey, _, ok := cursorPendingBubble(db, cid)
	if !ok || bkey == "" {
		t.Fatal("expected pending bubble before cursorAfterDecision")
	}

	oldInterval, oldMax := cursorAfterPollInterval, cursorAfterPollMax
	cursorAfterPollInterval = 15 * time.Millisecond
	cursorAfterPollMax = 12
	clearCursorWaitCache()
	t.Cleanup(func() {
		cancelCursorAfter(cid)
		cursorAfterPollInterval = oldInterval
		cursorAfterPollMax = oldMax
		clearCursorWaitCache()
		cursorDesktopRulesCache.Lock()
		cursorDesktopRulesCache.at = time.Time{}
		cursorDesktopRulesCache.Unlock()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, cid)
		delete(cursorDismissed.at, cid)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+cid+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "after-bridge")
		deskAX.Unlock()
	})

	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	var gotOp deskAXOp
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"after-bridge","axTrusted":true,"cursorRunning":true,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil && len(resp.Ops) > 0 {
			gotOp = resp.Ops[0]
			rb, _ := json.Marshal(map[string]any{"id": gotOp.ID, "ok": true})
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX client did not register")
	}

	pushed := make(chan struct{}, 4)
	unsub := v3Bus.subscribe(func(e V3Event) {
		if k, _ := e["kind"].(string); k == "needs-you" {
			select {
			case pushed <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	cursorAfterDecision(hookCursor, &Approval{SessionID: "cursor:" + cid, Cwd: "/w"}, approvalDecision{Behavior: "allow"})
	select {
	case <-pollDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cursorAfterDecision did not send accept via desk AX")
	}
	if gotOp.Op != "accept" || gotOp.ComposerID != cid {
		t.Fatalf("unexpected desk AX op: %+v", gotOp)
	}

	// Wait for goroutine cleanup and dismissal to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cursorAfterMu.Lock()
		_, stillRunning := cursorAfterMu.gen[cid]
		cursorAfterMu.Unlock()
		if !stillRunning && cursorIsDismissed(cid, bkey) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cursorIsDismissed(cid, bkey) {
		t.Fatal("expected cursorAfterDecision to dismiss accepted bubble")
	}
	if items := needsYouCursor(map[string]bool{}); len(items) != 0 {
		t.Fatalf("needsYouCursor still returned bubble accepted by cursorAfterDecision: %+v", items)
	}
	select {
	case <-pushed:
	case <-time.After(time.Second):
		t.Fatal("expected needs-you V3 push after cursorAfterDecision accepted bubble")
	}
	if code, err := cursorAnswerWait("cursor:"+cid, "yes", "cursor-wait:"+cid+":"+bkey); code != http.StatusConflict || err == nil {
		t.Fatalf("follow-up cursorAnswerWait after cursorAfterDecision = (%d, %v), want 409 conflict", code, err)
	}
}
