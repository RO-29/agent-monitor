package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const acpOldCap = 512 << 10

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
	case "cursor/update_todos":
		go d.handleUpdateTodos(c, id, params)
	case "cursor/task":
		go d.handleTask(c, id, params)
	case "cursor/generate_image":
		go d.handleGenerateImage(c, id, params)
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
	for _, dir := range th.AddDirs {
		if dir = strings.TrimSpace(dir); dir != "" {
			roots = append(roots, dir)
		}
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

// autoAllowed records an approval that acceptEdits or auto answered without the user.
func (d *acpDriver) autoAllowed(a *Approval, by string) {
	if d.m.approvals == nil {
		return
	}
	a.DrivenID, a.RootID = d.id, d.m.store.RootOf(d.id)
	a.State, a.DecidedBy = "auto-allowed", firstOf(by, "acceptEdits")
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
	var old []byte
	if rf, rerr := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0); rerr == nil {
		if st, serr := rf.Stat(); serr == nil && st.Mode().IsRegular() {
			old, _ = io.ReadAll(io.LimitReader(rf, acpOldCap))
		}
		_ = rf.Close()
	}
	a, dl := lineDiffCounts(string(old), p.Content)
	input := map[string]any{
		"file_path":  p.Path,
		"content":    clipString(p.Content, 4000),
		"old_string": string(old),
		"new_string": clipString(p.Content, acpOldCap),
		"add":        a,
		"del":        dl,
	}
	appr := d.newApproval(th, "Write", input)
	if th.PermissionMode == "acceptEdits" || th.PermissionMode == "auto" {
		if d.m.approvals != nil {
			if dec := d.m.approvals.denyDecision(appr); dec != nil {
				_ = c.respondError(id, acpErrDenied, "agent-monitor: write denied: "+dec.Message)
				return
			}
		}
		d.autoAllowed(appr, th.PermissionMode)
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

func acpFirstDiff(lists ...[]json.RawMessage) (path, oldText, newText string, ok bool) {
	for _, list := range lists {
		for _, raw := range list {
			var dc struct {
				Type    string  `json:"type"`
				Path    string  `json:"path"`
				OldText *string `json:"oldText"`
				NewText string  `json:"newText"`
			}
			if json.Unmarshal(raw, &dc) == nil && dc.Type == "diff" {
				if dc.OldText != nil {
					oldText = *dc.OldText
				}
				return dc.Path, oldText, dc.NewText, true
			}
		}
	}
	return "", "", "", false
}

func (d *acpDriver) handlePermission(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID string          `json:"sessionId"`
		ToolCall  acpToolCall     `json:"toolCall"`
		Options   []acpPermOption `json:"options"`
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
	sub := d.subagents[p.SessionID]
	var subSessionID, subName, subTask, subAgentID string
	if sub != nil {
		subSessionID, subName, subTask, subAgentID = sub.sessionID, sub.name, sub.task, sub.agentID
	}
	d.mu.Unlock()
	if runID == "" {
		respond("")
		return
	}
	st := &acpTool{title: "tool", status: "pending"}
	itemID := ""
	if p.ToolCall.ToolCallID != "" {
		if sub != nil {
			st = d.childToolUpdate(sub, runID, &p.ToolCall)
		} else {
			st = d.toolUpdate(runID, &p.ToolCall)
		}
		itemID = st.itemID
	}
	if hasOption(p.Options, acpAskSkip) {
		d.askQuestion(th, st, itemID, p.Options, respond)
		return
	}
	diffPath, diffOld, diffNew, diffOK := acpFirstDiff(p.ToolCall.Content, st.content)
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
		if diffOK && diffPath != "" {
			paths = append(paths, diffPath)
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
			d.autoAllowed(d.newApproval(th, "Edit", map[string]any{"title": st.title, "file_path": paths[0]}), "acceptEdits")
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
	if diffOK {
		if st.kind == "" {
			tool = "Edit"
		}
		if diffPath != "" && acpStr(input["file_path"]) == "" {
			input["file_path"] = diffPath
		}
		a, dl := lineDiffCounts(diffOld, diffNew)
		input["old_string"] = clipString(diffOld, acpOldCap)
		input["new_string"] = clipString(diffNew, acpOldCap)
		input["add"], input["del"] = a, dl
	} else if edits {
		oldS := firstOf(acpStr(in["old_string"]), acpStr(in["oldString"]), acpStr(in["oldText"]))
		newS := firstOf(acpStr(in["new_string"]), acpStr(in["newString"]), acpStr(in["newText"]), acpStr(in["content"]))
		if oldS != "" || newS != "" {
			input["old_string"] = clipString(oldS, acpOldCap)
			input["new_string"] = clipString(newS, acpOldCap)
		}
	}
	if sub != nil {
		subMeta := map[string]any{"sessionId": subSessionID}
		if subName != "" {
			subMeta["name"] = subName
			input["subagentName"] = subName
		}
		if subTask != "" {
			clipped := clipString(subTask, 500)
			subMeta["task"] = clipped
			input["subagentTask"] = clipped
		}
		if subAgentID != "" {
			subMeta["agentId"] = subAgentID
		}
		input["subagent"] = subMeta
		input["subagentSessionId"] = subSessionID
	}
	a := d.newApproval(th, tool, input)
	a.Options = p.Options
	if th.PermissionMode == "auto" && !threadReadOnly(th) {
		if d.m.approvals != nil {
			if dec := d.m.approvals.denyDecision(a); dec != nil {
				respond(pickOption(p.Options, "reject_once", "reject_always"))
				return
			}
		}
		d.autoAllowed(a, "auto")
		respond(pickOption(p.Options, "allow_once", "allow_always"))
		return
	}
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

// acpPickIDsAndFreeform splits an answer string into matching option ids and unmatched freeform text.
func acpPickIDsAndFreeform(ans string, labels map[string]string) ([]string, string) {
	var ids []string
	var free []string
	rest := strings.TrimSpace(ans)
	for rest != "" {
		best := ""
		for l := range labels {
			if (rest == l || strings.HasPrefix(rest, l+", ")) && len(l) > len(best) {
				best = l
			}
		}
		if best != "" {
			ids = append(ids, labels[best])
			rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(rest, best), ", "))
			continue
		}
		head, after, ok := strings.Cut(rest, ", ")
		if !ok {
			if s := strings.TrimSpace(rest); s != "" {
				free = append(free, s)
			}
			break
		}
		if s := strings.TrimSpace(head); s != "" {
			free = append(free, s)
		}
		rest = strings.TrimSpace(after)
	}
	return ids, strings.Join(free, ", ")
}

func acpPickIDs(ans string, labels map[string]string) []string {
	ids, _ := acpPickIDsAndFreeform(ans, labels)
	return ids
}

// handleAskQuestion answers Cursor's cursor/ask_question extension with one card that holds all the questions.
func (d *acpDriver) handleAskQuestion(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Questions []struct {
			ID       string `json:"id"`
			Header   string `json:"header"`
			Prompt   string `json:"prompt"`
			Question string `json:"question"`
			Options  []struct {
				ID          string `json:"id"`
				Label       string `json:"label"`
				Description string `json:"description"`
				Preview     string `json:"preview"`
				Markdown    string `json:"markdown"`
			} `json:"options"`
			AllowMultiple bool  `json:"allowMultiple"`
			MultiSelect   bool  `json:"multiSelect"`
			IsOther       *bool `json:"isOther"`
			IsOtherSnake  *bool `json:"is_other"`
			IsSecret      bool  `json:"isSecret"`
			IsSecretSnake bool  `json:"is_secret"`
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
			om := map[string]any{"label": o.Label, "description": o.Description}
			if o.ID != "" {
				om["id"] = o.ID
			}
			if prev := firstOf(o.Preview, o.Markdown); prev != "" {
				om["preview"] = prev
			}
			choices = append(choices, om)
		}
		prompt := firstOf(q.Prompt, q.Question)
		multi := q.AllowMultiple || q.MultiSelect
		qm := map[string]any{"id": q.ID, "header": q.Header, "question": prompt, "options": choices, "multiSelect": multi}
		if q.IsOther != nil {
			qm["isOther"] = *q.IsOther
		} else if q.IsOtherSnake != nil {
			qm["isOther"] = *q.IsOtherSnake
		} else if len(choices) > 0 {
			// Cursor ACP's AskQuestion decoder reads selectedOptionIds only; default isOther off when options exist.
			qm["isOther"] = false
		}
		if q.IsSecret || q.IsSecretSnake {
			qm["isSecret"] = true
		}
		qs = append(qs, qm)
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
	var freeformNotes []string
	for _, q := range p.Questions {
		prompt := firstOf(q.Prompt, q.Question)
		ans, ok := dec.Answers[q.ID]
		if !ok {
			ans, ok = dec.Answers[prompt]
		}
		if !ok || strings.TrimSpace(ans) == "" {
			continue
		}
		labels := map[string]string{}
		for _, o := range q.Options {
			labels[o.Label] = o.ID
		}
		for _, o := range q.Options {
			if o.ID != "" {
				if _, exists := labels[o.ID]; !exists {
					labels[o.ID] = o.ID
				}
			}
		}
		multi := q.AllowMultiple || q.MultiSelect
		var ids []string
		var freeform string
		if !multi {
			trimmed := strings.TrimSpace(ans)
			if oid, matched := labels[trimmed]; matched {
				ids = []string{oid}
			} else {
				freeform = trimmed
			}
		} else {
			ids, freeform = acpPickIDsAndFreeform(ans, labels)
		}
		if freeform != "" {
			freeformNotes = append(freeformNotes, firstOf(q.Header, q.ID, prompt)+": "+freeform)
		}
		// Cursor ACP ignores freeformText and decodes selectedOptionIds only; never send an empty selection as answered.
		if len(ids) == 0 {
			continue
		}
		answers = append(answers, map[string]any{"questionId": q.ID, "selectedOptionIds": ids})
	}
	if len(answers) == 0 {
		reason := "User skipped questions"
		if len(freeformNotes) > 0 {
			reason = strings.Join(freeformNotes, "; ")
		}
		reply(map[string]any{"outcome": "skipped", "reason": reason})
		return
	}
	reply(map[string]any{"outcome": "answered", "answers": answers})
}

// finishItem transitions a started item to its final status and emits item.completed.
func (d *acpDriver) finishItem(id, status string) {
	if id == "" {
		return
	}
	d.m.store.flushDeltas(id)
	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(id)
		if err != nil || it.Status != "started" {
			return nil
		}
		it.Status, it.EndedAt = status, t.now
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

// handleUpdateTodos merges Cursor's cursor/update_todos request into the run's plan item.
func (d *acpDriver) handleUpdateTodos(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		Todos []acpTodo `json:"todos"`
		Merge bool      `json:"merge"`
	}
	if json.Unmarshal(params, &p) != nil {
		_ = c.respondError(id, acpErrParams, "invalid todos payload")
		return
	}
	d.mu.Lock()
	runID := d.runID
	if p.Merge {
		byID := map[string]int{}
		for i, t := range d.todos {
			if t.ID != "" {
				byID[t.ID] = i
			}
		}
		for _, nt := range p.Todos {
			if nt.ID != "" {
				if idx, ok := byID[nt.ID]; ok {
					if nt.Content != "" {
						d.todos[idx].Content = nt.Content
					}
					if nt.Status != "" {
						d.todos[idx].Status = nt.Status
					}
					continue
				}
				byID[nt.ID] = len(d.todos)
			}
			d.todos = append(d.todos, nt)
		}
	} else {
		d.todos = append([]acpTodo(nil), p.Todos...)
	}
	todos := append([]acpTodo(nil), d.todos...)
	if runID != "" && len(todos) > 0 {
		d.sawNonText, d.sawOutput = true, true
	}
	d.mu.Unlock()
	if runID != "" && len(todos) > 0 {
		var b strings.Builder
		for _, td := range todos {
			mark := " "
			switch strings.ToLower(td.Status) {
			case "completed":
				mark = "x"
			case "in_progress":
				mark = "~"
			case "cancelled", "canceled":
				mark = "-"
			}
			fmt.Fprintf(&b, "- [%s] %s\n", mark, td.Content)
		}
		d.closeChunk()
		d.mu.Lock()
		planID, first := d.planItem, d.planItem == ""
		if first {
			planID = runID + ".plan"
			d.planItem = planID
		}
		d.mu.Unlock()
		_ = d.m.store.write(func(t *orchTx) error {
			it := &OItem{ID: planID, ThreadID: d.id, RunID: runID, Kind: "plan", Status: "completed", Text: strings.TrimRight(b.String(), "\n"), StartedAt: t.now, EndedAt: t.now}
			if prev, err := t.item(planID); err == nil {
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
	_ = c.respond(id, map[string]any{})
}

// acpDecodeSubagentType accepts either a string ("explore") or an object ({"custom":"my-agent"}).
func acpDecodeSubagentType(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, k := range []string{"custom", "type", "name", "id"} {
			if v := strings.TrimSpace(acpStr(obj[k])); v != "" {
				return v
			}
		}
		for k, v := range obj {
			if s := strings.TrimSpace(acpStr(v)); s != "" {
				return s
			}
			if strings.TrimSpace(k) != "" {
				return strings.TrimSpace(k)
			}
		}
	}
	return ""
}

func acpSameOriginSession(sub *acpSubagent, originSession, rootSession string, isChild bool) bool {
	if isChild {
		return sub.parentSessionID == originSession
	}
	if sub.parentItemID != "" {
		return false
	}
	if originSession == "" {
		return sub.parentSessionID == "" || sub.parentSessionID == rootSession
	}
	return sub.parentSessionID == "" || sub.parentSessionID == originSession || sub.parentSessionID == rootSession
}

// handleTask records Cursor's cursor/task subagent notification without blocking or rejecting.
func (d *acpDriver) handleTask(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		SessionID    string          `json:"sessionId"`
		ToolCallID   string          `json:"toolCallId"`
		Description  string          `json:"description"`
		Prompt       string          `json:"prompt"`
		SubagentType json.RawMessage `json:"subagentType"`
		SubTypeSnake json.RawMessage `json:"subagent_type"`
		Model        string          `json:"model"`
		Readonly     bool            `json:"readonly"`
		Status       string          `json:"status"`
		Result       string          `json:"result"`
		Options      []acpPermOption `json:"options"`
	}
	if json.Unmarshal(params, &p) != nil {
		_ = c.respondError(id, acpErrParams, "invalid task payload")
		return
	}
	subType := firstOf(acpDecodeSubagentType(p.SubagentType), acpDecodeSubagentType(p.SubTypeSnake))
	if _, err := d.m.store.Thread(d.id); err != nil {
		_ = c.respondError(id, acpErrDenied, "thread not found")
		return
	}
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	itemID := ""
	if runID != "" {
		tcID := firstOf(strings.TrimSpace(p.ToolCallID), orchID("tk_"))
		originSession := strings.TrimSpace(p.SessionID)
		st := acpStatus(p.Status)
		if p.Status == "" && p.Result != "" {
			st = "completed"
		}
		d.mu.Lock()
		d.sawNonText, d.sawOutput = true, true
		rootSession := d.sessionID
		var originSub *acpSubagent
		if originSession != "" && d.subagents != nil {
			originSub = d.subagents[originSession]
		}
		isChild := originSub != nil || (originSession != "" && rootSession != "" && originSession != rootSession)
		itemID = acpTaskItemID(runID, originSession, tcID, isChild)
		var matched *acpSubagent
		for _, sub := range d.subagents {
			if sub.itemID == itemID || (strings.TrimSpace(p.ToolCallID) != "" && sub.toolCallID == strings.TrimSpace(p.ToolCallID) && acpSameOriginSession(sub, originSession, rootSession, isChild)) {
				matched = sub
				break
			}
		}
		parentItemID, subBuf := "", ""
		if originSub != nil {
			parentItemID = originSub.itemID
		}
		if matched != nil {
			parentItemID = firstOf(matched.parentItemID, parentItemID)
			subBuf = strings.TrimSpace(matched.text.String())
			if st != "started" {
				matched.state = st
			}
		}
		d.mu.Unlock()
		if matched == nil && !isChild {
			d.closeChunk()
		}
		if st != "started" {
			d.m.store.flushDeltas(itemID)
		}
		label := firstOf(p.Description, clipString(p.Prompt, 200), "Subagent task")
		if subType != "" {
			label = subType + ": " + label
		}
		kind := "other"
		if matched != nil {
			kind = "task"
		}
		out := clipString(p.Result, orchOutputCap)
		if out == "" && subBuf != "" {
			out = clipString(subBuf, orchOutputCap)
		}
		_ = d.m.store.write(func(t *orchTx) error {
			it := &OItem{
				ID: itemID, ThreadID: d.id, RunID: runID, ParentID: parentItemID, Kind: kind, Command: "Task",
				Status: st, Text: label, Output: out, StartedAt: t.now,
			}
			prev, perr := t.item(itemID)
			isNew := perr != nil
			if !isNew {
				it.StartedAt = prev.StartedAt
				if prev.Kind == "task" {
					it.Kind = "task"
				}
				if prev.ParentID != "" && prev.ParentID != it.ID && it.ParentID == "" {
					it.ParentID = prev.ParentID
				}
				if p.Description == "" && p.Prompt == "" && prev.Text != "" {
					it.Text = prev.Text
				}
				if p.Result == "" && prev.Output != "" {
					it.Output = prev.Output
				}
			}
			if it.ParentID == it.ID {
				it.ParentID = ""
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
	}
	// cursor/task is a non-blocking telemetry notification; never gate or reject it.
	_ = c.respond(id, map[string]any{"outcome": map[string]any{"outcome": "accepted"}})
}

// handleGenerateImage records Cursor's post-completion cursor/generate_image notification cleanly.
func (d *acpDriver) handleGenerateImage(c *codexConn, id json.RawMessage, params json.RawMessage) {
	var p struct {
		ToolCallID          string   `json:"toolCallId"`
		Description         string   `json:"description"`
		Prompt              string   `json:"prompt"`
		FilePath            string   `json:"filePath"`
		Filename            string   `json:"filename"`
		Path                string   `json:"path"`
		ReferenceImagePaths []string `json:"referenceImagePaths"`
	}
	if json.Unmarshal(params, &p) != nil {
		_ = c.respondError(id, acpErrParams, "invalid generate_image payload")
		return
	}
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	if runID != "" {
		d.mu.Lock()
		d.sawNonText, d.sawOutput = true, true
		d.mu.Unlock()
		d.closeChunk()
		target := firstOf(p.FilePath, p.Path, p.Filename)
		label := firstOf(p.Description, p.Prompt, target, "GenerateImage")
		itemID := runID + ".img." + firstOf(p.ToolCallID, orchID("gi_"))
		var files []OFile
		if target != "" {
			files = []OFile{{Path: target, Kind: "add"}}
		}
		_ = d.m.store.write(func(t *orchTx) error {
			it := &OItem{ID: itemID, ThreadID: d.id, RunID: runID, Kind: "other", Command: "GenerateImage", Status: "completed", Text: clipString(label, 400), Output: target, Files: files, StartedAt: t.now, EndedAt: t.now}
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.completed", map[string]any{"item": it})
			return nil
		})
	}
	_ = c.respond(id, map[string]any{})
}

// handleCreatePlan answers Cursor's cursor/create_plan extension with the user's verdict on a Claude-style plan card.
func (d *acpDriver) handleCreatePlan(c *codexConn, id json.RawMessage, params json.RawMessage) {
	type planTodo struct {
		Content string `json:"content"`
		Status  string `json:"status,omitempty"`
	}
	type planPhase struct {
		Name  string     `json:"name"`
		Todos []planTodo `json:"todos,omitempty"`
	}
	var p struct {
		Name                string      `json:"name"`
		Overview            string      `json:"overview"`
		Plan                string      `json:"plan"`
		PlanURI             string      `json:"planUri"`
		PlanURISnake        string      `json:"plan_uri"`
		PlanFilePath        string      `json:"planFilePath"`
		PlanFilePathSnake   string      `json:"plan_file_path"`
		IsProject           bool        `json:"isProject"`
		IsProjectSnake      bool        `json:"is_project"`
		AllowedPrompts      []any       `json:"allowedPrompts"`
		AllowedPromptsSnake []any       `json:"allowed_prompts"`
		PlanOptions         []any       `json:"planOptions"`
		Todos               []planTodo  `json:"todos"`
		Phases              []planPhase `json:"phases"`
	}
	verdict := func(outcome, reason, planURI string) {
		o := map[string]any{"outcome": outcome}
		if reason != "" {
			o["reason"] = reason
		}
		if outcome == "accepted" && planURI != "" {
			o["planUri"] = planURI
		}
		_ = c.respond(id, map[string]any{"outcome": o})
	}
	th, err := d.m.store.Thread(d.id)
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	if json.Unmarshal(params, &p) != nil || err != nil || runID == "" {
		verdict("cancelled", "", "")
		return
	}
	isProject := p.IsProject || p.IsProjectSnake
	planPath := firstOf(strings.TrimSpace(p.PlanFilePath), strings.TrimSpace(p.PlanFilePathSnake))
	planURI := firstOf(strings.TrimSpace(p.PlanURI), strings.TrimSpace(p.PlanURISnake))
	if planURI == "" && planPath != "" && filepath.IsAbs(planPath) {
		planURI = "file://" + planPath
	}
	plan := p.Plan
	if strings.TrimSpace(plan) == "" && planPath != "" {
		plan = readSafePlanFile(planPath, th.Cwd)
	}
	if strings.TrimSpace(plan) == "" {
		var b strings.Builder
		b.WriteString(firstOf(p.Name, "Plan"))
		if isProject {
			b.WriteString(" (project)")
		}
		if p.Overview != "" {
			b.WriteString("\n\n" + p.Overview)
		}
		for _, ph := range p.Phases {
			if ph.Name != "" {
				b.WriteString("\n\n### " + ph.Name)
			}
			for _, t := range ph.Todos {
				b.WriteString("\n- " + t.Content)
			}
		}
		for _, t := range p.Todos {
			b.WriteString("\n- " + t.Content)
		}
		plan = b.String()
	} else if len(p.Phases) > 0 && !strings.Contains(plan, p.Phases[0].Name) {
		var b strings.Builder
		b.WriteString(strings.TrimRight(plan, "\n"))
		for _, ph := range p.Phases {
			if ph.Name != "" {
				b.WriteString("\n\n### " + ph.Name)
			}
			for _, t := range ph.Todos {
				b.WriteString("\n- " + t.Content)
			}
		}
		plan = b.String()
	}
	input := map[string]any{"plan": plan}
	if isProject {
		input["isProject"] = true
	}
	if len(p.Phases) > 0 {
		phasesOut := make([]map[string]any, 0, len(p.Phases))
		for _, ph := range p.Phases {
			todosOut := make([]map[string]any, 0, len(ph.Todos))
			for _, t := range ph.Todos {
				m := map[string]any{"content": t.Content}
				if t.Status != "" {
					m["status"] = t.Status
				}
				todosOut = append(todosOut, m)
			}
			phasesOut = append(phasesOut, map[string]any{"name": ph.Name, "todos": todosOut})
		}
		input["phases"] = phasesOut
	}
	if planURI != "" {
		input["planUri"] = planURI
	}
	if len(p.AllowedPrompts) > 0 {
		input["allowedPrompts"] = p.AllowedPrompts
	} else if len(p.AllowedPromptsSnake) > 0 {
		input["allowedPrompts"] = p.AllowedPromptsSnake
	}
	if len(p.PlanOptions) > 0 {
		input["planOptions"] = p.PlanOptions
	}
	a := d.newApproval(th, "ExitPlanMode", input)
	dec, outcome := d.await(a, "", "plan")
	switch {
	case outcome == "canceled":
		verdict("cancelled", "", "")
	case dec.Behavior == "allow":
		if dec.UpdatedInput != nil {
			if u := strings.TrimSpace(str(dec.UpdatedInput["planUri"])); u != "" {
				planURI = u
			}
		}
		if !threadReadOnly(th) && (dec.PlanMode == "manual" || dec.PlanMode == "acceptEdits" || dec.PlanMode == "auto") {
			_ = d.m.store.write(func(t *orchTx) error {
				cur, err := t.thread(d.id)
				if err != nil {
					return err
				}
				if cur.PermissionMode != dec.PlanMode {
					cur.PermissionMode = dec.PlanMode
					d.putThreadTx(t, cur)
				}
				return nil
			})
		}
		verdict("accepted", "", planURI)
	default:
		verdict("rejected", firstOf(dec.Message, "User rejected plan"), "")
	}
}

// SetMode switches the live session to an ACP mode (agent, plan, ask) or permission mode; without a live session it applies at next start.
func (d *acpDriver) SetMode(mode string) error {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return orchBadRequest("mode is required")
	}
	d.mu.Lock()
	conn, sid, ids := d.conn, d.sessionID, d.modeIDs
	d.mu.Unlock()
	wire, ok := acpSessionModeID(mode, ids)
	if !ok {
		if len(ids) > 0 {
			return orchBadRequest("mode must be one of " + strings.Join(ids, ", "))
		}
		return orchBadRequest("unsupported ACP mode: " + mode)
	}
	if conn != nil && conn.alive() && sid != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := conn.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": wire}); err != nil {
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
		switch mode {
		case "manual", "acceptEdits", "plan", "ask", "auto":
			th.PermissionMode = mode
		case "agent", "build", "default":
			if th.PermissionMode == "plan" || th.PermissionMode == "ask" {
				th.PermissionMode = "manual"
			}
		default:
			if wire == "plan" {
				th.PermissionMode = "plan"
			} else if th.PermissionMode == "plan" {
				th.PermissionMode = "manual"
			}
		}
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *acpDriver) setMode(mode string) error { return d.SetMode(mode) }

// SetModel switches the live session via session/set_config_option("model") with session/set_model fallback.
func (d *acpDriver) SetModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return orchBadRequest("model is required")
	}
	d.mu.Lock()
	conn, sid := d.conn, d.sessionID
	d.mu.Unlock()
	if conn != nil && conn.alive() && sid != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		wireID := d.resolveConfigID("model")
		res, cfgErr := conn.call(ctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": wireID, "value": model})
		if cfgErr == nil {
			d.applySetConfigResponse(res, wireID, "model", model)
		} else if _, err := conn.call(ctx, "session/set_model", map[string]any{"sessionId": sid, "modelId": model}); err != nil {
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

func (d *acpDriver) setModel(model string) error { return d.SetModel(model) }

func (d *acpDriver) resolveConfigID(configID string) string {
	want := strings.ToLower(strings.TrimSpace(configID))
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, opt := range d.configOptions {
		if strings.ToLower(opt.ID) == want || strings.ToLower(opt.Category) == want {
			return opt.ID
		}
	}
	if want == "effort" {
		for _, opt := range d.configOptions {
			id := strings.ToLower(opt.ID)
			cat := strings.ToLower(opt.Category)
			if id == "thought_level" || id == "reasoning_effort" || cat == "thought_level" || cat == "reasoning_effort" {
				return opt.ID
			}
		}
	}
	return configID
}

func (d *acpDriver) storeConfigValue(wireID, category, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wantConfig == nil {
		d.wantConfig = map[string]string{}
	}
	d.wantConfig[wireID] = value
	for i := range d.configOptions {
		if d.configOptions[i].ID == wireID {
			d.configOptions[i].CurrentValue = value
			return
		}
	}
	d.configOptions = append(d.configOptions, acpConfigOption{ID: wireID, Category: category, CurrentValue: value})
}

// applySetConfigResponse replaces cached configOptions when returned by session/set_config_option.
func (d *acpDriver) applySetConfigResponse(raw json.RawMessage, wireID, category, value string) {
	var resp struct {
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &resp) == nil && len(resp.ConfigOptions) > 0 {
		d.mu.Lock()
		if d.wantConfig == nil {
			d.wantConfig = map[string]string{}
		}
		d.wantConfig[wireID] = value
		d.configOptions = append([]acpConfigOption(nil), resp.ConfigOptions...)
		d.mu.Unlock()
		return
	}
	d.storeConfigValue(wireID, category, value)
}

// SetConfigOption calls session/set_config_option when live and refreshes cached configOptions.
func (d *acpDriver) SetConfigOption(configID, value string) error {
	configID = strings.TrimSpace(configID)
	value = strings.TrimSpace(value)
	if configID == "" || value == "" {
		return orchBadRequest("configId and value are required")
	}
	wireID := d.resolveConfigID(configID)
	d.mu.Lock()
	conn, sid := d.conn, d.sessionID
	d.mu.Unlock()
	if conn != nil && conn.alive() && sid != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		res, err := conn.call(ctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": wireID, "value": value})
		if err != nil {
			return orchConflict("config option not set: " + acpErrText(err))
		}
		d.applySetConfigResponse(res, wireID, configID, value)
		return nil
	}
	d.storeConfigValue(wireID, configID, value)
	return nil
}

// acpModelConfigOptions returns model_config (context, fast, maxMode) and thought_level options.
func (d *acpDriver) acpModelConfigOptions() []acpConfigOption {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []acpConfigOption
	for _, opt := range d.configOptions {
		id := strings.ToLower(strings.TrimSpace(opt.ID))
		cat := strings.ToLower(strings.TrimSpace(opt.Category))
		if cat == "model_config" || cat == "thought_level" || cat == "reasoning_effort" || cat == "effort" ||
			id == "context" || id == "fast" || id == "maxmode" || id == "max_mode" || id == "thought_level" || id == "effort" || id == "reasoning_effort" {
			out = append(out, opt)
		}
	}
	return out
}

func acpConfigChoiceValues(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var strs []string
	if json.Unmarshal(raw, &strs) == nil {
		return strs
	}
	var objs []struct {
		Value   string `json:"value"`
		ID      string `json:"id"`
		Options []struct {
			Value string `json:"value"`
			ID    string `json:"id"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &objs) != nil {
		return nil
	}
	var out []string
	for _, o := range objs {
		if v := firstOf(o.Value, o.ID); v != "" {
			out = append(out, v)
		}
		for _, nested := range o.Options {
			if v := firstOf(nested.Value, nested.ID); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

func (d *acpDriver) acpEffortConfig() (current string, options []string, supported bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, opt := range d.configOptions {
		id := strings.ToLower(opt.ID)
		cat := strings.ToLower(opt.Category)
		if id == "effort" || cat == "effort" || id == "thought_level" || id == "reasoning_effort" || cat == "thought_level" || cat == "reasoning_effort" {
			return firstOf(opt.CurrentValue, opt.Value), acpConfigChoiceValues(opt.Options), true
		}
	}
	if v := d.wantConfig["effort"]; v != "" {
		return v, nil, true
	}
	return "", nil, false
}
