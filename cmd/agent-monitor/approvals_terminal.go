package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Approvals for a session agent-monitor can type into: the CLI shows its own prompt at once, the card
// shows on every surface, a card decision is typed into the terminal, and a terminal answer closes the card.

const (
	approvalsModeBoth      = "both"
	approvalsModeHold      = "hold"
	approvalSourceTerminal = "terminal-shown"
	stateAnsweredInTerm    = "answered-in-terminal"
)

// termWatch is the per-approval state of a terminal-shown approval.
type termWatch struct {
	transcript string
	from       int64 // transcript offset to scan from

	sending bool
	sent    *approvalDecision
	sentBy  string
	seen    bool // the prompt was on screen at least once
	gone    int  // checks in a row with the prompt off screen after it was seen
	lost    int  // checks in a row with no reachable terminal
	covered int  // checks in a row with another prompt drawn over this one
}

// Swapped by tests.
var (
	approvalPaneFn      = watchedPane
	termApprovalPoll    = time.Second
	termApprovalMaxAge  = 24 * time.Hour
	termSentConfirm     = 90 * time.Second
	termGoneAllowChecks = 3
	termCoveredChecks   = 60 // one check a second: a minute under another prompt
	termGoneOtherChecks = 10
)

var errNotOnScreen = errors.New("the terminal does not show this prompt now; answer it in the terminal")

func terminalReachable(storeID string) bool {
	if hostForSession(storeID) != nil {
		return true
	}
	p := watchedPane(storeID)
	return p.Registered && p.Live && p.Sendable
}

// transcriptSlack is how far before the request the scan starts, so the tool call itself is read.
const transcriptSlack = 1 << 20

// showInTerminal stores a terminal-shown card; false when the same prompt already has one.
func (s *ApprovalStore) showInTerminal(hook string, a *Approval, p hookPayload) bool {
	a.Source, a.ToolUseID = approvalSourceTerminal, p.ToolUseID
	tw := &termWatch{transcript: p.TranscriptPath}
	if st, err := os.Stat(p.TranscriptPath); err == nil && st.Size() > transcriptSlack {
		tw.from = st.Size() - transcriptSlack
	}
	pa := &pendingApproval{a: a, hook: hook, reply: make(chan approvalDecision, 1), term: tw}
	s.mu.Lock()
	// PreToolUse and PermissionRequest can both fire for one question or plan; the terminal shows one prompt.
	for _, o := range s.pending {
		if o.term != nil && o.a.SessionID == a.SessionID && o.a.ToolName == a.ToolName && sameInput(o.a.Input, a.Input) {
			if o.a.ToolUseID == "" {
				o.a.ToolUseID = a.ToolUseID
			}
			s.mu.Unlock()
			return false
		}
	}
	s.addPendingLocked(pa)
	snap := copyApproval(a)
	s.mu.Unlock()
	publishV3("approval", "approval", snap)
	go s.watchTerminal(a.ID, termApprovalPoll)
	return true
}

// decideInTerminal types a card decision into the session's terminal once its prompt is on screen.
func (s *ApprovalStore) decideInTerminal(id string, d approvalDecision, by string) (*Approval, int, error) {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok || p.term == nil {
		s.mu.Unlock()
		return nil, http.StatusConflict, errors.New("approval is not pending")
	}
	if p.term.sent != nil || p.term.sending {
		s.mu.Unlock()
		return nil, http.StatusConflict, errors.New("a decision was already sent to the terminal")
	}
	if s.olderLookalikeLocked(p.a) {
		s.mu.Unlock()
		return nil, statusRefused, errors.New("an older request in this session looks the same on screen; answer that one first")
	}
	p.term.sending = true
	a := copyApproval(p.a)
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		p.term.sending = false
		s.mu.Unlock()
	}

	pane := approvalPaneFn(a.SessionID)
	if !pane.Registered || !pane.Sendable {
		release()
		return nil, http.StatusConflict, errors.New("the session's terminal is not reachable; answer it in the terminal")
	}
	target := pane.Target()
	screen, err := termCaptureFn(target)
	if err != nil {
		release()
		return nil, http.StatusBadGateway, fmt.Errorf("could not read the terminal: %v", err)
	}
	steps, code, err := terminalKeySteps(a, d, screen)
	if err != nil {
		release()
		return nil, code, err
	}
	for i, st := range steps {
		if i > 0 && termStepDelay > 0 {
			time.Sleep(termStepDelay)
		}
		if st.Pause > 0 {
			time.Sleep(time.Duration(st.Pause) * time.Millisecond)
		}
		if st.verifyCodexDismissed && termStepDelay > 0 {
			if err := waitCodexPromptDismissed(target); err != nil {
				s.markSent(id, d, by)
				return nil, http.StatusConflict, err
			}
		}
		if st.Text != "" {
			err = termAnswerSender.Text(target, st.Text)
		} else {
			err = termAnswerSender.Keys(target, st.Keys)
		}
		if err != nil {
			if i == 0 {
				release()
			} else {
				s.markSent(id, d, by)
			}
			return nil, http.StatusBadGateway, fmt.Errorf("sending to the terminal: %v", err)
		}
	}
	snap := s.markSent(id, d, by)
	if snap == nil {
		return nil, http.StatusConflict, errors.New("approval is not pending")
	}
	if d.Always && d.Behavior == "allow" && a.Kind == "permission" && d.AlwaysScope != "claude" {
		s.addAlwaysRule(a)
	}
	return snap, http.StatusOK, nil
}

func (s *ApprovalStore) markSent(id string, d approvalDecision, by string) *Approval {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok || p.term == nil {
		s.mu.Unlock()
		return nil
	}
	p.term.sending, p.term.sent, p.term.sentBy, p.term.gone = false, &d, by, 0
	p.a.SentAt = time.Now().UnixMilli()
	snap := copyApproval(p.a)
	s.mu.Unlock()
	publishV3("approval", "approval", snap)
	return snap
}

func (s *ApprovalStore) watchTerminal(id string, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		if !s.checkTerminal(id) {
			return
		}
	}
}

// checkTerminal looks once for the answer; false when the approval left pending.
func (s *ApprovalStore) checkTerminal(id string) bool {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok || p.term == nil {
		s.mu.Unlock()
		return false
	}
	a := copyApproval(p.a)
	tw := *p.term
	s.mu.Unlock()

	if tw.transcript == "" {
		if ref := resolveWatched(a.SessionID); ref.Path != "" {
			tw.transcript = ref.Path
			s.updateWatch(id, func(w *termWatch) { w.transcript = ref.Path })
		}
	}
	if out, ok := terminalOutcome(a, tw.transcript, tw.from); ok {
		s.closeFromTerminal(id, out)
		return false
	}
	if time.Since(time.UnixMilli(a.CreatedAt)) > termApprovalMaxAge {
		s.finish(id, "expired", "", "", nil)
		return false
	}
	pane := approvalPaneFn(a.SessionID)
	if !pane.Registered || !pane.Live {
		lost := 0
		s.updateWatch(id, func(w *termWatch) { w.lost++; lost = w.lost })
		if lost >= 5 {
			s.finish(id, "expired", "", "the session's terminal is gone", nil)
			return false
		}
		return true
	}
	screen, err := termCaptureFn(pane.Target())
	if err != nil {
		return true
	}
	on := promptOnScreen(a, screen)
	// Another prompt drawn over this one hides it; that is not an answer.
	covered := !on && panePromptOpen(screen)
	var gone, coveredFor int
	var seen bool
	s.updateWatch(id, func(w *termWatch) {
		w.lost = 0
		if covered {
			w.gone = 0 // two one-tick flickers apart are not "gone for two checks"
		}
		if covered && w.seen {
			w.covered++
		} else {
			w.covered = 0
		}
		if on {
			w.seen, w.gone = true, 0
		} else if !covered && (w.seen || w.sent != nil) {
			w.gone++
		}
		gone, seen, coveredFor = w.gone, w.seen, w.covered
	})
	switch {
	case tw.sent != nil && gone >= 2:
		s.closeFromTerminal(id, termOutcome{})
		return false
	case tw.sent != nil && on && time.Since(time.UnixMilli(a.SentAt)) > termSentConfirm:
		s.clearSent(id)
	case tw.sent == nil && seen && coveredFor >= termCoveredChecks:
		// Covered for a minute: it was most likely answered under the cover; record no choice.
		s.closeFromTerminal(id, termOutcome{})
		return false
	case tw.sent == nil && seen && a.Kind == "permission" && gone >= termGoneAllowChecks:
		// A rejection writes its result at once, so a prompt that left with no result means the tool runs.
		s.closeFromTerminal(id, termOutcome{state: "allowed", choice: "Yes"})
		return false
	case tw.sent == nil && seen && gone >= termGoneOtherChecks:
		s.closeFromTerminal(id, termOutcome{})
		return false
	}
	return true
}

func (s *ApprovalStore) updateWatch(id string, fn func(w *termWatch)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pending[id]; ok && p.term != nil {
		fn(p.term)
	}
}

// clearSent puts the card back when the terminal still shows the prompt long after the keys went in.
func (s *ApprovalStore) clearSent(id string) {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok || p.term == nil {
		s.mu.Unlock()
		return
	}
	p.term.sent, p.term.sentBy = nil, ""
	p.a.SentAt = 0
	snap := copyApproval(p.a)
	s.mu.Unlock()
	publishV3("approval", "approval", snap)
}

type termOutcome struct {
	state  string // allowed or denied; empty when unknown
	choice string
}

// closeFromTerminal finishes a terminal-shown approval: a sent decision is confirmed, otherwise the terminal answered.
func (s *ApprovalStore) closeFromTerminal(id string, out termOutcome) {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok || p.term == nil {
		s.mu.Unlock()
		return
	}
	sent, by, kind := p.term.sent, p.term.sentBy, p.a.Kind
	s.mu.Unlock()
	if sent != nil {
		state := "allowed"
		if sent.Behavior == "deny" {
			state = "denied"
		}
		s.finishChoice(id, state, by, sent.Message, firstOf(out.choice, decisionChoice(kind, *sent)), nil)
		return
	}
	s.finishChoice(id, stateAnsweredInTerm, "terminal", "", out.choice, nil)
}

// terminalEvent closes the session's terminal-shown approvals on a hook event that only follows an answer.
func (s *ApprovalStore) terminalEvent(tool Tool, sessionID, event, toolName string) {
	switch event {
	case "Stop", "UserPromptSubmit", "SessionEnd", "PostToolUse", "PostToolUseFailure":
	default:
		return
	}
	storeID := sid(tool, sessionID)
	now := time.Now().UnixMilli()
	type item struct {
		id         string
		a          *Approval
		transcript string
		from       int64
	}
	var list []item
	s.mu.Lock()
	for id, p := range s.pending {
		// A PostToolUse of another tool says nothing about this prompt.
		if strings.HasPrefix(event, "PostToolUse") && toolName != p.a.ToolName {
			continue
		}
		if p.term != nil && p.a.SessionID == storeID && p.a.CreatedAt < now {
			list = append(list, item{id, copyApproval(p.a), p.term.transcript, p.term.from})
		}
	}
	s.mu.Unlock()
	for _, it := range list {
		if event == "SessionEnd" {
			s.finish(it.id, "expired", "", "the session ended", nil)
			continue
		}
		out, _ := terminalOutcome(it.a, it.transcript, it.from)
		s.closeFromTerminal(it.id, out)
	}
}

// decisionChoice is the short text of a decision, as the terminal would show it.
func decisionChoice(kind string, d approvalDecision) string {
	if d.Behavior == "deny" {
		if m := strings.TrimSpace(d.Message); m != "" && !d.Interrupt {
			return "No: " + clipString(m, 200)
		}
		return "No"
	}
	switch {
	case kind == "question" && len(d.Answers) > 0:
		parts := make([]string, 0, len(d.Answers))
		for _, v := range d.Answers {
			parts = append(parts, v)
		}
		return clipString(strings.Join(parts, "; "), 200)
	case d.Always:
		return "Yes, don't ask again"
	}
	return "Yes"
}

// ── terminal answers from the transcript ──

func terminalOutcome(a *Approval, path string, from int64) (termOutcome, bool) {
	if path == "" {
		return termOutcome{}, false
	}
	if a.Agent == "codex" {
		return codexToolOutcome(path, a, from)
	}
	return claudeToolOutcome(path, a, from)
}

// openTail opens a transcript at from, or at its last transcriptTailBytes when that is later.
func openTail(path string, from int64) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err == nil {
		if t := st.Size() - transcriptTailBytes; t > from {
			from = t
		}
	}
	if from > 0 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
	}
	return f, nil
}

const rejectMarker = "doesn't want to proceed with this tool use"

// claudeToolOutcome finds the result of the approval's tool call; it skips results older than the approval.
func claudeToolOutcome(path string, a *Approval, from int64) (termOutcome, bool) {
	f, err := openTail(path, from)
	if err != nil {
		return termOutcome{}, false
	}
	defer f.Close()
	type rec struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Timestamp   string `json:"timestamp"`
		Message     struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	type block struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     map[string]any  `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	}
	ids := map[string]bool{}
	var out termOutcome
	found := false
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var rc rec
			if json.Unmarshal(line, &rc) == nil && (rc.Type == "assistant" || rc.Type == "user") {
				var blocks []block
				_ = json.Unmarshal(rc.Message.Content, &blocks)
				for _, b := range blocks {
					switch {
					case rc.Type == "assistant" && b.Type == "tool_use":
						if (a.ToolUseID != "" && b.ID == a.ToolUseID) || (a.ToolUseID == "" && b.Name == a.ToolName && sameInput(b.Input, a.Input)) {
							ids[b.ID] = true
						}
					case rc.Type == "user" && b.Type == "tool_result" && ids[b.ToolUseID]:
						if ts, err := time.Parse(time.RFC3339Nano, rc.Timestamp); err == nil && ts.UnixMilli() < a.CreatedAt-2000 {
							continue
						}
						out, found = classifyClaudeResult(a.Kind, resultText(b.Content), b.IsError), true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return out, found
}

func sameInput(x, y map[string]any) bool {
	if reflect.DeepEqual(x, y) {
		return true
	}
	bx, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(bx) == string(by)
}

func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

func classifyClaudeResult(kind, text string, isError bool) termOutcome {
	if strings.Contains(text, rejectMarker) {
		choice := "No"
		if _, msg, ok := strings.Cut(text, "the user said:\n"); ok && strings.TrimSpace(msg) != "" {
			choice = "No: " + clipString(strings.TrimSpace(msg), 200)
		}
		return termOutcome{state: "denied", choice: choice}
	}
	if kind == "question" {
		if _, ans, ok := strings.Cut(text, "User has answered your questions:"); ok {
			ans = strings.TrimSpace(ans)
			if i := strings.Index(ans, ". You can now continue"); i >= 0 {
				ans = ans[:i]
			}
			return termOutcome{state: "allowed", choice: clipString(ans, 200)}
		}
	}
	if kind == "plan" && isError {
		return termOutcome{state: "denied", choice: "No"}
	}
	return termOutcome{state: "allowed", choice: "Yes"}
}

// codexToolOutcome matches a Codex tool output by ToolUseID (call_id), or by tool family and command/input.
func codexToolOutcome(path string, a *Approval, from int64) (termOutcome, bool) {
	f, err := openTail(path, from)
	if err != nil {
		return termOutcome{}, false
	}
	defer f.Close()
	type rec struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type      string          `json:"type"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Input     json.RawMessage `json:"input"`
			Action    json.RawMessage `json:"action"`
			Output    json.RawMessage `json:"output"`
		} `json:"payload"`
	}
	calls := map[string]bool{}
	wantInput := compactText(codexApprovalMatchText(a))
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var rc rec
			if json.Unmarshal(line, &rc) == nil && rc.Type == "response_item" {
				ts, terr := time.Parse(time.RFC3339Nano, rc.Timestamp)
				switch rc.Payload.Type {
				case "function_call", "custom_tool_call", "local_shell_call":
					if terr == nil && ts.UnixMilli() <= a.CreatedAt+1000 && codexCallMatchesApproval(a, rc.Payload.CallID, rc.Payload.Type, rc.Payload.Name, rc.Payload.Arguments, rc.Payload.Input, rc.Payload.Action, wantInput) {
						calls[rc.Payload.CallID] = true
					}
				case "function_call_output", "custom_tool_call_output":
					matched := (a.ToolUseID != "" && rc.Payload.CallID == a.ToolUseID) || (a.ToolUseID == "" && calls[rc.Payload.CallID])
					if terr == nil && ts.UnixMilli() >= a.CreatedAt && matched {
						text := resultText(rc.Payload.Output)
						if json.Unmarshal(rc.Payload.Output, &struct{}{}) == nil {
							var o struct {
								Output string `json:"output"`
							}
							_ = json.Unmarshal(rc.Payload.Output, &o)
							text += o.Output
						}
						low := strings.ToLower(text)
						if strings.Contains(low, "aborted by user") || strings.Contains(low, "rejected by user") || strings.Contains(low, "declined by user") {
							return termOutcome{state: "denied", choice: "No"}, true
						}
						return termOutcome{state: "allowed", choice: "Yes"}, true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return termOutcome{}, false
}

func codexApprovalMatchText(a *Approval) string {
	if a == nil {
		return ""
	}
	for _, k := range []string{"command", "cmd", "file_path", "path", "patch", "input"} {
		if s := str(a.Input[k]); s != "" {
			return s
		}
	}
	if arr, ok := a.Input["command"].([]any); ok {
		parts := make([]string, 0, len(arr))
		for _, p := range arr {
			parts = append(parts, str(p))
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func codexCallMatchesApproval(a *Approval, callID, ptype, name string, args, input, action json.RawMessage, wantInput string) bool {
	if a == nil {
		return false
	}
	if a.ToolUseID != "" {
		return callID == a.ToolUseID
	}
	toolOK := strings.EqualFold(name, a.ToolName) ||
		(isShellTool(name) && isShellTool(a.ToolName)) ||
		(isPatchTool(name) && isPatchTool(a.ToolName)) ||
		(ptype == "local_shell_call" && isShellTool(a.ToolName))
	if !toolOK {
		return false
	}
	rawArg := strings.TrimSpace(codexRawText(args) + " " + codexRawText(input) + " " + codexRawText(action))
	if rawArg == "" || wantInput == "" {
		return true
	}
	return strings.Contains(compactText(rawArg), wantInput)
}

func codexRawText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func waitCodexPromptDismissed(target string) error {
	for i := 0; i < 5; i++ {
		scr, err := termCaptureFn(target)
		if err == nil && codexPermOptions(scr) == nil {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("the Codex prompt did not close after Escape; feedback was not typed")
}

// ── prompts on screen and their key maps ──

// promptOption is one numbered choice of a CLI prompt; Key is the letter the label names, as "(y)".
type promptOption struct {
	N              int
	Label          string
	Cursor         bool
	Key            string
	InlineFeedback bool
	Amend          bool
}

var (
	rePromptOption = regexp.MustCompile(`^\s*([❯›>])?\s*([1-9])\.\s+(.+?)\s*$`)
	rePromptKey    = regexp.MustCompile(`\(([a-z]|esc)\)$`)
)

// promptOptions reads the numbered choices after the last header line, up to the footer when one is shown.
// Some dialogs (Claude Code WebFetch) end on the last choice with no footer line.
func promptOptions(screen, header, footer string) []promptOption {
	i := strings.LastIndex(screen, header)
	if i < 0 {
		return nil
	}
	var out []promptOption
	for _, ln := range strings.Split(screen[i:], "\n")[1:] {
		if footer != "" && strings.Contains(strings.ToLower(ln), strings.ToLower(footer)) {
			break
		}
		m := rePromptOption.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if n != len(out)+1 {
			if len(out) > 0 {
				break
			}
			continue
		}
		o := promptOption{N: n, Label: m[3], Cursor: m[1] != ""}
		if k := rePromptKey.FindStringSubmatch(o.Label); k != nil {
			o.Key = k[1]
		}
		out = append(out, o)
	}
	return out
}

// Claude Code 2.1.326 permission dialog: "Do you want to …?", numbered choices, "Esc to cancel".
func claudePermOptions(screen string) []promptOption {
	opts := promptOptions(screen, "Do you want to", "Esc to cancel")
	if len(opts) < 2 || !strings.HasPrefix(opts[0].Label, "Yes") {
		return nil
	}
	i := strings.LastIndex(screen, "Do you want to")
	hasAmend := i >= 0 && strings.Contains(strings.ToLower(screen[i:]), "tab to amend")
	for j := range opts {
		opts[j].Amend = hasAmend
		low := strings.ToLower(opts[j].Label)
		if strings.Contains(low, "tell claude") || strings.Contains(low, "what to do differently") || strings.Contains(low, "provide feedback") {
			opts[j].InlineFeedback = true
		}
	}
	return opts
}

// Codex approval, plan, MCP and request_user_input dialogs.
func codexPermOptions(screen string) []promptOption {
	footers := []string{"Press enter to confirm", "enter continue · esc", "enter to confirm", "enter to submit"}
	for _, hdr := range []string{"Would you like to", "Implement this plan?", "Approve MCP", "Allow MCP", "MCP tool", "MCP Server"} {
		for _, foot := range footers {
			if !strings.Contains(strings.ToLower(screen), strings.ToLower(foot)) && hdr != "Would you like to" && hdr != "Implement this plan?" {
				continue
			}
			opts := promptOptions(screen, hdr, foot)
			if len(opts) >= 2 && (hdr != "Would you like to" || strings.HasPrefix(opts[0].Label, "Yes")) {
				return opts
			}
		}
	}
	// Codex request_user_input dialogs end with "enter continue · esc" or "enter to submit".
	low := strings.ToLower(screen)
	for _, foot := range []string{"enter continue · esc", "enter to submit"} {
		idx := strings.LastIndex(low, foot)
		if idx < 0 {
			continue
		}
		lines := strings.Split(screen[:idx], "\n")
		end := len(lines) - 1
		for end >= 0 && strings.TrimSpace(lines[end]) == "" {
			end--
		}
		var rev []promptOption
		for j := end; j >= 0 && j >= end-12; j-- {
			m := rePromptOption.FindStringSubmatch(lines[j])
			if m == nil {
				if len(rev) > 0 {
					break
				}
				continue
			}
			n, _ := strconv.Atoi(m[2])
			o := promptOption{N: n, Label: m[3], Cursor: m[1] != ""}
			if k := rePromptKey.FindStringSubmatch(o.Label); k != nil {
				o.Key = k[1]
			}
			rev = append(rev, o)
		}
		if len(rev) >= 2 {
			out := make([]promptOption, len(rev))
			for j := range rev {
				out[j] = rev[len(rev)-1-j]
			}
			if out[0].N == 1 {
				return out
			}
		}
	}
	return nil
}

// promptNeedle is text the prompt must show for this approval; empty means no content check.
func promptNeedle(a *Approval) string {
	in := a.Input
	var s string
	switch {
	case str(in["file_path"]) != "":
		s = filepath.Base(str(in["file_path"]))
	case str(in["notebook_path"]) != "":
		s = filepath.Base(str(in["notebook_path"]))
	case str(in["url"]) != "":
		s = str(in["url"])
	case a.ToolName == "WebSearch" || str(in["query"]) != "" || str(in["search_term"]) != "":
		s = firstOf(str(in["query"]), str(in["search_term"]))
	case strings.HasPrefix(a.ToolName, "mcp__"):
		parts := strings.SplitN(a.ToolName, "__", 3)
		if len(parts) == 3 && parts[2] != "" {
			s = parts[2]
		} else if len(parts) >= 2 {
			s = parts[1]
		}
	case isPatchTool(a.ToolName):
		if files := patchFiles(str(in["command"]) + str(in["patch"]) + str(in["input"])); len(files) > 0 {
			s = filepath.Base(files[0])
		}
	default:
		switch v := in["command"].(type) {
		case string:
			s = v
		case []any:
			parts := make([]string, 0, len(v))
			for _, p := range v {
				parts = append(parts, str(p))
			}
			s = strings.Join(parts, " ")
		}
	}
	if strings.TrimSpace(s) == "" && len(in) > 0 {
		keys := make([]string, 0, len(in))
		for k := range in {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if v := strings.TrimSpace(str(in[k])); v != "" {
				s = v
				break
			}
		}
	}
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	r := []rune(compactText(s))
	if len(r) > 30 {
		r = r[:30]
	}
	return string(r)
}

// olderLookalikeLocked is true when an older unanswered terminal request of the same session
// cannot be told apart from a on screen: the keys for a would answer that older prompt.
func (s *ApprovalStore) olderLookalikeLocked(a *Approval) bool {
	n := promptNeedle(a)
	for _, q := range s.pending {
		o := q.a
		if q.term == nil || q.term.sent != nil || o.ID == a.ID || o.SessionID != a.SessionID {
			continue
		}
		older := o.CreatedAt < a.CreatedAt || (o.CreatedAt == a.CreatedAt && o.ID < a.ID)
		if on := promptNeedle(o); older && (n == "" || on == "" || on == n) {
			return true
		}
	}
	return false
}

func needleOnScreen(a *Approval, screen string) bool {
	n := promptNeedle(a)
	return n == "" || strings.Contains(compactText(screen), n)
}

// promptOnScreen is true when the terminal shows this approval's prompt.
func promptOnScreen(a *Approval, screen string) bool {
	if a.Agent == "codex" {
		return codexPermOptions(screen) != nil && needleOnScreen(a, screen)
	}
	if a.Agent == "cursor" {
		switch a.Kind {
		case "question":
			return cursorScreenQuestion(screen) != nil || questionOnScreen(screen, toolQuestion("AskUserQuestion", a.ToolUseID, a.Input))
		case "plan":
			return len(cursorPlanOptionsOnScreen(screen)) > 0 || len(planOptionsOnScreen(screen)) > 0
		}
		return (cursorDecisionKey(screen, "yes") != "" || detectKeyedMenu(screen, "cursor") != nil || detectStartPrompt(screen, "cursor") != nil) && needleOnScreen(a, screen)
	}
	if isCLIAgentPromptTarget(a.Agent) {
		return cliAgentPromptOpen(a.Agent, screen) && needleOnScreen(a, screen)
	}
	switch a.Kind {
	case "question":
		// The review tab is still the open form: the user has not submitted it.
		return questionReviewTab(screen) || questionOnScreen(screen, toolQuestion("AskUserQuestion", a.ToolUseID, a.Input))
	case "plan":
		return len(planOptionsOnScreen(screen)) > 0
	}
	return claudePermOptions(screen) != nil && needleOnScreen(a, screen)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// terminalKeySteps maps a card decision to keys for the prompt on screen; the int is the HTTP status of an error.
func terminalKeySteps(a *Approval, d approvalDecision, screen string) ([]keyStep, int, error) {
	if !promptOnScreen(a, screen) {
		return nil, http.StatusConflict, errNotOnScreen
	}
	msg := oneLine(d.Message)
	if len([]rune(msg)) > 2000 {
		return nil, http.StatusBadRequest, errors.New("the message is too long")
	}
	switch {
	case a.Agent == "codex":
		return codexKeySteps(codexPermOptions(screen), d, msg)
	case a.Agent == "cursor":
		return cursorTermKeySteps(a, d, screen, msg)
	case isCLIAgentPromptTarget(a.Agent):
		return cliAgentKeySteps(a, d, screen)
	case a.Agent != "claude":
		return nil, http.StatusBadRequest, fmt.Errorf("%s prompts cannot be answered from a card", a.Agent)
	case a.Kind == "question" && questionReviewTab(screen) && d.Behavior != "deny":
		return nil, statusRefused, errors.New("the form shows its review tab; submit or cancel it in the terminal")
	case a.Kind == "question":
		if d.Behavior == "deny" {
			return claudeEscSteps(d, msg), 0, nil
		}
		q := toolQuestion("AskUserQuestion", a.ToolUseID, a.Input)
		ans, err := answersToTerm(q.Questions, d.Answers)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		steps, err := questionKeyStepsFrom(q.Questions, ans, questionStep(screen, q))
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		return steps, 0, nil
	case a.Kind == "plan":
		return claudePlanSteps(planOptionsOnScreen(screen), d, msg)
	}
	if d.UpdatedInput != nil && !sameInput(d.UpdatedInput, a.Input) {
		return nil, http.StatusBadRequest, errors.New("an edited request cannot be typed into the terminal; allow or deny it as it is")
	}
	return claudePermSteps(claudePermOptions(screen), d, msg)
}

func cursorTermKeySteps(a *Approval, d approvalDecision, screen, msg string) ([]keyStep, int, error) {
	switch a.Kind {
	case "question":
		if d.Behavior == "deny" {
			return claudeEscSteps(d, msg), 0, nil
		}
		q := cursorScreenQuestion(screen)
		if q == nil || len(q.Questions) == 0 {
			q = toolQuestion("AskUserQuestion", a.ToolUseID, a.Input)
		}
		ans, err := answersToTerm(q.Questions, d.Answers)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		steps, err := questionKeyStepsFrom(q.Questions, ans, 0)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		return steps, 0, nil
	case "plan":
		if opts := cursorPlanOptionsOnScreen(screen); len(opts) > 0 {
			return claudePlanSteps(opts, d, msg)
		}
		if opts := planOptionsOnScreen(screen); len(opts) > 0 {
			return claudePlanSteps(opts, d, msg)
		}
	}
	if d.Behavior == "allow" {
		if k := cursorDecisionKey(screen, "yes"); k != "" {
			return []keyStep{{Keys: []string{k}}}, 0, nil
		}
		if p := detectKeyedMenu(screen, "cursor"); p != nil && len(p.keys) > 0 && p.keys[0] != "" {
			return []keyStep{{Keys: []string{p.keys[0]}}}, 0, nil
		}
		return []keyStep{{Keys: []string{"y"}}}, 0, nil
	}
	k := cursorDecisionKey(screen, "no")
	if k == "" {
		k = "Escape"
	}
	steps := []keyStep{{Keys: []string{k}}}
	if msg != "" && !d.Interrupt {
		steps = append(steps, keyStep{Text: msg, Pause: 400}, keyStep{Keys: []string{"Enter"}})
	}
	return steps, 0, nil
}

// claudeEscSteps cancels a question or plan; a message follows as the next prompt.
func claudeEscSteps(d approvalDecision, msg string) []keyStep {
	steps := []keyStep{{Keys: []string{"Escape"}}}
	if msg != "" && !d.Interrupt {
		steps = append(steps, keyStep{Text: msg, Pause: 400}, keyStep{Keys: []string{"Enter"}})
	}
	return steps
}

func matchPlanModeLabel(label, mode string) bool {
	l := strings.ToLower(strings.ReplaceAll(label, "’", "'"))
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "auto", "automode", "auto_mode":
		return strings.Contains(l, "auto mode")
	case "acceptedits", "accept_edits", "auto-accept":
		return strings.Contains(l, "auto-accept") || strings.Contains(l, "accept edits")
	case "clear", "clearcontext", "clear_context":
		return strings.Contains(l, "clear context")
	case "bypasspermissions", "bypass":
		return strings.Contains(l, "bypass")
	case "default", "manual":
		return strings.Contains(l, "manually approve")
	}
	return m != "" && strings.Contains(l, m)
}

func terminalOptionNeedsAdmin(label, key string) bool {
	if key == "p" {
		return true
	}
	l := strings.ToLower(strings.ReplaceAll(label, "’", "'"))
	for _, tok := range []string{
		"auto mode", "bypass", "dontask", "don't ask", "dont ask",
		"always allow", "full-auto", "full auto", "yolo",
		"danger-full-access", "for this session",
	} {
		if strings.Contains(l, tok) {
			return true
		}
	}
	return false
}

func terminalOptionRequestsWrite(label string, isPlan bool) bool {
	l := strings.ToLower(strings.ReplaceAll(label, "’", "'"))
	if isPlan {
		return !strings.Contains(l, "read-only") && !strings.Contains(l, "read only") && !strings.Contains(l, "stay in plan")
	}
	for _, tok := range []string{
		"auto mode", "auto-accept", "accept edits", "bypass", "clear context",
		"manually approve", "full-auto", "full auto", "yolo", "danger-full-access",
	} {
		if strings.Contains(l, tok) {
			return true
		}
	}
	return false
}

func checkTerminalOption(label, key string, d approvalDecision, isPlan bool) (int, error) {
	if d.limited && terminalOptionNeedsAdmin(label, key) {
		return http.StatusForbidden, fmt.Errorf("option %q needs admin access", label)
	}
	if d.readOnly && terminalOptionRequestsWrite(label, isPlan) {
		return http.StatusForbidden, fmt.Errorf("option %q is not allowed on a read-only thread", label)
	}
	return 0, nil
}

func checkTerminalDecisionModes(d approvalDecision) (int, error) {
	if d.PlanMode != "" {
		if d.limited && noApprovalsRequested("", d.PlanMode, "") {
			return http.StatusForbidden, fmt.Errorf("planMode %q disables approvals and needs admin access", d.PlanMode)
		}
		if d.readOnly && planModeRequestsWrite(d.PlanMode) {
			return http.StatusForbidden, fmt.Errorf("planMode %q is not allowed on a read-only thread", d.PlanMode)
		}
	}
	if d.OptionID != "" {
		if _, err := strconv.Atoi(d.OptionID); err != nil {
			if d.limited && noApprovalsRequested("", d.OptionID, "") {
				return http.StatusForbidden, fmt.Errorf("option %q disables approvals and needs admin access", d.OptionID)
			}
			if d.readOnly && planModeRequestsWrite(d.OptionID) {
				return http.StatusForbidden, fmt.Errorf("option %q is not allowed on a read-only thread", d.OptionID)
			}
		}
	}
	return 0, nil
}

// claudePermSteps picks a numbered choice; inline feedback options take digit+text+Enter, Tab-to-amend moves cursor then Tab.
func claudePermSteps(opts []promptOption, d approvalDecision, msg string) ([]keyStep, int, error) {
	if code, err := checkTerminalDecisionModes(d); err != nil {
		return nil, code, err
	}
	digit := func(o promptOption) ([]keyStep, int, error) {
		if code, err := checkTerminalOption(o.Label, o.Key, d, false); err != nil {
			return nil, code, err
		}
		return []keyStep{{Keys: []string{strconv.Itoa(o.N)}}}, 0, nil
	}
	if d.OptionID != "" {
		if n, err := strconv.Atoi(d.OptionID); err == nil {
			for _, o := range opts {
				if o.N == n {
					return digit(o)
				}
			}
		}
		for _, o := range opts {
			if matchPlanModeLabel(o.Label, d.OptionID) {
				return digit(o)
			}
		}
	}
	if d.Behavior == "allow" {
		if d.PlanMode != "" {
			for _, o := range opts {
				if matchPlanModeLabel(o.Label, d.PlanMode) {
					return digit(o)
				}
			}
		}
		if d.Always && d.AlwaysScope == "claude" {
			for _, o := range opts {
				l := strings.ToLower(strings.ReplaceAll(o.Label, "’", "'"))
				if strings.HasPrefix(l, "yes, and") && (strings.Contains(l, "don't ask again") || strings.Contains(l, "always allow") || strings.Contains(l, "accept edits")) {
					return digit(o)
				}
			}
			return nil, http.StatusConflict, errors.New("the terminal offers no \"don't ask again\" choice for this request")
		}
		return digit(opts[0])
	}
	var no *promptOption
	for i := range opts {
		if strings.HasPrefix(opts[i].Label, "No") {
			no = &opts[i]
		}
	}
	if no == nil {
		return nil, http.StatusConflict, errors.New("the terminal shows no \"No\" choice")
	}
	if msg == "" || d.Interrupt {
		return []keyStep{{Keys: []string{strconv.Itoa(no.N)}}}, 0, nil
	}
	low := strings.ToLower(no.Label)
	inline := no.InlineFeedback || strings.Contains(low, "tell claude") || strings.Contains(low, "what to do differently") || strings.Contains(low, "provide feedback")
	if inline && !no.Amend {
		return []keyStep{{Keys: []string{strconv.Itoa(no.N)}}, {Text: msg}, {Keys: []string{"Enter"}}}, 0, nil
	}
	cur := 1
	for _, o := range opts {
		if o.Cursor {
			cur = o.N
		}
	}
	var steps []keyStep
	for i := cur; i < no.N; i++ {
		steps = append(steps, keyStep{Keys: []string{"Down"}})
	}
	for i := cur; i > no.N; i-- {
		steps = append(steps, keyStep{Keys: []string{"Up"}})
	}
	return append(steps, keyStep{Keys: []string{"Tab"}}, keyStep{Text: msg}, keyStep{Keys: []string{"Enter"}}), 0, nil
}

// claudePlanSteps picks a plan choice by OptionID/PlanMode, approves with BTab feedback when msg is set, or sends deny feedback.
func claudePlanSteps(opts []tqPlanOption, d approvalDecision, msg string) ([]keyStep, int, error) {
	if code, err := checkTerminalDecisionModes(d); err != nil {
		return nil, code, err
	}
	if d.Behavior == "allow" {
		if msg != "" {
			if d.readOnly {
				return nil, http.StatusForbidden, errors.New("approving a plan into a writable mode is not allowed on a read-only thread")
			}
			for _, o := range opts {
				if o.Feedback {
					steps, err := planKeyStepsWith(opts, o.N, msg, true)
					if err != nil {
						return nil, http.StatusBadRequest, err
					}
					return steps, 0, nil
				}
			}
		}
		var picked *tqPlanOption
		if d.OptionID != "" {
			if n, err := strconv.Atoi(d.OptionID); err == nil {
				for i := range opts {
					if opts[i].N == n {
						picked = &opts[i]
						break
					}
				}
			}
			if picked == nil {
				for i := range opts {
					if matchPlanModeLabel(opts[i].Label, d.OptionID) {
						picked = &opts[i]
						break
					}
				}
			}
		}
		if picked == nil && d.PlanMode != "" {
			for i := range opts {
				if matchPlanModeLabel(opts[i].Label, d.PlanMode) {
					picked = &opts[i]
					break
				}
			}
		}
		if picked == nil {
			for i := range opts {
				l := strings.ToLower(opts[i].Label)
				if d.limited && terminalOptionNeedsAdmin(opts[i].Label, "") {
					continue
				}
				if strings.HasPrefix(l, "yes") && picked == nil {
					picked = &opts[i]
				}
				if strings.HasPrefix(l, "yes") && strings.Contains(l, "manually approve") {
					picked = &opts[i]
					break
				}
			}
		}
		if picked == nil && len(opts) > 0 {
			picked = &opts[0]
		}
		if picked == nil {
			return nil, http.StatusConflict, errors.New("the terminal shows no choice that approves the plan")
		}
		if code, err := checkTerminalOption(picked.Label, "", d, true); err != nil {
			return nil, code, err
		}
		steps, err := planKeySteps(opts, picked.N, "")
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		return steps, 0, nil
	}
	if msg != "" && !d.Interrupt {
		for _, o := range opts {
			if o.Feedback {
				steps, err := planKeySteps(opts, o.N, msg)
				if err != nil {
					return nil, http.StatusBadRequest, err
				}
				return steps, 0, nil
			}
		}
	}
	return []keyStep{{Keys: []string{"Escape"}}}, 0, nil
}

// codexKeySteps picks the shortcut letter or numbered choice, preferring option 2 (p) for Always and verifying dismissal before deny text.
func codexKeySteps(opts []promptOption, d approvalDecision, msg string) ([]keyStep, int, error) {
	if code, err := checkTerminalDecisionModes(d); err != nil {
		return nil, code, err
	}
	pickOpt := func(o promptOption) ([]keyStep, int, error) {
		if code, err := checkTerminalOption(o.Label, o.Key, d, false); err != nil {
			return nil, code, err
		}
		if o.Key != "" && o.Key != "esc" {
			return []keyStep{{Keys: []string{o.Key}}}, 0, nil
		}
		return []keyStep{{Keys: []string{strconv.Itoa(o.N)}}, {Keys: []string{"Enter"}}}, 0, nil
	}
	if d.Behavior == "allow" {
		if d.OptionID != "" {
			if n, err := strconv.Atoi(d.OptionID); err == nil {
				for _, o := range opts {
					if o.N == n {
						return pickOpt(o)
					}
				}
			}
			for _, o := range opts {
				if matchPlanModeLabel(o.Label, d.OptionID) {
					return pickOpt(o)
				}
			}
		}
		if d.Always {
			for _, o := range opts {
				l := strings.ToLower(strings.ReplaceAll(o.Label, "’", "'"))
				if o.Key == "p" || strings.Contains(l, "don't ask again") || strings.Contains(l, "always allow") || strings.Contains(l, "for this session") {
					return pickOpt(o)
				}
			}
		}
		if code, err := checkTerminalOption(opts[0].Label, opts[0].Key, d, false); err != nil {
			return nil, code, err
		}
		if opts[0].Key != "" && opts[0].Key != "esc" {
			return []keyStep{{Keys: []string{opts[0].Key}}}, 0, nil
		}
		if strings.HasPrefix(strings.ToLower(opts[0].Label), "yes") {
			return []keyStep{{Keys: []string{"y"}}}, 0, nil
		}
		return pickOpt(opts[0])
	}
	steps := []keyStep{{Keys: []string{"Escape"}}}
	if msg != "" && !d.Interrupt {
		steps = append(steps, keyStep{Text: msg, Pause: 500, verifyCodexDismissed: true}, keyStep{Keys: []string{"Enter"}})
	}
	return steps, 0, nil
}

// answersToTerm turns card answers (question text to labels joined by ", ") into terminal form answers.
func answersToTerm(qs []tqQuestion, m map[string]string) ([]tqAnswer, error) {
	out := make([]tqAnswer, len(qs))
	for i, q := range qs {
		v, ok := m[q.Question]
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			return nil, fmt.Errorf("answer every question: %q has no answer", clipString(q.Question, 80))
		}
		idx := func(label string) int {
			for j, o := range q.Options {
				if o.Label == label {
					return j
				}
			}
			return -1
		}
		if q.MultiSelect {
			labels := []string{v}
			if idx(v) < 0 {
				labels = strings.Split(v, ", ")
			}
			var extras []string
			for _, l := range labels {
				l = strings.TrimSpace(l)
				if j := idx(l); j >= 0 {
					out[i].Options = append(out[i].Options, j)
				} else if l != "" {
					extras = append(extras, l)
				}
			}
			if len(extras) > 0 {
				out[i].Text = strings.Join(extras, ", ")
			}
			continue
		}
		if j := idx(v); j >= 0 {
			out[i].Option = &j
		} else {
			out[i].Text = v
		}
	}
	return out, nil
}

// Hermes and Phase 6/7 CLI agent terminal prompt matchers.

type hermesOption struct {
	Key    string
	Label  string
	Cursor bool
}

var (
	reHermesChoice = regexp.MustCompile(`^Choice\s*\[o/s(?:/a)?/D\]:$`)
	reAiderPrompt  = regexp.MustCompile(`(?im)\(Y\)es/\(N\)o(?:/\((?:A\)ll|D\)on't ask again|S\)kip all))*[^\n]*(?:\[(?:Yes|No)\]:|:\s*$)`)
	reKiroPrompt   = regexp.MustCompile(`(?im)(?:allow|trust|approve|run|execute)[^\n]*\[y/n/t\]:?\s*$`)
	reGooseYN      = regexp.MustCompile(`(?i)\[y/n(?:/a)?\]`)
)

func isCLIAgentPromptTarget(agent string) bool {
	switch strings.ToLower(agent) {
	case "hermes", "aider", "gemini", "qwen", "kiro", "kiro-cli", "goose", "crush", "grok", "amp", "muse":
		return true
	}
	return false
}

func cliAgentPromptOpen(agent, screen string) bool {
	switch strings.ToLower(agent) {
	case "hermes":
		if len(hermesBoxOptions(screen)) > 0 {
			return true
		}
		ok, _ := hermesFallbackPrompt(screen)
		return ok
	case "aider":
		ok, _, _ := aiderPrompt(screen)
		return ok
	case "gemini", "qwen":
		return len(geminiQwenPermOptions(screen)) > 0
	case "kiro", "kiro-cli":
		return kiroPrompt(screen)
	case "goose":
		kind, _ := goosePrompt(screen)
		return kind != ""
	case "crush":
		return crushPrompt(screen)
	case "grok":
		return grokPrompt(screen)
	case "amp":
		return ampPrompt(screen)
	case "muse":
		return musePrompt(screen)
	}
	return false
}

func isHermesEmptyOrCursorLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return true
	}
	for _, r := range t {
		switch r {
		case '█', '▉', '▊', '▋', '▌', '▍', '▎', '▏', '░', '▒', '▓', '▔', '▁', '_':
		default:
			return false
		}
	}
	return true
}

func isHermesBoxHint(trim, inner string) bool {
	if !strings.HasPrefix(trim, "│") && !strings.HasPrefix(trim, "┃") && !strings.HasPrefix(trim, "|") {
		return false
	}
	low := strings.ToLower(inner)
	return strings.Contains(low, "navigate") || strings.Contains(low, "enter to") ||
		strings.Contains(low, "esc") || strings.Contains(low, "↑") || strings.Contains(low, "↓")
}

// hermesBoxOptions parses Hermes v0.9.0 prompt_toolkit "Dangerous Command" dialog choices.
func hermesBoxOptions(screen string) []hermesOption {
	clean := reANSI.ReplaceAllString(screen, "")
	idx := strings.LastIndex(clean, "Dangerous Command")
	if idx < 0 {
		return nil
	}
	lines := strings.Split(clean[idx:], "\n")[1:]
	var opts []hermesOption
	hasOnce, hasDeny, hasCursor := false, false, false
	lastOptIdx, boxCloseIdx := -1, -1
	for i, raw := range lines {
		trim := strings.TrimSpace(raw)
		if (strings.HasPrefix(trim, "╰") || strings.HasPrefix(trim, "└")) && len(opts) > 0 {
			boxCloseIdx = i
			break
		}
		if strings.Trim(trim, "─━═│┃|├┤┼ ") == "" {
			continue
		}
		inner := strings.TrimSpace(strings.Trim(trim, "│┃|"))
		if inner == "" {
			continue
		}
		cursor := false
		for _, mark := range []string{"❯", "›", ">"} {
			if strings.HasPrefix(inner, mark) {
				cursor = true
				inner = strings.TrimSpace(strings.TrimPrefix(inner, mark))
				break
			}
		}
		low := strings.ToLower(inner)
		key := ""
		switch {
		case strings.HasPrefix(low, "allow once"):
			key, hasOnce = "once", true
		case strings.HasPrefix(low, "allow for this session"):
			key = "session"
		case strings.HasPrefix(low, "add to permanent allowlist"):
			key = "always"
		case low == "deny" || strings.HasPrefix(low, "deny ") || strings.HasPrefix(low, "deny("):
			key, hasDeny = "deny", true
		case strings.HasPrefix(low, "show full command"):
			key = "view"
		}
		if key != "" {
			opts = append(opts, hermesOption{Key: key, Label: inner, Cursor: cursor})
			lastOptIdx = i
			if cursor {
				hasCursor = true
			}
		} else if len(opts) > 0 && !isHermesBoxHint(trim, inner) {
			return nil
		}
	}
	if !hasOnce || !hasDeny || !hasCursor || len(opts) < 2 {
		return nil
	}
	tailStart := lastOptIdx + 1
	if boxCloseIdx >= 0 {
		tailStart = boxCloseIdx + 1
	}
	for _, trailing := range lines[tailStart:] {
		if !isHermesEmptyOrCursorLine(trailing) {
			return nil
		}
	}
	return opts
}

// hermesFallbackPrompt detects Hermes non-TUI "Choice [o/s/a/D]:" prompts at the active bottom line.
func hermesFallbackPrompt(screen string) (ok bool, allowAlways bool) {
	clean := reANSI.ReplaceAllString(screen, "")
	lines := strings.Split(clean, "\n")
	end := len(lines) - 1
	for end >= 0 && isHermesEmptyOrCursorLine(lines[end]) {
		end--
	}
	if end < 0 {
		return false, false
	}
	bottom := strings.TrimSpace(lines[end])
	if !reHermesChoice.MatchString(bottom) {
		return false, false
	}
	return true, strings.Contains(bottom, "/a/")
}

func hermesBoxKeySteps(opts []hermesOption, d approvalDecision) ([]keyStep, int, error) {
	if d.Behavior == "deny" {
		return []keyStep{{Keys: []string{"C-c"}}}, 0, nil
	}
	cur := 0
	for i, o := range opts {
		if o.Cursor {
			cur = i
			break
		}
	}
	findKey := func(k string) int {
		for i, o := range opts {
			if o.Key == k {
				return i
			}
		}
		return -1
	}
	tgt := -1
	switch strings.ToLower(strings.TrimSpace(d.OptionID)) {
	case "once", "session", "always", "deny":
		tgt = findKey(strings.ToLower(strings.TrimSpace(d.OptionID)))
	default:
		if d.Always {
			if tgt = findKey("always"); tgt < 0 {
				tgt = findKey("session")
			}
		} else {
			tgt = findKey("once")
		}
	}
	if tgt < 0 {
		return nil, http.StatusConflict, errors.New("the Hermes prompt does not offer the requested choice")
	}
	var steps []keyStep
	for i := cur; i < tgt; i++ {
		steps = append(steps, keyStep{Keys: []string{"Down"}})
	}
	for i := cur; i > tgt; i-- {
		steps = append(steps, keyStep{Keys: []string{"Up"}})
	}
	return append(steps, keyStep{Keys: []string{"Enter"}}), 0, nil
}

// hermesFallbackKeySteps sends explicit o/s/a/d + Enter; bare Enter defaults to Deny.
func hermesFallbackKeySteps(allowAlways bool, d approvalDecision) ([]keyStep, int, error) {
	key := "o"
	if d.Behavior == "deny" {
		key = "d"
	} else {
		switch strings.ToLower(strings.TrimSpace(d.OptionID)) {
		case "session":
			key = "s"
		case "always":
			if !allowAlways {
				return nil, http.StatusConflict, errors.New("the Hermes prompt does not offer permanent allow")
			}
			key = "a"
		case "once":
			key = "o"
		default:
			if d.Always {
				if allowAlways {
					key = "a"
				} else {
					key = "s"
				}
			}
		}
	}
	return []keyStep{{Keys: []string{key}}, {Keys: []string{"Enter"}}}, 0, nil
}

func aiderPrompt(screen string) (ok, hasAll, hasSkip bool) {
	tail := lastLines(screen, 8)
	if !reAiderPrompt.MatchString(tail) {
		return false, false, false
	}
	low := strings.ToLower(tail)
	return true, strings.Contains(low, "(a)ll"), strings.Contains(low, "(s)kip")
}

func geminiQwenPermOptions(screen string) []promptOption {
	tail := lastLines(screen, 18)
	low := strings.ToLower(tail)
	if !strings.Contains(low, "yes, allow once") {
		return nil
	}
	if !strings.Contains(low, "no (esc)") && !strings.Contains(low, "cancel (esc)") && !strings.Contains(low, "yes, allow always") {
		return nil
	}
	var out []promptOption
	for _, ln := range strings.Split(tail, "\n") {
		if m := rePromptOption.FindStringSubmatch(ln); m != nil {
			n, _ := strconv.Atoi(m[2])
			out = append(out, promptOption{N: n, Label: m[3], Cursor: m[1] != ""})
			continue
		}
		t := strings.TrimSpace(ln)
		cur := false
		for _, mark := range []string{"❯", "›", ">"} {
			if strings.HasPrefix(t, mark) {
				cur = true
				t = strings.TrimSpace(strings.TrimPrefix(t, mark))
				break
			}
		}
		tl := strings.ToLower(t)
		if strings.HasPrefix(tl, "yes, allow") || strings.HasPrefix(tl, "no (esc)") || strings.HasPrefix(tl, "cancel (esc)") {
			out = append(out, promptOption{N: len(out) + 1, Label: t, Cursor: cur})
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

func kiroPrompt(screen string) bool {
	return reKiroPrompt.MatchString(lastLines(screen, 8))
}

func goosePrompt(screen string) (string, []promptOption) {
	tail := lastLines(screen, 18)
	low := strings.ToLower(tail)
	if !strings.Contains(low, "goose would like to call") && !(strings.Contains(low, "allow once") && strings.Contains(low, "always allow") && strings.Contains(low, "deny")) {
		return "", nil
	}
	var opts []promptOption
	for _, ln := range strings.Split(tail, "\n") {
		if m := rePromptOption.FindStringSubmatch(ln); m != nil {
			n, _ := strconv.Atoi(m[2])
			opts = append(opts, promptOption{N: n, Label: m[3], Cursor: m[1] != ""})
			continue
		}
		t := strings.TrimSpace(ln)
		cur := false
		for _, mark := range []string{"❯", "›", ">"} {
			if strings.HasPrefix(t, mark) {
				cur = true
				t = strings.TrimSpace(strings.TrimPrefix(t, mark))
				break
			}
		}
		tl := strings.ToLower(t)
		if tl == "allow once" || tl == "always allow" || tl == "deny" {
			opts = append(opts, promptOption{N: len(opts) + 1, Label: t, Cursor: cur})
		}
	}
	if len(opts) >= 2 {
		return "menu", opts
	}
	if strings.Contains(low, "goose would like to call") && reGooseYN.MatchString(tail) {
		return "yn", nil
	}
	return "", nil
}

func crushPrompt(screen string) bool {
	low := strings.ToLower(lastLines(screen, 18))
	return strings.Contains(low, "permission required") && strings.Contains(low, "allow for this session") && strings.Contains(low, "deny")
}

func grokPrompt(screen string) bool {
	low := strings.ToLower(lastLines(screen, 12))
	hdr := strings.Contains(low, "approve tool") || strings.Contains(low, "grok wants to") || strings.Contains(low, "allow execution")
	return hdr && (strings.Contains(low, "allow once") || strings.Contains(low, "[y/n/a]") || strings.Contains(low, "(y/n/a)"))
}

func ampPrompt(screen string) bool {
	low := strings.ToLower(lastLines(screen, 12))
	hdr := strings.Contains(low, "allow tool") || strings.Contains(low, "approve tool") || strings.Contains(low, "amp wants to")
	return hdr && strings.Contains(low, "allow once") && (strings.Contains(low, "reject") || strings.Contains(low, "deny"))
}

func musePrompt(screen string) bool {
	low := strings.ToLower(lastLines(screen, 12))
	hdr := strings.Contains(low, "muse") || strings.Contains(low, "allow action")
	return hdr && (strings.Contains(low, "[y/n/a]") || (strings.Contains(low, "allow once") && strings.Contains(low, "deny")))
}

func arrowSteps(opts []promptOption, targetIdx int) []keyStep {
	cur := 0
	for i, o := range opts {
		if o.Cursor {
			cur = i
			break
		}
	}
	var steps []keyStep
	for i := cur; i < targetIdx; i++ {
		steps = append(steps, keyStep{Keys: []string{"Down"}})
	}
	for i := cur; i > targetIdx; i-- {
		steps = append(steps, keyStep{Keys: []string{"Up"}})
	}
	return append(steps, keyStep{Keys: []string{"Enter"}})
}

func cliAgentKeySteps(a *Approval, d approvalDecision, screen string) ([]keyStep, int, error) {
	switch strings.ToLower(a.Agent) {
	case "hermes":
		if opts := hermesBoxOptions(screen); len(opts) > 0 {
			return hermesBoxKeySteps(opts, d)
		}
		if ok, allowAlways := hermesFallbackPrompt(screen); ok {
			return hermesFallbackKeySteps(allowAlways, d)
		}
		return nil, http.StatusConflict, errNotOnScreen
	case "aider":
		ok, hasAll, hasSkip := aiderPrompt(screen)
		if !ok {
			return nil, http.StatusConflict, errNotOnScreen
		}
		key := "y"
		if d.Behavior == "deny" {
			key = "n"
			if strings.EqualFold(d.OptionID, "skip") && hasSkip {
				key = "s"
			}
		} else if (d.Always || strings.EqualFold(d.OptionID, "all")) && hasAll {
			key = "a"
		}
		return []keyStep{{Keys: []string{key}}, {Keys: []string{"Enter"}}}, 0, nil
	case "gemini", "qwen":
		opts := geminiQwenPermOptions(screen)
		if len(opts) == 0 {
			return nil, http.StatusConflict, errNotOnScreen
		}
		if d.Behavior == "deny" {
			return []keyStep{{Keys: []string{"Escape"}}}, 0, nil
		}
		want := "yes, allow once"
		if d.Always {
			want = "yes, allow always"
		}
		for i, o := range opts {
			if strings.Contains(strings.ToLower(o.Label), want) {
				return arrowSteps(opts, i), 0, nil
			}
		}
		return arrowSteps(opts, 0), 0, nil
	case "kiro", "kiro-cli":
		key := "y"
		if d.Behavior == "deny" {
			key = "n"
		} else if d.Always {
			key = "t"
		}
		return []keyStep{{Keys: []string{key}}, {Keys: []string{"Enter"}}}, 0, nil
	case "goose":
		kind, opts := goosePrompt(screen)
		if kind == "menu" {
			want := "allow once"
			if d.Behavior == "deny" {
				want = "deny"
			} else if d.Always {
				want = "always allow"
			}
			for i, o := range opts {
				if strings.Contains(strings.ToLower(o.Label), want) {
					return arrowSteps(opts, i), 0, nil
				}
			}
			return arrowSteps(opts, 0), 0, nil
		}
		key := "y"
		if d.Behavior == "deny" {
			key = "n"
		} else if d.Always && strings.Contains(strings.ToLower(screen), "/a]") {
			key = "a"
		}
		return []keyStep{{Keys: []string{key}}, {Keys: []string{"Enter"}}}, 0, nil
	case "crush":
		if d.Behavior == "deny" {
			return []keyStep{{Keys: []string{"d"}}}, 0, nil
		}
		if d.Always {
			return []keyStep{{Keys: []string{"s"}}}, 0, nil
		}
		return []keyStep{{Keys: []string{"a"}}}, 0, nil
	case "grok", "amp", "muse":
		key := "y"
		if d.Behavior == "deny" {
			key = "n"
		} else if d.Always {
			key = "a"
		}
		return []keyStep{{Keys: []string{key}}, {Keys: []string{"Enter"}}}, 0, nil
	}
	return nil, http.StatusBadRequest, fmt.Errorf("%s prompts cannot be answered from a card", a.Agent)
}
