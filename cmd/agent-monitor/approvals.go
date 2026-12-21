package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Approval struct {
	ID             string           `json:"id"`
	Agent          string           `json:"agent"`
	SessionID      string           `json:"sessionId"`
	Cwd            string           `json:"cwd"`
	Kind           string           `json:"kind"`
	ToolName       string           `json:"toolName"`
	Input          map[string]any   `json:"input"`
	Summary        string           `json:"summary"`
	Risk           string           `json:"risk"`
	RiskReason     string           `json:"riskReason"`
	Suggestions    []any            `json:"suggestions,omitempty"`
	Questions      []map[string]any `json:"questions,omitempty"`
	Plan           string           `json:"plan,omitempty"`
	AllowedPrompts []string         `json:"allowedPrompts,omitempty"`
	PlanOptions    []string         `json:"planOptions,omitempty"`
	Notes          []string         `json:"notes,omitempty"` // facts the card shows beside the tool (sandbox escalation, Auto-review reason)
	CreatedAt      int64            `json:"createdAt"`
	HoldUntil      int64            `json:"holdUntil"`
	// Passable: a held hook of a session with a terminal, so "Answer in terminal" can release it there.
	Passable  bool            `json:"passable,omitempty"`
	State     string          `json:"state"`
	DecidedAt int64           `json:"decidedAt,omitempty"`
	DecidedBy string          `json:"decidedBy,omitempty"`
	Message   string          `json:"message,omitempty"`
	RuleID    string          `json:"ruleId,omitempty"`
	AlwaysOK  bool            `json:"alwaysOk"`
	DrivenID  string          `json:"drivenId,omitempty"`
	RootID    string          `json:"rootId,omitempty"`
	Options   []acpPermOption `json:"options,omitempty"`
	// Source "terminal-shown": the CLI shows its own prompt too, and a card decision is typed into it.
	Source       string    `json:"source,omitempty"`
	SentAt       int64     `json:"sentAt,omitempty"`
	Choice       string    `json:"choice,omitempty"`
	ToolUseID    string    `json:"toolUseId,omitempty"`
	Group        string    `json:"group,omitempty"`
	DeviceID     string    `json:"deviceId,omitempty"`
	DeviceName   string    `json:"deviceName,omitempty"`
	Proof        *bioProof `json:"proof,omitempty"`
	GroupPattern string    `json:"groupPattern,omitempty"`
	fullText     string
	// noAutoAllow keeps allow rules from answering (read-only workspaces); deny rules still apply.
	noAutoAllow bool
}

type Rule struct {
	ID        string `json:"id"`
	Action    string `json:"action"`
	Agent     string `json:"agent,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Pattern   string `json:"pattern,omitempty"`
	CwdPrefix string `json:"cwdPrefix,omitempty"`
	Note      string `json:"note,omitempty"`
	CreatedAt int64  `json:"createdAt"`
	Hits      int    `json:"hits"`
}

type ApprovalSettings struct {
	HoldSeconds         int  `json:"holdSeconds"`
	QuestionHoldSeconds int  `json:"questionHoldSeconds"`
	SkipWhenFocused     bool `json:"skipWhenFocused"`
	// DrivenApprovalTimeoutSec declines a driven thread's approval after this long; 0 waits for the user.
	DrivenApprovalTimeoutSec int `json:"drivenApprovalTimeoutSec"`
	// ApprovalsMode "hold" (default) holds the hook and answers it directly; "both" shows the agent's own prompt
	// and types a remote answer into the terminal.
	ApprovalsMode string `json:"approvalsMode"`
	// ModeSet: the person chose ApprovalsMode; until then hold is the default, and Cursor keeps its own lists.
	ModeSet bool `json:"modeSet,omitempty"`
	// BioMinRisk: the lowest risk (low, medium, high) whose approval needs Face ID or a passkey; empty = medium.
	BioMinRisk string `json:"bioMinRisk,omitempty"`
	// BioTrustMin: minutes one signature covers the same session's low and medium approvals; nil = 10, 0 = off.
	BioTrustMin *int `json:"bioTrustMin,omitempty"`
	// CursorHoldMin: minutes a finished Cursor turn waits for a message while you are away; nil = 30, 0 = off.
	CursorHoldMin *int `json:"cursorHoldMin,omitempty"`
}

type approvalDecision struct {
	Behavior     string            `json:"behavior"`
	Message      string            `json:"message,omitempty"`
	Interrupt    bool              `json:"interrupt,omitempty"`
	UpdatedInput map[string]any    `json:"updatedInput,omitempty"`
	Always       bool              `json:"always,omitempty"`
	Answers      map[string]string `json:"answers,omitempty"`
	Surface      string            `json:"surface,omitempty"`
	// OptionID picks one of Approval.Options (ACP agents).
	OptionID string `json:"optionId,omitempty"`
	device   *Device
	proof    *bioProof
	// limited: the sender is below admin, so it may not add a lasting rule ("always").
	limited bool
	// readOnly: the approval belongs to a read-only driven thread.
	readOnly bool
	// AlwaysScope "claude" returns the CLI's permission_suggestions instead of adding an agent-monitor rule.
	AlwaysScope string `json:"alwaysScope,omitempty"`
	// ApplySuggestions is the web alias for always + alwaysScope "claude".
	ApplySuggestions bool `json:"applySuggestions,omitempty"`
	// PlanMode picks a permission mode (e.g. acceptEdits, bypassPermissions) when approving ExitPlanMode.
	PlanMode string `json:"planMode,omitempty"`
	// ForMinutes opens a window that allows the session's later low and medium requests.
	ForMinutes int `json:"forMinutes,omitempty"`
}

// Hook endpoint flavours; each answers in its own JSON shape.
const (
	hookClaudePermission = "claude-permission"
	hookClaudePretool    = "claude-pretool"
	hookCodex            = "codex"
	hookCodexPretool     = "codex-pretool"
	hookCursor           = "cursor" // beforeShellExecution and beforeMCPExecution
)

type pendingApproval struct {
	a     *Approval
	hook  string
	reply chan approvalDecision
	term  *termWatch
	seq   uint64
}

type ApprovalStore struct {
	mu       sync.Mutex
	dir      string
	pending  map[string]*pendingApproval
	nextSeq  uint64
	recent   []*Approval
	rules    []Rule
	hitsSave *time.Timer // a pending write of the rule hit counts
	settings ApprovalSettings
	db       *sql.DB
	// focused reports whether the user is looking at the session's tmux pane right now.
	focused func(storeID string) bool
	// reachable reports whether the session has a live host or tmux pane to type into.
	reachable func(storeID string) bool
	// drivenReadOnly reports whether an approval belongs to a read-only driven thread.
	drivenReadOnly func(a *Approval) bool
}

var (
	approvalStore     *ApprovalStore
	approvalStoreOnce sync.Once
)

func registerApprovalRoutes(mux *http.ServeMux) {
	approvalStoreOnce.Do(func() { approvalStore = newApprovalStore(stateDir()) })
	approvalStore.routes(mux)
}

// pendingApprovalsBySession counts pending approvals per store id.
func pendingApprovalsBySession() map[string]int {
	out := map[string]int{}
	if approvalStore != nil {
		approvalStore.mu.Lock()
		for _, p := range approvalStore.pending {
			out[p.a.SessionID]++
		}
		approvalStore.mu.Unlock()
	}
	for _, entry := range allCursorDaemonPendingInteractions() {
		out[sid(ToolCursor, entry.SessionID)]++
	}
	return out
}

func newApprovalStore(dir string) *ApprovalStore {
	_ = os.MkdirAll(dir, 0o755)
	s := &ApprovalStore{
		dir:       dir,
		pending:   map[string]*pendingApproval{},
		settings:  ApprovalSettings{HoldSeconds: 120, QuestionHoldSeconds: 600, SkipWhenFocused: true},
		focused:   newAttentionProbe().focused,
		reachable: terminalReachable,
	}
	if b, err := os.ReadFile(filepath.Join(dir, "approval-settings.json")); err == nil {
		_ = json.Unmarshal(b, &s.settings)
	}
	s.normalizeSettings()
	if b, err := os.ReadFile(filepath.Join(dir, "approval-rules.json")); err == nil {
		if err := json.Unmarshal(b, &s.rules); err != nil {
			log.Printf("approvals: bad approval-rules.json: %v", err)
		}
	} else {
		now := time.Now().UnixMilli()
		for i, t := range []string{"Read", "Grep", "Glob", "LS"} {
			s.rules = append(s.rules, Rule{ID: fmt.Sprintf("seed-allow-%d", i+1), Action: "allow", Tool: t, Note: "read-only tool", CreatedAt: now})
		}
		for i, p := range []string{"brew install*", "sudo *", "launchctl *"} {
			s.rules = append(s.rules, Rule{ID: fmt.Sprintf("seed-deny-%d", i+1), Action: "deny", Pattern: p, Note: "system change: run it yourself", CreatedAt: now})
		}
		s.saveRulesLocked()
	}
	s.openDB()
	return s
}

func (s *ApprovalStore) normalizeSettings() {
	if s.settings.HoldSeconds <= 0 {
		s.settings.HoldSeconds = 120
	}
	if s.settings.QuestionHoldSeconds <= 0 {
		s.settings.QuestionHoldSeconds = 600
	}
	if !s.settings.ModeSet {
		s.settings.ApprovalsMode = approvalsModeHold
	} else if s.settings.ApprovalsMode != approvalsModeHold {
		s.settings.ApprovalsMode = approvalsModeBoth
	}
}

func (s *ApprovalStore) openDB() {
	db, err := sql.Open("sqlite", filepath.Join(s.dir, "approvals.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS approvals(
			id TEXT PRIMARY KEY, created_at INTEGER, decided_at INTEGER, state TEXT,
			agent TEXT, session TEXT, tool TEXT, summary TEXT, json TEXT)`)
		if err == nil {
			_, err = db.Exec(`CREATE INDEX IF NOT EXISTS approvals_decided ON approvals(decided_at)`)
		}
	}
	if err != nil {
		log.Printf("approvals: audit db unavailable: %v", err)
		return
	}
	s.db = db
	if list, err := s.audit(0, 100); err == nil {
		for i := len(list) - 1; i >= 0; i-- {
			s.recent = append(s.recent, list[i])
		}
	}
}

func (s *ApprovalStore) audit(since int64, limit int) ([]*Approval, error) {
	out := []*Approval{}
	if s.db == nil {
		return out, nil
	}
	rows, err := s.db.Query(`SELECT json FROM approvals WHERE decided_at >= ? ORDER BY decided_at DESC LIMIT ?`, since, limit)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var js string
		if rows.Scan(&js) != nil {
			continue
		}
		a := &Approval{}
		if json.Unmarshal([]byte(js), a) == nil {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

func (s *ApprovalStore) auditOne(id string) *Approval {
	if s.db == nil {
		return nil
	}
	var raw string
	if s.db.QueryRow(`SELECT json FROM approvals WHERE id = ?`, id).Scan(&raw) != nil {
		return nil
	}
	var a Approval
	if json.Unmarshal([]byte(raw), &a) != nil {
		return nil
	}
	return &a
}

// proofCheck checks a stored decision's signature again, against the key it was made with.
func proofCheck(a *Approval) map[string]any {
	out := map[string]any{"id": a.ID, "device": a.DeviceName, "decidedAt": a.DecidedAt, "state": a.State}
	switch {
	case a.Proof == nil:
		out["ok"], out["detail"] = false, "no signature: decided on the Mac, by a rule, or by a device with no Face ID or passkey"
	case a.Proof.Kind == "trusted":
		out["ok"], out["kind"], out["detail"] = true, "trusted", "inside the trust window of an earlier signature from this device"
	default:
		err := checkProof(a.Proof)
		out["ok"], out["kind"] = err == nil, a.Proof.Kind
		if err != nil {
			out["detail"] = err.Error()
		} else {
			out["detail"] = "the signature matches the request and the device key"
		}
	}
	return out
}

func (s *ApprovalStore) writeAudit(a *Approval) {
	if s.db == nil {
		return
	}
	b, _ := json.Marshal(a)
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO approvals(id, created_at, decided_at, state, agent, session, tool, summary, json)
		VALUES(?,?,?,?,?,?,?,?,?)`, a.ID, a.CreatedAt, a.DecidedAt, a.State, a.Agent, a.SessionID, a.ToolName, a.Summary, string(b)); err != nil {
		log.Printf("approvals: audit write: %v", err)
	}
}

func writeFileAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *ApprovalStore) saveRulesLocked() {
	if err := writeFileAtomic(filepath.Join(s.dir, "approval-rules.json"), s.rules); err != nil {
		log.Printf("approvals: save rules: %v", err)
	}
}

func newApprovalID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "ap_" + hex.EncodeToString(b)
}

func copyApproval(a *Approval) *Approval {
	c := *a
	return &c
}

// hookPayload is the union of the Claude and Codex hook inputs we read.
type hookPayload struct {
	SessionID             string `json:"session_id"`
	TranscriptPath        string `json:"transcript_path"`
	Cwd                   string `json:"cwd"`
	HookEventName         string `json:"hook_event_name"`
	ToolName              string `json:"tool_name"`
	ToolInput             any    `json:"tool_input"`
	PermissionSuggestions []any  `json:"permission_suggestions"`
	TurnID                string `json:"turn_id"`
	ToolUseID             string `json:"tool_use_id"`
	// Cursor hook fields
	ConversationID   string                 `json:"conversation_id"`
	Command          string                 `json:"command"`
	WorkspaceRoots   []string               `json:"workspace_roots"`
	MCPServer        string                 `json:"mcp_server_name"`
	CursorVersion    string                 `json:"cursor_version"`
	SubagentType     string                 `json:"subagent_type"`
	SubagentID       string                 `json:"subagent_id"`
	ParentAgentID    string                 `json:"parent_agent_id"`
	ParentToolCallID string                 `json:"parent_tool_call_id"`
	Model            string                 `json:"model"`
	Prompt           string                 `json:"prompt"`
	GenerationID     string                 `json:"generation_id"`
	Attachments      []cursorHookAttachment `json:"attachments"`
	InputTokens      int64                  `json:"input_tokens"`
	OutputTokens     int64                  `json:"output_tokens"`
	CacheReadTokens  int64                  `json:"cache_read_tokens"`
	CacheWriteTokens int64                  `json:"cache_write_tokens"`
	Reason           string                 `json:"reason"`
	raw              map[string]any
}

// cursorBase sets the session and folder of a Cursor hook.
func cursorBase(p hookPayload) hookPayload {
	p.SessionID = firstOf(p.ConversationID, p.SessionID)
	if p.Cwd == "" && len(p.WorkspaceRoots) > 0 {
		p.Cwd = p.WorkspaceRoots[0]
	}
	return p
}

// cursorPayload maps a Cursor permission hook onto the fields Claude's hook uses.
func cursorPayload(p hookPayload) hookPayload {
	p = cursorBase(p)
	switch p.HookEventName {
	case "beforeMCPExecution":
		p.ToolName = "mcp__" + p.MCPServer + "__" + p.ToolName
		_, p.ToolInput = cursorToolOf("", p.ToolInput)
	case "beforeReadFile":
		p.ToolName = "Read"
		fp := firstOf(str(p.raw["file_path"]), str(p.raw["path"]))
		_, in := cursorToolOf("Read", p.ToolInput)
		if fp != "" && str(in["file_path"]) == "" {
			in["file_path"] = fp
		}
		p.ToolInput = in
	case "preToolUse":
		p.ToolName, p.ToolInput = cursorToolOf(p.ToolName, p.ToolInput)
	default:
		p.ToolName, p.ToolInput = "Bash", map[string]any{"command": p.Command}
	}
	return p
}

func buildApproval(hook string, p hookPayload) *Approval {
	agent := "claude"
	if hook == hookCodex || hook == hookCodexPretool {
		agent = "codex"
	} else if hook == hookCursor {
		agent = "cursor"
	}
	input, ok := p.ToolInput.(map[string]any)
	if !ok {
		input = map[string]any{}
		if p.ToolInput != nil {
			input["value"] = p.ToolInput
		}
	}
	a := &Approval{
		ID: newApprovalID(), Agent: agent, SessionID: agent + ":" + p.SessionID, Cwd: p.Cwd,
		Kind: "permission", ToolName: p.ToolName, Input: input, CreatedAt: time.Now().UnixMilli(), State: "pending",
		ToolUseID: firstOf(p.ToolUseID, str(p.raw["tool_call_id"]), str(p.raw["toolCallId"])),
	}
	if p.ToolName == "" {
		a.ToolName = "tool"
	}
	switch p.ToolName {
	case "AskUserQuestion", "AskQuestion", "request_user_input", "request_user_input_async":
		a.Kind = "question"
		a.Questions = normalizeQuestions(input["questions"])
	case "ExitPlanMode", "CreatePlan":
		a.Kind = "plan"
		a.Plan = firstOf(str(input["plan"]), str(input["content"]))
		if a.Plan == "" {
			if pf := firstOf(str(input["planFilePath"]), str(input["plan_file_path"])); pf != "" {
				a.Plan = readSafePlanFile(pf, p.Cwd)
			}
		}
		a.AllowedPrompts = parseAllowedPrompts(input["allowedPrompts"])
		a.PlanOptions = parsePlanOptions(input["planOptions"], input["options"])
	case "EnterPlanMode":
		a.noAutoAllow = true
	case "SwitchMode":
		a.noAutoAllow = true
		if exp := strings.TrimSpace(str(input["explanation"])); exp != "" {
			a.Notes = append(a.Notes, exp)
		}
	}
	if agent == "codex" {
		a.Notes = append(a.Notes, codexEscalationNotes(p, input)...)
	}
	if hook == hookClaudePermission {
		a.Suggestions = p.PermissionSuggestions
	}
	a.fullText = approvalText(a.Kind, a.ToolName, input)
	if a.Kind == "plan" && a.fullText == "Plan approval" && a.Plan != "" {
		if title := planTitleFromText(a.Plan); title != "" {
			a.fullText = title
		}
	}
	a.Summary = clipString(strings.Join(strings.Fields(a.fullText), " "), 300)
	a.Risk, a.RiskReason = shownRisk(a.Kind, a.ToolName, strings.Join(strings.Fields(a.fullText), " "))
	if isShellTool(a.ToolName) && isCompoundShell(a.fullText) && a.Risk == "low" {
		a.Risk, a.RiskReason = "medium", "chained, piped or redirected command"
	}
	a.AlwaysOK = a.Kind == "permission" && a.Risk != "high" && !(isShellTool(a.ToolName) && isCompoundShell(a.fullText)) && alwaysPattern(a) != ""
	if a.AlwaysOK && a.Cwd != "" {
		// Requests with one group are what one Always rule would cover: "Allow these N" answers them together.
		a.GroupPattern = alwaysPattern(a)
		a.Group = suggestKey(a.Agent, a.ToolName, a.GroupPattern, a.Cwd)
	}
	return a
}

// matchRule applies deny before allow before hold; it bumps the hit count.
func (s *ApprovalStore) matchRule(a *Approval) *Rule {
	return s.matchRuleOf(a, "deny", "allow", "hold")
}

// saveHitsSoonLocked writes the rule file once for a burst of matches, not once per match.
func (s *ApprovalStore) saveHitsSoonLocked() {
	if s.hitsSave != nil {
		return
	}
	s.hitsSave = time.AfterFunc(10*time.Second, func() {
		s.mu.Lock()
		s.hitsSave = nil
		s.saveRulesLocked()
		s.mu.Unlock()
	})
}

func (s *ApprovalStore) matchRuleOf(a *Approval, actions ...string) *Rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, action := range actions {
		if a.Kind != "permission" && action != "hold" {
			continue
		}
		if action == "allow" && !a.AlwaysOK {
			continue // high risk or compound shell: rules may deny or hold, never allow
		}
		for i := range s.rules {
			if s.rules[i].Action == action && ruleMatches(s.rules[i], a) {
				s.rules[i].Hits++
				s.saveHitsSoonLocked()
				r := s.rules[i]
				return &r
			}
		}
	}
	return nil
}

// hookResponse renders a decision in the shape the calling agent expects.
func hookResponse(hook string, a *Approval, d approvalDecision) map[string]any {
	msg := d.Message
	if msg == "" && d.Behavior == "deny" {
		msg = "Denied in agent-monitor"
	}
	switch hook {
	case hookCursor:
		if d.Behavior == "allow" {
			out := map[string]any{"permission": "allow"}
			if d.UpdatedInput != nil {
				out["updated_input"] = d.UpdatedInput
			}
			return out
		}
		return map[string]any{"permission": "deny", "user_message": msg, "agent_message": msg}
	case hookClaudePretool:
		out := map[string]any{"hookEventName": "PreToolUse"}
		if d.Behavior != "allow" {
			out["permissionDecision"] = "deny"
			out["permissionDecisionReason"] = msg
			return map[string]any{"hookSpecificOutput": out}
		}
		out["permissionDecision"] = "allow"
		upd := d.UpdatedInput
		if upd == nil {
			upd = map[string]any{}
			for k, v := range a.Input {
				upd[k] = v
			}
		}
		if a.Kind == "question" {
			if _, ok := upd["questions"]; !ok {
				upd["questions"] = a.Input["questions"]
			}
			upd["answers"] = claudeAnswers(a.Questions, d.Answers)
		}
		out["updatedInput"] = upd
		if a.ToolName == "ExitPlanMode" && d.PlanMode != "" {
			out["updatedPermissions"] = []any{map[string]any{"type": "setMode", "mode": d.PlanMode, "destination": "session"}}
		}
		return map[string]any{"hookSpecificOutput": out}
	case hookCodexPretool:
		out := map[string]any{"hookEventName": "PreToolUse", "permissionDecision": d.Behavior}
		if d.Behavior == "deny" {
			out["permissionDecisionReason"] = msg
		} else if d.UpdatedInput != nil {
			out["updatedInput"] = d.UpdatedInput
		}
		return map[string]any{"hookSpecificOutput": out}
	case hookCodex:
		dec := map[string]any{"behavior": d.Behavior}
		if d.Behavior == "allow" {
			if d.UpdatedInput != nil {
				dec["updatedInput"] = d.UpdatedInput
			}
		} else {
			dec["message"] = msg
			if d.Interrupt {
				dec["interrupt"] = true
			}
		}
		return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": dec}}
	default:
		dec := map[string]any{"behavior": d.Behavior}
		if d.Behavior == "allow" {
			if d.UpdatedInput != nil {
				dec["updatedInput"] = d.UpdatedInput
			}
			var perms []any
			if d.Always && d.AlwaysScope == "claude" && len(a.Suggestions) > 0 {
				perms = append(perms, a.Suggestions...)
			}
			if a.ToolName == "ExitPlanMode" && d.PlanMode != "" {
				perms = append(perms, map[string]any{"type": "setMode", "mode": d.PlanMode, "destination": "session"})
			}
			if len(perms) > 0 {
				dec["updatedPermissions"] = perms
			}
		} else {
			dec["message"] = msg
			dec["interrupt"] = d.Interrupt
		}
		return map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": dec}}
	}
}

// finish moves a pending approval to a final state; false when it already left pending.
func (s *ApprovalStore) finish(id, state, by, msg string, d *approvalDecision) (*Approval, bool) {
	return s.finishChoice(id, state, by, msg, "", d)
}

func (s *ApprovalStore) finishChoice(id, state, by, msg, choice string, d *approvalDecision) (*Approval, bool) {
	s.mu.Lock()
	p, ok := s.pending[id]
	if !ok {
		s.mu.Unlock()
		return nil, false
	}
	delete(s.pending, id)
	p.a.State, p.a.DecidedAt, p.a.DecidedBy, p.a.Message = state, time.Now().UnixMilli(), by, msg
	if choice != "" {
		p.a.Choice = choice
	}
	if d != nil && d.device != nil {
		p.a.DeviceID, p.a.DeviceName, p.a.Proof = d.device.ID, d.device.Name, d.proof
	}
	snap := copyApproval(p.a)
	s.pushRecentLocked(snap)
	s.mu.Unlock()
	thCacheVer.Add(1)
	if d != nil {
		select {
		case p.reply <- *d:
		default:
		}
	}
	s.writeAudit(snap)
	publishV3("approval", "approval", snap)
	if notifier != nil {
		notifier.Resolve(snap.ID)
	}
	publishV3("approval-done", "approval", snap)
	return snap, true
}

func (s *ApprovalStore) pushRecentLocked(a *Approval) {
	s.recent = append(s.recent, a)
	if len(s.recent) > 100 {
		s.recent = s.recent[len(s.recent)-100:]
	}
}

// recordFinal stores an approval that never waited (rule or focus).
func (s *ApprovalStore) recordFinal(a *Approval) {
	a.DecidedAt = time.Now().UnixMilli()
	snap := copyApproval(a)
	s.mu.Lock()
	s.pushRecentLocked(snap)
	s.mu.Unlock()
	s.writeAudit(snap)
	publishV3("approval", "approval", snap)
	publishV3("approval-done", "approval", snap)
}

// drivenSessionFn reports whether a native session id belongs to a live orchestrator-driven turn.
var drivenSessionFn func(sessionID string) bool

// ruleDecision applies an allow or deny rule and records the result; nil means the approval must wait.
func (s *ApprovalStore) ruleDecision(a *Approval) *approvalDecision {
	rule := s.matchRule(a)
	if rule == nil || (a.noAutoAllow && rule.Action == "allow") {
		return nil
	}
	a.RuleID = rule.ID
	if rule.Action == "hold" {
		return nil
	}
	a.DecidedBy = "rule:" + rule.ID
	d := approvalDecision{Behavior: rule.Action}
	if rule.Action == "allow" {
		a.State = "auto-allowed"
	} else {
		a.State = "auto-denied"
		d.Message = "Blocked by agent-monitor rule"
		if rule.Note != "" {
			d.Message += ": " + rule.Note
		}
		a.Message = d.Message
	}
	s.recordFinal(a)
	return &d
}

// denyDecision applies deny rules only, for calls a mode allows without asking; nil means not denied.
func (s *ApprovalStore) denyDecision(a *Approval) *approvalDecision {
	rule := s.matchRuleOf(a, "deny")
	if rule == nil {
		return nil
	}
	a.RuleID, a.DecidedBy, a.State = rule.ID, "rule:"+rule.ID, "auto-denied"
	a.Message = "Blocked by agent-monitor rule"
	if rule.Note != "" {
		a.Message += ": " + rule.Note
	}
	s.recordFinal(a)
	return &approvalDecision{Behavior: "deny", Message: a.Message}
}

func (s *ApprovalStore) handleHook(hook string, w http.ResponseWriter, r *http.Request) {
	var p hookPayload
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if hook == hookCursor {
		// Wrap preToolUse/beforeReadFile before full decode so decode errors cannot emit "ask".
		var ev struct {
			HookEventName string `json:"hook_event_name"`
		}
		if json.Unmarshal(body, &ev) == nil && (ev.HookEventName == "preToolUse" || ev.HookEventName == "beforeReadFile") {
			w = cursorOutWriter{w}
		}
	}
	if err := json.Unmarshal(body, &p); err != nil {
		passHook(w, hook)
		return
	}
	if hook == hookCodex {
		_ = json.Unmarshal(body, &p.raw)
		if p.HookEventName == "PreToolUse" {
			hook = hookCodexPretool
		}
	}
	if hook == hookCursor {
		_ = json.Unmarshal(body, &p.raw)
		p = cursorPayload(p)
		if p.SessionID != "" {
			noteCursorHookPid(p.SessionID, r.URL.Query().Get("ppid"))
		}
		if p.SessionID != "" && cursorClearStopped(p.SessionID) {
			publishCursorChat(p.SessionID)
			publishV3("needs-you", "", nil)
		}
		if p.HookEventName == "preToolUse" || p.HookEventName == "beforeReadFile" {
			if _, wrapped := w.(cursorOutWriter); !wrapped {
				w = cursorOutWriter{w}
			}
		}
		// preToolUse and the older before* hooks can report one call: one card answers both.
		if key := cursorDupKey(p); key != "" {
			e, first := cursorDupJoin(key, p.HookEventName)
			if first {
				dw := &dupWriter{ResponseWriter: w}
				w = dw
				defer cursorDupFinish(key, e, dw)
			} else {
				select {
				case <-e.done:
					if len(e.body) > 0 {
						_, _ = w.Write(append(append([]byte{}, e.body...), '\n'))
						return
					}
				case <-r.Context().Done():
					return
				}
			}
		}
	}
	// A driven thread answers through its own channel; the user's hook passes with no opinion.
	if drivenSessionFn != nil && p.SessionID != "" && drivenSessionFn(p.SessionID) {
		passHook(w, hook)
		return
	}
	a := buildApproval(hook, p)
	cursorDesktop := hook == hookCursor && !cursorFromCLI(p.CursorVersion)
	cursorDeskFullAuto := cursorDesktop && cursorDesktopFullAuto()
	if hook == hookCursor && (!cursorDesktop || cursorDeskFullAuto) && a.ToolName == "Read" && !cursorInWorkspace(str(a.Input["file_path"]), p.WorkspaceRoots, p.Cwd) {
		a.noAutoAllow = true // the allow rule for Read covers the workspace only
	}

	if d := s.denyDecision(a); d != nil {
		writeJSON(w, hookResponse(hook, a, *d))
		return
	}

	s.mu.Lock()
	holdAll := s.settings.ApprovalsMode == approvalsModeHold && s.settings.ModeSet
	s.mu.Unlock()
	// Codex PreToolUse passes normal tools through unless a deny rule, question/plan, or hold-all applies.
	if hook == hookCodexPretool && a.Kind == "permission" && !holdAll {
		passHook(w, hook)
		return
	}
	// Cursor runs this hook for every command: what its own lists already decide passes through unchanged.
	// In Desktop fullAutoRun (Hook-Gate mode), agent-monitor holds the decision instead of auto-allowing.
	if hook == hookCursor && !holdAll {
		pol := ""
		if cursorFromCLI(p.CursorVersion) {
			pol = cursorPolicy(a.ToolName, a.Input)
		} else if cursorDeskFullAuto {
			if p.HookEventName == "beforeShellExecution" && s.settingsSkipWhenFocused() && cursorDesktopChatInFront(p.SessionID) {
				passHook(w, hook)
				return
			}
		} else {
			// With a live native-prompt bridge and !fullAutoRun, let Cursor enforce its own prompts directly.
			now := time.Now()
			if deskAXReady(now) || cursorExtWindows(now) > 0 {
				pol = "allow"
			} else if pol = cursorDesktopPolicyForPayload(a.ToolName, a.Input, p); pol == "" && s.settingsSkipWhenFocused() && cursorDesktopChatInFront(p.SessionID) {
				if cursorDesktopAutoRun() {
					pol = "allow"
				} else {
					passHook(w, hook)
					return
				}
			}
		}
		if pol != "" {
			out := map[string]any{"permission": pol}
			if pol == "deny" {
				out["user_message"], out["agent_message"] = "Blocked by your Cursor deny list", "Blocked by your Cursor deny list"
			}
			writeJSON(w, out)
			return
		}
	}

	if d := s.ruleDecision(a); d != nil {
		if !cursorDesktop || cursorDesktopPolicyForPayload(a.ToolName, a.Input, p) == "" {
			cursorAfterDecision(hook, a, *d)
		}
		writeJSON(w, hookResponse(hook, a, *d))
		return
	}
	if d := s.grantDecision(a); d != nil {
		if !cursorDesktop || cursorDesktopPolicyForPayload(a.ToolName, a.Input, p) == "" {
			cursorAfterDecision(hook, a, *d)
		}
		writeJSON(w, hookResponse(hook, a, *d))
		return
	}

	s.mu.Lock()
	settings := s.settings
	s.mu.Unlock()
	claudeDesk := isClaudeDesktopSession(a.SessionID)
	// The CLI shows its own prompt in "both" mode; Cursor CLI also has a reachable terminal.
	canShowInTerm := !claudeDesk && (hook != hookCursor || cursorFromCLI(p.CursorVersion))
	if canShowInTerm && settings.ApprovalsMode != approvalsModeHold && s.reachable != nil && s.reachable(a.SessionID) {
		if s.showInTerminal(hook, a, p) {
			notifyWatchedApproval(a)
		}
		passHook(w, hook)
		return
	}
	if a.RuleID == "" && settings.SkipWhenFocused && ((claudeDesk && claudeDesktopInFront(a.SessionID)) || (s.focused != nil && s.focused(a.SessionID))) {
		a.State, a.DecidedBy = "passed", "terminal"
		s.recordFinal(a)
		passHook(w, hook)
		return
	}

	hold := settings.HoldSeconds
	if a.Kind != "permission" {
		hold = settings.QuestionHoldSeconds
	}
	if hook == hookCursor {
		hold = min(hold, 155) // answer before cursor-hook.sh's 170 s curl timeout
	}
	a.HoldUntil = a.CreatedAt + int64(hold)*1000
	// Shell calls in Hook-Gate mode and Claude Desktop prompts can release back to the native UI on demand.
	a.Passable = claudeDesk ||
		((hook != hookCursor || cursorFromCLI(p.CursorVersion)) && s.reachable != nil && s.reachable(a.SessionID)) ||
		(cursorDeskFullAuto && p.HookEventName == "beforeShellExecution")
	if hook == hookCursor {
		a.Notes = cursorNotes(p, a, cursorFromCLI(p.CursorVersion))
	}
	pa := &pendingApproval{a: a, hook: hook, reply: make(chan approvalDecision, 1)}
	s.mu.Lock()
	s.addPendingLocked(pa)
	snap := copyApproval(a)
	s.mu.Unlock()
	publishV3("approval", "approval", snap)
	notifyWatchedApproval(snap)

	timer := time.NewTimer(time.Duration(hold) * time.Second)
	defer timer.Stop()
	// Focusing the agent's terminal or desktop app hands the request back so the user answers natively.
	look := time.NewTicker(2 * time.Second)
	defer look.Stop()
	for {
		select {
		case d := <-pa.reply:
			s.answerHook(w, hook, a, d)
			return
		case <-look.C:
			if !settings.SkipWhenFocused {
				continue
			}
			nowFocused := false
			if hook == hookCursor && !cursorFromCLI(p.CursorVersion) {
				nowFocused = !cursorDeskFullAuto && p.HookEventName != "preToolUse" && cursorDesktopChatInFront(p.SessionID)
			} else if claudeDesk {
				nowFocused = claudeDesktopInFront(a.SessionID)
			} else if s.focused != nil {
				nowFocused = s.focused(a.SessionID)
			}
			if !nowFocused {
				continue
			}
			if _, ok := s.finish(a.ID, "passed", "terminal", "", nil); ok {
				if cursorDesktop && !cursorDeskFullAuto && !holdAll && cursorDesktopAutoRun() {
					writeJSON(w, map[string]any{"permission": "allow"})
					return
				}
				passHook(w, hook)
				return
			}
		case <-timer.C:
			if _, ok := s.finish(a.ID, "expired", "", "", nil); ok {
				if hook == hookCursor && cursorDeskFullAuto {
					writeJSON(w, hookResponse(hook, a, approvalDecision{Behavior: "deny", Message: "Timed out waiting for approval in agent-monitor"}))
					return
				}
				if cursorDesktop && !cursorDeskFullAuto && !holdAll && cursorDesktopAutoRun() {
					writeJSON(w, map[string]any{"permission": "allow"})
					return
				}
				passHook(w, hook)
				return
			}
		case <-r.Context().Done():
			if _, ok := s.finish(a.ID, "passed", "terminal", "", nil); ok {
				return
			}
		}
		break
	}
	// A decision landed at the same moment; a finish with no decision sends nothing, so wait only briefly.
	select {
	case d := <-pa.reply:
		s.answerHook(w, hook, a, d)
	case <-time.After(2 * time.Second):
		if hook == hookCursor && cursorDeskFullAuto {
			writeJSON(w, hookResponse(hook, a, approvalDecision{Behavior: "deny", Message: "Timed out waiting for approval in agent-monitor"}))
			return
		}
		if cursorDesktop && !cursorDeskFullAuto && !holdAll && cursorDesktopAutoRun() {
			writeJSON(w, map[string]any{"permission": "allow"})
			return
		}
		passHook(w, hook)
	}
}

func (s *ApprovalStore) answerHook(w http.ResponseWriter, hook string, a *Approval, d approvalDecision) {
	if d.Behavior == "pass" {
		passHook(w, hook)
		return
	}
	cursorAfterDecision(hook, a, d)
	writeJSON(w, hookResponse(hook, a, d))
}

func (s *ApprovalStore) settingsSkipWhenFocused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.SkipWhenFocused
}

// passToTerminal releases a held hook with no opinion, so the agent shows its own prompt in the terminal.
func (s *ApprovalStore) passToTerminal(id string, d approvalDecision) (*Approval, int, error) {
	s.mu.Lock()
	p, ok := s.pending[id]
	held := ok && p.term == nil && p.a.Passable
	s.mu.Unlock()
	if !ok {
		return nil, http.StatusConflict, fmt.Errorf("approval is not pending")
	}
	if !held {
		return nil, http.StatusConflict, fmt.Errorf("this request has no terminal to answer in")
	}
	pass := approvalDecision{Behavior: "pass", device: d.device, proof: d.proof}
	done, ok := s.finish(id, "passed", "terminal", "", &pass)
	if !ok {
		return nil, http.StatusConflict, fmt.Errorf("approval is not pending")
	}
	return done, http.StatusOK, nil
}

// passHook answers with no opinion: an empty 204, or "ask" for Cursor, which blocks on an empty reply.
func passHook(w http.ResponseWriter, hook string) {
	if hook == hookCursor {
		writeJSON(w, map[string]any{"permission": "ask"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *ApprovalStore) decide(id string, d approvalDecision) (*Approval, int, error) {
	if d.OptionID != "" {
		s.mu.Lock()
		p, ok := s.pending[id]
		if !ok {
			s.mu.Unlock()
			return nil, http.StatusConflict, fmt.Errorf("approval is not pending") // the same answer as without an option
		}
		if len(p.a.Options) > 0 || p.term == nil {
			if err := applyOption(p.a, &d); err != nil {
				s.mu.Unlock()
				return nil, http.StatusBadRequest, err
			}
		} else if d.Behavior == "" {
			d.Behavior = "allow"
		}
		s.mu.Unlock()
	}
	if d.Behavior == "terminal" {
		return s.passToTerminal(id, d)
	}
	if d.Behavior != "allow" && d.Behavior != "deny" {
		return nil, http.StatusBadRequest, fmt.Errorf("behavior must be allow, deny or terminal")
	}
	s.mu.Lock()
	p, ok := s.pending[id]
	var a *Approval
	terminal := false
	if ok {
		a = copyApproval(p.a)
		terminal = p.term != nil
	}
	s.mu.Unlock()
	if !ok {
		return nil, http.StatusConflict, fmt.Errorf("approval is not pending")
	}
	if d.ApplySuggestions && d.Behavior == "allow" {
		d.Always, d.AlwaysScope = true, "claude"
	}
	if d.limited && d.Always {
		return nil, http.StatusForbidden, fmt.Errorf("always adds a lasting rule and needs admin access; allow once instead")
	}
	d.readOnly = s.approvalReadOnly(a)
	if d.PlanMode != "" {
		if d.limited && noApprovalsRequested("", d.PlanMode, "") {
			return nil, http.StatusForbidden, fmt.Errorf("planMode %q disables approvals and needs admin access", d.PlanMode)
		}
		if d.readOnly && planModeRequestsWrite(d.PlanMode) {
			return nil, http.StatusForbidden, fmt.Errorf("planMode %q is not allowed on a read-only thread", d.PlanMode)
		}
	}
	if terminal && len(a.Options) == 0 && d.OptionID != "" {
		if _, err := strconv.Atoi(d.OptionID); err != nil {
			if d.limited && noApprovalsRequested("", d.OptionID, "") {
				return nil, http.StatusForbidden, fmt.Errorf("option %q disables approvals and needs admin access", d.OptionID)
			}
			if d.readOnly && planModeRequestsWrite(d.OptionID) {
				return nil, http.StatusForbidden, fmt.Errorf("option %q is not allowed on a read-only thread", d.OptionID)
			}
		}
	}
	if d.limited && d.UpdatedInput != nil && a.Kind == "permission" {
		return nil, http.StatusForbidden, fmt.Errorf("an edited command needs admin access")
	}
	if d.UpdatedInput != nil && a.Agent != "claude" && a.Agent != "cursor" {
		if a.Kind != "plan" {
			return nil, http.StatusBadRequest, fmt.Errorf("updatedInput is supported only for Claude and Cursor approvals")
		}
		if sameInput(d.UpdatedInput, a.Input) {
			d.UpdatedInput = nil
		}
	}
	if d.Always && d.UpdatedInput != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("always cannot be combined with an edited input")
	}
	switch d.AlwaysScope {
	case "", "agent-monitor":
		if d.Always && !a.AlwaysOK {
			return nil, http.StatusBadRequest, fmt.Errorf("always is not offered for high-risk or compound commands")
		}
	case "claude":
		if !d.Always || a.Agent != "claude" || len(a.Suggestions) == 0 {
			return nil, http.StatusBadRequest, fmt.Errorf("alwaysScope claude needs always and a Claude approval with permission suggestions")
		}
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("alwaysScope must be agent-monitor or claude")
	}
	if d.ForMinutes != 0 && (d.ForMinutes < 0 || d.ForMinutes > grantMaxMin || d.Behavior != "allow" || a.Kind != "permission" || a.SessionID == "") {
		return nil, http.StatusBadRequest, fmt.Errorf("forMinutes is 1..30 and needs an allowed permission request with a session")
	}
	if d.ForMinutes > 0 && d.limited {
		return nil, http.StatusForbidden, fmt.Errorf("a session window needs admin access; allow once instead")
	}
	if d.Behavior == "allow" && a.Kind == "question" && len(d.Answers) == 0 {
		return nil, http.StatusBadRequest, fmt.Errorf("answers required for a question")
	}
	by := d.Surface
	if by == "" {
		by = "web"
	}
	if terminal {
		return s.decideInTerminal(id, d, by)
	}
	state := "allowed"
	if d.Behavior == "deny" {
		state = "denied"
	}
	done, ok := s.finish(id, state, by, d.Message, &d)
	if !ok {
		return nil, http.StatusConflict, fmt.Errorf("approval is not pending")
	}
	// Codex native options (session / exec-policy / network) stay inside Codex and do not create a global rule.
	if d.Always && d.Behavior == "allow" && a.Kind == "permission" && d.AlwaysScope != "claude" && !(a.Agent == "codex" && d.OptionID != "") {
		s.addAlwaysRule(a)
	}
	if d.ForMinutes > 0 {
		setSessionGrant(a.Agent, a.SessionID, d.ForMinutes, time.Now())
		s.allowCoveredPending(a.Agent, a.SessionID, by)
	}
	return done, http.StatusOK, nil
}

func (s *ApprovalStore) addAlwaysRule(a *Approval) {
	r := Rule{Action: "allow", Agent: a.Agent, Tool: a.ToolName, Pattern: alwaysPattern(a), CwdPrefix: a.Cwd}
	if r.Pattern == "" || r.CwdPrefix == "" {
		return // no pattern or no folder: the rule would cover more than the user saw
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.rules {
		if x.Action == r.Action && x.Agent == r.Agent && x.Tool == r.Tool && x.Pattern == r.Pattern && x.CwdPrefix == r.CwdPrefix {
			return
		}
	}
	r.ID = "r_" + newApprovalID()[3:]
	r.CreatedAt = time.Now().UnixMilli()
	r.Note = "always, from " + a.ID
	s.rules = append(s.rules, r)
	s.saveRulesLocked()
}

func (s *ApprovalStore) upsertRule(r Rule) (Rule, error) {
	switch r.Action {
	case "allow", "deny", "hold":
	default:
		return r, fmt.Errorf("action must be allow, deny or hold")
	}
	if r.Agent == "cursor-agent" {
		r.Agent = "cursor" // Cursor approvals carry "cursor" for the editor and the CLI
	}
	if r.Agent != "" && !isRegistryID(r.Agent) && r.Agent != "cursor" {
		return r, fmt.Errorf("unknown agent %q", r.Agent)
	}
	if r.Action == "allow" && r.Tool == "" && r.Pattern == "" {
		return r, fmt.Errorf("an allow rule needs a tool or a pattern")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID != "" {
		for i := range s.rules {
			if s.rules[i].ID == r.ID {
				if r.CreatedAt == 0 {
					r.CreatedAt = s.rules[i].CreatedAt
				}
				if r.Hits == 0 {
					r.Hits = s.rules[i].Hits
				}
				s.rules[i] = r
				s.saveRulesLocked()
				return r, nil
			}
		}
	} else {
		r.ID = "r_" + newApprovalID()[3:]
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().UnixMilli()
	}
	s.rules = append(s.rules, r)
	s.saveRulesLocked()
	return r, nil
}

func (s *ApprovalStore) deleteRule(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rules {
		if s.rules[i].ID == id {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			s.saveRulesLocked()
			return true
		}
	}
	return false
}

func daemonPort() int {
	if v := os.Getenv("AGENT_MONITOR_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 7777
}

func codexHookScriptPath() string {
	var cands []string
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), "bin", "codex-hook.sh"))
	}
	if wd, err := os.Getwd(); err == nil {
		cands = append(cands, filepath.Join(wd, "bin", "codex-hook.sh"))
	}
	for _, c := range cands {
		if pathExists(c) {
			return c
		}
	}
	return filepath.Join(homeDir(), "agent-monitor", "bin", "codex-hook.sh")
}

func (s *ApprovalStore) hooksSnippet() map[string]any {
	s.mu.Lock()
	st := s.settings
	s.mu.Unlock()
	base := fmt.Sprintf("http://127.0.0.1:%d", daemonPort())
	claude := map[string]any{
		"PermissionRequest": []any{map[string]any{"matcher": "", "hooks": []any{map[string]any{
			"type": "http", "url": base + "/api/approvals/hook/claude-permission", "timeout": st.HoldSeconds + 30}}}},
		"PreToolUse": []any{map[string]any{"matcher": "AskUserQuestion|ExitPlanMode", "hooks": []any{map[string]any{
			"type": "http", "url": base + "/api/approvals/hook/claude-pretool", "timeout": st.QuestionHoldSeconds + 30}}}},
	}
	codex := map[string]any{"hooks": map[string]any{
		"PermissionRequest": []any{map[string]any{"matcher": "", "hooks": []any{map[string]any{
			"type": "command", "command": "AGENT_MONITOR_URL=" + base + " " + codexHookScriptPath(), "timeout": st.HoldSeconds + 30}}}},
	}}
	return map[string]any{"claude": claude, "codex": codex}
}

func (s *ApprovalStore) addPendingLocked(pa *pendingApproval) {
	s.nextSeq++
	pa.seq = s.nextSeq
	s.pending[pa.a.ID] = pa
	thCacheVer.Add(1)
}

func (s *ApprovalStore) list() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	type entry struct {
		a   *Approval
		seq uint64
	}
	entries := make([]entry, 0, len(s.pending))
	for _, p := range s.pending {
		entries = append(entries, entry{a: copyApproval(p.a), seq: p.seq})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].a.CreatedAt != entries[j].a.CreatedAt {
			return entries[i].a.CreatedAt < entries[j].a.CreatedAt
		}
		if entries[i].seq != entries[j].seq {
			return entries[i].seq < entries[j].seq
		}
		return entries[i].a.ID < entries[j].a.ID
	})
	pending := make([]*Approval, len(entries))
	for i, e := range entries {
		pending[i] = e.a
	}
	recent := make([]*Approval, 0, len(s.recent))
	for i := len(s.recent) - 1; i >= 0; i-- {
		recent = append(recent, s.recent[i])
	}
	return map[string]any{"pending": pending, "recent": recent, "windows": activeGrants(time.Now().UnixMilli())}
}

func (s *ApprovalStore) listForHTTP() map[string]any {
	res := s.list()
	pending, _ := res["pending"].([]*Approval)
	if extra := cursorDaemonPendingApprovals(); len(extra) > 0 {
		merged := make([]*Approval, 0, len(pending)+len(extra))
		merged = append(merged, pending...)
		merged = append(merged, extra...)
		sort.SliceStable(merged, func(i, j int) bool {
			return merged[i].CreatedAt < merged[j].CreatedAt
		})
		res["pending"] = merged
	}
	return res
}

func (s *ApprovalStore) routes(mux *http.ServeMux) {
	mux.HandleFunc("/api/approvals", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, s.listForHTTP())
	})
	mux.HandleFunc("/api/approvals/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/approvals/"), "/"), "/")
		bad := func(code int, msg string) { writeJSONStatus(w, code, map[string]any{"error": msg}) }
		switch {
		case len(parts) == 2 && parts[0] == "hook" && r.Method == http.MethodPost:
			switch parts[1] {
			case hookClaudePermission, hookClaudePretool, hookCodex, hookCursor:
				s.handleHook(parts[1], w, r)
			case "cursor-event":
				s.handleCursorEvent(w, r)
			default:
				bad(http.StatusNotFound, "unknown hook")
			}
		case len(parts) == 1 && parts[0] == "rules":
			switch r.Method {
			case http.MethodGet:
				s.mu.Lock()
				rules := append([]Rule{}, s.rules...)
				s.mu.Unlock()
				writeJSON(w, map[string]any{"rules": rules})
			case http.MethodPost:
				var rule Rule
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&rule); err != nil {
					bad(http.StatusBadRequest, "bad json")
					return
				}
				out, err := s.upsertRule(rule)
				if err != nil {
					bad(http.StatusBadRequest, err.Error())
					return
				}
				writeJSON(w, out)
			default:
				bad(http.StatusMethodNotAllowed, "method not allowed")
			}
		case len(parts) == 2 && parts[0] == "rules" && parts[1] == "suggest" && r.Method == http.MethodGet:
			writeJSON(w, map[string]any{"suggestions": s.ruleSuggestions(time.Now())})
		case len(parts) == 4 && parts[0] == "rules" && parts[1] == "suggest" && parts[3] == "dismiss" && r.Method == http.MethodPost:
			if err := s.dismissSuggestion(parts[2]); err != nil {
				code := http.StatusInternalServerError
				if errors.Is(err, errBadSuggestKey) {
					code = http.StatusBadRequest
				}
				bad(code, err.Error())
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case len(parts) == 2 && parts[0] == "rules" && r.Method == http.MethodDelete:
			if !s.deleteRule(parts[1]) {
				bad(http.StatusNotFound, "rule not found")
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case len(parts) == 1 && parts[0] == "audit" && r.Method == http.MethodGet:
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 || limit > 1000 {
				limit = 100
			}
			list, err := s.audit(since, limit)
			if err != nil {
				bad(http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, map[string]any{"approvals": list})
		case len(parts) == 1 && parts[0] == "settings":
			switch r.Method {
			case http.MethodGet:
				s.mu.Lock()
				st := s.settings
				s.mu.Unlock()
				writeJSON(w, st)
			case http.MethodPost:
				var in struct {
					HoldSeconds              *int    `json:"holdSeconds"`
					QuestionHoldSeconds      *int    `json:"questionHoldSeconds"`
					SkipWhenFocused          *bool   `json:"skipWhenFocused"`
					DrivenApprovalTimeoutSec *int    `json:"drivenApprovalTimeoutSec"`
					ApprovalsMode            *string `json:"approvalsMode"`
					BioMinRisk               *string `json:"bioMinRisk"`
					BioTrustMin              *int    `json:"bioTrustMin"`
					CursorHoldMin            *int    `json:"cursorHoldMin"`
				}
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
					bad(http.StatusBadRequest, "bad json")
					return
				}
				for _, v := range []*int{in.HoldSeconds, in.QuestionHoldSeconds} {
					if v != nil && (*v < 1 || *v > 3600) {
						bad(http.StatusBadRequest, "hold seconds must be 1..3600")
						return
					}
				}
				if v := in.ApprovalsMode; v != nil && *v != approvalsModeBoth && *v != approvalsModeHold {
					bad(http.StatusBadRequest, "approvalsMode must be both or hold")
					return
				}
				if v := in.BioMinRisk; v != nil && *v != "low" && *v != "medium" && *v != "high" {
					bad(http.StatusBadRequest, "bioMinRisk must be low, medium or high")
					return
				}
				if v := in.CursorHoldMin; v != nil && (*v < 0 || *v > 55) {
					bad(http.StatusBadRequest, "cursorHoldMin must be 0..55")
					return
				}
				if v := in.BioTrustMin; v != nil && (*v < 0 || *v > 120) {
					bad(http.StatusBadRequest, "bioTrustMin must be 0..120")
					return
				}
				if v := in.DrivenApprovalTimeoutSec; v != nil && (*v < 0 || *v > 86400) {
					bad(http.StatusBadRequest, "drivenApprovalTimeoutSec must be 0..86400")
					return
				}
				s.mu.Lock()
				if in.CursorHoldMin != nil {
					s.settings.CursorHoldMin = in.CursorHoldMin
				}
				if in.DrivenApprovalTimeoutSec != nil {
					s.settings.DrivenApprovalTimeoutSec = *in.DrivenApprovalTimeoutSec
				}
				if in.HoldSeconds != nil {
					s.settings.HoldSeconds = *in.HoldSeconds
				}
				if in.QuestionHoldSeconds != nil {
					s.settings.QuestionHoldSeconds = *in.QuestionHoldSeconds
				}
				if in.SkipWhenFocused != nil {
					s.settings.SkipWhenFocused = *in.SkipWhenFocused
				}
				if in.ApprovalsMode != nil {
					s.settings.ModeSet = true
					s.settings.ApprovalsMode = *in.ApprovalsMode
				}
				if in.BioMinRisk != nil {
					s.settings.BioMinRisk = *in.BioMinRisk
				}
				if in.BioTrustMin != nil {
					s.settings.BioTrustMin = in.BioTrustMin
				}
				st := s.settings
				err := writeFileAtomic(filepath.Join(s.dir, "approval-settings.json"), st)
				s.mu.Unlock()
				if err != nil {
					bad(http.StatusInternalServerError, err.Error())
					return
				}
				writeJSON(w, st)
			default:
				bad(http.StatusMethodNotAllowed, "method not allowed")
			}
		case len(parts) == 1 && parts[0] == "hooks-snippet" && r.Method == http.MethodGet:
			writeJSON(w, s.hooksSnippet())
		case len(parts) == 2 && parts[1] == "proof" && r.Method == http.MethodGet:
			a := s.auditOne(parts[0])
			if a == nil {
				bad(http.StatusNotFound, "no decided approval with this id")
				return
			}
			writeJSON(w, proofCheck(a))
		case len(parts) == 2 && parts[1] == "decide" && r.Method == http.MethodPost:
			var d approvalDecision
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&d); err != nil {
				bad(http.StatusBadRequest, "bad json")
				return
			}
			d.limited = callerLevel(r) < LevelAdmin
			d.device, d.proof = callerDevice(r), requestProof(r)
			if handled, out, code, err := resolveWave5Approval(r.Context(), parts[0], d); handled {
				if err != nil {
					if len(out) > 0 {
						writeJSONStatus(w, code, out)
						return
					}
					bad(code, err.Error())
					return
				}
				writeJSON(w, out)
				return
			}
			a, code, err := s.decide(parts[0], d)
			if err != nil {
				bad(code, err.Error())
				return
			}
			writeJSON(w, a)
		default:
			bad(http.StatusNotFound, "not found")
		}
	})
}

// approvalReadOnly reports whether an approval belongs to a read-only driven thread.
func (s *ApprovalStore) approvalReadOnly(a *Approval) bool {
	if a == nil {
		return false
	}
	s.mu.Lock()
	fn := s.drivenReadOnly
	s.mu.Unlock()
	if fn != nil {
		return fn(a)
	}
	if orchMgr != nil {
		return orchMgr.approvalThreadReadOnly(a)
	}
	return false
}

// noApprovalsRequested reports whether a policy, permission mode, or sandbox disables approvals.
func noApprovalsRequested(policy, mode, sandbox string) bool {
	if strings.EqualFold(strings.TrimSpace(policy), "never") {
		return true
	}
	sb := strings.ToLower(strings.TrimSpace(sandbox))
	if sb == "danger-full-access" || sb == "dangerfullaccess" {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(mode))
	if isNoApprovalsMode(m) {
		return true
	}
	switch m {
	case "automode", "auto_mode", "bypass", "bypass_permissions", "bypass-permissions", "dont_ask", "dont-ask", "full_auto", "dangerfullaccess":
		return true
	}
	return false
}

// planModeRequestsWrite reports whether a planMode value requests a writable (non-plan/non-read-only) mode.
func planModeRequestsWrite(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "plan", "read-only", "readonly", "read_only":
		return false
	default:
		return true
	}
}

// applyOption derives behavior and always from a chosen ACP permission option.
func applyOption(a *Approval, d *approvalDecision) error {
	for _, o := range a.Options {
		if o.OptionID != d.OptionID {
			continue
		}
		switch o.Kind {
		case "allow_once", "allow_always":
			d.Behavior = "allow"
			d.Always = o.Kind == "allow_always" && a.AlwaysOK && a.Agent != "codex"
		default:
			d.Behavior = "deny"
			d.Always = false
		}
		return nil
	}
	return fmt.Errorf("unknown optionId")
}

// normalizeQuestions normalizes Claude, Cursor and Codex question payloads into one map shape.
func normalizeQuestions(raw any) []map[string]any {
	qs, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(qs))
	for _, item := range qs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		cp := make(map[string]any, len(m)+4)
		for k, v := range m {
			cp[k] = v
		}
		if q := firstOf(str(m["question"]), str(m["prompt"]), str(m["text"])); q != "" {
			cp["question"] = q
		}
		if id := str(m["id"]); id != "" {
			cp["id"] = id
		}
		if v, ok := firstBool(m, "multiSelect", "multi_select", "allow_multiple"); ok {
			cp["multiSelect"] = v
		}
		if v, ok := firstBool(m, "isOther", "is_other"); ok {
			cp["isOther"] = v
		}
		if v, ok := firstBool(m, "isSecret", "is_secret"); ok {
			cp["isSecret"] = v
		}
		if rawOpts, ok := m["options"].([]any); ok {
			opts := make([]any, 0, len(rawOpts))
			for _, ro := range rawOpts {
				om, ok := ro.(map[string]any)
				if !ok {
					if s, ok := ro.(string); ok && strings.TrimSpace(s) != "" {
						opts = append(opts, map[string]any{"label": s})
					}
					continue
				}
				oc := make(map[string]any, len(om)+2)
				for k, v := range om {
					oc[k] = v
				}
				if lbl := firstOf(str(om["label"]), str(om["title"])); lbl != "" {
					oc["label"] = lbl
				}
				if prev := firstOf(str(om["preview"]), str(om["markdown"])); prev != "" {
					oc["preview"] = prev
				}
				opts = append(opts, oc)
			}
			cp["options"] = opts
		}
		out = append(out, cp)
	}
	return out
}

func firstBool(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := m[k].(bool); ok {
			return v, true
		}
	}
	return false, false
}

// readSafePlanFile loads a plan file only when its resolved path stays under ~/.claude/plans or cwd.
func readSafePlanFile(planPath, cwd string) string {
	p := strings.TrimSpace(planPath)
	if p == "" {
		return ""
	}
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(p, "~/") && home != "" {
		p = filepath.Join(home, p[2:])
	} else if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return ""
	}
	allowed := false
	if home != "" {
		plansDir := filepath.Join(home, ".claude", "plans")
		if rp, err := filepath.EvalSymlinks(plansDir); err == nil {
			plansDir = rp
		}
		if pathWithin(resolved, plansDir) {
			allowed = true
		}
	}
	if !allowed && cwd != "" {
		rc := filepath.Clean(cwd)
		if r, err := filepath.EvalSymlinks(rc); err == nil {
			rc = r
		}
		if pathWithin(resolved, rc) {
			allowed = true
		}
	}
	if !allowed {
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

func parseAllowedPrompts(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, el := range arr {
		switch v := el.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				out = append(out, s)
			}
		case map[string]any:
			tool, prompt := strings.TrimSpace(str(v["tool"])), strings.TrimSpace(str(v["prompt"]))
			switch {
			case tool != "" && prompt != "":
				out = append(out, tool+": "+prompt)
			case prompt != "":
				out = append(out, prompt)
			case tool != "":
				out = append(out, tool)
			}
		}
	}
	return out
}

func parsePlanOptions(raws ...any) []string {
	for _, raw := range raws {
		arr, ok := raw.([]any)
		if !ok {
			continue
		}
		var out []string
		for _, el := range arr {
			switch v := el.(type) {
			case string:
				if s := strings.TrimSpace(v); s != "" {
					out = append(out, s)
				}
			case map[string]any:
				if lbl := strings.TrimSpace(firstOf(str(v["label"]), str(v["title"]), str(v["name"]))); lbl != "" {
					out = append(out, lbl)
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// codexEscalationNotes extracts sandbox, root, permission and network context for Codex approval cards.
func codexEscalationNotes(p hookPayload, input map[string]any) []string {
	var notes []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, n := range notes {
			if n == s {
				return
			}
		}
		notes = append(notes, s)
	}
	get := func(keys ...string) any {
		for _, k := range keys {
			if v, ok := input[k]; ok && v != nil {
				return v
			}
			if v, ok := p.raw[k]; ok && v != nil {
				return v
			}
		}
		return nil
	}
	add(firstOf(p.Reason, str(get("reason"))))
	if gr := get("grantRoot", "grant_root"); gr != nil {
		switch v := gr.(type) {
		case bool:
			if v {
				add("Requests write access outside workspace root")
			}
		case string:
			if strings.TrimSpace(v) != "" {
				add("Grant root: " + strings.TrimSpace(v))
			}
		}
	}
	if ap := get("additional_permissions", "additionalPermissions"); ap != nil {
		if b, err := json.Marshal(ap); err == nil && string(b) != "{}" && string(b) != "[]" && string(b) != "null" {
			add("Additional permissions: " + clipString(string(b), 180))
		}
	}
	if nc := get("network_approval_context", "networkApprovalContext"); nc != nil {
		if m, ok := nc.(map[string]any); ok {
			host := firstOf(str(m["host"]), str(m["domain"]), str(m["url"]))
			proto := str(m["protocol"])
			if host != "" {
				if proto != "" {
					add("Network access: " + proto + "://" + host)
				} else {
					add("Network access: " + host)
				}
			} else if b, err := json.Marshal(m); err == nil && string(b) != "{}" {
				add("Network access: " + clipString(string(b), 180))
			}
		} else if s := str(nc); s != "" {
			add("Network access: " + s)
		}
	}
	return notes
}
