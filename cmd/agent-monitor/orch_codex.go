package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	runBase     *OUsage
	runErr      bool
	waits       map[string]*orchWait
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
	d.mu.Lock()
	mine := d.runID == runID && !d.closing
	d.mu.Unlock()
	if !mine {
		return // closed or ended while the process started: never send the prompt
	}
	ctx, cancel := context.WithTimeout(startCtx, d.m.rpcTimeout)
	defer cancel()
	res, err := conn.call(ctx, "turn/start", map[string]any{"threadId": native, "input": codexInput(text, imgs)})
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
