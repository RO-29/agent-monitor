package main

import (
	"testing"
	"time"
)

func TestSessionPhase(t *testing.T) {
	now := time.Now()
	today := startOfDay(now)
	ms := now.UnixMilli()
	cases := []struct {
		name string
		s    Session
		need map[string]bool
		want string
	}{
		{"held approval wins over running", Session{ID: "claude:a", State: StateRunning, LastActivityAt: ms}, map[string]bool{"claude:a": true}, phaseNeedsYou},
		{"terminal prompt", Session{ID: "claude:b", State: StateAwaitingPermission, LastActivityAt: ms}, nil, phaseNeedsYou},
		{"open question by transcript", Session{ID: "claude:c", State: StateIdle, TranscriptPath: "/t.jsonl", LastActivityAt: ms}, map[string]bool{"path:/t.jsonl": true}, phaseNeedsYou},
		{"running", Session{ID: "claude:d", State: StateRunning, LastActivityAt: ms}, nil, phaseWorking},
		{"turn ended today", Session{ID: "claude:e", State: StateAwaitingInput, LastActivityAt: ms}, nil, phaseReady},
		{"idle yesterday", Session{ID: "claude:f", State: StateIdle, LastActivityAt: today - 1}, nil, phaseDone},
		{"completed", Session{ID: "claude:g", State: StateCompleted, LastActivityAt: ms}, nil, phaseDone},
	}
	for _, c := range cases {
		if got := sessionPhase(&c.s, c.need, today); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestThreadPhaseMostUrgentWins(t *testing.T) {
	ms := time.Now().UnixMilli()
	byID := map[string]*Session{
		"claude:old": {ID: "claude:old", State: StateCompleted, LastActivityAt: ms},
		"claude:new": {ID: "claude:new", State: StateRunning, LastActivityAt: ms},
	}
	tv := ThreadV3{Thread: Thread{Sessions: []string{"claude:old", "claude:new"}}}
	if p := threadPhase(&tv, byID, nil, startOfDay(time.Now())); p != phaseWorking {
		t.Fatalf("got %s", p)
	}
	tv.Approvals = 1
	if p := threadPhase(&tv, byID, nil, startOfDay(time.Now())); p != phaseNeedsYou {
		t.Fatalf("with an approval got %s", p)
	}
	d := ThreadV3{Kind: "driven", Group: "settled"}
	if p := threadPhase(&d, nil, nil, 0); p != phaseDone {
		t.Fatalf("settled driven got %s", p)
	}
}

func TestToolCallOpenKeepsRunning(t *testing.T) {
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	st := NewStore()
	st.sessions["claude:x"] = &Session{ID: "claude:x", State: StateRunning, LastActivityAt: old,
		RecentEvents: []RecentEvent{{Kind: "UserPromptSubmit"}, {Kind: "PreToolUse", Text: "Bash"}}}
	st.sessions["claude:y"] = &Session{ID: "claude:y", State: StateRunning, LastActivityAt: old,
		RecentEvents: []RecentEvent{{Kind: "PreToolUse"}, {Kind: "PostToolUse"}}}
	st.tick()
	if s := st.Get("claude:x"); s.State != StateRunning {
		t.Fatalf("open tool call decayed to %s", s.State)
	}
	if s := st.Get("claude:y"); s.State != StateIdle {
		t.Fatalf("finished tool call stayed %s", s.State)
	}
}

func TestToolCallOpenJSONL(t *testing.T) {
	cases := []struct {
		name   string
		events []RecentEvent
		want   bool
	}{
		{"open REPL", []RecentEvent{{Kind: "UserPromptSubmit"}, {Kind: "assistant", Text: "→ REPL"}}, true},
		{"open Poll", []RecentEvent{{Kind: "assistant", Text: "→ Poll"}}, true},
		{"closed by tool_result", []RecentEvent{{Kind: "assistant", Text: "→ REPL"}, {Kind: "user", Text: "← tool_result"}}, false},
		{"closed by PostToolUse", []RecentEvent{{Kind: "assistant", Text: "→ Bash"}, {Kind: "PostToolUse"}}, false},
		{"closed by Stop", []RecentEvent{{Kind: "assistant", Text: "→ Poll"}, {Kind: "Stop"}}, false},
		{"closed by assistant text", []RecentEvent{{Kind: "assistant", Text: "→ Bash"}, {Kind: "assistant", Text: "Done."}}, false},
	}
	for _, c := range cases {
		if got := toolCallOpen(&Session{RecentEvents: c.events}); got != c.want {
			t.Errorf("%s: toolCallOpen = %v, want %v", c.name, got, c.want)
		}
	}
}

func setClaudeLiveCacheForTest(t *testing.T, sessions map[string]ClaudeLiveSession) {
	t.Helper()
	claudeLiveCache.mu.Lock()
	prevSessions := claudeLiveCache.sessions
	prevByID := claudeLiveCache.byID
	prevByTmux := claudeLiveCache.byTmux
	prevUpdated := claudeLiveCache.updatedAt
	claudeLiveCache.sessions = nil
	claudeLiveCache.byID = sessions
	claudeLiveCache.byTmux = map[string]ClaudeLiveSession{}
	claudeLiveCache.updatedAt = time.Now()
	claudeLiveCache.mu.Unlock()
	t.Cleanup(func() {
		claudeLiveCache.mu.Lock()
		claudeLiveCache.sessions = prevSessions
		claudeLiveCache.byID = prevByID
		claudeLiveCache.byTmux = prevByTmux
		claudeLiveCache.updatedAt = prevUpdated
		claudeLiveCache.mu.Unlock()
	})
}

func TestTickKeepsClaudeLiveBusy(t *testing.T) {
	setClaudeLiveCacheForTest(t, map[string]ClaudeLiveSession{
		"busy-run":  {SessionID: "busy-run", Status: "busy"},
		"busy-idle": {SessionID: "busy-idle", Status: "busy"},
		"idle-live": {SessionID: "idle-live", Status: "idle"},
	})
	oldRun := time.Now().Add(-70 * time.Minute).UnixMilli()
	oldIdle := time.Now().Add(-70 * time.Minute).UnixMilli()
	st := NewStore()
	st.sessions["claude:busy-run"] = &Session{ID: "claude:busy-run", Tool: ToolClaude, SessionID: "busy-run", State: StateRunning, LastActivityAt: oldRun}
	st.sessions["claude:busy-idle"] = &Session{ID: "claude:busy-idle", Tool: ToolClaude, SessionID: "busy-idle", State: StateIdle, LastActivityAt: oldIdle}
	st.sessions["claude:idle-live"] = &Session{ID: "claude:idle-live", Tool: ToolClaude, SessionID: "idle-live", State: StateRunning, LastActivityAt: oldRun}
	st.sessions["claude:absent"] = &Session{ID: "claude:absent", Tool: ToolClaude, SessionID: "absent", State: StateRunning, LastActivityAt: oldRun}

	st.tick()

	if got := st.Get("claude:busy-run").State; got != StateRunning {
		t.Fatalf("busy running Claude decayed to %s", got)
	}
	if got := st.Get("claude:busy-idle").State; got != StateIdle {
		t.Fatalf("busy idle Claude decayed to %s", got)
	}
	if got := st.Get("claude:idle-live").State; got != StateIdle {
		t.Fatalf("idle-live Claude stayed %s", got)
	}
	if got := st.Get("claude:absent").State; got != StateIdle {
		t.Fatalf("absent Claude stayed %s", got)
	}
}

func TestWithPhasePromotesClaudeLiveBusy(t *testing.T) {
	setClaudeLiveCacheForTest(t, map[string]ClaudeLiveSession{
		"busy-ready":   {SessionID: "busy-ready", Status: "busy"},
		"busy-perm":    {SessionID: "busy-perm", Status: "busy"},
		"busy-stopped": {SessionID: "busy-stopped", Status: "busy"},
		"idle-ready":   {SessionID: "idle-ready", Status: "idle"},
	})
	now := time.Now().UnixMilli()
	in := []*Session{
		{ID: "claude:busy-ready", Tool: ToolClaude, SessionID: "busy-ready", State: StateIdle, LastActivityAt: now},
		{ID: "claude:busy-perm", Tool: ToolClaude, SessionID: "busy-perm", State: StateAwaitingPermission, LastActivityAt: now},
		{ID: "claude:busy-stopped", Tool: ToolClaude, SessionID: "busy-stopped", State: StateAwaitingInput, LastActivityAt: now},
		{ID: "claude:idle-ready", Tool: ToolClaude, SessionID: "idle-ready", State: StateIdle, LastActivityAt: now},
	}
	out := withPhase(in)
	if out[0].Phase != phaseWorking {
		t.Fatalf("busy-ready phase = %s, want %s", out[0].Phase, phaseWorking)
	}
	if out[1].Phase != phaseNeedsYou {
		t.Fatalf("busy-perm phase = %s, want %s", out[1].Phase, phaseNeedsYou)
	}
	if out[2].Phase != phaseReady {
		t.Fatalf("busy-stopped phase = %s, want %s", out[2].Phase, phaseReady)
	}
	if out[3].Phase != phaseReady {
		t.Fatalf("idle-ready phase = %s, want %s", out[3].Phase, phaseReady)
	}
	tv := ThreadV3{Thread: Thread{Sessions: []string{"claude:busy-ready"}}}
	if p := threadPhase(&tv, map[string]*Session{"claude:busy-ready": in[0]}, nil, startOfDay(time.Now())); p != phaseWorking {
		t.Fatalf("threadPhase(busy-ready) = %s, want %s", p, phaseWorking)
	}
}
