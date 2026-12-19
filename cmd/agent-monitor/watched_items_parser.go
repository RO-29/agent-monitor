package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ── parser ──

func (p *wParser) advance(f *os.File, to int64) error {
	end, err := forEachLine(f, p.off, to, p.line)
	p.off = end
	return err
}

func (p *wParser) line(off int64, b []byte) {
	starts := p.ix.starts
	for p.si < len(starts) && starts[p.si] < off {
		p.si++
	}
	start := p.si < len(starts) && starts[p.si] == off
	if start {
		p.si++
	}
	if len(b) == 0 {
		p.add(off, 0, &OItem{Kind: "other", Status: "failed", Command: "transcript", Text: fmt.Sprintf("A transcript line over %d KB was skipped.", watchedLineMax>>10)})
		return
	}
	if p.tool == ToolClaude {
		p.claudeLine(off, b, start)
	} else {
		p.codexLine(off, b, start)
	}
}

func (p *wParser) startTurn(off, ts int64, prompt string) {
	p.sealTurn(off, ts)
	runID := fmt.Sprintf("%s@%d", p.thread, off)
	t := &wTurn{off: off, model: p.model, lastTs: ts, runMod: off,
		run: &ORun{ID: runID, ThreadID: p.thread, Index: p.si, Prompt: prompt, Status: "running", StartedAt: ts}}
	p.turns = append(p.turns, t)
	p.cur = t
	t.user = p.add(off, 0, &OItem{Kind: "user", Status: "completed", Text: prompt, StartedAt: ts, EndedAt: ts})
}

// sealTurn ends the open turn and its open ! command, as a following turn at off does.
func (p *wParser) sealTurn(off, ts int64) {
	if c := p.cur; c != nil && c.run.Status == "running" {
		c.run.Status, c.run.EndedAt, c.runMod = "completed", c.lastTs, off
		p.closeOrphans(c, off, c.lastTs, "completed")
	}
	if wi := p.bang; wi != nil { // a ! command whose output never came
		p.bang = nil
		if wi.it.Status == "started" {
			p.complete(off, wi, "completed", max(ts, wi.it.StartedAt), "", nil)
		}
	}
}

// startCmdTurn opens a turn with a slash command: the command item comes first, then the prompt.
func (p *wParser) startCmdTurn(off, ts int64, c slashCmd, prompt string) {
	p.startTurn(off, ts, prompt)
	t := p.cur
	t.run.Prompt = firstOf(prompt, c.line())
	t.cmd = c.Prompt
	wi := p.add(off, 1, &OItem{Kind: "command", By: "user", Status: "completed", Text: c.Name, Command: c.line(), StartedAt: ts, EndedAt: ts})
	t.items = append([]*wItem{wi}, t.items[:len(t.items)-1]...)
	if !c.Prompt {
		p.slash = wi
	}
}

// startBangTurn opens a turn with a ! command, placed before the empty prompt like a leading slash command.
func (p *wParser) startBangTurn(off, ts int64, content json.RawMessage) {
	p.startTurn(off, ts, "")
	t := p.cur
	t.bang = true
	// No prompt bubble: it would be empty and share its id with the command item.
	t.items, t.user = t.items[:0], nil
	p.claudeBang(off, ts, content)
	if len(t.items) > 0 && t.items[0].it.Kind == "command" {
		t.run.Prompt = "!" + t.items[0].it.Command
	}
}

// claudeUserCmd handles slash command lines, their local output, a prompt command's
// expansion and background task notifications. It reports whether the line was used.
func (p *wParser) claudeUserCmd(off, ts int64, meta bool, content json.RawMessage) bool {
	text, isResult := claudeUserText(content)
	if isResult || p.cur == nil {
		return false
	}
	t := p.cur
	if c, ok := parseSlashCmd(text); ok && !meta {
		p.touch(off, ts)
		wi := p.add(off, 0, &OItem{Kind: "command", By: "user", Status: "completed", Text: c.Name, Command: c.line(), StartedAt: ts, EndedAt: ts})
		p.slash = nil
		if !c.Prompt {
			p.slash = wi
		}
		return true
	}
	if out, isErr, ok := localCmdOutput(text); ok {
		if wi := p.slash; wi != nil {
			wi.it.Output = clipString(strings.TrimSpace(strings.Join(nonEmpty(wi.it.Output, out), "\n")), orchOutputCap)
			if isErr {
				wi.it.Status = "failed"
			}
			wi.mod = off
		}
		return true
	}
	if p.claudeTaskNotification(off, ts, text) {
		return true
	}
	if t.cmd && !claudeLooksLikeMeta(text) {
		t.cmd = false
		if !strings.HasPrefix(strings.TrimSpace(text), skillBasePrefix) && t.user != nil {
			prompt := strings.TrimSpace(text)
			t.user.it.Text, t.user.mod = prompt, off
			t.run.Prompt, t.runMod = prompt, off
		}
		return true
	}
	return false
}

// add appends an item to the current turn; n separates items from one line.
func (p *wParser) add(off int64, n int, it *OItem) *wItem {
	t := p.cur
	if t == nil {
		return nil
	}
	if it.ID == "" {
		it.ID = fmt.Sprintf("%s@%d.%d", p.thread, off, n)
	}
	it.ThreadID, it.RunID = p.thread, t.run.ID
	wi := &wItem{it: it, mod: off, off: off}
	t.items = append(t.items, wi)
	return wi
}

func (p *wParser) touch(off, ts int64) {
	if t := p.cur; t != nil && ts > t.lastTs {
		t.lastTs = ts
	}
}

func (p *wParser) endRun(off, ts int64, status string) {
	t := p.cur
	if t == nil {
		return
	}
	t.run.Status, t.run.EndedAt, t.runMod = status, max(ts, t.run.StartedAt), off
	p.closeOrphans(t, off, ts, status)
}

// closeOrphans ends tool calls of an ended turn that never got a result, so no row keeps running.
func (p *wParser) closeOrphans(t *wTurn, off, ts int64, status string) {
	for id, wi := range p.pending {
		if wi.it.RunID != t.run.ID || wi.it.Status != "started" {
			continue
		}
		st := "completed"
		if status == "interrupted" || status == "failed" {
			st = "failed"
		}
		p.complete(off, wi, st, max(ts, wi.it.StartedAt), "", nil)
		delete(p.pending, id)
	}
}

func (p *wParser) reopen(off int64) {
	if t := p.cur; t != nil && t.run.Status == "completed" {
		t.run.Status, t.run.EndedAt, t.runMod = "running", 0, off
	}
}

func (p *wParser) setUsage(off int64) {
	t := p.cur
	u := &OUsage{InTokens: t.tok.Input + t.tok.CacheRead + t.tok.CacheCreate, OutTokens: t.tok.Output,
		CostUSD: estimateCost(firstOf(t.model, p.model), t.tok)}
	t.run.Usage, t.runMod = u, off
}

func (p *wParser) complete(off int64, wi *wItem, status string, endTs int64, output string, exit *int) {
	it := wi.it
	if status != "" {
		it.Status = status
	}
	if endTs > 0 {
		it.EndedAt = endTs
	}
	if output != "" {
		it.Output = clipString(output, orchOutputCap)
	}
	if exit != nil {
		it.ExitCode = exit
	}
	wi.mod = off
}

// replEvents completes the Code Mode scripts whose repl-eval events this text delivers.
func (p *wParser) replEvents(off int64, text string) {
	for _, ev := range parseReplEvents(text) {
		wi := p.repl.byEval[ev.eval]
		if wi == nil {
			continue
		}
		status := "completed"
		if ev.status != "settled" {
			status = "failed"
		}
		p.complete(off, wi, status, ev.at, ev.result, nil)
		p.repl.cur = wi
	}
}

// ── claude ──

// claudeErrorItem turns an error record into a thread item; non-blocking hook errors become muted notices.
func claudeErrorItem(j *wClaudeLine, ts int64) *OItem {
	if j.Attachment != nil && j.Attachment.Type == "hook_non_blocking_error" {
		text := firstOf(j.Attachment.HookName, "Hook") + " notice: " + firstOf(strings.TrimSpace(j.Attachment.Stderr), strings.TrimSpace(j.Attachment.Content), "non-blocking error")
		return &OItem{Kind: "other", Status: "completed", Command: "hook", Text: clipString(text, 2000), StartedAt: ts, EndedAt: ts}
	}
	text := ""
	switch {
	case j.Attachment != nil && strings.HasPrefix(j.Attachment.Type, "hook_") && strings.Contains(j.Attachment.Type, "error"):
		text = firstOf(j.Attachment.HookName, "A hook") + " hook failed: " + firstOf(strings.TrimSpace(j.Attachment.Stderr), strings.TrimSpace(j.Attachment.Content), "no output")
	case j.Type == "system" && j.Subtype == "stop_hook_summary" && len(j.HookErrors) > 0:
		text = "Stop hook failed: " + strings.Join(j.HookErrors, "\n")
	case j.Type == "assistant" && j.IsAPIError && j.Message != nil:
		t, _ := claudeUserText(j.Message.Content)
		text = firstOf(strings.TrimSpace(t), "API error")
	case j.Type == "system" && j.Level == "error" && j.Subtype != "api_error":
		text = firstOf(strings.TrimSpace(j.Content), "error")
	default:
		return nil
	}
	return &OItem{Kind: "error", Status: "failed", Text: clipString(text, 2000), StartedAt: ts, EndedAt: ts}
}

type wClaudeLine struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	Timestamp        string          `json:"timestamp"`
	Cwd              string          `json:"cwd"`
	Content          string          `json:"content"`
	IsMeta           bool            `json:"isMeta"`
	WakeupSource     string          `json:"wakeupSource"`
	IsSidechain      bool            `json:"isSidechain"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	Level            string          `json:"level"`
	IsAPIError       bool            `json:"isApiErrorMessage"`
	IsVirtual        bool            `json:"isVirtual"`
	HookErrors       []string        `json:"hookErrors"`
	ToolUseID        string          `json:"toolUseId"`
	Name             string          `json:"name"`
	Input            map[string]any  `json:"input"`
	ToolUseResult    json.RawMessage `json:"toolUseResult"`
	Attachment       *struct {
		Type        string          `json:"type"`
		Envelopes   []string        `json:"envelopes"`
		HookName    string          `json:"hookName"`
		Stderr      string          `json:"stderr"`
		Content     string          `json:"content"`
		Prompt      json.RawMessage `json:"prompt"`
		CommandMode string          `json:"commandMode"`
		Origin      *wOrigin        `json:"origin"`
	} `json:"attachment"`
	Message *struct {
		ID         string          `json:"id"`
		Role       string          `json:"role"`
		Model      string          `json:"model"`
		StopReason string          `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
		Usage      *struct {
			Input       int64 `json:"input_tokens"`
			Output      int64 `json:"output_tokens"`
			CacheRead   int64 `json:"cache_read_input_tokens"`
			CacheCreate int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

type wClaudePart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

func (p *wParser) claudeLine(off int64, b []byte, start bool) {
	var j wClaudeLine
	if json.Unmarshal(b, &j) != nil {
		return
	}
	ts := parseTimestamp(j.Timestamp)
	if j.Cwd != "" {
		p.cwd = j.Cwd
	}
	if j.IsSidechain {
		return
	}
	if it := claudeErrorItem(&j, ts); it != nil {
		if prev := p.errs[it.Text]; prev != nil {
			prev.it.Repeat = max(prev.it.Repeat, 1) + 1
			prev.it.EndedAt, prev.mod = ts, off
			return
		}
		if wi := p.add(off, 0, it); wi != nil {
			if p.errs == nil {
				p.errs = map[string]*wItem{}
			}
			p.errs[it.Text] = wi
		}
		return
	}
	if start && j.Message != nil {
		if j.IsMeta {
			if j.WakeupSource != "" {
				text, _ := claudeUserText(j.Message.Content)
				p.startTurn(off, ts, wakeupLabel(j.WakeupSource, text))
				p.cur.user.it.By = "schedule"
				return
			}
			if text, from, pts, ok := claudePeerLine(b); ok {
				p.startTurn(off, firstNonZero(pts, ts), text)
				if from != "" && from != "unknown" && p.cur != nil && p.cur.user != nil {
					p.cur.user.it.By = "peer"
				}
				return
			}
			return
		}
		text, _ := claudeUserText(j.Message.Content)
		if strings.HasPrefix(strings.TrimSpace(text), "<bash-input>") {
			p.startBangTurn(off, ts, j.Message.Content)
			return
		}
		if c, ok := parseSlashCmd(text); ok {
			prompt := ""
			if c.Prompt {
				prompt = claudePromptText(text)
			}
			p.startCmdTurn(off, ts, c, prompt)
			return
		}
		p.startTurn(off, ts, claudePromptText(text))
		return
	}
	if j.Type == "attachment" && j.Attachment != nil && j.Attachment.Type == "poll_events" {
		p.replEvents(off, strings.Join(j.Attachment.Envelopes, "\n"))
		return
	}
	if j.Type == "attachment" && j.Attachment != nil && j.Attachment.Type == "queued_command" {
		p.claudeQueued(off, ts, j.Attachment.Prompt, j.Attachment.CommandMode, j.Attachment.Origin)
		return
	}
	switch j.Type {
	case "call-started":
		p.claudeCallStarted(off, ts, j.ToolUseID, j.Name, j.Input)
		return
	case "system":
		switch j.Subtype {
		case "turn_duration":
			if t := p.cur; t != nil && t.run.Status == "running" {
				p.endRun(off, ts, "completed")
			}
		case "compact_boundary":
			p.add(off, 0, &OItem{Kind: "other", Status: "completed", Text: "Context compacted", StartedAt: ts, EndedAt: ts})
		case "api_error":
			p.add(off, 0, &OItem{Kind: "error", Status: "failed", Text: firstOf(j.Content, "API error"), StartedAt: ts, EndedAt: ts})
		}
		return
	case "user", "assistant":
	default:
		return
	}
	// A scheduled task or wakeup prompts Claude by itself: it opens its own turn, so its reply never hides the one before.
	if j.Type == "user" && j.IsMeta && j.WakeupSource != "" && j.Message != nil {
		text, _ := claudeUserText(j.Message.Content)
		p.startTurn(off, ts, wakeupLabel(j.WakeupSource, text))
		p.cur.user.it.By = "schedule"
		return
	}
	if j.Type == "user" && j.IsMeta && j.Message != nil {
		if text, from, pts, ok := claudePeerLine(b); ok {
			p.startTurn(off, firstNonZero(pts, ts), text)
			if from != "" && from != "unknown" && p.cur != nil && p.cur.user != nil {
				p.cur.user.it.By = "peer"
			}
			return
		}
	}
	if j.Type == "user" && j.Message != nil && !j.IsCompactSummary && (p.cur != nil && p.cur.cmd || bytes.Contains(b, bLocalCmd) || bytes.Contains(b, bTaskNote)) &&
		p.claudeUserCmd(off, ts, j.IsMeta, j.Message.Content) {
		return
	}
	if j.Type == "user" && !j.IsMeta && j.Message != nil && (bytes.Contains(b, []byte("bash-input")) || bytes.Contains(b, []byte("bash-stdout")) || bytes.Contains(b, []byte("bash-stderr"))) && p.claudeBang(off, ts, j.Message.Content) {
		return
	}
	if j.Message == nil || j.IsMeta || j.IsCompactSummary || p.cur == nil {
		return
	}
	m := j.Message
	if m.Model != "" && m.Model != "<synthetic>" {
		p.model, p.cur.model = m.Model, m.Model
	}
	var parts []wClaudePart
	if len(m.Content) > 0 && m.Content[0] == '"' {
		var s string
		_ = json.Unmarshal(m.Content, &s)
		parts = []wClaudePart{{Type: "text", Text: s}}
	} else {
		_ = json.Unmarshal(m.Content, &parts)
	}
	if j.Type == "assistant" && p.cur.queuedTs > 0 && ts <= p.cur.queuedTs {
		ts = p.cur.queuedTs + 1
	}
	p.touch(off, ts)
	if j.Type == "user" {
		for _, part := range parts {
			switch part.Type {
			case "tool_result":
				wi := p.pending[part.ToolUseID]
				if wi == nil {
					continue
				}
				delete(p.pending, part.ToolUseID)
				res := claudeResultText(part.Content)
				if strings.Contains(res, `kind="repl-eval"`) {
					defer p.replEvents(off, res)
				}
				if wi.it.Command == "REPL" && p.repl.dispatched(wi, j.ToolUseResult) {
					continue // the script runs on; its repl-eval event completes the item
				}
				status := "completed"
				if part.IsError {
					status = "failed"
				}
				var exit *int
				if wi.it.Kind == "command" {
					if mm := reExitCode.FindStringSubmatch(res[:min(len(res), 200)]); mm != nil {
						code, _ := strconv.Atoi(mm[1])
						exit = &code
					} else if !part.IsError {
						code := 0
						exit = &code
					}
					if exit != nil && *exit != 0 {
						status = "failed"
					}
				}
				p.complete(off, wi, status, ts, res, exit)
			case "text":
				if strings.HasPrefix(strings.TrimSpace(part.Text), "[Request interrupted") {
					p.endRun(off, ts, "interrupted")
				}
			}
		}
		return
	}
	p.reopen(off)
	p.cur.cmd = false
	for i, part := range parts {
		switch part.Type {
		case "text":
			if strings.TrimSpace(part.Text) != "" {
				p.add(off, i, &OItem{Kind: "agent", Status: "completed", Text: part.Text, StartedAt: ts, EndedAt: ts})
			}
		case "thinking":
			if strings.TrimSpace(part.Thinking) != "" {
				p.add(off, i, &OItem{Kind: "reasoning", Status: "completed", Text: part.Thinking, StartedAt: ts, EndedAt: ts})
			}
		case "tool_use":
			if part.ID == "" || part.Name == "" {
				continue
			}
			if wi := p.pending[part.ID]; wi != nil {
				p.mergeToolUse(off, wi, part.Name, part.Input, j.IsVirtual && strings.HasPrefix(part.ID, "repl_"))
				continue
			}
			if p.toolSeen(part.ID) {
				if wi := p.findToolItem(part.ID); wi != nil {
					p.mergeToolUse(off, wi, part.Name, part.Input, j.IsVirtual && strings.HasPrefix(part.ID, "repl_"))
				}
				continue
			}
			if part.Input == nil {
				part.Input = map[string]any{}
			}
			it := claudeToolItem(part.Name, part.Input, p.cwd)
			it.ID, it.Status, it.StartedAt = p.thread+"/"+part.ID, "started", ts
			if j.IsVirtual && strings.HasPrefix(part.ID, "repl_") && p.repl.cur != nil {
				it.ParentID = p.repl.cur.it.ID
			}
			if wi := p.add(off, i, it); wi != nil {
				if p.pending == nil {
					p.pending = map[string]*wItem{}
				}
				p.pending[part.ID] = wi
				p.markToolSeen(part.ID)
			}
		}
	}
	if u := m.Usage; u != nil {
		t := p.cur
		cur := TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheCreate: u.CacheCreate}
		if m.ID != "" {
			if t.msgTok == nil {
				t.msgTok = map[string]TokenUsage{}
			}
			prev := t.msgTok[m.ID]
			t.msgTok[m.ID] = cur
			cur = TokenUsage{Input: u.Input - prev.Input, Output: u.Output - prev.Output, CacheRead: u.CacheRead - prev.CacheRead, CacheCreate: u.CacheCreate - prev.CacheCreate}
		}
		t.tok.Input += cur.Input
		t.tok.Output += cur.Output
		t.tok.CacheRead += cur.CacheRead
		t.tok.CacheCreate += cur.CacheCreate
		p.setUsage(off)
	}
	if m.StopReason == "end_turn" {
		p.endRun(off, ts, "completed")
	}
}

// claudeCallStarted records a tool call as soon as Claude starts running it, before assistant tool_use flushes.
func (p *wParser) claudeCallStarted(off, ts int64, id, name string, in map[string]any) {
	if p.cur == nil || id == "" || name == "" || p.pending[id] != nil || p.toolSeen(id) {
		return
	}
	p.reopen(off)
	p.cur.cmd = false
	if p.cur.queuedTs > 0 && ts <= p.cur.queuedTs {
		ts = p.cur.queuedTs + 1
	}
	p.touch(off, ts)
	if in == nil {
		in = map[string]any{}
	}
	it := claudeToolItem(name, in, p.cwd)
	it.ID, it.Status, it.StartedAt = p.thread+"/"+id, "started", ts
	if wi := p.add(off, 0, it); wi != nil {
		if p.pending == nil {
			p.pending = map[string]*wItem{}
		}
		p.pending[id] = wi
		p.markToolSeen(id)
	}
}

func (p *wParser) findToolItem(toolUseID string) *wItem {
	if p.cur == nil || toolUseID == "" {
		return nil
	}
	want := p.thread + "/" + toolUseID
	for i := len(p.cur.items) - 1; i >= 0; i-- {
		if p.cur.items[i].it.ID == want {
			return p.cur.items[i]
		}
	}
	return nil
}

// mergeToolUse backfills richer fields from assistant tool_use onto an item created by an earlier call-started.
func (p *wParser) mergeToolUse(off int64, wi *wItem, name string, in map[string]any, virtualRepl bool) {
	changed := false
	if virtualRepl && p.repl.cur != nil && wi.it.ParentID == "" {
		wi.it.ParentID = p.repl.cur.it.ID
		changed = true
	}
	if len(in) > 0 {
		full := claudeToolItem(name, in, p.cwd)
		if wi.it.Kind != full.Kind {
			wi.it.Kind = full.Kind
			changed = true
		}
		if full.Command != "" && wi.it.Command != full.Command {
			wi.it.Command = full.Command
			changed = true
		}
		if full.Text != "" && wi.it.Text != full.Text {
			wi.it.Text = full.Text
			changed = true
		}
		if full.Cwd != "" && wi.it.Cwd == "" {
			wi.it.Cwd = full.Cwd
			changed = true
		}
		if len(full.Files) > 0 && len(wi.it.Files) == 0 {
			wi.it.Files = full.Files
			changed = true
		}
	}
	if changed {
		wi.mod = off
	}
}

func (p *wParser) toolSeen(id string) bool {
	return p.cur != nil && p.cur.seenTools != nil && p.cur.seenTools[id]
}

func (p *wParser) markToolSeen(id string) {
	if p.cur == nil || id == "" {
		return
	}
	if p.cur.seenTools == nil {
		p.cur.seenTools = map[string]bool{}
	}
	p.cur.seenTools[id] = true
}

// claudeQueued shows a message typed while Claude worked: Claude Code logs it only as a queued_command attachment.
func (p *wParser) claudeQueued(off, ts int64, raw json.RawMessage, mode string, origin *wOrigin) {
	if (mode != "" && mode != "prompt") || (origin != nil && origin.Kind != "human" && origin.Kind != "peer") {
		return
	}
	text, isResult := claudeUserText(raw)
	if isResult {
		return
	}
	by := ""
	if origin != nil && origin.Kind == "peer" {
		text = unwrapClaudePeerText(text, origin)
		from := firstOf(strings.TrimSpace(origin.Name), strings.TrimSpace(origin.From))
		if from != "" && from != "unknown" {
			by = "peer"
		}
	} else {
		text = strings.TrimSpace(text)
	}
	if text == "" || (origin == nil && strings.HasPrefix(text, "<")) {
		return
	}
	if p.cur == nil {
		p.startTurn(off, ts, text)
		if by != "" && p.cur != nil && p.cur.user != nil {
			p.cur.user.it.By = by
		}
		return
	}
	// Keep delivery order when Claude stamps a queued prompt with its earlier keystroke time.
	if p.cur.lastTs > 0 && ts < p.cur.lastTs {
		ts = p.cur.lastTs + 1
	}
	if ts > p.cur.queuedTs {
		p.cur.queuedTs = ts
	}
	p.touch(off, ts)
	p.add(off, 0, &OItem{Kind: "user", By: by, Status: "completed", Text: text, StartedAt: ts, EndedAt: ts})
}

// ── output ──

// budgetFrom returns the offset from which at most watchedPageItems items start in [from,to); the cut may fall inside a turn. to<0 means no upper bound.
func (p *wParser) budgetFrom(from, to int64) int64 {
	var offs []int64
	for _, t := range p.turns {
		for _, wi := range t.items {
			if wi.off >= from && (to < 0 || wi.off < to) {
				offs = append(offs, wi.off)
			}
		}
	}
	if len(offs) <= watchedPageItems {
		return from
	}
	sort.Slice(offs, func(i, j int) bool { return offs[i] < offs[j] })
	i := len(offs) - watchedPageItems
	c := offs[i]
	if offs[i-1] != c {
		return c
	}
	for i < len(offs) && offs[i] == c { // the items of one line stay together
		i++
	}
	if i == len(offs) {
		return c // one line holds more than the budget
	}
	return offs[i]
}

// finishPending parses on, up to end, until every item of [from,before) is complete, so a cut does not leave one running.
func (p *wParser) finishPending(f *os.File, from, before, end int64) error {
	step := int64(4 << 20)
	for p.off < end && p.startedIn(from, before) {
		to, prev := min(end, p.off+step), p.off
		if err := p.advance(f, to); err != nil {
			return err
		}
		if p.off == prev {
			if to == end {
				break
			}
			step *= 2
		}
	}
	if p.off >= end && end < p.ix.off {
		p.sealTurn(end, 0)
	}
	return nil
}

// startedIn reports a tool item created in [from,to) that has no result yet; background commands finish through refreshBg.
func (p *wParser) startedIn(from, to int64) bool {
	for _, t := range p.turns {
		for _, wi := range t.items {
			if wi.off >= from && wi.off < to && wi.it.Status == "started" && wi.bg == nil {
				return true
			}
		}
	}
	return false
}

// collect appends items and runs: changed at or after `since` (since>=0), or
// those created in [from,to) (from>=0; to<0 is no upper bound), or all (both <0).
func (p *wParser) collect(out *WatchedItems, since, from, to int64) {
	ranged := from >= 0
	for _, t := range p.turns {
		in := !ranged || t.off >= from && (to < 0 || t.off < to)
		for _, wi := range t.items {
			if ranged && (wi.off < from || to >= 0 && wi.off >= to) {
				continue
			}
			in = true
			if since < 0 || wi.mod >= since {
				it := *wi.it
				out.Items = append(out.Items, &it)
			}
		}
		if in && (since < 0 || t.runMod >= since) {
			r := *t.run
			if r.Usage != nil {
				u := *r.Usage
				r.Usage = &u
			}
			out.Runs = append(out.Runs, &r)
		}
	}
}

// trim drops the oldest materialised turns of a long-lived tail.
func (p *wParser) trim() {
	if len(p.turns) <= watchedTailMax {
		return
	}
	drop := len(p.turns) - watchedPageTurns*2
	gone := map[*wItem]bool{}
	for _, t := range p.turns[:drop] {
		for _, wi := range t.items {
			gone[wi] = true
		}
	}
	for k, wi := range p.pending {
		if gone[wi] {
			delete(p.pending, k)
		}
	}
	for k, wi := range p.bgByID {
		if gone[wi] {
			delete(p.bgByID, k)
		}
	}
	bgs := p.bgs[:0]
	for _, wi := range p.bgs {
		if !gone[wi] {
			bgs = append(bgs, wi)
		}
	}
	p.bgs = bgs
	p.turns = append([]*wTurn(nil), p.turns[drop:]...)
	p.from = p.turns[0].off
}

// claudeBang turns <bash-input>/<bash-stdout>/<bash-stderr> user lines into a command item by the user.
func (p *wParser) claudeBang(off, ts int64, content json.RawMessage) bool {
	var text string
	if len(content) > 0 && content[0] == '"' {
		_ = json.Unmarshal(content, &text)
	} else {
		var parts []wClaudePart
		_ = json.Unmarshal(content, &parts)
		for _, pt := range parts {
			if pt.Type == "text" {
				text += pt.Text
			}
		}
	}
	cmd, in, out, hasOut := bangParts(text)
	if !in && !hasOut {
		return false
	}
	if in {
		if p.cur == nil {
			return true
		}
		p.touch(off, ts)
		p.bang = p.add(off, 0, &OItem{Kind: "command", By: "user", Status: "started", Text: "Shell command", Command: cmd, StartedAt: ts})
	}
	if wi := p.bang; wi != nil && hasOut {
		wi.mod = off
		p.bang = nil
		if m := reBgMoved.FindStringSubmatch(out); m != nil {
			wi.it.Bg, wi.bg = true, &wBg{id: m[1], path: m[2]}
			p.bgs = append(p.bgs, wi)
			p.bgByID[m[1]] = wi
		} else {
			p.complete(off, wi, "completed", ts, out, nil)
		}
	}
	if t := p.cur; hasOut && t != nil && t.bang && t.run.Status == "running" {
		p.endRun(off, ts, "completed") // reopened if the agent answers
	}
	return true
}

// wakeupLabel is the one line a turn the agent started by itself shows: its kind and the prompt's first line.
func wakeupLabel(source, prompt string) string {
	kind := "Scheduled task"
	if !strings.Contains(source, "schedule") {
		kind = "Wakeup"
	}
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	if r := []rune(line); len(r) > 120 {
		line = string(r[:120]) + "…"
	}
	if line == "" {
		return kind
	}
	return kind + ": " + line
}
