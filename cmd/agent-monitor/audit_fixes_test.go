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

func TestCursorStopAbortedPreservesQueue(t *testing.T) {
	away := true
	old := cursorAway
	cursorAway = func(string) bool { return away }
	defer func() { cursorAway = old }()

	cursorTake("c_abort")
	cursorQueue("c_abort", "keep me")
	if got := stopCall(t, `{"conversation_id":"c_abort","status":"aborted"}`); len(got) != 0 {
		t.Fatalf("aborted turn must return empty, got %v", got)
	}
	q, _ := cursorChatState("c_abort")["queued"].([]string)
	if len(q) != 1 || q[0] != "keep me" {
		t.Fatalf("aborted turn dropped queued message: %v", q)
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
