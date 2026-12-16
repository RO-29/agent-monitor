package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ansiCLITerm struct {
	tgt     string
	screens []string
	n       int
	sent    [][]string
	typed   []string
	sess    *Session
}

func (f *ansiCLITerm) target(string) string { return f.tgt }
func (f *ansiCLITerm) screen(string) (string, error) {
	if len(f.screens) == 0 {
		return "", nil
	}
	s := stripANSI(f.screens[min(f.n, len(f.screens)-1)])
	f.n++
	return s, nil
}
func (f *ansiCLITerm) typedScreen(string) (string, error) {
	if len(f.screens) == 0 {
		return "", nil
	}
	return dropDim(f.screens[min(max(f.n-1, 0), len(f.screens)-1)]), nil
}
func (f *ansiCLITerm) keys(_ string, k []string) error { f.sent = append(f.sent, k); return nil }
func (f *ansiCLITerm) text(_ string, s string, enter bool) error {
	if enter {
		s += "⏎"
	}
	f.typed = append(f.typed, s)
	return nil
}
func (f *ansiCLITerm) session(string) *Session { return f.sess }

func setupANSICLITest(t *testing.T, lines ...string) (string, *ansiCLITerm) {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	id := "11223344-5566-4777-8888-99aabbccddee"
	dir := filepath.Join(cfg, "projects", "-w")
	_ = os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prevStore, prevIO, prevPause, prevQ, prevSettle := store, cliIO, cliPause, queueMgr, cliBoxSettle
	t.Cleanup(func() {
		store, cliIO, cliPause, queueMgr, cliBoxSettle = prevStore, prevIO, prevPause, prevQ, prevSettle
	})
	cliBoxSettle = 400 * time.Millisecond
	prevSvc := usageLimitsSvc
	usageLimitsSvc = nil
	t.Cleanup(func() { usageLimitsSvc = prevSvc })
	prevDim := cliSeesDim
	t.Cleanup(func() { cliSeesDim = prevDim })
	cliSeesDim = func(string) bool { return true }
	store, queueMgr, cliPause = nil, nil, 0
	cliBangs.mu.Lock()
	cliBangs.m = map[string][]cliBang{}
	cliBangs.mu.Unlock()
	cliSentBusy.mu.Lock()
	cliSentBusy.m = map[string][]string{}
	cliSentBusy.mu.Unlock()
	f := &ansiCLITerm{
		tgt:  "%51",
		sess: &Session{Tool: ToolClaude, State: StateAwaitingInput, RecentEvents: []RecentEvent{{Kind: "Stop"}}},
	}
	cliIO = f
	return "claude:" + id, f
}

func claude21348Box(body string) string {
	rule := "\x1b[38;5;245m" + strings.Repeat("─", 80) + "\x1b[39m"
	return "✻ Worked for 42s · done 12:10 PM\n\n" +
		rule + "\n" +
		body + "\n" +
		rule + "\n" +
		"\x1b[39m  \x1b[2m\x1b[38;5;240mOpus 5.5\x1b[0m\x1b[38;5;240m │ \x1b[2mrepo\x1b[0m\x1b[38;5;240m \x1b[32m░░░░░░░░░░ 12%\x1b[39m\n"
}

func TestClaude21348MutedSuggestionDropped(t *testing.T) {
	namedTop := "\x1b[38;5;245m" + strings.Repeat("─", 56) + " audit-session ─\x1b[39m"
	bottomRule := "\x1b[38;5;245m" + strings.Repeat("─", 80) + "\x1b[39m"

	cases := []struct {
		name string
		scr  string
	}{
		{"light-256-240", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;240mcover the remaining limits too\x1b[39m")},
		{"dark-256-248", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;248mcheck the rollout logs next\x1b[39m")},
		{"v21346-256-241", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;241mcheck the rollout logs next\x1b[39m")},
		{"v21346-256-246", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;246mcheck the rollout logs next\x1b[39m")},
		{"cube-256-59", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;59mcheck the rollout logs next\x1b[39m")},
		{"rgb-light-95", claude21348Box("\x1b[39m❯\u00a0\x1b[38;2;95;95;95mcover the remaining limits too\x1b[39m")},
		{"rgb-dark-168", claude21348Box("\x1b[39m❯\u00a0\x1b[38;2;168;168;168mcover the remaining limits too\x1b[39m")},
		{"ansi-bright-black-90", claude21348Box("\x1b[39m❯\u00a0\x1b[90mcover the remaining limits too\x1b[39m")},
		{"ansi-256-8", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;8mcover the remaining limits too\x1b[39m")},
		{"colon-256", claude21348Box("\x1b[39m❯\u00a0\x1b[38:5:240mcover the remaining limits too\x1b[39m")},
		{"colon-rgb", claude21348Box("\x1b[39m❯\u00a0\x1b[38:2::95:95:95mcover the remaining limits too\x1b[39m")},
		{"legacy-sgr-2", claude21348Box("\x1b[39m❯\u00a0\x1b[2mbuild the ui mockup now\x1b[0m")},
		{"focused-inverse-before-240", claude21348Box("\x1b[39m❯\u00a0\x1b[7mc\x1b[27m\x1b[38;5;240mover the remaining limits too\x1b[39m")},
		{"focused-inverse-reset-before-240", claude21348Box("\x1b[39m❯\u00a0\x1b[7mc\x1b[0m\x1b[38;5;240mover the remaining limits too\x1b[39m")},
		{"focused-inverse-utf8-before-240", claude21348Box("\x1b[39m❯\u00a0\x1b[7mé\x1b[27m\x1b[38;5;240mtape suivante\x1b[39m")},
		{"focused-inverse-inside-240", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;240m\x1b[7mc\x1b[27mover the remaining limits too\x1b[39m")},
		{"focused-combined-sgr", claude21348Box("\x1b[39m❯\u00a0\x1b[7;38;5;240mc\x1b[27mover the remaining limits too\x1b[39m")},
		{"multiline-carried-sgr", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;240mfirst line of a long suggestion\n  second line wrapped inside the box\x1b[39m")},
		{"multiline-repeated-sgr", claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;240mfirst line of suggestion\x1b[39m\n  \x1b[38;5;240msecond line of suggestion\x1b[39m")},
		{"named-session-rule", "✻ Done\n" + namedTop + "\n\x1b[39m❯\u00a0\x1b[38;5;240mverify staging config\x1b[39m\n" + bottomRule + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dropped := dropDim(tc.scr)
			if got := draftOf(dropped); got != "" {
				t.Fatalf("draftOf = %q, want empty (dropped box: %q)", got, cliInputBox(dropped))
			}
			if !cliBoxEmpty(dropped) {
				t.Fatalf("cliBoxEmpty = false, want true (dropped box: %q)", cliInputBox(dropped))
			}
		})
	}
}

func TestClaude21348BusyMutedPromptAndRealDraftsPreserved(t *testing.T) {
	// Busy Claude Code 2.1.348 renders ❯ itself in muted gray (38;5;240).
	busyEmpty := claude21348Box("\x1b[38;5;240m❯\u00a0\x1b[39m")
	droppedEmpty := dropDim(busyEmpty)
	if !cliBoxEmpty(droppedEmpty) || draftOf(droppedEmpty) != "" {
		t.Fatalf("busy empty box: empty=%v draft=%q box=%q", cliBoxEmpty(droppedEmpty), draftOf(droppedEmpty), cliInputBox(droppedEmpty))
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{"busy-muted-prompt-real-draft", "\x1b[38;5;240m❯\u00a0\x1b[39mcheck the logs", "check the logs"},
		{"plain-draft", "\x1b[39m❯\u00a0fix the migration", "fix the migration"},
		{"cursor-at-start", "\x1b[39m❯\u00a0\x1b[7mf\x1b[27mix the migration", "fix the migration"},
		{"cursor-at-end", "\x1b[39m❯\u00a0fix it\x1b[7m \x1b[27m", "fix it"},
		{"at-mention-highlight", "\x1b[39m❯\u00a0check \x1b[38;5;105m@cmd/main.go\x1b[39m now", "check @cmd/main.go now"},
		{"near-black-256", "\x1b[39m❯\u00a0\x1b[38;5;232mexplicit dark text\x1b[39m", "explicit dark text"},
		{"near-black-rgb", "\x1b[39m❯\u00a0\x1b[38;2;38;38;38mexplicit dark rgb\x1b[39m", "explicit dark rgb"},
		{"near-white-256", "\x1b[39m❯\u00a0\x1b[38;5;255mexplicit bright text\x1b[39m", "explicit bright text"},
		{"near-white-rgb", "\x1b[39m❯\u00a0\x1b[38;2;240;240;240mexplicit bright rgb\x1b[39m", "explicit bright rgb"},
		{"multiline-draft", "\x1b[39m❯\u00a0line one\n  line two", "line one\nline two"},
		{"typed-prefix-plus-ghost-suffix", "\x1b[39m❯\u00a0fix \x1b[7mt\x1b[27m\x1b[38;5;240mhe bug\x1b[39m", "fix"},
		{"bash-real-command", "\x1b[39m!\u00a0ls -la", "!ls -la"},
		{"bash-muted-hint-empty", "\x1b[39m!\u00a0\x1b[38;5;240mPress up to edit queued messages\x1b[39m", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dropped := dropDim(claude21348Box(tc.body))
			if got := draftOf(dropped); got != tc.want {
				t.Fatalf("draftOf = %q, want %q (box: %q)", got, tc.want, cliInputBox(dropped))
			}
		})
	}
}

func TestClaude21348QueueSendClearAndNonTmuxFlow(t *testing.T) {
	suggScr := claude21348Box("\x1b[39m❯\u00a0\x1b[38;5;240mcover the remaining limits too\x1b[39m")
	draftScr := claude21348Box("\x1b[39m❯\u00a0check the rollout first")

	// Persistent 2.1.348 suggestion: no draft banner, send succeeds, clear-draft is a clean no-op.
	id, f := setupANSICLITest(t, `{"type":"user","message":{"role":"user","content":"hi"}}`)
	f.screens = []string{suggScr}
	if v := cliGet(id, ""); v.Draft != "" {
		t.Fatalf("suggestion shown as draft: %q", v.Draft)
	}
	if ph := watchedPhaseOf(f.sess, true, stripANSI(suggScr)); ph != "ready" {
		t.Fatalf("phase with suggestion = %q, want ready", ph)
	}
	f.n = 0
	if code, out := cliPost(id, "send", `{"text":"run the unit tests"}`); code != 200 || strings.Join(f.typed, "|") != "run the unit tests⏎" {
		t.Fatalf("send over suggestion blocked: code=%d out=%v typed=%q", code, out, f.typed)
	}
	f.typed, f.sent, f.n = nil, nil, 0
	if code, out := cliPost(id, "clear-draft", `{}`); code != 200 || len(f.sent) != 0 {
		t.Fatalf("clear-draft over suggestion: code=%d out=%v keys=%v", code, out, f.sent)
	}

	// Real typed draft: still surfaced in Draft, blocks send with 409, and clears cleanly via clear-draft.
	f.screens, f.typed, f.sent, f.n = []string{draftScr}, nil, nil, 0
	if v := cliGet(id, ""); v.Draft != "check the rollout first" {
		t.Fatalf("real draft = %q, want check the rollout first", v.Draft)
	}
	f.n = 0
	if code, _ := cliPost(id, "send", `{"text":"run the unit tests"}`); code != 409 || len(f.typed) != 0 {
		t.Fatalf("real draft must block send: code=%d typed=%q", code, f.typed)
	}
	f.screens, f.typed, f.sent, f.n = []string{draftScr, suggScr}, nil, nil, 0
	if code, out := cliPost(id, "clear-draft", `{}`); code != 200 || len(f.sent) == 0 {
		t.Fatalf("clear real draft: code=%d out=%v keys=%v", code, out, f.sent)
	}

	// Non-tmux host without ANSI colours (!cliSeesDim): never expose plain screen suggestions as a draft.
	cliSeesDim = func(string) bool { return false }
	f.screens, f.n = []string{stripANSI(suggScr)}, 0
	if v := cliGet(id, ""); v.Draft != "" {
		t.Fatalf("non-tmux plain screen shown as draft: %q", v.Draft)
	}
}

func TestCodexAndCursorMutedChromeAndSuggestions(t *testing.T) {
	codexSugg := "Worked for 3s\n\x1b[39m› \x1b[38;5;244mexplain this function\x1b[39m\n\n\x1b[38;5;244mgpt-5.4 · 90% left\x1b[39m\n"
	if got := draftOfFor(ToolCodex, dropDim(codexSugg)); got != "" {
		t.Fatalf("codex muted suggestion = %q, want empty", got)
	}
	codexDraft := "Worked for 3s\n\x1b[38;5;244m› \x1b[39mfix flaky test\n\n\x1b[38;5;244mgpt-5.4 · 90% left\x1b[39m\n"
	if got := draftOfFor(ToolCodex, dropDim(codexDraft)); got != "fix flaky test" {
		t.Fatalf("codex real draft with gray footer = %q, want fix flaky test", got)
	}

	cursorSugg := "┌──────────────────────────────────────┐\n" +
		"\x1b[38;5;244m│ \x1b[39m→ \x1b[38;5;244mAdd a follow-up\x1b[39m                  \x1b[38;5;244m│\x1b[39m\n" +
		"└──────────────────────────────────────┘\n"
	droppedCursorSugg := dropDim(cursorSugg)
	if !cursorInputLine(droppedCursorSugg) || draftOfFor(ToolCursor, droppedCursorSugg) != "" {
		t.Fatalf("cursor suggestion: input=%v draft=%q", cursorInputLine(droppedCursorSugg), draftOfFor(ToolCursor, droppedCursorSugg))
	}

	cursorDraft := "┌──────────────────────────────────────┐\n" +
		"\x1b[38;5;244m│ → \x1b[39mupdate docs                        \x1b[38;5;244m│\x1b[39m\n" +
		"└──────────────────────────────────────┘\n"
	droppedCursorDraft := dropDim(cursorDraft)
	if !cursorInputLine(droppedCursorDraft) || draftOfFor(ToolCursor, droppedCursorDraft) != "update docs" {
		t.Fatalf("cursor draft: input=%v draft=%q", cursorInputLine(droppedCursorDraft), draftOfFor(ToolCursor, droppedCursorDraft))
	}
}

func TestPanePromptOpenIgnoresPromptWordsInSuggestionBox(t *testing.T) {
	rule := strings.Repeat("─", 80)
	for _, sugg := range []string{
		"approve this PR now",
		"allow this command in prod",
		"run this command?",
		"do you want to proceed with rollout",
	} {
		scr := "✻ Worked for 12s\n" + rule + "\n❯\u00a0" + sugg + "\n" + rule + "\n  Opus 5.5 │ repo\n"
		if panePromptOpen(scr) {
			t.Fatalf("suggestion %q inside input box read as open prompt", sugg)
		}
		s := NewStore()
		sess := s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "s1", State: StateAwaitingPermission, HasState: true})
		applyPaneScreen(s, sess, scr)
		if got := s.Get("claude:s1").State; got == StateAwaitingPermission {
			t.Fatalf("suggestion %q prevented stale awaiting-permission from clearing", sugg)
		}
		sessIdle := s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "s2", State: StateAwaitingInput, HasState: true})
		applyPaneScreen(s, sessIdle, scr)
		if got := s.Get("claude:s2").State; got != StateAwaitingInput {
			t.Fatalf("suggestion %q changed awaiting-input to %s", sugg, got)
		}
	}

	// Real prompts remain detected.
	realPrompt := "Do you want to proceed?\n❯ 1. Yes\n  2. No\n\nEsc to cancel\n"
	if !panePromptOpen(realPrompt) {
		t.Fatal("real permission prompt not detected")
	}
	s := NewStore()
	sess := s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "p1", State: StateRunning, HasState: true})
	applyPaneScreen(s, sess, realPrompt)
	if got := s.Get("claude:p1").State; got != StateAwaitingPermission {
		t.Fatalf("real prompt state = %s, want awaiting-permission", got)
	}
}
