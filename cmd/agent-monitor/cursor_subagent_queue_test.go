package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCursorSubagentStateCapabilitiesAndCwdInheritance(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	home := os.Getenv("HOME")
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))

	wsDir := filepath.Join(home, "work", "my-repo")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsHash := "ws-parent-hash"
	wsStorage := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "workspaceStorage", wsHash)
	if err := os.MkdirAll(wsStorage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsStorage, "workspace.json"), []byte(`{"folder":"file://`+wsDir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	prevStore, prevMgr := store, orchMgr
	deskAX.Lock()
	prevClients := deskAX.clients
	deskAX.clients = map[string]*deskAXClient{
		"cap-sub-bridge": {axTrusted: true, cursorRunning: true, proto: 2, seen: time.Now(), wake: make(chan struct{}, 1)},
	}
	deskAX.Unlock()
	t.Cleanup(func() {
		store = prevStore
		orchMgr = prevMgr
		deskAX.Lock()
		deskAX.clients = prevClients
		deskAX.Unlock()
		clearCursorSubStateCache()
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, "sub-cap-1")
		cursorSubs.mu.Unlock()
	})

	store = NewStore()
	now := time.Now().UnixMilli()
	parID, subID := "par-cap-1", "sub-cap-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, ?, ?, ?, 0, 0, ?, ?, '{"name":"Parent Workspace Chat"}'),
		(?, '', ?, ?, 0, 1, ?, ?, '{"name":"Audit worker","subagentInfo":{"parentComposerId":"par-cap-1","rootParentConversationId":"par-cap-1"}}')`,
		parID, wsHash, now-60_000, now-5_000, now-5_000, now-5_000,
		subID, now-30_000, now-2_000, now-2_000, now-2_000,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES
		('composerData:`+parID+`', '{"status":"running"}'),
		('composerData:`+subID+`', '{"status":"running"}')`); err != nil {
		t.Fatal(err)
	}

	// scanCursorDesktopSeen must inherit the parent's workspace Cwd onto the subagent.
	if _, err := scanCursorDesktopSeen(store, 0, map[string]int64{}); err != nil {
		t.Fatalf("scanCursorDesktopSeen: %v", err)
	}
	subSess := store.Get(sid(ToolCursor, subID))
	if subSess == nil {
		t.Fatal("subagent session not indexed by scanCursorDesktopSeen")
	}
	if subSess.Cwd != wsDir {
		t.Fatalf("subagent cwd = %q, want inherited %q", subSess.Cwd, wsDir)
	}

	// cursorChatState must expose subagent parent metadata and keep canSend=false.
	st := cursorChatState(subID)
	if !capBool(st, "isSubagent") {
		t.Fatalf("expected isSubagent=true, got %+v", st)
	}
	if got := capStr(st, "parentSessionId"); got != sid(ToolCursor, parID) {
		t.Fatalf("parentSessionId = %q, want %q", got, sid(ToolCursor, parID))
	}
	if got := capStr(st, "parentTitle"); got != "Parent Workspace Chat" {
		t.Fatalf("parentTitle = %q, want Parent Workspace Chat", got)
	}
	if capBool(st, "canSend") {
		t.Fatalf("expected subagent canSend=false, got %+v", st)
	}
	if capBool(st, "archived") || capBool(st, "draft") {
		t.Fatalf("expected archived=false and draft=false, got %+v", st)
	}

	// watchedCapabilities must disable CanSend and CanSteer, allow CanStop, and emit cursor-subagent degraded info.
	store.SetState(ToolCursor, subID, StateRunning, "")
	cap, ok := watchedCapabilities(sid(ToolCursor, subID))
	if !ok {
		t.Fatal("watchedCapabilities returned ok=false")
	}
	if cap.CanSend || cap.CanSteer {
		t.Fatalf("subagent capabilities want CanSend=false CanSteer=false, got %+v", cap)
	}
	if !cap.CanStop {
		t.Fatalf("running subagent with deskAX ready wants CanStop=true, got %+v", cap)
	}
	if cap.Degraded == nil || cap.Degraded.Code != "cursor-subagent" || cap.Degraded.Action != "open-parent" || cap.Degraded.ActionLabel != "Open parent chat" {
		t.Fatalf("unexpected subagent degraded banner: %+v", cap.Degraded)
	}

	// Verify archived and draft degraded codes directly.
	archDeg := cursorDesktopDegraded(map[string]any{
		"deskConnected": true, "deskAxTrusted": true, "cursorRunning": true,
		"archived": true, "canContinueAcp": true,
	})
	if archDeg == nil || archDeg.Code != "cursor-archived" || archDeg.Action != "continue-acp" {
		t.Fatalf("unexpected archived degraded: %+v", archDeg)
	}
	draftDeg := cursorDesktopDegraded(map[string]any{
		"deskConnected": true, "deskAxTrusted": true, "cursorRunning": true,
		"draft": true,
	})
	if draftDeg == nil || draftDeg.Code != "cursor-draft" || draftDeg.Action != "" {
		t.Fatalf("unexpected draft degraded: %+v", draftDeg)
	}

	// cursorContinueACP must inherit parent's Cwd when the subagent session has an empty Cwd.
	e := newOrchEnv(t)
	e.cursorACPSetup(e.m, "ORCH_FAKE_ACP_LOAD=0", "ORCH_FAKE_ACP_CURSORMODES=1")
	orchMgr = e.m
	store = NewStore()
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: parID, Title: "Parent Workspace Chat", Cwd: e.cwd, HasCwd: true, State: StateIdle, HasState: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subID, Title: "Audit worker", State: StateCompleted, HasState: true})

	th, code, err := cursorContinueACP(subID, "continue in acp")
	if err != nil || code != http.StatusOK || th == nil {
		t.Fatalf("cursorContinueACP failed: code=%d err=%v th=%+v", code, err, th)
	}
	if th.Cwd != e.cwd {
		t.Fatalf("continued ACP thread cwd = %q, want parent cwd %q", th.Cwd, e.cwd)
	}
	_ = e.waitRunEnd()
}

func TestCursorSubagentStopStopAllAndOpenBridgeOps(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))

	prevStore := store
	store = NewStore()
	t.Cleanup(func() {
		store = prevStore
		deskAX.Lock()
		delete(deskAX.clients, "sub-ops-bridge")
		deskAX.Unlock()
		clearCursorSubStateCache()
	})

	now := time.Now().UnixMilli()
	parID, subID := "par-ops-1", "sub-ops-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent Chat"}'),
		(?, '', ?, ?, 0, 1, ?, ?, '{"name":"Investigate Queue","subagentInfo":{"parentComposerId":"par-ops-1","rootParentConversationId":"par-ops-1"}}')`,
		parID, now-60_000, now-5_000, now-5_000, now-5_000,
		subID, now-30_000, now-2_000, now-2_000, now-2_000,
	); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: parID, Title: "Parent Chat", State: StateRunning, HasState: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subID, Title: "Investigate Queue", State: StateRunning, HasState: true})

	mux := http.NewServeMux()
	registerCursorSendRoutes(mux)
	registerCursorDeskAXRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var gotOps []deskAXOp
	done := make(chan struct{})
	go func() {
		defer close(done)
		for len(gotOps) < 3 {
			r, err := http.Post(srv.URL+"/api/desk/bridge/poll", "application/json",
				strings.NewReader(`{"appId":"sub-ops-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`))
			if err != nil {
				return
			}
			var out struct {
				Ops []deskAXOp `json:"ops"`
			}
			_ = json.NewDecoder(r.Body).Decode(&out)
			r.Body.Close()
			for _, op := range out.Ops {
				gotOps = append(gotOps, op)
				resBody, _ := json.Marshal(map[string]any{"id": op.ID, "ok": true})
				r2, err := http.Post(srv.URL+"/api/desk/bridge/result", "application/json", bytes.NewReader(resBody))
				if err == nil {
					r2.Body.Close()
				}
			}
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	// 1) Stopping a subagent must send stop-subagent targeting parent, never stop on parent.
	r1, err := http.Post(srv.URL+"/api/cursor/chat/"+subID+"/stop", "application/json", strings.NewReader(`{}`))
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("subagent /stop failed: err=%v resp=%v", err, r1)
	}
	r1.Body.Close()

	// 2) stop-subagents on parent must send stop-all-subagents.
	r2, err := http.Post(srv.URL+"/api/cursor/chat/"+parID+"/stop-subagents", "application/json", strings.NewReader(`{}`))
	if err != nil || r2.StatusCode != http.StatusOK {
		t.Fatalf("parent /stop-subagents failed: err=%v resp=%v", err, r2)
	}
	r2.Body.Close()

	// 3) Opening a subagent must open parent with SubagentID and SubagentName populated.
	r3, err := http.Post(srv.URL+"/api/cursor/chat/"+subID+"/open", "application/json", strings.NewReader(`{}`))
	if err != nil || r3.StatusCode != http.StatusOK {
		t.Fatalf("subagent /open failed: err=%v resp=%v", err, r3)
	}
	r3.Body.Close()

	// Calling stop-subagents on a subagent must fail with 409 Conflict.
	rBad, err := http.Post(srv.URL+"/api/cursor/chat/"+subID+"/stop-subagents", "application/json", strings.NewReader(`{}`))
	if err != nil || rBad.StatusCode != http.StatusConflict {
		t.Fatalf("subagent /stop-subagents got err=%v resp=%v, want 409", err, rBad)
	}
	rBad.Body.Close()

	<-done
	if len(gotOps) != 3 {
		t.Fatalf("expected 3 bridge ops, got %d: %+v", len(gotOps), gotOps)
	}
	if gotOps[0].Op != "stop-subagent" || gotOps[0].ComposerID != parID || gotOps[0].SubagentID != subID || gotOps[0].SubagentName != "Investigate Queue" {
		t.Fatalf("op[0] stop-subagent mismatch: %+v", gotOps[0])
	}
	if gotOps[1].Op != "stop-all-subagents" || gotOps[1].ComposerID != parID {
		t.Fatalf("op[1] stop-all-subagents mismatch: %+v", gotOps[1])
	}
	if gotOps[2].Op != "open" || gotOps[2].ComposerID != parID || gotOps[2].SubagentID != subID || gotOps[2].SubagentName != "Investigate Queue" {
		t.Fatalf("op[2] open mismatch: %+v", gotOps[2])
	}
}

func TestNeedsYouCursorPropagatesSubagentSessionID(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	prevStore := store
	store = NewStore()
	t.Cleanup(func() {
		store = prevStore
		clearCursorWaitCache()
		clearCursorSubStateCache()
	})

	now := time.Now().UnixMilli()
	parID, subID := "par-ny-1", "sub-ny-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent NY","hasBlockingPendingActions":true}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Sub NY","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-ny-1","rootParentConversationId":"par-ny-1"}}')`,
		parID, now-60_000, now-5_000, now-5_000, now-5_000,
		subID, now-20_000, now-20_000,
	); err != nil {
		t.Fatal(err)
	}
	putKV("composerData:"+parID, map[string]any{"status": "running"})
	putKV("composerConvHeaders:"+parID+":000000", []cursorBubbleHead{{BubbleID: "t-1", Type: 2}})
	putKV("bubbleId:"+parID+":t-1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "task_v2",
			"status":         "loading",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": subID},
		},
	})
	putKV("composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "b-1", Type: 2}})
	putKV("bubbleId:"+subID+":b-1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"params":         `{"command":"echo needs approval"}`,
			"additionalData": map[string]any{"status": "pending", "blockReason": "approval required"},
		},
	})
	clearCursorWaitCache()
	clearCursorSubStateCache()

	items := needsYouCursor(nil)
	if len(items) != 1 {
		t.Fatalf("needsYouCursor len = %d, want 1: %+v", len(items), items)
	}
	if items[0].SessionID != sid(ToolCursor, parID) {
		t.Fatalf("SessionID = %q, want %q", items[0].SessionID, sid(ToolCursor, parID))
	}
	if items[0].SubagentSessionID != sid(ToolCursor, subID) {
		t.Fatalf("SubagentSessionID = %q, want %q", items[0].SubagentSessionID, sid(ToolCursor, subID))
	}
}

func TestParseCursorNativeQueueSkipsDeliveryAndActionPassesMatch(t *testing.T) {
	// parseCursorNativeQueue must filter out items where delivery is non-null.
	rawJSON := []byte(`[
		{"id":"q1","query":"keep me","queuedAtMs":1700000000000},
		{"id":"q2","query":"keep null delivery","delivery":null,"queuedAtMs":1700000001000},
		{"id":"q3","query":"skip steered string","delivery":"steer","queuedAtMs":1700000002000},
		{"id":"q4","query":"skip delivery obj","delivery":{"mode":"immediate"},"queuedAtMs":1700000003000}
	]`)
	got := parseCursorNativeQueue(rawJSON)
	if len(got) != 2 {
		t.Fatalf("parseCursorNativeQueue len = %d, want 2: %+v", len(got), got)
	}
	if got[0].ID != "q1" || got[1].ID != "q2" || got[0].QueuedAtMs != 1700000000000 {
		t.Fatalf("unexpected remaining queued items: %+v", got)
	}

	// cursorNativeQueueAction must pass Match snippet to deskAX and invalidate cache on success.
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))

	prevStore, prevSettle := store, cursorNativeQueueSettle
	store = NewStore()
	cursorNativeQueueSettle = 0
	t.Cleanup(func() {
		store = prevStore
		cursorNativeQueueSettle = prevSettle
		deskAX.Lock()
		delete(deskAX.clients, "q-act-bridge")
		deskAX.Unlock()
		clearCursorNativeQueueCache("q-chat-1")
	})

	raw := "q-chat-1"
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)`,
		"composerData:"+raw,
		`{"queueItems":[{"id":"a1","query":"first queued item","queuedAtMs":1700000000000},{"id":"a2","query":"remove this specific stale prompt","queuedAtMs":1700000001000}]}`,
	); err != nil {
		t.Fatal(err)
	}
	clearCursorNativeQueueCache(raw)
	if items := cursorNativeQueue(raw); len(items) != 2 {
		t.Fatalf("expected 2 cached queue items, got %+v", items)
	}

	mux := http.NewServeMux()
	registerCursorSendRoutes(mux)
	registerCursorDeskAXRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var gotOp deskAXOp
	done := make(chan struct{})
	go func() {
		defer close(done)
		r, err := http.Post(srv.URL+"/api/desk/bridge/poll", "application/json",
			strings.NewReader(`{"appId":"q-act-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`))
		if err != nil {
			return
		}
		var out struct {
			Ops []deskAXOp `json:"ops"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		r.Body.Close()
		if len(out.Ops) > 0 {
			gotOp = out.Ops[0]
			// Simulate Cursor updating state.vscdb after removing item a2.
			_, _ = db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`,
				"composerData:"+raw,
				`{"queueItems":[{"id":"a1","query":"first queued item","queuedAtMs":1700000000000}]}`,
			)
			resBody, _ := json.Marshal(map[string]any{"id": gotOp.ID, "ok": true})
			r2, err := http.Post(srv.URL+"/api/desk/bridge/result", "application/json", bytes.NewReader(resBody))
			if err == nil {
				r2.Body.Close()
			}
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	idx := 1
	code, err := cursorNativeQueueAction(raw, "remove", &idx, "")
	if err != nil || code != http.StatusOK {
		t.Fatalf("cursorNativeQueueAction failed: code=%d err=%v", code, err)
	}
	<-done

	if gotOp.Op != "queueAction" || gotOp.Action != "remove" || gotOp.Index == nil || *gotOp.Index != 1 {
		t.Fatalf("unexpected queueAction op: %+v", gotOp)
	}
	if len(gotOp.Match) != 1 || gotOp.Match[0] != "remove this specific stale prompt" {
		t.Fatalf("expected Match snippet, got %+v", gotOp.Match)
	}
	// Cache must have been invalidated so cursorNativeQueue immediately reflects the updated DB.
	after := cursorNativeQueue(raw)
	if len(after) != 1 || after[0].ID != "a1" {
		t.Fatalf("queue cache was not refreshed after removal: %+v", after)
	}
}

func TestCursorSubagentRepromptedMultitaskStaysRunning(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))

	prevStore := store
	store = NewStore()
	parID := "par-reprompt-1"
	subDoneID := "sub-completed-scan-1"
	subRunID := "sub-reprompt-run-1"
	subWaitID := "sub-reprompt-wait-1"
	t.Cleanup(func() {
		store = prevStore
		clearCursorSubStateCache()
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, subDoneID)
		delete(cursorSubs.byChild, subRunID)
		delete(cursorSubs.byChild, subWaitID)
		cursorSubs.mu.Unlock()
	})

	now := time.Now().UnixMilli()
	taskCreatedAt := time.UnixMilli(now - 25_000).UTC().Format(time.RFC3339Nano)
	afterTaskAt := time.UnixMilli(now - 15_000).UTC().Format(time.RFC3339Nano)

	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Multitask Parent"}'),
		(?, '', ?, ?, 0, 1, ?, ?, '{"name":"Done Original Subagent","subagentInfo":{"parentComposerId":"par-reprompt-1","rootParentConversationId":"par-reprompt-1"}}'),
		(?, '', ?, ?, 0, 1, ?, ?, '{"name":"Reprompted Running Subagent","subagentInfo":{"parentComposerId":"par-reprompt-1","rootParentConversationId":"par-reprompt-1"}}'),
		(?, '', ?, ?, 0, 1, ?, ?, '{"name":"Reprompted Awaiting Subagent","subagentInfo":{"parentComposerId":"par-reprompt-1","rootParentConversationId":"par-reprompt-1"}}')`,
		parID, now-60_000, now-15_000, now-15_000, now-15_000,
		subDoneID, now-25_000, now-16_000, now-16_000, now-16_000,
		subRunID, now-25_000, now-2_000, now-2_000, now-2_000,
		subWaitID, now-25_000, now-2_000, now-2_000, now-2_000,
	); err != nil {
		t.Fatal(err)
	}
	// Parent's last-60 bubbles contain completed task_v2 bubbles for all three subagents.
	putKV("composerConvHeaders:"+parID+":000000", []cursorBubbleHead{
		{BubbleID: "t-done", Type: 2, CreatedAt: taskCreatedAt},
		{BubbleID: "t-run", Type: 2, CreatedAt: taskCreatedAt},
		{BubbleID: "t-wait", Type: 2, CreatedAt: taskCreatedAt},
		{BubbleID: "t-after", Type: 2, CreatedAt: afterTaskAt},
	})
	for bid, sidVal := range map[string]string{"t-done": subDoneID, "t-run": subRunID, "t-wait": subWaitID} {
		putKV("bubbleId:"+parID+":"+bid, map[string]any{
			"type":      2,
			"createdAt": taskCreatedAt,
			"toolFormerData": map[string]any{
				"name":           "task_v2",
				"status":         "completed",
				"additionalData": map[string]any{"status": "completed", "subagentComposerId": sidVal},
			},
		})
	}
	putKV("composerData:"+subDoneID, map[string]any{"status": "completed"})
	putKV("composerData:"+subRunID, map[string]any{"status": "running"})
	putKV("composerData:"+subWaitID, map[string]any{"status": "aborted"})
	clearCursorSubStateCache()

	cursorRecordSub(cursorSub{ID: subDoneID, Parent: parID, Name: "Done Original Subagent", Started: now - 25_000})
	cursorRecordSub(cursorSub{ID: subRunID, Parent: parID, Name: "Reprompted Running Subagent", Started: now - 25_000})
	cursorRecordSub(cursorSub{ID: subWaitID, Parent: parID, Name: "Reprompted Awaiting Subagent", Started: now - 25_000})

	// 1) Completed original task with recent scan activity must stay completed, not false-positive as re-prompted.
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: subDoneID, Title: "Done Original Subagent",
		State: StateRunning, HasState: true, LastActivityAtOverride: now - 16_000,
	})
	// 2) Re-prompted subagent whose composerData status returned to running must stay running.
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: subRunID, Title: "Reprompted Running Subagent",
		State: StateRunning, HasState: true, LastActivityAtOverride: now - 2_000,
	})
	// 3) Re-prompted subagent awaiting approval after task completion must stay running.
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: subWaitID, Title: "Reprompted Awaiting Subagent",
		State: StateRunning, HasState: true, LastActivityAtOverride: now - 2_000,
	})
	store.SetState(ToolCursor, subWaitID, StateAwaitingPermission, "approval required")

	if !cursorHasRunningSubagents(parID) {
		t.Fatal("expected cursorHasRunningSubagents=true for re-prompted active subagents")
	}
	kids := cursorChildren(watchedRef{ID: sid(ToolCursor, parID), Tool: ToolCursor, RawID: parID})
	if kids.Count != 3 {
		t.Fatalf("expected 3 children, got %d: %+v", kids.Count, kids.Children)
	}
	byID := map[string]string{}
	for _, ch := range kids.Children {
		byID[ch.SessionID] = ch.Status
	}
	if byID[sid(ToolCursor, subDoneID)] != "completed" {
		t.Fatalf("completed original subagent status = %q, want completed", byID[sid(ToolCursor, subDoneID)])
	}
	if byID[sid(ToolCursor, subRunID)] != "running" {
		t.Fatalf("re-prompted running subagent status = %q, want running", byID[sid(ToolCursor, subRunID)])
	}
	if byID[sid(ToolCursor, subWaitID)] != "running" {
		t.Fatalf("re-prompted awaiting-permission subagent status = %q, want running", byID[sid(ToolCursor, subWaitID)])
	}
}
