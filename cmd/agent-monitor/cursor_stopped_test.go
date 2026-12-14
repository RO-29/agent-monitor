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
	"testing"
	"time"
)

func writeCursorStoppedTestDB(t *testing.T, home, cid, status string, unfinishedRunAt, lastUpdatedAt int64) {
	t.Helper()
	dir := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.vscdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS composerHeaders (
			composerId TEXT PRIMARY KEY,
			workspaceId TEXT,
			createdAt INTEGER,
			lastUpdatedAt INTEGER,
			checkpointAt INTEGER,
			recency INTEGER,
			value TEXT,
			isArchived INTEGER,
			isSubagent INTEGER,
			subagentTypeName TEXT
		);
		CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT PRIMARY KEY, value TEXT);
	`)
	if err != nil {
		t.Fatal(err)
	}
	hdrVal, _ := json.Marshal(map[string]any{"name": "Cloud storage security audit"})
	if _, err := db.Exec(`INSERT OR REPLACE INTO composerHeaders (composerId, workspaceId, createdAt, lastUpdatedAt, checkpointAt, recency, value, isArchived, isSubagent) VALUES (?, '', ?, ?, ?, ?, ?, 0, 0)`,
		cid, lastUpdatedAt, lastUpdatedAt, lastUpdatedAt, lastUpdatedAt, string(hdrVal)); err != nil {
		t.Fatal(err)
	}
	data := map[string]any{
		"status":        status,
		"lastUpdatedAt": lastUpdatedAt,
	}
	if unfinishedRunAt > 0 {
		data["unfinishedRunAt"] = unfinishedRunAt
	}
	dataJSON, _ := json.Marshal(data)
	if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV (key, value) VALUES (?, ?)`, "composerData:"+cid, string(dataJSON)); err != nil {
		t.Fatal(err)
	}
	// Reset flag cache so updates within the same second are picked up deterministically.
	cursorFlagsCache.Lock()
	cursorFlagsCache.stamp = ""
	cursorFlagsCache.m = map[string]cursorDeskMeta{}
	cursorFlagsCache.Unlock()
}

func TestCursorStopErrorTracksNeedsYouAndResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))

	oldStore := store
	store = NewStore()
	defer func() { store = oldStore }()

	oldAway := cursorAway
	cursorAway = func(string) bool { return true }
	defer func() { cursorAway = oldAway }()

	oldLogsRoot := cursorLogsRoot
	logsDir := filepath.Join(home, "cursor-logs")
	cursorLogsRoot = func() string { return logsDir }
	defer func() { cursorLogsRoot = oldLogsRoot }()

	cid := "8c4daa4d-8e02-49d7-9bf9-33c40a3f3b14"
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true,
		Title: "Cloud storage security audit", HasTitle: true,
		Cwd: "/tmp/audit", HasCwd: true,
		TranscriptPath: cursorDeskPrefix + cid, HasTranscript: true,
	})

	now := time.Now()
	tsStr := now.Format("2006-01-02 15:04:05")
	winDir := filepath.Join(logsDir, "20261214T100000", "window1_wb1")
	structDir := filepath.Join(winDir, "exthost", "anysphere.cursor-always-local")
	if err := os.MkdirAll(structDir, 0o755); err != nil {
		t.Fatal(err)
	}
	structLine := tsStr + `.849 [error] {"level":"error","key":"composer","message":"Error in AI response","metadata":{"composerId":"` + cid + `","requestId":"167ff39e-d2e6-4bfd-a8b0-cdcac55ce62b","error.message":"Agent turn stopped after repeated resume attempts made no progress"}}` + "\n"
	if err := os.WriteFile(filepath.Join(structDir, "Cursor Structured Logs.1.log"), []byte(structLine), 0o600); err != nil {
		t.Fatal(err)
	}
	compLine := tsStr + `.856 [error] [composer] Error in AI response: [null,{"requestId":"09f66cb8-6efa-4497-8a11-bb3f9d35f3d2","displayInfo":{"title":"Agent stopped retrying","detail":"The connection was interrupted repeatedly without saving progress.","isRetryable":true}}]` + "\n"
	if err := os.WriteFile(filepath.Join(winDir, "composer.log"), []byte(compLine), 0o600); err != nil {
		t.Fatal(err)
	}

	cursorTake(cid)
	cursorQueue(cid, "keep me queued")
	defer cursorTake(cid)

	if got := stopCall(t, `{"conversation_id":"`+cid+`","status":"error"}`); len(got) != 0 {
		t.Fatalf("error stop must return empty, got %v", got)
	}
	st := cursorChatState(cid)
	if q, _ := st["queued"].([]string); len(q) != 1 || q[0] != "keep me queued" {
		t.Fatalf("error stop must keep queued messages: %v", q)
	}
	if st["stopped"] != true || st["stopStatus"] != "error" {
		t.Fatalf("expected stopped error state, got %+v", st)
	}
	if st["stopReason"] != "Agent stopped retrying" {
		t.Fatalf("stopReason = %q, want Agent stopped retrying", st["stopReason"])
	}
	if st["stopReqId"] != "167ff39e-d2e6-4bfd-a8b0-cdcac55ce62b" {
		t.Fatalf("stopReqId = %q, want 167ff39e-d2e6-4bfd-a8b0-cdcac55ce62b", st["stopReqId"])
	}
	if !strings.Contains(str(st["stopDetail"]), "connection was interrupted") {
		t.Fatalf("unexpected stopDetail: %q", st["stopDetail"])
	}
	if s := store.Get(sid(ToolCursor, cid)); s == nil || s.State != StateIdle {
		t.Fatalf("expected session idle after error stop, got %+v", s)
	}

	// Must appear in needsYou() and needSet() so the user sees it on mobile, sidebar, and Approvals.
	if !needSet()[sid(ToolCursor, cid)] {
		t.Fatal("expected error-stopped Cursor chat in needSet()")
	}
	var foundNY *NeedsYouItem
	for i := range needsYou() {
		it := needsYou()[i]
		if it.Key == "cursor-err:"+cid {
			foundNY = &it
			break
		}
	}
	if foundNY == nil {
		t.Fatal("expected cursor-err item in needsYou()")
	}
	if foundNY.Kind != "error" || !strings.HasPrefix(foundNY.PromptKey, "cursor-resume:"+cid+":") {
		t.Fatalf("unexpected needsYou item: %+v", foundNY)
	}

	// Resume over desk AX bridge via HTTP route.
	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	registerCursorSendRoutes(mux)

	deskAX.Lock()
	deskAX.clients = map[string]*deskAXClient{}
	deskAX.waiters = map[string]chan deskAXResult{}
	deskAX.Unlock()
	defer func() {
		deskAX.Lock()
		deskAX.clients = map[string]*deskAXClient{}
		deskAX.waiters = map[string]chan deskAXResult{}
		deskAX.Unlock()
	}()

	pollDone := make(chan struct{})
	var gotOp deskAXOp
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"test-resume","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil && len(resp.Ops) > 0 {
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
		t.Fatal("desk AX client did not register")
	}

	resRec := httptest.NewRecorder()
	mux.ServeHTTP(resRec, httptest.NewRequest("POST", "/api/cursor/chat/cursor:"+cid+"/resume", strings.NewReader(`{}`)))
	if resRec.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%s", resRec.Code, resRec.Body.String())
	}
	<-pollDone
	if gotOp.Op != "resume" || gotOp.ComposerID != cid {
		t.Fatalf("unexpected AX op: %+v", gotOp)
	}

	after := cursorChatState(cid)
	if after["stopped"] != false {
		t.Fatalf("expected stopped=false after resume, got %+v", after)
	}
	if needSet()[sid(ToolCursor, cid)] {
		t.Fatal("expected session removed from needSet() after resume")
	}
	if s := store.Get(sid(ToolCursor, cid)); s == nil || s.State != StateRunning {
		t.Fatalf("expected session running after resume, got %+v", s)
	}
}

func TestCursorStopAbortedAndDismissAndAutoClear(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".agent-monitor"))

	oldStore := store
	store = NewStore()
	defer func() { store = oldStore }()

	oldLogsRoot := cursorLogsRoot
	cursorLogsRoot = func() string { return filepath.Join(home, "no-logs") }
	defer func() { cursorLogsRoot = oldLogsRoot }()

	cid := "aborted-chat-1"
	if got := stopCall(t, `{"conversation_id":"`+cid+`","status":"aborted"}`); len(got) != 0 {
		t.Fatalf("aborted stop got %v", got)
	}
	st := cursorChatState(cid)
	if st["stopped"] != true || st["stopStatus"] != "aborted" {
		t.Fatalf("expected stopped aborted state, got %+v", st)
	}
	// Manual aborts show inside WatchedChat without triggering Needs you alerts.
	if needSet()[sid(ToolCursor, cid)] {
		t.Fatal("manual aborted stop must not enter needSet()")
	}

	mux := http.NewServeMux()
	registerCursorSendRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/cursor/chat/cursor:"+cid+"/dismiss-stop", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("dismiss-stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cursorChatState(cid)["stopped"] != false {
		t.Fatal("expected stopped=false after dismiss-stop")
	}

	// Lifecycle hook clears error-stopped state.
	_ = stopCall(t, `{"conversation_id":"`+cid+`","status":"error"}`)
	if cursorChatState(cid)["stopped"] != true {
		t.Fatal("expected stopped=true after error stop")
	}
	cursorLifecycle(store, "UserPromptSubmit", hookPayload{SessionID: cid})
	if cursorChatState(cid)["stopped"] != false {
		t.Fatal("expected stopped=false after UserPromptSubmit")
	}

	// Passive state.vscdb fallback: status=aborted + unfinishedRunAt>0 while idle shows stopped notice, not Needs you.
	cid2 := "db-unfinished-1"
	writeCursorStoppedTestDB(t, home, cid2, "aborted", 1700000000000, 1700000000000)
	st2 := cursorChatState(cid2)
	if st2["stopped"] != true || st2["stopStatus"] != "aborted" || st2["stopReason"] != "Turn did not finish" {
		t.Fatalf("expected passive unfinished DB stop, got %+v", st2)
	}
	if needSet()[sid(ToolCursor, cid2)] {
		t.Fatal("passive DB unfinished state must not enter needSet()")
	}
	cursorDismissStopped(cid2)
	if cursorChatState(cid2)["stopped"] != false {
		t.Fatal("expected passive DB stop dismissed")
	}

	// Hook error auto-clears when state.vscdb advances lastUpdatedAt past stoppedAt + 2000 (direct Resume in Cursor).
	cursorSetStopped(cid2, cursorStopInfo{Status: "error", Reason: "Agent stopped retrying", At: 1700000000000})
	if cursorChatState(cid2)["stopped"] != true {
		t.Fatal("expected hook error stop active")
	}
	writeCursorStoppedTestDB(t, home, cid2, "aborted", 1700000005000, 1700000005000)
	if cursorChatState(cid2)["stopped"] != false {
		t.Fatal("expected hook error auto-cleared after newer DB update")
	}
}
