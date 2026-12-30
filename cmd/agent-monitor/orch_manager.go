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
func orchForbidden(msg string) error  { return &orchHTTPError{403, msg} }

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

	mu             sync.Mutex
	stopping       atomic.Bool // daemon shutdown: child exits are not recorded as failures
	drivers        map[string]orchDriver
	driverVersions map[string]uint64
	natives        map[string]string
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
		acpCommand: func(a acpAgent, th *OThread) (*exec.Cmd, error) { return acpCommandForThread(a, th) },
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
	if approvals != nil {
		approvals.mu.Lock()
		approvals.drivenReadOnly = m.approvalThreadReadOnly
		approvals.mu.Unlock()
	}
	if err := store.RecoverAfterRestart(); err != nil {
		log.Printf("orch: recover: %v", err)
	}
	if err := store.SweepGroups(); err != nil {
		log.Printf("orch: groups: %v", err)
	}
	if threads, _, err := store.Threads(); err == nil {
		for _, th := range threads {
			if th.NativeID != "" && !th.PendingFork {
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
	case "opencode":
		d = newOpencodeHTTPDriver(base, th)
	default:
		d = newACPDriver(base, th)
	}
	m.drivers[id] = d
	return d, nil
}

type orchCreate struct {
	ReservedID     string `json:"-"`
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
	// Cursor ACP launch options (-w, --worktree-base, --add-dir, --auto-review).
	CursorWorktree   string   `json:"cursorWorktree,omitempty"`
	WorktreeBase     string   `json:"worktreeBase,omitempty"`
	AddDirs          []string `json:"addDirs,omitempty"`
	CursorAutoReview bool     `json:"cursorAutoReview,omitempty"`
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
	validCwd, err := validateExistingDir(in.Cwd)
	if err != nil {
		return nil, err
	}
	in.Cwd = validCwd
	repo, branch := gitInfo(in.Cwd)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: in.Agent, Cwd: in.Cwd, Repo: repo, Branch: branch,
		Model: in.Model, Status: "idle", NativeID: nativeID, CreatedAt: now, UpdatedAt: now, NotifyParent: boolPtr(true),
	}
	if in.ReservedID != "" {
		th.ID = in.ReservedID
	}
	if in.Agent != "claude" && in.Agent != "codex" {
		if a, _ := m.acpAgent(in.Agent); resolveBinary(a.Command) == "" {
			return nil, orchBadRequest(a.Name + " is not installed: " + a.Command + " was not found")
		}
		if in.Agent == "opencode" {
			if err := opencodeThreadOptions(th, in); err != nil {
				return nil, err
			}
			return th, nil
		}
		if err := acpThreadOptions(th, in); err != nil {
			return nil, err
		}
		if in.Agent == "cursor" {
			if err := cursorThreadOptions(th, in); err != nil {
				return nil, err
			}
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
	if th.NativeID != "" && !th.PendingFork {
		m.setNative(th.ID, th.NativeID)
	}
	return nil
}

// opencodeThreadOptions validates the OpenCode agent mode and enforces plan mode for read-only sandboxes.
func opencodeThreadOptions(th *OThread, in orchCreate) error {
	mode, err := normalizeOpencodeMode(in.PermissionMode, false)
	if err != nil {
		return err
	}
	if in.Sandbox == "read-only" || in.Workspace == "read-only" || (th != nil && threadReadOnly(th)) {
		mode, err = normalizeOpencodeMode("plan", true)
		if err != nil {
			return err
		}
	}
	th.PermissionMode = mode
	return nil
}

// approvalThreadReadOnly reports whether an approval belongs to a read-only driven thread.
func (m *OrchManager) approvalThreadReadOnly(a *Approval) bool {
	if m == nil || m.store == nil || a == nil {
		return false
	}
	id := strings.TrimSpace(a.DrivenID)
	if id == "" && a.SessionID != "" {
		native := a.SessionID
		if _, rest, ok := strings.Cut(native, ":"); ok {
			native = rest
		}
		id = m.DrivenID(native)
	}
	if id == "" {
		return false
	}
	th, err := m.store.Thread(id)
	return err == nil && threadReadOnly(th)
}

// checkSendGates enforces handover and spend-cap guards before sending or queueing work on a thread.
func (m *OrchManager) checkSendGates(id string) error {
	if m.handover(id).Live {
		return orchConflict("live")
	}
	return m.spendGate(id)
}

// modelCommand extracts the target model from a "/model <name>" slash command.
func modelCommand(text string) (string, bool) {
	t := strings.TrimSpace(text)
	if len(t) <= 6 || !strings.EqualFold(t[:6], "/model") {
		return "", false
	}
	if t[6] != ' ' && t[6] != '\t' {
		return "", false
	}
	arg := strings.TrimSpace(t[6:])
	if arg == "" {
		return "", false
	}
	return arg, true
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
	if model, ok := modelCommand(text); ok && len(attachments) == 0 {
		return "model", m.setAcpSetting(id, "model", model)
	}
	if m.handover(id).Live {
		return "", orchConflict("live")
	}
	if cmd := bangCommand(text); cmd != "" && len(attachments) == 0 {
		return m.runBang(id, cmd)
	}
	if err := m.checkSendGates(id); err != nil {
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

// cursorThreadOptions validates and stores Cursor-specific ACP launch options on th.
func cursorThreadOptions(th *OThread, in orchCreate) error {
	switch in.Sandbox {
	case "":
	case "enabled", "disabled":
		th.Sandbox = in.Sandbox
	case "read-only":
		th.Sandbox = "enabled"
	default:
		return orchBadRequest("cursor sandbox must be enabled or disabled")
	}
	if wt := strings.TrimSpace(in.CursorWorktree); wt != "" {
		if strings.HasPrefix(wt, "-") {
			return orchBadRequest("cursorWorktree must not start with -")
		}
		th.CursorWorktree = wt
	}
	if base := strings.TrimSpace(in.WorktreeBase); base != "" {
		if strings.HasPrefix(base, "-") {
			return orchBadRequest("worktreeBase must not start with -")
		}
		th.WorktreeBase = base
	}
	for _, raw := range in.AddDirs {
		dir := strings.TrimSpace(raw)
		if dir == "" {
			continue
		}
		if strings.HasPrefix(dir, "~/") {
			dir = filepath.Join(homeDir(), dir[2:])
		}
		if !filepath.IsAbs(dir) {
			return orchBadRequest("addDirs entries must be absolute paths")
		}
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return orchBadRequest("addDirs directory does not exist: " + dir)
		}
		th.AddDirs = append(th.AddDirs, filepath.Clean(dir))
	}
	th.CursorAutoReview = in.CursorAutoReview
	return nil
}

// Steer sends a mid-turn steering prompt using the driver's native steer support.
func (m *OrchManager) Steer(id, text string, attachments []string) (string, error) {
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
	if err := m.checkSendGates(id); err != nil {
		return "", err
	}
	d, err := m.driver(id)
	if err != nil {
		return "", err
	}
	switch drv := d.(type) {
	case *piDriver:
		return drv.Steer(text, imgs)
	case *opencodeHTTPDriver:
		return drv.Steer(text, imgs)
	case *acpDriver:
		return drv.Steer(text, imgs)
	default:
		return d.send(text, imgs)
	}
}

// FollowUp queues a message natively on Pi or Codex, or falls back to the daemon queue.
func (m *OrchManager) FollowUp(ctx context.Context, id, text string, attachments []string) (string, error) {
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
	if err := m.checkSendGates(id); err != nil {
		return "", err
	}
	d, err := m.driver(id)
	if err != nil {
		return "", err
	}
	switch drv := d.(type) {
	case *piDriver:
		return drv.FollowUp(text, imgs)
	case *codexDriver:
		if len(imgs) == 0 && drv.live() {
			if _, err := drv.QueueAdd(ctx, text); err == nil {
				return "queued", nil
			} else if err != errQueueUnsupported || m.queue == nil {
				return "", err
			}
		}
	}
	if m.queue != nil {
		var reserved string
		if ctx != nil {
			reserved, _ = ctx.Value(deliveryReservationKey{}).(string)
		}
		if _, err := m.queue.add(id, queueAdd{Text: text, Attachments: attachments}, reserved); err != nil {
			return "", err
		}
		return "queued", nil
	}
	return m.SendWith(id, text, attachments)
}

type orchRevertIn struct {
	MessageID string `json:"messageId,omitempty"`
	TurnID    string `json:"turnId,omitempty"`
	PartID    string `json:"partId,omitempty"`
	NumTurns  int    `json:"numTurns,omitempty"`
	DryRun    bool   `json:"dryRun,omitempty"`
	Unrevert  bool   `json:"unrevert,omitempty"`
}

// Revert invokes native file rewind or turn rollback for Claude, Codex, and OpenCode drivers.
func (m *OrchManager) Revert(ctx context.Context, id string, in orchRevertIn) (map[string]any, error) {
	if _, err := m.store.Thread(id); err != nil {
		return nil, err
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	switch drv := d.(type) {
	case *claudeDriver:
		res, err := drv.RewindFiles(ctx, in.MessageID, in.DryRun)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "claude-rewind", "result": res}, nil
	case *codexDriver:
		var res *CodexRevertResult
		if strings.TrimSpace(in.TurnID) != "" {
			res, err = drv.Revert(ctx, in.TurnID)
		} else {
			n := in.NumTurns
			if n <= 0 {
				n = 1
			}
			res, err = drv.Rollback(ctx, n)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "codex-revert", "result": res}, nil
	case *opencodeHTTPDriver:
		var info *opencodeHTTPSessionInfo
		if in.Unrevert {
			info, err = drv.Unrevert(ctx)
		} else {
			info, err = drv.Revert(ctx, in.MessageID, in.PartID)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "opencode-revert", "session": info}, nil
	default:
		return nil, orchBadRequest("this agent does not support native revert")
	}
}

// Compact triggers native context compaction for Pi or session summarization for OpenCode.
func (m *OrchManager) Compact(ctx context.Context, id, instructions string) (map[string]any, error) {
	if _, err := m.store.Thread(id); err != nil {
		return nil, err
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	switch drv := d.(type) {
	case *piDriver:
		res, err := drv.Compact(instructions)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "pi-compact", "result": res}, nil
	case *opencodeHTTPDriver:
		if err := drv.Summarize(ctx, "", "", true); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "opencode-summarize"}, nil
	default:
		return nil, orchBadRequest("this agent does not support native compact")
	}
}

// NativeQueueList reads the driver's built-in queue for Codex, Pi, or ACP threads.
func (m *OrchManager) NativeQueueList(ctx context.Context, id string) (map[string]any, error) {
	if _, err := m.store.Thread(id); err != nil {
		return nil, err
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	switch drv := d.(type) {
	case *codexDriver:
		items, err := drv.QueueList(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"via": "codex-queue", "items": items}, nil
	case *piDriver:
		steer, follow := drv.QueuedMessages()
		return map[string]any{"via": "pi-queue", "steering": steer, "followUp": follow}, nil
	case *acpDriver:
		return map[string]any{"via": "acp-queue", "prompts": drv.queuedPrompts()}, nil
	default:
		return nil, orchBadRequest("this agent does not expose a native queue")
	}
}

// NativeQueueAdd appends an item to a driven Codex, Pi, or ACP queue.
func (m *OrchManager) NativeQueueAdd(ctx context.Context, id, text string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, orchBadRequest("text is required")
	}
	if _, err := m.store.Thread(id); err != nil {
		return nil, err
	}
	if err := m.checkSendGates(id); err != nil {
		return nil, err
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	switch drv := d.(type) {
	case *codexDriver:
		item, err := drv.QueueAdd(ctx, text)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "codex-queue", "item": item}, nil
	case *piDriver:
		mode, err := drv.FollowUp(text, nil)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "pi-queue", "mode": mode}, nil
	case *acpDriver:
		mode, err := drv.send(text, nil)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "via": "acp-queue", "mode": mode}, nil
	default:
		return nil, orchBadRequest("this agent does not expose a native queue")
	}
}

// NativeQueueUpdate updates one queued item on a driven Codex thread.
func (m *OrchManager) NativeQueueUpdate(ctx context.Context, id, itemID, text string) (*CodexQueuedSubmission, error) {
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	cd, ok := d.(*codexDriver)
	if !ok {
		return nil, orchBadRequest("native queue update is supported on Codex threads")
	}
	return cd.QueueUpdate(ctx, itemID, text)
}

// NativeQueueDelete removes one queued item on a driven Codex thread.
func (m *OrchManager) NativeQueueDelete(ctx context.Context, id, itemID string) (bool, error) {
	d, err := m.driver(id)
	if err != nil {
		return false, err
	}
	cd, ok := d.(*codexDriver)
	if !ok {
		return false, orchBadRequest("native queue delete is supported on Codex threads")
	}
	return cd.QueueDelete(ctx, itemID)
}

// NativeQueueReorder reorders queued items on a driven Codex thread.
func (m *OrchManager) NativeQueueReorder(ctx context.Context, id string, ids []string) error {
	d, err := m.driver(id)
	if err != nil {
		return err
	}
	cd, ok := d.(*codexDriver)
	if !ok {
		return orchBadRequest("native queue reorder is supported on Codex threads")
	}
	return cd.QueueReorder(ctx, ids)
}

// NativeQueueStart starts the next queued item immediately on a driven Codex thread.
func (m *OrchManager) NativeQueueStart(ctx context.Context, id string) (*CodexQueueStartResult, error) {
	if _, err := m.store.Thread(id); err != nil {
		return nil, err
	}
	if err := m.checkSendGates(id); err != nil {
		return nil, err
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	cd, ok := d.(*codexDriver)
	if !ok {
		return nil, orchBadRequest("native queue start is supported on Codex threads")
	}
	return cd.QueueStart(ctx)
}

// OpencodeDriver returns the driven opencodeHTTPDriver for a thread or native session id.
func (m *OrchManager) OpencodeDriver(id string) (*opencodeHTTPDriver, error) {
	if tid := m.resolveDriverID(id); tid != "" {
		id = tid
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	od, ok := d.(*opencodeHTTPDriver)
	if !ok {
		return nil, orchBadRequest("thread is not an OpenCode HTTP driver")
	}
	return od, nil
}

// AnyOpencodeDriver returns any currently loaded opencodeHTTPDriver for global OpenCode queries.
func (m *OrchManager) AnyOpencodeDriver() *opencodeHTTPDriver {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.drivers {
		if od, ok := d.(*opencodeHTTPDriver); ok {
			return od
		}
	}
	return nil
}

// PiDriver returns the driven piDriver for a thread or native session id.
func (m *OrchManager) PiDriver(id string) (*piDriver, error) {
	if tid := m.resolveDriverID(id); tid != "" {
		id = tid
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	pd, ok := d.(*piDriver)
	if !ok {
		return nil, orchBadRequest("thread is not a Pi RPC driver")
	}
	return pd, nil
}

// ACPDriver returns the driven acpDriver for a thread or native session id.
func (m *OrchManager) ACPDriver(id string) (*acpDriver, error) {
	if tid := m.resolveDriverID(id); tid != "" {
		id = tid
	}
	d, err := m.driver(id)
	if err != nil {
		return nil, err
	}
	ad, ok := d.(*acpDriver)
	if !ok {
		return nil, orchBadRequest("thread is not an ACP driver")
	}
	return ad, nil
}

// SetConfigOption sets an ACP config option (context, fast, maxMode, thought_level) on a driven thread.
func (m *OrchManager) SetConfigOption(id, configID, value string) ([]acpConfigOption, error) {
	ad, err := m.ACPDriver(id)
	if err != nil {
		return nil, err
	}
	if err := ad.SetConfigOption(configID, value); err != nil {
		return nil, err
	}
	return ad.acpModelConfigOptions(), nil
}

func (m *OrchManager) resolveDriverID(id string) string {
	if id == "" {
		return ""
	}
	if _, err := m.store.Thread(id); err == nil {
		return id
	}
	_, raw := splitAgentID(id)
	if raw == "" {
		raw = id
	}
	return m.DrivenID(raw)
}
