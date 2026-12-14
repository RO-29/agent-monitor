package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ── session/update ──

func (d *acpDriver) onNotify(c *codexConn, method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	d.touch()
	var p struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	var u struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		CurrentModeID string          `json:"currentModeId"`
		ModeID        string          `json:"modeId"`
		Title         string          `json:"title"`
		Info          *struct {
			Title string `json:"title"`
		} `json:"info"`
		ConfigOptions     []acpConfigOption `json:"configOptions"`
		ConfigOption      *acpConfigOption  `json:"configOption"`
		ConfigID          string            `json:"configId"`
		Category          string            `json:"category"`
		Value             string            `json:"value"`
		AvailableCommands []acpCommand      `json:"availableCommands"`
		Entries           []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"entries"`
		Cost *struct {
			Amount   float64 `json:"amount"`
			Currency string  `json:"currency"`
		} `json:"cost"`
		SubagentSessionID string `json:"subagentSessionId"`
		Name              string `json:"name"`
		Task              string `json:"task"`
		State             string `json:"state"`
		Meta              *struct {
			Cursor *struct {
				ToolCallID string `json:"toolCallId"`
				AgentID    string `json:"agentId"`
				Model      string `json:"model"`
				Name       string `json:"name"`
				Task       string `json:"task"`
			} `json:"cursor"`
		} `json:"_meta"`
	}
	if json.Unmarshal(p.Update, &u) != nil {
		return
	}
	d.mu.Lock()
	if d.loading {
		d.mu.Unlock()
		return
	}
	child := d.subagents[p.SessionID]
	isParent := d.sessionID == "" || p.SessionID == "" || p.SessionID == d.sessionID
	if !isParent && child == nil {
		d.mu.Unlock()
		return
	}
	runID := d.runID
	if isParent && u.SessionUpdate == "usage_update" && u.Cost != nil && (u.Cost.Currency == "" || strings.EqualFold(u.Cost.Currency, "USD")) {
		if !d.hasCost && runID != "" {
			d.costBase = 0
		}
		d.costLast, d.hasCost = u.Cost.Amount, true
	}
	d.mu.Unlock()

	switch u.SessionUpdate {
	case "subagent_spawned":
		var toolCallID, agentID, model, curName, curTask string
		if u.Meta != nil && u.Meta.Cursor != nil {
			toolCallID = strings.TrimSpace(u.Meta.Cursor.ToolCallID)
			agentID = strings.TrimSpace(u.Meta.Cursor.AgentID)
			model = strings.TrimSpace(u.Meta.Cursor.Model)
			curName = strings.TrimSpace(u.Meta.Cursor.Name)
			curTask = strings.TrimSpace(u.Meta.Cursor.Task)
		}
		d.handleSubagentSpawned(runID, p.SessionID, child,
			strings.TrimSpace(u.SubagentSessionID),
			firstOf(strings.TrimSpace(u.Name), curName),
			firstOf(strings.TrimSpace(u.Task), curTask),
			toolCallID, agentID, model)
		return
	case "subagent_state_update":
		subID := strings.TrimSpace(u.SubagentSessionID)
		if subID == "" && child != nil {
			subID = child.sessionID
		}
		d.handleSubagentStateUpdate(subID, u.State)
		return
	}

	// Child-session updates stay isolated inside the child subagent without mutating parent state.
	if child != nil {
		if runID == "" {
			return
		}
		d.onChildUpdate(child, runID, u.SessionUpdate, u.Content, p.Update)
		return
	}

	// Session-level updates can arrive outside an active run.
	switch u.SessionUpdate {
	case "current_mode_update":
		mode := firstOf(strings.TrimSpace(u.CurrentModeID), strings.TrimSpace(u.ModeID))
		if mode == "" {
			return
		}
		d.mu.Lock()
		d.wantMode = mode
		d.mu.Unlock()
		_ = d.m.store.write(func(t *orchTx) error {
			th, err := t.thread(d.id)
			if err != nil {
				return err
			}
			if next := acpApplyMode(th.PermissionMode, mode); next != th.PermissionMode {
				th.PermissionMode = next
				d.putThreadTx(t, th)
			}
			return nil
		})
		return
	case "config_option_update":
		opts := append([]acpConfigOption(nil), u.ConfigOptions...)
		if len(opts) == 0 && u.ConfigOption != nil {
			opts = []acpConfigOption{*u.ConfigOption}
		}
		if len(opts) == 0 && u.ConfigID != "" {
			opts = []acpConfigOption{{ID: u.ConfigID, Category: u.Category, CurrentValue: u.Value}}
		}
		for i := range opts {
			if opts[i].CurrentValue == "" && opts[i].Value != "" {
				opts[i].CurrentValue = opts[i].Value
			}
		}
		d.mu.Lock()
		if len(u.ConfigOptions) > 0 {
			d.configOptions = opts
		} else {
			for _, opt := range opts {
				if opt.ID == "" {
					continue
				}
				replaced := false
				for i := range d.configOptions {
					if d.configOptions[i].ID == opt.ID {
						if opt.Category != "" {
							d.configOptions[i].Category = opt.Category
						}
						if opt.Name != "" {
							d.configOptions[i].Name = opt.Name
						}
						if len(opt.Options) > 0 && string(opt.Options) != "null" {
							d.configOptions[i].Options = opt.Options
						}
						d.configOptions[i].CurrentValue = opt.CurrentValue
						replaced = true
						break
					}
				}
				if !replaced {
					d.configOptions = append(d.configOptions, opt)
				}
			}
		}
		d.mu.Unlock()
		var newModel, newMode string
		for _, opt := range opts {
			cat := strings.ToLower(firstOf(opt.Category, opt.ID))
			if cat == "model" && opt.CurrentValue != "" {
				newModel = opt.CurrentValue
			} else if cat == "mode" && opt.CurrentValue != "" {
				newMode = opt.CurrentValue
			}
		}
		if newMode != "" {
			d.mu.Lock()
			d.wantMode = newMode
			d.mu.Unlock()
		}
		if newModel != "" || newMode != "" {
			_ = d.m.store.write(func(t *orchTx) error {
				th, err := t.thread(d.id)
				if err != nil {
					return err
				}
				changed := false
				if newModel != "" && th.Model != newModel {
					th.Model = newModel
					changed = true
				}
				if newMode != "" {
					if next := acpApplyMode(th.PermissionMode, newMode); next != th.PermissionMode {
						th.PermissionMode = next
						changed = true
					}
				}
				if changed {
					d.putThreadTx(t, th)
				}
				return nil
			})
		}
		return
	case "session_info_update":
		title := strings.TrimSpace(u.Title)
		if title == "" && u.Info != nil {
			title = strings.TrimSpace(u.Info.Title)
		}
		if title == "" {
			return
		}
		next := orchTitle(title)
		_ = d.m.store.write(func(t *orchTx) error {
			th, err := t.thread(d.id)
			if err != nil {
				return err
			}
			if th.Title != next {
				th.Title = next
				d.putThreadTx(t, th)
			}
			return nil
		})
		return
	case "available_commands_update":
		d.mu.Lock()
		d.commands = append([]acpCommand(nil), u.AvailableCommands...)
		d.mu.Unlock()
		return
	}

	if runID == "" {
		return
	}
	switch u.SessionUpdate {
	case "user_message_chunk":
		var c struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		_ = json.Unmarshal(u.Content, &c)
		text := c.Text
		if c.Type != "" && c.Type != "text" {
			text = "[" + c.Type + "]"
		}
		if strings.TrimSpace(text) != "" {
			d.chunk(runID, "user", text)
		}
	case "agent_message_chunk", "agent_thought_chunk":
		kind := "agent"
		if u.SessionUpdate == "agent_thought_chunk" {
			kind = "reasoning"
		}
		var c struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		_ = json.Unmarshal(u.Content, &c)
		text := c.Text
		if c.Type != "" && c.Type != "text" {
			text = "[" + c.Type + "]"
		}
		if kind == "agent" {
			d.mu.Lock()
			if d.msgChunks == 0 {
				d.msgText = text
			}
			d.msgChunks++
			d.mu.Unlock()
		}
		d.chunk(runID, kind, text)
	case "tool_call", "tool_call_update":
		d.mu.Lock()
		d.sawNonText = true
		d.mu.Unlock()
		var tc acpToolCall
		if json.Unmarshal(p.Update, &tc) != nil || tc.ToolCallID == "" {
			return
		}
		d.toolUpdate(runID, &tc)
	case "plan":
		d.mu.Lock()
		d.sawNonText = true
		d.mu.Unlock()
		var b strings.Builder
		for _, e := range u.Entries {
			mark := " "
			switch e.Status {
			case "completed":
				mark = "x"
			case "in_progress":
				mark = "~"
			}
			fmt.Fprintf(&b, "- [%s] %s\n", mark, e.Content)
		}
		d.closeChunk()
		d.mu.Lock()
		id, first := d.planItem, d.planItem == ""
		if first {
			id = runID + ".plan"
			d.planItem = id
		}
		d.mu.Unlock()
		_ = d.m.store.write(func(t *orchTx) error {
			it := &OItem{ID: id, ThreadID: d.id, RunID: runID, Kind: "plan", Status: "completed", Text: strings.TrimRight(b.String(), "\n"), StartedAt: t.now, EndedAt: t.now}
			if prev, err := t.item(id); err == nil {
				it.StartedAt = prev.StartedAt
			}
			if err := t.putItem(it); err != nil {
				return err
			}
			if first {
				t.emit(d.id, "item.started", map[string]any{"item": it})
			}
			t.emit(d.id, "item.completed", map[string]any{"item": it})
			return nil
		})
	}
}

// acpApplyMode maps an incoming ACP mode update to the stored thread permissionMode.
func acpApplyMode(prev, mode string) string {
	switch mode {
	case "plan", "ask", "auto", "manual", "acceptEdits":
		return mode
	case "agent", "build", "default":
		if prev == "plan" || prev == "ask" {
			return "manual"
		}
	}
	return prev
}

// chunk appends text to the open item of kind, or starts a new item.
func (d *acpDriver) chunk(runID, kind, text string) {
	d.mu.Lock()
	if kind != "user" {
		d.sawOutput = true
	}
	if d.chunkID != "" && d.chunkKind == kind {
		id := d.chunkID
		d.mu.Unlock()
		d.m.store.AppendDelta(d.id, id, "text", text)
		return
	}
	prev := d.chunkID
	d.chunkN++
	id := runID + ".c" + strconv.Itoa(d.chunkN)
	d.chunkID, d.chunkKind = id, kind
	d.mu.Unlock()
	d.completeItem(prev)
	_ = d.m.store.write(func(t *orchTx) error {
		it := &OItem{ID: id, ThreadID: d.id, RunID: runID, Kind: kind, Status: "started", Text: text, StartedAt: t.now}
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.started", map[string]any{"item": it})
		return nil
	})
}

func (d *acpDriver) closeChunk() {
	d.mu.Lock()
	id := d.chunkID
	d.chunkID, d.chunkKind = "", ""
	d.mu.Unlock()
	d.completeItem(id)
}

// toolUpdate merges a tool call into its state and writes the item snapshot.
func (d *acpDriver) toolUpdate(runID string, tc *acpToolCall) *acpTool {
	d.closeChunk()
	d.mu.Lock()
	st, ok := d.tools[tc.ToolCallID]
	if !ok {
		st = &acpTool{itemID: runID + ".t." + tc.ToolCallID, status: "pending"}
		d.tools[tc.ToolCallID] = st
	}
	st.merge(tc)
	snap := st.clone()
	d.mu.Unlock()
	th, _ := d.m.store.Thread(d.id)
	cwd := ""
	if th != nil {
		cwd = th.Cwd
	}
	it := acpToolItem(&snap, d.id, runID, cwd)
	_ = d.m.store.write(func(t *orchTx) error {
		prev, err := t.item(it.ID)
		isNew := err != nil
		if isNew {
			it.StartedAt = t.now
		} else {
			it.StartedAt = prev.StartedAt
		}
		if it.Status != "started" {
			it.EndedAt = t.now
		}
		if err := t.putItem(it); err != nil {
			return err
		}
		if isNew {
			t.emit(d.id, "item.started", map[string]any{"item": it})
		}
		if it.Status != "started" {
			t.emit(d.id, "item.completed", map[string]any{"item": it})
		}
		return nil
	})
	return &snap
}

func acpSubagentLabel(name, task string) string {
	switch {
	case name != "" && task != "":
		return name + ": " + clipString(task, 200)
	case task != "":
		return clipString(task, 200)
	case name != "":
		return name
	default:
		return "Subagent task"
	}
}

func acpSubagentStatus(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "completed", "done":
		return "completed"
	case "failed", "error", "cancelled", "canceled", "disconnected":
		return "failed"
	}
	return "started"
}

func acpAppendBounded(b *strings.Builder, text string, limit int) {
	if text == "" || b.Len() >= limit {
		return
	}
	rem := limit - b.Len()
	if len(text) > rem {
		text = text[:rem]
	}
	b.WriteString(text)
}

// acpTaskItemID scopes child-originated task IDs by originSessionID so nested tasks never collide with parent IDs.
func acpTaskItemID(runID, originSessionID, toolCallID string, isChild bool) string {
	if runID == "" {
		return ""
	}
	if isChild && originSessionID != "" {
		return runID + ".task." + originSessionID + "." + toolCallID
	}
	return runID + ".task." + toolCallID
}

func (d *acpDriver) handleSubagentSpawned(runID, parentSessionID string, parentSub *acpSubagent, subID, name, task, toolCallID, agentID, model string) {
	if subID == "" {
		return
	}
	parentItemID := ""
	originSession := strings.TrimSpace(parentSessionID)
	if parentSub != nil {
		parentItemID = parentSub.itemID
		originSession = firstOf(originSession, parentSub.sessionID)
	} else {
		d.closeChunk()
	}
	itemID := ""
	if runID != "" {
		if toolCallID != "" {
			itemID = acpTaskItemID(runID, originSession, toolCallID, parentSub != nil)
		} else {
			itemID = runID + ".sub." + subID
		}
	}
	if itemID != "" && itemID == parentItemID {
		itemID = runID + ".sub." + subID
	}
	sub := &acpSubagent{
		sessionID:       subID,
		parentSessionID: originSession,
		toolCallID:      toolCallID,
		agentID:         agentID,
		name:            name,
		task:            task,
		model:           model,
		state:           "running",
		itemID:          itemID,
		parentItemID:    parentItemID,
		tools:           map[string]*acpTool{},
	}
	d.mu.Lock()
	if d.subagents == nil {
		d.subagents = map[string]*acpSubagent{}
	}
	d.subagents[subID] = sub
	d.sawNonText, d.sawOutput = true, true
	d.mu.Unlock()
	if itemID == "" {
		return
	}
	label := acpSubagentLabel(name, task)
	_ = d.m.store.write(func(t *orchTx) error {
		it := &OItem{
			ID: itemID, ThreadID: d.id, RunID: runID, ParentID: parentItemID,
			Kind: "task", Command: firstOf(name, "Task"), Status: "started",
			Text: label, StartedAt: t.now,
		}
		prev, perr := t.item(itemID)
		isNew := perr != nil
		if !isNew {
			it.StartedAt = prev.StartedAt
			if prev.ParentID != "" && prev.ParentID != it.ID && it.ParentID == "" {
				it.ParentID = prev.ParentID
			}
			if prev.Output != "" {
				it.Output = prev.Output
			}
			if prev.Status != "started" {
				it.Status = prev.Status
				it.EndedAt = prev.EndedAt
			}
		}
		if it.ParentID == it.ID {
			it.ParentID = ""
		}
		if err := t.putItem(it); err != nil {
			return err
		}
		if isNew {
			t.emit(d.id, "item.started", map[string]any{"item": it})
		}
		return nil
	})
}

func (d *acpDriver) handleSubagentStateUpdate(subID, state string) {
	if subID == "" {
		return
	}
	d.mu.Lock()
	sub := d.subagents[subID]
	if sub == nil {
		d.mu.Unlock()
		return
	}
	sub.state = strings.ToLower(strings.TrimSpace(state))
	st := acpSubagentStatus(sub.state)
	itemID := sub.itemID
	buffered := strings.TrimSpace(sub.text.String())
	d.mu.Unlock()
	if itemID == "" || st == "started" {
		return
	}
	d.m.store.flushDeltas(itemID)
	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(itemID)
		if err != nil {
			return nil
		}
		it.Status = st
		it.EndedAt = t.now
		if strings.TrimSpace(it.Output) == "" && buffered != "" {
			it.Output = clipString(buffered, orchOutputCap)
		}
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

func (d *acpDriver) onChildUpdate(sub *acpSubagent, runID, kind string, content, rawUpdate json.RawMessage) {
	switch kind {
	case "agent_message_chunk", "agent_thought_chunk":
		var c struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		_ = json.Unmarshal(content, &c)
		text := c.Text
		if c.Type != "" && c.Type != "text" {
			text = "[" + c.Type + "]"
		}
		if text == "" {
			return
		}
		d.mu.Lock()
		if kind == "agent_message_chunk" {
			acpAppendBounded(&sub.text, text, orchOutputCap)
		} else {
			acpAppendBounded(&sub.thought, text, orchOutputCap)
		}
		itemID := sub.itemID
		d.mu.Unlock()
		if kind == "agent_message_chunk" && itemID != "" {
			d.m.store.AppendDelta(d.id, itemID, "output", text)
		}
	case "tool_call", "tool_call_update":
		var tc acpToolCall
		if json.Unmarshal(rawUpdate, &tc) != nil || tc.ToolCallID == "" {
			return
		}
		d.childToolUpdate(sub, runID, &tc)
	}
}

// childToolUpdate tracks a child subagent's tool call without mutating parent chunk or tool state.
func (d *acpDriver) childToolUpdate(sub *acpSubagent, runID string, tc *acpToolCall) *acpTool {
	d.mu.Lock()
	if sub.tools == nil {
		sub.tools = map[string]*acpTool{}
	}
	baseID := firstOf(sub.itemID, runID+".sub."+sub.sessionID)
	st, ok := sub.tools[tc.ToolCallID]
	if !ok {
		st = &acpTool{itemID: baseID + ".t." + tc.ToolCallID, status: "pending"}
		sub.tools[tc.ToolCallID] = st
	}
	st.merge(tc)
	snap := st.clone()
	parentItemID := sub.itemID
	d.mu.Unlock()
	th, _ := d.m.store.Thread(d.id)
	cwd := ""
	if th != nil {
		cwd = th.Cwd
	}
	it := acpToolItem(&snap, d.id, runID, cwd)
	it.ParentID = parentItemID
	_ = d.m.store.write(func(t *orchTx) error {
		prev, err := t.item(it.ID)
		isNew := err != nil
		if isNew {
			it.StartedAt = t.now
		} else {
			it.StartedAt = prev.StartedAt
		}
		if it.Status != "started" {
			it.EndedAt = t.now
		}
		if err := t.putItem(it); err != nil {
			return err
		}
		if isNew {
			t.emit(d.id, "item.started", map[string]any{"item": it})
		}
		if it.Status != "started" {
			t.emit(d.id, "item.completed", map[string]any{"item": it})
		}
		return nil
	})
	return &snap
}

func acpStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, p := range x {
			parts = append(parts, fmt.Sprint(p))
		}
		return strings.Join(parts, " ")
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// lineDiffCounts counts added and removed lines after trimming the common head and tail.
func lineDiffCounts(oldText, newText string) (add, del int) {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	}
	a, b := split(oldText), split(newText)
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	j := 0
	for j < len(a)-i && j < len(b)-i && a[len(a)-1-j] == b[len(b)-1-j] {
		j++
	}
	return len(b) - i - j, len(a) - i - j
}

func acpStatus(s string) string {
	switch strings.ToLower(s) {
	case "completed", "done":
		return "completed"
	case "failed", "error", "cancelled", "canceled", "rejected":
		return "failed"
	}
	return "started"
}

// acpToolItem maps a tool call to an OItem by its ToolKind.
func acpToolItem(st *acpTool, threadID, runID, cwd string) *OItem {
	it := &OItem{ID: st.itemID, ThreadID: threadID, RunID: runID, Status: acpStatus(st.status), Text: st.title}
	var texts []string
	type diff struct {
		Path    string  `json:"path"`
		OldText *string `json:"oldText"`
		NewText string  `json:"newText"`
	}
	var diffs []diff
	for _, raw := range st.content {
		var c struct {
			Type    string `json:"type"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			diff
		}
		if json.Unmarshal(raw, &c) != nil {
			continue
		}
		switch c.Type {
		case "content":
			if c.Content.Text != "" {
				texts = append(texts, c.Content.Text)
			}
		case "diff":
			diffs = append(diffs, c.diff)
		case "terminal":
			texts = append(texts, "[terminal output]")
		}
	}
	output := strings.Join(texts, "\n")
	if output == "" && len(st.rawOutput) > 0 {
		var ro map[string]any
		if json.Unmarshal(st.rawOutput, &ro) == nil {
			output = firstOf(acpStr(ro["output"]), acpStr(ro["stdout"]), acpStr(ro["content"]))
		}
		if output == "" {
			output = clipJSON(st.rawOutput)
		}
	}
	if len(output) > orchOutputCap {
		output = output[len(output)-orchOutputCap:]
	}
	in := st.rawInput
	switch st.kind {
	case "execute":
		it.Kind = "command"
		it.Command = firstOf(acpStr(in["command"]), acpStr(in["cmd"]), st.title)
		it.Cwd = firstOf(acpStr(in["cwd"]), acpStr(in["workdir"]), cwd)
		it.Output = output
		var ro map[string]any
		if json.Unmarshal(st.rawOutput, &ro) == nil {
			for _, k := range []string{"exitCode", "exit_code", "exit"} {
				if f, ok := ro[k].(float64); ok {
					n := int(f)
					it.ExitCode = &n
					break
				}
			}
			if meta, ok := ro["metadata"].(map[string]any); ok && it.ExitCode == nil {
				if f, ok := meta["exit"].(float64); ok {
					n := int(f)
					it.ExitCode = &n
				}
			}
		}
	case "edit", "delete", "move":
		it.Kind = "fileChange"
		var paths []string
		for _, df := range diffs {
			kind := "update"
			if df.OldText == nil {
				kind = "add"
			}
			old := ""
			if df.OldText != nil {
				old = *df.OldText
			}
			a, dl := lineDiffCounts(old, df.NewText)
			it.Files = append(it.Files, OFile{Path: df.Path, Kind: kind, Add: a, Del: dl})
			paths = append(paths, df.Path)
		}
		if len(it.Files) == 0 {
			kind := map[string]string{"edit": "update", "delete": "delete", "move": "move"}[st.kind]
			locs := st.locations
			if len(locs) == 0 {
				if p := firstOf(acpStr(in["filePath"]), acpStr(in["file_path"]), acpStr(in["path"])); p != "" {
					locs = []string{p}
				}
			}
			for _, p := range locs {
				it.Files = append(it.Files, OFile{Path: p, Kind: kind})
				paths = append(paths, p)
			}
		}
		if len(paths) > 0 {
			it.Text = strings.Join(paths, "\n")
		}
		if it.Status == "failed" {
			it.Output = output
		}
	case "fetch":
		it.Kind = "web"
		it.Text = firstOf(acpStr(in["url"]), acpStr(in["query"]), st.title)
		it.Output = output
	case "search":
		it.Kind = "other"
		if strings.Contains(strings.ToLower(st.title), "web") {
			it.Kind = "web"
		}
		it.Command = st.kind
		it.Output = output
	default:
		it.Kind = "other"
		it.Command = firstOf(st.kind, "tool")
		it.Output = output
	}
	if it.Text == "" {
		it.Text = firstOf(st.title, st.kind, "tool call")
	}
	return it
}
