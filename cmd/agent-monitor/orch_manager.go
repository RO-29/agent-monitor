package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ── manager ──

type orchHTTPError struct {
	code int
	msg  string
}

func (e *orchHTTPError) Error() string { return e.msg }

func orchConflict(msg string) error   { return &orchHTTPError{409, msg} }
func orchBadRequest(msg string) error { return &orchHTTPError{400, msg} }

// OrchManager owns the driven threads and one codex app-server child per live thread.
type OrchManager struct {
	store     *OrchStore
	approvals *ApprovalStore
	// command builds the codex app-server process; extra holds the -c overrides.
	command    func(th *OThread, extra []string) *exec.Cmd
	rpcTimeout time.Duration
	// holdFor is how long a driven approval waits before it is declined; 0 waits for the user.
	holdFor func() time.Duration
	trace   func(line []byte)

	mu       sync.Mutex
	stopping atomic.Bool // daemon shutdown: child exits are not recorded as failures
	drivers  map[string]orchDriver
	natives  map[string]string
	// procEnd is when each thread's process last exited (ms), for the handover rule.
	procEnd map[string]int64

	claude orchClaudeConfig
	// mcp is agent-monitor's MCP server for driven processes (nil: not offered).
	mcp       func() *orchMCPServer
	daemonURL string
	stateDir  string
	dmu       sync.Mutex // serializes child limit checks with inserts
	nmu       sync.Mutex // serializes parent notifications
	// watched resolves a watched v3 session for Continue here.
	watched func(sessionID string) (*orchWatched, error)
	git     *orchGit
	agents  *orchAgents
	// queue holds messages sent while a thread was busy (nil: off).
	queue *QueueManager
	// acpCommand builds the process for an ACP registry entry.
	acpCommand func(a acpAgent, th *OThread) (*exec.Cmd, error)
	// acpCancelGrace is how long an ACP agent may take to end a cancelled turn.
	acpCancelGrace time.Duration
	// acpTurnTimeout overrides the acpTurnTimeoutMin setting (tests).
	acpTurnTimeout func() time.Duration
	// spendCfg overrides the spend settings (tests).
	spendCfg     func() SpendSettings
	smu          sync.Mutex
	spendStopped map[string]bool
	// notifier receives needs-you, finished, error and spend events.
	notifier func(notifyEvent)
	// groupNotified holds, per parent, the newest child update already announced (guarded by nmu).
	groupNotified map[string]int64
	// reportHeld marks parents whose subagent report waits on a spend limit (guarded by nmu).
	reportHeld map[string]bool
	// spendGranted marks threads whose current turn an Allow once let through (guarded by smu).
	spendGranted map[string]bool
}

func codexBinary() string {
	if v := os.Getenv("AGENT_MONITOR_CODEX_BIN"); v != "" {
		return v
	}
	if p := filepath.Join(homeDir(), ".local", "bin", "codex"); pathExists(p) {
		return p
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	return "codex"
}

// newCodexAppServerCmd builds the codex app-server process; every launch uses this one.
func newCodexAppServerCmd(extra ...string) *exec.Cmd {
	return exec.Command(codexBinary(), append([]string{"app-server"}, extra...)...)
}

func newOrchManager(store *OrchStore, approvals *ApprovalStore) *OrchManager {
	m := &OrchManager{
		store: store, approvals: approvals, rpcTimeout: 120 * time.Second,
		drivers: map[string]orchDriver{}, natives: map[string]string{}, procEnd: map[string]int64{}, spendStopped: map[string]bool{},
		reportHeld: map[string]bool{}, spendGranted: map[string]bool{},
		command: func(th *OThread, extra []string) *exec.Cmd {
			return newCodexAppServerCmd(extra...)
		},
		claude:  defaultClaudeConfig(),
		watched: lookupWatched,
		git:     newOrchGit(), agents: newOrchAgents(),
		acpCommand: func(a acpAgent, th *OThread) (*exec.Cmd, error) { return acpCommandFor(a) },
		mcp:        defaultOrchMCP, daemonURL: defaultDaemonURL(), stateDir: stateDir(),
	}
	m.holdFor = func() time.Duration {
		if approvals == nil {
			return 0
		}
		approvals.mu.Lock()
		defer approvals.mu.Unlock()
		return time.Duration(approvals.settings.DrivenApprovalTimeoutSec) * time.Second
	}
	if err := store.RecoverAfterRestart(); err != nil {
		log.Printf("orch: recover: %v", err)
	}
	if err := store.SweepGroups(); err != nil {
		log.Printf("orch: groups: %v", err)
	}
	if threads, _, err := store.Threads(); err == nil {
		for _, th := range threads {
			if th.NativeID != "" {
				m.natives[th.NativeID] = th.ID
			}
		}
	}
	return m
}

// DrivenID returns the driven thread id for a Codex native session id.
func (m *OrchManager) DrivenID(native string) string {
	if m == nil || native == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.natives[native]
}

// DrivenLive is true when a native session id belongs to a driven thread whose process runs a turn now.
// Only then does the user's hook step aside; a closed or idle thread's session gets normal hook handling.
func (m *OrchManager) DrivenLive(native string) bool {
	if m == nil || native == "" {
		return false
	}
	m.mu.Lock()
	d := m.drivers[m.natives[native]]
	m.mu.Unlock()
	return d != nil && d.live()
}

func (m *OrchManager) setNative(threadID, native string) {
	m.mu.Lock()
	m.natives[native] = threadID
	m.mu.Unlock()
}

func (m *OrchManager) driver(id string) (orchDriver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.drivers[id]; ok {
		return d, nil
	}
	th, err := m.store.Thread(id)
	if err != nil {
		return nil, err
	}
	var d orchDriver
	base := orchBase{m: m, id: id}
	switch th.Agent {
	case "claude":
		d = newClaudeDriver(base, th)
	case "codex", "":
		d = &codexDriver{orchBase: base, nativeID: th.NativeID, closing: th.Status == "closed",
			turnRuns: map[string]string{}, waits: map[string]*orchWait{}}
	case "pi":
		d = newPiDriver(base, th)
	default:
		d = newACPDriver(base, th)
	}
	m.drivers[id] = d
	return d, nil
}

type orchCreate struct {
	Agent          string `json:"agent"`
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Model          string `json:"model,omitempty"`
	Sandbox        string `json:"sandbox,omitempty"`
	ApprovalPolicy string `json:"approvalPolicy,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	// Profile is a Claude config dir name from /api/claude/profiles.
	Profile string `json:"profile,omitempty"`
	// Children are started with the thread (fan-out).
	Children []orchChildSpec `json:"children,omitempty"`
	// Workspace is "here" (default), "worktree" or "read-only" for a root thread.
	Workspace string `json:"workspace,omitempty"`
	// Attachments are upload ids sent with the first prompt.
	Attachments []string `json:"attachments,omitempty"`
	// Set by template runs and schedules.
	TemplateID string `json:"-"`
	ScheduleID string `json:"-"`
	CatchUp    bool   `json:"-"`
	AutoReview string `json:"-"`
	Where      string `json:"-"` // "terminal" starts a tmux session instead of a thread
}

func orchID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func gitInfo(cwd string) (repo, branch string) {
	run := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...)
		cmd.Env = gitEnv()
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if top := run("rev-parse", "--show-toplevel"); top != "" {
		repo = filepath.Base(top)
		if name := repoNameFromCommonDir(run("rev-parse", "--path-format=absolute", "--git-common-dir")); name != "" {
			repo = name
		}
		branch = run("rev-parse", "--abbrev-ref", "HEAD")
	}
	return repo, branch
}

// repoNameFromCommonDir names the main repository, so a linked worktree reports its origin repo, not its folder.
func repoNameFromCommonDir(common string) string {
	if common == "" {
		return ""
	}
	common = filepath.Clean(common)
	if filepath.Base(common) == ".git" {
		return filepath.Base(filepath.Dir(common))
	}
	return strings.TrimSuffix(filepath.Base(common), ".git")
}

func orchTitle(prompt string) string {
	t := strings.TrimSpace(firstLine(strings.TrimSpace(prompt)))
	if r := []rune(t); len(r) > 80 {
		t = string(r[:80])
	}
	return t
}

func (m *OrchManager) CreateThread(in orchCreate) (*OThread, error) {
	if strings.TrimSpace(in.Prompt) == "" {
		return nil, orchBadRequest("prompt is required")
	}
	imgs, err := m.resolveUploads(in.Attachments)
	if err != nil {
		return nil, err
	}
	if err := m.spendGate(""); err != nil {
		return nil, err
	}
	if in.Workspace == "read-only" {
		in.Sandbox = "read-only"
	}
	th, err := m.newThread(in, "")
	if err != nil {
		return nil, err
	}
	th.Title, th.Status = orchTitle(in.Prompt), "starting"
	if len(in.Children) > orchMaxRunning {
		return nil, orchBadRequest(fmt.Sprintf("at most %d children", orchMaxRunning))
	}
	for i := range in.Children {
		c := &in.Children[i]
		if c.Agent == "" {
			c.Agent = th.Agent
		}
		if err := m.checkChild(c, th.Depth, th.Cwd); err != nil {
			return nil, err
		}
	}
	switch in.Workspace {
	case "", "here":
	case "worktree":
		wt, cwd, err := m.addWorktree(th.Cwd, th.ID, th.Title)
		if err != nil {
			return nil, err
		}
		th.Workspace, th.Worktree, th.Cwd = "worktree", wt, cwd
		th.Repo, th.Branch = gitInfo(cwd)
	case "read-only":
		th.Workspace = "read-only"
	default:
		return nil, orchBadRequest("workspace must be here, worktree or read-only")
	}
	th.TemplateID, th.ScheduleID, th.CatchUp, th.AutoReview = in.TemplateID, in.ScheduleID, in.CatchUp, in.AutoReview
	if err := m.insertOrDrop(th); err != nil {
		return nil, err
	}
	prompt := in.Prompt
	if len(in.Children) > 0 {
		kids, err := m.fanOut(th, in.Children)
		if err != nil {
			m.rollbackFanOut(th.ID, kids)
			return nil, &orchHTTPError{422, "fan-out rolled back: " + err.Error()}
		}
		prompt = fanOutPrompt(prompt, kids)
	}
	return m.startThread(th.ID, prompt, imgs...)
}

// rollbackFanOut interrupts and closes the children a failed fan-out created, then the parent.
func (m *OrchManager) rollbackFanOut(parentID string, kids []*OThread) {
	for _, k := range kids {
		_ = m.Interrupt(k.ID)
		_ = m.Close(k.ID)
	}
	_ = m.Close(parentID)
}

// fanOut creates and starts a new thread's children; it returns those it created.
func (m *OrchManager) fanOut(parent *OThread, specs []orchChildSpec) ([]*OThread, error) {
	var kids []*OThread
	m.dmu.Lock()
	for _, spec := range specs {
		child, err := m.buildChild(parent, spec, 0) // earlier children are inserted, so they count already
		if err == nil {
			err = m.insertOrDrop(child)
		}
		if err != nil {
			m.dmu.Unlock()
			return kids, err
		}
		kids = append(kids, child)
	}
	m.dmu.Unlock()
	for i, k := range kids {
		if _, err := m.startThread(k.ID, specs[i].Prompt); err != nil {
			return kids, err
		}
	}
	return kids, nil
}

// newThread validates a create request and builds the thread row; nativeID is set when it continues a session.
func (m *OrchManager) newThread(in orchCreate, nativeID string) (*OThread, error) {
	if in.Agent == "" {
		in.Agent = "codex"
	}
	if !m.validAgent(in.Agent) {
		return nil, m.agentError()
	}
	if in.Agent == "claude" && in.Model != "" && !terminalModelPattern.MatchString(in.Model) {
		return nil, orchBadRequest("model has characters that are not allowed")
	}
	if strings.HasPrefix(in.Cwd, "~/") {
		in.Cwd = filepath.Join(homeDir(), in.Cwd[2:])
	}
	if !filepath.IsAbs(in.Cwd) {
		return nil, orchBadRequest("cwd must be an absolute path")
	}
	if st, err := os.Stat(in.Cwd); err != nil || !st.IsDir() {
		return nil, orchBadRequest("cwd does not exist")
	}
	repo, branch := gitInfo(in.Cwd)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: in.Agent, Cwd: in.Cwd, Repo: repo, Branch: branch,
		Model: in.Model, Status: "idle", NativeID: nativeID, CreatedAt: now, UpdatedAt: now, NotifyParent: boolPtr(true),
	}
	if in.Agent != "claude" && in.Agent != "codex" {
		if a, _ := m.acpAgent(in.Agent); resolveBinary(a.Command) == "" {
			return nil, orchBadRequest(a.Name + " is not installed: " + a.Command + " was not found")
		}
		if err := acpThreadOptions(th, in); err != nil {
			return nil, err
		}
		return th, nil
	}
	if in.Agent == "claude" {
		switch in.PermissionMode {
		case "":
			in.PermissionMode = "manual"
		case "manual", "acceptEdits", "plan", "auto":
		default:
			return nil, orchBadRequest("permissionMode must be manual, acceptEdits, plan or auto")
		}
		th.PermissionMode = in.PermissionMode
		if _, ok := claudeDirForProfile(in.Profile); !ok {
			return nil, orchBadRequest("profile is not a Claude config dir on this machine")
		}
		th.Profile = in.Profile
		if th.NativeID == "" {
			th.NativeID = newUUID()
		}
		return th, nil
	}
	switch in.Sandbox {
	case "":
		in.Sandbox = "workspace-write"
	case "read-only", "workspace-write":
	default:
		return nil, orchBadRequest("sandbox must be read-only or workspace-write")
	}
	switch in.ApprovalPolicy {
	case "":
		in.ApprovalPolicy = "on-request"
	case "untrusted", "on-request", "never":
	default:
		return nil, orchBadRequest("approvalPolicy must be untrusted, on-request or never")
	}
	th.Sandbox, th.ApprovalPolicy = in.Sandbox, in.ApprovalPolicy
	return th, nil
}

// insertThread stores a new thread and indexes its native id.
func (m *OrchManager) insertThread(th *OThread) error {
	if err := m.store.write(func(t *orchTx) error {
		if err := t.putThread(th); err != nil {
			return err
		}
		t.emit(th.ID, "thread.updated", map[string]any{"thread": th})
		if th.ParentID == "" {
			return nil
		}
		parent, err := t.thread(th.ParentID)
		if err != nil {
			return err
		}
		parent.Children = append(parent.Children, th.ID)
		if err := t.putThread(parent); err != nil {
			return err
		}
		t.emit(parent.ID, "thread.updated", map[string]any{"thread": parent})
		return nil
	}); err != nil {
		return err
	}
	if th.NativeID != "" {
		m.setNative(th.ID, th.NativeID)
	}
	return nil
}

func (m *OrchManager) Send(id, text string) (string, error) {
	return m.SendWith(id, text, nil)
}

// SendWith sends a message with optional image attachments (upload ids).
func (m *OrchManager) SendWith(id, text string, attachments []string) (string, error) {
	if strings.TrimSpace(text) == "" && len(attachments) == 0 {
		return "", orchBadRequest("text is required")
	}
	imgs, err := m.resolveUploads(attachments)
	if err != nil {
		return "", err
	}
	if _, err := m.store.Thread(id); err != nil {
		return "", err
	}
	if q, ok := sideCommand(text); ok && len(attachments) == 0 {
		_, err := m.Side(id, q) // a child agent: the session itself is not touched, so a live terminal is fine
		return "side", err
	}
	if m.handover(id).Live {
		return "", orchConflict("live")
	}
	if cmd := bangCommand(text); cmd != "" && len(attachments) == 0 {
		return m.runBang(id, cmd)
	}
	if err := m.spendGate(id); err != nil {
		return "", err
	}
	d, err := m.driver(id)
	if err != nil {
		return "", err
	}
	ctx, seq := m.store.bangContext(id)
	mode, err := d.send(ctx+text, imgs)
	if err == nil {
		m.store.dropBangContext(id, seq)
	}
	return mode, err
}

func (m *OrchManager) Interrupt(id string) error {
	if stopBang(id) {
		return nil
	}
	d, err := m.driver(id)
	if err != nil {
		return err
	}
	return d.interrupt()
}

func (m *OrchManager) Close(id string) error {
	d, err := m.driver(id)
	if err != nil {
		return err
	}
	d.close()
	return nil
}

// Shutdown stops every child process; the threads stay as they are in the DB.
func (m *OrchManager) Shutdown() {
	m.stopping.Store(true)
	m.mu.Lock()
	ds := make([]orchDriver, 0, len(m.drivers))
	for _, d := range m.drivers {
		ds = append(ds, d)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range ds {
		wg.Add(1)
		go func() { defer wg.Done(); d.shutdown() }()
	}
	wg.Wait()
}
