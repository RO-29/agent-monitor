package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ── driver: one driven thread ──

type orchWait struct {
	cancel context.CancelFunc
	runID  string
}

type codexDriver struct {
	orchBase

	opMu sync.Mutex // serializes process start

	mu                sync.Mutex
	conn              *codexConn
	starting          *codexConn // process in its handshake; close kills it
	startCancel       context.CancelFunc
	nativeID          string
	runID             string
	turnID            string
	turnRuns          map[string]string
	fileChanges       map[string][]codexFileChange
	closing           bool
	lastTotal         *OUsage
	runBase           *OUsage
	runErr            bool
	waits             map[string]*orchWait
	effort            string
	pendingModel      string
	pendingEffort     string
	pendingMode       bool
	pendingAppr       string
	pendingSandbox    string
	pendingCollab     string
	turnDiffs         map[string]string
	lastPlanText      string
	guardianReviews   map[string]json.RawMessage
	lastContextWindow int64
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
	extra := d.m.codexMCPArgs(th)
	baseCmd := d.m.command(th, extra)
	cmds := []*exec.Cmd{baseCmd}
	if codexCmdIsDefaultAppServer(baseCmd, extra) {
		cmds = codexAppServerCommands(extra...)
	}
	var lastErr error
	for i, cmd := range cmds {
		conn, native, canFallback, err := d.startAndHandshake(parentCtx, th, cmd)
		if err == nil {
			return conn, native, nil
		}
		lastErr = err
		if i+1 < len(cmds) && canFallback && parentCtx.Err() == nil {
			continue
		}
		return nil, "", err
	}
	return nil, "", lastErr
}

func (d *codexDriver) startAndHandshake(parentCtx context.Context, th *OThread, cmd *exec.Cmd) (*codexConn, string, bool, error) {
	cmd.Dir = th.Cwd
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN="+d.id)
	cmd.Env = append(cmd.Env, d.m.orchProcEnv(th)...)
	conn, err := startCodexConn(cmd, codexHandlers{notify: d.onNotify, request: d.onRequest, exit: d.onExit, trace: d.m.trace})
	if err != nil {
		return nil, "", true, fmt.Errorf("start codex app-server: %w", err)
	}
	fail := func(err error) (*codexConn, string, bool, error) {
		d.mu.Lock()
		closing := d.closing
		if d.starting == conn {
			d.starting = nil
		}
		d.mu.Unlock()
		go conn.kill()
		<-conn.done
		canFallback := errors.Is(err, errCodexExited) && parentCtx.Err() == nil && !closing
		if errors.Is(err, errCodexExited) {
			return nil, "", canFallback, errors.New(conn.exitSummary())
		}
		return nil, "", canFallback, err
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
	proxy := len(cmd.Args) >= 3 && cmd.Args[1] == "app-server" && cmd.Args[2] == "proxy"
	initCtx := ctx
	if proxy {
		var stop context.CancelFunc
		initCtx, stop = context.WithTimeout(ctx, 5*time.Second)
		defer stop()
	}
	if _, err := conn.call(initCtx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "agent-monitor", "title": "agent-monitor", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		// No thread or prompt has reached the proxy during initialization.
		if proxy && errors.Is(err, context.DeadlineExceeded) && parentCtx.Err() == nil {
			c, id, _, failure := fail(err)
			return c, id, true, failure
		}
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
	return conn, native, false, nil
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

// ── Codex 0.178.0 native JSON-RPC surface ──

// CodexQueuedSubmission represents a queued turn returned by thread/queue/*.
type CodexQueuedSubmission struct {
	ID                  string            `json:"id"`
	ClientUserMessageID string            `json:"clientUserMessageId,omitempty"`
	Input               []json.RawMessage `json:"input,omitempty"`
	Text                string            `json:"text,omitempty"`
	Metadata            map[string]string `json:"responsesapiClientMetadata,omitempty"`
}

// CodexQueueStartResult is the turn started by thread/queue/start.
type CodexQueueStartResult struct {
	TurnID string `json:"turnId"`
	Status string `json:"status,omitempty"`
}

// CodexForkResult is the new thread created by thread/fork.
type CodexForkResult struct {
	ThreadID      string `json:"threadId"`
	Model         string `json:"model,omitempty"`
	ModelProvider string `json:"modelProvider,omitempty"`
	Cwd           string `json:"cwd,omitempty"`
}

// CodexRevertResult is the updated thread returned by thread/revert or thread/rollback.
type CodexRevertResult struct {
	ThreadID             string `json:"threadId"`
	TurnsBackwardsCursor string `json:"turnsBackwardsCursor,omitempty"`
	ItemsBackwardsCursor string `json:"itemsBackwardsCursor,omitempty"`
}

// CodexReviewTarget describes what review/start should inspect.
type CodexReviewTarget struct {
	Type         string `json:"type"`
	Branch       string `json:"branch,omitempty"`
	SHA          string `json:"sha,omitempty"`
	Title        string `json:"title,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// CodexReviewStartResult is the review thread and turn returned by review/start.
type CodexReviewStartResult struct {
	ReviewThreadID string `json:"reviewThreadId"`
	TurnID         string `json:"turnId,omitempty"`
	TurnStatus     string `json:"turnStatus,omitempty"`
}

// CodexTurnSettingsParams updates settings for a live turn via turn/settings/update.
type CodexTurnSettingsParams struct {
	TurnID            string  `json:"turnId,omitempty"`
	Model             string  `json:"model,omitempty"`
	Effort            string  `json:"effort,omitempty"`
	Summary           string  `json:"summary,omitempty"`
	ServiceTier       *string `json:"serviceTier,omitempty"`
	ApprovalsReviewer string  `json:"approvalsReviewer,omitempty"`
}

// CodexModelInfo describes one model returned by model/list.
type CodexModelInfo struct {
	ID                        string   `json:"id"`
	Model                     string   `json:"model"`
	DisplayName               string   `json:"displayName,omitempty"`
	Description               string   `json:"description,omitempty"`
	Hidden                    bool     `json:"hidden,omitempty"`
	IsDefault                 bool     `json:"isDefault,omitempty"`
	DefaultReasoningEffort    string   `json:"defaultReasoningEffort,omitempty"`
	SupportedReasoningEfforts []string `json:"supportedReasoningEfforts,omitempty"`
}

// CodexSkillInfo describes one skill returned by skills/list.
type CodexSkillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path,omitempty"`
	Enabled     bool   `json:"enabled"`
	PluginID    string `json:"pluginId,omitempty"`
	Cwd         string `json:"cwd,omitempty"`
}

// CodexMCPServerStatus describes one MCP server returned by mcpServerStatus/list.
type CodexMCPServerStatus struct {
	Name          string `json:"name"`
	AuthStatus    string `json:"authStatus,omitempty"`
	HTTPOrigin    string `json:"httpOrigin,omitempty"`
	HTTPURL       string `json:"httpUrl,omitempty"`
	PluginID      string `json:"pluginId,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
	ToolCount     int    `json:"toolCount,omitempty"`
	ResourceCount int    `json:"resourceCount,omitempty"`
}

// CodexHookInfo describes one hook entry returned by hooks/list.
type CodexHookInfo struct {
	Event       string `json:"event,omitempty"`
	HandlerType string `json:"handlerType,omitempty"`
	Command     string `json:"command,omitempty"`
	Server      string `json:"server,omitempty"`
	Tool        string `json:"tool,omitempty"`
	Enabled     bool   `json:"enabled"`
	Cwd         string `json:"cwd,omitempty"`
}

// CodexAttachmentResult is returned by thread/attachment/add.
type CodexAttachmentResult struct {
	Attachment CodexThreadAttachment `json:"attachment"`
	Outcome    string                `json:"outcome"`
}

func (d *codexDriver) rpcCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return d.ctx()
	}
	if _, ok := ctx.Deadline(); !ok && d.m != nil && d.m.rpcTimeout > 0 {
		return context.WithTimeout(ctx, d.m.rpcTimeout)
	}
	return ctx, func() {}
}

func (d *codexDriver) ensureConn(ctx context.Context) (*codexConn, string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, "", errOrchClosed
	}
	if d.conn != nil && d.conn.alive() && d.nativeID != "" {
		c, n := d.conn, d.nativeID
		d.mu.Unlock()
		return c, n, nil
	}
	d.mu.Unlock()
	return d.ensureProcess(ctx)
}

func codexSubmissionPopulateText(sub *CodexQueuedSubmission, fallback string) {
	if sub == nil || sub.Text != "" {
		return
	}
	var parts []string
	for _, raw := range sub.Input {
		var in struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &in) == nil && strings.TrimSpace(in.Text) != "" {
			parts = append(parts, in.Text)
		}
	}
	if len(parts) > 0 {
		sub.Text = strings.Join(parts, "\n")
	} else if fallback != "" {
		sub.Text = fallback
	}
}

func codexDecodeStringOrType(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return firstOf(strings.TrimSpace(obj.Type), strings.TrimSpace(obj.Status))
	}
	return ""
}

// QueueAdd appends a message to the native Codex thread queue via thread/queue/add.
func (d *codexDriver) QueueAdd(ctx context.Context, text string) (*CodexQueuedSubmission, error) {
	if strings.TrimSpace(text) == "" {
		return nil, orchBadRequest("text is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if clientID, ok := ctx.Value(deliveryContextKey{}).(string); ok {
		return d.queueSubmit(ctx, text, clientID)
	}
	var sub *CodexQueuedSubmission
	_, err := d.m.store.runDelivery(ctx, d.id, "", "native-queue", text, func(c context.Context) (string, error) {
		var err error
		sub, err = d.queueSubmit(c, text, c.Value(deliveryContextKey{}).(string))
		return "queued", err
	})
	return sub, err
}

var errQueueUnsupported = orchBadRequest("Codex does not support the native queue")

func (d *codexDriver) queueSubmit(ctx context.Context, text, clientID string) (*CodexQueuedSubmission, error) {
	sub, err := d.submitOnce(ctx, text, clientID)
	if err == nil && sub.ID != "" {
		err = d.m.store.write(func(t *orchTx) error {
			_, err := t.tx.Exec(`INSERT OR REPLACE INTO native_submissions(thread_id,submission_id,client_id)
				SELECT thread_id,?,native_id FROM delivery_receipts WHERE thread_id=? AND native_id=? AND state IN ('pending','queued')`, sub.ID, d.id, clientID)
			return err
		})
		if err != nil {
			return nil, deliveryUnknown()
		}
	}
	return sub, err
}

func (d *codexDriver) submitOnce(ctx context.Context, text, clientID string) (*CodexQueuedSubmission, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/queue/add", map[string]any{
		"threadId":            native,
		"clientUserMessageId": clientID,
		"input":               codexInput(text, nil),
	})
	if err == nil {
		var wrap struct {
			QueuedSubmission *CodexQueuedSubmission `json:"queuedSubmission"`
		}
		if json.Unmarshal(res, &wrap) == nil {
			sub := wrap.QueuedSubmission
			if sub == nil {
				sub = &CodexQueuedSubmission{}
				_ = json.Unmarshal(res, sub)
			}
			if sub.ID != "" && (sub.ClientUserMessageID == "" || sub.ClientUserMessageID == clientID) {
				codexSubmissionPopulateText(sub, text)
				return sub, nil
			}
		}
	}
	var rejection *rpcError
	if errors.As(err, &rejection) {
		if rejection.Code == -32601 {
			return nil, errQueueUnsupported
		}
		return nil, orchBadRequest(fmt.Sprintf("Codex rejected the queued message (RPC %d)", rejection.Code))
	}
	// A lost reply can follow acceptance. Only an exact client ID proves delivery.
	check, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	if queue, e := d.QueueList(check); e == nil {
		for _, sub := range queue {
			if sub.ClientUserMessageID == clientID {
				return &sub, nil
			}
		}
	}
	if c, n, e := d.ensureConn(check); e == nil && n == native {
		raw, e := c.call(check, "thread/read", map[string]any{"threadId": native, "includeTurns": true})
		var result struct {
			Thread struct {
				Turns []struct {
					Items []struct {
						Type     string `json:"type"`
						ID       string `json:"id"`
						ClientID string `json:"clientUserMessageId"`
					} `json:"items"`
				} `json:"turns"`
			} `json:"thread"`
		}
		if e == nil && json.Unmarshal(raw, &result) == nil {
			for _, turn := range result.Thread.Turns {
				for _, item := range turn.Items {
					if item.Type == "userMessage" && (item.ID == clientID || item.ClientID == clientID) {
						if err := d.m.store.finishNative(d.id, clientID, "", "sent"); err != nil {
							return nil, deliveryUnknown()
						}
						return &CodexQueuedSubmission{ID: item.ID, ClientUserMessageID: clientID, Text: text}, nil
					}
				}
			}
		}
	}
	return nil, deliveryUnknown()
}

// QueueList returns all queued submissions for the native thread via thread/queue/list.
func (d *codexDriver) QueueList(ctx context.Context) ([]CodexQueuedSubmission, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	var out []CodexQueuedSubmission
	seen := map[string]bool{}
	cursor := ""
	for {
		params := map[string]any{"threadId": native}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := conn.call(rctx, "thread/queue/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data       []CodexQueuedSubmission `json:"data"`
			NextCursor string                  `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return nil, err
		}
		for i := range page.Data {
			codexSubmissionPopulateText(&page.Data[i], "")
		}
		out = append(out, page.Data...)
		if page.NextCursor == "" || seen[page.NextCursor] {
			break
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return out, nil
}

// QueueUpdate edits a queued submission's text via thread/queue/update.
func (d *codexDriver) QueueUpdate(ctx context.Context, itemID, text string) (*CodexQueuedSubmission, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return nil, orchBadRequest("itemId is required")
	}
	if strings.TrimSpace(text) == "" {
		return nil, orchBadRequest("text is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/queue/update", map[string]any{
		"threadId":           native,
		"queuedSubmissionId": itemID,
		"input":              codexInput(text, nil),
	})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		QueuedSubmission *CodexQueuedSubmission `json:"queuedSubmission"`
	}
	if err := json.Unmarshal(res, &wrap); err == nil && wrap.QueuedSubmission != nil {
		codexSubmissionPopulateText(wrap.QueuedSubmission, text)
		return wrap.QueuedSubmission, nil
	}
	var direct CodexQueuedSubmission
	_ = json.Unmarshal(res, &direct)
	codexSubmissionPopulateText(&direct, text)
	return &direct, nil
}

// QueueDelete removes a queued submission via thread/queue/delete.
func (d *codexDriver) QueueDelete(ctx context.Context, itemID string) (bool, error) {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return false, orchBadRequest("itemId is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return false, err
	}
	res, err := conn.call(rctx, "thread/queue/delete", map[string]any{
		"threadId":           native,
		"queuedSubmissionId": itemID,
	})
	if err != nil {
		return false, err
	}
	var r struct {
		Deleted bool `json:"deleted"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Deleted {
		if err := d.m.store.finishNative(d.id, "", itemID, "cancelled"); err != nil {
			return true, deliveryUnknown()
		}
	}
	return r.Deleted, nil
}

// QueueReorder sets the execution order of queued submissions via thread/queue/reorder.
func (d *codexDriver) QueueReorder(ctx context.Context, ids []string) error {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return err
	}
	if ids == nil {
		ids = []string{}
	}
	_, err = conn.call(rctx, "thread/queue/reorder", map[string]any{
		"threadId":            native,
		"queuedSubmissionIds": ids,
	})
	return err
}

// QueueStart starts the next queued submission via thread/queue/start and tracks its run lifecycle.
func (d *codexDriver) QueueStart(ctx context.Context) (*CodexQueueStartResult, error) {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	if err := base.Err(); err != nil {
		return nil, err
	}
	startCtx, startCancel := context.WithCancel(base)
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		startCancel()
		return nil, orchConflict("thread is closed")
	}
	if d.runID != "" {
		d.mu.Unlock()
		startCancel()
		return nil, orchConflict("a run is already active")
	}
	runID := orchID("or_")
	// Register startCancel before beginRun so interrupt() cancels QueueStart even before RPC dispatch.
	d.runID, d.turnID, d.runErr, d.runBase, d.startCancel = runID, "", false, d.lastTotal, startCancel
	d.mu.Unlock()
	defer func() {
		startCancel()
		d.mu.Lock()
		if d.runID == runID {
			d.startCancel = nil
		}
		d.mu.Unlock()
	}()

	if err := d.beginRun(runID, "", nil); err != nil {
		d.mu.Lock()
		if d.runID == runID {
			d.runID = ""
		}
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Lock()
	mine := d.runID == runID && !d.closing && startCtx.Err() == nil
	d.mu.Unlock()
	if !mine {
		d.endRunIfStillRunning(runID, "interrupted")
		return nil, orchConflict("run interrupted")
	}

	rctx, cancel := d.rpcCtx(startCtx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		d.mu.Lock()
		mine = d.runID == runID && !d.closing && startCtx.Err() == nil
		d.mu.Unlock()
		if mine {
			d.failRun(runID, err.Error(), true)
		} else {
			d.endRunIfStillRunning(runID, "interrupted")
		}
		return nil, err
	}
	d.mu.Lock()
	mine = d.runID == runID && !d.closing && startCtx.Err() == nil
	d.mu.Unlock()
	if !mine {
		d.endRunIfStillRunning(runID, "interrupted")
		return nil, orchConflict("run interrupted")
	}

	res, err := conn.call(rctx, "thread/queue/start", map[string]any{"threadId": native})
	if err != nil {
		d.mu.Lock()
		mine = d.runID == runID && !d.closing && startCtx.Err() == nil
		d.mu.Unlock()
		if mine {
			if !errors.Is(err, errCodexExited) {
				d.failRun(runID, "thread/queue/start failed: "+err.Error(), false)
			}
		} else {
			d.endRunIfStillRunning(runID, "interrupted")
		}
		return nil, err
	}
	var r struct {
		Turn struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Turn.ID != "" {
		d.mu.Lock()
		mine = d.runID == runID && !d.closing
		if mine {
			if d.turnRuns == nil {
				d.turnRuns = map[string]string{}
			}
			d.turnRuns[r.Turn.ID] = runID
			if d.turnID == "" {
				d.turnID = r.Turn.ID
			}
		}
		d.mu.Unlock()
		if mine {
			_ = d.m.store.write(func(t *orchTx) error {
				run, err := t.run(runID)
				if err != nil || run.TurnID != "" {
					return nil
				}
				run.TurnID = r.Turn.ID
				return t.putRun(run)
			})
		}
	} else if strings.TrimSpace(r.Turn.Status) == "" {
		d.mu.Lock()
		idle := d.runID == runID && d.turnID == ""
		if idle {
			d.runID = ""
		}
		d.mu.Unlock()
		if idle {
			d.writeRunEnd(runID, "completed", "", nil)
		}
	}
	return &CodexQueueStartResult{TurnID: r.Turn.ID, Status: r.Turn.Status}, nil
}

// endRunIfStillRunning closes an orphaned running row when interrupt() ran before beginRun committed.
func (d *codexDriver) endRunIfStillRunning(runID, status string) {
	if d.m == nil || d.m.store == nil || runID == "" {
		return
	}
	ended := false
	_ = d.m.store.write(func(t *orchTx) error {
		run, err := t.run(runID)
		if err != nil || run.Status != "running" {
			return nil
		}
		ended = true
		endRunTx(t, d.id, runID, status)
		th, err := t.thread(d.id)
		if err != nil || th.Status == "closed" || newerRunTx(t, d.id, runID) {
			return nil
		}
		th.Status = "idle"
		d.putThreadTx(t, th)
		return nil
	})
	if ended {
		d.m.afterRunEnd(d.id)
	}
}

// Fork branches the current native thread via thread/fork.
func (d *codexDriver) Fork(ctx context.Context) (*CodexForkResult, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/fork", map[string]any{"threadId": native})
	if err != nil {
		return nil, err
	}
	var r struct {
		Model         string `json:"model"`
		ModelProvider string `json:"modelProvider"`
		Cwd           string `json:"cwd"`
		Thread        struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(res, &r)
	return &CodexForkResult{
		ThreadID:      r.Thread.ID,
		Model:         r.Model,
		ModelProvider: r.ModelProvider,
		Cwd:           r.Cwd,
	}, nil
}

// Revert rewinds thread history before beforeTurnID via thread/revert.
func (d *codexDriver) Revert(ctx context.Context, beforeTurnID string) (*CodexRevertResult, error) {
	beforeTurnID = strings.TrimSpace(beforeTurnID)
	if beforeTurnID == "" {
		return nil, orchBadRequest("beforeTurnId is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/revert", map[string]any{
		"threadId":     native,
		"beforeTurnId": beforeTurnID,
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		TurnsBackwardsCursor string `json:"turnsBackwardsCursor"`
		ItemsBackwardsCursor string `json:"itemsBackwardsCursor"`
		Thread               struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(res, &r)
	return &CodexRevertResult{
		ThreadID:             firstOf(r.Thread.ID, native),
		TurnsBackwardsCursor: r.TurnsBackwardsCursor,
		ItemsBackwardsCursor: r.ItemsBackwardsCursor,
	}, nil
}

// Rollback rewinds the last numTurns turns via thread/rollback.
func (d *codexDriver) Rollback(ctx context.Context, numTurns int) (*CodexRevertResult, error) {
	if numTurns <= 0 {
		return nil, orchBadRequest("numTurns must be positive")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/rollback", map[string]any{
		"threadId": native,
		"numTurns": numTurns,
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(res, &r)
	return &CodexRevertResult{ThreadID: firstOf(r.Thread.ID, native)}, nil
}

// ReviewStart starts an inline Codex code review via review/start.
func (d *codexDriver) ReviewStart(ctx context.Context, target CodexReviewTarget) (*CodexReviewStartResult, error) {
	typ := strings.TrimSpace(target.Type)
	if typ == "" {
		typ = "uncommittedChanges"
	}
	tmap := map[string]any{"type": typ}
	switch typ {
	case "uncommittedChanges":
	case "baseBranch":
		if strings.TrimSpace(target.Branch) == "" {
			return nil, orchBadRequest("branch is required for baseBranch review")
		}
		tmap["branch"] = strings.TrimSpace(target.Branch)
	case "commit":
		if strings.TrimSpace(target.SHA) == "" {
			return nil, orchBadRequest("sha is required for commit review")
		}
		tmap["sha"] = strings.TrimSpace(target.SHA)
		if strings.TrimSpace(target.Title) != "" {
			tmap["title"] = strings.TrimSpace(target.Title)
		}
	case "custom":
		if strings.TrimSpace(target.Instructions) == "" {
			return nil, orchBadRequest("instructions are required for custom review")
		}
		tmap["instructions"] = strings.TrimSpace(target.Instructions)
	default:
		return nil, orchBadRequest("unsupported review target type: " + typ)
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "review/start", map[string]any{
		"threadId": native,
		"target":   tmap,
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		ReviewThreadID string `json:"reviewThreadId"`
		Turn           struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(res, &r)
	return &CodexReviewStartResult{
		ReviewThreadID: firstOf(r.ReviewThreadID, native),
		TurnID:         r.Turn.ID,
		TurnStatus:     r.Turn.Status,
	}, nil
}

// TurnSettingsUpdate adjusts model, effort, or reviewer on the active turn via turn/settings/update.
func (d *codexDriver) TurnSettingsUpdate(ctx context.Context, params CodexTurnSettingsParams) (string, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return "", err
	}
	turnID := strings.TrimSpace(params.TurnID)
	if turnID == "" {
		d.mu.Lock()
		turnID = d.turnID
		d.mu.Unlock()
	}
	if turnID == "" {
		return "", orchConflict("no active turn")
	}
	req := map[string]any{
		"threadId": native,
		"turnId":   turnID,
	}
	if m := strings.TrimSpace(params.Model); m != "" {
		req["model"] = m
	}
	if e := strings.TrimSpace(params.Effort); e != "" {
		norm, err := codexNormalizeEffort(e)
		if err != nil {
			return "", err
		}
		req["effort"] = norm
	}
	if s := strings.TrimSpace(params.Summary); s != "" {
		req["summary"] = s
	}
	if params.ServiceTier != nil {
		req["serviceTier"] = *params.ServiceTier
	}
	if ar := strings.TrimSpace(params.ApprovalsReviewer); ar != "" {
		req["approvalsReviewer"] = ar
	}
	res, err := conn.call(rctx, "turn/settings/update", req)
	if err != nil {
		return "", err
	}
	var r struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(res, &r)
	return r.Status, nil
}

// ModelList lists models exposed by Codex app-server via model/list.
func (d *codexDriver) ModelList(ctx context.Context) ([]CodexModelInfo, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, _, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	var out []CodexModelInfo
	seen := map[string]bool{}
	cursor := ""
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := conn.call(rctx, "model/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []struct {
				ID                        string            `json:"id"`
				Model                     string            `json:"model"`
				DisplayName               string            `json:"displayName"`
				Description               string            `json:"description"`
				Hidden                    bool              `json:"hidden"`
				IsDefault                 bool              `json:"isDefault"`
				DefaultReasoningEffort    string            `json:"defaultReasoningEffort"`
				SupportedReasoningEfforts []json.RawMessage `json:"supportedReasoningEfforts"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			info := CodexModelInfo{
				ID:                     m.ID,
				Model:                  firstOf(m.Model, m.ID),
				DisplayName:            m.DisplayName,
				Description:            m.Description,
				Hidden:                 m.Hidden,
				IsDefault:              m.IsDefault,
				DefaultReasoningEffort: m.DefaultReasoningEffort,
			}
			for _, raw := range m.SupportedReasoningEfforts {
				var s string
				if json.Unmarshal(raw, &s) == nil && s != "" {
					info.SupportedReasoningEfforts = append(info.SupportedReasoningEfforts, s)
					continue
				}
				var obj struct {
					ReasoningEffort string `json:"reasoningEffort"`
					Effort          string `json:"effort"`
				}
				if json.Unmarshal(raw, &obj) == nil {
					if eff := firstOf(obj.ReasoningEffort, obj.Effort); eff != "" {
						info.SupportedReasoningEfforts = append(info.SupportedReasoningEfforts, eff)
					}
				}
			}
			out = append(out, info)
		}
		if page.NextCursor == "" || seen[page.NextCursor] {
			break
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return out, nil
}

// SkillsList lists Codex skills for the thread's workspace via skills/list.
func (d *codexDriver) SkillsList(ctx context.Context) ([]CodexSkillInfo, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, _, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	params := map[string]any{}
	if d.m != nil && d.m.store != nil {
		if th, err := d.m.store.Thread(d.id); err == nil && th.Cwd != "" {
			params["cwds"] = []string{th.Cwd}
		}
	}
	res, err := conn.call(rctx, "skills/list", params)
	if err != nil {
		return nil, err
	}
	var r struct {
		Data []struct {
			Cwd    string           `json:"cwd"`
			Skills []CodexSkillInfo `json:"skills"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	var out []CodexSkillInfo
	for _, entry := range r.Data {
		for _, sk := range entry.Skills {
			if sk.Cwd == "" {
				sk.Cwd = entry.Cwd
			}
			out = append(out, sk)
		}
	}
	return out, nil
}

// MCPServerStatusList lists configured MCP servers and their status via mcpServerStatus/list.
func (d *codexDriver) MCPServerStatusList(ctx context.Context) ([]CodexMCPServerStatus, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	var out []CodexMCPServerStatus
	seen := map[string]bool{}
	cursor := ""
	for {
		params := map[string]any{"threadId": native}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := conn.call(rctx, "mcpServerStatus/list", params)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []struct {
				Name          string                     `json:"name"`
				AuthStatus    json.RawMessage            `json:"authStatus"`
				HTTPOrigin    string                     `json:"httpOrigin"`
				HTTPURL       string                     `json:"httpUrl"`
				PluginID      string                     `json:"pluginId"`
				EnvironmentID string                     `json:"environmentId"`
				Tools         map[string]json.RawMessage `json:"tools"`
				Resources     []json.RawMessage          `json:"resources"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &page); err != nil {
			return nil, err
		}
		for _, s := range page.Data {
			out = append(out, CodexMCPServerStatus{
				Name:          s.Name,
				AuthStatus:    codexDecodeStringOrType(s.AuthStatus),
				HTTPOrigin:    s.HTTPOrigin,
				HTTPURL:       s.HTTPURL,
				PluginID:      s.PluginID,
				EnvironmentID: s.EnvironmentID,
				ToolCount:     len(s.Tools),
				ResourceCount: len(s.Resources),
			})
		}
		if page.NextCursor == "" || seen[page.NextCursor] {
			break
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	return out, nil
}

// HooksList lists hooks registered for the thread via hooks/list.
func (d *codexDriver) HooksList(ctx context.Context) ([]CodexHookInfo, error) {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "hooks/list", map[string]any{"threadId": native})
	if err != nil {
		return nil, err
	}
	var r struct {
		Data []struct {
			Cwd   string          `json:"cwd"`
			Hooks []CodexHookInfo `json:"hooks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	var out []CodexHookInfo
	for _, entry := range r.Data {
		for _, h := range entry.Hooks {
			if h.Cwd == "" {
				h.Cwd = entry.Cwd
			}
			out = append(out, h)
		}
	}
	return out, nil
}

// BackgroundTerminalsClean terminates lingering background terminals via thread/backgroundTerminals/clean.
func (d *codexDriver) BackgroundTerminalsClean(ctx context.Context) error {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return err
	}
	_, err = conn.call(rctx, "thread/backgroundTerminals/clean", map[string]any{"threadId": native})
	return err
}

// AttachWorktree attaches a git worktree path to the thread via thread/attachment/add.
func (d *codexDriver) AttachWorktree(ctx context.Context, worktreePath string) (*CodexAttachmentResult, error) {
	worktreePath = strings.TrimSpace(worktreePath)
	if worktreePath == "" {
		return nil, orchBadRequest("worktreePath is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.call(rctx, "thread/attachment/add", map[string]any{
		"threadId":       native,
		"attachmentType": "worktree",
		"identityKey":    worktreePath,
		"payload":        map[string]any{"path": worktreePath},
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Outcome    string `json:"outcome"`
		Attachment struct {
			ID             string          `json:"id"`
			AttachmentType string          `json:"attachmentType"`
			IdentityKey    string          `json:"identityKey"`
			Payload        json.RawMessage `json:"payload"`
			CreatedAt      int64           `json:"createdAt"`
		} `json:"attachment"`
	}
	_ = json.Unmarshal(res, &r)
	return &CodexAttachmentResult{
		Outcome: r.Outcome,
		Attachment: CodexThreadAttachment{
			ID:             r.Attachment.ID,
			ThreadID:       native,
			AttachmentType: firstOf(r.Attachment.AttachmentType, "worktree"),
			IdentityKey:    firstOf(r.Attachment.IdentityKey, worktreePath),
			Payload:        strings.TrimSpace(string(r.Attachment.Payload)),
			CreatedAt:      r.Attachment.CreatedAt,
		},
	}, nil
}

// ApproveGuardianDeniedAction overrides a Guardian-denied action via thread/approveGuardianDeniedAction.
func (d *codexDriver) ApproveGuardianDeniedAction(ctx context.Context, actionID string) error {
	actionID = strings.TrimSpace(actionID)
	if actionID == "" {
		return orchBadRequest("actionId is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	cached := d.guardianReviews[actionID]
	d.mu.Unlock()
	var eventPayload any = map[string]any{"id": actionID, "reviewId": actionID}
	if len(cached) > 0 {
		eventPayload = json.RawMessage(cached)
	}
	_, err = conn.call(rctx, "thread/approveGuardianDeniedAction", map[string]any{
		"threadId": native,
		"event":    eventPayload,
	})
	return err
}

// ThreadArchive archives or unarchives the native thread via thread/archive or thread/unarchive.
func (d *codexDriver) ThreadArchive(ctx context.Context, archived bool) error {
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return err
	}
	method := "thread/unarchive"
	if archived {
		method = "thread/archive"
	}
	_, err = conn.call(rctx, method, map[string]any{"threadId": native})
	return err
}

// ThreadRename updates the native thread title via thread/name/set and syncs OrchStore.
func (d *codexDriver) ThreadRename(ctx context.Context, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return orchBadRequest("title is required")
	}
	rctx, cancel := d.rpcCtx(ctx)
	defer cancel()
	conn, native, err := d.ensureConn(rctx)
	if err != nil {
		return err
	}
	if _, err := conn.call(rctx, "thread/name/set", map[string]any{
		"threadId": native,
		"name":     title,
	}); err != nil {
		return err
	}
	if d.m != nil && d.m.store != nil {
		_ = d.m.store.write(func(t *orchTx) error {
			th, err := t.thread(d.id)
			if err != nil {
				return err
			}
			th.Title = title
			d.putThreadTx(t, th)
			return nil
		})
	}
	return nil
}
