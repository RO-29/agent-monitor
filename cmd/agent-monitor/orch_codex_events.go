package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ── notifications ──

func codexDecodeSandbox(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch strings.TrimSpace(s) {
		case "readOnly", "read-only":
			return "read-only"
		case "workspaceWrite", "workspace-write":
			return "workspace-write"
		case "dangerFullAccess", "danger-full-access":
			return "danger-full-access"
		default:
			return strings.TrimSpace(s)
		}
	}
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		switch strings.TrimSpace(obj.Type) {
		case "readOnly", "read-only":
			return "read-only"
		case "workspaceWrite", "workspace-write":
			return "workspace-write"
		case "dangerFullAccess", "danger-full-access":
			return "danger-full-access"
		default:
			return strings.TrimSpace(obj.Type)
		}
	}
	return ""
}

func codexDecodeApprovalPolicy(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	return ""
}

func codexDecodeCollabMode(raw json.RawMessage) (mode, model, effort string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), "", ""
	}
	var obj struct {
		Mode     string `json:"mode"`
		Settings *struct {
			Model           string  `json:"model"`
			ReasoningEffort *string `json:"reasoning_effort"`
		} `json:"settings"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Settings != nil {
			model = strings.TrimSpace(obj.Settings.Model)
			if obj.Settings.ReasoningEffort != nil {
				effort = strings.TrimSpace(*obj.Settings.ReasoningEffort)
			}
		}
		return strings.TrimSpace(obj.Mode), model, effort
	}
	return "", "", ""
}

func codexPermFromSettings(approvalPolicy, sandbox, collab string) string {
	if collab == "plan" || sandbox == "read-only" {
		return "plan"
	}
	switch approvalPolicy {
	case "never":
		return "auto"
	case "untrusted":
		return "manual"
	case "on-request":
		return "acceptEdits"
	}
	return ""
}

func (d *codexDriver) onSettingsUpdated(params json.RawMessage) {
	type settingsBody struct {
		Model             string          `json:"model"`
		Effort            string          `json:"effort"`
		ApprovalPolicy    json.RawMessage `json:"approvalPolicy"`
		Sandbox           json.RawMessage `json:"sandbox"`
		SandboxPolicy     json.RawMessage `json:"sandboxPolicy"`
		CollaborationMode json.RawMessage `json:"collaborationMode"`
	}
	var p struct {
		ThreadID       string        `json:"threadId"`
		ThreadSettings *settingsBody `json:"threadSettings"`
	}
	if json.Unmarshal(params, &p) != nil || p.ThreadSettings == nil {
		return
	}
	d.mu.Lock()
	nativeID := d.nativeID
	d.mu.Unlock()
	if tid := strings.TrimSpace(p.ThreadID); tid != "" && nativeID != "" && tid != nativeID {
		return
	}
	s := p.ThreadSettings
	collab, collabModel, collabEffort := codexDecodeCollabMode(s.CollaborationMode)
	model := firstOf(strings.TrimSpace(s.Model), collabModel)
	effort := firstOf(strings.TrimSpace(s.Effort), collabEffort)
	ap := codexDecodeApprovalPolicy(s.ApprovalPolicy)
	sb := firstOf(codexDecodeSandbox(s.SandboxPolicy), codexDecodeSandbox(s.Sandbox))
	d.mu.Lock()
	if effort != "" {
		d.effort = effort
		if d.pendingEffort == effort {
			d.pendingEffort = ""
		}
	}
	if model != "" && d.pendingModel == model {
		d.pendingModel = ""
	}
	if d.pendingMode && (ap == "" || d.pendingAppr == "" || d.pendingAppr == ap) &&
		(sb == "" || d.pendingSandbox == "" || d.pendingSandbox == sb) &&
		(collab == "" || d.pendingCollab == "" || d.pendingCollab == collab) &&
		(ap != "" || sb != "" || collab != "") {
		d.pendingMode = false
		d.pendingAppr, d.pendingSandbox, d.pendingCollab = "", "", ""
	}
	d.mu.Unlock()
	if effort != "" {
		setStoredThreadEffort(d.id, effort)
	}
	if model == "" && ap == "" && sb == "" && collab == "" && effort == "" {
		return
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		changed := effort != ""
		if model != "" && th.Model != model {
			th.Model = model
			changed = true
		}
		if ap != "" && th.ApprovalPolicy != ap {
			th.ApprovalPolicy = ap
			changed = true
		}
		if sb != "" && th.Sandbox != sb {
			th.Sandbox = sb
			changed = true
		}
		if perm := codexPermFromSettings(firstOf(ap, th.ApprovalPolicy), firstOf(sb, th.Sandbox), collab); perm != "" && th.PermissionMode != perm {
			th.PermissionMode = perm
			changed = true
		}
		if changed {
			d.putThreadTx(t, th)
		}
		return nil
	})
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind struct {
		Type string `json:"type"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

type codexItem struct {
	Type             string            `json:"type"`
	ID               string            `json:"id"`
	Text             string            `json:"text"`
	Command          string            `json:"command"`
	Cwd              string            `json:"cwd"`
	ExitCode         *int              `json:"exitCode"`
	AggregatedOutput *string           `json:"aggregatedOutput"`
	Status           string            `json:"status"`
	Summary          []string          `json:"summary"`
	Content          json.RawMessage   `json:"content"`
	Changes          []codexFileChange `json:"changes"`
	Server           string            `json:"server"`
	Tool             string            `json:"tool"`
	Result           json.RawMessage   `json:"result"`
	Error            json.RawMessage   `json:"error"`
	Query            string            `json:"query"`
	Path             string            `json:"path"`
}

func codexChangesPatch(changes []codexFileChange) string {
	var patch strings.Builder
	for _, ch := range changes {
		verb := "Update"
		switch ch.Kind.Type {
		case "add":
			verb = "Add"
		case "delete":
			verb = "Delete"
		}
		fmt.Fprintf(&patch, "*** %s File: %s\n", verb, ch.Path)
		if ch.Diff != "" {
			patch.WriteString(ch.Diff)
			if !strings.HasSuffix(ch.Diff, "\n") {
				patch.WriteByte('\n')
			}
		}
	}
	return patch.String()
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
			if ci.Type == "fileChange" && len(ci.Changes) > 0 {
				d.mu.Lock()
				if d.fileChanges == nil {
					d.fileChanges = map[string][]codexFileChange{}
				}
				d.fileChanges[it.ID] = append([]codexFileChange(nil), ci.Changes...)
				d.mu.Unlock()
			}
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
		if ci.Type == "fileChange" {
			d.mu.Lock()
			delete(d.fileChanges, it.ID)
			d.mu.Unlock()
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
	case "thread/settings/updated":
		d.onSettingsUpdated(params)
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
	IsOther  *bool  `json:"isOther,omitempty"`
	IsSecret bool   `json:"isSecret,omitempty"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

type codexApprovalParams struct {
	ThreadID                        string            `json:"threadId"`
	TurnID                          string            `json:"turnId"`
	ItemID                          string            `json:"itemId"`
	Command                         string            `json:"command"`
	Cwd                             string            `json:"cwd"`
	Reason                          string            `json:"reason"`
	GrantRoot                       string            `json:"grantRoot"`
	Changes                         []codexFileChange `json:"changes"`
	Permissions                     json.RawMessage   `json:"permissions"`
	AdditionalPermissions           any               `json:"additionalPermissions"`
	NetworkApprovalContext          map[string]any    `json:"networkApprovalContext"`
	ProposedExecpolicyAmendment     []string          `json:"proposedExecpolicyAmendment"`
	ProposedNetworkPolicyAmendments []map[string]any  `json:"proposedNetworkPolicyAmendments"`
	Questions                       []codexQuestion   `json:"questions"`
	ServerName                      string            `json:"serverName"`
	Message                         string            `json:"message"`
	URL                             string            `json:"url"`
	Mode                            string            `json:"mode"`
	RequestedSchema                 any               `json:"requestedSchema"`
}

func (d *codexDriver) onRequest(c *codexConn, id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"item/permissions/requestApproval", "item/tool/requestUserInput", "mcpServer/elicitation/request":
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
	var p codexApprovalParams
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
	cwd := firstOf(p.Cwd, th.Cwd)
	input := map[string]any{}
	if p.Reason != "" {
		input["reason"] = p.Reason
	}
	if p.AdditionalPermissions != nil {
		input["additionalPermissions"] = p.AdditionalPermissions
	}
	if len(p.NetworkApprovalContext) > 0 {
		input["networkApprovalContext"] = p.NetworkApprovalContext
	}
	var kind, tool string
	var opts []acpPermOption
	switch method {
	case "item/commandExecution/requestApproval":
		kind, tool = "command", "shell"
		input["command"], input["cwd"] = p.Command, cwd
		opts = []acpPermOption{
			{OptionID: "accept", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "acceptForSession", Name: "Allow for session", Kind: "allow_always"},
		}
		if len(p.ProposedExecpolicyAmendment) > 0 {
			opts = append(opts, acpPermOption{OptionID: "acceptWithExecpolicyAmendment", Name: "Allow and update exec policy", Kind: "allow_always"})
		}
		if len(p.ProposedNetworkPolicyAmendments) > 0 {
			opts = append(opts, acpPermOption{OptionID: "applyNetworkPolicyAmendment", Name: "Allow and update network policy", Kind: "allow_always"})
		}
		opts = append(opts, acpPermOption{OptionID: "decline", Name: "Decline", Kind: "reject_once"})
	case "item/fileChange/requestApproval":
		kind, tool = "fileChange", "apply_patch"
		changes := p.Changes
		if len(changes) == 0 {
			d.mu.Lock()
			changes = append([]codexFileChange(nil), d.fileChanges[itemID]...)
			d.mu.Unlock()
		}
		if len(changes) > 0 {
			input["patch"] = codexChangesPatch(changes)
			input["file_path"] = changes[0].Path
			chList := make([]map[string]any, 0, len(changes))
			for _, ch := range changes {
				chList = append(chList, map[string]any{"path": ch.Path, "kind": ch.Kind.Type, "diff": ch.Diff})
			}
			input["changes"] = chList
		} else {
			var patch strings.Builder
			if it, err := d.itemSnapshot(itemID); err == nil {
				if len(it.Files) > 0 {
					input["file_path"] = it.Files[0].Path
				}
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
		}
		if p.GrantRoot != "" {
			input["grantRoot"] = p.GrantRoot
		}
		opts = []acpPermOption{
			{OptionID: "accept", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "acceptForSession", Name: "Allow for session", Kind: "allow_always"},
			{OptionID: "decline", Name: "Decline", Kind: "reject_once"},
		}
	case "item/permissions/requestApproval":
		kind, tool = "permissions", "request_permissions"
		var perms any
		_ = json.Unmarshal(p.Permissions, &perms)
		input["permissions"], input["cwd"] = perms, cwd
		opts = []acpPermOption{
			{OptionID: "turn", Name: "Allow for turn", Kind: "allow_once"},
			{OptionID: "session", Name: "Allow for session", Kind: "allow_always"},
			{OptionID: "decline", Name: "Decline", Kind: "reject_once"},
		}
	case "item/tool/requestUserInput":
		kind, tool = "question", "AskUserQuestion"
		qs := []any{}
		for _, q := range p.Questions {
			qOpts := []any{}
			for _, o := range q.Options {
				qOpts = append(qOpts, map[string]any{"label": o.Label, "description": o.Description})
			}
			qm := map[string]any{"id": q.ID, "header": q.Header, "question": q.Question, "options": qOpts, "multiSelect": false}
			if q.IsOther != nil {
				qm["isOther"] = *q.IsOther
			}
			if q.IsSecret {
				qm["isSecret"] = true
			}
			qs = append(qs, qm)
		}
		input["questions"] = qs
	case "mcpServer/elicitation/request":
		kind, tool = "permissions", "mcp__"+firstOf(p.ServerName, "elicitation")+"__elicitation"
		if p.Message != "" {
			input["description"] = p.Message
		}
		if p.URL != "" {
			input["url"] = p.URL
		}
		if p.Mode != "" {
			input["mode"] = p.Mode
		}
		if p.RequestedSchema != nil {
			input["requestedSchema"] = p.RequestedSchema
		}
		if qs := codexElicitationQuestions(p.RequestedSchema); len(qs) > 0 {
			kind = "question"
			input["questions"] = qs
		} else {
			opts = []acpPermOption{
				{OptionID: "accept", Name: "Accept", Kind: "allow_once"},
				{OptionID: "decline", Name: "Decline", Kind: "reject_once"},
				{OptionID: "cancel", Name: "Cancel", Kind: "reject_once"},
			}
		}
	}
	a := buildApproval(hookCodex, hookPayload{SessionID: th.NativeID, Cwd: cwd, ToolName: tool, ToolInput: input})
	if method == "mcpServer/elicitation/request" && kind == "question" {
		a.Kind = "question"
		a.Questions = normalizeQuestions(input["questions"])
		a.AlwaysOK, a.Group, a.GroupPattern = false, "", ""
		if p.Message != "" {
			a.Summary = clipString(p.Message, 300)
		}
	}
	if len(opts) > 0 {
		a.Options = opts
	}
	if threadReadOnly(th) && (method == "item/fileChange/requestApproval" || method == "item/permissions/requestApproval") {
		a.DrivenID, a.RootID = d.id, d.m.store.RootOf(d.id)
		a.State, a.DecidedBy, a.Message = "auto-denied", "read-only", "Blocked: workspace is read-only"
		if d.m.approvals != nil {
			d.m.approvals.recordFinal(a)
		}
		_ = c.respond(rpcID, codexApprovalResponse(method, approvalDecision{Behavior: "deny", Message: a.Message}, p))
		return
	}
	dec, outcome := d.awaitApproval(ctx, a, runID, itemID, kind, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.runID != ""
	})
	if outcome != "canceled" {
		_ = c.respond(rpcID, codexApprovalResponse(method, dec, p))
	}
}

// codexElicitationQuestions maps JSON Schema properties from an MCP elicitation request into Approval questions.
func codexElicitationQuestions(schema any) []any {
	sm, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	props, ok := sm["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	qs := make([]any, 0, len(keys))
	for _, name := range keys {
		pm, _ := props[name].(map[string]any)
		header := firstOf(str(pm["title"]), name)
		question := firstOf(str(pm["description"]), str(pm["title"]), name)
		var qOpts []any
		if enums, ok := pm["enum"].([]any); ok {
			enumNames, _ := pm["enumNames"].([]any)
			for i, ev := range enums {
				lbl := fmt.Sprint(ev)
				desc := ""
				if i < len(enumNames) && str(enumNames[i]) != "" && str(enumNames[i]) != lbl {
					desc = str(enumNames[i])
				}
				qOpts = append(qOpts, map[string]any{"label": lbl, "description": desc})
			}
		} else if oneOf, ok := pm["oneOf"].([]any); ok {
			for _, item := range oneOf {
				om, _ := item.(map[string]any)
				if lbl := firstOf(str(om["const"]), str(om["title"])); lbl != "" {
					desc := ""
					if t := str(om["title"]); t != "" && t != lbl {
						desc = t
					}
					qOpts = append(qOpts, map[string]any{"label": lbl, "description": desc})
				}
			}
		} else if str(pm["type"]) == "boolean" {
			qOpts = []any{
				map[string]any{"label": "true", "description": ""},
				map[string]any{"label": "false", "description": ""},
			}
		}
		isOther := len(qOpts) == 0
		if v, ok := firstBool(pm, "isOther", "is_other"); ok {
			isOther = v
		}
		isSecret := strings.EqualFold(str(pm["format"]), "password")
		if v, ok := firstBool(pm, "writeOnly", "isSecret", "is_secret", "x-secret"); ok && v {
			isSecret = true
		}
		qm := map[string]any{"id": name, "header": header, "question": question, "options": qOpts, "multiSelect": false, "isOther": isOther}
		if isSecret {
			qm["isSecret"] = true
		}
		qs = append(qs, qm)
	}
	return qs
}

func codexElicitationContent(schema any, answers map[string]string) map[string]any {
	content := map[string]any{}
	if len(answers) == 0 {
		return content
	}
	used := map[string]bool{}
	if sm, ok := schema.(map[string]any); ok {
		if props, ok := sm["properties"].(map[string]any); ok {
			for name, raw := range props {
				pm, _ := raw.(map[string]any)
				header := firstOf(str(pm["title"]), name)
				question := firstOf(str(pm["description"]), str(pm["title"]), name)
				var val string
				var found bool
				for _, k := range []string{name, question, header} {
					if v, ok := answers[k]; ok {
						val, found, used[k] = v, true, true
						break
					}
				}
				if !found {
					continue
				}
				switch str(pm["type"]) {
				case "boolean":
					if b, err := strconv.ParseBool(strings.TrimSpace(val)); err == nil {
						content[name] = b
						continue
					}
				case "integer":
					if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
						content[name] = n
						continue
					}
				case "number":
					if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
						content[name] = f
						continue
					}
				}
				content[name] = val
			}
		}
	}
	for k, v := range answers {
		if !used[k] {
			content[k] = v
		}
	}
	return content
}

func pickNetworkPolicyAmendment(amendments []map[string]any) map[string]any {
	for _, am := range amendments {
		if strings.EqualFold(str(am["action"]), "allow") {
			return am
		}
	}
	return amendments[0]
}

// codexApprovalResponse renders a decision in the response shape of each server request.
func codexApprovalResponse(method string, dec approvalDecision, p codexApprovalParams) any {
	allow := dec.Behavior == "allow"
	switch method {
	case "item/permissions/requestApproval":
		granted := json.RawMessage(`{}`)
		if allow && len(p.Permissions) > 0 && string(p.Permissions) != "null" {
			granted = p.Permissions
		}
		scope := "turn"
		if allow && (dec.Always || dec.OptionID == "session" || dec.OptionID == "acceptForSession") {
			scope = "session"
		}
		return map[string]any{"permissions": granted, "scope": scope}
	case "item/tool/requestUserInput":
		answers := map[string]any{}
		if allow {
			for _, q := range p.Questions {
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
	case "mcpServer/elicitation/request":
		if allow {
			content := map[string]any{}
			if dec.UpdatedInput != nil {
				content = dec.UpdatedInput
			} else if len(dec.Answers) > 0 {
				content = codexElicitationContent(p.RequestedSchema, dec.Answers)
			}
			return map[string]any{"action": "accept", "content": content}
		}
		if dec.Interrupt || dec.OptionID == "cancel" {
			return map[string]any{"action": "cancel"}
		}
		return map[string]any{"action": "decline"}
	default:
		switch {
		case allow && method == "item/commandExecution/requestApproval" && len(p.ProposedExecpolicyAmendment) > 0 && (dec.OptionID == "acceptWithExecpolicyAmendment" || (dec.Always && dec.OptionID == "")):
			return map[string]any{"decision": map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": p.ProposedExecpolicyAmendment}}}
		case allow && method == "item/commandExecution/requestApproval" && len(p.ProposedNetworkPolicyAmendments) > 0 && (dec.OptionID == "applyNetworkPolicyAmendment" || (dec.Always && dec.OptionID == "")):
			return map[string]any{"decision": map[string]any{"applyNetworkPolicyAmendment": map[string]any{"network_policy_amendment": pickNetworkPolicyAmendment(p.ProposedNetworkPolicyAmendments)}}}
		case allow && (dec.OptionID == "acceptForSession" || dec.Always):
			return map[string]any{"decision": "acceptForSession"}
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
	s.addPendingLocked(pa)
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
