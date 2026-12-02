package main

import (
	"strings"
	"testing"
	"time"
)

func resetDrift() {
	drift.Lock()
	drift.ring, drift.panes, drift.active = nil, map[string]*driftPane{}, map[string]DriftEvent{}
	drift.Unlock()
	driftAlive = func(int) bool { return true }
}

// feed shows the same screen at t0 and t0+30s.
func feed(sess *Session, screen string) {
	t0 := time.Unix(1000, 0)
	observePromptDrift(sess, screen, t0)
	observePromptDrift(sess, screen, t0.Add(30*time.Second))
}

const driftMadeUp = "Building the plan\n\nShall we proceed with the rollout?\n  1. Ship it now\n  2. Hold back\nsecret abcdef0123456789abcdef0123456789abcdef\n"

func TestDriftUnknownPromptReportsOnce(t *testing.T) {
	resetDrift()
	sess := &Session{ID: "claude:a", Tool: ToolClaude, Pid: 1, State: StateRunning}
	feed(sess, driftMadeUp)
	observePromptDrift(sess, driftMadeUp, time.Unix(1100, 0))
	ev := driftEvents()
	if len(ev) != 1 {
		t.Fatalf("want 1 event, got %d", len(ev))
	}
	if strings.Contains(strings.Join(ev[0].Bottom, "\n"), "abcdef0123456789abcdef") {
		t.Fatal("token not redacted")
	}
	if items := needsYouDrift(); len(items) != 1 || items[0].Title != driftTitle || items[0].Answerable {
		t.Fatalf("items %+v", items)
	}
}

func TestDriftKnownScreensReportNothing(t *testing.T) {
	for _, f := range []string{"claude-2.1.332-perm-bash.txt", "claude-2.1.332-ask.txt", "claude-idle.txt", "codex-idle.txt", "codex-0.169-update.txt", "claude-slash.txt"} {
		resetDrift()
		feed(&Session{ID: "x:" + f, Tool: ToolClaude, Pid: 1, State: StateRunning}, readScreen(t, f))
		if n := len(driftEvents()); n != 0 {
			t.Fatalf("%s: %d drift events", f, n)
		}
	}
}

func TestDriftNeedsQuietAndLiveProcess(t *testing.T) {
	resetDrift()
	sess := &Session{ID: "claude:b", Tool: ToolClaude, Pid: 1}
	observePromptDrift(sess, driftMadeUp, time.Unix(1000, 0))
	observePromptDrift(sess, driftMadeUp, time.Unix(1010, 0))
	driftAlive = func(int) bool { return false }
	observePromptDrift(sess, driftMadeUp, time.Unix(1030, 0))
	if n := len(driftEvents()); n != 0 {
		t.Fatalf("%d events", n)
	}
}
