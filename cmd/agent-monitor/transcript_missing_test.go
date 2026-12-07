package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranscriptMissingFlags(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.jsonl")
	if err := os.WriteFile(live, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).UnixMilli()
	gone := &Session{ID: "claude:a", Tool: ToolClaude, TranscriptPath: filepath.Join(dir, "gone.jsonl"), LastActivityAt: old}
	here := &Session{ID: "claude:b", Tool: ToolClaude, TranscriptPath: live, LastActivityAt: old}
	fresh := &Session{ID: "claude:c", Tool: ToolClaude, TranscriptPath: filepath.Join(dir, "new.jsonl"), LastActivityAt: time.Now().UnixMilli()}
	byID := map[string]*Session{"claude:a": gone, "claude:b": here, "claude:c": fresh}
	if !sessionTranscriptMissing(gone) || sessionTranscriptMissing(here) || sessionTranscriptMissing(fresh) {
		t.Fatal("session flags wrong")
	}
	if got := withPhase([]*Session{gone, here}); !got[0].TranscriptMissing || got[1].TranscriptMissing {
		t.Fatal("withPhase flags wrong")
	}
	if !threadNoTranscript([]string{"claude:a"}, byID) || threadNoTranscript([]string{"claude:a", "claude:b"}, byID) || threadNoTranscript(nil, byID) {
		t.Fatal("thread flag wrong")
	}
}

func TestItemsAnswerMissingTranscript(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	id := "abcdef12-3456-4789-8abc-def012345678"
	prev := store
	store = NewStore()
	t.Cleanup(func() { store = prev })
	store.sessions["claude:"+id] = &Session{ID: "claude:" + id, SessionID: id, Tool: ToolClaude,
		TranscriptPath: filepath.Join(t.TempDir(), id+".jsonl"), LastActivityAt: time.Now().Add(-time.Hour).UnixMilli()}
	rec := httptest.NewRecorder()
	if !watchedSessionRoute(rec, httptest.NewRequest("GET", "/api/session/claude:"+id+"/items", nil), "claude:"+id+"/items") {
		t.Fatal("route not handled")
	}
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"missing":true`) {
		t.Fatalf("items: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStripHeadingMark(t *testing.T) {
	for in, want := range map[string]string{"# Review request: x": "Review request: x", "  ### Brief: y ": "Brief: y", "#hashtag": "#hashtag", "####### z": "####### z", "plain": "plain", "#": "#"} {
		if got := stripHeadingMark(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	m := []*Session{{Title: "# Brief: ship it", Cwd: "/w/r"}}
	if got := threadTitle(m, ""); got != "Brief: ship it" {
		t.Fatalf("threadTitle %q", got)
	}
	m = []*Session{{FirstMessage: "## Review request: a\nbody", Cwd: "/w/r"}}
	if got := threadTitle(m, ""); got != "Review request: a" {
		t.Fatalf("first message title %q", got)
	}
}

func TestStaleSettledDropsOpenErrors(t *testing.T) {
	now := time.Now().UnixMilli()
	week := (7 * 24 * time.Hour).Milliseconds()
	mk := func(st State, last int64) *ThreadV3 { return &ThreadV3{Thread: Thread{State: st, LastAt: last}} }
	for _, c := range []struct {
		t    *ThreadV3
		want bool
	}{
		{mk(StateAbandoned, now-week-1000), true},
		{mk(StateCompleted, now-week-1000), true},
		{mk(StateAbandoned, now-1000), false},
		{mk(StateRunning, now-week-1000), false},
	} {
		if got := staleSettled(c.t, now); got != c.want {
			t.Errorf("%s: got %v", c.t.State, got)
		}
	}
}
