package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ── claude -p stream-json child process ──

var errClaudeExited = errors.New("claude exited")

type orchClaudeConfig struct {
	Command func(args []string) *exec.Cmd
	// ExtraArgs is appended to every spawn (tests and probes turn user settings off here).
	ExtraArgs []string
	// SessionExists reports whether a transcript exists, so a spawn resumes instead of creating.
	SessionExists func(nativeID string) bool
}

func claudeBinary() string {
	if v := os.Getenv("AGENT_MONITOR_CLAUDE_BIN"); v != "" {
		return v
	}
	if p := filepath.Join(homeDir(), ".local", "bin", "claude"); pathExists(p) {
		return p
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	return "claude"
}

func claudeConfigDir() string {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return v
	}
	return filepath.Join(homeDir(), ".claude")
}

// claudeDirOfThread is the config dir a thread's claude must run under; "" keeps the daemon's own.
func claudeDirOfThread(th *OThread) string {
	if dir := claudeDirOfNative(th.NativeID); dir != "" {
		return dir // an existing transcript resumes only under its own dir
	}
	dir, _ := claudeDirForProfile(th.Profile)
	return dir
}

func claudeSessionExists(native string) bool {
	if native == "" {
		return false
	}
	return len(claudeTranscriptsOf(native)) > 0
}

func defaultClaudeConfig() orchClaudeConfig {
	return orchClaudeConfig{
		Command:       func(args []string) *exec.Cmd { return exec.Command(claudeBinary(), args...) },
		SessionExists: claudeSessionExists,
	}
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type claudeProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex
	next    atomic.Int64
	pmu     sync.Mutex
	pending map[string]chan claudeCtlResp
	done    chan struct{}
	exitErr error
	stderr  *tailBuffer
}

type claudeCtlResp struct {
	Subtype   string          `json:"subtype"`
	RequestID string          `json:"request_id"`
	Response  json.RawMessage `json:"response"`
	Error     string          `json:"error"`
}

func startClaudeProc(cmd *exec.Cmd, onLine func(p *claudeProc, line []byte), onExit func(p *claudeProc), trace func([]byte)) (*claudeProc, error) {
	p := &claudeProc{cmd: cmd, pending: map[string]chan claudeCtlResp{}, done: make(chan struct{}), stderr: &tailBuffer{max: 16 << 10}}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = p.stderr
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	// A grandchild that keeps stderr open must not keep Wait (and done) from returning.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p.stdin = stdin
	go func() {
		r := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				if trace != nil {
					trace(line)
				}
				if !p.resolve(line) {
					onLine(p, line)
				}
			}
			if err != nil {
				break
			}
		}
		p.exitErr = cmd.Wait()
		close(p.done)
		onExit(p)
	}()
	return p, nil
}

// resolve hands a control_response to the waiting caller; false for every other line.
func (p *claudeProc) resolve(line []byte) bool {
	if !bytes.Contains(line, []byte(`"control_response"`)) {
		return false
	}
	var m struct {
		Type     string        `json:"type"`
		Response claudeCtlResp `json:"response"`
	}
	if json.Unmarshal(line, &m) != nil || m.Type != "control_response" {
		return false
	}
	p.pmu.Lock()
	ch := p.pending[m.Response.RequestID]
	delete(p.pending, m.Response.RequestID)
	p.pmu.Unlock()
	if ch != nil {
		ch <- m.Response
	}
	return true
}

func (p *claudeProc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *claudeProc) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if !p.alive() {
		return errClaudeExited
	}
	_, err = p.stdin.Write(b)
	return err
}

// writeUser starts or steers a turn; content is a string or a list of content blocks.
func (p *claudeProc) writeUser(content any) error {
	return p.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil, "session_id": ""})
}

// control sends a control_request to the CLI and waits for its control_response.
func (p *claudeProc) control(ctx context.Context, req map[string]any) (json.RawMessage, error) {
	id := fmt.Sprintf("am_%d", p.next.Add(1))
	ch := make(chan claudeCtlResp, 1)
	p.pmu.Lock()
	p.pending[id] = ch
	p.pmu.Unlock()
	defer func() {
		p.pmu.Lock()
		delete(p.pending, id)
		p.pmu.Unlock()
	}()
	if err := p.write(map[string]any{"type": "control_request", "request_id": id, "request": req}); err != nil {
		return nil, errClaudeExited
	}
	select {
	case r := <-ch:
		if r.Subtype == "error" {
			return nil, fmt.Errorf("claude %v: %s", req["subtype"], r.Error)
		}
		return r.Response, nil
	case <-p.done:
		return nil, errClaudeExited
	case <-ctx.Done():
		return nil, fmt.Errorf("claude %v: %w", req["subtype"], ctx.Err())
	}
}

func (p *claudeProc) respond(id string, resp any) error {
	return p.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": resp}})
}

func (p *claudeProc) respondError(id, msg string) error {
	return p.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": id, "error": msg}})
}

func (p *claudeProc) kill() {
	killProc(p.stdin, &p.wmu, p.cmd, p.done, 1500*time.Millisecond, 2*time.Second)
}

func (p *claudeProc) killFast() {
	killProc(p.stdin, &p.wmu, p.cmd, p.done, 400*time.Millisecond, 400*time.Millisecond)
}

func (p *claudeProc) exitSummary() string {
	msg := "claude exited"
	if p.exitErr != nil {
		msg += ": " + p.exitErr.Error()
	}
	if tail := p.stderr.lastLines(8); tail != "" {
		msg += "\n" + tail
	}
	return msg
}

// ── driver ──

type claudeBlock struct {
	index    int
	kind     string
	itemID   string
	consumed bool
}

type claudeTool struct {
	itemID, name string
}

type claudeSteer struct {
	text string
	imgs []orchImage
}

type claudeDriver struct {
	orchBase
	opMu sync.Mutex

	mu                 sync.Mutex
	proc               *claudeProc
	starting           *claudeProc // process in its handshake; close kills it
	nativeID           string
	runID              string
	turnLive           bool
	closing            bool
	interrupting       bool
	steers             []claudeSteer
	orphans            []claudeSteer
	wantThinkingTokens *int
	costBase           float64
	curByScope         map[string]string
	blocks             map[string][]*claudeBlock
	tools              map[string]claudeTool
	denied             map[string]bool
	waits              map[string]*orchWait
}

func newClaudeDriver(base orchBase, th *OThread) *claudeDriver {
	return &claudeDriver{
		orchBase: base, nativeID: th.NativeID, closing: th.Status == "closed",
		curByScope: map[string]string{}, blocks: map[string][]*claudeBlock{},
		tools: map[string]claudeTool{}, denied: map[string]bool{}, waits: map[string]*orchWait{},
	}
}

func (d *claudeDriver) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d.m.rpcTimeout)
}

// send starts a turn, or writes the text into the running turn (the CLI folds it in).
func (d *claudeDriver) send(text string, imgs []orchImage) (string, error) {
	content, err := claudeUserContent(text, imgs)
	if err != nil {
		return "", orchBadRequest(err.Error())
	}
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return "", orchConflict("thread is closed")
	}
	if d.runID != "" {
		proc, runID, live := d.proc, d.runID, d.turnLive
		if proc == nil || !live {
			d.mu.Unlock()
			return "", orchConflict("turn is starting; try again in a moment")
		}
		entry := claudeSteer{text: text, imgs: append([]orchImage(nil), imgs...)}
		d.steers = append(d.steers, entry)
		d.mu.Unlock()
		if err := proc.writeUser(content); err != nil {
			d.mu.Lock()
			if n := len(d.steers); n > 0 {
				d.steers = d.steers[:n-1]
			}
			d.mu.Unlock()
			return "", orchConflict("steer failed: " + err.Error())
		}
		d.addUserItem(runID, text, imgs)
		return "steer", nil
	}
	runID := orchID("or_")
	d.runID, d.turnLive, d.interrupting, d.steers, d.orphans = runID, false, false, nil, nil
	d.mu.Unlock()
	if err := d.beginRun(runID, text, imgs); err != nil {
		d.mu.Lock()
		d.runID = ""
		d.mu.Unlock()
		return "", err
	}
	go d.runTurn(runID, content)
	return "turn", nil
}

func (d *claudeDriver) runTurn(runID string, content any) {
	proc, err := d.ensureProcess()
	if err != nil {
		d.failRun(runID, err.Error())
		return
	}
	d.mu.Lock()
	mine := d.runID == runID && !d.closing
	d.mu.Unlock()
	if !mine {
		return // closed or ended while the process started: never send the prompt
	}
	if err := proc.writeUser(content); err != nil {
		if proc.alive() {
			d.failRun(runID, "write to claude failed: "+err.Error())
		}
		return // otherwise the exit handler records the failure with stderr
	}
	d.mu.Lock()
	if d.runID == runID {
		d.turnLive = true
	}
	d.mu.Unlock()
}

func (d *claudeDriver) failRun(runID, msg string) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	d.runID, d.turnLive = "", false
	d.mu.Unlock()
	d.writeRunFailure(runID, msg, true)
}

func claudeArgs(th *OThread, resume bool, extra []string) []string {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--forward-subagent-text", "--permission-prompt-tool", "stdio"}
	if resume {
		args = append(args, "--resume", th.NativeID)
	} else {
		args = append(args, "--session-id", th.NativeID)
	}
	if th.Model != "" {
		args = append(args, "--model", th.Model)
	}
	readOnly := threadReadOnly(th)
	// An explicit mode, so the user's permissions.defaultMode never loosens a manual or read-only thread.
	mode := "default"
	if th.PermissionMode != "" && th.PermissionMode != "manual" && (!readOnly || th.PermissionMode == "plan") {
		mode = th.PermissionMode
	}
	args = append(args, "--permission-mode", mode)
	if readOnly {
		args = append(args, "--disallowedTools", "Edit,Write,MultiEdit,NotebookEdit")
	}
	if ask := claudeAskRules(th, mode, readOnly); len(ask) > 0 {
		// Ask rules beat user allow rules, so these calls reach agent-monitor's approval store.
		b, _ := json.Marshal(map[string]any{"permissions": map[string]any{"ask": ask}})
		args = append(args, "--settings", string(b))
	}
	if readOnly {
		args = append(args, "--strict-mcp-config")
	}
	return append(args, extra...)
}

// claudeAskRules lists the tools a manual or acceptEdits thread must ask for, whatever the user's allow rules say.
func claudeAskRules(th *OThread, mode string, readOnly bool) []string {
	if readOnly {
		return []string{"Bash"}
	}
	var ask []string
	switch mode {
	case "default":
		ask = []string{"Bash", "Write", "Edit", "MultiEdit", "NotebookEdit", "WebFetch", "WebSearch", "Agent", "CronCreate", "RemoteTrigger", "Monitor", "PowerShell"}
	case "acceptEdits":
		ask = []string{"Bash", "WebFetch", "WebSearch", "Agent", "CronCreate", "RemoteTrigger", "Monitor", "PowerShell"}
	default:
		return nil
	}
	// Permission rules accept no mcp__* wildcard, so mirror the user's MCP allow rules instead.
	return append(ask, userMCPAllowRules(th.Cwd, claudeDirOfThread(th))...)
}

var claudeMCPRuleRe = regexp.MustCompile(`^mcp__[\w-]+(?:__(?:[\w.-]+|\*))?$`)

// userMCPAllowRules reads the MCP allow rules from the user and project settings files.
func userMCPAllowRules(cwd, cfgDir string) []string {
	if cfgDir == "" {
		cfgDir = claudeConfigDir()
	}
	files := []string{filepath.Join(cfgDir, "settings.json"), filepath.Join(cfgDir, "settings.local.json")}
	if cwd != "" {
		files = append(files, filepath.Join(cwd, ".claude", "settings.json"), filepath.Join(cwd, ".claude", "settings.local.json"))
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			Permissions struct {
				Allow []string `json:"allow"`
			} `json:"permissions"`
		}
		if json.Unmarshal(b, &s) != nil {
			continue
		}
		for _, r := range s.Permissions.Allow {
			// agent-monitor's own server is replaced by the orchestrator's, whose delegate tools stay pre-allowed.
			if !claudeMCPRuleRe.MatchString(r) || r == "mcp__agent-monitor" || strings.HasPrefix(r, "mcp__agent-monitor__") || seen[r] {
				continue
			}
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

// ensureProcess spawns claude for the thread and runs the initialize handshake.
func (d *claudeDriver) ensureProcess() (*claudeProc, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return nil, errOrchClosed
	}
	if d.proc != nil && d.proc.alive() {
		p := d.proc
		d.mu.Unlock()
		return p, nil
	}
	d.mu.Unlock()

	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return nil, err
	}
	if th.NativeID == "" {
		return nil, errors.New("thread has no claude session id")
	}
	cfg := d.m.claude
	resume := cfg.SessionExists != nil && cfg.SessionExists(th.NativeID)
	mcpArgs := d.m.claudeMCPArgs(th)
	cmd := cfg.Command(claudeArgs(th, resume, append(mcpArgs, cfg.ExtraArgs...)))
	cmd.Dir = th.Cwd
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = claudeSpawnEnv(cmd.Env, claudeDirOfThread(th))
	cmd.Env = append(cmd.Env, "AGENT_MONITOR_DRIVEN="+d.id)
	cmd.Env = append(cmd.Env, d.m.orchProcEnv(th)...)
	if len(mcpArgs) > 0 {
		cmd.Env = append(cmd.Env, "MCP_TOOL_TIMEOUT="+strconv.Itoa(orchMCPToolTimeout*1000))
	}
	proc, err := startClaudeProc(cmd, d.onLine, d.onExit, d.m.trace)
	if err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}
	fail := func(err error) (*claudeProc, error) {
		d.mu.Lock()
		if d.starting == proc {
			d.starting = nil
		}
		d.mu.Unlock()
		go proc.kill()
		<-proc.done
		if errors.Is(err, errClaudeExited) {
			return nil, errors.New(proc.exitSummary())
		}
		return nil, err
	}
	d.mu.Lock()
	closing := d.closing
	d.starting = proc
	d.mu.Unlock()
	if closing {
		return fail(errOrchClosed)
	}
	ctx, cancel := d.ctx()
	defer cancel()
	if _, err := proc.control(ctx, map[string]any{"subtype": "initialize"}); err != nil {
		return fail(err)
	}
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return fail(errOrchClosed)
	}
	d.starting = nil
	d.proc, d.nativeID, d.costBase = proc, th.NativeID, 0
	d.curByScope = map[string]string{}
	d.blocks, d.tools, d.denied = map[string][]*claudeBlock{}, map[string]claudeTool{}, map[string]bool{}
	wantTokens := d.wantThinkingTokens
	d.mu.Unlock()
	if wantTokens != nil {
		tctx, tcancel := d.ctx()
		_, _ = proc.control(tctx, map[string]any{"subtype": "set_max_thinking_tokens", "max_thinking_tokens": *wantTokens})
		tcancel()
	}
	d.m.setNative(d.id, th.NativeID)
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		if th.Status == "starting" || th.Status == "error" || th.Status == "idle" {
			th.Status = "running"
		}
		th.Error = ""
		d.putThreadTx(t, th)
		return nil
	})
	return proc, nil
}

func (d *claudeDriver) interrupt() error {
	d.mu.Lock()
	proc, runID := d.proc, d.runID
	if proc == nil || runID == "" {
		d.mu.Unlock()
		return orchConflict("no running turn")
	}
	d.interrupting = true
	d.mu.Unlock()
	ctx, cancel := d.ctx()
	defer cancel()
	if _, err := proc.control(ctx, map[string]any{"subtype": "interrupt"}); err != nil {
		return orchConflict("interrupt failed: " + err.Error())
	}
	return nil
}

// SetMode switches permission mode live via set_permission_mode and persists it on the thread.
func (d *claudeDriver) SetMode(mode string) error {
	wire := strings.TrimSpace(mode)
	switch wire {
	case "manual", "default":
		wire = "default"
	case "acceptEdits", "auto", "bypassPermissions", "dontAsk", "plan":
	default:
		return orchBadRequest("unsupported Claude permission mode: " + mode)
	}
	d.mu.Lock()
	proc := d.proc
	d.mu.Unlock()
	if proc != nil && proc.alive() {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := proc.control(ctx, map[string]any{"subtype": "set_permission_mode", "mode": wire}); err != nil {
			return orchConflict("mode not set: " + err.Error())
		}
	}
	stored := wire
	if stored == "default" {
		stored = "manual"
	}
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.PermissionMode = stored
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *claudeDriver) setMode(mode string) error { return d.SetMode(mode) }

// SetModel switches model live via set_model and persists it on the thread.
func (d *claudeDriver) SetModel(model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return orchBadRequest("model is required")
	}
	d.mu.Lock()
	proc := d.proc
	d.mu.Unlock()
	if proc != nil && proc.alive() {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := proc.control(ctx, map[string]any{"subtype": "set_model", "model": model}); err != nil {
			return orchConflict("model not set: " + err.Error())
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

func (d *claudeDriver) setModel(model string) error { return d.SetModel(model) }

func claudeEffortTokens(effort string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "off", "none", "0":
		return 0, nil
	case "low":
		return 4096, nil
	case "medium":
		return 10240, nil
	case "high":
		return 24576, nil
	case "xhigh":
		return 49152, nil
	case "max":
		return 63999, nil
	default:
		n, err := strconv.Atoi(strings.TrimSpace(effort))
		if err != nil || n < 0 {
			return 0, orchBadRequest("effort must be low, medium, high, xhigh, max, or a non-negative token budget")
		}
		return n, nil
	}
}

// SetEffort updates the Claude thinking budget live via set_max_thinking_tokens.
func (d *claudeDriver) SetEffort(effort string) error {
	tokens, err := claudeEffortTokens(effort)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.wantThinkingTokens = &tokens
	proc := d.proc
	d.mu.Unlock()
	if proc != nil && proc.alive() {
		ctx, cancel := d.ctx()
		defer cancel()
		if _, err := proc.control(ctx, map[string]any{"subtype": "set_max_thinking_tokens", "max_thinking_tokens": tokens}); err != nil {
			return orchConflict("effort not set: " + err.Error())
		}
	}
	return nil
}

// StopTask cancels a running subagent or background task via stop_task.
func (d *claudeDriver) StopTask(taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return orchBadRequest("task_id is required")
	}
	d.mu.Lock()
	proc := d.proc
	d.mu.Unlock()
	if proc == nil || !proc.alive() {
		return orchConflict("no running claude process")
	}
	ctx, cancel := d.ctx()
	defer cancel()
	if _, err := proc.control(ctx, map[string]any{"subtype": "stop_task", "task_id": taskID}); err != nil {
		return orchConflict("stop_task failed: " + err.Error())
	}
	return nil
}

func (d *claudeDriver) takeWaits(runID string) []*orchWait {
	var out []*orchWait
	for k, w := range d.waits {
		if runID == "" || w.runID == runID {
			out = append(out, w)
			delete(d.waits, k)
		}
	}
	return out
}

func (d *claudeDriver) close() {
	d.mu.Lock()
	d.closing = true
	proc, starting, runID := d.proc, d.starting, d.runID
	d.runID, d.turnLive = "", false
	waits := d.takeWaits("")
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	d.writeClosed(runID)
	for _, p := range []*claudeProc{proc, starting} {
		if p != nil {
			p.kill()
		}
	}
}

func (d *claudeDriver) shutdown() {
	d.mu.Lock()
	p, st := d.proc, d.starting
	d.mu.Unlock()
	for _, x := range []*claudeProc{p, st} {
		if x != nil {
			x.killFast()
		}
	}
}

func (d *claudeDriver) live() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closing && d.runID != "" && d.proc != nil && d.proc.alive()
}

func (d *claudeDriver) procAlive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.proc != nil && d.proc.alive()
}

func (d *claudeDriver) onExit(p *claudeProc) {
	d.mu.Lock()
	if d.proc != p {
		d.mu.Unlock()
		return
	}
	defer d.m.noteProcEnd(d.id)
	d.proc = nil
	closing, runID := d.closing, d.runID
	d.runID, d.turnLive = "", false
	waits := d.takeWaits("")
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	if !closing && !d.m.stopping.Load() {
		d.writeExit(runID, p.exitSummary(), p.exitErr != nil)
	}
}

// activeRun returns the running run; output after a run ended (a steer the CLI queued) opens a new one.
func (d *claudeDriver) activeRun() string {
	d.mu.Lock()
	if d.runID != "" || len(d.orphans) == 0 || d.closing {
		r := d.runID
		d.mu.Unlock()
		return r
	}
	st := d.orphans[0]
	d.orphans = d.orphans[1:]
	runID := orchID("or_")
	d.runID, d.turnLive, d.steers = runID, true, nil
	d.mu.Unlock()
	if err := d.beginRun(runID, st.text, st.imgs); err != nil {
		log.Printf("orch: claude adopt run: %v", err)
	}
	return runID
}

// ── stream mapping ──

type claudeLine struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	RequestID       string          `json:"request_id"`
	Request         json.RawMessage `json:"request"`
	Event           json.RawMessage `json:"event"`
	Message         json.RawMessage `json:"message"`
	ParentToolUseID *string         `json:"parent_tool_use_id"`
	SessionID       string          `json:"session_id"`
	Model           string          `json:"model"`
	PermissionMode  string          `json:"permissionMode"`
	ToolUseResult   json.RawMessage `json:"tool_use_result"`
	IsError         bool            `json:"is_error"`
	Result          string          `json:"result"`
	TerminalReason  string          `json:"terminal_reason"`
	TotalCostUSD    float64         `json:"total_cost_usd"`
	Usage           *claudeUsage    `json:"usage"`
	ModelUsage      map[string]struct {
		CostUSD float64 `json:"costUSD"`
	} `json:"model_usage_since_last_result"`
	Errors []string `json:"errors"`
}

type claudeUsage struct {
	InputTokens         int64 `json:"input_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
}

type claudeContent struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (d *claudeDriver) onLine(p *claudeProc, line []byte) {
	var l claudeLine
	if err := json.Unmarshal(line, &l); err != nil {
		log.Printf("orch: bad line from claude: %.200s", line)
		return
	}
	switch l.Type {
	case "control_request":
		// The wait exists before any control_cancel_request for it can be read.
		ctx, cancel := context.WithCancel(context.Background())
		d.mu.Lock()
		d.waits[l.RequestID] = &orchWait{cancel: cancel, runID: d.runID}
		d.mu.Unlock()
		go d.onControl(ctx, cancel, p, l.RequestID, l.Request)
	case "control_cancel_request":
		d.mu.Lock()
		w := d.waits[l.RequestID]
		d.mu.Unlock()
		if w != nil {
			w.cancel()
		}
	case "system":
		d.onSystem(&l)
	case "stream_event":
		d.onStream(claudeParentToolID(l.ParentToolUseID), l.Event)
	case "assistant":
		d.onAssistant(claudeParentToolID(l.ParentToolUseID), l.Message)
	case "user":
		d.onUser(l.Message, l.ToolUseResult)
	case "result":
		d.onResult(&l)
	}
}

func claudeParentToolID(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func claudeBlockKey(parentToolID, msgID string) string {
	if parentToolID == "" {
		return msgID
	}
	return parentToolID + "\x00" + msgID
}

func (d *claudeDriver) parentItemID(runID, parentToolID string) string {
	if parentToolID == "" {
		return ""
	}
	d.mu.Lock()
	t, ok := d.tools[parentToolID]
	d.mu.Unlock()
	if ok && t.itemID != "" {
		return t.itemID
	}
	return runID + "." + parentToolID
}

func (d *claudeDriver) onSystem(l *claudeLine) {
	model, mode := "", l.PermissionMode
	switch l.Subtype {
	case "init":
		model = l.Model
		mode = ""
	case "status":
	default:
		return
	}
	if model == "" && mode == "" {
		return
	}
	if mode == "default" {
		mode = "manual"
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return nil
		}
		if (model == "" || th.Model == model) && (mode == "" || th.PermissionMode == mode) {
			return nil
		}
		if model != "" && th.Model == "" {
			th.Model = model
		}
		if mode != "" {
			th.PermissionMode = mode
		}
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *claudeDriver) block(msgID string, index int) *claudeBlock {
	for _, b := range d.blocks[msgID] {
		if b.index == index {
			return b
		}
	}
	return nil
}

func (d *claudeDriver) startItem(it *OItem) {
	it.Status, it.StartedAt = "started", time.Now().UnixMilli()
	_ = d.m.store.write(func(t *orchTx) error {
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.started", map[string]any{"item": it})
		return nil
	})
}

func (d *claudeDriver) onStream(parentToolID string, raw json.RawMessage) {
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
		} `json:"content_block"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	switch e.Type {
	case "message_start":
		d.mu.Lock()
		if d.curByScope == nil {
			d.curByScope = map[string]string{}
		}
		d.curByScope[parentToolID] = e.Message.ID
		d.mu.Unlock()
	case "content_block_start":
		runID := d.activeRun()
		if runID == "" {
			return
		}
		parentItem := d.parentItemID(runID, parentToolID)
		d.mu.Lock()
		cur := d.curByScope[parentToolID]
		bk := claudeBlockKey(parentToolID, cur)
		b := &claudeBlock{index: e.Index, kind: e.ContentBlock.Type}
		if b.kind == "text" || b.kind == "thinking" {
			if parentToolID == "" {
				b.itemID = fmt.Sprintf("%s.%s.%d", runID, cur, e.Index)
			} else {
				b.itemID = fmt.Sprintf("%s.%s.%s.%d", runID, parentToolID, cur, e.Index)
			}
		}
		d.blocks[bk] = append(d.blocks[bk], b)
		d.mu.Unlock()
		if b.kind == "text" {
			d.startItem(&OItem{ID: b.itemID, ThreadID: d.id, RunID: runID, ParentID: parentItem, Kind: "agent"})
		}
	case "content_block_delta":
		runID := d.activeRun()
		d.mu.Lock()
		cur := d.curByScope[parentToolID]
		b := d.block(claudeBlockKey(parentToolID, cur), e.Index)
		d.mu.Unlock()
		if b == nil || b.itemID == "" || runID == "" {
			return
		}
		switch e.Delta.Type {
		case "text_delta":
			d.m.store.AppendDelta(d.id, b.itemID, "text", e.Delta.Text)
		case "thinking_delta":
			if e.Delta.Thinking == "" {
				return
			}
			if _, err := d.itemSnapshot(b.itemID); err != nil {
				parentItem := d.parentItemID(runID, parentToolID)
				d.startItem(&OItem{ID: b.itemID, ThreadID: d.id, RunID: runID, ParentID: parentItem, Kind: "reasoning"})
			}
			d.m.store.AppendDelta(d.id, b.itemID, "text", e.Delta.Thinking)
		}
	}
}

// completeItem flushes an item's deltas and stores its final form; text replaces the streamed text when set.
func (d *claudeDriver) completeItem(it *OItem, status string) {
	d.m.store.flushDeltas(it.ID)
	_ = d.m.store.write(func(t *orchTx) error {
		if prev, err := t.item(it.ID); err == nil {
			it.StartedAt = prev.StartedAt
			if it.Text == "" {
				it.Text = prev.Text
			}
			if it.ParentID == "" {
				it.ParentID = prev.ParentID
			}
		} else {
			it.StartedAt = t.now
			t.emit(d.id, "item.started", map[string]any{"item": it})
		}
		it.Status, it.EndedAt = status, t.now
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

func (d *claudeDriver) onAssistant(parentToolID string, raw json.RawMessage) {
	var msg struct {
		ID      string          `json:"id"`
		Content []claudeContent `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	runID := d.activeRun()
	if runID == "" {
		return
	}
	parentItem := d.parentItemID(runID, parentToolID)
	bk := claudeBlockKey(parentToolID, msg.ID)
	th, _ := d.m.store.Thread(d.id)
	cwd := ""
	if th != nil {
		cwd = th.Cwd
	}
	for i := range msg.Content {
		c := &msg.Content[i]
		d.mu.Lock()
		var b *claudeBlock
		for _, x := range d.blocks[bk] {
			if !x.consumed && x.kind == c.Type {
				b, x.consumed = x, true
				break
			}
		}
		d.mu.Unlock()
		itemID := ""
		if b != nil {
			itemID = b.itemID
		}
		if itemID == "" {
			if parentToolID == "" {
				itemID = fmt.Sprintf("%s.%s.c%d", runID, msg.ID, i)
			} else {
				itemID = fmt.Sprintf("%s.%s.%s.c%d", runID, parentToolID, msg.ID, i)
			}
		}
		switch c.Type {
		case "text":
			d.completeItem(&OItem{ID: itemID, ThreadID: d.id, RunID: runID, ParentID: parentItem, Kind: "agent", Text: c.Text}, "completed")
		case "thinking":
			if _, err := d.itemSnapshot(itemID); err == nil || c.Thinking != "" {
				d.completeItem(&OItem{ID: itemID, ThreadID: d.id, RunID: runID, ParentID: parentItem, Kind: "reasoning", Text: c.Thinking}, "completed")
			}
		case "tool_use":
			it := claudeToolItem(c.Name, c.Input, cwd)
			it.ID, it.ThreadID, it.RunID, it.ParentID = runID+"."+c.ID, d.id, runID, parentItem
			d.mu.Lock()
			d.tools[c.ID] = claudeTool{itemID: it.ID, name: c.Name}
			d.mu.Unlock()
			d.startItem(it)
		}
	}
}

var claudeExitCode = regexp.MustCompile(`^Exit code (\d+)`)

func claudeResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n")
}

func (d *claudeDriver) onUser(raw, toolUseResult json.RawMessage) {
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return
	}
	var blocks []claudeContent
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return
	}
	var res struct {
		Stdout      string `json:"stdout"`
		Stderr      string `json:"stderr"`
		Interrupted bool   `json:"interrupted"`
	}
	_ = json.Unmarshal(toolUseResult, &res)
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		d.mu.Lock()
		tool, ok := d.tools[b.ToolUseID]
		denied := d.denied[b.ToolUseID]
		d.mu.Unlock()
		if !ok {
			continue
		}
		prev, err := d.itemSnapshot(tool.itemID)
		if err != nil {
			continue
		}
		it := *prev
		it.Output = claudeResultText(b.Content)
		status := "completed"
		switch {
		case denied:
			status = "declined"
		case b.IsError || res.Interrupted:
			status = "failed"
		}
		if it.Kind == "command" && status != "declined" {
			code := 0
			if b.IsError {
				code = -1
				if m := claudeExitCode.FindStringSubmatch(it.Output); m != nil {
					code, _ = strconv.Atoi(m[1])
				}
			}
			if code >= 0 {
				it.ExitCode = &code
			}
		}
		d.completeItem(&it, status)
	}
}

func (d *claudeDriver) onResult(l *claudeLine) {
	d.mu.Lock()
	runID := d.runID
	if runID == "" {
		d.mu.Unlock()
		return
	}
	interrupting, steers := d.interrupting, d.steers
	d.runID, d.turnLive, d.interrupting, d.steers = "", false, false, nil
	if len(steers) > 0 {
		d.orphans = append(d.orphans, steers...)
	}
	cost := 0.0
	for _, u := range l.ModelUsage {
		cost += u.CostUSD
	}
	if len(l.ModelUsage) == 0 && l.TotalCostUSD > 0 {
		cost = max(0, l.TotalCostUSD-d.costBase)
	}
	if l.TotalCostUSD > 0 {
		d.costBase = l.TotalCostUSD
	}
	waits := d.takeWaits(runID)
	d.mu.Unlock()
	for _, w := range waits {
		w.cancel()
	}
	status, errText := "completed", ""
	switch {
	case l.Subtype == "success" && !l.IsError:
	case interrupting || strings.Contains(l.TerminalReason, "abort"):
		status = "interrupted"
	default:
		status = "failed"
		errText = firstOf(l.Result, strings.Join(l.Errors, "\n"), l.Subtype, "claude reported an error")
	}
	var usage *OUsage
	if l.Usage != nil {
		usage = &OUsage{InTokens: l.Usage.InputTokens + l.Usage.CacheCreationTokens + l.Usage.CacheReadTokens, OutTokens: l.Usage.OutputTokens, CostUSD: cost}
	}
	d.writeRunEnd(runID, status, errText, usage)
}

// ── tool mapping ──

func claudeLines(s string) int {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func claudeStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// claudeToolItem maps a tool_use block to an item kind and its display fields.
func claudeToolItem(name string, in map[string]any, cwd string) *OItem {
	it := &OItem{Kind: "other", Command: name}
	switch {
	case name == "Bash":
		it.Kind, it.Command, it.Cwd, it.Text = "command", claudeStr(in, "command"), cwd, claudeStr(in, "description")
	case name == "Edit" || name == "Write" || name == "MultiEdit" || name == "NotebookEdit":
		it.Kind, it.Command = "fileChange", ""
		path := claudeStr(in, "file_path", "notebook_path")
		f := OFile{Path: path, Kind: "update"}
		switch name {
		case "Write":
			if _, err := os.Stat(path); err != nil {
				f.Kind = "add"
			}
			f.Add = claudeLines(claudeStr(in, "content"))
		case "Edit":
			f.Add, f.Del = claudeLines(claudeStr(in, "new_string")), claudeLines(claudeStr(in, "old_string"))
		case "MultiEdit":
			edits, _ := in["edits"].([]any)
			for _, e := range edits {
				if m, ok := e.(map[string]any); ok {
					f.Add += claudeLines(claudeStr(m, "new_string"))
					f.Del += claudeLines(claudeStr(m, "old_string"))
				}
			}
		case "NotebookEdit":
			f.Add = claudeLines(claudeStr(in, "new_source"))
		}
		it.Files, it.Text = []OFile{f}, path
	case strings.HasPrefix(name, "mcp__"):
		it.Kind, it.Text = "mcp", claudeSummary(in)
	case name == "WebFetch" || name == "WebSearch":
		it.Kind, it.Text = "web", claudeStr(in, "url", "query")
	case name == "TodoWrite":
		b, _ := json.Marshal(in)
		it.Kind, it.Command, it.Text = "plan", "", string(b)
	case name == "REPL": // a Code Mode script; its tool calls link to this item by ParentID
		it.Text = firstOf(claudeStr(in, "description"), firstLine(claudeStr(in, "code")))
	case name == "Task" || name == "Agent":
		it.Text = claudeStr(in, "description", "prompt")
	case name == "AskUserQuestion":
		if qs, ok := in["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				it.Text = claudeStr(q, "question")
			}
		}
	case name == "ExitPlanMode":
		it.Text = firstOf(firstLine(claudeStr(in, "plan")), claudeStr(in, "planFilePath", "plan_file_path"))
	default:
		it.Text = claudeSummary(in)
	}
	it.Text = clipString(it.Text, 2000)
	return it
}

func claudeSummary(in map[string]any) string {
	if s := claudeStr(in, "file_path", "path", "pattern", "command", "url", "query", "description", "prompt"); s != "" {
		return s
	}
	for _, v := range in {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	if len(in) == 0 {
		return ""
	}
	b, _ := json.Marshal(in)
	return string(b)
}

// ── permission prompts ──

func claudeRequestKind(tool string) string {
	switch tool {
	case "Bash":
		return "command"
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return "fileChange"
	case "AskUserQuestion":
		return "question"
	case "ExitPlanMode":
		return "plan"
	}
	return "permissions"
}

func claudeReadPlanFile(planPath, cwd, cfgDir string) string {
	if s := readSafePlanFile(planPath, cwd); s != "" {
		return s
	}
	p := strings.TrimSpace(planPath)
	if p == "" || cfgDir == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if h := homeDir(); h != "" {
			p = filepath.Join(h, p[2:])
		}
	} else if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return ""
	}
	plansDir := filepath.Join(cfgDir, "plans")
	if rp, err := filepath.EvalSymlinks(plansDir); err == nil {
		plansDir = rp
	}
	if !pathWithin(resolved, plansDir) {
		return ""
	}
	f, err := os.Open(resolved)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 512<<10))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func claudeElicitationQuestions(schema map[string]any) ([]map[string]any, map[string]string) {
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	types := map[string]string{}
	qs := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		spec, _ := props[k].(map[string]any)
		types[k] = claudeStr(spec, "type")
		q := map[string]any{
			"question": k,
			"header":   firstOf(claudeStr(spec, "title"), k),
		}
		if desc := claudeStr(spec, "description"); desc != "" {
			q["description"] = desc
		}
		if enums, ok := spec["enum"].([]any); ok && len(enums) > 0 {
			var opts []any
			for _, ev := range enums {
				opts = append(opts, map[string]any{"label": fmt.Sprint(ev)})
			}
			q["options"] = opts
		}
		qs = append(qs, q)
	}
	return qs, types
}

func coerceElicitationValue(val, typ string) any {
	switch typ {
	case "boolean":
		if b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(val))); err == nil {
			return b
		}
	case "integer":
		if n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
			return n
		}
	case "number":
		if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
			return f
		}
	}
	return val
}

func claudeElicitationResponse(qs []map[string]any, types map[string]string, dec approvalDecision, outcome string) map[string]any {
	if dec.Behavior != "allow" {
		if outcome == "expired" || dec.Interrupt || strings.EqualFold(strings.TrimSpace(dec.Message), "cancel") {
			return map[string]any{"action": "cancel"}
		}
		return map[string]any{"action": "decline"}
	}
	content := map[string]any{}
	if dec.UpdatedInput != nil {
		if nested, ok := dec.UpdatedInput["content"].(map[string]any); ok {
			for k, v := range nested {
				content[k] = v
			}
		} else {
			for k, v := range dec.UpdatedInput {
				content[k] = v
			}
		}
	}
	if len(qs) > 0 {
		for k, v := range claudeAnswers(qs, dec.Answers) {
			content[k] = coerceElicitationValue(v, types[k])
		}
	} else {
		for k, v := range dec.Answers {
			if _, exists := content[k]; !exists {
				content[k] = v
			}
		}
	}
	return map[string]any{"action": "accept", "content": content}
}

func (d *claudeDriver) onControl(ctx context.Context, cancel context.CancelFunc, p *claudeProc, reqID string, raw json.RawMessage) {
	defer func() {
		cancel()
		d.mu.Lock()
		delete(d.waits, reqID)
		d.mu.Unlock()
	}()
	var r struct {
		Subtype            string         `json:"subtype"`
		ToolName           string         `json:"tool_name"`
		Input              map[string]any `json:"input"`
		Suggestions        []any          `json:"permission_suggestions"`
		ToolUseID          string         `json:"tool_use_id"`
		MCPServerName      string         `json:"mcp_server_name"`
		ServerName         string         `json:"server_name"`
		ServerNameCamel    string         `json:"serverName"`
		Message            string         `json:"message"`
		Mode               string         `json:"mode"`
		URL                string         `json:"url"`
		RequestedSchema    map[string]any `json:"requested_schema"`
		RequestedSchemaCml map[string]any `json:"requestedSchema"`
	}
	_ = json.Unmarshal(raw, &r)
	if r.Subtype != "can_use_tool" && r.Subtype != "elicitation" {
		_ = p.respondError(reqID, "agent-monitor does not support "+r.Subtype)
		return
	}

	th, err := d.m.store.Thread(d.id)
	if err != nil {
		if r.Subtype == "elicitation" {
			_ = p.respond(reqID, map[string]any{"action": "cancel"})
		} else {
			_ = p.respond(reqID, map[string]any{"behavior": "deny", "message": "thread not found"})
		}
		return
	}
	d.mu.Lock()
	runID := d.runID
	itemID := d.tools[r.ToolUseID].itemID
	d.mu.Unlock()
	if ctx.Err() != nil {
		return
	}

	if r.Subtype == "elicitation" {
		schema := r.RequestedSchema
		if len(schema) == 0 {
			schema = r.RequestedSchemaCml
		}
		server := firstOf(r.MCPServerName, r.ServerName, r.ServerNameCamel)
		qs, types := claudeElicitationQuestions(schema)
		kind, reqKind := "permission", "permissions"
		if len(qs) > 0 {
			kind, reqKind = "question", "question"
		}
		in := map[string]any{}
		if server != "" {
			in["server"] = server
		}
		if r.Message != "" {
			in["message"] = r.Message
		}
		if r.Mode != "" {
			in["mode"] = r.Mode
		}
		if r.URL != "" {
			in["url"] = r.URL
		}
		if len(schema) > 0 {
			in["requested_schema"] = schema
		}
		fallback := "Claude requested input"
		if server != "" {
			fallback = server + " requested input"
		}
		a := &Approval{
			ID:          newApprovalID(),
			Agent:       "claude",
			SessionID:   "claude:" + th.NativeID,
			Cwd:         th.Cwd,
			Kind:        kind,
			ToolName:    firstOf(server, "Elicitation"),
			Input:       in,
			Questions:   qs,
			Summary:     clipString(firstOf(r.Message, r.URL, fallback), 300),
			Risk:        "low",
			CreatedAt:   time.Now().UnixMilli(),
			State:       "pending",
			noAutoAllow: true,
		}
		if r.URL != "" {
			a.Notes = append(a.Notes, r.URL)
		}
		dec, outcome := d.awaitApproval(ctx, a, runID, itemID, reqKind, func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.runID != ""
		})
		if outcome == "canceled" {
			return
		}
		_ = p.respond(reqID, claudeElicitationResponse(qs, types, dec, outcome))
		return
	}

	if r.Input == nil {
		r.Input = map[string]any{}
	}
	a := buildApproval(hookClaudePermission, hookPayload{SessionID: th.NativeID, Cwd: th.Cwd, ToolName: r.ToolName, ToolInput: r.Input, PermissionSuggestions: r.Suggestions})
	if a.ToolName == "ExitPlanMode" && a.Plan == "" {
		if pf := claudeStr(r.Input, "planFilePath", "plan_file_path"); pf != "" {
			if plan := claudeReadPlanFile(pf, th.Cwd, claudeDirOfThread(th)); plan != "" {
				a.Plan = plan
				if a.Summary == "" || a.Summary == "Plan approval" {
					if title := firstLine(plan); title != "" {
						a.Summary = clipString(title, 300)
					}
				}
			}
		}
	}
	if threadReadOnly(th) && r.ToolName == "Bash" && readOnlyBash(claudeStr(r.Input, "command"), th.Cwd) {
		a.DrivenID, a.RootID = d.id, d.m.store.RootOf(d.id)
		a.State, a.DecidedBy, a.Message = "auto-allowed", "read-only allowlist", "read-only command"
		if d.m.approvals != nil {
			d.m.approvals.recordFinal(a)
		}
		_ = p.respond(reqID, map[string]any{"behavior": "allow", "updatedInput": r.Input})
		return
	}

	dec, outcome := d.awaitApproval(ctx, a, runID, itemID, claudeRequestKind(r.ToolName), func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.runID != ""
	})
	if outcome == "canceled" {
		return
	}
	resp := claudePermissionResponse(a, r.Input, dec)
	if resp["behavior"] == "deny" && r.ToolUseID != "" {
		d.mu.Lock()
		d.denied[r.ToolUseID] = true
		d.mu.Unlock()
	}
	_ = p.respond(reqID, resp)
}

// claudePermissionResponse renders a decision as the can_use_tool result the CLI reads.
func claudePermissionResponse(a *Approval, input map[string]any, dec approvalDecision) map[string]any {
	if dec.Behavior != "allow" {
		out := map[string]any{"behavior": "deny", "message": firstOf(dec.Message, "Denied in agent-monitor")}
		if dec.Interrupt {
			out["interrupt"] = true
		}
		return out
	}
	upd := dec.UpdatedInput
	if upd == nil {
		upd = map[string]any{}
		for k, v := range input {
			upd[k] = v
		}
	}
	if a.Kind == "question" {
		if _, ok := upd["questions"]; !ok {
			upd["questions"] = input["questions"]
		}
		upd["answers"] = claudeAnswers(a.Questions, dec.Answers)
	}
	out := map[string]any{"behavior": "allow", "updatedInput": upd}
	var perms []any
	if dec.Always && dec.AlwaysScope == "claude" && len(a.Suggestions) > 0 {
		perms = append(perms, a.Suggestions...)
	}
	if a.ToolName == "ExitPlanMode" && dec.PlanMode != "" {
		mode := dec.PlanMode
		if mode == "manual" {
			mode = "default"
		}
		perms = append(perms, map[string]any{"type": "setMode", "mode": mode, "destination": "session"})
	}
	if len(perms) > 0 {
		out["updatedPermissions"] = perms
	}
	return out
}

// claudeAnswers keys each answer by its question text, accepting header or index keys too.
func claudeAnswers(qs []map[string]any, in map[string]string) map[string]string {
	out := map[string]string{}
	for i, q := range qs {
		text := claudeStr(q, "question")
		for _, k := range []string{text, claudeStr(q, "header"), strconv.Itoa(i)} {
			if v, ok := in[k]; ok && k != "" {
				out[text] = v
				break
			}
		}
	}
	if len(out) == 0 {
		for k, v := range in {
			out[k] = v
		}
	}
	return out
}
