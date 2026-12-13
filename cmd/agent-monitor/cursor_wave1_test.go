package main

import (
	"context"
	"database/sql"
	"encoding/hex"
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

func TestCursorHookGateTimeoutDeniesAndDenyRuleWins(t *testing.T) {
	e := newApprovalEnv(t)
	e.s.mu.Lock()
	e.s.settings.HoldSeconds = 1
	e.s.mu.Unlock()

	if _, err := e.s.upsertRule(Rule{Action: "deny", Tool: "Bash", Pattern: "sudo *", Note: "no sudo"}); err != nil {
		t.Fatal(err)
	}
	cursorDesktopInFront = func() bool { return true }
	cursorDesktopSelectedChatFn = func() string { return "d1" }
	cursorDesktopRulesFn = func() *cursorDesktopRules {
		return &cursorDesktopRules{
			UseYoloMode:             true,
			YoloEnableRunEverything: true,
			YoloCommandAllowlist:    []string{"sudo *"},
		}
	}

	// Deny rules must win even when Cursor is frontmost and has a permissive allowlist.
	denyReq := map[string]any{
		"hook_event_name": "preToolUse",
		"conversation_id": "d1",
		"cursor_version":  "3.32.10",
		"tool_name":       "Shell",
		"tool_input":      `{"command":"sudo ls"}`,
		"cwd":             "/w",
	}
	if r := <-e.startHook("cursor", denyReq); r.body["permission"] != "deny" || r.body["decision"] != "deny" {
		t.Fatalf("deny rule bypassed: %+v", r)
	}

	// In Hook-Gate mode, a preToolUse hold timeout must deny rather than fail open.
	cursorDesktopInFront = func() bool { return false }
	waitReq := map[string]any{
		"hook_event_name": "preToolUse",
		"conversation_id": "d2",
		"cursor_version":  "3.32.10",
		"tool_name":       "Shell",
		"tool_input":      `{"command":"echo wait"}`,
		"cwd":             "/w",
	}
	select {
	case r := <-e.startHook("cursor", waitReq):
		if r.body["permission"] != "deny" || r.body["decision"] != "deny" {
			t.Fatalf("Hook-Gate preToolUse timeout did not deny: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preToolUse hold did not time out")
	}
}

func TestCursorStopRaceAndWSEnvelope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	oldAway := cursorAway
	cursorAway = func(string) bool { return true }
	t.Cleanup(func() { cursorAway = oldAway })

	// Verify "cursor" WS event uses the {kind, key, payload} envelope.
	var evMu sync.Mutex
	var gotEvents []V3Event
	unsub := v3Bus.subscribe(func(e V3Event) {
		if e["kind"] == "cursor" {
			evMu.Lock()
			gotEvents = append(gotEvents, e)
			evMu.Unlock()
		}
	})
	defer unsub()

	publishCursorChat("env-chat")
	evMu.Lock()
	if len(gotEvents) == 0 {
		evMu.Unlock()
		t.Fatal("expected cursor WS event")
	}
	ev := gotEvents[len(gotEvents)-1]
	evMu.Unlock()
	if ev["key"] != "cursor:env-chat" {
		t.Fatalf("cursor event key = %v, want cursor:env-chat", ev["key"])
	}
	if _, ok := ev["payload"].(map[string]any); !ok {
		t.Fatalf("cursor event missing payload map: %+v", ev)
	}

	// Hammer stop hold, queue, and release concurrently to verify no panic or listeningSince leak.
	mux := http.NewServeMux()
	registerCursorSendRoutes(mux)
	raw := "race-chat"
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: raw, State: StateRunning, HasState: true})

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			req := httptest.NewRequest("POST", "/api/approvals/hook/cursor-stop", strings.NewReader(`{"conversation_id":"`+raw+`","status":"completed"}`)).WithContext(ctx)
			handleCursorStop(httptest.NewRecorder(), req)
		}()
		go func() {
			defer wg.Done()
			cursorQueue(raw, "ping")
		}()
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", "/api/cursor/chat/"+raw+"/release", nil)
			mux.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()

	req := httptest.NewRequest("POST", "/api/cursor/chat/"+raw+"/release", nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	cursorMsgs.Lock()
	_, hasHold := cursorMsgs.holds[raw]
	_, hasSince := cursorMsgs.since[raw]
	delete(cursorMsgs.q, raw)
	cursorMsgs.Unlock()
	if hasHold || hasSince {
		t.Fatalf("release leaked state: hasHold=%v hasSince=%v", hasHold, hasSince)
	}
}

func TestServeSessionChildrenCursor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	parentID, childID := "par-cursor-1", "sub-cursor-1"
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: parentID, State: StateRunning, HasState: true,
		TranscriptPath: cursorDeskPrefix + parentID, HasTranscript: true,
	})
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: childID, State: StateRunning, HasState: true,
		TranscriptPath: cursorDeskPrefix + childID, HasTranscript: true,
	})
	cursorRecordSub(cursorSub{ID: childID, Parent: parentID, Name: "Explore", Type: "explore", Started: time.Now().UnixMilli()})
	t.Cleanup(func() {
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, childID)
		cursorSubs.mu.Unlock()
	})

	rec := httptest.NewRecorder()
	serveSessionChildren(rec, "cursor:"+parentID)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out SessionChildren
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Count != 1 || len(out.Children) != 1 || out.Children[0].SessionID != "cursor:"+childID {
		t.Fatalf("unexpected children: %+v", out)
	}
}

func TestCursorItemCacheIsolatesThreadID(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rootID := strings.Repeat("aa", 32)
	msgID := strings.Repeat("bb", 32)
	msgBytes, _ := hex.DecodeString(msgID)
	rootBlob := append([]byte{0x0a, 0x20}, msgBytes...)
	metaJSON := `{"latestRootBlobId":"` + rootID + `","createdAt":1700000000000}`
	for _, q := range []string{
		`CREATE TABLE meta (key TEXT, value TEXT)`,
		`CREATE TABLE blobs (id TEXT, data BLOB)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES('0', ?)`, hex.EncodeToString([]byte(metaJSON))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO blobs(id, data) VALUES(?, ?), (?, ?)`,
		rootID, rootBlob,
		msgID, []byte(`{"role":"user","content":[{"type":"text","text":"<user_query>hello</user_query>"}]}`),
	); err != nil {
		t.Fatal(err)
	}

	items1, _, err := cursorItemsFor("cursor:t1", dir)
	if err != nil || len(items1) != 1 {
		t.Fatalf("first read: %v %d", err, len(items1))
	}
	items2, _, err := cursorItemsFor("cursor:t2", dir)
	if err != nil || len(items2) != 1 {
		t.Fatalf("second read: %v %d", err, len(items2))
	}
	if items1[0].ThreadID != "cursor:t1" || items2[0].ThreadID != "cursor:t2" {
		t.Fatalf("cache leaked threadID: %q vs %q", items1[0].ThreadID, items2[0].ThreadID)
	}
	if items1[0].ID == items2[0].ID {
		t.Fatalf("cache reused item ID across threadIDs: %q", items1[0].ID)
	}
}

func TestCleanCursorUserTextAndBubbleItems(t *testing.T) {
	// Extract user_query using the last closing tag and keep image attachment notes.
	wrapped := "<user_info>OS: darwin</user_info>\n<image_files><image_file>a.png</image_file></image_files>\n<user_query>Explain </user_query> inside code</user_query>"
	got, notice := cleanCursorUserText(wrapped)
	if notice || got != "Explain </user_query> inside code\n[1 image attached]" {
		t.Fatalf("user_query clean: got=%q notice=%v", got, notice)
	}

	// Plain user text without <user_query> is kept after stripping XML wrappers.
	plain, notice := cleanCursorUserText("<timestamp>Monday, Dec 14, 2026, 1:00 PM (UTC+0:00)</timestamp><system_reminder>hidden</system_reminder>fix tests")
	if notice || plain != "fix tests" {
		t.Fatalf("plain clean: got=%q notice=%v", plain, notice)
	}

	// Condense system_notification into a compact summary.
	sys := "<system_notification><title>Audit worker</title><status>completed</status><user_visible_high_level_summary>Checked all routes.</user_visible_high_level_summary><raw>15kb noise</raw></system_notification>"
	cond, notice := cleanCursorUserText(sys)
	if !notice || !strings.HasPrefix(cond, "[Subagent completed]") || !strings.Contains(cond, "Checked all routes.") || strings.Contains(cond, "15kb noise") {
		t.Fatalf("system_notification clean: got=%q notice=%v", cond, notice)
	}

	// Split standalone closed and trailing unclosed <think> envelopes.
	thinks, text := splitCursorThinking("<think>first</think>Answer\n<think>streaming")
	if len(thinks) != 2 || thinks[0] != "first" || thinks[1] != "streaming" || text != "Answer" {
		t.Fatalf("splitCursorThinking: thinks=%v text=%q", thinks, text)
	}

	// Verify bubble ID newline sanitization, cancelled status handling, and non-stuck final run.
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	cid := "arch-chat-1"
	heads := []cursorBubbleHead{
		{BubbleID: "b1\nline2", Type: 1, CreatedAt: "2026-12-13T10:00:00Z"},
		{BubbleID: "b2\r\ntool", Type: 2, CreatedAt: "2026-12-13T10:00:01Z"},
		{BubbleID: "b3", Type: 1, CreatedAt: "2026-12-13T10:00:02Z"},
		{BubbleID: "b4", Type: 2, CreatedAt: "2026-12-13T10:00:03Z"},
	}
	put := func(bid string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "bubbleId:"+cid+":"+bid, b); err != nil {
			t.Fatal(err)
		}
	}
	put(heads[0].BubbleID, map[string]any{"type": 1, "text": "first prompt"})
	put(heads[1].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "run_terminal_command_v2", "status": "loading", "rawArgs": `{"command":"sleep 10"}`,
	}})
	put(heads[2].BubbleID, map[string]any{"type": 1, "text": "second prompt"})
	put(heads[3].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "run_terminal_command_v2", "status": "loading", "rawArgs": `{"command":"rm -rf /tmp/x"}`,
		"additionalData": map[string]any{"status": "cancelled"},
	}})

	items, runs := cursorBubbleItems(db, "cursor:"+cid, cid, heads, 1700000000000)
	for _, it := range items {
		if strings.ContainsAny(it.ID, "\n\r") {
			t.Fatalf("unsanitized item ID: %q", it.ID)
		}
	}
	for _, r := range runs {
		if strings.ContainsAny(r.ID, "\n\r") {
			t.Fatalf("unsanitized run ID: %q", r.ID)
		}
	}
	if len(items) != 4 || items[1].Status != "completed" {
		t.Fatalf("orphan started tool was not closed on new user turn: %+v", items)
	}
	if items[3].Status != "failed" {
		t.Fatalf("cancelled additionalData.status = %q, want failed", items[3].Status)
	}
	if len(runs) != 2 || runs[1].Status != "completed" {
		t.Fatalf("aborted final run stuck as %q, want completed", runs[1].Status)
	}
}

func TestCursorPendingBubbleStopsAtUserTurnAndDismiss(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	now := time.Now().UnixMilli()
	put := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	pendingBubble := map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-pending",
			"rawArgs":        `{"command":"git status"}`,
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "Requested"}},
		},
	}

	// Chat A: stale pending tool followed by a newer user turn must NOT report pending.
	put("composerConvHeaders:chat-a:0", []cursorBubbleHead{
		{BubbleID: "t1", Type: 2},
		{BubbleID: "u2", Type: 1},
	})
	put("bubbleId:chat-a:t1", pendingBubble)
	put("bubbleId:chat-a:u2", map[string]any{"type": 1, "text": "moving on"})
	if _, _, ok := cursorPendingBubble(db, "chat-a"); ok {
		t.Fatal("stale pending bubble before newer user turn must be ignored")
	}

	// Chat B: stale pending tool followed by a completed assistant reply must NOT report pending.
	put("composerConvHeaders:chat-b:0", []cursorBubbleHead{
		{BubbleID: "t1", Type: 2},
		{BubbleID: "a2", Type: 2},
	})
	put("bubbleId:chat-b:t1", pendingBubble)
	put("bubbleId:chat-b:a2", map[string]any{"type": 2, "text": "All done."})
	if _, _, ok := cursorPendingBubble(db, "chat-b"); ok {
		t.Fatal("stale pending bubble before completed assistant reply must be ignored")
	}

	// Chat C: live pending bubble shows in needsYouCursor and disappears after cursorDismissWait.
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Live wait"}')`,
		"chat-c", now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	put("composerData:chat-c", map[string]any{"status": "aborted"})
	put("composerConvHeaders:chat-c:0", []cursorBubbleHead{{BubbleID: "t1", Type: 2}})
	put("bubbleId:chat-c:t1", pendingBubble)

	bkey, _, ok := cursorPendingBubble(db, "chat-c")
	if !ok || bkey == "" {
		t.Fatal("expected live pending bubble on chat-c")
	}
	cursorWaitCache.Lock()
	cursorWaitCache.stamp = ""
	cursorWaitCache.at = time.Time{}
	cursorWaitCache.Unlock()
	t.Cleanup(func() {
		cursorDismissed.Lock()
		delete(cursorDismissed.m, "chat-c")
		delete(cursorDismissed.at, "chat-c")
		cursorDismissed.Unlock()
	})

	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 || items[0].SessionID != "cursor:chat-c" {
		t.Fatalf("needsYouCursor before dismiss: %+v", items)
	}
	cursorDismissWait("chat-c", items[0].PromptKey)
	if after := needsYouCursor(map[string]bool{}); len(after) != 0 {
		t.Fatalf("needsYouCursor after dismiss still has items: %+v", after)
	}
}

func TestSplitCursorThinkingPreservesCodeAndProse(t *testing.T) {
	// Literal <think> in inline code or fenced blocks must never truncate assistant answers.
	codeAns := "Here is an example:\nconst tag = \"<think>\";\n```ts\n<think>\nconst x = 1;\n```\nDone."
	thinks, body := splitCursorThinking(codeAns)
	if len(thinks) != 0 {
		t.Fatalf("unexpected thinking extracted from literal code: %#v", thinks)
	}
	if body != codeAns {
		t.Fatalf("assistant answer altered:\ngot:  %q\nwant: %q", body, codeAns)
	}

	// Standalone <think> envelopes and streaming unclosed envelopes still split cleanly.
	env := "<think>\nCheck config\n</think>\nFinal answer\n<think>\nStill thinking"
	thinks, body = splitCursorThinking(env)
	if len(thinks) != 2 || thinks[0] != "Check config" || thinks[1] != "Still thinking" || body != "Final answer" {
		t.Fatalf("envelope split failed: thinks=%#v body=%q", thinks, body)
	}
}

func TestCursorWorkspaceFolderJSONC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	wsDir := filepath.Join(home, "workspaces")
	apiDir := filepath.Join(wsDir, "api")
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(wsDir, "app.code-workspace")
	jsonc := `{
		// leading comment with "quoted" text
		/* block comment */
		"folders": [
			{ "path": "./api", },
		],
	}`
	if err := os.WriteFile(wsFile, []byte(jsonc), 0o644); err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "workspaceStorage", "ws-jsonc")
	if err := os.MkdirAll(storage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage, "workspace.json"), []byte(`{"workspace":"file://`+wsFile+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cursorWorkspaceFolder("ws-jsonc"); got != apiDir {
		t.Fatalf("JSONC workspace folder: got %q, want %q", got, apiDir)
	}

	// Broken workspace JSON must not cache the workspace file's parent directory.
	badFile := filepath.Join(wsDir, "bad.code-workspace")
	if err := os.WriteFile(badFile, []byte(`{not valid`), 0o644); err != nil {
		t.Fatal(err)
	}
	badStorage := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "workspaceStorage", "ws-bad")
	if err := os.MkdirAll(badStorage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badStorage, "workspace.json"), []byte(`{"workspace":"file://`+badFile+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cursorWorkspaceFolder("ws-bad"); got != "" {
		t.Fatalf("invalid workspace JSON must not fall back to parent dir: got %q", got)
	}
}

func TestCursorDesktopCacheInvalidatesOnSessionIdle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	gs := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage")
	if err := os.MkdirAll(gs, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(gs, "state.vscdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	cid := "cache-idle-chat"
	put := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, b); err != nil {
			t.Fatal(err)
		}
	}
	put("composerData:"+cid, map[string]any{
		"createdAt": 1700000000000, "lastUpdatedAt": 1700000005000, "status": "completed",
		"fullConversationHeadersOnly": []cursorBubbleHead{
			{BubbleID: "u1", Type: 1},
			{BubbleID: "a1", Type: 2},
		},
	})
	put("bubbleId:"+cid+":u1", map[string]any{"type": 1, "text": "hi", "createdAt": "2026-01-01T00:00:00Z"})
	put("bubbleId:"+cid+":a1", map[string]any{"type": 2, "text": "done", "createdAt": "2026-01-01T00:00:05Z"})

	// While session is StateRunning, run stays "running" in cache.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true})
	_, runs1, err := cursorDesktopItems("cursor:"+cid, cid)
	if err != nil || len(runs1) != 1 || runs1[0].Status != "running" {
		t.Fatalf("expected running run while session active: err=%v runs=%+v", err, runs1)
	}
	stampRunning := cursorDesktopItemsStamp(cid)

	// Once stop transitions session to StateIdle without DB writes, cache must invalidate immediately.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: cid, State: StateIdle, HasState: true})
	stampIdle := cursorDesktopItemsStamp(cid)
	if stampIdle == stampRunning {
		t.Fatalf("items stamp did not change across running->idle: %q", stampIdle)
	}
	_, runs2, err := cursorDesktopItems("cursor:"+cid, cid)
	if err != nil || len(runs2) != 1 || runs2[0].Status != "completed" {
		t.Fatalf("expected completed run after session became idle: err=%v runs=%+v", err, runs2)
	}
}

func TestCursorStopCancelPreservesQueuedMessage(t *testing.T) {
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	raw := "cancel-preserve-chat"
	cursorMsgs.Lock()
	delete(cursorMsgs.holds, raw)
	delete(cursorMsgs.since, raw)
	delete(cursorMsgs.q, raw)
	cursorMsgs.Unlock()
	t.Cleanup(func() {
		cursorMsgs.Lock()
		delete(cursorMsgs.holds, raw)
		delete(cursorMsgs.since, raw)
		delete(cursorMsgs.q, raw)
		cursorMsgs.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/api/approvals/hook/cursor-stop", strings.NewReader(`{"conversation_id":"`+raw+`"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleCursorStop(rec, req)
	}()

	// Wait until handleCursorStop has registered its live hold.
	deadline := time.Now().Add(2 * time.Second)
	held := false
	for time.Now().Before(deadline) {
		cursorMsgs.Lock()
		held = cursorMsgs.holds[raw] != nil
		cursorMsgs.Unlock()
		if held {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !held {
		cancel()
		<-done
		t.Skip("cursorAway returned false on this host")
	}

	// Queue a message without waking the hold, then cancel the HTTP request context.
	cursorMsgs.Lock()
	cursorMsgs.q[raw] = append(cursorMsgs.q[raw], "keep me")
	cursorMsgs.Unlock()
	cancel()
	<-done

	cursorMsgs.Lock()
	left := append([]string(nil), cursorMsgs.q[raw]...)
	holdLeft := cursorMsgs.holds[raw]
	cursorMsgs.Unlock()
	if holdLeft != nil {
		t.Fatal("expected hold to be unregistered after context cancellation")
	}
	if len(left) != 1 || left[0] != "keep me" {
		t.Fatalf("cancelled stop hook must preserve queued message, got %#v", left)
	}
}
