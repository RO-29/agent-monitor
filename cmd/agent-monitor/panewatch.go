package main

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Claude shows decision prompts in its TUI — AskUserQuestion menus and
// tool-permission prompts — that need a human answer. These arrive as tool
// calls, so the PreToolUse hook marks the session "running" and the Notification
// hook (which sets awaiting-*) never fires for them. So they'd never reach the
// Approvals tab. We instead detect the prompt straight from the pane content and
// flip the session to awaiting-input while it's showing, so it surfaces.

// Strong signals that a pane is parked on a decision prompt (not just idle at
// the "❯ " input box or busy with a spinner).
var (
	reMenuCursor      = regexp.MustCompile(`^\s*[❯›]\s*[1-9]\.`)
	reBoxPromptFooter = regexp.MustCompile(`(?i)(enter to select|enter to confirm|enter continue · esc|↑/↓ to navigate|esc to cancel|(?:^|\n)\s*[❯›]?\s*[1-9]\.\s)`)
)

// panePromptOpen: a menu-like screen is a prompt unless Claude's input box (❯, ! or # mode) is drawn below the menu text.
func panePromptOpen(screen string) bool {
	tail := lastLines(screen, 24)
	if !rePanePrompt.MatchString(tail) {
		return false
	}
	lines := strings.Split(strings.TrimRight(tail, "\n"), "\n")
	last, rules := -1, []int{}
	for i, ln := range lines {
		if rePanePrompt.MatchString(ln) {
			last = i
		}
		if isBoxRule(strings.TrimSpace(ln)) {
			rules = append(rules, i)
		}
	}
	for k := 0; k+1 < len(rules); k++ {
		a, b := rules[k], rules[k+1]
		box := strings.TrimSpace(strings.Join(lines[a+1:b], "\n"))
		if strings.ContainsAny(firstRune(box), "❯!#") && !reMenuCursor.MatchString(box) &&
			(a > last || (b > last && !reBoxPromptFooter.MatchString(box))) {
			return false
		}
	}
	return true
}

func firstRune(s string) string {
	for _, r := range s {
		return string(r)
	}
	return ""
}

var rePanePrompt = regexp.MustCompile(`(?i)(enter to select|enter to confirm|enter continue · esc|↑/↓ to navigate|to navigate|` +
	`do you want to proceed|do you want to create|[❯›]\s*[1-9]\.\s|(?:^|\n)\s*[1-9]\.\s+(yes|no|allow|don't|do not)|` +
	// Codex approval prompts (interactive; not logged as JSONL events):
	`allow codex|allow command|allow this|approve (command|this|the|patch)|apply patch\?|run (this )?command\?|\[y/n\]|\(y/n\))`)

// startPanePromptWatcher polls registered panes and keeps a session's awaiting
// state in sync with what its pane actually shows. For a pane we can see, the
// pane IS the source of truth: a decision prompt on screen ⇒ awaiting, none ⇒
// not awaiting. It's edge-triggered (writes only when the awaiting-ness flips),
// and stateless — so a stale awaiting always clears once its prompt is gone,
// even across a daemon restart (the previous owned-set approach could leave a
// prompt stuck awaiting forever after a restart).
func startPanePromptWatcher(s *Store, pr *PaneRegistry) {
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for range t.C {
			wts := promptWatchTargets(pr)
			screens := captureWatchTargets(wts)
			for _, wt := range wts {
				sess := s.Get(wt.agentID)
				if sess == nil {
					continue
				}
				content, ok := screens[wt.target]
				if !ok {
					continue // pane vanished / tmux busy — leave state as-is
				}
				applyPaneScreen(s, sess, content)
				observePromptDrift(sess, content, time.Now())
			}
			scanLoginScreens(wts, screens)
		}
	}()
}

// applyPaneScreen keeps the "prompt open" state in step with the screen.
// A finished turn (awaiting-input) has no prompt on screen and is left alone.
func applyPaneScreen(s *Store, sess *Session, content string) {
	if sess.Tool == ToolCursor || sess.Tool == ToolCursorAgent {
		applyCursorPaneScreen(s, sess, content)
		return
	}
	if sess.Tool != ToolClaude && sess.Tool != ToolCodex {
		applyOtherPaneScreen(s, sess, content)
		return
	}
	atPrompt := panePromptOpen(content)
	agentName := paneAgentName(sess.Tool)
	switch {
	case atPrompt && sess.State != StateAwaitingPermission && parsedPromptOpen(content):
		paneSeenPrompt(sess.ID, promptKey(content))
		s.SetState(sess.Tool, sess.SessionID, StateAwaitingPermission, promptSummaryAs(lastLines(content, 24), agentName))
	case atPrompt && sess.State == StateAwaitingPermission && parsedPromptOpen(content) && paneSeenPrompt(sess.ID, promptKey(content)):
		// A different prompt replaced the one shown: its card must not keep the old question.
		s.SetState(sess.Tool, sess.SessionID, StateAwaitingPermission, promptSummaryAs(lastLines(content, 24), agentName))
	case !atPrompt && sess.State == StateAwaitingPermission:
		next := StateRunning // the prompt was answered
		if sessionEnded(sess.ID) {
			next = StateCompleted // a prompt shown on /exit: the session stays ended
		}
		s.SetState(sess.Tool, sess.SessionID, next, "")
	}
}

// Cursor and OpenCode permission prompts: a card that says to answer in the terminal (no keys are known).
var reOtherPrompt = regexp.MustCompile(`(?i)(\(y/n\)|\[y/n\]|run (this )?command\?|permission required|allow once|allow always|` +
	`\(esc or n\)|skip \(esc|reject \(|approve\?|do you want to (run|allow|proceed)|enter confirm|enter submit)`)

var reCursorPrompt = regexp.MustCompile(`(?i)(\(y/n\)|\[y/n\]|run (this )?command\?|permission required|allow once|allow always|` +
	`\((?:esc or n|n or esc)\)|skip \(esc|reject \(|approve\?|do you want to (run|allow|proceed)|enter confirm|enter submit|` +
	`switch to .+ mode\?|ready to build\?|\bbuild locally\b|clarifying questions|question\s+\d+\s+of\s+\d+|` +
	`reproduction steps|ready to proceed\?|command execution|network access configuration|workspace trust required|mcp server approval required)`)

var otherAgentNames = map[Tool]string{
	ToolCursor:      "Cursor",
	ToolCursorAgent: "Cursor",
	ToolOpencode:    "OpenCode",
	ToolPi:          "Pi",
	ToolHermes:      "Hermes",
	ToolGemini:      "Gemini",
	ToolAmp:         "Amp",
	ToolGoose:       "Goose",
	ToolQwen:        "Qwen",
	ToolKiro:        "Kiro",
	ToolCrush:       "Crush",
	ToolGrok:        "Grok",
	ToolAider:       "Aider",
	ToolMuse:        "Muse",
}

func paneAgentName(t Tool) string {
	switch t {
	case ToolClaude:
		return "Claude"
	case ToolCodex:
		return "Codex"
	default:
		return firstOf(otherAgentNames[t], "The agent")
	}
}

func cursorPromptKey(tail string) string {
	if k := promptKey(tail); k != "" {
		return k
	}
	sum := sha256.Sum256([]byte(compactText(strings.ReplaceAll(tail, "❯", " "))))
	return hex.EncodeToString(sum[:6])
}

// applyCursorPaneScreen watches the last 30 lines of a Cursor CLI pane for interactive prompts and mode dialogs.
func applyCursorPaneScreen(s *Store, sess *Session, content string) {
	tail := lastLines(content, 30)
	open := reCursorPrompt.MatchString(tail)
	key := ""
	if open {
		key = cursorPromptKey(tail)
	}
	switch {
	case open && sess.State != StateAwaitingPermission:
		paneSeenPrompt(sess.ID, key)
		s.SetState(sess.Tool, sess.SessionID, StateAwaitingPermission, promptSummaryAs(tail, "Cursor"))
	case open && sess.State == StateAwaitingPermission && paneSeenPrompt(sess.ID, key):
		s.SetState(sess.Tool, sess.SessionID, StateAwaitingPermission, promptSummaryAs(tail, "Cursor"))
	case !open && sess.State == StateAwaitingPermission:
		next := StateRunning
		if sessionEnded(sess.ID) {
			next = StateCompleted
		}
		s.SetState(sess.Tool, sess.SessionID, next, "")
	}
}

func applyOtherPaneScreen(s *Store, sess *Session, content string) {
	tail := lastLines(content, 18)
	open := cliAgentPromptOpen(string(sess.Tool), content) || reOtherPrompt.MatchString(lastLines(content, 12))
	switch {
	case open && sess.State != StateAwaitingPermission:
		s.SetState(sess.Tool, sess.SessionID, StateAwaitingPermission, promptSummaryAs(tail, firstOf(otherAgentNames[sess.Tool], "The agent")))
	case !open && sess.State == StateAwaitingPermission:
		next := StateRunning
		if sessionEnded(sess.ID) {
			next = StateCompleted
		}
		s.SetState(sess.Tool, sess.SessionID, next, "")
	}
}

// paneKeys is the last prompt fingerprint seen per session; paneSeenPrompt reports a change from a known one.
var paneKeys = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

func paneSeenPrompt(id, key string) bool {
	if key == "" {
		return false
	}
	paneKeys.Lock()
	defer paneKeys.Unlock()
	old, had := paneKeys.m[id]
	paneKeys.m[id] = key
	return had && old != key
}

// ended holds sessions whose SessionEnd hook fired; a prompt shown while they exit must not mark them running again.
var ended = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

func markSessionEnded(id string, done bool) {
	ended.Lock()
	defer ended.Unlock()
	if done {
		ended.m[id] = true
	} else {
		delete(ended.m, id)
	}
}

func sessionEnded(id string) bool {
	ended.Lock()
	defer ended.Unlock()
	return ended.m[id]
}

// parsedPromptOpen is true only for a prompt agent-monitor can read: the broad pattern also matches output such as "(y/n)".
func parsedPromptOpen(screen string) bool {
	return claudePermOptions(screen) != nil || codexPermOptions(screen) != nil ||
		strings.Contains(screen, "Enter to select") || strings.Contains(screen, "Enter to confirm") || strings.Contains(screen, "enter continue · esc") || len(planOptionsOnScreen(screen)) > 0
}

type promptWatchTarget struct{ agentID, target string }

var capturePanesFn = CapturePanes

// captureWatchTargets reads every watched screen: all tmux panes with one process, hosts by their own route.
// A failed batch falls back to one capture per pane, so one dead pane does not hide the others.
func captureWatchTargets(wts []promptWatchTarget) map[string]string {
	out := map[string]string{}
	var panes []string
	for _, wt := range wts {
		if _, isHost, _ := targetHost(wt.target); isHost {
			if c, err := targetCapture(wt.target, 30, true); err == nil {
				out[wt.target] = c
			}
		} else {
			panes = append(panes, wt.target)
		}
	}
	// A pane that failed lately stays out of the one-call capture, so one dead pane does not fail every tick.
	var batch, alone []string
	now := time.Now()
	for p, t := range badPanes {
		if now.Sub(t) > 5*time.Minute {
			delete(badPanes, p)
		}
	}
	for _, p := range panes {
		if t, bad := badPanes[p]; bad && now.Sub(t) < 30*time.Second {
			alone = append(alone, p)
		} else {
			batch = append(batch, p)
		}
	}
	if m, err := capturePanesFn(batch, 30); err == nil {
		for k, v := range m {
			out[k] = v
		}
	} else {
		alone = append(alone, batch...)
	}
	for _, p := range alone {
		if c, err := targetCapture(p, 30, true); err == nil {
			out[p] = c
			delete(badPanes, p)
		} else {
			badPanes[p] = now
		}
	}
	return out
}

// badPanes holds panes whose capture failed lately; only the watcher goroutine uses it.
var badPanes = map[string]time.Time{}

// promptWatchTargets lists every session with a terminal: hosts first, then tmux panes without a host.
func promptWatchTargets(pr *PaneRegistry) []promptWatchTarget {
	var out []promptWatchTarget
	seen := map[string]bool{}
	if hostRegistry != nil {
		for _, h := range hostRegistry.List() {
			if h.SessionID == "" {
				continue
			}
			id := sid(h.Tool, h.SessionID)
			seen[h.SessionID] = true
			out = append(out, promptWatchTarget{agentID: id, target: hostTargetPrefix + h.HostID})
		}
	}
	for _, reg := range pr.List() {
		if seen[reg.SessionID] {
			continue
		}
		out = append(out, promptWatchTarget{agentID: reg.AgentID, target: reg.PaneID})
	}
	return out
}

// lastLines returns the final n non-empty-trimmed lines of s.
func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := end - n
	if start < 0 {
		start = 0
	}
	return strings.Join(lines[start:end], "\n")
}

// promptSummary picks a one-line gist for the session message — the question
// line (ends in "?") if present, else the first offered option.
func promptSummary(tail string) string { return promptSummaryAs(tail, "Claude") }

func promptSummaryAs(tail, agent string) string {
	for _, ln := range strings.Split(tail, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasSuffix(t, "?") && len(t) > 3 {
			return clip(t, 160)
		}
	}
	return agent + " is waiting for your answer"
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
