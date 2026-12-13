package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ── notifications ──

type codexItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Text             string          `json:"text"`
	Command          string          `json:"command"`
	Cwd              string          `json:"cwd"`
	ExitCode         *int            `json:"exitCode"`
	AggregatedOutput *string         `json:"aggregatedOutput"`
	Status           string          `json:"status"`
	Summary          []string        `json:"summary"`
	Content          json.RawMessage `json:"content"`
	Changes          []struct {
		Path string `json:"path"`
		Kind struct {
			Type string `json:"type"`
		} `json:"kind"`
		Diff string `json:"diff"`
	} `json:"changes"`
	Server string          `json:"server"`
	Tool   string          `json:"tool"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
	Query  string          `json:"query"`
	Path   string          `json:"path"`
}

func diffCounts(kind, diff string) (add, del int) {
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "+"):
			add++
		case strings.HasPrefix(l, "-"):
			del++
		}
	}
	if kind == "add" && add == 0 && del == 0 && diff != "" {
		add = strings.Count(strings.TrimRight(diff, "\n"), "\n") + 1
	}
	return add, del
}

func codexStatus(s, def string) string {
	switch s {
	case "inProgress":
		return "started"
	case "completed", "failed", "declined":
		return s
	}
	return def
}

func clipJSON(raw json.RawMessage) string {
	s := string(raw)
	if s == "null" {
		return ""
	}
	if len(s) > orchOutputCap {
		s = s[:orchOutputCap]
	}
	return s
}

// mapCodexItem converts a codex ThreadItem; ok is false for items we do not show (user messages).
func mapCodexItem(ci *codexItem, threadID, runID, defStatus string) (*OItem, bool) {
	it := &OItem{ID: runID + "." + ci.ID, ThreadID: threadID, RunID: runID, Status: codexStatus(ci.Status, defStatus)}
	switch ci.Type {
	case "userMessage":
		return nil, false
	case "agentMessage":
		it.Kind, it.Text = "agent", ci.Text
	case "reasoning":
		it.Kind = "reasoning"
		var content []string
		_ = json.Unmarshal(ci.Content, &content)
		if len(ci.Summary) > 0 {
			it.Text = strings.Join(ci.Summary, "\n\n")
		} else {
			it.Text = strings.Join(content, "\n\n")
		}
	case "commandExecution":
		it.Kind, it.Command, it.Cwd, it.ExitCode = "command", ci.Command, ci.Cwd, ci.ExitCode
		if ci.AggregatedOutput != nil {
			it.Output = *ci.AggregatedOutput
		}
	case "fileChange":
		it.Kind = "fileChange"
		var paths []string
		for _, ch := range ci.Changes {
			a, dl := diffCounts(ch.Kind.Type, ch.Diff)
			it.Files = append(it.Files, OFile{Path: ch.Path, Kind: ch.Kind.Type, Add: a, Del: dl})
			paths = append(paths, ch.Path)
		}
		it.Text = strings.Join(paths, "\n")
	case "mcpToolCall":
		it.Kind, it.Text = "mcp", ci.Server+"."+ci.Tool
		it.Output = firstOf(clipJSON(ci.Error), clipJSON(ci.Result))
	case "webSearch":
		it.Kind, it.Text = "web", ci.Query
	case "plan":
		it.Kind, it.Text = "plan", ci.Text
	case "contextCompaction":
		it.Kind, it.Text = "other", "Context compacted"
	case "dynamicToolCall", "collabAgentToolCall":
		it.Kind, it.Text = "other", ci.Type+": "+ci.Tool
	case "imageView":
		it.Kind, it.Text = "other", "Viewed image "+ci.Path
	default:
		it.Kind, it.Text = "other", ci.Type
	}
	return it, true
}

func (d *codexDriver) onNotify(c *codexConn, method string, params json.RawMessage) {
	var p struct {
		ThreadID string          `json:"threadId"`
		TurnID   string          `json:"turnId"`
		ItemID   string          `json:"itemId"`
		Delta    string          `json:"delta"`
		Item     json.RawMessage `json:"item"`
		Turn     json.RawMessage `json:"turn"`
		Status   json.RawMessage `json:"status"`
		Error    *struct {
			Message string `json:"message"`
		} `json:"error"`
		WillRetry  bool            `json:"willRetry"`
		TokenUsage json.RawMessage `json:"tokenUsage"`
		RequestID  json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	store := d.m.store
	switch method {
	case "turn/started":
		var turn struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(p.Turn, &turn)
		d.runFor(turn.ID)
	case "item/started", "item/completed":
		var ci codexItem
		if json.Unmarshal(p.Item, &ci) != nil {
			return
		}
		runID := d.runFor(p.TurnID)
		if runID == "" {
			return
		}
		def := "started"
		if method == "item/completed" {
			def = "completed"
		}
		it, ok := mapCodexItem(&ci, d.id, runID, def)
		if !ok {
			return
		}
		if method == "item/started" {
			it.StartedAt = time.Now().UnixMilli()
			_ = store.write(func(t *orchTx) error {
				if err := t.putItem(it); err != nil {
					return err
				}
				t.emit(d.id, "item.started", map[string]any{"item": it})
				return nil
			})
			return
		}
		store.flushDeltas(it.ID)
		_ = store.write(func(t *orchTx) error {
			now := t.now
			prev, err := t.item(it.ID)
			if err == nil {
				it.StartedAt = prev.StartedAt
				if it.Text == "" {
					it.Text = prev.Text
				}
				if it.Output == "" {
					it.Output = prev.Output
				}
			} else {
				it.StartedAt = now
				t.emit(d.id, "item.started", map[string]any{"item": it})
			}
			if it.Status == "started" {
				it.Status = "completed"
			}
			it.EndedAt = now
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.completed", map[string]any{"item": it})
			return nil
		})
	case "item/agentMessage/delta", "item/plan/delta", "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		if runID := d.runFor(p.TurnID); runID != "" {
			store.AppendDelta(d.id, runID+"."+p.ItemID, "text", p.Delta)
		}
	case "item/commandExecution/outputDelta":
		if runID := d.runFor(p.TurnID); runID != "" {
			store.AppendDelta(d.id, runID+"."+p.ItemID, "output", p.Delta)
		}
	case "thread/tokenUsage/updated":
		d.onTokenUsage(p.TurnID, p.TokenUsage)
	case "error":
		if p.WillRetry || p.Error == nil {
			return
		}
		runID := d.runFor(p.TurnID)
		if runID == "" {
			return
		}
		d.mu.Lock()
		d.runErr = true
		d.mu.Unlock()
		_ = store.write(func(t *orchTx) error {
			it := &OItem{ID: orchID(runID + ".e"), ThreadID: d.id, RunID: runID, Kind: "error", Status: "failed", Text: p.Error.Message, StartedAt: t.now, EndedAt: t.now}
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.started", map[string]any{"item": it})
			t.emit(d.id, "item.completed", map[string]any{"item": it})
			return nil
		})
	case "turn/completed":
		d.onTurnCompleted(p.Turn)
	case "serverRequest/resolved":
		d.mu.Lock()
		w := d.waits[string(p.RequestID)]
		d.mu.Unlock()
		if w != nil {
			w.cancel()
		}
	case "thread/status/changed":
		var st struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(p.Status, &st) == nil && st.Type == "systemError" {
			_ = store.write(func(t *orchTx) error {
				th, err := t.thread(d.id)
				if err != nil || th.Status == "closed" {
					return nil
				}
				th.Status, th.Error, th.UpdatedAt = "error", "codex reported a system error", t.now
				_ = t.putThread(th)
				t.emit(d.id, "thread.updated", map[string]any{"thread": th})
				return nil
			})
		}
	}
}

func (d *codexDriver) onTokenUsage(turnID string, raw json.RawMessage) {
	var u struct {
		Total struct {
			InputTokens       int64 `json:"inputTokens"`
			CachedInputTokens int64 `json:"cachedInputTokens"`
			OutputTokens      int64 `json:"outputTokens"`
		} `json:"total"`
		Last struct {
			InputTokens       int64 `json:"inputTokens"`
			CachedInputTokens int64 `json:"cachedInputTokens"`
			OutputTokens      int64 `json:"outputTokens"`
		} `json:"last"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	total := &OUsage{InTokens: u.Total.InputTokens, OutTokens: u.Total.OutputTokens, CachedIn: u.Total.CachedInputTokens}
	runID := d.runFor(turnID)
	d.mu.Lock()
	base := d.runBase
	if base == nil && runID != "" {
		base = &OUsage{InTokens: total.InTokens - u.Last.InputTokens, OutTokens: total.OutTokens - u.Last.OutputTokens,
			CachedIn: total.CachedIn - u.Last.CachedInputTokens}
		d.runBase = base
	}
	d.lastTotal = total
	d.mu.Unlock()
	if runID == "" {
		return
	}
	_ = d.m.store.write(func(t *orchTx) error {
		run, err := t.run(runID)
		if err != nil {
			return nil
		}
		usage := &OUsage{InTokens: max(0, total.InTokens-base.InTokens), OutTokens: max(0, total.OutTokens-base.OutTokens),
			CachedIn: max(0, total.CachedIn-base.CachedIn)}
		// Codex reports no price, so spend limits need a computed one.
		var model string
		if th, err := t.thread(d.id); err == nil {
			model = th.Model
		}
		usage.CostUSD, usage.Estimated = codexRunCost(model, usage, d.m.spendSettings())
		run.Usage = usage
		return t.putRun(run)
	})
}

func (d *codexDriver) onTurnCompleted(raw json.RawMessage) {
	var turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &turn) != nil {
		return
	}
	runID := d.runFor(turn.ID)
	if runID == "" {
		return
	}
	d.mu.Lock()
	sawErr := d.runErr
	if d.runID == runID {
		d.runID, d.turnID = "", ""
	}
	var waits []*orchWait
	for k, w := range d.waits {
		if w.runID == runID {
			waits = append(waits, w)
			delete(d.waits, k)
		}
	}
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	status := "completed"
	switch turn.Status {
	case "interrupted", "failed":
		status = turn.Status
	}
	errText := ""
	if status == "failed" && turn.Error != nil && !sawErr {
		errText = turn.Error.Message
	}
	d.writeRunEnd(runID, status, errText, nil)
}

// ── approvals: server requests become Approvals in the shared ApprovalStore ──

type codexQuestion struct {
	ID       string `json:"id"`
	Header   string `json:"header"`
	Question string `json:"question"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

func (d *codexDriver) onRequest(c *codexConn, id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/permissions/requestApproval", "item/tool/requestUserInput":
		// The wait exists before a serverRequest/resolved for it can be read.
		var t struct {
			TurnID string `json:"turnId"`
		}
		_ = json.Unmarshal(params, &t)
		runID := d.runFor(t.TurnID)
		ctx, cancel := context.WithCancel(context.Background())
		d.mu.Lock()
		d.waits[string(id)] = &orchWait{cancel: cancel, runID: runID}
		d.mu.Unlock()
		go d.handleApproval(ctx, cancel, runID, c, id, method, params)
	case "mcpServer/elicitation/request":
		_ = c.respond(id, map[string]any{"action": "decline"})
	default:
		_ = c.respondError(id, -32601, "agent-monitor does not support "+method)
	}
}

func (d *codexDriver) handleApproval(ctx context.Context, cancel context.CancelFunc, runID string, c *codexConn, rpcID json.RawMessage, method string, params json.RawMessage) {
	key := string(rpcID)
	defer func() {
		cancel()
		d.mu.Lock()
		delete(d.waits, key)
		d.mu.Unlock()
	}()
	var p struct {
		ThreadID    string          `json:"threadId"`
		TurnID      string          `json:"turnId"`
		ItemID      string          `json:"itemId"`
		Command     string          `json:"command"`
		Cwd         string          `json:"cwd"`
		Reason      string          `json:"reason"`
		GrantRoot   string          `json:"grantRoot"`
		Permissions json.RawMessage `json:"permissions"`
		Questions   []codexQuestion `json:"questions"`
	}
	_ = json.Unmarshal(params, &p)
	itemID := ""
	if runID != "" && p.ItemID != "" {
		itemID = runID + "." + p.ItemID
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		_ = c.respondError(rpcID, -32603, "thread not found")
		return
	}
	if ctx.Err() != nil {
		return
	}
	if threadReadOnly(th) && (method == "item/fileChange/requestApproval" || method == "item/permissions/requestApproval") {
		_ = c.respond(rpcID, codexApprovalResponse(method, approvalDecision{Behavior: "deny"}, p.Permissions, p.Questions))
		return
	}
	cwd := firstOf(p.Cwd, th.Cwd)
	input := map[string]any{}
	if p.Reason != "" {
		input["reason"] = p.Reason
	}
	var kind, tool string
	switch method {
	case "item/commandExecution/requestApproval":
		kind, tool = "command", "shell"
		input["command"], input["cwd"] = p.Command, cwd
	case "item/fileChange/requestApproval":
		kind, tool = "fileChange", "apply_patch"
		var patch strings.Builder
		if it, err := d.itemSnapshot(itemID); err == nil {
			for _, f := range it.Files {
				verb := "Update"
				switch f.Kind {
				case "add":
					verb = "Add"
				case "delete":
					verb = "Delete"
				}
				fmt.Fprintf(&patch, "*** %s File: %s\n", verb, f.Path)
			}
		}
		input["patch"] = patch.String()
		if p.GrantRoot != "" {
			input["grantRoot"] = p.GrantRoot
		}
	case "item/permissions/requestApproval":
		kind, tool = "permissions", "request_permissions"
		var perms any
		_ = json.Unmarshal(p.Permissions, &perms)
		input["permissions"], input["cwd"] = perms, cwd
	case "item/tool/requestUserInput":
		kind, tool = "question", "AskUserQuestion"
		qs := []any{}
		for _, q := range p.Questions {
			opts := []any{}
			for _, o := range q.Options {
				opts = append(opts, map[string]any{"label": o.Label, "description": o.Description})
			}
			qs = append(qs, map[string]any{"id": q.ID, "header": q.Header, "question": q.Question, "options": opts, "multiSelect": false})
		}
		input["questions"] = qs
	}
	a := buildApproval(hookCodex, hookPayload{SessionID: th.NativeID, Cwd: cwd, ToolName: tool, ToolInput: input})
	dec, outcome := d.awaitApproval(ctx, a, runID, itemID, kind, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.runID != ""
	})
	if outcome != "canceled" {
		_ = c.respond(rpcID, codexApprovalResponse(method, dec, p.Permissions, p.Questions))
	}
}

// codexApprovalResponse renders a decision in the response shape of each server request.
func codexApprovalResponse(method string, dec approvalDecision, perms json.RawMessage, qs []codexQuestion) any {
	allow := dec.Behavior == "allow"
	switch method {
	case "item/permissions/requestApproval":
		granted := json.RawMessage(`{}`)
		if allow && len(perms) > 0 && string(perms) != "null" {
			granted = perms
		}
		return map[string]any{"permissions": granted, "scope": "turn"}
	case "item/tool/requestUserInput":
		answers := map[string]any{}
		if allow {
			for _, q := range qs {
				ans, ok := dec.Answers[q.ID]
				if !ok {
					ans, ok = dec.Answers[q.Question]
				}
				if ok {
					answers[q.ID] = map[string]any{"answers": []string{ans}}
				}
			}
		}
		return map[string]any{"answers": answers}
	default:
		switch {
		case allow:
			return map[string]any{"decision": "accept"}
		case dec.Interrupt:
			return map[string]any{"decision": "cancel"}
		default:
			return map[string]any{"decision": "decline"}
		}
	}
}

// awaitDriven runs an approval through rules, then waits for a decision.
// outcome is rule, decided, timeout (declined) or canceled (no answer should be sent).
func (s *ApprovalStore) awaitDriven(ctx context.Context, a *Approval, hold time.Duration, onPending func(*Approval)) (approvalDecision, string) {
	if s == nil {
		return approvalDecision{Behavior: "deny", Message: "approvals unavailable"}, "rule"
	}
	if d := s.ruleDecision(a); d != nil {
		return *d, "rule"
	}
	if hold > 0 {
		a.HoldUntil = a.CreatedAt + hold.Milliseconds()
	}
	pa := &pendingApproval{a: a, hook: hookCodex, reply: make(chan approvalDecision, 1)}
	s.mu.Lock()
	s.pending[a.ID] = pa
	snap := copyApproval(a)
	s.mu.Unlock()
	publishV3("approval", "approval", snap)
	if onPending != nil {
		onPending(snap)
	}
	var expire <-chan time.Time
	if hold > 0 {
		timer := time.NewTimer(hold)
		defer timer.Stop()
		expire = timer.C
	}
	select {
	case d := <-pa.reply:
		return d, "decided"
	case <-expire:
		if _, ok := s.finish(a.ID, "expired", "", "no decision in time", nil); ok {
			return approvalDecision{Behavior: "deny", Message: "no decision in time"}, "timeout"
		}
	case <-ctx.Done():
		if _, ok := s.finish(a.ID, "expired", "agent", "resolved by the agent", nil); ok {
			return approvalDecision{Behavior: "deny"}, "canceled"
		}
	}
	return <-pa.reply, "decided"
}
