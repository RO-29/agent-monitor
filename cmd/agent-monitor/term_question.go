package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// A terminal question is an AskUserQuestion or ExitPlanMode tool call that Claude Code shows in its pane.

type tqOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

type tqQuestion struct {
	ID          string     `json:"id,omitempty"`
	Question    string     `json:"question"`
	Header      string     `json:"header,omitempty"`
	MultiSelect bool       `json:"multiSelect,omitempty"`
	IsOther     *bool      `json:"isOther,omitempty"`
	IsSecret    bool       `json:"isSecret,omitempty"`
	Options     []tqOption `json:"options"`
}

type tqPlanOption struct {
	N        int    `json:"n"`
	Label    string `json:"label"`
	Feedback bool   `json:"feedback,omitempty"`
}

// TermQuestion is the GET /api/session/{id}/question answer.
type TermQuestion struct {
	Pending     bool           `json:"pending"`
	Tool        string         `json:"tool,omitempty"`
	ToolUseID   string         `json:"toolUseId,omitempty"`
	Questions   []tqQuestion   `json:"questions,omitempty"`
	Plan        string         `json:"plan,omitempty"`
	PlanOptions []tqPlanOption `json:"planOptions,omitempty"`
	AskedAt     int64          `json:"askedAt,omitempty"`
	// Held means an agent-monitor approval holds the call, so the terminal does not show it yet.
	Held       bool   `json:"held,omitempty"`
	Sendable   bool   `json:"sendable"`
	OnScreen   bool   `json:"onScreen"`
	ReviewTab  bool   `json:"reviewTab,omitempty"`
	ChatOption bool   `json:"chatOption,omitempty"`
	Why        string `json:"why,omitempty"`
	SentAt     int64  `json:"sentAt,omitempty"`
	// Step is the question the terminal shows now; the ones before it were answered in the terminal.
	Step         int `json:"step,omitempty"`
	planFilePath string
}

type tqAnswer struct {
	Option  *int   `json:"option,omitempty"`
	Options []int  `json:"options,omitempty"`
	Text    string `json:"text,omitempty"`
}

type tqAnswerBody struct {
	ToolUseID string     `json:"toolUseId"`
	Answers   []tqAnswer `json:"answers"`
	// Shorthand for a single question.
	QuestionIndex *int   `json:"questionIndex,omitempty"`
	OptionIndex   *int   `json:"optionIndex,omitempty"`
	Text          string `json:"text,omitempty"`
	// PlanOption is the number the terminal shows next to a plan choice.
	PlanOption          int  `json:"planOption,omitempty"`
	Submit              bool `json:"submit,omitempty"`
	Cancel              bool `json:"cancel,omitempty"`
	Chat                bool `json:"chat,omitempty"`
	ApproveWithFeedback bool `json:"approveWithFeedback,omitempty"`
}

// keyStep is one send to the pane: tmux key names, or literal text.
type keyStep struct {
	Keys []string `json:"keys,omitempty"`
	Text string   `json:"text,omitempty"`
	// Pause waits this many milliseconds before the step, for a CLI that redraws first.
	Pause                int `json:"pause,omitempty"`
	verifyCodexDismissed bool
}

type paneKeySender interface {
	Keys(pane string, keys []string) error
	Text(pane, text string) error
}

// targetKeySender sends to a session host ("host:<id>") or a tmux pane.
type targetKeySender struct{}

func (targetKeySender) Keys(target string, keys []string) error { return targetKeys(target, keys) }
func (targetKeySender) Text(target, text string) error          { return targetText(target, text, false) }

// Swapped by tests.
var (
	termAnswerSender paneKeySender = targetKeySender{}
	termCaptureFn                  = func(target string) (string, error) { return targetCapture(target, 0, true) }
	termStepDelay                  = 150 * time.Millisecond
)

// termSentAt is when an answer went in, while it still counts: a question still open 90 s later comes back.
func termSentAt(id string) int64 {
	termSent.Lock()
	defer termSent.Unlock()
	if !termSentLiveLocked(id) {
		return 0
	}
	return termSent.at[id]
}

func termSentLiveLocked(id string) bool {
	at := termSent.at[id]
	return at != 0 && time.Since(time.UnixMilli(at)) <= termSentConfirm
}

var termSent = struct {
	sync.Mutex
	at map[string]int64
}{at: map[string]int64{}}

const transcriptTailBytes = 4 << 20

var ptCache = struct {
	sync.Mutex
	m map[string]ptEntry
}{m: map[string]ptEntry{}}

type ptEntry struct {
	size  int64
	mtime time.Time
	q     *TermQuestion
}

// pendingTerminalTool caches by size and mtime: each poll used to reparse up to 4 MB of transcript.
func pendingTerminalTool(path string) (*TermQuestion, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	ptCache.Lock()
	e, ok := ptCache.m[path]
	ptCache.Unlock()
	if !ok || e.size != st.Size() || !e.mtime.Equal(st.ModTime()) {
		q, err := readPendingTerminalTool(path)
		if err != nil {
			return nil, err
		}
		e = ptEntry{size: st.Size(), mtime: st.ModTime(), q: q}
		ptCache.Lock()
		if len(ptCache.m) > 500 {
			clear(ptCache.m)
		}
		ptCache.m[path] = e
		ptCache.Unlock()
	}
	if e.q == nil {
		return nil, nil
	}
	c := *e.q // callers set fields on the result
	return &c, nil
}

// readPendingTerminalTool finds the newest AskUserQuestion or ExitPlanMode call with no result yet.
func readPendingTerminalTool(path string) (*TermQuestion, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > transcriptTailBytes {
		if _, err := f.Seek(st.Size()-transcriptTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	type rec struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Timestamp   string `json:"timestamp"`
		Message     struct {
			ID      string          `json:"id"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	type block struct {
		Type      string         `json:"type"`
		ID        string         `json:"id"`
		Name      string         `json:"name"`
		Input     map[string]any `json:"input"`
		ToolUseID string         `json:"tool_use_id"`
	}
	var cur *TermQuestion
	var curMsg string
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var rc rec
			if json.Unmarshal(line, &rc) == nil && !rc.IsSidechain && (rc.Type == "assistant" || rc.Type == "user") {
				var blocks []block
				_ = json.Unmarshal(rc.Message.Content, &blocks)
				if rc.Type == "assistant" && cur != nil && rc.Message.ID != "" && rc.Message.ID != curMsg {
					cur = nil // the turn moved on without a result
				}
				for _, b := range blocks {
					switch {
					case rc.Type == "assistant" && b.Type == "tool_use" && (b.Name == "AskUserQuestion" || b.Name == "ExitPlanMode"):
						cur, curMsg = toolQuestion(b.Name, b.ID, b.Input), rc.Message.ID
						if ts, err := time.Parse(time.RFC3339Nano, rc.Timestamp); err == nil {
							cur.AskedAt = ts.UnixMilli()
						}
					case rc.Type == "user" && b.Type == "tool_result" && cur != nil && b.ToolUseID == cur.ToolUseID:
						cur = nil
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return cur, nil
}

func toolQuestion(name, id string, input map[string]any) *TermQuestion {
	return toolQuestionIn(name, id, input, "")
}

func toolQuestionIn(name, id string, input map[string]any, cwd string) *TermQuestion {
	q := &TermQuestion{Pending: true, Tool: name, ToolUseID: id}
	if name == "ExitPlanMode" || name == "CreatePlan" {
		q.Tool = "ExitPlanMode"
		q.Plan = firstOf(str(input["plan"]), str(input["content"]))
		q.planFilePath = firstOf(str(input["planFilePath"]), str(input["plan_file_path"]))
		if q.Plan == "" && q.planFilePath != "" {
			q.Plan = readSafePlanFile(q.planFilePath, cwd)
		}
		return q
	}
	norm := normalizeQuestions(input["questions"])
	if len(norm) > 0 {
		raw, _ := json.Marshal(norm)
		_ = json.Unmarshal(raw, &q.Questions)
	} else {
		raw, _ := json.Marshal(input["questions"])
		_ = json.Unmarshal(raw, &q.Questions)
	}
	return q
}

var (
	rePlanOption           = regexp.MustCompile(`^\s*(?:[❯›>]\s*)?([1-9])\.\s+(.+?)\s*$`)
	reCursorQuestionHeader = regexp.MustCompile(`(?i)\bQuestion\s+(\d+)\s+of\s+(\d+)\b`)
	reProposedPlanTag      = regexp.MustCompile(`(?s)<proposed_plan>\s*(.*?)\s*</proposed_plan>`)
)

// planOptionsOnScreen reads numbered choices under Claude's "Would you like to proceed?" or Codex's "Implement this plan?".
func planOptionsOnScreen(screen string) []tqPlanOption {
	for _, hdr := range []string{"Would you like to proceed?", "Implement this plan?"} {
		i := strings.LastIndex(screen, hdr)
		if i < 0 {
			continue
		}
		var out []tqPlanOption
		for _, ln := range strings.Split(screen[i:], "\n")[1:] {
			m := rePlanOption.FindStringSubmatch(ln)
			if m == nil {
				continue
			}
			n, _ := strconv.Atoi(m[1])
			if n != len(out)+1 {
				break
			}
			low := strings.ToLower(m[2])
			fb := strings.Contains(low, "tell claude what to change") || strings.Contains(low, "tell codex what to change")
			out = append(out, tqPlanOption{N: n, Label: m[2], Feedback: fb})
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// cursorPlanOptionsOnScreen reads Cursor CLI create-plan-tool-ui.tsx choices ("Ready to build?").
func cursorPlanOptionsOnScreen(screen string) []tqPlanOption {
	low := strings.ToLower(screen)
	idx := strings.LastIndex(low, "ready to build?")
	if idx < 0 {
		idx = strings.LastIndex(low, "build locally")
	}
	if idx < 0 {
		return nil
	}
	var out []tqPlanOption
	for _, ln := range strings.Split(screen[idx:], "\n") {
		if m := rePlanOption.FindStringSubmatch(ln); m != nil {
			n, _ := strconv.Atoi(m[1])
			if n == len(out)+1 {
				out = append(out, tqPlanOption{N: n, Label: m[2]})
			}
			continue
		}
		if m := reKeyHint.FindStringSubmatch(strings.TrimSpace(strings.Trim(ln, "│┃║▶→❯ "))); m != nil {
			out = append(out, tqPlanOption{N: len(out) + 1, Label: m[1]})
		}
	}
	return out
}

// cursorScreenQuestion parses Cursor CLI ask-question-form.tsx or create-plan-tool-ui.tsx directly from the pane.
func cursorScreenQuestion(screen string) *TermQuestion {
	if opts := cursorPlanOptionsOnScreen(screen); len(opts) > 0 {
		low := strings.ToLower(screen)
		cut := strings.LastIndex(low, "ready to build?")
		if cut < 0 {
			cut = strings.LastIndex(low, "build locally")
		}
		planText := ""
		if cut > 0 {
			planText = strings.TrimSpace(lastLines(screen[:cut], 20))
		}
		return &TermQuestion{
			Pending:     true,
			Tool:        "ExitPlanMode",
			ToolUseID:   "cursor-plan:" + firstOf(promptKey(screen), "screen"),
			Plan:        planText,
			PlanOptions: opts,
			OnScreen:    true,
		}
	}
	low := strings.ToLower(screen)
	if !strings.Contains(low, "clarifying questions") && !reCursorQuestionHeader.MatchString(screen) {
		return nil
	}
	lines := strings.Split(lastLines(screen, 30), "\n")
	qText := ""
	multi := false
	var opts []tqOption
	for _, ln := range lines {
		t := strings.TrimSpace(strings.Trim(ln, "│┃║ "))
		if t == "" || isBoxEdge(t) {
			continue
		}
		if strings.Contains(t, "☐") || strings.Contains(t, "☑") || strings.Contains(t, "[ ]") || strings.Contains(t, "[x]") {
			multi = true
		}
		if m := rePlanOption.FindStringSubmatch(ln); m != nil {
			lbl := strings.TrimSpace(strings.TrimLeft(m[2], "☐☑ "))
			opts = append(opts, tqOption{Label: lbl})
			continue
		}
		if strings.HasSuffix(t, "?") && len(t) > 3 && qText == "" {
			qText = t
		}
	}
	if qText == "" && len(opts) == 0 {
		return nil
	}
	if qText == "" {
		qText = "Clarifying question"
	}
	return &TermQuestion{
		Pending:   true,
		Tool:      "AskUserQuestion",
		ToolUseID: "cursor-q:" + firstOf(promptKey(screen), "screen"),
		Questions: []tqQuestion{{Question: qText, MultiSelect: multi, Options: opts}},
		OnScreen:  true,
	}
}

// pendingCodexTerminalTool reads an unanswered request_user_input* or proposed plan from a Codex rollout.
func pendingCodexTerminalTool(path string) (*TermQuestion, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	key := "codex:" + path
	ptCache.Lock()
	e, ok := ptCache.m[key]
	ptCache.Unlock()
	if !ok || e.size != st.Size() || !e.mtime.Equal(st.ModTime()) {
		q, err := readPendingCodexTool(path)
		if err != nil {
			return nil, err
		}
		e = ptEntry{size: st.Size(), mtime: st.ModTime(), q: q}
		ptCache.Lock()
		if len(ptCache.m) > 500 {
			clear(ptCache.m)
		}
		ptCache.m[key] = e
		ptCache.Unlock()
	}
	if e.q == nil {
		return nil, nil
	}
	c := *e.q
	return &c, nil
}

func readPendingCodexTool(path string) (*TermQuestion, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > transcriptTailBytes {
		if _, err := f.Seek(st.Size()-transcriptTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	type rec struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			CallID    string          `json:"call_id"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
			Input     json.RawMessage `json:"input"`
			Plan      string          `json:"plan"`
			Text      string          `json:"text"`
			Message   string          `json:"message"`
			Content   json.RawMessage `json:"content"`
		} `json:"payload"`
	}
	var cur *TermQuestion
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var rc rec
			if json.Unmarshal(line, &rc) == nil {
				var askedAt int64
				if ts, terr := time.Parse(time.RFC3339Nano, rc.Timestamp); terr == nil {
					askedAt = ts.UnixMilli()
				}
				switch rc.Type {
				case "response_item":
					switch rc.Payload.Type {
					case "function_call", "custom_tool_call":
						if rc.Payload.Name == "request_user_input" || rc.Payload.Name == "request_user_input_async" {
							in := parseCodexArgsMap(rc.Payload.Arguments, rc.Payload.Input)
							cur = toolQuestionIn("AskUserQuestion", rc.Payload.CallID, in, "")
							cur.AskedAt = askedAt
						}
					case "function_call_output", "custom_tool_call_output":
						if cur != nil && rc.Payload.CallID == cur.ToolUseID {
							cur = nil
						}
					case "message":
						if rc.Payload.Role == "user" {
							cur = nil
						} else if rc.Payload.Role == "assistant" {
							txt := resultText(rc.Payload.Content)
							if m := reProposedPlanTag.FindStringSubmatch(txt); m != nil && strings.TrimSpace(m[1]) != "" {
								cur = &TermQuestion{Pending: true, Tool: "ExitPlanMode", ToolUseID: "codex-plan:" + strconv.FormatInt(askedAt, 10), Plan: strings.TrimSpace(m[1]), AskedAt: askedAt}
							}
						}
					}
				case "event_msg":
					switch rc.Payload.Type {
					case "proposed_plan", "plan_proposal":
						plan := firstOf(strings.TrimSpace(rc.Payload.Plan), strings.TrimSpace(rc.Payload.Text), strings.TrimSpace(rc.Payload.Message))
						if plan != "" {
							cur = &TermQuestion{Pending: true, Tool: "ExitPlanMode", ToolUseID: "codex-plan:" + strconv.FormatInt(askedAt, 10), Plan: plan, AskedAt: askedAt}
						}
					case "user_message", "task_started", "turn_started", "turn_aborted":
						cur = nil
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return cur, nil
}

func parseCodexArgsMap(args, input json.RawMessage) map[string]any {
	for _, raw := range []json.RawMessage{args, input} {
		if len(raw) == 0 {
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil && len(m) > 0 {
			return m
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			if json.Unmarshal([]byte(s), &m) == nil && len(m) > 0 {
				return m
			}
		}
	}
	return map[string]any{}
}

func compactText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
}

// questionStep is the index of the question the pane's form shows now, or -1; earlier ones were answered there.
func questionStep(screen string, q *TermQuestion) int {
	// The review tab lists every question, so a text match there would point digits at Submit / Cancel.
	low := strings.ToLower(screen)
	hasForm := strings.Contains(screen, "Enter to select") ||
		strings.Contains(low, "enter continue · esc") ||
		strings.Contains(low, "enter to submit") ||
		strings.Contains(low, "clarifying questions") ||
		reCursorQuestionHeader.MatchString(screen)
	if len(q.Questions) == 0 || questionReviewTab(screen) || !hasForm {
		return -1
	}
	shown := compactText(screen)
	for i, qq := range q.Questions {
		want := []rune(compactText(qq.Question))
		if len(want) > 60 {
			want = want[:60]
		}
		if len(want) > 0 && strings.Contains(shown, string(want)) {
			return i
		}
	}
	return -1
}

// questionReviewTab is true on the last tab of a Claude Code 2.1.327 form: "Review your answers", then Submit or Cancel.
func questionReviewTab(screen string) bool {
	return strings.Contains(screen, "Review your answers") && strings.Contains(screen, "Submit answers")
}

// questionOnScreen is true when the pane shows the question form at any of its questions.
func questionOnScreen(screen string, q *TermQuestion) bool { return questionStep(screen, q) >= 0 }

// questionKeyStepsFrom types the answers from the step the terminal shows: earlier questions were answered there.
func questionKeyStepsFrom(qs []tqQuestion, ans []tqAnswer, step int) ([]keyStep, error) {
	if step <= 0 || step >= len(qs) {
		return questionKeySteps(qs, ans)
	}
	if len(ans) == len(qs) {
		ans = ans[step:]
	}
	rest := qs[step:]
	steps, err := questionKeySteps(rest, ans)
	// One single-select question left of a longer form: the sub-call adds no review step, but the form has one.
	if err == nil && len(rest) == 1 && !rest[0].MultiSelect {
		steps = append(steps, keyStep{Keys: []string{"1"}})
	}
	return steps, err
}

// questionKeySteps maps answers to form keys: digits up to 8 options, Down+Enter above 8, multi-select Other, and review submit.
func questionKeySteps(qs []tqQuestion, ans []tqAnswer) ([]keyStep, error) {
	if len(qs) == 0 {
		return nil, errors.New("no questions")
	}
	if len(ans) != len(qs) {
		return nil, fmt.Errorf("need %d answers, got %d", len(qs), len(ans))
	}
	arrowPick := func(idx int, confirm string) []keyStep {
		s := make([]keyStep, 0, idx+1)
		for k := 0; k < idx; k++ {
			s = append(s, keyStep{Keys: []string{"Down"}})
		}
		return append(s, keyStep{Keys: []string{confirm}})
	}
	var steps []keyStep
	review := len(qs) > 1
	for i, q := range qs {
		a := ans[i]
		n := len(q.Options)
		if n == 0 {
			return nil, fmt.Errorf("question %d has 0 options; answer it in the terminal", i+1)
		}
		text := strings.Join(strings.Fields(a.Text), " ")
		if len([]rune(text)) > 2000 {
			return nil, fmt.Errorf("question %d: answer is too long", i+1)
		}
		if q.MultiSelect {
			review = true
			if len(a.Options) == 0 && text == "" {
				return nil, fmt.Errorf("question %d: pick at least one option", i+1)
			}
			seen := map[int]bool{}
			for _, o := range a.Options {
				if o < 0 || o >= n || seen[o] {
					return nil, fmt.Errorf("question %d: bad option %d", i+1, o)
				}
				seen[o] = true
			}
			if n <= 8 {
				for _, o := range a.Options {
					steps = append(steps, keyStep{Keys: []string{strconv.Itoa(o + 1)}})
				}
				if text != "" {
					steps = append(steps, keyStep{Keys: []string{strconv.Itoa(n + 1)}}, keyStep{Text: text}, keyStep{Keys: []string{"Enter"}})
				}
			} else {
				sorted := append([]int(nil), a.Options...)
				sort.Ints(sorted)
				cur := 0
				for _, o := range sorted {
					for cur < o {
						steps = append(steps, keyStep{Keys: []string{"Down"}})
						cur++
					}
					steps = append(steps, keyStep{Keys: []string{"Space"}})
				}
				if text != "" {
					for cur < n {
						steps = append(steps, keyStep{Keys: []string{"Down"}})
						cur++
					}
					steps = append(steps, keyStep{Keys: []string{"Enter"}}, keyStep{Text: text}, keyStep{Keys: []string{"Enter"}})
				}
			}
			steps = append(steps, keyStep{Keys: []string{"Tab"}})
			continue
		}
		switch {
		case text != "" && a.Option == nil:
			if n <= 8 {
				steps = append(steps, keyStep{Keys: []string{strconv.Itoa(n + 1)}}, keyStep{Text: text}, keyStep{Keys: []string{"Enter"}})
			} else {
				steps = append(steps, arrowPick(n, "Enter")...)
				steps = append(steps, keyStep{Text: text}, keyStep{Keys: []string{"Enter"}})
			}
		case a.Option != nil && text == "":
			if *a.Option < 0 || *a.Option >= n {
				return nil, fmt.Errorf("question %d: bad option %d", i+1, *a.Option)
			}
			if n <= 8 {
				steps = append(steps, keyStep{Keys: []string{strconv.Itoa(*a.Option + 1)}})
			} else {
				steps = append(steps, arrowPick(*a.Option, "Enter")...)
			}
		default:
			return nil, fmt.Errorf("question %d: give one option or a typed answer", i+1)
		}
	}
	if review {
		steps = append(steps, keyStep{Keys: []string{"1"}})
	}
	return steps, nil
}

// planKeySteps picks a plan choice by its number; the feedback choice also takes text and Enter.
func planKeySteps(opts []tqPlanOption, n int, text string) ([]keyStep, error) {
	return planKeyStepsWith(opts, n, text, false)
}

// planKeyStepsWith supports BTab (Shift+Tab) approve-with-feedback on Claude plan dialogs.
func planKeyStepsWith(opts []tqPlanOption, n int, text string, approveWithFeedback bool) ([]keyStep, error) {
	var o *tqPlanOption
	for i := range opts {
		if opts[i].N == n {
			o = &opts[i]
		}
	}
	if o == nil {
		return nil, fmt.Errorf("the terminal shows no choice %d", n)
	}
	text = strings.Join(strings.Fields(text), " ")
	steps := []keyStep{{Keys: []string{strconv.Itoa(n)}}}
	if o.Feedback {
		if text == "" {
			return nil, errors.New("type what Claude should change")
		}
		confirm := "Enter"
		if approveWithFeedback {
			confirm = "BTab"
		}
		steps = append(steps, keyStep{Text: text}, keyStep{Keys: []string{confirm}})
	} else if text != "" {
		return nil, errors.New("only the feedback choice takes text")
	}
	return steps, nil
}

// heldByApproval reports a pending question or plan approval of the session, and whether the terminal shows it too.
func heldByApproval(sessionID string) (held, shown bool) {
	if approvalStore == nil {
		return false, false
	}
	approvalStore.mu.Lock()
	defer approvalStore.mu.Unlock()
	for _, p := range approvalStore.pending {
		if p.a.SessionID == sessionID && (p.a.Kind == "question" || p.a.Kind == "plan") {
			return true, p.term != nil
		}
	}
	return false, false
}

// termQuestionFor builds the GET answer for Claude, Codex and Cursor CLI terminal questions/plans.
func termQuestionFor(id string) (*TermQuestion, string, int, error) {
	ref := resolveWatched(id)
	if !ref.Resolved {
		return nil, "", http.StatusNotFound, errors.New("session not found")
	}
	if ref.Tool == ToolOpencode && opencodeWatchedActive(ref.ID) {
		if qs := opencodeWatchedPendingQuestions(ref.ID); len(qs) > 0 {
			return opencodeQuestionToTermQuestion(qs[0]), "", 0, nil
		}
		return &TermQuestion{}, "", 0, nil
	}
	if ref.Tool == ToolCursor || ref.Tool == ToolCursorAgent {
		if strings.HasPrefix(ref.Path, cursorDeskPrefix) {
			return &TermQuestion{Why: "Cursor desktop prompts use the desktop bridge"}, "", 0, nil
		}
		pane := watchedPane(ref.ID)
		if !pane.Registered || !pane.Live || !pane.Sendable {
			return &TermQuestion{}, "", 0, nil
		}
		screen, err := termCaptureFn(pane.Target())
		if err != nil {
			return &TermQuestion{}, "", 0, nil
		}
		q := cursorScreenQuestion(screen)
		if q == nil {
			return &TermQuestion{}, "", 0, nil
		}
		held, shown := heldByApproval(ref.ID)
		q.Held, q.Sendable, q.SentAt = held, pane.Sendable, termSentAt(q.ToolUseID)
		if q.Held && shown {
			q.Why = "an approval card shows this request; answer it there or in the terminal"
		} else if q.Held {
			q.Why = "agent-monitor holds this request; answer its approval card"
		}
		return q, pane.Target(), 0, nil
	}
	if ref.Path == "" {
		return &TermQuestion{}, "", 0, nil
	}
	var (
		q   *TermQuestion
		err error
	)
	switch ref.Tool {
	case ToolClaude:
		q, err = pendingTerminalTool(ref.Path)
	case ToolCodex:
		q, err = pendingCodexTerminalTool(ref.Path)
	default:
		return &TermQuestion{Why: "terminal questions are supported for Claude Code, Codex and Cursor CLI"}, "", 0, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return &TermQuestion{}, "", 0, nil
	}
	if err != nil {
		return nil, "", http.StatusInternalServerError, err
	}
	if q == nil {
		return &TermQuestion{}, "", 0, nil
	}
	if q.Tool == "ExitPlanMode" && q.Plan == "" && q.planFilePath != "" {
		q.Plan = readSafePlanFile(q.planFilePath, ref.Cwd)
	}
	held, shown := heldByApproval(ref.ID)
	q.Held = held
	q.SentAt = termSentAt(q.ToolUseID)
	pane := watchedPane(ref.ID)
	q.Sendable = pane.Sendable
	switch {
	case q.Held && shown:
		q.Why = "an approval card shows this request; answer it there or in the terminal"
	case q.Held:
		q.Why = "agent-monitor holds this request; answer its approval card"
	case !pane.Registered:
		q.Why = "agent-monitor cannot reach this terminal; answer it there"
	case !pane.Live:
		q.Why = "the terminal of this session is closed"
	case !pane.Sendable:
		q.Why = "the agent no longer runs in its terminal"
	default:
		screen, err := termCaptureFn(pane.Target())
		if err != nil {
			q.Why = "agent-monitor could not read the terminal"
			break
		}
		q.ChatOption = strings.Contains(screen, "Chat about this")
		if q.Tool == "ExitPlanMode" {
			q.PlanOptions = planOptionsOnScreen(screen)
			q.OnScreen = len(q.PlanOptions) > 0
		} else if questionReviewTab(screen) {
			q.ReviewTab = true
			q.OnScreen = true
		} else {
			q.Step = questionStep(screen, q)
			q.OnScreen = q.Step >= 0
			q.Step = max(q.Step, 0)
		}
		if !q.OnScreen {
			q.Why = "the terminal does not show this question now"
		}
	}
	return q, pane.Target(), 0, nil
}

func serveTermQuestion(w http.ResponseWriter, id string) {
	q, _, code, err := termQuestionFor(id)
	if err != nil {
		writeJSONStatus(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, q)
}

func serveTermAnswer(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body tqAnswerBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if ref := resolveWatched(id); ref.Tool == ToolOpencode && opencodeWatchedActive(ref.ID) {
		qs := opencodeWatchedPendingQuestions(ref.ID)
		if len(qs) == 0 {
			writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "no question waits in OpenCode"})
			return
		}
		oq := qs[0]
		if body.ToolUseID != "" && body.ToolUseID != oq.ID {
			matched := false
			for _, cand := range qs {
				if cand.ID == body.ToolUseID {
					oq, matched = cand, true
					break
				}
			}
			if !matched {
				writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "OpenCode now shows a different question"})
				return
			}
		}
		if body.Cancel {
			if err := opencodeWatchedRejectQuestion(ref.ID, oq.ID); err != nil {
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "toolUseId": oq.ID, "via": "opencode-http"})
			return
		}
		ans := body.Answers
		if len(ans) == 0 && len(oq.Questions) == 1 && (body.QuestionIndex == nil || *body.QuestionIndex == 0) {
			ans = []tqAnswer{{Option: body.OptionIndex, Text: body.Text}}
		}
		reply := make([][]string, len(oq.Questions))
		for i, qi := range oq.Questions {
			if i >= len(ans) {
				reply[i] = []string{}
				continue
			}
			a := ans[i]
			var vals []string
			for _, idx := range a.Options {
				if idx >= 0 && idx < len(qi.Options) {
					vals = append(vals, qi.Options[idx].Label)
				}
			}
			if a.Option != nil && *a.Option >= 0 && *a.Option < len(qi.Options) {
				vals = append(vals, qi.Options[*a.Option].Label)
			}
			if txt := strings.TrimSpace(a.Text); txt != "" {
				vals = append(vals, txt)
			}
			reply[i] = vals
		}
		if err := opencodeWatchedReplyQuestion(ref.ID, oq.ID, reply); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "toolUseId": oq.ID, "via": "opencode-http"})
		return
	}
	q, paneID, code, err := termQuestionFor(id)
	if err != nil {
		writeJSONStatus(w, code, map[string]any{"error": err.Error()})
		return
	}
	if !q.Pending {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "no question waits in the terminal"})
		return
	}
	if body.ToolUseID != "" && body.ToolUseID != q.ToolUseID {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "the terminal now shows a different question"})
		return
	}
	if !q.OnScreen {
		// Not answerable from here (not "answered elsewhere"): clients keep the card and show why.
		writeJSONStatus(w, http.StatusUnprocessableEntity, map[string]any{"error": q.Why, "code": "not-answerable"})
		return
	}
	var steps []keyStep
	switch {
	case body.Cancel:
		steps = []keyStep{{Keys: []string{"Escape"}}}
	case q.ReviewTab:
		if body.Submit {
			steps = []keyStep{{Keys: []string{"1"}}}
		} else {
			err = errors.New("the form shows its review tab; pass submit or cancel")
		}
	case body.Chat && q.ChatOption && len(q.Questions) > q.Step:
		n := len(q.Questions[q.Step].Options)
		if n+2 <= 9 {
			steps = []keyStep{{Keys: []string{strconv.Itoa(n + 2)}}}
		} else {
			for k := 0; k < n+1; k++ {
				steps = append(steps, keyStep{Keys: []string{"Down"}})
			}
			steps = append(steps, keyStep{Keys: []string{"Enter"}})
		}
		if txt := strings.Join(strings.Fields(body.Text), " "); txt != "" {
			steps = append(steps, keyStep{Text: txt, Pause: 300}, keyStep{Keys: []string{"Enter"}})
		}
	case q.Tool == "ExitPlanMode":
		steps, err = planKeyStepsWith(q.PlanOptions, body.PlanOption, body.Text, body.ApproveWithFeedback)
	default:
		ans := body.Answers
		if len(ans) == 0 && len(q.Questions) == 1 && (body.QuestionIndex == nil || *body.QuestionIndex == 0) {
			ans = []tqAnswer{{Option: body.OptionIndex, Text: body.Text}}
		}
		steps, err = questionKeyStepsFrom(q.Questions, ans, q.Step)
	}
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	termSent.Lock()
	if termSentLiveLocked(q.ToolUseID) {
		termSent.Unlock()
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "an answer was already sent to the terminal"})
		return
	}
	now := time.Now().UnixMilli()
	for k, at := range termSent.at {
		if now-at > int64(time.Hour/time.Millisecond) {
			delete(termSent.at, k)
		}
	}
	termSent.at[q.ToolUseID] = now
	termSent.Unlock()
	for i, s := range steps {
		if i > 0 && termStepDelay > 0 {
			time.Sleep(termStepDelay)
		}
		if s.Pause > 0 && termStepDelay > 0 {
			time.Sleep(time.Duration(s.Pause) * time.Millisecond)
		}
		if s.Text != "" {
			err = termAnswerSender.Text(paneID, s.Text)
		} else {
			err = termAnswerSender.Keys(paneID, s.Keys)
		}
		if err != nil {
			// Nothing reached the pane yet, so the answer may be retried.
			if i == 0 {
				termSent.Lock()
				delete(termSent.at, q.ToolUseID)
				termSent.Unlock()
			}
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "sentSteps": i})
			return
		}
	}
	if paneRegistry != nil {
		paneRegistry.Touch(id)
	}
	writeJSON(w, map[string]any{"ok": true, "toolUseId": q.ToolUseID, "steps": steps, "sentAt": now})
}
