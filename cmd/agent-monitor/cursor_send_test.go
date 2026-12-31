package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func stopCall(t *testing.T, body string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	handleCursorStop(rec, httptest.NewRequest("POST", "/api/approvals/hook/cursor-stop", strings.NewReader(body)))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad answer %q", rec.Body.String())
	}
	return out
}

func TestCursorStopHook(t *testing.T) {
	away := false
	old := cursorAway
	cursorAway = func(string) bool { return away }
	defer func() { cursorAway = old }()

	cursorQueue("c1", "first")
	cursorQueue("c1", "second")
	if got := stopCall(t, `{"conversation_id":"c1","status":"completed"}`)["followup_message"]; got != "first\n\nsecond" {
		t.Fatalf("queued messages: got %v", got)
	}
	if got := stopCall(t, `{"conversation_id":"c1","status":"completed"}`); len(got) != 0 {
		t.Fatalf("nobody away: the turn must end, got %v", got)
	}

	away = true
	done := make(chan map[string]any, 1)
	go func() { done <- stopCall(t, `{"conversation_id":"c2","status":"completed"}`) }()
	for i := 0; i < 100 && !cursorChatState("c2")["listening"].(bool); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if st, code, err := cursorSend("c2", "from the phone"); err != nil || st != "sent" {
		t.Fatalf("send to a waiting turn: %v %v %v", st, code, err)
	}
	select {
	case got := <-done:
		if got["followup_message"] != "from the phone" {
			t.Fatalf("held stop: got %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("held stop did not answer")
	}
	if _, code, err := cursorSend("c3", "hi"); err == nil || code != 409 {
		t.Fatalf("idle chat must refuse, got %v %v", code, err)
	}
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	cursorTake("c4")
	cursorQueue("c4", "stale follow-up")
	if got := stopCall(t, `{"conversation_id":"c4","status":"aborted"}`); len(got) != 0 {
		t.Fatalf("aborted turn must end, got %v", got)
	}
	if q := cursorChatState("c4")["queued"].([]string); len(q) != 1 || q[0] != "stale follow-up" {
		t.Fatalf("aborted desktop turn must keep queued messages: %v", q)
	}
	cursorTake("c4")
}

func TestCursorWinScore(t *testing.T) {
	w := &cursorExtWin{folders: []string{"/a", "/a/b"}}
	if cursorWinScore(w, "/a/b/c") != 4 || cursorWinScore(w, "/x") != 0 || cursorWinScore(w, "/ab") != 0 {
		t.Fatal("score")
	}
}

func TestCursorHostIdleTarget(t *testing.T) {
	req := cursorDesktopListRequest()
	if req.AllWorkspaces == nil || !*req.AllWorkspaces {
		t.Fatal("unfiltered ListSessions is invalid")
	}
	list := &CursorDaemonListSessionsResponse{Sessions: []CursorDaemonSession{
		{SessionID: "idle"}, {SessionID: "busy", RunningTurnID: "turn"},
		{SessionID: "child", Parent: json.RawMessage("{}")},
		{SessionID: "archived", Marks: &CursorDaemonSessionMarks{IsArchived: true}},
		{SessionID: "queued", QueuedTurnIDs: []string{"turn"}},
	}}
	for _, id := range []string{"idle", "busy", "child", "archived", "queued", "missing", ""} {
		if cursorHostIdleTarget(list, id) != (id == "idle") {
			t.Fatalf("wrong routing for %q", id)
		}
	}
}
