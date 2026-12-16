package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// ACP (Agent Client Protocol): JSON-RPC 2.0 over the agent's stdio, one session per driven thread.

const acpCursorLogin = "cursor_login"

const (
	acpProtocolVersion = 1
	acpReadCap         = 8 << 20
)

type acpPermOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// acpToolCall is a ToolCall or a partial ToolCallUpdate; nil fields leave the old value.
type acpToolCall struct {
	ToolCallID string            `json:"toolCallId"`
	Title      *string           `json:"title"`
	Kind       *string           `json:"kind"`
	Status     *string           `json:"status"`
	Content    []json.RawMessage `json:"content"`
	Locations  []struct {
		Path string `json:"path"`
	} `json:"locations"`
	RawInput  json.RawMessage `json:"rawInput"`
	RawOutput json.RawMessage `json:"rawOutput"`
}

type acpTool struct {
	itemID    string
	title     string
	kind      string
	status    string
	content   []json.RawMessage
	locations []string
	rawInput  map[string]any
	rawOutput json.RawMessage
}

func (t *acpTool) merge(u *acpToolCall) {
	if u.Title != nil {
		t.title = *u.Title
	}
	if u.Kind != nil {
		t.kind = *u.Kind
	}
	if u.Status != nil {
		t.status = *u.Status
	}
	if u.Content != nil {
		t.content = u.Content
	}
	if u.Locations != nil {
		locs := make([]string, 0, len(u.Locations))
		for _, l := range u.Locations {
			locs = append(locs, l.Path)
		}
		t.locations = locs
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "null" {
		var m map[string]any
		if json.Unmarshal(u.RawInput, &m) == nil {
			t.rawInput = m
		}
	}
	if len(u.RawOutput) > 0 && string(u.RawOutput) != "null" {
		t.rawOutput = slices.Clone(u.RawOutput)
	}
}

// clone returns an immutable snapshot so callers outside d.mu never share mutable slices.
func (t *acpTool) clone() acpTool {
	cp := *t
	cp.locations = slices.Clone(t.locations)
	if t.content != nil {
		cp.content = make([]json.RawMessage, len(t.content))
		for i, c := range t.content {
			cp.content[i] = slices.Clone(c)
		}
	}
	if t.rawInput != nil {
		cp.rawInput = maps.Clone(t.rawInput)
	}
	cp.rawOutput = slices.Clone(t.rawOutput)
	return cp
}

type acpTodo struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"`
}

type acpCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type acpConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name,omitempty"`
	Category     string          `json:"category,omitempty"`
	CurrentValue string          `json:"currentValue,omitempty"`
	Value        string          `json:"value,omitempty"`
	Options      json.RawMessage `json:"options,omitempty"`
}

type acpModelConfigValue struct {
	Value string `json:"value"`
	Name  string `json:"name,omitempty"`
}

type acpModelConfigOption struct {
	ID           string                `json:"id"`
	Name         string                `json:"name,omitempty"`
	Description  string                `json:"description,omitempty"`
	Category     string                `json:"category,omitempty"`
	Type         string                `json:"type,omitempty"`
	CurrentValue string                `json:"currentValue,omitempty"`
	Options      []acpModelConfigValue `json:"options,omitempty"`
}

type acpAvailableModel struct {
	Value         string                 `json:"value"`
	ID            string                 `json:"id,omitempty"`
	ModelID       string                 `json:"modelId,omitempty"`
	Name          string                 `json:"name,omitempty"`
	ConfigOptions []acpModelConfigOption `json:"configOptions,omitempty"`
}

type acpSessionInfo struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd,omitempty"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type acpQueuedPrompt struct {
	text string
	imgs []orchImage
}

type acpSubagent struct {
	sessionID       string
	parentSessionID string
	toolCallID      string
	agentID         string
	name            string
	task            string
	model           string
	state           string
	itemID          string
	parentItemID    string
	tools           map[string]*acpTool
	text            strings.Builder
	thought         strings.Builder
}

type acpDriver struct {
	orchBase
	opMu    sync.Mutex
	steerMu sync.Mutex

	mu              sync.Mutex
	agentID         string
	conn            *codexConn
	sessionID       string
	runID           string
	turnDone        chan struct{}
	steering        bool
	closing         bool
	loading         bool
	canListSessions bool
	pendingTurns    []acpQueuedPrompt
	stopPrompt      context.CancelFunc
	cancelTimer     *time.Timer
	tools           map[string]*acpTool
	subagents       map[string]*acpSubagent
	chunkID         string // open agent or reasoning item
	chunkKind       string
	chunkN          int
	planItem        string
	sawOutput       bool
	msgChunks       int    // agent_message_chunk updates this turn
	msgText         string // text of the first one
	sawNonText      bool   // a tool call or plan came in this turn
	costBase        float64
	costLast        float64
	hasCost         bool
	waits           map[string]*orchWait
	lastActive      time.Time
	modeIDs         []string // modes the live session offers
	wantMode        string   // mode chosen at runtime, applied again after a restart
	wantConfig      map[string]string
	todos           []acpTodo
	commands        []acpCommand
	configOptions   []acpConfigOption
}

func newACPDriver(base orchBase, th *OThread) *acpDriver {
	return &acpDriver{orchBase: base, agentID: th.Agent, sessionID: th.NativeID, closing: th.Status == "closed",
		tools: map[string]*acpTool{}, subagents: map[string]*acpSubagent{}, waits: map[string]*orchWait{},
		wantConfig: map[string]string{}}
}

// acpThreadOptions validates the create fields an ACP thread uses.
func acpThreadOptions(th *OThread, in orchCreate) error {
	switch in.PermissionMode {
	case "":
		in.PermissionMode = "manual"
	case "agent":
		if th.Agent != "cursor" && in.Agent != "cursor" {
			return orchBadRequest("permissionMode must be manual, acceptEdits, plan, ask or auto for an ACP agent")
		}
		in.PermissionMode = "manual"
	case "manual", "acceptEdits", "plan", "ask", "auto":
	default:
		return orchBadRequest("permissionMode must be manual, acceptEdits, plan, ask or auto for an ACP agent")
	}
	th.PermissionMode = in.PermissionMode
	return nil
}

// acpSessionModeID maps a permissionMode or ACP mode id to an offered session/set_mode id.
func acpSessionModeID(mode string, available []string) (string, bool) {
	if mode == "" {
		return "", false
	}
	if len(available) > 0 && contains(available, mode) {
		return mode, true
	}
	pickExec := func() (string, bool) {
		if len(available) == 0 {
			return "agent", true
		}
		for _, cand := range []string{"agent", "build", "default"} {
			if contains(available, cand) {
				return cand, true
			}
		}
		return "", false
	}
	switch mode {
	case "plan":
		if len(available) == 0 {
			return "plan", true
		}
		return "", false
	case "ask":
		if len(available) == 0 {
			return "ask", true
		}
		return pickExec()
	case "manual", "acceptEdits", "auto":
		return pickExec()
	case "agent", "build", "default":
		if len(available) == 0 {
			return mode, true
		}
		return "", false
	}
	return "", false
}

func (d *acpDriver) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d.m.rpcTimeout)
}

func (d *acpDriver) resetTurnStateLocked(runID string) chan struct{} {
	done := make(chan struct{})
	d.runID, d.chunkID, d.chunkKind, d.planItem, d.sawOutput = runID, "", "", "", false
	d.msgChunks, d.msgText, d.sawNonText = 0, "", false
	d.tools = map[string]*acpTool{}
	d.subagents = map[string]*acpSubagent{}
	d.todos = nil
	d.costBase = d.costLast
	d.stopPrompt = nil
	d.turnDone = done
	return done
}

func (d *acpDriver) queuedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.pendingTurns)
}

func (d *acpDriver) queuedPrompts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pendingTurns) == 0 {
		return nil
	}
	out := make([]string, len(d.pendingTurns))
	for i, q := range d.pendingTurns {
		out[i] = q.text
	}
	return out
}

func (d *acpDriver) send(text string, imgs []orchImage) (string, error) {
	return d.sendWithMode(text, imgs, "")
}

// Steer dispatches an immediate session/prompt, canceling any active turn inside Cursor CLI.
func (d *acpDriver) Steer(text string, imgs []orchImage) (string, error) {
	return d.sendWithMode(text, imgs, "steer")
}

func (d *acpDriver) sendWithMode(text string, imgs []orchImage, mode string) (string, error) {
	if pics, _ := splitUploads(imgs); len(pics) > 0 {
		if err := d.checkImages(); err != nil {
			return "", err
		}
	}
	if mode == "steer" {
		d.steerMu.Lock()
		defer d.steerMu.Unlock()
	}
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" || d.steering || (mode != "steer" && len(d.pendingTurns) > 0) {
		if mode == "steer" {
			prevRunID := d.runID
			prevConn := d.conn
			prevSID := d.sessionID
			prevDone := d.turnDone
			prevWaits := d.takeWaits(prevRunID)
			if d.cancelTimer != nil {
				d.cancelTimer.Stop()
				d.cancelTimer = nil
			}
			d.steering = true
			d.mu.Unlock()
			for _, w := range prevWaits {
				w.cancel()
			}
			// Cancel and drain the previous turn before starting a steered turn; refuse to overlap if it will not stop.
			var notifyErr error
			drained := prevDone == nil
			if prevConn != nil && prevSID != "" {
				notifyErr = prevConn.notify("session/cancel", map[string]any{"sessionId": prevSID})
			}
			if notifyErr == nil && prevDone != nil {
				timer := time.NewTimer(d.m.acpSteerCancelWait())
				select {
				case <-prevDone:
					drained = true
				case <-timer.C:
				}
				timer.Stop()
			}
			if prevRunID != "" && (notifyErr != nil || !drained) {
				killConn := prevConn
				if killConn == nil {
					d.mu.Lock()
					killConn = d.conn
					d.mu.Unlock()
				}
				if killConn != nil {
					go killConn.killFast()
					if prevDone != nil {
						settle := d.m.acpSteerCancelWait()
						if settle > 1200*time.Millisecond {
							settle = 1200 * time.Millisecond
						}
						timer := time.NewTimer(settle)
						select {
						case <-prevDone:
							drained = true
						case <-timer.C:
						}
						timer.Stop()
					}
				}
			}
			d.mu.Lock()
			d.steering = false
			if d.closing {
				d.mu.Unlock()
				return "", orchConflict("thread is closed")
			}
			if prevRunID != "" && !drained {
				d.mu.Unlock()
				if notifyErr != nil {
					return "", orchConflict("steer cancel failed: " + notifyErr.Error())
				}
				return "", orchConflict("previous turn did not stop after cancel")
			}
			prevStillActive := prevRunID != "" && d.runID == prevRunID
			if prevStillActive && prevConn != nil && prevConn.alive() {
				d.mu.Unlock()
				return "", orchConflict("previous turn is still active")
			}
			if d.runID != "" && !prevStillActive {
				d.mu.Unlock()
				return "", orchConflict("another turn is active")
			}
			var prevStop context.CancelFunc
			var prevChunk string
			var extraWaits []*orchWait
			if prevStillActive {
				if prevConn != nil && d.conn == prevConn {
					d.conn = nil
				}
				prevStop = d.stopPrompt
				prevChunk = d.chunkID
				extraWaits = d.takeWaits(prevRunID)
			}
			runID := orchID("or_")
			done := d.resetTurnStateLocked(runID)
			d.mu.Unlock()
			if prevStop != nil {
				prevStop()
			}
			for _, w := range extraWaits {
				w.cancel()
			}
			if prevStillActive {
				d.completeItem(prevChunk)
			}
			if err := d.beginRun(runID, text, imgs); err != nil {
				d.mu.Lock()
				if d.runID == runID {
					d.runID = ""
					d.turnDone = nil
				}
				d.mu.Unlock()
				close(done)
				if prevStillActive {
					d.writeRunEnd(prevRunID, "interrupted", "", nil)
				}
				return "", err
			}
			if prevStillActive {
				d.writeRunEnd(prevRunID, "interrupted", "", nil)
			}
			go d.runTurn(runID, text, imgs, done)
			return "steer", nil
		}
		if d.m != nil && d.m.queue != nil && mode != "queue" {
			d.mu.Unlock()
			var atts []string
			for _, im := range imgs {
				if im.ID != "" {
					atts = append(atts, im.ID)
				}
			}
			if _, err := d.m.queue.Add(d.id, queueAdd{Text: text, Attachments: atts}); err != nil {
				return "", err
			}
			return "queued", nil
		}
		if d.agentID == "cursor" || mode == "queue" {
			d.pendingTurns = append(d.pendingTurns, acpQueuedPrompt{text: text, imgs: slices.Clone(imgs)})
			d.mu.Unlock()
			return "queued", nil
		}
		d.mu.Unlock()
		return "", orchConflict("this agent cannot take a message while a turn runs: interrupt it first")
	}
	runID := orchID("or_")
	done := d.resetTurnStateLocked(runID)
	d.mu.Unlock()
	if err := d.beginRun(runID, text, imgs); err != nil {
		d.mu.Lock()
		if d.runID == runID {
			d.runID = ""
			d.turnDone = nil
		}
		d.mu.Unlock()
		close(done)
		return "", err
	}
	go d.runTurn(runID, text, imgs, done)
	return "turn", nil
}

func (d *acpDriver) runTurn(runID, text string, imgs []orchImage, done chan struct{}) {
	if done != nil {
		defer close(done)
	}
	conn, sid, err := d.ensureProcess(runID)
	if err != nil {
		d.mu.Lock()
		mine := d.runID == runID
		if mine {
			d.runID = ""
			d.pendingTurns = nil
		}
		d.mu.Unlock()
		if mine {
			d.writeRunFailure(runID, err.Error(), true)
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		cancel()
		return
	}
	d.stopPrompt = cancel
	d.lastActive = time.Now()
	d.mu.Unlock()
	defer cancel()
	go d.watchSilence(runID, ctx)
	prompt, err := acpPrompt(text, imgs)
	if err != nil {
		d.endRun(runID, "failed", err.Error(), nil)
		return
	}
	res, err := conn.call(ctx, "session/prompt", map[string]any{"sessionId": sid, "prompt": prompt})
	if errors.Is(err, errCodexExited) || ctx.Err() != nil {
		return // the exit handler or the cancel timer ends the run
	}
	if err != nil {
		d.endRun(runID, "failed", "session/prompt failed: "+acpErrText(err), nil)
		return
	}
	var r struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens       int64 `json:"inputTokens"`
			OutputTokens      int64 `json:"outputTokens"`
			ThoughtTokens     int64 `json:"thoughtTokens"`
			CachedReadTokens  int64 `json:"cachedReadTokens"`
			CachedWriteTokens int64 `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(res, &r)
	var usage *OUsage
	if r.Usage != nil {
		usage = &OUsage{InTokens: r.Usage.InputTokens + r.Usage.CachedReadTokens + r.Usage.CachedWriteTokens, OutTokens: r.Usage.OutputTokens + r.Usage.ThoughtTokens}
	}
	status, note := "completed", ""
	switch r.StopReason {
	case "cancelled":
		status = "interrupted"
	case "max_tokens":
		note = "The agent stopped: max tokens reached."
	case "max_turn_requests":
		note = "The agent stopped: max model requests in one turn reached."
	case "refusal":
		note = "The agent refused to continue."
	}
	d.mu.Lock()
	quiet := !d.sawOutput && len(d.tools) == 0
	turnErr := acpTurnError(d.msgChunks, d.msgText, d.sawNonText || len(d.tools) > 0)
	d.mu.Unlock()
	if status == "completed" && turnErr != "" {
		status, note = "failed", turnErr
	}
	if status == "completed" && note == "" && quiet {
		note = "The agent ended the turn without any output. Check that it is logged in and that its model works."
	}
	d.endRun(runID, status, note, usage)
}

func (d *acpDriver) touch() {
	d.mu.Lock()
	d.lastActive = time.Now()
	d.mu.Unlock()
}

// watchSilence interrupts the run when the agent sends nothing for acpTurnTimeoutMin; open approvals pause it.
func (d *acpDriver) watchSilence(runID string, ctx context.Context) {
	limit := d.m.acpTurnTimeoutOr()
	tick := time.NewTicker(min(max(limit/4, 10*time.Millisecond), 30*time.Second))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		d.mu.Lock()
		mine, waiting := d.runID == runID, len(d.waits) > 0
		if waiting {
			d.lastActive = time.Now()
		}
		silent := time.Since(d.lastActive)
		d.mu.Unlock()
		if !mine {
			return
		}
		if silent >= limit {
			d.note(runID, fmt.Sprintf("No output from the agent for %s: the turn was interrupted (setting acpTurnTimeoutMin).", limit.Round(time.Second)))
			_ = d.interrupt()
			return
		}
	}
}

func acpErrText(err error) string {
	var re *rpcError
	if errors.As(err, &re) {
		return fmt.Sprintf("%s (%d)", re.Message, re.Code)
	}
	return err.Error()
}

// acpTurnError returns the failure text when the turn's only output is one agent message in cursor-agent's error shape.
// The agent reports a failed turn as text, then ends with end_turn.
func acpTurnError(chunks int, text string, other bool) string {
	t := strings.TrimSpace(text)
	if chunks != 1 || other || t == "" {
		return ""
	}
	switch t {
	case "Please sign in to continue", "Upgrade your plan to continue", "Add a payment method to continue", "Check your settings to continue":
		return t
	}
	if strings.HasPrefix(t, "Error: ") {
		return t
	}
	return ""
}

// endRun closes the run once: open text items complete, tool items left open fail.
func (d *acpDriver) endRun(runID, status, errText string, usage *OUsage) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	d.runID = ""
	if d.cancelTimer != nil {
		d.cancelTimer.Stop()
		d.cancelTimer = nil
	}
	d.stopPrompt = nil
	chunk := d.chunkID
	d.chunkID, d.chunkKind = "", ""
	waits := d.takeWaits(runID)
	if d.hasCost {
		if usage == nil {
			usage = &OUsage{}
		}
		usage.CostUSD = max(0, d.costLast-d.costBase)
	}
	shouldDrain := !d.closing && !d.steering && status != "interrupted" && len(d.pendingTurns) > 0
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	d.completeItem(chunk)
	d.writeRunEnd(runID, status, errText, usage)
	if shouldDrain {
		d.drainClientQueue()
	}
}

func (d *acpDriver) drainClientQueue() {
	d.mu.Lock()
	if d.closing || d.steering || d.runID != "" || len(d.pendingTurns) == 0 {
		d.mu.Unlock()
		return
	}
	next := d.pendingTurns[0]
	d.pendingTurns = d.pendingTurns[1:]
	runID := orchID("or_")
	done := d.resetTurnStateLocked(runID)
	d.mu.Unlock()
	if err := d.beginRun(runID, next.text, next.imgs); err != nil {
		d.mu.Lock()
		if d.runID == runID {
			d.runID = ""
			d.turnDone = nil
		}
		d.mu.Unlock()
		close(done)
		return
	}
	go d.runTurn(runID, next.text, next.imgs, done)
}

func (d *acpDriver) takeWaits(runID string) []*orchWait {
	var out []*orchWait
	for k, w := range d.waits {
		if runID == "" || w.runID == runID {
			out = append(out, w)
			delete(d.waits, k)
		}
	}
	return out
}

func (d *acpDriver) completeItem(id string) {
	if id == "" {
		return
	}
	d.m.store.flushDeltas(id)
	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(id)
		if err != nil || it.Status != "started" {
			return nil
		}
		it.Status, it.EndedAt = "completed", t.now
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

// note records a short "other" item in a run.
func (d *acpDriver) note(runID, text string) {
	if runID == "" {
		return
	}
	now := time.Now().UnixMilli()
	it := &OItem{ID: orchID(runID + ".n"), ThreadID: d.id, RunID: runID, Kind: "other", Status: "completed", Text: text, StartedAt: now, EndedAt: now}
	_ = d.m.store.write(func(t *orchTx) error { return d.emitItem(t, it) })
}

// acpMCPServers passes agent-monitor's MCP server (delegate tools) to session/new and session/load.
func (m *OrchManager) acpMCPServers(th *OThread) []any {
	srv := m.mcpServer()
	if srv == nil {
		return []any{}
	}
	env := []any{}
	for _, kv := range append(append([]string{}, srv.Env...), m.orchProcEnv(th)...) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env = append(env, map[string]any{"name": k, "value": v})
		}
	}
	args := srv.Args
	if args == nil {
		args = []string{}
	}
	return []any{map[string]any{"name": "agent-monitor", "command": srv.Command, "args": args, "env": env}}
}

type acpSessionResult struct {
	SessionID string `json:"sessionId"`
	Models    *struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
	Modes *struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	} `json:"modes"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
}

// ensureProcess spawns the agent, runs initialize and loads, resumes or creates the session.
func (d *acpDriver) ensureProcess(runID string) (*codexConn, string, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, "", errOrchClosed
	}
	if d.conn != nil && d.conn.alive() && d.sessionID != "" {
		c, s := d.conn, d.sessionID
		d.mu.Unlock()
		return c, s, nil
	}
	d.mu.Unlock()

	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return nil, "", err
	}
	agent, ok := d.m.acpAgent(th.Agent)
	if !ok {
		return nil, "", fmt.Errorf("agent %q is not in the registry", th.Agent)
	}
	cmd, err := d.m.acpCommand(agent, th)
	if err != nil {
		return nil, "", err
	}
	cmd.Dir = th.Cwd
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	for k, v := range agent.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN="+d.id)
	cmd.Env = append(cmd.Env, d.m.orchProcEnv(th)...)
	conn, err := startRPCConn(cmd, codexHandlers{notify: d.onNotify, request: d.onRequest, exit: d.onExit, trace: d.m.trace}, agent.Name, true)
	if err != nil {
		return nil, "", fmt.Errorf("start %s: %w", agent.Name, err)
	}
	d.mu.Lock()
	closing := d.closing
	if !closing {
		d.conn = conn
		d.subagents = map[string]*acpSubagent{}
	}
	d.mu.Unlock()
	fail := func(err error) (*codexConn, string, error) {
		d.mu.Lock()
		if d.conn == conn {
			d.conn = nil
		}
		d.mu.Unlock()
		go conn.kill()
		<-conn.done
		if errors.Is(err, errCodexExited) {
			return nil, "", errors.New(conn.exitSummary())
		}
		return nil, "", err
	}
	if closing {
		return fail(errOrchClosed)
	}
	ctx, cancel := d.ctx()
	defer cancel()
	meta := map[string]any{"parameterizedModelPicker": true, "subagents": true}
	res, err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": true, "writeTextFile": true},
			"terminal": false,
			"_meta":    meta,
		},
		"clientInfo": map[string]any{"name": "agent-monitor", "title": "agent-monitor", "version": "0.1.0"},
		"_meta":      meta,
	})
	if err != nil {
		return fail(fmt.Errorf("initialize: %s", acpErrText(err)))
	}
	var init struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession         bool                       `json:"loadSession"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
			PromptCapabilities  struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
		AuthMethods []struct {
			ID string `json:"id"`
		} `json:"authMethods"`
	}
	_ = json.Unmarshal(res, &init)
	d.m.agents.setImages(agent.ID, init.AgentCapabilities.PromptCapabilities.Image)
	if init.ProtocolVersion != 0 && init.ProtocolVersion != acpProtocolVersion {
		return fail(fmt.Errorf("%s speaks ACP protocol version %d; agent-monitor speaks %d", agent.Name, init.ProtocolVersion, acpProtocolVersion))
	}
	for _, am := range init.AuthMethods {
		if am.ID != acpCursorLogin {
			continue
		}
		if _, err := conn.call(ctx, "authenticate", map[string]any{"methodId": acpCursorLogin}); err != nil {
			if errors.Is(err, errCodexExited) {
				return fail(err)
			}
			return fail(fmt.Errorf("Cursor is not signed in: run cursor-agent login (%s)", acpErrText(err)))
		}
		break
	}
	mcp := d.m.acpMCPServers(th)
	var sr acpSessionResult
	sid := ""
	if th.NativeID != "" {
		method := ""
		switch {
		case init.AgentCapabilities.LoadSession:
			method = "session/load"
		case init.AgentCapabilities.SessionCapabilities["resume"] != nil:
			method = "session/resume"
		case agent.ID == "cursor":
			method = "session/load"
		}
		if method != "" {
			d.mu.Lock()
			d.loading = true
			d.mu.Unlock()
			res, err := conn.call(ctx, method, map[string]any{"sessionId": th.NativeID, "cwd": th.Cwd, "mcpServers": mcp})
			d.mu.Lock()
			d.loading = false
			d.mu.Unlock()
			if errors.Is(err, errCodexExited) {
				return fail(err)
			}
			if err == nil {
				_ = json.Unmarshal(res, &sr)
				sid = firstOf(sr.SessionID, th.NativeID)
			} else {
				d.note(runID, fmt.Sprintf("%s could not load the earlier session (%s): this run starts a new session, and the agent does not see the earlier messages.", agent.Name, acpErrText(err)))
			}
		} else {
			d.note(runID, agent.Name+" cannot load an earlier session: this run starts a new session, and the agent does not see the earlier messages.")
		}
	}
	if sid == "" {
		res, err := conn.call(ctx, "session/new", map[string]any{"cwd": th.Cwd, "mcpServers": mcp})
		if err != nil {
			return fail(fmt.Errorf("session/new: %s", acpErrText(err)))
		}
		_ = json.Unmarshal(res, &sr)
		if sr.SessionID == "" {
			return fail(errors.New("session/new returned no sessionId"))
		}
		sid = sr.SessionID
	}
	model := ""
	if sr.Models != nil {
		var ms []any
		for _, mm := range sr.Models.AvailableModels {
			ms = append(ms, map[string]any{"id": mm.ModelID, "name": mm.Name})
		}
		d.m.agents.setModels(agent.ID, ms)
		model = sr.Models.CurrentModelID
	}
	if th.Model != "" && th.Model != model {
		if _, err := conn.call(ctx, "session/set_model", map[string]any{"sessionId": sid, "modelId": th.Model}); err != nil {
			d.note(runID, "Model "+th.Model+" not set: "+acpErrText(err))
		} else {
			model = th.Model
		}
	}
	if th.PermissionMode == "plan" || threadReadOnly(th) {
		hasPlan := false
		if sr.Modes != nil {
			for _, md := range sr.Modes.AvailableModes {
				hasPlan = hasPlan || md.ID == "plan"
			}
		}
		var planErr error
		switch {
		case !hasPlan:
			planErr = fmt.Errorf("%s offers no plan mode", agent.Name)
		case sr.Modes.CurrentModeID != "plan":
			if _, err := conn.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": "plan"}); err != nil {
				planErr = fmt.Errorf("plan mode not set: %s", acpErrText(err))
			}
		}
		// A read-only thread never runs a turn whose agent may edit without asking.
		if planErr != nil && threadReadOnly(th) {
			return fail(fmt.Errorf("read-only thread not started: %v", planErr))
		}
		if planErr != nil {
			d.note(runID, "Plan mode not set: "+planErr.Error())
		}
	}
	var modeIDs []string
	if sr.Modes != nil {
		for _, md := range sr.Modes.AvailableModes {
			modeIDs = append(modeIDs, md.ID)
		}
		if !threadReadOnly(th) && th.PermissionMode != "plan" {
			d.mu.Lock()
			want := d.wantMode
			d.mu.Unlock()
			target := firstOf(want, th.PermissionMode)
			if wire, ok := acpSessionModeID(target, modeIDs); ok && wire != sr.Modes.CurrentModeID {
				if _, err := conn.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": wire}); err != nil {
					d.note(runID, "Mode "+wire+" not set: "+acpErrText(err))
				}
			}
		}
	}
	canListSessions := init.AgentCapabilities.SessionCapabilities["list"] != nil
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return fail(errOrchClosed)
	}
	d.sessionID = sid
	d.canListSessions = canListSessions
	if len(modeIDs) > 0 {
		d.modeIDs = modeIDs
	}
	if len(sr.ConfigOptions) > 0 {
		d.configOptions = append([]acpConfigOption(nil), sr.ConfigOptions...)
	}
	pendingCfg := make(map[string]string, len(d.wantConfig))
	for k, v := range d.wantConfig {
		pendingCfg[k] = v
	}
	d.mu.Unlock()
	if agent.ID == "cursor" {
		go func(c *codexConn) {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer rcancel()
			if models, err := acpConnListAvailableModels(rctx, c); err == nil && len(models) > 0 {
				cacheCursorACPModels(models)
				if d.m != nil && d.m.agents != nil {
					d.m.agents.setModels("cursor", cursorACPModelRows(models, ""))
				}
			}
		}(conn)
	}
	for k, v := range pendingCfg {
		wireID := d.resolveConfigID(k)
		if res, err := conn.call(ctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": wireID, "value": v}); err != nil {
			d.note(runID, "Config "+wireID+" not set: "+acpErrText(err))
		} else {
			d.applySetConfigResponse(res, wireID, k, v)
		}
	}
	d.m.setNative(d.id, sid)
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.NativeID = sid
		if model != "" {
			th.Model = model
		}
		if th.Status == "starting" || th.Status == "error" || th.Status == "idle" {
			th.Status = "running"
		}
		th.Error = ""
		d.putThreadTx(t, th)
		return nil
	})
	return conn, sid, nil
}

// acpConnListAvailableModels queries Cursor ACP's parameterized model catalog via cursor/list_available_models.
func acpConnListAvailableModels(ctx context.Context, conn *codexConn) ([]acpAvailableModel, error) {
	if conn == nil || !conn.alive() {
		return nil, errors.New("acp process is not running")
	}
	res, err := conn.call(ctx, "cursor/list_available_models", map[string]any{})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Models []acpAvailableModel `json:"models"`
	}
	if json.Unmarshal(res, &wrap) == nil && len(wrap.Models) > 0 {
		return wrap.Models, nil
	}
	var direct []acpAvailableModel
	if json.Unmarshal(res, &direct) == nil && len(direct) > 0 {
		return direct, nil
	}
	return wrap.Models, nil
}

func (d *acpDriver) acpListAvailableModels(ctx context.Context) ([]acpAvailableModel, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = d.ctx()
		defer cancel()
	}
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	models, err := acpConnListAvailableModels(ctx, conn)
	if err != nil {
		return nil, err
	}
	if len(models) > 0 {
		cacheCursorACPModels(models)
		if d.m != nil && d.m.agents != nil {
			d.m.agents.setModels("cursor", cursorACPModelRows(models, ""))
		}
	}
	return models, nil
}

// acpConnListSessions lists stored ACP sessions via session/list, always passing an absolute cwd.
func acpConnListSessions(ctx context.Context, conn *codexConn, cwd string) ([]acpSessionInfo, error) {
	if conn == nil || !conn.alive() {
		return nil, errors.New("acp process is not running")
	}
	absCwd := strings.TrimSpace(cwd)
	if absCwd == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			absCwd = wd
		} else {
			absCwd = "/"
		}
	} else if !filepath.IsAbs(absCwd) {
		if resolved, err := filepath.Abs(absCwd); err == nil {
			absCwd = resolved
		}
	}
	params := map[string]any{"cwd": absCwd}
	res, err := conn.call(ctx, "session/list", params)
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Sessions []acpSessionInfo `json:"sessions"`
	}
	if err := json.Unmarshal(res, &wrap); err != nil {
		return nil, err
	}
	return wrap.Sessions, nil
}

func (d *acpDriver) acpListSessions(ctx context.Context, cwd string) ([]acpSessionInfo, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = d.ctx()
		defer cancel()
	}
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	return acpConnListSessions(ctx, conn, cwd)
}

// interrupt sends session/cancel and clears queued turns; a non-responsive run ends after the grace period.
func (d *acpDriver) interrupt() error {
	d.mu.Lock()
	d.pendingTurns = nil
	conn, sid, runID := d.conn, d.sessionID, d.runID
	if conn == nil || runID == "" || sid == "" {
		d.mu.Unlock()
		return orchConflict("no running turn")
	}
	waits := d.takeWaits(runID)
	if d.cancelTimer == nil {
		d.cancelTimer = time.AfterFunc(d.m.acpCancelGraceOr(), func() {
			d.mu.Lock()
			stop := d.stopPrompt
			mine := d.runID == runID
			d.mu.Unlock()
			if !mine {
				return
			}
			if stop != nil {
				stop()
			}
			d.endRun(runID, "interrupted", "", nil)
		})
	}
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	if err := conn.notify("session/cancel", map[string]any{"sessionId": sid}); err != nil {
		return orchConflict("interrupt failed: " + err.Error())
	}
	return nil
}

func (m *OrchManager) acpCancelGraceOr() time.Duration {
	if m.acpCancelGrace > 0 {
		return m.acpCancelGrace
	}
	return 10 * time.Second
}

func (m *OrchManager) acpSteerCancelWait() time.Duration {
	if m != nil && m.acpCancelGrace > 0 && m.acpCancelGrace < 5*time.Second {
		return m.acpCancelGrace
	}
	return 5 * time.Second
}

func (d *acpDriver) close() {
	d.mu.Lock()
	d.closing = true
	d.pendingTurns = nil
	conn, runID := d.conn, d.runID
	d.runID = ""
	if d.cancelTimer != nil {
		d.cancelTimer.Stop()
		d.cancelTimer = nil
	}
	if d.stopPrompt != nil {
		d.stopPrompt()
		d.stopPrompt = nil
	}
	waits := d.takeWaits("")
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	d.writeClosed(runID)
	if conn != nil {
		conn.kill()
	}
}

func (d *acpDriver) shutdown() {
	d.mu.Lock()
	c := d.conn
	d.mu.Unlock()
	if c != nil {
		c.killFast()
	}
}

func (d *acpDriver) live() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closing && d.runID != "" && d.conn != nil && d.conn.alive()
}

func (d *acpDriver) procAlive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn != nil && d.conn.alive()
}

func (d *acpDriver) onExit(c *codexConn) {
	d.mu.Lock()
	if d.conn != c {
		d.mu.Unlock()
		return
	}
	defer d.m.noteProcEnd(d.id)
	d.conn = nil
	d.pendingTurns = nil
	d.subagents = map[string]*acpSubagent{}
	closing, runID := d.closing, d.runID
	d.runID = ""
	if d.cancelTimer != nil {
		d.cancelTimer.Stop()
		d.cancelTimer = nil
	}
	waits := d.takeWaits("")
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	if !closing && !d.m.stopping.Load() {
		d.writeExit(runID, c.exitSummary(), c.exitErr != nil)
	}
}
