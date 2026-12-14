package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// ── driver: one driven thread ──

type orchWait struct {
	cancel context.CancelFunc
	runID  string
}

type codexDriver struct {
	orchBase

	opMu sync.Mutex // serializes process start

	mu          sync.Mutex
	conn        *codexConn
	starting    *codexConn // process in its handshake; close kills it
	startCancel context.CancelFunc
	nativeID    string
	runID       string
	turnID      string
	turnRuns    map[string]string
	fileChanges map[string][]codexFileChange
	closing     bool
	lastTotal   *OUsage
	runBase        *OUsage
	runErr         bool
	waits          map[string]*orchWait
	effort         string
	pendingModel   string
	pendingEffort  string
	pendingMode    bool
	pendingAppr    string
	pendingSandbox string
	pendingCollab  string
}

func (d *codexDriver) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d.m.rpcTimeout)
}

// send starts a turn, or steers the running one.
func (d *codexDriver) send(text string, imgs []orchImage) (string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" {
		runID, turnID, conn, native := d.runID, d.turnID, d.conn, d.nativeID
		d.mu.Unlock()
		if turnID == "" || conn == nil {
			return "", orchConflict("turn is starting; try again in a moment")
		}
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := conn.call(ctx, "turn/steer", map[string]any{"threadId": native, "expectedTurnId": turnID, "input": codexInput(text, imgs)}); err != nil {
			return "", orchConflict("steer failed: " + err.Error())
		}
		d.addUserItem(runID, text, imgs)
		return "steer", nil
	}
	runID := orchID("or_")
	d.runID, d.turnID, d.runErr, d.runBase = runID, "", false, d.lastTotal
	d.mu.Unlock()

	err := d.beginRun(runID, text, imgs)
	if err != nil {
		d.mu.Lock()
		d.runID = ""
		d.mu.Unlock()
		return "", err
	}
	go d.runTurn(runID, text, imgs)
	return "turn", nil
}

func (d *codexDriver) runTurn(runID, text string, imgs []orchImage) {
	startCtx, startCancel := context.WithCancel(context.Background())
	d.mu.Lock()
	if d.runID != runID || d.closing {
		d.mu.Unlock()
		startCancel()
		return
	}
	d.startCancel = startCancel
	d.mu.Unlock()
	defer func() {
		startCancel()
		d.mu.Lock()
		if d.runID == runID {
			d.startCancel = nil
		}
		d.mu.Unlock()
	}()

	conn, native, err := d.ensureProcess(startCtx)
	if err != nil {
		if startCtx.Err() != nil {
			return
		}
		d.failRun(runID, err.Error(), true)
		return
	}
	th, _ := d.m.store.Thread(d.id)
	d.mu.Lock()
	mine := d.runID == runID && !d.closing
	turnParams := map[string]any{"threadId": native, "input": codexInput(text, imgs)}
	if d.pendingModel != "" {
		turnParams["model"] = d.pendingModel
	}
	if d.pendingEffort != "" {
		turnParams["effort"] = d.pendingEffort
	}
	if d.pendingMode {
		cwd, curModel := "", ""
		if th != nil {
			cwd, curModel = th.Cwd, th.Model
		}
		if d.pendingAppr != "" {
			turnParams["approvalPolicy"] = d.pendingAppr
		}
		if sp := codexSandboxPolicyValue(d.pendingSandbox, cwd); sp != nil {
			turnParams["sandboxPolicy"] = sp
		}
		if cm := codexBuildCollabMode(d.pendingCollab, firstOf(d.pendingModel, curModel), firstOf(d.pendingEffort, d.effort)); cm != nil {
			turnParams["collaborationMode"] = cm
		}
	}
	d.mu.Unlock()
	if !mine {
		return // closed or ended while the process started: never send the prompt
	}
	ctx, cancel := context.WithTimeout(startCtx, d.m.rpcTimeout)
	defer cancel()
	res, err := conn.call(ctx, "turn/start", turnParams)
	if startCtx.Err() != nil {
		return
	}
	if errors.Is(err, errCodexExited) {
		return // the exit handler records the failure with stderr
	}
	if err != nil {
		d.failRun(runID, "turn/start failed: "+err.Error(), false)
		return
	}
	var r struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Turn.ID == "" {
		return
	}
	d.mu.Lock()
	d.turnRuns[r.Turn.ID] = runID
	if d.runID == runID && d.turnID == "" {
		d.turnID = r.Turn.ID
	}
	d.mu.Unlock()
	_ = d.m.store.write(func(t *orchTx) error {
		run, err := t.run(runID)
		if err != nil || run.TurnID != "" {
			return nil
		}
		run.TurnID = r.Turn.ID
		return t.putRun(run)
	})
}

// failRun ends a run that never got going; threadErr also puts the thread in error.
func (d *codexDriver) failRun(runID, msg string, threadErr bool) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	d.runID, d.turnID = "", ""
	d.mu.Unlock()
	d.writeRunFailure(runID, msg, threadErr)
}

// ensureProcess spawns codex app-server, runs the handshake and starts or resumes the native thread.
func (d *codexDriver) ensureProcess(parentCtx context.Context) (*codexConn, string, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, "", errOrchClosed
	}
	if parentCtx.Err() != nil {
		d.mu.Unlock()
		return nil, "", parentCtx.Err()
	}
	if d.conn != nil && d.conn.alive() {
		c, n := d.conn, d.nativeID
		d.mu.Unlock()
		return c, n, nil
	}
	d.mu.Unlock()

	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return nil, "", err
	}
	cmd := d.m.command(th, d.m.codexMCPArgs(th))
	cmd.Dir = th.Cwd
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN="+d.id)
	cmd.Env = append(cmd.Env, d.m.orchProcEnv(th)...)
	conn, err := startCodexConn(cmd, codexHandlers{notify: d.onNotify, request: d.onRequest, exit: d.onExit, trace: d.m.trace})
	if err != nil {
		return nil, "", fmt.Errorf("start codex app-server: %w", err)
	}
	fail := func(err error) (*codexConn, string, error) {
		d.mu.Lock()
		if d.starting == conn {
			d.starting = nil
		}
		d.mu.Unlock()
		go conn.kill()
		<-conn.done
		if errors.Is(err, errCodexExited) {
			return nil, "", errors.New(conn.exitSummary())
		}
		return nil, "", err
	}
	d.mu.Lock()
	closing := d.closing
	d.starting = conn
	d.mu.Unlock()
	if closing {
		return fail(errOrchClosed)
	}
	ctx, cancel := context.WithTimeout(parentCtx, d.m.rpcTimeout)
	defer cancel()
	if _, err := conn.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "agent-monitor", "title": "agent-monitor", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		return fail(err)
	}
	if err := conn.notify("initialized", nil); err != nil {
		return fail(err)
	}
	params := map[string]any{"cwd": th.Cwd, "sandbox": th.Sandbox, "approvalPolicy": firstOf(th.ApprovalPolicy, "on-request")}
	if th.Model != "" {
		params["model"] = th.Model
	}
	d.mu.Lock()
	eff := d.effort
	d.mu.Unlock()
	if eff != "" {
		params["effort"] = eff
	}
	method := "thread/start"
	if th.NativeID != "" {
		method = "thread/resume"
		params["threadId"] = th.NativeID
		params["excludeTurns"] = true
	}
	res, err := conn.call(ctx, method, params)
	if err != nil {
		return fail(err)
	}
	var r struct {
		Model  string `json:"model"`
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(res, &r)
	native := firstOf(r.Thread.ID, th.NativeID)
	if native == "" {
		return fail(fmt.Errorf("%s returned no thread id", method))
	}
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return fail(errOrchClosed)
	}
	d.starting = nil
	d.conn, d.nativeID = conn, native
	d.turnRuns = map[string]string{}
	d.mu.Unlock()
	d.m.setNative(d.id, native)
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.NativeID = native
		if r.Model != "" {
			th.Model = r.Model
		}
		if th.Status == "starting" || th.Status == "error" || th.Status == "idle" {
			th.Status = "running"
		}
		th.UpdatedAt = t.now
		if err := t.putThread(th); err != nil {
			return err
		}
		t.emit(d.id, "thread.updated", map[string]any{"thread": th})
		return nil
	})
	return conn, native, nil
}

func (d *codexDriver) interrupt() error {
	d.mu.Lock()
	conn, turnID, native, runID, starting, startCancel := d.conn, d.turnID, d.nativeID, d.runID, d.starting, d.startCancel
	if conn != nil && turnID != "" {
		d.mu.Unlock()
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := conn.call(ctx, "turn/interrupt", map[string]any{"threadId": native, "turnId": turnID}); err != nil {
			return orchConflict("interrupt failed: " + err.Error())
		}
		return nil
	}
	if runID == "" && starting == nil {
		d.mu.Unlock()
		return orchConflict("no running turn")
	}
	// Clear d.conn too when interrupting an in-flight turn/start so the remote turn cannot keep running.
	d.runID, d.turnID, d.startCancel = "", "", nil
	if conn != nil {
		d.conn = nil
	}
	var waits []*orchWait
	for k, w := range d.waits {
		if w.runID == runID {
			waits = append(waits, w)
			delete(d.waits, k)
		}
	}
	d.mu.Unlock()
	if startCancel != nil {
		startCancel()
	}
	for _, w := range waits {
		w.cancel()
	}
	if conn != nil {
		go conn.kill()
	}
	if starting != nil && starting != conn {
		go starting.kill()
	}
	if runID != "" {
		d.writeRunEnd(runID, "interrupted", "", nil)
	}
	return nil
}

func (d *codexDriver) close() {
	d.mu.Lock()
	d.closing = true
	conn, starting, runID, startCancel := d.conn, d.starting, d.runID, d.startCancel
	d.runID, d.turnID, d.startCancel = "", "", nil
	waits := d.waits
	d.waits = map[string]*orchWait{}
	d.mu.Unlock()
	if startCancel != nil {
		startCancel()
	}
	for _, w := range waits {
		w.cancel()
	}
	d.writeClosed(runID)
	for _, c := range []*codexConn{conn, starting} {
		if c != nil {
			c.kill()
		}
	}
}

func (d *codexDriver) shutdown() {
	d.mu.Lock()
	c, st := d.conn, d.starting
	d.mu.Unlock()
	for _, x := range []*codexConn{c, st} {
		if x != nil {
			x.killFast()
		}
	}
}

// live is true while the process runs a turn for an open thread.
func (d *codexDriver) live() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closing && d.runID != "" && d.conn != nil && d.conn.alive()
}

func (d *codexDriver) procAlive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn != nil && d.conn.alive()
}

// endRunTx sets a run's final status and fails items it left open.
func endRunTx(t *orchTx, threadID, runID, status string) {
	run, err := t.run(runID)
	if err != nil {
		return
	}
	if run.Status == "running" {
		run.Status = status
	}
	run.EndedAt = t.now
	_ = t.putRun(run)
	items, _ := scanJSONRows[OItem](t.tx.Query(`SELECT json FROM items WHERE run_id=? AND json_extract(json,'$.status')='started'`, runID))
	for i := range items {
		it := &items[i]
		it.Status, it.EndedAt = "failed", t.now
		_ = t.putItem(it)
		t.emit(threadID, "item.completed", map[string]any{"item": it})
	}
	t.emit(threadID, "run.ended", map[string]any{"run": run})
}

func (d *codexDriver) onExit(c *codexConn) {
	d.mu.Lock()
	if d.conn != c {
		d.mu.Unlock()
		return
	}
	defer d.m.noteProcEnd(d.id)
	d.conn = nil
	closing, runID := d.closing, d.runID
	d.runID, d.turnID = "", ""
	waits := d.waits
	d.waits = map[string]*orchWait{}
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	if closing || d.m.stopping.Load() {
		return
	}
	d.writeExit(runID, c.exitSummary(), c.exitErr != nil)
}

// runFor maps a codex turn id to its run, adopting an unknown turn into the active run.
func (d *codexDriver) runFor(turnID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r, ok := d.turnRuns[turnID]; ok {
		return r
	}
	if d.runID == "" {
		return ""
	}
	if turnID != "" {
		d.turnRuns[turnID] = d.runID
		if d.turnID == "" {
			d.turnID = turnID
		}
	}
	return d.runID
}

func codexMethodNotFound(err error) bool {
	var re *rpcError
	return errors.As(err, &re) && re.Code == -32601
}

func codexModeSettings(mode string) (approvalPolicy, sandbox, collabMode, permMode string, err error) {
	switch strings.TrimSpace(mode) {
	case "plan":
		return "on-request", "read-only", "plan", "plan", nil
	case "manual", "default", "untrusted":
		return "untrusted", "workspace-write", "default", "manual", nil
	case "acceptEdits", "on-request", "workspace-write", "agent":
		return "on-request", "workspace-write", "default", "acceptEdits", nil
	case "auto", "never", "full-auto":
		return "never", "workspace-write", "default", "auto", nil
	case "read-only":
		return "on-request", "read-only", "default", "plan", nil
	default:
		return "", "", "", "", orchBadRequest("unsupported codex mode: " + mode)
	}
}

func codexNormalizeEffort(effort string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none":
		return "none", nil
	case "minimal":
		return "minimal", nil
	case "low":
		return "low", nil
	case "medium":
		return "medium", nil
	case "high":
		return "high", nil
	case "xhigh":
		return "xhigh", nil
	case "max":
		return "max", nil
	default:
		return "", orchBadRequest("effort must be none, minimal, low, medium, high, xhigh or max")
	}
}

// setModel updates the Codex thread model live or queues it for the next turn/start.
func (d *codexDriver) setModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return orchBadRequest("model is required")
	}
	d.mu.Lock()
	conn, native := d.conn, d.nativeID
	d.mu.Unlock()
	pending := true
	if conn != nil && conn.alive() && native != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		_, err := conn.call(ctx, "thread/settings/update", map[string]any{"threadId": native, "model": model})
		if err == nil {
			pending = false
		} else if !codexMethodNotFound(err) {
			return orchConflict("model not set: " + err.Error())
		}
	}
	d.mu.Lock()
	if pending {
		d.pendingModel = model
	} else {
		d.pendingModel = ""
	}
	d.mu.Unlock()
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

type codexReadOnlyPolicy struct {
	Type          string `json:"type"`
	NetworkAccess bool   `json:"networkAccess"`
}

type codexWorkspaceWritePolicy struct {
	Type                string   `json:"type"`
	WritableRoots       []string `json:"writableRoots"`
	ExcludeSlashTmp     bool     `json:"excludeSlashTmp"`
	ExcludeTmpdirEnvVar bool     `json:"excludeTmpdirEnvVar"`
	NetworkAccess       bool     `json:"networkAccess"`
}

type codexDangerFullAccessPolicy struct {
	Type string `json:"type"`
}

type codexCollabSettings struct {
	Model                 string  `json:"model"`
	ReasoningEffort       *string `json:"reasoning_effort"`
	DeveloperInstructions *string `json:"developer_instructions"`
}

type codexCollaborationMode struct {
	Mode     string              `json:"mode"`
	Settings codexCollabSettings `json:"settings"`
}

// codexSandboxPolicyValue builds the tagged SandboxPolicy JSON object required by Codex app-server.
func codexSandboxPolicyValue(sb, cwd string) any {
	switch strings.TrimSpace(sb) {
	case "read-only", "readOnly":
		return codexReadOnlyPolicy{Type: "readOnly", NetworkAccess: false}
	case "workspace-write", "workspaceWrite":
		roots := []string{}
		if strings.TrimSpace(cwd) != "" {
			roots = []string{cwd}
		}
		return codexWorkspaceWritePolicy{
			Type:                "workspaceWrite",
			WritableRoots:       roots,
			ExcludeSlashTmp:     false,
			ExcludeTmpdirEnvVar: false,
			NetworkAccess:       false,
		}
	case "danger-full-access", "dangerFullAccess":
		return codexDangerFullAccessPolicy{Type: "dangerFullAccess"}
	default:
		return nil
	}
}

func codexBuildCollabMode(mode, model, effort string) *codexCollaborationMode {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return nil
	}
	var effPtr *string
	if eff := strings.TrimSpace(effort); eff != "" {
		effPtr = &eff
	}
	return &codexCollaborationMode{
		Mode: mode,
		Settings: codexCollabSettings{
			Model:                 strings.TrimSpace(model),
			ReasoningEffort:       effPtr,
			DeveloperInstructions: nil,
		},
	}
}

// setMode updates approval, sandbox, and collaboration mode live or queues them for the next turn/start.
func (d *codexDriver) setMode(mode string) error {
	ap, sb, collab, permMode, err := codexModeSettings(mode)
	if err != nil {
		return err
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return err
	}
	if threadReadOnly(th) && sb != "read-only" {
		return orchBadRequest("read-only thread cannot switch to a writable mode")
	}
	d.mu.Lock()
	conn, native, curEffort, pendModel, pendEffort := d.conn, d.nativeID, d.effort, d.pendingModel, d.pendingEffort
	d.mu.Unlock()
	pending := true
	if conn != nil && conn.alive() && native != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		params := map[string]any{
			"threadId":       native,
			"approvalPolicy": ap,
		}
		if sp := codexSandboxPolicyValue(sb, th.Cwd); sp != nil {
			params["sandboxPolicy"] = sp
		}
		if cm := codexBuildCollabMode(collab, firstOf(pendModel, th.Model), firstOf(pendEffort, curEffort)); cm != nil {
			params["collaborationMode"] = cm
		}
		_, err := conn.call(ctx, "thread/settings/update", params)
		if err == nil {
			pending = false
		} else if !codexMethodNotFound(err) {
			return orchConflict("mode not set: " + err.Error())
		}
	}
	d.mu.Lock()
	d.pendingMode = pending
	if pending {
		d.pendingAppr, d.pendingSandbox, d.pendingCollab = ap, sb, collab
	} else {
		d.pendingAppr, d.pendingSandbox, d.pendingCollab = "", "", ""
	}
	d.mu.Unlock()
	return d.m.store.write(func(t *orchTx) error {
		cur, err := t.thread(d.id)
		if err != nil {
			return err
		}
		cur.ApprovalPolicy = ap
		cur.Sandbox = sb
		cur.PermissionMode = permMode
		d.putThreadTx(t, cur)
		return nil
	})
}

// setEffort updates the Codex reasoning effort live or queues it for the next turn/start.
func (d *codexDriver) setEffort(effort string) error {
	eff, err := codexNormalizeEffort(effort)
	if err != nil {
		return err
	}
	d.mu.Lock()
	conn, native := d.conn, d.nativeID
	d.mu.Unlock()
	pending := true
	if conn != nil && conn.alive() && native != "" {
		ctx, cancel := d.ctx()
		defer cancel()
		_, err := conn.call(ctx, "thread/settings/update", map[string]any{"threadId": native, "effort": eff})
		if err == nil {
			pending = false
		} else if !codexMethodNotFound(err) {
			return orchConflict("effort not set: " + err.Error())
		}
	}
	d.mu.Lock()
	d.effort = eff
	if pending {
		d.pendingEffort = eff
	} else {
		d.pendingEffort = ""
	}
	d.mu.Unlock()
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		d.putThreadTx(t, th)
		return nil
	})
}
