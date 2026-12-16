package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pi (pi-mono coding agent) driven through `pi --mode rpc`: JSON lines on stdin and stdout.
const piInstallHint = "npm install -g @earendil-works/pi-coding-agent"

var piExitCodeRe = regexp.MustCompile(`Command exited with code (-?\d+)`)

var piThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

type piResp struct {
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type piModelInfo struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Name          string `json:"name,omitempty"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
}

type piSessionState struct {
	Model                 *piModelInfo `json:"model,omitempty"`
	ThinkingLevel         string       `json:"thinkingLevel"`
	IsStreaming           bool         `json:"isStreaming"`
	IsCompacting          bool         `json:"isCompacting"`
	SteeringMode          string       `json:"steeringMode,omitempty"`
	FollowUpMode          string       `json:"followUpMode,omitempty"`
	SessionFile           string       `json:"sessionFile,omitempty"`
	SessionID             string       `json:"sessionId"`
	SessionName           string       `json:"sessionName,omitempty"`
	AutoCompactionEnabled bool         `json:"autoCompactionEnabled"`
	MessageCount          int          `json:"messageCount"`
	PendingMessageCount   int          `json:"pendingMessageCount"`
}

type piContextUsage struct {
	Tokens        *int     `json:"tokens"`
	ContextWindow int      `json:"contextWindow"`
	Percent       *float64 `json:"percent"`
}

type piSessionTokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Total      int64 `json:"total"`
}

type piSessionStats struct {
	SessionFile       string          `json:"sessionFile,omitempty"`
	SessionID         string          `json:"sessionId"`
	UserMessages      int             `json:"userMessages"`
	AssistantMessages int             `json:"assistantMessages"`
	ToolCalls         int             `json:"toolCalls"`
	ToolResults       int             `json:"toolResults"`
	TotalMessages     int             `json:"totalMessages"`
	Tokens            piSessionTokens `json:"tokens"`
	Cost              float64         `json:"cost"`
	ContextUsage      *piContextUsage `json:"contextUsage,omitempty"`
}

type piCompactResult struct {
	Summary              string `json:"summary"`
	FirstKeptEntryID     string `json:"firstKeptEntryId"`
	TokensBefore         int64  `json:"tokensBefore"`
	EstimatedTokensAfter int64  `json:"estimatedTokensAfter,omitempty"`
}

type piForkResult struct {
	Text      string `json:"text"`
	Cancelled bool   `json:"cancelled"`
}

type piForkMessage struct {
	EntryID string `json:"entryId"`
	Text    string `json:"text"`
}

type piTreeNode struct {
	Entry          json.RawMessage `json:"entry"`
	Children       []piTreeNode    `json:"children"`
	Label          string          `json:"label,omitempty"`
	LabelTimestamp string          `json:"labelTimestamp,omitempty"`
}

type piSessionTree struct {
	Tree   []piTreeNode `json:"tree"`
	LeafID string       `json:"leafId"`
}

type piCommandInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Source      string          `json:"source"`
	SourceInfo  json.RawMessage `json:"sourceInfo,omitempty"`
}

type piWidget struct {
	Lines     []string `json:"lines"`
	Placement string   `json:"placement,omitempty"`
}

type piNotification struct {
	Message    string `json:"message"`
	NotifyType string `json:"notifyType,omitempty"`
	At         int64  `json:"at"`
}

type piExtensionUIReq struct {
	ID              string   `json:"id"`
	Method          string   `json:"method"`
	Title           string   `json:"title"`
	Message         string   `json:"message"`
	Options         []string `json:"options"`
	Placeholder     string   `json:"placeholder"`
	Prefill         string   `json:"prefill"`
	Timeout         int      `json:"timeout"`
	NotifyType      string   `json:"notifyType"`
	StatusKey       string   `json:"statusKey"`
	StatusText      string   `json:"statusText"`
	WidgetKey       string   `json:"widgetKey"`
	WidgetLines     []string `json:"widgetLines"`
	WidgetPlacement string   `json:"widgetPlacement"`
	Text            string   `json:"text"`
}

type piUIPending struct {
	runID string
	done  chan struct{}
}

// piDriver reuses the ACP driver's text chunks, run end and close; only the wire differs.
type piDriver struct {
	*acpDriver
	forkMu          sync.Mutex
	rmu             sync.Mutex
	reqN            int
	resp            map[string]chan piResp
	items           map[string]*OItem
	endTimer        *time.Timer
	aborting        bool
	usage           OUsage
	hasUsage        bool
	errText         string
	stopped         string
	queuedSteering  []string
	queuedFollowUp  []string
	modelInfo       *piModelInfo
	availModels     []piModelInfo
	thinkingLevel   string
	wantThinking    string
	availThinking   []string
	sessionFile     string
	sessionName     string
	steeringMode    string
	followUpMode    string
	compacting      bool
	autoCompaction  *bool
	autoRetry       *bool
	stats           *piSessionStats
	piCommands      []piCommandInfo
	uiPending       map[string]piUIPending
	uiStatus        map[string]string
	uiWidgets       map[string]piWidget
	uiNotifications []piNotification
	uiEditorText    string
	uiTitle         string
	bashBuf         strings.Builder
	watchCancel     context.CancelFunc
}

func newPiDriver(base orchBase, th *OThread) *piDriver {
	return &piDriver{
		acpDriver: newACPDriver(base, th),
		resp:      map[string]chan piResp{},
		items:     map[string]*OItem{},
		uiPending: map[string]piUIPending{},
		uiStatus:  map[string]string{},
		uiWidgets: map[string]piWidget{},
	}
}

// piSettleGrace is how long an agent_end waits for more work when pi sends no agent_settled (pi before 1.x).
var piSettleGrace = 1500 * time.Millisecond

func (d *piDriver) send(text string, imgs []orchImage) (string, error) {
	d.forkMu.Lock()
	defer d.forkMu.Unlock()
	return d.sendSerialized(text, imgs)
}

func (d *piDriver) sendSerialized(text string, imgs []orchImage) (string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" {
		d.mu.Unlock()
		return d.sendMidTurnSerialized("steer", text, imgs)
	}
	runID := orchID("or_")
	d.runID, d.chunkID, d.chunkKind, d.sawOutput = runID, "", "", false
	d.items, d.aborting, d.usage, d.hasUsage, d.errText, d.stopped = map[string]*OItem{}, false, OUsage{}, false, "", ""
	d.queuedSteering, d.queuedFollowUp = nil, nil
	d.mu.Unlock()
	if err := d.beginRun(runID, text, imgs); err != nil {
		d.mu.Lock()
		d.runID = ""
		d.mu.Unlock()
		return "", err
	}
	go d.runTurn(runID, text, imgs)
	return "turn", nil
}

// Steer sends a mid-turn steering message, or starts a new turn when idle.
func (d *piDriver) Steer(text string, imgs []orchImage) (string, error) {
	d.forkMu.Lock()
	defer d.forkMu.Unlock()
	return d.sendKindSerialized("steer", text, imgs)
}

// FollowUp queues a follow-up message for after the active turn, or starts a turn when idle.
func (d *piDriver) FollowUp(text string, imgs []orchImage) (string, error) {
	d.forkMu.Lock()
	defer d.forkMu.Unlock()
	return d.sendKindSerialized("follow_up", text, imgs)
}

func (d *piDriver) sendKindSerialized(kind, text string, imgs []orchImage) (string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	running := d.runID != ""
	d.mu.Unlock()
	if !running {
		return d.sendSerialized(text, imgs)
	}
	return d.sendMidTurnSerialized(kind, text, imgs)
}

func (d *piDriver) sendMidTurnSerialized(kind, text string, imgs []orchImage) (string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	conn, runID := d.conn, d.runID
	d.mu.Unlock()
	if runID == "" {
		return d.sendSerialized(text, imgs)
	}
	if conn == nil || !conn.alive() {
		return "", orchConflict("turn is starting; try again in a moment")
	}
	cmd, err := piMessageCmd(kind, text, imgs)
	if err != nil {
		return "", err
	}
	if _, err := d.request(conn, cmd); err != nil {
		return "", orchConflict(err.Error())
	}
	d.addUserItem(runID, text, imgs)
	if kind == "follow_up" {
		return "queued", nil
	}
	return "steer", nil
}

// QueuedMessages returns copies of the steering and follow-up queues reported by queue_update.
func (d *piDriver) QueuedMessages() (steering []string, followUp []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queuedSteering) > 0 {
		steering = append([]string(nil), d.queuedSteering...)
	}
	if len(d.queuedFollowUp) > 0 {
		followUp = append([]string(nil), d.queuedFollowUp...)
	}
	return steering, followUp
}

func (d *piDriver) runTurn(runID, text string, imgs []orchImage) {
	conn, err := d.ensurePi(runID)
	if err == nil {
		watchCtx, watchCancel := context.WithCancel(context.Background())
		d.mu.Lock()
		if d.watchCancel != nil {
			d.watchCancel()
		}
		d.watchCancel = watchCancel
		d.lastActive = time.Now()
		d.mu.Unlock()
		go d.watchPi(runID, watchCtx)
		var cmd map[string]any
		if cmd, err = piPromptCmd(text, imgs); err == nil {
			// Assign an RPC id and inspect disposition so handled slash commands finish immediately.
			r, reqErr := d.requestWithContext(context.Background(), conn, cmd, d.m.rpcTimeout)
			if reqErr != nil {
				if errors.Is(reqErr, errCodexExited) {
					return // the exit handler ends the run
				}
				err = reqErr
			} else {
				var ack struct {
					Disposition string `json:"disposition"`
				}
				_ = json.Unmarshal(r.Data, &ack)
				if strings.EqualFold(strings.TrimSpace(ack.Disposition), "handled") {
					d.mu.Lock()
					d.sawOutput = true
					d.mu.Unlock()
					d.finish(runID, "completed", "")
					return
				}
			}
		}
	}
	if err == nil {
		return
	}
	d.mu.Lock()
	mine := d.runID == runID
	if mine {
		d.runID = ""
		if d.watchCancel != nil {
			d.watchCancel()
			d.watchCancel = nil
		}
	}
	d.mu.Unlock()
	if mine {
		d.writeRunFailure(runID, err.Error(), true)
	}
}

func piPromptCmd(text string, ups []orchImage) (map[string]any, error) {
	return piMessageCmd("prompt", text, ups)
}

func piMessageCmd(kind, text string, ups []orchImage) (map[string]any, error) {
	pics, files := splitUploads(ups)
	cmd := map[string]any{"type": kind, "message": withFilePaths(text, files)}
	var images []any
	for _, im := range pics {
		data, err := imageBase64(im)
		if err != nil {
			return nil, err
		}
		images = append(images, map[string]any{"type": "image", "mimeType": im.Mime, "data": data})
	}
	if len(images) > 0 {
		cmd["images"] = images
	}
	return cmd, nil
}

// watchPi interrupts a run when pi sends nothing for acpTurnTimeoutMin.
func (d *piDriver) watchPi(runID string, ctx context.Context) {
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
		mine := d.runID == runID
		waiting := len(d.waits) > 0
		if waiting {
			d.lastActive = time.Now()
		}
		silent := time.Since(d.lastActive)
		d.mu.Unlock()
		if !mine {
			return
		}
		if !waiting && silent >= limit {
			d.note(runID, fmt.Sprintf("No output from the agent for %s: the turn was interrupted (setting acpTurnTimeoutMin).", limit.Round(time.Second)))
			_ = d.interrupt()
			return
		}
	}
}

// request sends one command and waits for its response line.
func (d *piDriver) request(conn *codexConn, cmd map[string]any) (piResp, error) {
	return d.requestWithTimeout(conn, cmd, d.m.rpcTimeout)
}

func (d *piDriver) requestWithTimeout(conn *codexConn, cmd map[string]any, timeout time.Duration) (piResp, error) {
	return d.requestWithContext(context.Background(), conn, cmd, timeout)
}

func (d *piDriver) requestWithContext(ctx context.Context, conn *codexConn, cmd map[string]any, timeout time.Duration) (piResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return piResp{}, err
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	d.rmu.Lock()
	d.reqN++
	id := "r" + strconv.Itoa(d.reqN)
	ch := make(chan piResp, 1)
	d.resp[id] = ch
	d.rmu.Unlock()
	defer func() {
		d.rmu.Lock()
		delete(d.resp, id)
		d.rmu.Unlock()
	}()
	cmd["id"] = id
	if err := conn.write(cmd); err != nil {
		return piResp{}, errCodexExited
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		if !r.Success {
			return r, errors.New(cmd["type"].(string) + ": " + r.Error)
		}
		return r, nil
	case <-conn.done:
		return piResp{}, errCodexExited
	case <-ctx.Done():
		return piResp{}, ctx.Err()
	case <-timer.C:
		return piResp{}, fmt.Errorf("pi %s timed out", cmd["type"])
	}
}

// ensurePi starts the pi process when none runs and records the session id as the native id.
func (d *piDriver) ensurePi(runID string) (*codexConn, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, errOrchClosed
	}
	if d.conn != nil && d.conn.alive() {
		c := d.conn
		d.mu.Unlock()
		return c, nil
	}
	wantThinking := d.wantThinking
	d.mu.Unlock()
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return nil, err
	}
	agent, ok := d.m.acpAgent(th.Agent)
	if !ok {
		return nil, fmt.Errorf("agent %q is not in the registry", th.Agent)
	}
	agent.Args = append([]string{}, agent.Args...)
	if th.NativeID != "" {
		agent.Args = append(agent.Args, "--session", piSessionArg(th.NativeID))
	}
	if th.Model != "" {
		agent.Args = append(agent.Args, "--model", th.Model)
	}
	if th.PermissionMode == "plan" || threadReadOnly(th) {
		agent.Args = append(agent.Args, "--tools", "read,grep,find,ls")
	}
	cmd, err := d.m.acpCommand(agent, th)
	if err != nil {
		return nil, err
	}
	cmd.Dir = th.Cwd
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN=1")
	cmd.Env = append(cmd.Env, d.m.orchProcEnv(th)...)
	conn, err := startRPCConn(cmd, codexHandlers{raw: d.onLine, exit: d.onExit, trace: d.m.trace}, agent.Name, false)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", agent.Name, err)
	}
	d.mu.Lock()
	closing := d.closing
	if !closing {
		d.conn = conn
	}
	d.mu.Unlock()
	fail := func(err error) (*codexConn, error) {
		d.mu.Lock()
		if d.conn == conn {
			d.conn = nil
		}
		d.mu.Unlock()
		go conn.kill()
		<-conn.done
		if errors.Is(err, errCodexExited) {
			return nil, errors.New(conn.exitSummary())
		}
		return nil, err
	}
	if closing {
		return fail(errOrchClosed)
	}
	r, err := d.request(conn, map[string]any{"type": "get_state"})
	if err != nil {
		return fail(err)
	}
	var st piSessionState
	_ = json.Unmarshal(r.Data, &st)
	native := firstOf(st.SessionID, th.NativeID)
	model := piModelString(st.Model)
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return fail(errOrchClosed)
	}
	d.applyStateLocked(&st, native)
	d.mu.Unlock()
	if st.ThinkingLevel != "" {
		setStoredThreadEffort(d.id, st.ThinkingLevel)
	}
	if wantThinking != "" && wantThinking != st.ThinkingLevel {
		if _, err := d.request(conn, map[string]any{"type": "set_thinking_level", "level": wantThinking}); err == nil {
			d.mu.Lock()
			d.thinkingLevel = wantThinking
			d.mu.Unlock()
			setStoredThreadEffort(d.id, wantThinking)
		}
	}
	if native != "" {
		d.m.setNative(d.id, native)
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.NativeID = native
		if th.Model == "" && model != "" {
			th.Model = model
		}
		if th.Title == "" && strings.TrimSpace(st.SessionName) != "" {
			th.Title = strings.TrimSpace(st.SessionName)
		}
		if runID != "" && (th.Status == "starting" || th.Status == "error" || th.Status == "idle") {
			th.Status = "running"
		}
		th.Error = ""
		d.putThreadTx(t, th)
		return nil
	})
	return conn, nil
}

func (d *piDriver) applyStateLocked(st *piSessionState, native string) {
	if native != "" {
		d.sessionID = native
	} else if st.SessionID != "" {
		d.sessionID = st.SessionID
	}
	if st.Model != nil && st.Model.ID != "" {
		cp := *st.Model
		d.modelInfo = &cp
	}
	if st.ThinkingLevel != "" {
		d.thinkingLevel = st.ThinkingLevel
	}
	if st.SessionFile != "" {
		d.sessionFile = st.SessionFile
	}
	if st.SessionName != "" {
		d.sessionName = st.SessionName
	}
	if st.SteeringMode != "" {
		d.steeringMode = st.SteeringMode
	}
	if st.FollowUpMode != "" {
		d.followUpMode = st.FollowUpMode
	}
	d.compacting = st.IsCompacting
}

func piModelString(m *piModelInfo) string {
	if m == nil || m.ID == "" {
		return ""
	}
	return strings.Trim(m.Provider+"/"+m.ID, "/")
}

// piSessionArg gives pi the session file when it is on disk, else the id; the id is also the watched session id.
func piSessionArg(id string) string {
	if m, _ := filepath.Glob(filepath.Join(piSessionsRoot(), "*", "*_"+id+".jsonl")); len(m) > 0 {
		return m[0]
	}
	return id
}

// Interrupt cancels the active turn, clearing queues and aborting bash/retry loops.
func (d *piDriver) Interrupt() error { return d.interrupt() }

// interrupt clears pending queues, cancels open UI waits, and sends abort_bash, abort_retry, and abort.
func (d *piDriver) interrupt() error {
	d.mu.Lock()
	conn, runID := d.conn, d.runID
	if conn == nil || runID == "" {
		d.mu.Unlock()
		return orchConflict("no running turn")
	}
	d.aborting = true
	d.queuedSteering, d.queuedFollowUp = nil, nil
	waits := d.takeWaits(runID)
	if d.cancelTimer == nil {
		d.cancelTimer = time.AfterFunc(d.m.acpCancelGraceOr(), func() { d.finish(runID, "interrupted", "") })
	}
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	_ = conn.write(map[string]any{"type": "clear_queue"})
	_ = conn.write(map[string]any{"type": "abort_bash"})
	_ = conn.write(map[string]any{"type": "abort_retry"})
	if err := conn.write(map[string]any{"type": "abort"}); err != nil {
		return orchConflict("interrupt failed: " + err.Error())
	}
	return nil
}

// GetState queries live session state via `get_state` and updates cached fields.
func (d *piDriver) GetState() (*piSessionState, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_state"})
	if err != nil {
		return nil, err
	}
	var st piSessionState
	if err := json.Unmarshal(r.Data, &st); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.applyStateLocked(&st, "")
	d.mu.Unlock()
	if st.ThinkingLevel != "" {
		setStoredThreadEffort(d.id, st.ThinkingLevel)
	}
	return &st, nil
}

// GetAvailableModels queries models via `get_available_models`.
func (d *piDriver) GetAvailableModels() ([]piModelInfo, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_available_models"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Models []piModelInfo `json:"models"`
	}
	if err := json.Unmarshal(r.Data, &out); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.availModels = append([]piModelInfo(nil), out.Models...)
	d.mu.Unlock()
	if d.m.agents != nil && len(out.Models) > 0 {
		rows := make([]any, 0, len(out.Models))
		for _, m := range out.Models {
			id := piModelString(&m)
			if id != "" {
				rows = append(rows, modelRow(id, m.Name))
			}
		}
		if len(rows) > 0 {
			d.m.agents.setModels("pi", rows)
		}
	}
	return out.Models, nil
}

// SetModel switches the Pi model via `set_model` (provider + modelId) and persists it on the thread.
func (d *piDriver) SetModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return orchBadRequest("model is required")
	}
	d.mu.Lock()
	conn := d.conn
	d.mu.Unlock()
	if conn != nil && conn.alive() {
		provider, modelID := d.resolvePiModel(conn, model)
		if provider == "" || modelID == "" {
			return orchBadRequest("pi model must include provider/modelId")
		}
		r, err := d.request(conn, map[string]any{"type": "set_model", "provider": provider, "modelId": modelID})
		if err != nil {
			return orchConflict("model not set: " + err.Error())
		}
		var m piModelInfo
		if json.Unmarshal(r.Data, &m) == nil && m.ID != "" {
			d.mu.Lock()
			d.modelInfo = &m
			d.mu.Unlock()
			model = piModelString(&m)
		} else {
			model = provider + "/" + modelID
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

func (d *piDriver) setModel(model string) error { return d.SetModel(model) }

func (d *piDriver) resolvePiModel(conn *codexConn, model string) (string, string) {
	if p, id, ok := strings.Cut(model, "/"); ok && p != "" && id != "" {
		return p, id
	}
	d.mu.Lock()
	avail := append([]piModelInfo(nil), d.availModels...)
	cur := d.modelInfo
	d.mu.Unlock()
	for _, m := range avail {
		if m.ID == model && m.Provider != "" {
			return m.Provider, m.ID
		}
	}
	if len(avail) == 0 && conn != nil && conn.alive() {
		if ms, err := d.GetAvailableModels(); err == nil {
			for _, m := range ms {
				if m.ID == model && m.Provider != "" {
					return m.Provider, m.ID
				}
			}
		}
	}
	if cur != nil && cur.Provider != "" {
		return cur.Provider, model
	}
	return "", ""
}

func validPiThinkingLevel(level string) bool {
	for _, l := range piThinkingLevels {
		if l == level {
			return true
		}
	}
	return false
}

// SetThinkingLevel switches thinking level live via `set_thinking_level` or saves it for next start.
func (d *piDriver) SetThinkingLevel(level string) error {
	level = strings.ToLower(strings.TrimSpace(level))
	if !validPiThinkingLevel(level) {
		return orchBadRequest("unsupported thinking level: " + level)
	}
	d.mu.Lock()
	d.wantThinking = level
	conn := d.conn
	d.mu.Unlock()
	if conn != nil && conn.alive() {
		if _, err := d.request(conn, map[string]any{"type": "set_thinking_level", "level": level}); err != nil {
			return orchConflict("thinking level not set: " + err.Error())
		}
	}
	d.mu.Lock()
	d.thinkingLevel = level
	d.mu.Unlock()
	setStoredThreadEffort(d.id, level)
	return nil
}

func (d *piDriver) SetEffort(level string) error { return d.SetThinkingLevel(level) }
func (d *piDriver) setEffort(level string) error { return d.SetThinkingLevel(level) }

// GetAvailableThinkingLevels queries supported thinking levels for the active model.
func (d *piDriver) GetAvailableThinkingLevels() ([]string, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_available_thinking_levels"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Levels []string `json:"levels"`
	}
	if err := json.Unmarshal(r.Data, &out); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.availThinking = append([]string(nil), out.Levels...)
	d.mu.Unlock()
	return out.Levels, nil
}

// GetSessionStats fetches live tokens, cost, and context usage via `get_session_stats`.
func (d *piDriver) GetSessionStats() (*piSessionStats, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_session_stats"})
	if err != nil {
		return nil, err
	}
	return d.storeStats(r.Data)
}

func (d *piDriver) storeStats(raw json.RawMessage) (*piSessionStats, error) {
	var st piSessionStats
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	d.mu.Lock()
	cp := copyPiStats(&st)
	d.stats = cp
	d.mu.Unlock()
	return copyPiStats(&st), nil
}

func copyPiStats(st *piSessionStats) *piSessionStats {
	if st == nil {
		return nil
	}
	cp := *st
	if st.ContextUsage != nil {
		cu := *st.ContextUsage
		if st.ContextUsage.Tokens != nil {
			v := *st.ContextUsage.Tokens
			cu.Tokens = &v
		}
		if st.ContextUsage.Percent != nil {
			v := *st.ContextUsage.Percent
			cu.Percent = &v
		}
		cp.ContextUsage = &cu
	}
	return &cp
}

// Stats returns the last cached session stats snapshot, or nil before any reading.
func (d *piDriver) Stats() *piSessionStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return copyPiStats(d.stats)
}

// ContextCap returns live context usage from Pi RPC stats when available.
func (d *piDriver) ContextCap() (ThreadContextCap, bool) {
	st := d.Stats()
	if st == nil || st.ContextUsage == nil || st.ContextUsage.ContextWindow <= 0 {
		return ThreadContextCap{}, false
	}
	cu := st.ContextUsage
	used := 0
	if cu.Tokens != nil {
		used = *cu.Tokens
	}
	pct := 0.0
	if cu.Percent != nil {
		pct = *cu.Percent
	} else if used > 0 {
		pct = float64(used) / float64(cu.ContextWindow) * 100
	}
	return ThreadContextCap{Used: used, Window: cu.ContextWindow, Percent: pct, Source: "pi-rpc"}, true
}

func (d *piDriver) refreshStatsAsync(conn *codexConn) {
	if conn == nil || !conn.alive() {
		return
	}
	go func() {
		r, err := d.requestWithTimeout(conn, map[string]any{"type": "get_session_stats"}, 2*time.Second)
		if err == nil {
			_, _ = d.storeStats(r.Data)
		}
	}()
}

// Compact triggers context compaction via `compact` and refreshes cached stats.
func (d *piDriver) Compact(customInstructions string) (*piCompactResult, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	cmd := map[string]any{"type": "compact"}
	if s := strings.TrimSpace(customInstructions); s != "" {
		cmd["customInstructions"] = s
	}
	r, err := d.request(conn, cmd)
	if err != nil {
		return nil, err
	}
	var res piCompactResult
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return nil, err
	}
	d.refreshStatsAsync(conn)
	return &res, nil
}

// Fork forks the session from entryID via `fork` and syncs the rebound session id.
func (d *piDriver) Fork(entryID string) (*piForkResult, error) {
	entryID = strings.TrimSpace(entryID)
	if entryID == "" {
		return nil, orchBadRequest("entryId is required")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "fork", "entryId": entryID})
	if err != nil {
		return nil, err
	}
	var res piForkResult
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return nil, err
	}
	if !res.Cancelled {
		d.syncAfterSessionSwitch()
	}
	return &res, nil
}

// getStateRaw queries live session state via `get_state` without mutating driver caches, SQLite, or native maps.
func (d *piDriver) getStateRaw(ctx context.Context) (*piSessionState, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "get_state"}, d.m.rpcTimeout)
	if err != nil {
		return nil, err
	}
	var st piSessionState
	if err := json.Unmarshal(r.Data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// forkRaw runs `fork` and immediately queries `get_state` without touching parent SQLite or m.natives.
func (d *piDriver) forkRaw(ctx context.Context, entryID string) (*piForkResult, *piSessionState, error) {
	entryID = strings.TrimSpace(entryID)
	if entryID == "" {
		return nil, nil, orchBadRequest("entryId is required")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, nil, err
	}
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "fork", "entryId": entryID}, d.m.rpcTimeout)
	if err != nil {
		return nil, nil, err
	}
	var res piForkResult
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return nil, nil, err
	}
	if res.Cancelled {
		return &res, nil, nil
	}
	st, err := d.getStateRaw(ctx)
	if err != nil {
		return &res, nil, err
	}
	return &res, st, nil
}

// switchSessionRaw switches the live Pi process without mutating parent SQLite or m.natives.
func (d *piDriver) switchSessionRaw(ctx context.Context, sessionPath string) (bool, *piSessionState, error) {
	sessionPath = strings.TrimSpace(sessionPath)
	if sessionPath == "" {
		return false, nil, orchBadRequest("sessionPath is required")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return false, nil, err
	}
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "switch_session", "sessionPath": sessionPath}, d.m.rpcTimeout)
	if err != nil {
		return false, nil, err
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return false, nil, err
	}
	if res.Cancelled {
		return true, nil, nil
	}
	st, err := d.getStateRaw(ctx)
	if err != nil {
		return false, nil, err
	}
	return false, st, nil
}

// GetForkMessages lists user messages eligible as fork points via `get_fork_messages`.
func (d *piDriver) GetForkMessages() ([]piForkMessage, error) {
	return d.getForkMessagesCtx(context.Background())
}

func (d *piDriver) getForkMessagesCtx(ctx context.Context) ([]piForkMessage, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "get_fork_messages"}, d.m.rpcTimeout)
	if err != nil {
		return nil, err
	}
	var out struct {
		Messages []piForkMessage `json:"messages"`
	}
	if err := json.Unmarshal(r.Data, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// SwitchSession switches the live Pi process to another session file via `switch_session`.
func (d *piDriver) SwitchSession(sessionPath string) (bool, error) {
	sessionPath = strings.TrimSpace(sessionPath)
	if sessionPath == "" {
		return false, orchBadRequest("sessionPath is required")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return false, err
	}
	r, err := d.request(conn, map[string]any{"type": "switch_session", "sessionPath": sessionPath})
	if err != nil {
		return false, err
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	if err := json.Unmarshal(r.Data, &res); err != nil {
		return false, err
	}
	if !res.Cancelled {
		d.syncAfterSessionSwitch()
	}
	return res.Cancelled, nil
}

// forkForChild forks Pi into a child session without mutating the parent SQLite row or native mapping.
func (d *piDriver) forkForChild(ctx context.Context, parent *OThread, entryID string) (string, error) {
	d.forkMu.Lock()
	defer d.forkMu.Unlock()

	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" {
		d.mu.Unlock()
		return "", orchConflict("cannot fork while a turn is running")
	}
	d.mu.Unlock()

	st, err := d.getStateRaw(ctx)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	oldFile := strings.TrimSpace(d.sessionFile)
	oldNative := firstOf(strings.TrimSpace(parent.NativeID), strings.TrimSpace(d.sessionID))
	d.mu.Unlock()
	if st != nil {
		if oldFile == "" {
			oldFile = strings.TrimSpace(st.SessionFile)
		}
		if oldNative == "" {
			oldNative = strings.TrimSpace(st.SessionID)
		}
	}
	if oldFile == "" && oldNative != "" {
		if cand := strings.TrimSpace(piSessionArg(oldNative)); cand != "" && cand != oldNative {
			oldFile = cand
		}
	}
	if oldNative == "" {
		return "", orchConflict("pi fork requires a parent session id")
	}
	fi, statErr := os.Stat(oldFile)
	if oldFile == "" || statErr != nil || fi.IsDir() {
		return "", orchConflict("pi fork requires an existing parent session file")
	}

	entryID = strings.TrimSpace(entryID)
	if entryID == "" {
		msgs, merr := d.getForkMessagesCtx(ctx)
		if merr != nil {
			return "", merr
		}
		if len(msgs) == 0 {
			return "", orchConflict("no forkable message in Pi session")
		}
		entryID = msgs[len(msgs)-1].EntryID
	}

	res, forkedState, ferr := d.forkRaw(ctx, entryID)
	if ferr != nil {
		if res != nil && !res.Cancelled {
			// The fork RPC already switched the live process; drop conn so parent is never attached to the child.
			d.dropConn()
		}
		return "", ferr
	}
	if res != nil && res.Cancelled {
		return "", orchConflict("pi fork was cancelled")
	}

	forkedNative := ""
	if forkedState != nil {
		forkedNative = strings.TrimSpace(forkedState.SessionID)
	}
	if forkedNative == "" || forkedNative == oldNative {
		d.dropConn()
		return "", orchConflict("pi fork did not produce a distinct child session id")
	}

	cancelled, backState, serr := d.switchSessionRaw(ctx, oldFile)
	if serr != nil {
		d.dropConn()
		return "", fmt.Errorf("pi fork could not reattach parent session: %w", serr)
	}
	if cancelled {
		d.dropConn()
		return "", orchConflict("pi fork could not reattach parent session: switch_session was cancelled")
	}
	if backState == nil || strings.TrimSpace(backState.SessionID) != oldNative {
		got := ""
		if backState != nil {
			got = strings.TrimSpace(backState.SessionID)
		}
		d.dropConn()
		return "", orchConflict(fmt.Sprintf("pi fork reattached unexpected parent session %q (want %q)", got, oldNative))
	}

	d.mu.Lock()
	d.sessionID = oldNative
	d.sessionFile = firstOf(strings.TrimSpace(backState.SessionFile), oldFile)
	d.mu.Unlock()
	return forkedNative, nil
}

func (d *piDriver) dropConn() {
	d.mu.Lock()
	c := d.conn
	d.conn = nil
	d.mu.Unlock()
	if c != nil {
		go c.kill()
	}
}

func (d *piDriver) syncAfterSessionSwitch() {
	st, err := d.GetState()
	if err != nil || st == nil {
		return
	}
	if st.SessionID != "" {
		d.m.setNative(d.id, st.SessionID)
	}
	model := piModelString(st.Model)
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		if st.SessionID != "" {
			th.NativeID = st.SessionID
		}
		if model != "" {
			th.Model = model
		}
		if strings.TrimSpace(st.SessionName) != "" {
			th.Title = strings.TrimSpace(st.SessionName)
		}
		d.putThreadTx(t, th)
		return nil
	})
}

// GetTree returns the full branching session tree and active leaf id via `get_tree`.
func (d *piDriver) GetTree() (*piSessionTree, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_tree"})
	if err != nil {
		return nil, err
	}
	var tree piSessionTree
	if err := json.Unmarshal(r.Data, &tree); err != nil {
		return nil, err
	}
	return &tree, nil
}

// GetCommands lists extension, prompt, and skill slash commands via `get_commands`.
func (d *piDriver) GetCommands() ([]piCommandInfo, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.request(conn, map[string]any{"type": "get_commands"})
	if err != nil {
		return nil, err
	}
	var out struct {
		Commands []piCommandInfo `json:"commands"`
	}
	if err := json.Unmarshal(r.Data, &out); err != nil {
		return nil, err
	}
	acpCmds := make([]acpCommand, 0, len(out.Commands))
	for _, c := range out.Commands {
		acpCmds = append(acpCmds, acpCommand{Name: c.Name, Description: c.Description})
	}
	d.mu.Lock()
	d.piCommands = append([]piCommandInfo(nil), out.Commands...)
	d.commands = acpCmds
	d.mu.Unlock()
	return out.Commands, nil
}

// UIStatus returns a copy of non-blocking extension status entries set by `setStatus`.
func (d *piDriver) UIStatus() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]string, len(d.uiStatus))
	for k, v := range d.uiStatus {
		out[k] = v
	}
	return out
}

// UIWidgets returns a copy of non-blocking extension widgets set by `setWidget`.
func (d *piDriver) UIWidgets() map[string]piWidget {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]piWidget, len(d.uiWidgets))
	for k, v := range d.uiWidgets {
		out[k] = piWidget{Lines: append([]string(nil), v.Lines...), Placement: v.Placement}
	}
	return out
}

// UIEditorText returns the latest text pushed via `set_editor_text`.
func (d *piDriver) UIEditorText() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.uiEditorText
}

// UINotifications returns a copy of non-blocking notifications received via `notify`.
func (d *piDriver) UINotifications() []piNotification {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]piNotification(nil), d.uiNotifications...)
}

// finish ends the run once. An empty status picks the one the events gave.
func (d *piDriver) finish(runID, status, errText string) {
	d.mu.Lock()
	if d.endTimer != nil {
		d.endTimer.Stop()
		d.endTimer = nil
	}
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	if d.watchCancel != nil {
		d.watchCancel()
		d.watchCancel = nil
	}
	if status == "" {
		status = "completed"
		switch {
		case d.aborting || d.stopped == "aborted":
			status = "interrupted"
		case d.stopped == "error" || d.errText != "":
			status, errText = "failed", firstOf(errText, d.errText, "The agent stopped with an error.")
		}
	}
	var usage *OUsage
	if d.hasUsage {
		u := d.usage
		usage = &u
	}
	quiet := !d.sawOutput && len(d.items) == 0
	waits := d.takeWaits(runID)
	var pending []chan struct{}
	for _, p := range d.uiPending {
		if runID == "" || p.runID == runID {
			pending = append(pending, p.done)
		}
	}
	conn := d.conn
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	if len(pending) > 0 {
		// Wait briefly so cancelled extension_ui_response lines reach stdin before run.ended fires.
		dctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
	drainPending:
		for _, ch := range pending {
			select {
			case <-ch:
			case <-dctx.Done():
				break drainPending
			}
		}
	}
	if status == "completed" && quiet {
		errText = "The agent ended the turn without any output. Check that it is logged in and that its model works."
	}
	d.endRun(runID, status, errText, usage)
	if status == "completed" {
		d.refreshStatsAsync(conn)
	}
}

// onLine handles one stdout line: a response to a command or a session event.
func (d *piDriver) onLine(c *codexConn, line []byte) {
	var ev struct {
		Type             string          `json:"type"`
		ID               string          `json:"id"`
		Command          string          `json:"command"`
		Method           string          `json:"method"`
		Success          *bool           `json:"success"`
		Error            string          `json:"error"`
		Data             json.RawMessage `json:"data"`
		ToolCallID       string          `json:"toolCallId"`
		ParentToolCallID string          `json:"parentToolCallId"`
		ToolName         string          `json:"toolName"`
		Args             map[string]any  `json:"args"`
		Result           json.RawMessage `json:"result"`
		Partial          json.RawMessage `json:"partialResult"`
		IsError          bool            `json:"isError"`
		Messages         []piEndMessage  `json:"messages"`
		WillRetry        bool            `json:"willRetry"`
		Aborted          bool            `json:"aborted"`
		FinalError       string          `json:"finalError"`
		ErrorMessage     string          `json:"errorMessage"`
		ExtensionPath    string          `json:"extensionPath"`
		Event            string          `json:"event"`
		Chunk            string          `json:"chunk"`
		Output           string          `json:"output"`
		Stdout           string          `json:"stdout"`
		Stderr           string          `json:"stderr"`
		EntryID          string          `json:"entryId"`
		Entry            json.RawMessage `json:"entry"`
		Steering         []string        `json:"steering"`
		FollowUp         []string        `json:"followUp"`
		Level            string          `json:"level"`
		Name             string          `json:"name"`
		Title            string          `json:"title"`
		Message          string          `json:"message"`
		Options          []string        `json:"options"`
		Placeholder      string          `json:"placeholder"`
		Prefill          string          `json:"prefill"`
		Timeout          int             `json:"timeout"`
		NotifyType       string          `json:"notifyType"`
		StatusKey        string          `json:"statusKey"`
		StatusText       string          `json:"statusText"`
		WidgetKey        string          `json:"widgetKey"`
		WidgetLines      []string        `json:"widgetLines"`
		WidgetPlacement  string          `json:"widgetPlacement"`
		Text             string          `json:"text"`
		AME              struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		} `json:"assistantMessageEvent"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	d.touch()
	d.mu.Lock()
	runID := d.runID
	d.mu.Unlock()
	switch ev.Type {
	case "response":
		resp := piResp{
			Success: ev.Success != nil && *ev.Success,
			Error:   ev.Error,
			Data:    ev.Data,
		}
		d.rmu.Lock()
		ch := d.resp[ev.ID]
		d.rmu.Unlock()
		if ch != nil {
			ch <- resp
		} else if ev.Command == "prompt" && runID != "" {
			if !resp.Success {
				d.finish(runID, "failed", "pi rejected the prompt: "+resp.Error)
			} else {
				var ack struct {
					Disposition string `json:"disposition"`
				}
				_ = json.Unmarshal(resp.Data, &ack)
				if strings.EqualFold(strings.TrimSpace(ack.Disposition), "handled") {
					d.mu.Lock()
					d.sawOutput = true
					d.mu.Unlock()
					d.finish(runID, "completed", "")
				}
			}
		}
	case "extension_ui_request":
		req := piExtensionUIReq{
			ID: ev.ID, Method: ev.Method, Title: ev.Title, Message: ev.Message,
			Options: ev.Options, Placeholder: ev.Placeholder, Prefill: ev.Prefill,
			Timeout: ev.Timeout, NotifyType: ev.NotifyType, StatusKey: ev.StatusKey,
			StatusText: ev.StatusText, WidgetKey: ev.WidgetKey, WidgetLines: ev.WidgetLines,
			WidgetPlacement: ev.WidgetPlacement, Text: ev.Text,
		}
		d.dispatchExtensionUI(c, runID, req)
	case "extension_error":
		msg := firstOf(strings.TrimSpace(ev.Error), strings.TrimSpace(ev.ErrorMessage), strings.TrimSpace(ev.Message), "Pi extension error")
		src := strings.Trim(strings.Join([]string{strings.TrimSpace(ev.ExtensionPath), strings.TrimSpace(ev.Event)}, ":"), ":")
		noteText := msg
		if src != "" {
			noteText = fmt.Sprintf("Extension error (%s): %s", src, msg)
		}
		if runID != "" {
			d.note(runID, noteText)
		}
		_ = d.m.store.write(func(t *orchTx) error {
			t.emit(d.id, "pi.extension_error", map[string]any{
				"extensionPath": ev.ExtensionPath,
				"event":         ev.Event,
				"error":         msg,
			})
			return nil
		})
	case "bash_execution_update":
		chunk := firstOf(ev.Chunk, ev.Output, ev.Stdout, ev.Stderr)
		d.onBashExecutionUpdate(runID, ev.ToolCallID, ev.Command, chunk)
	case "entry_appended":
		_ = d.m.store.write(func(t *orchTx) error {
			t.emit(d.id, "pi.entry_appended", map[string]any{
				"entryId": ev.EntryID,
				"entry":   ev.Entry,
			})
			return nil
		})
	case "queue_update":
		d.onQueueUpdate(ev.Steering, ev.FollowUp)
	case "thinking_level_changed":
		if ev.Level != "" {
			d.mu.Lock()
			d.thinkingLevel = ev.Level
			d.mu.Unlock()
			setStoredThreadEffort(d.id, ev.Level)
		}
	case "session_info_changed":
		if title := strings.TrimSpace(ev.Name); title != "" {
			d.mu.Lock()
			d.sessionName = title
			d.mu.Unlock()
			d.updateTitle(title)
		}
	case "agent_start", "auto_retry_start":
		d.stopEndTimer()
	case "compaction_start":
		d.stopEndTimer()
		d.mu.Lock()
		d.compacting = true
		d.mu.Unlock()
	case "compaction_end":
		d.mu.Lock()
		d.compacting = false
		d.mu.Unlock()
		if ev.WillRetry {
			d.stopEndTimer()
		}
		if runID != "" {
			if ev.ErrorMessage != "" {
				d.note(runID, "Compaction failed: "+ev.ErrorMessage)
			} else if ev.WillRetry {
				d.note(runID, "Context compacted; retrying turn.")
			} else if !ev.Aborted {
				d.note(runID, "Context compacted.")
			}
		}
		if !ev.Aborted {
			d.refreshStatsAsync(c)
		}
	case "message_update":
		switch ev.AME.Type {
		case "text_delta":
			d.chunk(runID, "agent", ev.AME.Delta)
		case "thinking_delta":
			d.chunk(runID, "reasoning", ev.AME.Delta)
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		if runID != "" {
			d.toolEvent(runID, ev.Type, ev.ToolCallID, ev.ParentToolCallID, ev.ToolName, ev.Args, firstRaw(ev.Result, ev.Partial), ev.IsError)
		}
	case "agent_end":
		d.onAgentEnd(runID, ev.Messages, ev.WillRetry)
	case "agent_settled":
		if ev.Aborted {
			d.mu.Lock()
			d.aborting = true
			d.mu.Unlock()
		}
		d.finish(runID, "", "")
	case "auto_retry_end":
		failed := (ev.Success != nil && !*ev.Success) || strings.TrimSpace(ev.FinalError) != ""
		if failed {
			errMsg := firstOf(strings.TrimSpace(ev.FinalError), "Auto-retry failed.")
			d.mu.Lock()
			d.errText = errMsg
			d.mu.Unlock()
			d.finish(runID, "failed", errMsg)
		}
	}
}

func (d *piDriver) onBashExecutionUpdate(runID, callID, command, chunk string) {
	if chunk == "" {
		return
	}
	d.mu.Lock()
	if d.bashBuf.Len()+len(chunk) <= orchOutputCap {
		d.bashBuf.WriteString(chunk)
	}
	d.mu.Unlock()
	if runID != "" && callID != "" {
		d.mu.Lock()
		it := d.items[callID]
		if it == nil {
			it = &OItem{ID: runID + ".t." + callID, ThreadID: d.id, RunID: runID, Kind: "command", Command: command, Text: command, Status: "started"}
			d.items[callID] = it
		}
		next := it.Output + chunk
		if len(next) > orchOutputCap {
			next = next[len(next)-orchOutputCap:]
		}
		it.Output = next
		d.sawOutput = true
		snap := *it
		d.mu.Unlock()
		_ = d.m.store.write(func(t *orchTx) error {
			prev, err := t.item(snap.ID)
			snap.StartedAt = t.now
			if err == nil {
				snap.StartedAt = prev.StartedAt
			}
			return t.putItem(&snap)
		})
	}
	_ = d.m.store.write(func(t *orchTx) error {
		t.emit(d.id, "pi.bash_update", map[string]any{
			"toolCallId": callID,
			"command":    command,
			"chunk":      chunk,
		})
		return nil
	})
}

func (d *piDriver) onQueueUpdate(steering, followUp []string) {
	st := append([]string(nil), steering...)
	fu := append([]string(nil), followUp...)
	d.mu.Lock()
	d.queuedSteering = st
	d.queuedFollowUp = fu
	d.mu.Unlock()
	if st == nil {
		st = []string{}
	}
	if fu == nil {
		fu = []string{}
	}
	_ = d.m.store.write(func(t *orchTx) error {
		t.emit(d.id, "pi.queue_updated", map[string]any{"steering": st, "followUp": fu})
		return nil
	})
}

func (d *piDriver) updateTitle(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		return
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil || th.Title == title {
			return err
		}
		th.Title = title
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *piDriver) dispatchExtensionUI(c *codexConn, runID string, req piExtensionUIReq) {
	switch req.Method {
	case "notify", "setStatus", "setWidget", "setTitle", "set_editor_text":
		d.handleExtensionUINotify(runID, req)
		return
	case "confirm", "select", "input", "editor":
		if req.ID == "" {
			return
		}
		waitKey := "ui." + req.ID
		var ctx context.Context
		var cancel context.CancelFunc
		if req.Timeout > 0 {
			ctx, cancel = context.WithTimeout(context.Background(), time.Duration(req.Timeout)*time.Millisecond)
		} else {
			ctx, cancel = context.WithCancel(context.Background())
		}
		done := make(chan struct{})
		d.mu.Lock()
		d.waits[waitKey] = &orchWait{cancel: cancel, runID: runID}
		d.uiPending[waitKey] = piUIPending{runID: runID, done: done}
		d.mu.Unlock()
		go d.handleExtensionUIDialog(c, runID, req, waitKey, ctx, cancel, done)
	}
}

func (d *piDriver) handleExtensionUINotify(runID string, req piExtensionUIReq) {
	switch req.Method {
	case "notify":
		msg := strings.TrimSpace(req.Message)
		if msg == "" {
			return
		}
		d.mu.Lock()
		d.uiNotifications = append(d.uiNotifications, piNotification{
			Message: msg, NotifyType: req.NotifyType, At: time.Now().UnixMilli(),
		})
		if len(d.uiNotifications) > 50 {
			d.uiNotifications = d.uiNotifications[len(d.uiNotifications)-50:]
		}
		d.mu.Unlock()
		if runID != "" {
			prefix := ""
			if req.NotifyType == "warning" || req.NotifyType == "error" {
				prefix = "[" + req.NotifyType + "] "
			}
			d.note(runID, prefix+msg)
		}
	case "setStatus":
		if req.StatusKey == "" {
			return
		}
		d.mu.Lock()
		if req.StatusText == "" {
			delete(d.uiStatus, req.StatusKey)
		} else {
			d.uiStatus[req.StatusKey] = req.StatusText
		}
		d.mu.Unlock()
	case "setWidget":
		if req.WidgetKey == "" {
			return
		}
		d.mu.Lock()
		if len(req.WidgetLines) == 0 {
			delete(d.uiWidgets, req.WidgetKey)
		} else {
			d.uiWidgets[req.WidgetKey] = piWidget{
				Lines:     append([]string(nil), req.WidgetLines...),
				Placement: req.WidgetPlacement,
			}
		}
		d.mu.Unlock()
	case "setTitle":
		title := strings.TrimSpace(req.Title)
		if title == "" {
			return
		}
		d.mu.Lock()
		d.uiTitle = title
		d.mu.Unlock()
		d.updateTitle(title)
	case "set_editor_text":
		d.mu.Lock()
		d.uiEditorText = req.Text
		d.mu.Unlock()
	}
}

func (d *piDriver) handleExtensionUIDialog(c *codexConn, runID string, req piExtensionUIReq, waitKey string, ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer func() {
		cancel()
		d.mu.Lock()
		delete(d.waits, waitKey)
		if cur, ok := d.uiPending[waitKey]; ok && cur.done == done {
			delete(d.uiPending, waitKey)
		}
		d.mu.Unlock()
		close(done)
	}()
	sendResp := func(resp map[string]any) {
		resp["type"] = "extension_ui_response"
		resp["id"] = req.ID
		_ = c.write(resp)
	}
	if ctx.Err() != nil || d.m.approvals == nil {
		sendResp(map[string]any{"cancelled": true})
		return
	}
	th, err := d.m.store.Thread(d.id)
	if err != nil {
		sendResp(map[string]any{"cancelled": true})
		return
	}
	a, reqKind := d.buildPiUIApproval(th, req)
	dec, outcome := d.awaitApproval(ctx, a, runID, "", reqKind, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.runID != ""
	})
	sendResp(piUIResponse(req, dec, outcome))
}

func (d *piDriver) buildPiUIApproval(th *OThread, req piExtensionUIReq) (*Approval, string) {
	switch req.Method {
	case "confirm":
		input := map[string]any{"method": "confirm", "title": req.Title, "message": req.Message}
		a := d.newApproval(th, firstOf(req.Title, "Confirm"), input)
		a.Kind = "permission"
		a.Summary = clipString(firstOf(req.Message, req.Title, "Confirm"), 300)
		a.AlwaysOK = false
		a.noAutoAllow = true
		return a, "permission"
	case "select":
		opts := make([]any, 0, len(req.Options))
		for i, o := range req.Options {
			opts = append(opts, map[string]any{"id": strconv.Itoa(i), "label": o})
		}
		q := map[string]any{
			"id": req.ID, "header": "Select", "question": firstOf(req.Title, "Select an option"),
			"options": opts, "multiSelect": false, "isOther": false,
		}
		input := map[string]any{"method": "select", "title": req.Title, "options": req.Options, "questions": []any{q}}
		a := d.newApproval(th, "AskUserQuestion", input)
		a.Kind = "question"
		a.Questions = normalizeQuestions(input["questions"])
		a.Summary = clipString(firstOf(req.Title, "Select an option"), 300)
		a.noAutoAllow = true
		return a, "question"
	default: // input, editor
		q := map[string]any{
			"id": req.ID, "header": req.Method, "question": firstOf(req.Title, "Enter input"),
			"options": []any{}, "multiSelect": false, "isOther": true,
		}
		if req.Placeholder != "" {
			q["placeholder"] = req.Placeholder
		}
		if req.Prefill != "" {
			q["prefill"] = req.Prefill
		}
		input := map[string]any{
			"method": req.Method, "title": req.Title, "placeholder": req.Placeholder,
			"prefill": req.Prefill, "questions": []any{q},
		}
		a := d.newApproval(th, "AskUserQuestion", input)
		a.Kind = "question"
		a.Questions = normalizeQuestions(input["questions"])
		a.Summary = clipString(firstOf(req.Title, "Enter input"), 300)
		a.noAutoAllow = true
		return a, "question"
	}
}

func piUIResponse(req piExtensionUIReq, dec approvalDecision, outcome string) map[string]any {
	if outcome == "canceled" || outcome == "timeout" {
		return map[string]any{"cancelled": true}
	}
	switch req.Method {
	case "confirm":
		return map[string]any{"confirmed": dec.Behavior == "allow"}
	case "select":
		if dec.Behavior != "allow" {
			return map[string]any{"cancelled": true}
		}
		val := piPickAnswer(req, dec)
		if val == "" {
			return map[string]any{"cancelled": true}
		}
		val = piMatchOption(req.Options, val)
		return map[string]any{"value": val}
	default: // input, editor
		if dec.Behavior != "allow" {
			return map[string]any{"cancelled": true}
		}
		val, ok := piPickTextAnswer(req, dec)
		if !ok {
			return map[string]any{"cancelled": true}
		}
		return map[string]any{"value": val}
	}
}

func piPickAnswer(req piExtensionUIReq, dec approvalDecision) string {
	if v := strings.TrimSpace(dec.Answers[req.ID]); v != "" {
		return v
	}
	if req.Title != "" {
		if v := strings.TrimSpace(dec.Answers[req.Title]); v != "" {
			return v
		}
	}
	for _, v := range dec.Answers {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	if v := strings.TrimSpace(dec.OptionID); v != "" {
		return v
	}
	return strings.TrimSpace(dec.Message)
}

func piMatchOption(options []string, raw string) string {
	for _, o := range options {
		if o == raw {
			return o
		}
	}
	for _, o := range options {
		if strings.EqualFold(o, raw) {
			return o
		}
	}
	if idx, err := strconv.Atoi(raw); err == nil && idx >= 0 && idx < len(options) {
		return options[idx]
	}
	return raw
}

func piPickTextAnswer(req piExtensionUIReq, dec approvalDecision) (string, bool) {
	if v, ok := dec.Answers[req.ID]; ok {
		return v, true
	}
	if req.Title != "" {
		if v, ok := dec.Answers[req.Title]; ok {
			return v, true
		}
	}
	for _, v := range dec.Answers {
		return v, true
	}
	if dec.UpdatedInput != nil {
		if v, ok := dec.UpdatedInput["value"].(string); ok {
			return v, true
		}
	}
	if dec.Message != "" {
		return dec.Message, true
	}
	return "", false
}

func firstRaw(vals ...json.RawMessage) json.RawMessage {
	for _, v := range vals {
		if len(v) > 0 {
			return v
		}
	}
	return nil
}

func (d *piDriver) stopEndTimer() {
	d.mu.Lock()
	if d.endTimer != nil {
		d.endTimer.Stop()
		d.endTimer = nil
	}
	d.mu.Unlock()
}

type piEndMessage struct {
	Role         string `json:"role"`
	StopReason   string `json:"stopReason"`
	ErrorMessage string `json:"errorMessage"`
	Usage        *struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

// onAgentEnd sums usage and records the last stop reason; the run ends on agent_settled or after a grace period.
func (d *piDriver) onAgentEnd(runID string, msgs []piEndMessage, willRetry bool) {
	if runID == "" {
		return
	}
	d.mu.Lock()
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		d.stopped, d.errText = m.StopReason, m.ErrorMessage
		if u := m.Usage; u != nil {
			d.hasUsage = true
			d.usage.InTokens += u.Input + u.CacheRead + u.CacheWrite
			d.usage.OutTokens += u.Output
			d.usage.CostUSD += u.Cost.Total
		}
	}
	if d.stopped != "error" {
		d.errText = ""
	}
	if !willRetry && d.endTimer == nil {
		d.endTimer = time.AfterFunc(piSettleGrace, func() { d.finish(runID, "", "") })
	}
	d.mu.Unlock()
}

// toolEvent writes the item of one pi tool call in the shapes the UI renders.
func (d *piDriver) toolEvent(runID, typ, callID, parentCallID, name string, args map[string]any, result json.RawMessage, isErr bool) {
	d.closeChunk()
	d.mu.Lock()
	it := d.items[callID]
	if it == nil {
		it = &OItem{ID: runID + ".t." + callID, ThreadID: d.id, RunID: runID, Status: "started"}
		d.items[callID] = it
	}
	if parentCallID != "" && it.ParentID == "" {
		it.ParentID = runID + ".t." + parentCallID
	}
	d.sawOutput = true
	d.mu.Unlock()
	th, _ := d.m.store.Thread(d.id)
	cwd := ""
	if th != nil {
		cwd = th.Cwd
	}
	if args != nil || it.Kind == "" {
		piFillTool(it, name, args, cwd)
	}
	if out := piResultText(result); out != "" {
		if len(out) > orchOutputCap {
			out = out[len(out)-orchOutputCap:]
		}
		it.Output = out
	}
	if typ == "tool_execution_end" {
		it.Status = "completed"
		if isErr {
			it.Status = "failed"
		}
		if it.Kind == "command" {
			code := 0
			if m := piExitCodeRe.FindStringSubmatch(it.Output); m != nil {
				code, _ = strconv.Atoi(m[1])
			} else if isErr {
				code = 1
			}
			it.ExitCode = &code
		}
	}
	snap := *it
	_ = d.m.store.write(func(t *orchTx) error {
		prev, err := t.item(snap.ID)
		isNew := err != nil
		snap.StartedAt = t.now
		if !isNew {
			snap.StartedAt = prev.StartedAt
		}
		if snap.Status != "started" {
			snap.EndedAt = t.now
		}
		if err := t.putItem(&snap); err != nil {
			return err
		}
		if isNew {
			t.emit(d.id, "item.started", map[string]any{"item": &snap})
		}
		if snap.Status != "started" {
			t.emit(d.id, "item.completed", map[string]any{"item": &snap})
		}
		return nil
	})
}

func piFillTool(it *OItem, name string, args map[string]any, cwd string) {
	path := firstOf(acpStr(args["path"]), acpStr(args["file_path"]))
	switch name {
	case "bash":
		it.Kind, it.Command, it.Cwd = "command", acpStr(args["command"]), cwd
		it.Text = it.Command
	case "edit", "write":
		it.Kind, it.Text = "fileChange", path
		f := OFile{Path: path, Kind: "update"}
		if name == "write" {
			f.Kind, f.Add = "add", strings.Count(acpStr(args["content"]), "\n")+1
		}
		if edits, ok := args["edits"].([]any); ok {
			for _, e := range edits {
				if m, ok := e.(map[string]any); ok {
					a, dl := lineDiffCounts(acpStr(m["oldText"]), acpStr(m["newText"]))
					f.Add, f.Del = f.Add+a, f.Del+dl
				}
			}
		}
		it.Files = []OFile{f}
	default:
		it.Kind, it.Command = "other", name
		it.Text = firstOf(path, acpStr(args["pattern"]), acpStr(args["command"]), name)
	}
}

// piResultText joins the text blocks of a tool result: {"content":[{"type":"text","text":...}]}.
func piResultText(raw json.RawMessage) string {
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" && c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// parsePiModels reads `pi --list-models`: a header row, then provider and model columns.
func parsePiModels(b []byte, def string) []any {
	var rows []map[string]any
	for i, ln := range strings.Split(string(b), "\n") {
		f := strings.Fields(ln)
		if i == 0 || len(f) < 2 || strings.HasPrefix(ln, "Warning") {
			continue
		}
		rows = append(rows, modelRow(f[0]+"/"+f[1], ""))
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, def)
}

// Clone duplicates the current Pi session via `clone` and refreshes state.
func (d *piDriver) Clone(ctx context.Context) (json.RawMessage, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, err
	}
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "clone"}, d.m.rpcTimeout)
	if err != nil {
		return nil, err
	}
	d.syncAfterSessionSwitch()
	return r.Data, nil
}

// NewSession starts a new Pi session via `new_session` and returns whether it was cancelled.
func (d *piDriver) NewSession(ctx context.Context, parentSession string) (bool, error) {
	conn, err := d.ensurePi("")
	if err != nil {
		return false, err
	}
	cmd := map[string]any{"type": "new_session"}
	if strings.TrimSpace(parentSession) != "" {
		cmd["parentSession"] = strings.TrimSpace(parentSession)
	}
	r, err := d.requestWithContext(ctx, conn, cmd, d.m.rpcTimeout)
	if err != nil {
		return false, err
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	_ = json.Unmarshal(r.Data, &res)
	if !res.Cancelled {
		d.syncAfterSessionSwitch()
	}
	return res.Cancelled, nil
}

// SetSessionName renames the live Pi session via `set_session_name`.
func (d *piDriver) SetSessionName(ctx context.Context, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return orchBadRequest("name is required")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return err
	}
	if _, err := d.requestWithContext(ctx, conn, map[string]any{"type": "set_session_name", "name": name}, d.m.rpcTimeout); err != nil {
		return err
	}
	d.mu.Lock()
	d.sessionName = name
	d.mu.Unlock()
	d.updateTitle(name)
	return nil
}

// Bash executes a shell command through Pi's `bash` RPC while collecting streaming updates.
func (d *piDriver) Bash(ctx context.Context, command string) (json.RawMessage, string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, "", orchBadRequest("command is required")
	}
	if th, err := d.m.store.Thread(d.id); err == nil && threadReadOnly(th) {
		return nil, "", orchForbidden("cannot run bash on a read-only thread")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return nil, "", err
	}
	d.mu.Lock()
	d.bashBuf.Reset()
	d.mu.Unlock()
	r, err := d.requestWithContext(ctx, conn, map[string]any{"type": "bash", "command": command}, max(d.m.rpcTimeout, 60*time.Second))
	d.mu.Lock()
	streamed := d.bashBuf.String()
	d.mu.Unlock()
	if err != nil {
		return nil, streamed, err
	}
	return r.Data, streamed, nil
}

// SetSteeringMode sets Pi's steering delivery mode (`all` or `one-at-a-time`).
func (d *piDriver) SetSteeringMode(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "all" && mode != "one-at-a-time" {
		return orchBadRequest("mode must be all or one-at-a-time")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return err
	}
	if _, err := d.requestWithContext(ctx, conn, map[string]any{"type": "set_steering_mode", "mode": mode}, d.m.rpcTimeout); err != nil {
		return err
	}
	d.mu.Lock()
	d.steeringMode = mode
	d.mu.Unlock()
	return nil
}

// SetFollowUpMode sets Pi's follow-up delivery mode (`all` or `one-at-a-time`).
func (d *piDriver) SetFollowUpMode(ctx context.Context, mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "all" && mode != "one-at-a-time" {
		return orchBadRequest("mode must be all or one-at-a-time")
	}
	conn, err := d.ensurePi("")
	if err != nil {
		return err
	}
	if _, err := d.requestWithContext(ctx, conn, map[string]any{"type": "set_follow_up_mode", "mode": mode}, d.m.rpcTimeout); err != nil {
		return err
	}
	d.mu.Lock()
	d.followUpMode = mode
	d.mu.Unlock()
	return nil
}

// SetAutoCompaction toggles automatic context compaction via `set_auto_compaction`.
func (d *piDriver) SetAutoCompaction(ctx context.Context, enabled bool) error {
	conn, err := d.ensurePi("")
	if err != nil {
		return err
	}
	if _, err := d.requestWithContext(ctx, conn, map[string]any{"type": "set_auto_compaction", "enabled": enabled}, d.m.rpcTimeout); err != nil {
		return err
	}
	d.mu.Lock()
	v := enabled
	d.autoCompaction = &v
	d.mu.Unlock()
	return nil
}

// SetAutoRetry toggles automatic retries via `set_auto_retry`.
func (d *piDriver) SetAutoRetry(ctx context.Context, enabled bool) error {
	conn, err := d.ensurePi("")
	if err != nil {
		return err
	}
	if _, err := d.requestWithContext(ctx, conn, map[string]any{"type": "set_auto_retry", "enabled": enabled}, d.m.rpcTimeout); err != nil {
		return err
	}
	d.mu.Lock()
	v := enabled
	d.autoRetry = &v
	d.mu.Unlock()
	return nil
}
