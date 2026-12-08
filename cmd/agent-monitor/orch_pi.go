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
// It has no permission gate, so a pi thread never raises an approval.

const piInstallHint = "npm install -g @earendil-works/pi-coding-agent"

var piExitCodeRe = regexp.MustCompile(`Command exited with code (-?\d+)`)

type piResp struct {
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

// piDriver reuses the ACP driver's text chunks, run end and close; only the wire differs.
type piDriver struct {
	*acpDriver
	rmu      sync.Mutex
	reqN     int
	resp     map[string]chan piResp
	items    map[string]*OItem
	endTimer *time.Timer
	aborting bool
	usage    OUsage
	hasUsage bool
	errText  string
	stopped  string
}

func newPiDriver(base orchBase, th *OThread) *piDriver {
	return &piDriver{acpDriver: newACPDriver(base, th), resp: map[string]chan piResp{}, items: map[string]*OItem{}}
}

// piSettleGrace is how long an agent_end waits for more work when pi sends no agent_settled (pi before 1.x).
var piSettleGrace = 1500 * time.Millisecond

func (d *piDriver) send(text string, imgs []orchImage) (string, error) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" {
		d.mu.Unlock()
		return "", orchConflict("this agent cannot take a message while a turn runs: interrupt it first")
	}
	runID := orchID("or_")
	d.runID, d.chunkID, d.chunkKind, d.sawOutput = runID, "", "", false
	d.items, d.aborting, d.usage, d.hasUsage, d.errText, d.stopped = map[string]*OItem{}, false, OUsage{}, false, "", ""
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

func (d *piDriver) runTurn(runID, text string, imgs []orchImage) {
	conn, err := d.ensurePi(runID)
	if err == nil {
		d.mu.Lock()
		d.lastActive = time.Now()
		d.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go d.watchPi(runID, ctx)
		var cmd map[string]any
		if cmd, err = piPromptCmd(text, imgs); err == nil {
			cmd["id"] = "p." + runID
			err = conn.write(cmd)
			if errors.Is(err, errCodexExited) {
				return // the exit handler ends the run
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
	}
	d.mu.Unlock()
	if mine {
		d.writeRunFailure(runID, err.Error(), true)
	}
}

func piPromptCmd(text string, ups []orchImage) (map[string]any, error) {
	pics, files := splitUploads(ups)
	cmd := map[string]any{"type": "prompt", "message": withFilePaths(text, files)}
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
		mine, silent := d.runID == runID, time.Since(d.lastActive)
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

// request sends one command and waits for its response line.
func (d *piDriver) request(conn *codexConn, cmd map[string]any) (piResp, error) {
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
	select {
	case r := <-ch:
		if !r.Success {
			return r, errors.New(cmd["type"].(string) + ": " + r.Error)
		}
		return r, nil
	case <-conn.done:
		return piResp{}, errCodexExited
	case <-time.After(d.m.rpcTimeout):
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
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN="+d.id)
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
	var st struct {
		SessionFile string `json:"sessionFile"`
		SessionID   string `json:"sessionId"`
		Model       *struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
		} `json:"model"`
	}
	_ = json.Unmarshal(r.Data, &st)
	native := firstOf(st.SessionID, th.NativeID)
	model := ""
	if st.Model != nil && st.Model.ID != "" {
		model = strings.Trim(st.Model.Provider+"/"+st.Model.ID, "/")
	}
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return fail(errOrchClosed)
	}
	d.sessionID = native
	d.mu.Unlock()
	if native != "" {
		d.m.setNative(d.id, native)
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.NativeID = native
		if th.Model == "" {
			th.Model = model
		}
		if th.Status == "starting" || th.Status == "error" || th.Status == "idle" {
			th.Status = "running"
		}
		th.Error = ""
		d.putThreadTx(t, th)
		return nil
	})
	return conn, nil
}

// piSessionArg gives pi the session file when it is on disk, else the id; the id is also the watched session id.
func piSessionArg(id string) string {
	if m, _ := filepath.Glob(filepath.Join(piSessionsRoot(), "*", "*_"+id+".jsonl")); len(m) > 0 {
		return m[0]
	}
	return id
}

// interrupt sends abort; a turn pi does not end within the grace period ends here.
func (d *piDriver) interrupt() error {
	d.mu.Lock()
	conn, runID := d.conn, d.runID
	if conn == nil || runID == "" {
		d.mu.Unlock()
		return orchConflict("no running turn")
	}
	d.aborting = true
	if d.cancelTimer == nil {
		d.cancelTimer = time.AfterFunc(d.m.acpCancelGraceOr(), func() { d.finish(runID, "interrupted", "") })
	}
	d.mu.Unlock()
	if err := conn.write(map[string]any{"type": "abort"}); err != nil {
		return orchConflict("interrupt failed: " + err.Error())
	}
	return nil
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
	d.mu.Unlock()
	if status == "completed" && quiet {
		errText = "The agent ended the turn without any output. Check that it is logged in and that its model works."
	}
	d.endRun(runID, status, errText, usage)
}

// onLine handles one stdout line: a response to a command or a session event.
func (d *piDriver) onLine(c *codexConn, line []byte) {
	var ev struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Command string `json:"command"`
		Method  string `json:"method"`
		piResp
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Args       map[string]any  `json:"args"`
		Result     json.RawMessage `json:"result"`
		Partial    json.RawMessage `json:"partialResult"`
		IsError    bool            `json:"isError"`
		Messages   []piEndMessage  `json:"messages"`
		WillRetry  bool            `json:"willRetry"`
		FinalError string          `json:"finalError"`
		AME        struct {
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
		d.rmu.Lock()
		ch := d.resp[ev.ID]
		d.rmu.Unlock()
		if ch != nil {
			ch <- ev.piResp
		} else if ev.Command == "prompt" && !ev.Success && runID != "" {
			d.finish(runID, "failed", "pi rejected the prompt: "+ev.Error)
		}
	case "extension_ui_request":
		if ev.ID != "" && (ev.Method == "select" || ev.Method == "confirm" || ev.Method == "input" || ev.Method == "editor") {
			_ = c.write(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
		}
	case "agent_start", "auto_retry_start", "compaction_start":
		d.stopEndTimer()
	case "message_update":
		switch ev.AME.Type {
		case "text_delta":
			d.chunk(runID, "agent", ev.AME.Delta)
		case "thinking_delta":
			d.chunk(runID, "reasoning", ev.AME.Delta)
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		if runID != "" {
			d.toolEvent(runID, ev.Type, ev.ToolCallID, ev.ToolName, ev.Args, firstRaw(ev.Result, ev.Partial), ev.IsError)
		}
	case "agent_end":
		d.onAgentEnd(runID, ev.Messages, ev.WillRetry)
	case "agent_settled":
		d.finish(runID, "", "")
	case "auto_retry_end":
		if ev.FinalError != "" {
			d.mu.Lock()
			d.errText = ev.FinalError
			d.mu.Unlock()
			d.finish(runID, "", "")
		}
	}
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
func (d *piDriver) toolEvent(runID, typ, callID, name string, args map[string]any, result json.RawMessage, isErr bool) {
	d.closeChunk()
	d.mu.Lock()
	it := d.items[callID]
	if it == nil {
		it = &OItem{ID: runID + ".t." + callID, ThreadID: d.id, RunID: runID, Status: "started"}
		d.items[callID] = it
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
