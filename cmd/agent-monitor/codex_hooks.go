package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	codexHookDefaultPermissionTimeout = 120 * time.Second
	codexHookDefaultMaxAutoFollowups  = 5
	codexHookDefaultMaxSessions       = 512
	codexHookDefaultMaxFollowups      = 64
	codexHookDefaultMaxPendingPerSess = 32
	codexHookDefaultMaxSubagents      = 64
	codexHookMaxHTTPBodyBytes         = 8 << 20
	codexHookBundledBinPath           = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex"
)

var (
	// ErrCodexHookPermissionNotFound is returned when resolving an unknown or completed permission ID.
	ErrCodexHookPermissionNotFound = errors.New("codex hook permission request not found")

	codexHookUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

	codexHookLifecycleEventNames = []string{
		"SessionStart",
		"SessionEnd",
		"UserPromptSubmit",
		"Interrupt",
		"PreToolUse",
		"PostToolUse",
		"PreCompact",
		"PostCompact",
		"SubagentStart",
	}

	codexHookRequiredEvents = []string{
		"PermissionRequest",
		"Stop",
		"SubagentStop",
		"SessionStart",
		"SessionEnd",
		"UserPromptSubmit",
		"Interrupt",
		"PreToolUse",
		"PostToolUse",
	}

	codexHookDefaultQueueRunner = codexHookRunQueueCLI
	codexHookDefaultOpenRunner  = codexHookRunOpenURL
)

// CodexHookEventInput matches the embedded codex 0.178.0-alpha.5 hook input schemas.
type CodexHookEventInput struct {
	SessionID            string          `json:"session_id"`
	TurnID               string          `json:"turn_id,omitempty"`
	TranscriptPath       *string         `json:"transcript_path,omitempty"`
	Cwd                  string          `json:"cwd"`
	HookEventName        string          `json:"hook_event_name"`
	Model                string          `json:"model,omitempty"`
	PermissionMode       string          `json:"permission_mode,omitempty"`
	ToolName             string          `json:"tool_name,omitempty"`
	ToolInput            json.RawMessage `json:"tool_input,omitempty"`
	ToolResponse         json.RawMessage `json:"tool_response,omitempty"`
	ToolUseID            string          `json:"tool_use_id,omitempty"`
	ParentToolUseID      string          `json:"parent_tool_use_id,omitempty"`
	ReviewOnly           *bool           `json:"review_only,omitempty"`
	ToolTargetIsRemote   *bool           `json:"tool_target_is_remote,omitempty"`
	WorkspaceCwd         string          `json:"workspace_cwd,omitempty"`
	WorkspaceRoots       []string        `json:"workspace_roots,omitempty"`
	Prompt               string          `json:"prompt,omitempty"`
	Source               string          `json:"source,omitempty"`
	Reason               string          `json:"reason,omitempty"`
	Trigger              string          `json:"trigger,omitempty"`
	StopHookActive       bool            `json:"stop_hook_active,omitempty"`
	LastAssistantMessage *string         `json:"last_assistant_message,omitempty"`
	AgentID              string          `json:"agent_id,omitempty"`
	AgentType            string          `json:"agent_type,omitempty"`
	AgentTranscriptPath  *string         `json:"agent_transcript_path,omitempty"`
}

// CodexPermissionRequestDecision carries only fields accepted by codex 0.178.0 without fail-closed rejection.
type CodexPermissionRequestDecision struct {
	Behavior string `json:"behavior"`
	Message  string `json:"message,omitempty"`
}

// CodexPermissionRequestHookSpecific wraps the PermissionRequest decision wire payload.
type CodexPermissionRequestHookSpecific struct {
	HookEventName string                          `json:"hookEventName"`
	Decision      *CodexPermissionRequestDecision `json:"decision,omitempty"`
}

// CodexPermissionRequestOutput is the strict permission-request.command.output subset safe for codex 0.178.0.
type CodexPermissionRequestOutput struct {
	HookSpecificOutput *CodexPermissionRequestHookSpecific `json:"hookSpecificOutput,omitempty"`
}

// CodexStopHookOutput matches stop.command.output and subagent-stop.command.output.
type CodexStopHookOutput struct {
	Decision      string `json:"decision,omitempty"`
	Reason        string `json:"reason,omitempty"`
	SystemMessage string `json:"systemMessage,omitempty"`
}

// CodexPreToolUseHookSpecific matches PreToolUseHookSpecificOutputWire.
type CodexPreToolUseHookSpecific struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision,omitempty"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
	AdditionalContext        string `json:"additionalContext,omitempty"`
	UpdatedInput             any    `json:"updatedInput,omitempty"`
}

// CodexPreToolUseOutput matches pre-tool-use.command.output.
type CodexPreToolUseOutput struct {
	Decision           string                       `json:"decision,omitempty"`
	Reason             string                       `json:"reason,omitempty"`
	HookSpecificOutput *CodexPreToolUseHookSpecific `json:"hookSpecificOutput,omitempty"`
	SystemMessage      string                       `json:"systemMessage,omitempty"`
}

// CodexHookPendingPermission represents a live blocked PermissionRequest awaiting user decision.
type CodexHookPendingPermission struct {
	ID             string          `json:"id"`
	SessionID      string          `json:"sessionId"`
	TurnID         string          `json:"turnId,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
	Model          string          `json:"model,omitempty"`
	PermissionMode string          `json:"permissionMode,omitempty"`
	ToolName       string          `json:"toolName,omitempty"`
	ToolInput      json.RawMessage `json:"toolInput,omitempty"`
	Summary        string          `json:"summary"`
	AgentID        string          `json:"agentId,omitempty"`
	AgentType      string          `json:"agentType,omitempty"`
	CreatedAt      int64           `json:"createdAt"`
	ExpiresAt      int64           `json:"expiresAt,omitempty"`
}

// CodexQueuedFollowup is one zero-focus followup prompt delivered on Stop or SubagentStop.
type CodexQueuedFollowup struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Prompt    string `json:"prompt"`
	CreatedAt int64  `json:"createdAt"`
}

// CodexHookSessionState tracks real-time lifecycle state observed through Codex hooks.
type CodexHookSessionState struct {
	SessionID            string   `json:"sessionId"`
	State                string   `json:"state"`
	LastEvent            string   `json:"lastEvent,omitempty"`
	LastTool             string   `json:"lastTool,omitempty"`
	LastTurnID           string   `json:"lastTurnId,omitempty"`
	Cwd                  string   `json:"cwd,omitempty"`
	Model                string   `json:"model,omitempty"`
	PermissionMode       string   `json:"permissionMode,omitempty"`
	TranscriptPath       string   `json:"transcriptPath,omitempty"`
	LastPrompt           string   `json:"lastPrompt,omitempty"`
	LastAssistantMessage string   `json:"lastAssistantMessage,omitempty"`
	Source               string   `json:"source,omitempty"`
	Reason               string   `json:"reason,omitempty"`
	Compacting           bool     `json:"compacting,omitempty"`
	ActiveSubagents      []string `json:"activeSubagents,omitempty"`
	PendingApprovals     int      `json:"pendingApprovals,omitempty"`
	ConsecutiveFollowups int      `json:"consecutiveFollowups,omitempty"`
	StartedAt            int64    `json:"startedAt,omitempty"`
	UpdatedAt            int64    `json:"updatedAt"`
}

// CodexHookManagerConfig configures timeouts, bounds, and change notifications for CodexHookManager.
type CodexHookManagerConfig struct {
	PermissionTimeout    time.Duration
	MaxAutoFollowups     int
	MaxSessions          int
	MaxFollowupsPerSess  int
	MaxPendingPerSession int
	OnChange             func()
}

type codexHookPermReply struct {
	allow   bool
	message string
}

type codexHookPermWaiter struct {
	entry CodexHookPendingPermission
	ch    chan codexHookPermReply
}

// CodexHookManager coordinates Codex 0.178.0 approval gates, Stop followups, and session lifecycle state.
type CodexHookManager struct {
	mu                   sync.Mutex
	permissionTimeout    time.Duration
	maxAutoFollowups     int
	maxSessions          int
	maxFollowupsPerSess  int
	maxPendingPerSession int
	onChange             func()
	pending              map[string]*codexHookPermWaiter
	followups            map[string][]CodexQueuedFollowup
	sessions             map[string]*CodexHookSessionState
	closed               bool
	done                 chan struct{}
}

// NewCodexHookManager creates a bounded, thread-safe manager for Codex Desktop and CLI hooks.
func NewCodexHookManager(cfg CodexHookManagerConfig) *CodexHookManager {
	if cfg.PermissionTimeout <= 0 {
		cfg.PermissionTimeout = codexHookDefaultPermissionTimeout
	}
	if cfg.MaxAutoFollowups <= 0 {
		cfg.MaxAutoFollowups = codexHookDefaultMaxAutoFollowups
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = codexHookDefaultMaxSessions
	}
	if cfg.MaxFollowupsPerSess <= 0 {
		cfg.MaxFollowupsPerSess = codexHookDefaultMaxFollowups
	}
	if cfg.MaxPendingPerSession <= 0 {
		cfg.MaxPendingPerSession = codexHookDefaultMaxPendingPerSess
	}
	return &CodexHookManager{
		permissionTimeout:    cfg.PermissionTimeout,
		maxAutoFollowups:     cfg.MaxAutoFollowups,
		maxSessions:          cfg.MaxSessions,
		maxFollowupsPerSess:  cfg.MaxFollowupsPerSess,
		maxPendingPerSession: cfg.MaxPendingPerSession,
		onChange:             cfg.OnChange,
		pending:              map[string]*codexHookPermWaiter{},
		followups:            map[string][]CodexQueuedFollowup{},
		sessions:             map[string]*CodexHookSessionState{},
		done:                 make(chan struct{}),
	}
}

// SetOnChange updates the optional callback invoked after state, approval, or followup changes.
func (m *CodexHookManager) SetOnChange(fn func()) {
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

// Close releases all blocked PermissionRequest callers so Codex falls back cleanly.
func (m *CodexHookManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for id, w := range m.pending {
		delete(m.pending, id)
		m.recountPendingLocked(w.entry.SessionID)
	}
	close(m.done)
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// Shutdown is an alias for Close.
func (m *CodexHookManager) Shutdown() { m.Close() }

func (m *CodexHookManager) notifyChange() {
	m.mu.Lock()
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// ValidateCodexPermissionRequestOutput enforces the strict codex 0.178.0 PermissionRequest output contract.
func ValidateCodexPermissionRequestOutput(raw []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	for k := range top {
		switch k {
		case "continue", "suppressOutput", "stopReason":
			return fmt.Errorf("forbidden top-level field %q", k)
		case "hookSpecificOutput":
		default:
			return fmt.Errorf("unexpected top-level field %q", k)
		}
	}
	hsoRaw, ok := top["hookSpecificOutput"]
	if !ok || strings.TrimSpace(string(hsoRaw)) == "null" {
		return nil
	}
	var hso map[string]json.RawMessage
	if err := json.Unmarshal(hsoRaw, &hso); err != nil {
		return fmt.Errorf("invalid hookSpecificOutput: %w", err)
	}
	for k := range hso {
		if k != "hookEventName" && k != "decision" {
			return fmt.Errorf("unexpected hookSpecificOutput field %q", k)
		}
	}
	var ev string
	if err := json.Unmarshal(hso["hookEventName"], &ev); err != nil || ev != "PermissionRequest" {
		return fmt.Errorf("hookEventName must be PermissionRequest")
	}
	decRaw, hasDec := hso["decision"]
	if !hasDec || strings.TrimSpace(string(decRaw)) == "null" {
		return nil
	}
	var dec map[string]json.RawMessage
	if err := json.Unmarshal(decRaw, &dec); err != nil {
		return fmt.Errorf("invalid decision: %w", err)
	}
	for k := range dec {
		switch k {
		case "interrupt", "updatedInput", "updatedPermissions":
			return fmt.Errorf("forbidden decision field %q", k)
		case "behavior", "message":
		default:
			return fmt.Errorf("unexpected decision field %q", k)
		}
	}
	var behavior string
	if err := json.Unmarshal(dec["behavior"], &behavior); err != nil || (behavior != "allow" && behavior != "deny") {
		return fmt.Errorf("decision.behavior must be allow or deny")
	}
	return nil
}

// HandlePermissionRequest registers a pending approval and blocks until decided, expired, or canceled.
func (m *CodexHookManager) HandlePermissionRequest(ctx context.Context, req CodexHookEventInput) CodexPermissionRequestOutput {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	sid := strings.TrimSpace(req.SessionID)
	toolInputCopy := codexHookCloneRaw(req.ToolInput)

	entry := CodexHookPendingPermission{
		ID:             codexHookNewID("cxh_"),
		SessionID:      sid,
		TurnID:         strings.TrimSpace(req.TurnID),
		Cwd:            strings.TrimSpace(req.Cwd),
		Model:          strings.TrimSpace(req.Model),
		PermissionMode: strings.TrimSpace(req.PermissionMode),
		ToolName:       strings.TrimSpace(req.ToolName),
		ToolInput:      toolInputCopy,
		Summary:        codexHookSummarizeTool(req.ToolName, toolInputCopy),
		AgentID:        strings.TrimSpace(req.AgentID),
		AgentType:      strings.TrimSpace(req.AgentType),
		CreatedAt:      nowMs,
		ExpiresAt:      now.Add(m.permissionTimeout).UnixMilli(),
	}

	waiter := &codexHookPermWaiter{
		entry: entry,
		ch:    make(chan codexHookPermReply, 1),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return CodexPermissionRequestOutput{}
	}
	if m.pendingCountForSessionLocked(sid) >= m.maxPendingPerSession {
		m.mu.Unlock()
		return CodexPermissionRequestOutput{}
	}
	m.pending[entry.ID] = waiter
	if sid != "" {
		st := m.ensureSessionLocked(sid, nowMs)
		codexHookApplyCommonFields(st, req, "PermissionRequest", nowMs)
		if entry.ToolName != "" {
			st.LastTool = entry.ToolName
		}
		st.State = "waiting_approval"
		st.PendingApprovals = m.pendingCountForSessionLocked(sid)
	}
	timeout := m.permissionTimeout
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	buildOutput := func(r codexHookPermReply) CodexPermissionRequestOutput {
		behavior := "deny"
		if r.allow {
			behavior = "allow"
		}
		msg := strings.TrimSpace(r.message)
		if !r.allow && msg == "" {
			msg = "Denied in agent-monitor"
		}
		return CodexPermissionRequestOutput{
			HookSpecificOutput: &CodexPermissionRequestHookSpecific{
				HookEventName: "PermissionRequest",
				Decision: &CodexPermissionRequestDecision{
					Behavior: behavior,
					Message:  msg,
				},
			},
		}
	}

	select {
	case reply := <-waiter.ch:
		return buildOutput(reply)
	case <-timer.C:
	case <-ctx.Done():
	case <-m.done:
	}

	// Atomically remove if still pending; if ResolvePermission won the race, honor its decision.
	m.mu.Lock()
	_, stillPending := m.pending[entry.ID]
	if stillPending {
		delete(m.pending, entry.ID)
		m.recountPendingLocked(sid)
	}
	cb = m.onChange
	m.mu.Unlock()

	if !stillPending {
		select {
		case reply := <-waiter.ch:
			return buildOutput(reply)
		default:
		}
		return CodexPermissionRequestOutput{}
	}
	if cb != nil {
		cb()
	}
	return CodexPermissionRequestOutput{}
}

// ResolvePermission answers a blocked PermissionRequest with allow or deny and an optional message.
func (m *CodexHookManager) ResolvePermission(id string, allow bool, message string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrCodexHookPermissionNotFound
	}
	m.mu.Lock()
	w, ok := m.pending[id]
	if !ok {
		m.mu.Unlock()
		return ErrCodexHookPermissionNotFound
	}
	delete(m.pending, id)
	m.recountPendingLocked(w.entry.SessionID)
	cb := m.onChange
	// Send into the buffered channel before unlocking so timeout readers never miss the reply.
	w.ch <- codexHookPermReply{allow: allow, message: strings.TrimSpace(message)}
	m.mu.Unlock()

	if cb != nil {
		cb()
	}
	return nil
}

// PendingPermissions returns a sorted snapshot of all blocked PermissionRequest entries.
func (m *CodexHookManager) PendingPermissions() []CodexHookPendingPermission {
	m.mu.Lock()
	out := make([]CodexHookPendingPermission, 0, len(m.pending))
	for _, w := range m.pending {
		cp := w.entry
		cp.ToolInput = codexHookCloneRaw(cp.ToolInput)
		out = append(out, cp)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// PendingPermission returns one pending approval entry by ID.
func (m *CodexHookManager) PendingPermission(id string) (CodexHookPendingPermission, bool) {
	m.mu.Lock()
	w, ok := m.pending[strings.TrimSpace(id)]
	if !ok {
		m.mu.Unlock()
		return CodexHookPendingPermission{}, false
	}
	cp := w.entry
	cp.ToolInput = codexHookCloneRaw(cp.ToolInput)
	m.mu.Unlock()
	return cp, true
}

// QueueFollowup enqueues a prompt to be delivered via the next Stop or SubagentStop hook.
func (m *CodexHookManager) QueueFollowup(sessionID, prompt string) error {
	sessionID = strings.TrimSpace(sessionID)
	prompt = strings.TrimSpace(prompt)
	if sessionID == "" {
		return errors.New("sessionID is required")
	}
	if prompt == "" {
		return errors.New("prompt is required")
	}
	nowMs := time.Now().UnixMilli()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("codex hook manager is closed")
	}
	if len(m.followups[sessionID]) >= m.maxFollowupsPerSess {
		m.mu.Unlock()
		return fmt.Errorf("followup queue full for session %s", sessionID)
	}
	if _, exists := m.followups[sessionID]; !exists && len(m.followups) >= m.maxSessions {
		m.evictOldestFollowupQueueLocked()
	}
	item := CodexQueuedFollowup{
		ID:        codexHookNewID("cxf_"),
		SessionID: sessionID,
		Prompt:    prompt,
		CreatedAt: nowMs,
	}
	m.followups[sessionID] = append(m.followups[sessionID], item)
	cb := m.onChange
	m.mu.Unlock()

	if cb != nil {
		cb()
	}
	return nil
}

// ListFollowups returns queued followups for one session, or all sessions when sessionID is empty.
func (m *CodexHookManager) ListFollowups(sessionID string) []CodexQueuedFollowup {
	sessionID = strings.TrimSpace(sessionID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessionID != "" {
		q := m.followups[sessionID]
		if len(q) == 0 {
			return nil
		}
		out := make([]CodexQueuedFollowup, len(q))
		copy(out, q)
		return out
	}
	var out []CodexQueuedFollowup
	for _, q := range m.followups {
		out = append(out, q...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// ClearFollowups removes all queued followups for sessionID.
func (m *CodexHookManager) ClearFollowups(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	_, existed := m.followups[sessionID]
	delete(m.followups, sessionID)
	cb := m.onChange
	m.mu.Unlock()
	if existed && cb != nil {
		cb()
	}
}

// HandleStop records turn completion and pops the next queued followup unless the loop guard stops it.
func (m *CodexHookManager) HandleStop(req CodexHookEventInput) CodexStopHookOutput {
	nowMs := time.Now().UnixMilli()
	sid := strings.TrimSpace(req.SessionID)
	agentID := strings.TrimSpace(req.AgentID)
	ev := strings.TrimSpace(req.HookEventName)
	if ev == "" {
		ev = "Stop"
	}
	isSubagent := ev == "SubagentStop"

	m.mu.Lock()
	var st *CodexHookSessionState
	if sid != "" {
		st = m.ensureSessionLocked(sid, nowMs)
		codexHookApplyCommonFields(st, req, ev, nowMs)
		if req.LastAssistantMessage != nil {
			st.LastAssistantMessage = clipString(strings.TrimSpace(*req.LastAssistantMessage), 2000)
		}
		if isSubagent && agentID != "" {
			st.ActiveSubagents = codexHookRemoveString(st.ActiveSubagents, agentID)
		}
	}

	// Pick the queue keys to check: SubagentStop targets agent_id first so it never steals a parent prompt.
	var queueKeys []string
	if isSubagent {
		if agentID != "" {
			queueKeys = append(queueKeys, agentID)
			if sid != "" {
				queueKeys = append(queueKeys, sid+":"+agentID)
			}
		} else if sid != "" {
			queueKeys = append(queueKeys, sid)
		}
	} else if sid != "" {
		queueKeys = append(queueKeys, sid)
	}

	var matchedKey string
	for _, k := range queueKeys {
		if len(m.followups[k]) > 0 {
			matchedKey = k
			break
		}
	}

	var out CodexStopHookOutput
	blocked := false
	if matchedKey != "" {
		// Enforce stop_hook_active runaway loop guard before popping any followup.
		var consecutive int
		if st != nil {
			if !req.StopHookActive {
				st.ConsecutiveFollowups = 0
			}
			consecutive = st.ConsecutiveFollowups
		}
		effectiveCount := consecutive
		if req.StopHookActive && effectiveCount == 0 {
			effectiveCount = 1
		}
		if effectiveCount < m.maxAutoFollowups {
			next := m.followups[matchedKey][0]
			if len(m.followups[matchedKey]) == 1 {
				delete(m.followups, matchedKey)
			} else {
				m.followups[matchedKey] = m.followups[matchedKey][1:]
			}
			if prompt := strings.TrimSpace(next.Prompt); prompt != "" {
				out = CodexStopHookOutput{
					Decision: "block",
					Reason:   prompt,
				}
				blocked = true
				if st != nil {
					st.ConsecutiveFollowups = effectiveCount + 1
					if st.PendingApprovals == 0 && st.State != "ended" {
						st.State = "busy"
					}
				}
			}
		} else if st != nil {
			st.ConsecutiveFollowups = 0
		}
	} else if st != nil && !req.StopHookActive {
		st.ConsecutiveFollowups = 0
	}

	if !blocked && st != nil && st.State != "ended" {
		if st.PendingApprovals > 0 {
			st.State = "waiting_approval"
		} else if !isSubagent {
			st.State = "idle"
		}
	}
	cb := m.onChange
	m.mu.Unlock()

	if cb != nil {
		cb()
	}
	return out
}

// HandleLifecycleEvent updates per-session state for Codex lifecycle and tool observation hooks.
func (m *CodexHookManager) HandleLifecycleEvent(eventName string, req CodexHookEventInput) {
	ev := firstOf(strings.TrimSpace(eventName), strings.TrimSpace(req.HookEventName))
	sid := strings.TrimSpace(req.SessionID)
	if sid == "" || ev == "" {
		return
	}
	nowMs := time.Now().UnixMilli()

	m.mu.Lock()
	st := m.ensureSessionLocked(sid, nowMs)
	codexHookApplyCommonFields(st, req, ev, nowMs)
	hasPending := st.PendingApprovals > 0

	switch ev {
	case "SessionStart":
		if st.StartedAt == 0 {
			st.StartedAt = nowMs
		}
		if src := strings.TrimSpace(req.Source); src != "" {
			st.Source = src
		}
		st.Compacting = false
		st.ConsecutiveFollowups = 0
		if !hasPending {
			st.State = "idle"
		}
	case "UserPromptSubmit":
		if p := strings.TrimSpace(req.Prompt); p != "" {
			st.LastPrompt = clipString(p, 500)
		}
		st.ConsecutiveFollowups = 0
		if !hasPending {
			st.State = "busy"
		}
	case "PreToolUse", "PostToolUse":
		if tn := strings.TrimSpace(req.ToolName); tn != "" {
			st.LastTool = tn
		}
		if !hasPending && st.State != "ended" {
			st.State = "busy"
		}
	case "PreCompact":
		st.Compacting = true
		if !hasPending && st.State != "ended" {
			st.State = "busy"
		}
	case "PostCompact":
		st.Compacting = false
	case "SubagentStart":
		if aid := strings.TrimSpace(req.AgentID); aid != "" {
			st.ActiveSubagents = codexHookAddUniqueString(st.ActiveSubagents, aid, codexHookDefaultMaxSubagents)
		}
		if !hasPending && st.State != "ended" {
			st.State = "busy"
		}
	case "SubagentStop":
		if aid := strings.TrimSpace(req.AgentID); aid != "" {
			st.ActiveSubagents = codexHookRemoveString(st.ActiveSubagents, aid)
		}
		if req.LastAssistantMessage != nil {
			st.LastAssistantMessage = clipString(strings.TrimSpace(*req.LastAssistantMessage), 2000)
		}
	case "Interrupt":
		st.Compacting = false
		st.ConsecutiveFollowups = 0
		if !hasPending && st.State != "ended" {
			st.State = "idle"
		}
	case "Stop":
		if req.LastAssistantMessage != nil {
			st.LastAssistantMessage = clipString(strings.TrimSpace(*req.LastAssistantMessage), 2000)
		}
		if !hasPending && st.State != "ended" {
			st.State = "idle"
		}
	case "PermissionRequest":
		if tn := strings.TrimSpace(req.ToolName); tn != "" {
			st.LastTool = tn
		}
		st.State = "waiting_approval"
	case "SessionEnd":
		st.State = "ended"
		st.Compacting = false
		st.ActiveSubagents = nil
		if reason := strings.TrimSpace(req.Reason); reason != "" {
			st.Reason = reason
		}
	}
	cb := m.onChange
	m.mu.Unlock()

	if cb != nil {
		cb()
	}
}

// SessionState returns a snapshot of the tracked hook state for sessionID.
func (m *CodexHookManager) SessionState(sessionID string) (CodexHookSessionState, bool) {
	m.mu.Lock()
	st, ok := m.sessions[strings.TrimSpace(sessionID)]
	if !ok {
		m.mu.Unlock()
		return CodexHookSessionState{}, false
	}
	cp := codexHookCloneSessionState(st)
	m.mu.Unlock()
	return cp, true
}

// SessionStates returns snapshots of all tracked sessions sorted by most recent update first.
func (m *CodexHookManager) SessionStates() []CodexHookSessionState {
	m.mu.Lock()
	out := make([]CodexHookSessionState, 0, len(m.sessions))
	for _, st := range m.sessions {
		out = append(out, codexHookCloneSessionState(st))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// ServeHTTP mounts HandleHookHTTP as a standard http.Handler for /api/codex-hook.
func (m *CodexHookManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.HandleHookHTTP(w, r)
}

// HandleHookHTTP dispatches incoming POST /api/codex-hook?event=... hook invocations.
func (m *CodexHookManager) HandleHookHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONStatus(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, codexHookMaxHTTPBodyBytes))
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "failed to read body"})
		return
	}
	var req CodexHookEventInput
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
	}
	eventName := firstOf(strings.TrimSpace(req.HookEventName), strings.TrimSpace(r.URL.Query().Get("event")))
	if req.HookEventName == "" {
		req.HookEventName = eventName
	}

	switch eventName {
	case "PermissionRequest":
		out := m.HandlePermissionRequest(r.Context(), req)
		writeJSON(w, out)
	case "Stop", "SubagentStop":
		out := m.HandleStop(req)
		writeJSON(w, out)
	case "PreToolUse":
		m.HandleLifecycleEvent(eventName, req)
		writeJSON(w, CodexPreToolUseOutput{})
	default:
		if eventName != "" {
			m.HandleLifecycleEvent(eventName, req)
		}
		writeJSON(w, map[string]any{})
	}
}

func (m *CodexHookManager) ensureSessionLocked(sid string, nowMs int64) *CodexHookSessionState {
	if st, ok := m.sessions[sid]; ok {
		return st
	}
	if len(m.sessions) >= m.maxSessions {
		m.evictOldestSessionLocked()
	}
	st := &CodexHookSessionState{
		SessionID: sid,
		State:     "idle",
		StartedAt: nowMs,
		UpdatedAt: nowMs,
	}
	m.sessions[sid] = st
	return st
}

func (m *CodexHookManager) evictOldestSessionLocked() {
	var oldestKey string
	var oldestAt int64
	for k, v := range m.sessions {
		if v.PendingApprovals > 0 {
			continue
		}
		if oldestKey == "" || v.UpdatedAt < oldestAt {
			oldestKey, oldestAt = k, v.UpdatedAt
		}
	}
	if oldestKey == "" {
		for k, v := range m.sessions {
			if oldestKey == "" || v.UpdatedAt < oldestAt {
				oldestKey, oldestAt = k, v.UpdatedAt
			}
		}
	}
	if oldestKey != "" {
		delete(m.sessions, oldestKey)
	}
}

func (m *CodexHookManager) evictOldestFollowupQueueLocked() {
	var oldestKey string
	var oldestAt int64
	for k, q := range m.followups {
		var ts int64
		if len(q) > 0 {
			ts = q[len(q)-1].CreatedAt
		}
		if oldestKey == "" || ts < oldestAt {
			oldestKey, oldestAt = k, ts
		}
	}
	if oldestKey != "" {
		delete(m.followups, oldestKey)
	}
}

func (m *CodexHookManager) pendingCountForSessionLocked(sid string) int {
	n := 0
	for _, w := range m.pending {
		if w.entry.SessionID == sid {
			n++
		}
	}
	return n
}

func (m *CodexHookManager) recountPendingLocked(sid string) {
	if sid == "" {
		return
	}
	st, ok := m.sessions[sid]
	if !ok {
		return
	}
	n := m.pendingCountForSessionLocked(sid)
	st.PendingApprovals = n
	if n == 0 && st.State == "waiting_approval" {
		st.State = "busy"
	}
	st.UpdatedAt = time.Now().UnixMilli()
}

func codexHookApplyCommonFields(st *CodexHookSessionState, req CodexHookEventInput, eventName string, nowMs int64) {
	st.LastEvent = eventName
	st.UpdatedAt = nowMs
	if v := strings.TrimSpace(req.TurnID); v != "" {
		st.LastTurnID = v
	}
	if v := strings.TrimSpace(req.Cwd); v != "" {
		st.Cwd = v
	}
	if v := strings.TrimSpace(req.Model); v != "" {
		st.Model = v
	}
	if v := strings.TrimSpace(req.PermissionMode); v != "" {
		st.PermissionMode = v
	}
	if req.TranscriptPath != nil {
		if v := strings.TrimSpace(*req.TranscriptPath); v != "" {
			st.TranscriptPath = v
		}
	}
}

func codexHookCloneSessionState(st *CodexHookSessionState) CodexHookSessionState {
	cp := *st
	if len(st.ActiveSubagents) > 0 {
		cp.ActiveSubagents = append([]string(nil), st.ActiveSubagents...)
	}
	return cp
}

func codexHookCloneRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func codexHookAddUniqueString(list []string, item string, limit int) []string {
	for _, x := range list {
		if x == item {
			return list
		}
	}
	if limit > 0 && len(list) >= limit {
		list = list[1:]
	}
	return append(list, item)
}

func codexHookRemoveString(list []string, item string) []string {
	for i, x := range list {
		if x == item {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

func codexHookNewID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func codexHookSummarizeTool(toolName string, toolInput json.RawMessage) string {
	tool := strings.TrimSpace(toolName)
	if tool == "" {
		tool = "tool"
	}
	if len(toolInput) == 0 || string(toolInput) == "null" || string(toolInput) == "{}" {
		return tool
	}
	var m map[string]any
	if json.Unmarshal(toolInput, &m) == nil && m != nil {
		for _, k := range []string{"command", "cmd", "path", "file_path", "description", "url", "query"} {
			if v, ok := m[k]; ok && v != nil {
				switch x := v.(type) {
				case string:
					if s := strings.Join(strings.Fields(x), " "); s != "" {
						return clipString(tool+": "+s, 240)
					}
				case []any:
					var parts []string
					for _, el := range x {
						if s := strings.TrimSpace(fmt.Sprint(el)); s != "" {
							parts = append(parts, s)
						}
					}
					if len(parts) > 0 {
						return clipString(tool+": "+strings.Join(parts, " "), 240)
					}
				}
			}
		}
	}
	compact := strings.Join(strings.Fields(string(toolInput)), " ")
	if compact != "" && compact != "{}" && compact != "[]" {
		return clipString(tool+": "+compact, 240)
	}
	return tool
}

// ── Idle Codex Desktop thread wakeup ──

// CodexWakeOptions allows injecting custom binary paths or runners for tests.
type CodexWakeOptions struct {
	CodexBin string
	RunQueue func(ctx context.Context, bin, threadID, message string) error
	RunOpen  func(ctx context.Context, bundleID, wakeURL string) error
}

// CodexHookIsValidUUID reports whether id is a canonical 8-4-4-4-12 hex UUID.
func CodexHookIsValidUUID(id string) bool {
	return codexHookUUIDRe.MatchString(id)
}

func codexHookResolveQueueBin(override string) string {
	if v := strings.TrimSpace(override); v != "" {
		return v
	}
	if isExecutableFile(codexHookBundledBinPath) {
		return codexHookBundledBinPath
	}
	return codexBinaryPath()
}

func codexHookRunQueueCLI(ctx context.Context, bin, threadID, message string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Equals-joined flags match codex 0.178.0 `codex queue` and prevent dash-prefix parsing.
	cmd := exec.CommandContext(ctx, bin, "queue", "--thread="+threadID, "--message="+message)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("codex queue failed: %w: %s", err, clipString(msg, 300))
		}
		return fmt.Errorf("codex queue failed: %w", err)
	}
	return nil
}

func codexHookRunOpenURL(ctx context.Context, bundleID, wakeURL string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "open", "-g", "-b", bundleID, wakeURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("open codex wake url failed: %w: %s", err, clipString(msg, 300))
		}
		return fmt.Errorf("open codex wake url failed: %w", err)
	}
	return nil
}

// CodexWakeDesktopThread enqueues message with `codex queue` and wakes ChatGPT.app with zero focus steal.
func CodexWakeDesktopThread(ctx context.Context, threadID, message string) error {
	return CodexWakeDesktopThreadWithOptions(ctx, threadID, message, CodexWakeOptions{})
}

// CodexWakeDesktopThreadWithOptions runs the queue+wake flow using injectable runners when provided.
func CodexWakeDesktopThreadWithOptions(ctx context.Context, threadID, message string, opts CodexWakeOptions) error {
	if !CodexHookIsValidUUID(threadID) {
		return fmt.Errorf("invalid codex thread uuid: %q", clipString(threadID, 64))
	}
	if strings.TrimSpace(message) == "" {
		return errors.New("message is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	runQueue := opts.RunQueue
	if runQueue == nil {
		runQueue = codexHookDefaultQueueRunner
	}
	runOpen := opts.RunOpen
	if runOpen == nil {
		runOpen = codexHookDefaultOpenRunner
	}

	bin := codexHookResolveQueueBin(opts.CodexBin)
	if err := runQueue(ctx, bin, threadID, message); err != nil {
		return err
	}
	wakeURL := "codex://threads/wake/" + threadID
	if err := runOpen(ctx, codexDesktopBundleID, wakeURL); err != nil {
		return fmt.Errorf("%w: %w", errCodexQueuedWakeFailed, err)
	}
	return nil
}

var errCodexQueuedWakeFailed = errors.New("Codex queued the message but could not wake the thread. Do not resend")

// ── Read-only hooks.json installation status probe ──

// CodexHooksStatus describes which Codex hook events are wired to agent-monitor's codex-hook.sh.
type CodexHooksStatus struct {
	Path              string          `json:"path"`
	Exists            bool            `json:"exists"`
	ValidJSON         bool            `json:"validJson"`
	Installed         bool            `json:"installed"`
	PermissionRequest bool            `json:"permissionRequest"`
	Stop              bool            `json:"stop"`
	SubagentStop      bool            `json:"subagentStop"`
	LifecycleEvents   map[string]bool `json:"lifecycleEvents"`
	Events            map[string]bool `json:"events"`
	MissingRequired   []string        `json:"missingRequired,omitempty"`
	Error             string          `json:"error,omitempty"`
}

// ReadCodexHooksStatus inspects a hooks.json file read-only for agent-monitor codex-hook.sh entries.
func ReadCodexHooksStatus(hooksPath string) CodexHooksStatus {
	p := strings.TrimSpace(hooksPath)
	if p == "" {
		p = filepath.Join(codexHomeDir(), "hooks.json")
	}
	st := CodexHooksStatus{
		Path:            p,
		LifecycleEvents: make(map[string]bool, len(codexHookLifecycleEventNames)),
		Events:          map[string]bool{},
	}
	for _, ev := range codexHookLifecycleEventNames {
		st.LifecycleEvents[ev] = false
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			st.Error = err.Error()
		}
		st.MissingRequired = append([]string(nil), codexHookRequiredEvents...)
		return st
	}
	st.Exists = true

	var doc struct {
		Hooks map[string][]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		st.Error = "invalid json: " + err.Error()
		st.MissingRequired = append([]string(nil), codexHookRequiredEvents...)
		return st
	}
	st.ValidJSON = true

	for ev, buckets := range doc.Hooks {
		if codexHookBucketsHaveScript(buckets) {
			st.Events[ev] = true
		}
	}
	st.PermissionRequest = st.Events["PermissionRequest"]
	st.Stop = st.Events["Stop"]
	st.SubagentStop = st.Events["SubagentStop"]
	for _, ev := range codexHookLifecycleEventNames {
		st.LifecycleEvents[ev] = st.Events[ev]
	}

	for _, reqEv := range codexHookRequiredEvents {
		if !st.Events[reqEv] {
			st.MissingRequired = append(st.MissingRequired, reqEv)
		}
	}
	st.Installed = len(st.MissingRequired) == 0
	return st
}

func codexHookBucketsHaveScript(buckets []json.RawMessage) bool {
	for _, raw := range buckets {
		var bucket struct {
			Command string `json:"command"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		}
		if json.Unmarshal(raw, &bucket) != nil {
			continue
		}
		if codexHookCommandMatches(bucket.Command) {
			return true
		}
		for _, h := range bucket.Hooks {
			if (h.Type == "" || h.Type == "command") && codexHookCommandMatches(h.Command) {
				return true
			}
		}
	}
	return false
}

func codexHookCommandMatches(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	for _, tok := range strings.Fields(cmd) {
		clean := strings.Trim(tok, `"'`)
		if clean == "codex-hook.sh" || strings.HasSuffix(clean, "/codex-hook.sh") {
			return true
		}
	}
	return false
}
