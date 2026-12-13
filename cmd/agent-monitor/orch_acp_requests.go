package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ── agent requests ──

func (d *acpDriver) onRequest(c *codexConn, id json.RawMessage, method string, params json.RawMessage) {
	d.touch()
	switch method {
	case "session/request_permission":
		go d.handlePermission(c, id, params)
	case "cursor/create_plan":
		go d.handleCreatePlan(c, id, params)
	case "cursor/ask_question":
		go d.handleAskQuestion(c, id, params)
	case "fs/read_text_file":
		go d.handleRead(c, id, params)
	case "fs/write_text_file":
		go d.handleWrite(c, id, params)
	default:
		_ = c.respondError(id, -32601, "agent-monitor does not support "+method)
	}
}

// workspaceRoots are the folders a driven ACP agent may read and write, each also in its resolved form.
func workspaceRoots(th *OThread) []string {
	roots := []string{th.Cwd}
	if th.Worktree != nil && !th.Worktree.Removed && th.Worktree.Path != "" {
		roots = append(roots, th.Worktree.Path)
	}
	var out []string
	for _, r := range roots {
		out = append(out, filepath.Clean(r))
		if real, err := filepath.EvalSymlinks(r); err == nil && filepath.Clean(real) != filepath.Clean(r) {
			out = append(out, filepath.Clean(real))
		}
	}
	return out
}

// openWorkspace opens the workspace root that lexically holds path, with path relative to it.
// Every read and write goes through the *os.Root, which refuses symlinks and races that leave it.
func openWorkspace(th *OThread, path string) (*os.Root, string, error) {
	if !filepath.IsAbs(path) {
		return nil, "", errOutsideWorkspace
	}
	p := filepath.Clean(path)
	for _, root := range workspaceRoots(th) {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		r, err := os.OpenRoot(root)
		if err != nil {
			return nil, "", err
		}
		return r, rel, nil
	}
	return nil, "", errOutsideWorkspace
}

var errOutsideWorkspace = errors.New("outside the thread workspace")

// insideWorkspace reports whether path stays inside the thread cwd or worktree, symlinks included.
func insideWorkspace(th *OThread, path string) (string, bool) {
	r, rel, err := openWorkspace(th, path)
	if err != nil {
		return "", false
	}
	defer r.Close()
	if _, err := r.Stat(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if dir := filepath.Dir(rel); dir != "." {
		if _, err := r.Stat(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false
		}
	}
	return filepath.Join(r.Name(), rel), true
}

const (
	acpErrDenied   = -32000
	acpErrNotFound = -32002
	acpErrParams   = -32602
)

func (d *acpDriver) handleRead(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Path  string `json:"path"`
		Line  *int   `json:"line"`
		Limit *int   `json:"limit"`
	}
	if json.Unmarshal(params, &p) != nil || p.Path == "" {
		_ = c.respondError(id, acpErrParams, "path is required")
		return
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		_ = c.respondError(id, acpErrDenied, "thread not found")
		return
	}
	root, rel, err := openWorkspace(th, p.Path)
	if err != nil {
		_ = c.respondError(id, acpErrDenied, "agent-monitor: "+p.Path+" is outside the thread workspace "+th.Cwd)
		return
	}
	defer root.Close()
	// O_NONBLOCK keeps a FIFO from blocking the open; only regular files are read.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		code := int64(acpErrDenied)
		if errors.Is(err, fs.ErrNotExist) {
			code = acpErrNotFound
		}
		_ = c.respondError(id, code, err.Error())
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = c.respondError(id, acpErrDenied, "agent-monitor: "+p.Path+" is not a regular file")
		return
	}
	buf := make([]byte, acpReadCap+1)
	n, _ := readFull(f, buf)
	if n > acpReadCap {
		_ = c.respondError(id, acpErrDenied, fmt.Sprintf("file is larger than %d bytes", acpReadCap))
		return
	}
	text := string(buf[:n])
	if p.Line != nil || p.Limit != nil {
		lines := strings.SplitAfter(text, "\n")
		start := 0
		if p.Line != nil && *p.Line > 1 {
			start = min(*p.Line-1, len(lines))
		}
		end := len(lines)
		if p.Limit != nil && *p.Limit >= 0 {
			end = min(start+*p.Limit, len(lines))
		}
		text = strings.Join(lines[start:end], "")
	}
	_ = c.respond(id, map[string]any{"content": text})
}

func readFull(f *os.File, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := f.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (d *acpDriver) newApproval(th *OThread, tool string, input map[string]any) *Approval {
	a := buildApproval(hookCodex, hookPayload{SessionID: th.NativeID, Cwd: th.Cwd, ToolName: tool, ToolInput: input})
	a.Agent, a.SessionID = th.Agent, th.Agent+":"+th.NativeID
	return a
}

// autoAllowed records an approval that acceptEdits answered without the user.
func (d *acpDriver) autoAllowed(a *Approval) {
	if d.m.approvals == nil {
		return
	}
	a.DrivenID, a.RootID = d.id, d.m.store.RootOf(d.id)
	a.State, a.DecidedBy = "auto-allowed", "acceptEdits"
	d.m.approvals.recordFinal(a)
}

// await registers the approval as a wait of the active run; canceled means the run ended first.
func (d *acpDriver) await(a *Approval, itemID, kind string) (approvalDecision, string) {
	d.mu.Lock()
	runID := d.runID
	ctx, cancel := context.WithCancel(context.Background())
	key := a.ID
	d.waits[key] = &orchWait{cancel: cancel, runID: runID}
	d.mu.Unlock()
	defer func() {
		cancel()
		d.mu.Lock()
		delete(d.waits, key)
		d.mu.Unlock()
	}()
	return d.awaitApproval(ctx, a, runID, itemID, kind, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.runID != ""
	})
}

func (d *acpDriver) handleWrite(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if json.Unmarshal(params, &p) != nil || p.Path == "" {
		_ = c.respondError(id, acpErrParams, "path is required")
		return
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		_ = c.respondError(id, acpErrDenied, "thread not found")
		return
	}
	if _, ok := insideWorkspace(th, p.Path); !ok {
		_ = c.respondError(id, acpErrDenied, "agent-monitor: "+p.Path+" is outside the thread workspace "+th.Cwd)
		return
	}
	if threadReadOnly(th) {
		_ = c.respondError(id, acpErrDenied, "agent-monitor: this thread is read-only")
		return
	}
	root, rel, err := openWorkspace(th, p.Path)
	if err != nil {
		_ = c.respondError(id, acpErrDenied, "agent-monitor: "+p.Path+" is outside the thread workspace "+th.Cwd)
		return
	}
	defer root.Close()
	old, _ := root.ReadFile(rel)
	a, dl := lineDiffCounts(string(old), p.Content)
	input := map[string]any{"file_path": p.Path, "content": clipString(p.Content, 4000), "add": a, "del": dl}
	appr := d.newApproval(th, "Write", input)
	if th.PermissionMode == "acceptEdits" {
		if d.m.approvals != nil {
			if dec := d.m.approvals.denyDecision(appr); dec != nil {
				_ = c.respondError(id, acpErrDenied, "agent-monitor: write denied: "+dec.Message)
				return
			}
		}
		d.autoAllowed(appr)
	} else {
		dec, outcome := d.await(appr, "", "fileChange")
		if outcome == "canceled" {
			_ = c.respondError(id, acpErrDenied, "agent-monitor: the turn was cancelled")
			return
		}
		if dec.Behavior != "allow" {
			_ = c.respondError(id, acpErrDenied, "agent-monitor: write denied: "+firstOf(dec.Message, "denied by the user"))
			return
		}
	}
	// The write resolves rel inside the root again, so a symlink swapped in during the approval cannot leave it.
	mode := os.FileMode(0o644)
	if st, err := root.Stat(rel); err == nil {
		mode = st.Mode().Perm()
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			_ = c.respondError(id, acpErrDenied, err.Error())
			return
		}
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NONBLOCK, mode)
	if err == nil {
		if st, serr := f.Stat(); serr != nil || !st.Mode().IsRegular() {
			err = errors.New(p.Path + " is not a regular file")
		} else {
			_, err = f.WriteString(p.Content)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = c.respondError(id, acpErrDenied, err.Error())
		return
	}
	_ = c.respond(id, map[string]any{})
}

func pickOption(opts []acpPermOption, kinds ...string) string {
	for _, k := range kinds {
		for _, o := range opts {
			if o.Kind == k {
				return o.OptionID
			}
		}
	}
	return ""
}

// acpChoice maps a decision to an offered option: allow → allow_once, Always → allow_always, deny → reject_once.
func acpChoice(a *Approval, opts []acpPermOption, dec approvalDecision) string {
	if dec.OptionID != "" {
		for _, o := range opts {
			if o.OptionID == dec.OptionID {
				if o.Kind == "allow_always" && !a.AlwaysOK {
					if id := pickOption(opts, "allow_once"); id != "" {
						return id
					}
				}
				return o.OptionID
			}
		}
	}
	if dec.Behavior == "allow" {
		if dec.Always {
			return pickOption(opts, "allow_always", "allow_once")
		}
		return pickOption(opts, "allow_once", "allow_always")
	}
	return pickOption(opts, "reject_once", "reject_always")
}

func acpRequestKind(kind string) string {
	switch kind {
	case "execute":
		return "command"
	case "edit", "delete", "move":
		return "fileChange"
	}
	return "permissions"
}

func (d *acpDriver) handlePermission(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		ToolCall acpToolCall     `json:"toolCall"`
		Options  []acpPermOption `json:"options"`
	}
	respond := func(optionID string) {
		if optionID == "" {
			_ = c.respond(id, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}})
			return
		}
		_ = c.respond(id, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}})
	}
	if json.Unmarshal(params, &p) != nil {
		respond("")
		return
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		respond("")
		return
	}
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	if runID == "" {
		respond("")
		return
	}
	st := &acpTool{title: "tool", status: "pending"}
	itemID := ""
	if p.ToolCall.ToolCallID != "" {
		st = d.toolUpdate(runID, &p.ToolCall)
		itemID = st.itemID
	}
	if hasOption(p.Options, acpAskSkip) {
		d.askQuestion(th, st, itemID, p.Options, respond)
		return
	}
	edits := st.kind == "edit" || st.kind == "delete" || st.kind == "move"
	in := st.rawInput
	if edits && threadReadOnly(th) {
		respond(pickOption(p.Options, "reject_once", "reject_always"))
		return
	}
	if edits && th.PermissionMode == "acceptEdits" {
		// acceptEdits covers edits inside the workspace only, and deny rules still apply.
		paths := append([]string{}, st.locations...)
		if path := firstOf(acpStr(in["filePath"]), acpStr(in["file_path"]), acpStr(in["path"])); path != "" {
			paths = append(paths, path)
		}
		inside := len(paths) > 0
		for _, path := range paths {
			if _, ok := insideWorkspace(th, path); !ok {
				inside = false
			}
		}
		if inside {
			for _, path := range paths {
				a := d.newApproval(th, "Edit", map[string]any{"title": st.title, "file_path": path})
				if d.m.approvals != nil {
					if dec := d.m.approvals.denyDecision(a); dec != nil {
						respond(pickOption(p.Options, "reject_once", "reject_always"))
						return
					}
				}
			}
			d.autoAllowed(d.newApproval(th, "Edit", map[string]any{"title": st.title, "file_path": paths[0]}))
			respond(pickOption(p.Options, "allow_once", "allow_always"))
			return
		}
	}
	input := map[string]any{"title": st.title}
	tool := firstOf(st.title, "tool")
	switch st.kind {
	case "execute":
		tool = "Bash"
		input["command"] = firstOf(acpStr(in["command"]), acpStr(in["cmd"]), st.title)
		input["cwd"] = firstOf(acpStr(in["cwd"]), acpStr(in["workdir"]), th.Cwd)
	case "edit", "delete", "move":
		tool = "Edit"
		path := firstOf(acpStr(in["filePath"]), acpStr(in["file_path"]), acpStr(in["path"]))
		if path == "" && len(st.locations) > 0 {
			path = st.locations[0]
		}
		input["file_path"] = path
	case "fetch":
		tool = "WebFetch"
		input["url"] = firstOf(acpStr(in["url"]), st.title)
	default:
		for k, v := range in {
			input[k] = v
		}
	}
	a := d.newApproval(th, tool, input)
	a.Options = p.Options
	dec, outcome := d.await(a, itemID, acpRequestKind(st.kind))
	if outcome == "canceled" {
		respond("")
		return
	}
	respond(acpChoice(a, p.Options, dec))
}

// checkImages answers 400 unless the agent advertised image prompts; an unknown agent is started once to learn it.
func (d *acpDriver) checkImages() error {
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return err
	}
	ok, known := d.m.agents.imageSupport(th.Agent)
	if !known {
		d.mu.Lock()
		busy := d.runID != "" || d.closing
		d.mu.Unlock()
		if busy {
			return nil // send answers the 409
		}
		if _, _, err := d.ensureProcess(""); err != nil {
			return err
		}
		_ = d.m.store.write(func(t *orchTx) error {
			th, err := t.thread(d.id)
			if err == nil && th.Status == "running" {
				d.mu.Lock()
				idle := d.runID == ""
				d.mu.Unlock()
				if idle {
					th.Status = "idle"
					d.putThreadTx(t, th)
				}
			}
			return nil
		})
		ok, _ = d.m.agents.imageSupport(th.Agent)
	}
	if !ok {
		return orchBadRequest(th.Agent + " does not accept images (promptCapabilities.image is false)")
	}
	return nil
}

const acpAskSkip = "__ask_question_skip__"

func hasOption(opts []acpPermOption, id string) bool {
	for _, o := range opts {
		if o.OptionID == id {
			return true
		}
	}
	return false
}

// askQuestion shows one Cursor AskQuestion request (one question, several options, a skip option) as a Claude-style question card.
func (d *acpDriver) askQuestion(th *OThread, st *acpTool, itemID string, opts []acpPermOption, respond func(string)) {
	qid := firstOf(st.itemID, "q")
	text := st.title
	for _, raw := range st.content {
		var c struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &c) == nil && c.Content.Text != "" {
			text = c.Content.Text
			break
		}
	}
	var choices []any
	labels := map[string]string{}
	for _, o := range opts {
		if o.OptionID != acpAskSkip {
			choices = append(choices, map[string]any{"label": o.Name, "description": ""})
			labels[o.Name] = o.OptionID
		}
	}
	q := map[string]any{"id": qid, "header": "", "question": text, "options": choices, "multiSelect": false}
	a := d.newApproval(th, "AskUserQuestion", map[string]any{"questions": []any{q}})
	dec, outcome := d.await(a, itemID, "question")
	if outcome == "canceled" {
		respond("")
		return
	}
	if dec.Behavior == "allow" {
		ans, ok := dec.Answers[qid]
		if !ok {
			ans, ok = dec.Answers[text]
		}
		if id := labels[ans]; ok && id != "" {
			respond(id)
			return
		}
		if dec.OptionID != "" && hasOption(opts, dec.OptionID) {
			respond(dec.OptionID)
			return
		}
	}
	respond(acpAskSkip)
}

// acpPickIDs maps an answer string (labels joined by ", ") to option ids; text that matches no label is dropped.
func acpPickIDs(ans string, labels map[string]string) []string {
	var ids []string
	rest := ans
	for rest != "" {
		best := ""
		for l := range labels {
			if (rest == l || strings.HasPrefix(rest, l+", ")) && len(l) > len(best) {
				best = l
			}
		}
		if best != "" {
			ids = append(ids, labels[best])
			rest = strings.TrimPrefix(strings.TrimPrefix(rest, best), ", ")
			continue
		}
		_, after, ok := strings.Cut(rest, ", ")
		if !ok {
			break
		}
		rest = after
	}
	return ids
}

// handleAskQuestion answers Cursor's cursor/ask_question extension with one card that holds all the questions.
func (d *acpDriver) handleAskQuestion(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Questions []struct {
			ID      string `json:"id"`
			Prompt  string `json:"prompt"`
			Options []struct {
				ID    string `json:"id"`
				Label string `json:"label"`
			} `json:"options"`
			AllowMultiple bool `json:"allowMultiple"`
		} `json:"questions"`
	}
	reply := func(o map[string]any) { _ = c.respond(id, map[string]any{"outcome": o}) }
	th, err := d.m.store.Thread(d.id)
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	if json.Unmarshal(params, &p) != nil || err != nil || runID == "" || len(p.Questions) == 0 {
		reply(map[string]any{"outcome": "cancelled"})
		return
	}
	var qs []any
	for _, q := range p.Questions {
		var choices []any
		for _, o := range q.Options {
			choices = append(choices, map[string]any{"label": o.Label, "description": ""})
		}
		qs = append(qs, map[string]any{"id": q.ID, "header": "", "question": q.Prompt, "options": choices, "multiSelect": q.AllowMultiple})
	}
	a := d.newApproval(th, "AskUserQuestion", map[string]any{"questions": qs})
	dec, outcome := d.await(a, "", "question")
	if outcome == "canceled" {
		reply(map[string]any{"outcome": "cancelled"})
		return
	}
	if dec.Behavior != "allow" {
		reply(map[string]any{"outcome": "skipped", "reason": firstOf(dec.Message, "User skipped questions")})
		return
	}
	answers := []any{}
	for _, q := range p.Questions {
		ans, ok := dec.Answers[q.ID]
		if !ok {
			ans, ok = dec.Answers[q.Prompt]
		}
		if !ok {
			continue
		}
		labels := map[string]string{}
		for _, o := range q.Options {
			labels[o.Label] = o.ID
		}
		ids := acpPickIDs(ans, labels)
		if !q.AllowMultiple && len(ids) > 1 {
			ids = ids[:1]
		}
		if len(ids) > 0 {
			answers = append(answers, map[string]any{"questionId": q.ID, "selectedOptionIds": ids})
		}
	}
	if len(answers) == 0 {
		reply(map[string]any{"outcome": "skipped", "reason": "User skipped questions"})
		return
	}
	reply(map[string]any{"outcome": "answered", "answers": answers})
}

// handleCreatePlan answers Cursor's cursor/create_plan extension with the user's verdict on a Claude-style plan card.
func (d *acpDriver) handleCreatePlan(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Name     string `json:"name"`
		Overview string `json:"overview"`
		Plan     string `json:"plan"`
		Todos    []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"todos"`
	}
	verdict := func(outcome, reason string) {
		o := map[string]any{"outcome": outcome}
		if reason != "" {
			o["reason"] = reason
		}
		_ = c.respond(id, map[string]any{"outcome": o})
	}
	th, err := d.m.store.Thread(d.id)
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	if json.Unmarshal(params, &p) != nil || err != nil || runID == "" {
		verdict("cancelled", "")
		return
	}
	plan := p.Plan
	if strings.TrimSpace(plan) == "" {
		var b strings.Builder
		b.WriteString(firstOf(p.Name, "Plan"))
		if p.Overview != "" {
			b.WriteString("\n\n" + p.Overview)
		}
		for _, t := range p.Todos {
			b.WriteString("\n- " + t.Content)
		}
		plan = b.String()
	}
	a := d.newApproval(th, "ExitPlanMode", map[string]any{"plan": plan})
	dec, outcome := d.await(a, "", "plan")
	switch {
	case outcome == "canceled":
		verdict("cancelled", "")
	case dec.Behavior == "allow":
		verdict("accepted", "")
	default:
		verdict("rejected", firstOf(dec.Message, "User rejected plan"))
	}
}

// setMode switches the live session to an ACP mode (agent, plan, ask); without a live session it is applied at the next start.
func (d *acpDriver) setMode(mode string) error {
	d.mu.Lock()
	conn, sid, ids := d.conn, d.sessionID, d.modeIDs
	d.mu.Unlock()
	if len(ids) > 0 && !contains(ids, mode) {
		return orchBadRequest("mode must be one of " + strings.Join(ids, ", "))
	}
	if conn != nil && conn.alive() && sid != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := conn.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": mode}); err != nil {
			return orchConflict("mode not set: " + acpErrText(err))
		}
	}
	d.mu.Lock()
	d.wantMode = mode
	d.mu.Unlock()
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		switch {
		case mode == "plan":
			th.PermissionMode = "plan"
		case th.PermissionMode == "plan":
			th.PermissionMode = "manual"
		}
		d.putThreadTx(t, th)
		return nil
	})
}

// setModel switches the live session to another model; without a live session the thread keeps it for the next start.
func (d *acpDriver) setModel(model string) error {
	d.mu.Lock()
	conn, sid := d.conn, d.sessionID
	d.mu.Unlock()
	if conn != nil && conn.alive() && sid != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := conn.call(ctx, "session/set_model", map[string]any{"sessionId": sid, "modelId": model}); err != nil {
			return orchConflict("model not set: " + acpErrText(err))
		}
	}
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.Model = model
		d.putThreadTx(t, th)
		return nil
	})
}
