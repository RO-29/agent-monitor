package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSyncClaudeDesktopNoopDismissalAndPostTurnFields(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	nowMs := time.Now().UnixMilli()
	ccDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "claude-code-sessions", "org1", "ws1")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(ccDir, "local_noop_1.json")
	writeSess := func(v map[string]any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sessFile, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeSess(map[string]any{
		"sessionId":         "local_noop_1",
		"cliSessionId":      "cli-noop-1",
		"cwd":               "/tmp/proj",
		"title":             "Audit Check",
		"model":             "claude-opus-4-6",
		"permissionMode":    "acceptEdits",
		"lastActivityAt":    nowMs,
		"lastTurnEdgeAt":    nowMs - 500,
		"latestUserFrameAt": nowMs - 1000,
		"postTurnSummary": map[string]any{
			"status_category": "done",
			"status_detail":   "Approve database migration",
			"needs_action":    true,
		},
	})

	meta := claudeDesktopMeta("cli-noop-1")
	if meta == nil {
		t.Fatal("expected parsed claudeDesktopSession")
	}
	if meta.PostTurnSummary.StatusDetail != "Approve database migration" || !meta.PostTurnSummary.NeedsAction {
		t.Fatalf("expected status_detail and needs_action parsed, got %+v", meta.PostTurnSummary)
	}
	if meta.LastTurnEdgeAt != nowMs-500 || meta.LatestUserFrameAt != nowMs-1000 {
		t.Fatalf("expected turn timestamps parsed, got edge=%d frame=%d", meta.LastTurnEdgeAt, meta.LatestUserFrameAt)
	}

	st := NewStore()
	store = st
	syncClaudeDesktopSessions(st)
	seq1 := st.Seq()
	syncClaudeDesktopSessions(st)
	if st.Seq() != seq1 {
		t.Fatalf("expected second syncClaudeDesktopSessions to be a no-op, seq %d -> %d", seq1, st.Seq())
	}

	// Distinct why messages for disconnected, AX untrusted, and app not running.
	items := needsYouClaudeDesktop(map[string]bool{})
	if len(items) != 1 {
		t.Fatalf("expected 1 needs-you item from needs_action, got %d", len(items))
	}
	if items[0].Message != "Approve database migration" {
		t.Fatalf("expected status_detail message, got %q", items[0].Message)
	}
	whyDisconnected := items[0].Why

	claudeDeskAX.Lock()
	claudeDeskAX.clients["app1"] = &claudeDeskAXClient{axTrusted: false, appRunning: true, proto: 1, seen: time.Now(), wake: make(chan struct{}, 1)}
	claudeDeskAX.Unlock()
	whyNoAX := needsYouClaudeDesktop(map[string]bool{})[0].Why

	claudeDeskAX.Lock()
	claudeDeskAX.clients["app1"].axTrusted = true
	claudeDeskAX.clients["app1"].appRunning = false
	claudeDeskAX.Unlock()
	whyAppOff := needsYouClaudeDesktop(map[string]bool{})[0].Why

	if whyDisconnected == whyNoAX || whyNoAX == whyAppOff || whyDisconnected == whyAppOff {
		t.Fatalf("expected distinct why strings, got disconnected=%q noAX=%q appOff=%q", whyDisconnected, whyNoAX, whyAppOff)
	}

	// Persisted dismissal survives simulated daemon restart and >15m elapsed time.
	key := items[0].PromptKey
	claudeDeskDismissWait(key)
	if _, err := os.Stat(claudeDeskDismissedPath()); err != nil {
		t.Fatalf("expected dismissal file persisted on disk: %v", err)
	}
	claudeDeskDismissed.Lock()
	claudeDeskDismissed.loadedPath = ""
	claudeDeskDismissed.items = map[string]time.Time{}
	claudeDeskDismissed.Unlock()
	if !claudeDeskIsDismissed(key, time.Now().Add(2*time.Hour)) {
		t.Fatal("expected dismissed prompt to stay dismissed across restart and past 15 minutes")
	}

	// Clearing interruptedAtPermissionsCard clears StateAwaitingPermission.
	st.SetState(ToolClaude, "cli-noop-1", StateAwaitingPermission, "old perm")
	syncClaudeDesktopSessions(st)
	if got := st.Get("claude:cli-noop-1"); got == nil || got.State == StateAwaitingPermission {
		t.Fatalf("expected StateAwaitingPermission cleared when waitingPerm=false, got %+v", got)
	}
}

func TestClaudeTailAwaySummaryApiRequestRouteAndOngoingHookAttach(t *testing.T) {
	tmp := t.TempDir()
	tp := filepath.Join(tmp, "ongoing-1.jsonl")
	if err := os.WriteFile(tp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st := NewStore()
	sessID := "ongoing-1"
	t.Cleanup(func() {
		claudeTailMu.Lock()
		if closeFn := claudeTails[sessID]; closeFn != nil {
			closeFn()
			delete(claudeTails, sessID)
		}
		claudeTailMu.Unlock()
	})

	// Ongoing hook (not SessionStart) must attach the transcript tail.
	handleHook(st, ToolClaude, ClaudeHookPayload{
		SessionID: sessID, Cwd: tmp, TranscriptPath: tp, HookEventName: "PostToolUse", ToolName: "Read",
	})
	if !claudeTailed(sessID) {
		t.Fatal("expected handleHook on PostToolUse to attach ensureClaudeTail")
	}

	st.SetState(ToolClaude, sessID, StateAwaitingInput, "")
	f, err := os.OpenFile(tp, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"system","subtype":"away_summary","content":"idle"}` + "\n" +
		`{"type":"api-request-route","route":"direct"}` + "\n" +
		`{"type":"agent-name","agentName":"Still Idle"}` + "\n")
	_ = f.Close()
	WakeTail(tp)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := st.Get("claude:" + sessID); s != nil && s.Title == "Still Idle" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := st.Get("claude:" + sessID)
	if got == nil || got.Title != "Still Idle" {
		t.Fatalf("expected tail to process records, got %+v", got)
	}
	if got.State != StateAwaitingInput {
		t.Fatalf("expected away_summary and api-request-route to keep StateAwaitingInput, got %s", got.State)
	}
}

func TestHandleCursorStopSkipsHoldForSubagents(t *testing.T) {
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	subID := "sub-stop-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subID, State: StateRunning, HasState: true})

	body := `{"conversation_id":"sub-stop-1","parent_agent_id":"parent-1","status":"completed","model":"claude-4.5-sonnet","input_tokens":120,"output_tokens":45,"cache_read_tokens":30}`
	req := httptest.NewRequest("POST", "/hooks/cursor-stop", strings.NewReader(body))
	rec := httptest.NewRecorder()

	start := time.Now()
	handleCursorStop(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected immediate return for subagent stop, took %v", elapsed)
	}
	got := st.Get(sid(ToolCursor, subID))
	if got == nil || got.State != StateIdle {
		t.Fatalf("expected subagent marked idle, got %+v", got)
	}
	if got.Model != "claude-4.5-sonnet" || got.Tokens.Input != 120 || got.Tokens.Output != 45 || got.Tokens.CacheRead != 30 {
		t.Fatalf("expected model and tokens recorded, got model=%q tokens=%+v", got.Model, got.Tokens)
	}
}

func TestHookHandlerIgnoresCursorPayloadsOnClaudeEndpoint(t *testing.T) {
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	h := hookHandler(ToolClaude)
	cases := []struct {
		name string
		body string
		id   string
	}{
		{
			name: "cursor_version field",
			body: `{"session_id":"cur-v1","cursor_version":"2.5.0","hook_event_name":"PreToolUse","cwd":"/tmp/w"}`,
			id:   "cur-v1",
		},
		{
			name: "cursor transcript path",
			body: `{"session_id":"cur-p1","transcript_path":"/Users/rohit/.cursor/projects/x/agent-transcripts/cur-p1/cur-p1.jsonl","hook_event_name":"SessionStart","cwd":"/tmp/w"}`,
			id:   "cur-p1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/events/claude", strings.NewReader(tc.body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", rec.Code)
			}
			if s := st.Get(sid(ToolClaude, tc.id)); s != nil {
				t.Fatalf("expected cursor payload on /events/claude to be ignored, created %+v", s)
			}
			if s := st.Get(sid(ToolCursor, tc.id)); s != nil {
				t.Fatalf("expected cursor payload on /events/claude to not create cursor session, created %+v", s)
			}
		})
	}
}

func TestCursorPendingSkippingSyntheticNoticeAndIdempotentAnswer(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	cid := "cid-pending-test"
	heads := []cursorBubbleHead{
		{BubbleID: "b-group-done", Type: 2, Grouping: &cursorBubbleGrouping{ToolFormerStatus: "completed"}},
		{BubbleID: "b-running", Type: 2},
		{BubbleID: "b-started", Type: 2},
		{BubbleID: "b-pending", Type: 2},
	}
	compJSON, _ := json.Marshal(map[string]any{"fullConversationHeadersOnly": heads})
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "composerData:"+cid, compJSON); err != nil {
		t.Fatal(err)
	}
	insertBubble := func(bid string, body any) {
		b, _ := json.Marshal(body)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "bubbleId:"+cid+":"+bid, b); err != nil {
			t.Fatal(err)
		}
	}
	// b-group-done intentionally has no bubbleId row; grouping.toolFormerStatus="completed" skips reading it.
	insertBubble("b-running", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "rawArgs": `{"command":"sleep 1"}`,
			"additionalData": map[string]any{"status": "running"},
		},
	})
	insertBubble("b-started", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "rawArgs": `{"command":"sleep 2"}`,
			"additionalData": map[string]any{"status": "pending", "startedAtMs": time.Now().UnixMilli()},
		},
	})
	insertBubble("b-pending", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "rawArgs": "",
			"params":         `{"command":"git push origin main"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})

	clearCursorWaitCache()
	infos := cursorPendingBubbleInfo(db, cid)
	if len(infos) != 1 || infos[0].seq != 3 || infos[0].bkey == "" {
		t.Fatalf("expected only b-pending (seq=3) to be returned, got %+v", infos)
	}
	if infos[0].toolName != "run_terminal_command_v2" || !strings.Contains(infos[0].toolHint, "git push origin main") {
		t.Fatalf("expected fallback params hint, got tool=%q hint=%q", infos[0].toolName, infos[0].toolHint)
	}

	// Synthetic subagent follow-up trailer must attach inside current run rather than opening a user turn.
	txt, isNotice := cleanCursorUserText("Perform any necessary follow-up actions in response to the subagent completion above and report back.")
	if !isNotice || txt == "" {
		t.Fatalf("expected synthetic subagent trailer to set isNotice=true, got txt=%q isNotice=%v", txt, isNotice)
	}
	uHeads := []cursorBubbleHead{
		{BubbleID: "u1", Type: 1, CreatedAt: "2026-12-15T10:00:00Z"},
		{BubbleID: "a1", Type: 2, CreatedAt: "2026-12-15T10:00:01Z"},
		{BubbleID: "u2", Type: 1, CreatedAt: "2026-12-15T10:00:02Z"},
	}
	cidNotice := "cid-notice-test"
	insertNoticeBubble := func(bid string, body any) {
		b, _ := json.Marshal(body)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "bubbleId:"+cidNotice+":"+bid, b); err != nil {
			t.Fatal(err)
		}
	}
	insertNoticeBubble("u1", map[string]any{"type": 1, "text": "Fix the tests"})
	insertNoticeBubble("a1", map[string]any{"type": 2, "text": "Running subagent"})
	insertNoticeBubble("u2", map[string]any{"type": 1, "text": "<system_notification>subagent completed</system_notification>"})
	items, runs := cursorBubbleItems(db, "cursor:"+cidNotice, cidNotice, uHeads, 0)
	if len(runs) != 1 {
		t.Fatalf("expected 1 run (synthetic notice attached inside current run), got %d", len(runs))
	}
	if len(items) != 3 || items[2].Kind == "user" {
		t.Fatalf("expected synthetic notice item not to be Kind=user, got items=%+v", items)
	}

	// Idempotent same-answer repeat on cursorAnswerWaitStatus returns 200 OK (already=true); different answer returns 409.
	key := "cursor-wait:cid-idem:b1"
	sentKey := sid(ToolCursor, "cid-idem") + "\x00" + key
	promptAnswerMu.Lock()
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sent", answer: "yes"}
	promptAnswerMu.Unlock()
	t.Cleanup(func() {
		promptAnswerMu.Lock()
		delete(promptAnswered, sentKey)
		promptAnswerMu.Unlock()
	})

	if code, already, err := cursorAnswerWaitStatus("cursor:cid-idem", "yes", key); code != http.StatusOK || !already || err != nil {
		t.Fatalf("expected idempotent 200 already=true, got code=%d already=%v err=%v", code, already, err)
	}
	if code, _, err := cursorAnswerWaitStatus("cursor:cid-idem", "no", key); code != http.StatusConflict || err == nil {
		t.Fatalf("expected 409 Conflict for mismatched repeat answer, got code=%d err=%v", code, err)
	}
}

func TestBioPolicyDismissExemptionAndCursorPromptRisk(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	clearCursorWaitCache()
	t.Cleanup(clearCursorWaitCache)

	now := time.Now().UnixMilli()
	insertWait := func(cid, bid, bubbleJSON string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"Test chat"}')`,
			cid, now-1000, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, '{"status":"aborted","lastUpdatedAt":1}'), (?, ?), (?, ?)`,
			"composerData:"+cid,
			"composerConvHeaders:"+cid+":000000", `[{"bubbleId":"`+bid+`","type":2}]`,
			"bubbleId:"+cid+":"+bid, bubbleJSON,
		); err != nil {
			t.Fatal(err)
		}
	}
	insertWait("c-low", "b1", `{"type":2,"toolFormerData":{"name":"ask_question","status":"loading","toolCallId":"tc-low","rawArgs":"{\"question\":\"Pick an option\"}","additionalData":{"status":"pending"}}}`)
	insertWait("c-med", "b2", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-med","rawArgs":"{\"command\":\"npm test\"}","additionalData":{"status":"pending"}}}`)
	insertWait("c-high", "b3", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-high","rawArgs":"{\"command\":\"gcloud --project highlevel-backend compute ssh vm\"}","additionalData":{"status":"pending"}}}`)

	live := cursorWaiting(true)
	keyByID := map[string]string{}
	fpByID := map[string]string{}
	for _, w := range live {
		fp := cursorWaitFP(w)
		fpByID[w.ID] = fp
		keyByID[w.ID] = "cursor-wait:" + w.ID + ":" + fp
	}
	if len(keyByID) != 3 {
		t.Fatalf("expected 3 live cursor waits, got %+v", live)
	}

	// Poison cursorWaitCache with a stale low-risk entry for c-high; cursorPromptRisk must bypass cache via cursorWaiting(true).
	cursorWaitCache.Lock()
	cursorWaitCache.list = []cursorWait{
		{ID: "c-high", BubbleKey: fpByID["c-high"], PromptKind: "question", Message: "stale low"},
	}
	cursorWaitCache.Unlock()

	post := func(path, body string) *http.Request {
		return httptest.NewRequest("POST", path, strings.NewReader(body))
	}

	// Terminal prompt dismiss (no desktop prefix or tp: prefix) must NOT be exempt.
	if needs, risk, _ := bioPolicy(post("/api/session/prompt/s1", `{"answer":"dismiss"}`), LevelControl); !needs || risk != "high" {
		t.Fatalf("terminal dismiss without key must require bio high, got needs=%v risk=%q", needs, risk)
	}
	if needs, risk, _ := bioPolicy(post("/api/session/prompt/s1", `{"answer":"dismiss","key":"tp:s1"}`), LevelControl); !needs || risk != "high" {
		t.Fatalf("terminal dismiss with tp: key must require bio high, got needs=%v risk=%q", needs, risk)
	}
	// Desktop cursor-wait: and claude-wait: dismiss remain exempt.
	if needs, risk, sess := bioPolicy(post("/api/session/prompt/cursor:c-low", `{"answer":"dismiss","key":"`+keyByID["c-low"]+`"}`), LevelControl); needs || risk != "" || sess != "" {
		t.Fatalf("cursor-wait dismiss must be exempt, got needs=%v risk=%q sess=%q", needs, risk, sess)
	}
	if needs, risk, sess := bioPolicy(post("/api/session/prompt/claude:s1", `{"answer":"dismiss","key":"claude-wait:s1:perm:1"}`), LevelControl); needs || risk != "" || sess != "" {
		t.Fatalf("claude-wait dismiss must be exempt, got needs=%v risk=%q sess=%q", needs, risk, sess)
	}

	// Exact key matches use live risk scores (ignoring stale cache for c-high).
	needsLow, riskLow, sessLow := bioPolicy(post("/api/session/prompt/cursor:c-low", `{"answer":"yes","key":"`+keyByID["c-low"]+`"}`), LevelControl)
	if needsLow || riskLow != "low" || sessLow != "cursor:c-low" {
		t.Fatalf("low cursor wait: got needs=%v risk=%q sess=%q", needsLow, riskLow, sessLow)
	}
	needsMed, riskMed, sessMed := bioPolicy(post("/api/session/prompt/cursor:c-med", `{"answer":"yes","key":"`+keyByID["c-med"]+`"}`), LevelControl)
	if !needsMed || riskMed != "medium" || sessMed != "cursor:c-med" {
		t.Fatalf("medium cursor wait: got needs=%v risk=%q sess=%q", needsMed, riskMed, sessMed)
	}
	needsHigh, riskHigh, sessHigh := bioPolicy(post("/api/session/prompt/cursor:c-high", `{"answer":"yes","key":"`+keyByID["c-high"]+`"}`), LevelControl)
	if !needsHigh || riskHigh != "high" || sessHigh != "cursor:c-high" {
		t.Fatalf("high cursor wait (with poisoned low cache): got needs=%v risk=%q sess=%q", needsHigh, riskHigh, sessHigh)
	}

	// Broad permission answers must always classify as high even on a low-risk key.
	for _, ans := range []string{"accept_all", "always", "allowlist", " Accept_All "} {
		needs, risk, sess := bioPolicy(post("/api/session/prompt/cursor:c-low", `{"answer":"`+ans+`","key":"`+keyByID["c-low"]+`"}`), LevelControl)
		if !needs || risk != "high" || sess != "cursor:c-low" {
			t.Fatalf("answer %q on low wait must require bio high, got needs=%v risk=%q sess=%q", ans, needs, risk, sess)
		}
	}

	// Unknown or empty key must fail closed to high and never fall back to another prompt's low risk.
	if needs, risk, sess := bioPolicy(post("/api/session/prompt/cursor:c-low", `{"answer":"yes","key":"cursor-wait:c-low:unknown"}`), LevelControl); !needs || risk != "high" || sess != "cursor:c-low" {
		t.Fatalf("unknown key must fail closed to high, got needs=%v risk=%q sess=%q", needs, risk, sess)
	}
	if needs, risk, sess := bioPolicy(post("/api/session/prompt/cursor:c-low", `{"answer":"yes","key":""}`), LevelControl); !needs || risk != "high" || sess != "cursor:c-low" {
		t.Fatalf("empty key must fail closed to high, got needs=%v risk=%q sess=%q", needs, risk, sess)
	}
}

func TestThCacheInvalidationNoStoreWSMuxPingAndMissingJSONL(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevPerm, prevPane, prevTalk, prevOrch, prevNotify := store, permStore, paneRegistry, talkStore, orchMgr, notifier
	st := NewStore()
	store = st
	permStore = NewPermStore()
	paneRegistry = NewPaneRegistry()
	talkStore = NewTalkStore()
	osStore, err := openOrchStore(t.TempDir(), newOrchHub())
	if err != nil {
		t.Fatal(err)
	}
	orchMgr = &OrchManager{store: osStore}
	notifier = newTestNotifier(t, &NotifySettings{BatchSec: intPtr(0)})
	t.Cleanup(func() {
		_ = osStore.Close()
		store, permStore, paneRegistry, talkStore, orchMgr, notifier = prevStore, prevPerm, prevPane, prevTalk, prevOrch, prevNotify
	})

	// 1. thCache invalidates immediately when store.Seq() changes.
	st.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "th-1", Cwd: "/tmp/a", HasCwd: true, State: StateRunning, HasState: true})
	firstJSON, _ := json.Marshal(cachedThreadsResponse(true, true))
	st.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "th-2", Cwd: "/tmp/b", HasCwd: true, State: StateRunning, HasState: true})
	secondJSON, _ := json.Marshal(cachedThreadsResponse(true, true))
	if strings.Contains(string(firstJSON), "th-2") || !strings.Contains(string(secondJSON), "th-2") {
		t.Fatalf("expected thCache to invalidate immediately on Seq change; first=%s second=%s", firstJSON, secondJSON)
	}

	// 2. writeJSON and writeJSONStatus emit Cache-Control: no-store.
	rec := httptest.NewRecorder()
	writeJSON(rec, map[string]any{"ok": true})
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("writeJSON Cache-Control = %q, want no-store", cc)
	}
	rec2 := httptest.NewRecorder()
	writeJSONStatus(rec2, http.StatusCreated, map[string]any{"ok": true})
	if cc := rec2.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("writeJSONStatus Cache-Control = %q, want no-store", cc)
	}

	// 3. /ws snapshot includes mux: ["orch","notify"] and responds to ping with pong.
	srv := httptest.NewServer(http.HandlerFunc(handleWS))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var snap ServerEvent
	if err := c.ReadJSON(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Kind != "snapshot" || len(snap.Mux) != 2 || snap.Mux[0] != "orch" || snap.Mux[1] != "notify" {
		t.Fatalf("expected snapshot with mux [orch notify], got kind=%q mux=%v", snap.Kind, snap.Mux)
	}
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"kind":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	var pong struct {
		Kind string `json:"kind"`
	}
	for {
		if err := c.ReadJSON(&pong); err != nil {
			t.Fatal(err)
		}
		if pong.Kind == "pong" {
			break
		}
	}

	// 4. Existing store session without a JSONL yet returns 200 OK empty responses (never 404/500).
	missingPath := filepath.Join(t.TempDir(), "not-written-yet.jsonl")
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "no-jsonl-1", Cwd: "/tmp/a", HasCwd: true,
		TranscriptPath: missingPath, HasTranscript: true, State: StateRunning, HasState: true,
	})
	recC := httptest.NewRecorder()
	serveSessionChildren(recC, "claude:no-jsonl-1")
	if recC.Code != http.StatusOK {
		t.Fatalf("serveSessionChildren missing jsonl: code=%d body=%s", recC.Code, recC.Body.String())
	}
	if cv, _, err := cliQueueView("claude:no-jsonl-1", false); err != nil || cv == nil || !cv.Supported {
		t.Fatalf("cliQueueView missing jsonl: cv=%+v err=%v", cv, err)
	}
	if tq, _, code, err := termQuestionFor("claude:no-jsonl-1"); err != nil || code != 0 || tq == nil {
		t.Fatalf("termQuestionFor missing jsonl: tq=%+v code=%d err=%v", tq, code, err)
	}
	recI := httptest.NewRecorder()
	serveWatchedItems(recI, httptest.NewRequest("GET", "/api/session/claude:no-jsonl-1/items", nil), "claude:no-jsonl-1")
	if recI.Code != http.StatusOK {
		t.Fatalf("serveWatchedItems missing jsonl: code=%d body=%s", recI.Code, recI.Body.String())
	}
}

func TestWSMuxAdvertisementAndOverflowClose(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevPerm, prevPane, prevTalk, prevOrch, prevNotify := store, permStore, paneRegistry, talkStore, orchMgr, notifier
	store = NewStore()
	permStore = NewPermStore()
	paneRegistry = NewPaneRegistry()
	talkStore = NewTalkStore()
	t.Cleanup(func() {
		store, permStore, paneRegistry, talkStore, orchMgr, notifier = prevStore, prevPerm, prevPane, prevTalk, prevOrch, prevNotify
	})

	srv := httptest.NewServer(http.HandlerFunc(handleWS))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	dialSnap := func() (*websocket.Conn, ServerEvent) {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var snap ServerEvent
		if err := c.ReadJSON(&snap); err != nil {
			_ = c.Close()
			t.Fatal(err)
		}
		if snap.Kind != "snapshot" {
			_ = c.Close()
			t.Fatalf("first frame kind = %q, want snapshot", snap.Kind)
		}
		return c, snap
	}

	// Nil hubs must not be advertised in snapshot.mux.
	orchMgr, notifier = nil, nil
	c0, s0 := dialSnap()
	_ = c0.Close()
	if len(s0.Mux) != 0 {
		t.Fatalf("expected empty mux when both hubs nil, got %v", s0.Mux)
	}

	hub := newOrchHub()
	orchMgr, notifier = &OrchManager{store: &OrchStore{hub: hub}}, nil
	c1, s1 := dialSnap()
	_ = c1.Close()
	if len(s1.Mux) != 1 || s1.Mux[0] != "orch" {
		t.Fatalf("expected mux [orch], got %v", s1.Mux)
	}

	n := newTestNotifier(t, &NotifySettings{BatchSec: intPtr(0)})
	orchMgr, notifier = nil, n
	c2, s2 := dialSnap()
	_ = c2.Close()
	if len(s2.Mux) != 1 || s2.Mux[0] != "notify" {
		t.Fatalf("expected mux [notify], got %v", s2.Mux)
	}

	// Closing a hub channel on overflow must close the WS so the client reconnects and resyncs.
	expectWSClose := func(c *websocket.Conn, label string) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				if ne, ok := err.(net.Error); ok && ne.Timeout() {
					t.Fatalf("%s: expected WS close on hub overflow, timed out: %v", label, err)
				}
				return
			}
		}
	}

	orchMgr, notifier = &OrchManager{store: &OrchStore{hub: hub}}, n
	cN, _ := dialSnap()
	defer cN.Close()
	n.mu.Lock()
	for id, ch := range n.subs {
		delete(n.subs, id)
		close(ch)
	}
	n.mu.Unlock()
	expectWSClose(cN, "notify overflow")

	cO, _ := dialSnap()
	defer cO.Close()
	hub.mu.Lock()
	for id, ch := range hub.subs {
		delete(hub.subs, id)
		close(ch)
	}
	hub.mu.Unlock()
	expectWSClose(cO, "orch overflow")
}

func TestClaudeDeskFallbackCardEphemeralDismissal(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	now := time.Now()
	client := &claudeDeskAXClient{
		axTrusted:  true,
		appRunning: true,
		proto:      1,
		seen:       now,
		cardSeen:   now,
		wake:       make(chan struct{}, 1),
		pendingCard: &claudeDeskPendingCard{
			WindowTitle: "Claude",
			Summary:     "Run rm -rf /tmp/a",
			Buttons:     []string{"Allow", "Deny"},
		},
	}
	claudeDeskAX.Lock()
	claudeDeskAX.clients["app1"] = client
	claudeDeskAX.Unlock()

	items1 := needsYouClaudeDesktop(map[string]bool{})
	if len(items1) != 1 {
		t.Fatalf("expected 1 fallback card item, got %d", len(items1))
	}
	key1 := items1[0].PromptKey
	if !strings.HasPrefix(key1, claudeDeskFallbackCardPrefix) || strings.HasSuffix(key1, "allow,deny") {
		t.Fatalf("expected hashed fallback card key, got %q", key1)
	}

	// Dismissing an unmatched fallback card stays ephemeral and is never persisted to disk.
	claudeDeskDismissWait(key1)
	if _, err := os.Stat(claudeDeskDismissedPath()); !os.IsNotExist(err) {
		t.Fatalf("fallback card dismissal must not write claude-desk-dismissed.json, stat err=%v", err)
	}
	if suppressed := needsYouClaudeDesktop(map[string]bool{}); len(suppressed) != 0 {
		t.Fatalf("expected same live fallback card suppressed while visible, got %d", len(suppressed))
	}

	// A new fallback card with the same buttons must surface immediately.
	claudeDeskAX.Lock()
	client.pendingCard = &claudeDeskPendingCard{
		WindowTitle: "Claude",
		Summary:     "Run git status",
		Buttons:     []string{"Allow", "Deny"},
	}
	client.cardSeen = time.Now()
	claudeDeskAX.Unlock()

	items2 := needsYouClaudeDesktop(map[string]bool{})
	if len(items2) != 1 || items2[0].PromptKey == key1 {
		t.Fatalf("expected second fallback card with distinct key, got %+v (key1=%q)", items2, key1)
	}
	key2 := items2[0].PromptKey
	claudeDeskDismissWait(key2)
	if len(needsYouClaudeDesktop(map[string]bool{})) != 0 {
		t.Fatal("expected second card suppressed while visible")
	}

	// Once the card disappears from live AX scan, its ephemeral suppression is pruned so reappearance surfaces again.
	claudeDeskAX.Lock()
	client.pendingCard = nil
	claudeDeskAX.Unlock()
	_ = needsYouClaudeDesktop(map[string]bool{})

	claudeDeskAX.Lock()
	client.pendingCard = &claudeDeskPendingCard{
		WindowTitle: "Claude",
		Summary:     "Run git status",
		Buttons:     []string{"Allow", "Deny"},
	}
	client.cardSeen = time.Now()
	claudeDeskAX.Unlock()
	items3 := needsYouClaudeDesktop(map[string]bool{})
	if len(items3) != 1 || items3[0].PromptKey != key2 {
		t.Fatalf("expected reappeared fallback card to surface again, got %+v", items3)
	}

	// Session-backed dismissals still persist on disk across reload.
	sessKey := "claude-wait:sess-persist-1:perm:100"
	claudeDeskDismissWait(sessKey)
	claudeDeskDismissed.Lock()
	claudeDeskDismissed.loadedPath = ""
	claudeDeskDismissed.items = map[string]time.Time{}
	claudeDeskDismissed.ephemeral = map[string]time.Time{}
	claudeDeskDismissed.Unlock()
	if !claudeDeskIsDismissed(sessKey, time.Now()) {
		t.Fatal("expected session-backed dismissal to survive reload")
	}
}

func TestCursorResumeStaleKeyAndNonStoppedGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))

	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	prevLogsRoot := cursorLogsRoot
	cursorLogsRoot = func() string { return filepath.Join(home, "no-logs") }
	t.Cleanup(func() { cursorLogsRoot = prevLogsRoot })

	cid := "resume-guard-1"
	stopAt := time.Now().Add(-5 * time.Minute).UnixMilli()
	writeCursorStoppedTestDB(t, home, cid, "aborted", stopAt, stopAt)
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: cid, State: StateIdle, HasState: true})
	cursorSetStopped(cid, cursorStopInfo{Status: "error", Reason: "Agent stopped retrying", At: stopAt})
	validKey := cursorResumeKey(cid, cursorStopInfo{At: stopAt})

	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	registerCursorSendRoutes(mux)

	deskAX.Lock()
	deskAX.clients = map[string]*deskAXClient{}
	deskAX.waiters = map[string]chan deskAXResult{}
	deskAX.Unlock()
	t.Cleanup(func() {
		deskAX.Lock()
		deskAX.clients = map[string]*deskAXClient{}
		deskAX.waiters = map[string]chan deskAXResult{}
		deskAX.Unlock()
	})

	var opsMu sync.Mutex
	var ops []deskAXOp
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-stopPoll:
				return
			default:
			}
			body := bytes.NewBufferString(`{"appId":"test-resume-guard","axTrusted":true,"cursorRunning":true,"proto":2,"wait":1}`)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
			var resp struct {
				Ops []deskAXOp `json:"ops"`
			}
			if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
				for _, op := range resp.Ops {
					opsMu.Lock()
					ops = append(ops, op)
					opsMu.Unlock()
					resBody, _ := json.Marshal(map[string]any{"id": op.ID, "ok": false, "error": "No active Resume or Try again button"})
					resRec := httptest.NewRecorder()
					mux.ServeHTTP(resRec, httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(resBody)))
				}
			}
		}
	}()
	t.Cleanup(func() {
		close(stopPoll)
		<-pollDone
	})
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX client did not register")
	}

	// 1. Stale key returns 409 alreadyResolved without touching AX or sending Continue.
	recStale := httptest.NewRecorder()
	mux.ServeHTTP(recStale, httptest.NewRequest("POST", "/api/cursor/chat/cursor:"+cid+"/resume", strings.NewReader(`{"key":"cursor-resume:`+cid+`:999"}`)))
	if recStale.Code != http.StatusConflict {
		t.Fatalf("stale key status = %d body=%s, want 409", recStale.Code, recStale.Body.String())
	}
	var staleResp map[string]any
	if err := json.Unmarshal(recStale.Body.Bytes(), &staleResp); err != nil || staleResp["ok"] != false || staleResp["alreadyResolved"] != true {
		t.Fatalf("unexpected stale response: %s", recStale.Body.String())
	}
	opsMu.Lock()
	nOps := len(ops)
	opsMu.Unlock()
	if nOps != 0 {
		t.Fatalf("expected 0 AX ops on stale key, got %d", nOps)
	}

	// 2. Dismissing the stop makes both keyed and unkeyed resume return 409 without sending Continue.
	cursorDismissStopped(cid)

	recResolved := httptest.NewRecorder()
	mux.ServeHTTP(recResolved, httptest.NewRequest("POST", "/api/cursor/chat/cursor:"+cid+"/resume", strings.NewReader(`{"key":"`+validKey+`"}`)))
	if recResolved.Code != http.StatusConflict {
		t.Fatalf("resolved keyed resume status = %d body=%s, want 409", recResolved.Code, recResolved.Body.String())
	}

	recEmpty := httptest.NewRecorder()
	mux.ServeHTTP(recEmpty, httptest.NewRequest("POST", "/api/cursor/chat/cursor:"+cid+"/resume", strings.NewReader(`{}`)))
	if recEmpty.Code != http.StatusConflict {
		t.Fatalf("non-stopped unkeyed resume status = %d body=%s, want 409", recEmpty.Code, recEmpty.Body.String())
	}
	var emptyResp map[string]any
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &emptyResp); err != nil || emptyResp["ok"] != false || emptyResp["alreadyResolved"] != true {
		t.Fatalf("unexpected non-stopped response: %s", recEmpty.Body.String())
	}
	opsMu.Lock()
	for _, op := range ops {
		if op.Op == "send" {
			opsMu.Unlock()
			t.Fatalf("must never fall back to sending Continue on non-stopped chat: %+v", op)
		}
	}
	opsMu.Unlock()
}

func TestCursorPendingCacheClearsOnInPlaceUpdateAndRendererLog(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	clearCursorWaitCache()
	t.Cleanup(clearCursorWaitCache)

	logsDir := filepath.Join(t.TempDir(), "cursor-logs")
	prevLogsRoot := cursorLogsRoot
	cursorLogsRoot = func() string { return logsDir }
	t.Cleanup(func() { cursorLogsRoot = prevLogsRoot })

	now := time.Now().UnixMilli()
	cid1 := "inplace-clear-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"In-place test"}')`,
		cid1, now-5000, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, '{"status":"aborted","lastUpdatedAt":1}'), (?, '[{"bubbleId":"b1","type":2}]'), (?, ?)`,
		"composerData:"+cid1,
		"composerConvHeaders:"+cid1+":000000",
		"bubbleId:"+cid1+":b1",
		`{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-ip-1","rawArgs":"{\"command\":\"npm test\"}","additionalData":{"status":"pending"}}}`,
	); err != nil {
		t.Fatal(err)
	}

	if w := cursorWaiting(false); len(w) != 1 || w[0].ID != cid1 {
		t.Fatalf("expected 1 pending wait before in-place update, got %+v", w)
	}

	// Update bubble status in-place without changing composerHeaders.lastUpdatedAt, len(heads), or lastBid.
	if _, err := db.Exec(`UPDATE cursorDiskKV SET value=? WHERE key=?`,
		`{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"completed","toolCallId":"tc-ip-1","rawArgs":"{\"command\":\"npm test\"}","additionalData":{"status":"success"}}}`,
		"bubbleId:"+cid1+":b1",
	); err != nil {
		t.Fatal(err)
	}
	if w := cursorWaiting(false); len(w) != 0 {
		t.Fatalf("expected in-place bubble transition to clear wait on cursorWaiting(false), got %+v", w)
	}

	// Native approval resumed in renderer.log must change cursorWaitFileStamp and clear the wait on cursorWaiting(false).
	cid2 := "rlog-clear-1"
	createdISO := time.Now().Add(-30 * time.Second).UTC().Format(time.RFC3339)
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"Renderer log test"}')`,
		cid2, now-30000, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, '{"status":"aborted","lastUpdatedAt":1}'), (?, '[{"bubbleId":"b2","type":2}]'), (?, ?)`,
		"composerData:"+cid2,
		"composerConvHeaders:"+cid2+":000000",
		"bubbleId:"+cid2+":b2",
		`{"type":2,"createdAt":"`+createdISO+`","toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-rl-1","rawArgs":"{\"command\":\"npm test\"}","additionalData":{"status":"pending"}}}`,
	); err != nil {
		t.Fatal(err)
	}
	if w := cursorWaiting(false); len(w) != 1 || w[0].ID != cid2 {
		t.Fatalf("expected 1 pending wait before renderer.log update, got %+v", w)
	}
	stampBefore := cursorWaitFileStamp()
	winDir := filepath.Join(logsDir, "20261216T000000", "window1_wb1")
	if err := os.MkdirAll(winDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wlLine := time.Now().Format("2006-01-02 15:04:05.000") + ` [info] [ComposerWakelockManager] Acquired wakelock id=77 reason="agent-loop-resumed" composerId=` + cid2 + "\n"
	if err := os.WriteFile(filepath.Join(winDir, "renderer.log"), []byte(wlLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if stampAfter := cursorWaitFileStamp(); stampAfter == stampBefore {
		t.Fatalf("expected cursorWaitFileStamp to change on renderer.log update, stayed %q", stampBefore)
	}
	if w := cursorWaiting(false); len(w) != 0 {
		t.Fatalf("expected renderer.log approval resume to clear wait on cursorWaiting(false), got %+v", w)
	}
}

func TestApprovalNotificationsExposeHighRiskAndHasOptions(t *testing.T) {
	prevNotify := notifier
	n := newTestNotifier(t, &NotifySettings{BatchSec: intPtr(0)})
	notifier = n
	t.Cleanup(func() { notifier = prevNotify })

	notifyWatchedApproval(&Approval{
		ID: "ap_low", SessionID: "claude:s1", Cwd: "/tmp/p", Kind: "permission",
		ToolName: "Read", Risk: "low", Summary: "/tmp/p/a.txt",
	})
	notifyWatchedApproval(&Approval{
		ID: "ap_high", SessionID: "claude:s1", Cwd: "/tmp/p", Kind: "permission",
		ToolName: "Bash", Risk: "high", Summary: "rm -rf /",
	})
	notifyWatchedApproval(&Approval{
		ID: "ap_opts", SessionID: "claude:s1", Cwd: "/tmp/p", Kind: "permission",
		ToolName: "Bash", Risk: "medium", Summary: "npm test",
		Options: []acpPermOption{{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"}},
	})
	notifyWatchedApproval(&Approval{
		ID: "ap_inferred", SessionID: "claude:s1", Cwd: "/tmp/p", Kind: "permission",
		ToolName: "Bash", Summary: "git push --force origin main",
	})

	list, _, err := n.List(0, 20)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ONotification{}
	for _, no := range list {
		byID[no.ApprovalID] = no
	}
	if a := byID["ap_low"]; a.Subkind != "approval" || a.HighRisk == nil || *a.HighRisk || a.HasOptions == nil || *a.HasOptions {
		t.Fatalf("ap_low unexpected flags: %+v", a)
	}
	rawLow, err := json.Marshal(byID["ap_low"])
	if err != nil || !strings.Contains(string(rawLow), `"highRisk":false`) || !strings.Contains(string(rawLow), `"hasOptions":false`) {
		t.Fatalf("ap_low JSON omitted explicit false flags: %s (err=%v)", rawLow, err)
	}
	if a := byID["ap_high"]; a.Subkind != "approval" || a.HighRisk == nil || !*a.HighRisk || a.HasOptions == nil || *a.HasOptions {
		t.Fatalf("ap_high unexpected flags: %+v", a)
	}
	if a := byID["ap_opts"]; a.Subkind != "approval" || a.HighRisk == nil || *a.HighRisk || a.HasOptions == nil || !*a.HasOptions {
		t.Fatalf("ap_opts unexpected flags: %+v", a)
	}
	if a := byID["ap_inferred"]; a.Subkind != "approval" || a.HighRisk == nil || !*a.HighRisk || a.HasOptions == nil || *a.HasOptions {
		t.Fatalf("ap_inferred unexpected flags: %+v", a)
	}

	stopInfo := cursorStopInfo{At: 1700000000000, Reason: "Turn stopped with an error"}
	notifyCursorStopped("chat-stop-1", stopInfo)
	list2, _, err := n.List(0, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundStop := false
	for _, no := range list2 {
		if no.Subkind == "cursor-stopped" && no.SessionID == "cursor:chat-stop-1" {
			foundStop = true
			want := cursorResumeKey("chat-stop-1", stopInfo)
			if no.PromptKey != want {
				t.Fatalf("cursor-stopped promptKey = %q, want %q", no.PromptKey, want)
			}
		}
	}
	if !foundStop {
		t.Fatal("missing cursor-stopped notification")
	}
}
