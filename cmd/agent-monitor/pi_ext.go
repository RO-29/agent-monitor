package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	piExtTTL         = 2 * time.Minute
	piExtPollMaxSec  = 60
	piExtPollDefSec  = 25
	piExtHoldDefault = 120
)

type piExtMsg struct {
	ID       string `json:"id"`
	Kind     string `json:"kind,omitempty"` // steer | follow_up | abort | compact | set_model | set_thinking_level | set_session_name
	Text     string `json:"text,omitempty"`
	Provider string `json:"provider,omitempty"`
	ModelID  string `json:"modelId,omitempty"`
	Level    string `json:"level,omitempty"`
	Name     string `json:"name,omitempty"`
	At       int64  `json:"at"`
}

type piExtEventReq struct {
	SessionID string         `json:"sessionId"`
	Event     string         `json:"event"`
	Cwd       string         `json:"cwd,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

type piExtSession struct {
	SessionID      string
	StoreID        string
	Cwd            string
	TranscriptPath string
	Pid            int
	PaneID         string
	HostID         string
	Model          string
	ThinkingLevel  string
	SessionName    string
	LastEvent      string
	RegisteredAt   int64
	LastSeenAt     time.Time
	queue          []piExtMsg
	notify         chan struct{}
	closed         chan struct{}
}

type piExtHub struct {
	mu       sync.Mutex
	sessions map[string]*piExtSession
}

func newPiExtHub() *piExtHub {
	return &piExtHub{sessions: map[string]*piExtSession{}}
}

var piExt = newPiExtHub()

type piExtRegisterReq struct {
	SessionID      string `json:"sessionId"`
	Cwd            string `json:"cwd"`
	TranscriptPath string `json:"transcriptPath"`
	Pid            int    `json:"pid"`
	PaneID         string `json:"paneId"`
	HostID         string `json:"hostId"`
}

type piExtCheckReq struct {
	SessionID string         `json:"sessionId"`
	Cwd       string         `json:"cwd"`
	ToolName  string         `json:"toolName"`
	Input     map[string]any `json:"input"`
}

type piExtCheckResp struct {
	Decision    string `json:"decision"` // run | deny | held
	Reason      string `json:"reason,omitempty"`
	ID          string `json:"id,omitempty"`
	HoldSeconds int    `json:"holdSeconds,omitempty"`
}

func piExtRawID(id string) string {
	tool, raw := splitAgentID(id)
	if tool == ToolPi {
		return raw
	}
	if tool == "" {
		return raw
	}
	return ""
}

func (h *piExtHub) Register(in piExtRegisterReq) *piExtSession {
	now := time.Now()
	h.mu.Lock()
	sess := h.sessions[in.SessionID]
	if sess == nil {
		sess = &piExtSession{
			SessionID:    in.SessionID,
			StoreID:      sid(ToolPi, in.SessionID),
			RegisteredAt: now.UnixMilli(),
			notify:       make(chan struct{}, 1),
			closed:       make(chan struct{}),
		}
		h.sessions[in.SessionID] = sess
	}
	if in.Cwd != "" {
		sess.Cwd = in.Cwd
	}
	if in.TranscriptPath != "" {
		sess.TranscriptPath = in.TranscriptPath
	}
	if in.Pid > 0 {
		sess.Pid = in.Pid
	}
	if in.PaneID != "" {
		sess.PaneID = in.PaneID
	}
	if in.HostID != "" {
		sess.HostID = in.HostID
	}
	sess.LastSeenAt = now
	h.mu.Unlock()

	if store != nil {
		store.Upsert(UpsertInput{
			Tool:           ToolPi,
			SessionID:      in.SessionID,
			Cwd:            in.Cwd,
			HasCwd:         in.Cwd != "",
			Pid:            in.Pid,
			HasPid:         in.Pid > 0,
			TranscriptPath: in.TranscriptPath,
			HasTranscript:  in.TranscriptPath != "",
			State:          StateRunning,
			HasState:       true,
			EventKind:      "pi-ext-register",
		})
	}
	if in.PaneID != "" && paneRegistry != nil {
		paneRegistry.Register(&PaneRegistration{
			AgentID:   sid(ToolPi, in.SessionID),
			Tool:      ToolPi,
			SessionID: in.SessionID,
			PaneID:    in.PaneID,
			Cwd:       in.Cwd,
			Pid:       in.Pid,
			Source:    "pi-ext",
		})
	}
	if in.HostID != "" && hostRegistry != nil {
		hostRegistry.LinkFromHook(in.HostID, ToolPi, in.SessionID, in.Pid)
	}
	return sess
}

func (h *piExtHub) Unregister(sessionID string) {
	h.mu.Lock()
	sess, ok := h.sessions[sessionID]
	if ok {
		delete(h.sessions, sessionID)
		close(sess.closed)
	}
	h.mu.Unlock()
}

func (h *piExtHub) resolveLocked(id string) *piExtSession {
	raw := piExtRawID(id)
	if raw == "" {
		return nil
	}
	sess := h.sessions[raw]
	if sess == nil || time.Since(sess.LastSeenAt) > piExtTTL {
		return nil
	}
	return sess
}

func (h *piExtHub) Active(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resolveLocked(id) != nil
}

func (h *piExtHub) Touch(sessionID string) {
	h.mu.Lock()
	if sess := h.sessions[sessionID]; sess != nil {
		sess.LastSeenAt = time.Now()
	}
	h.mu.Unlock()
}

func (h *piExtHub) Enqueue(id, text string) bool {
	return h.EnqueueCommand(id, piExtMsg{Kind: "steer", Text: text})
}

func (h *piExtHub) EnqueueCommand(id string, msg piExtMsg) bool {
	h.mu.Lock()
	sess := h.resolveLocked(id)
	if sess == nil {
		h.mu.Unlock()
		return false
	}
	if msg.ID == "" {
		msg.ID = newApprovalID()
	}
	if msg.Kind == "" {
		msg.Kind = "steer"
	}
	if msg.At == 0 {
		msg.At = time.Now().UnixMilli()
	}
	sess.queue = append(sess.queue, msg)
	notify := sess.notify
	h.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
	return true
}

func (h *piExtHub) RecordEvent(req piExtEventReq) {
	sidRaw := strings.TrimSpace(req.SessionID)
	evName := strings.TrimSpace(req.Event)
	if sidRaw == "" || evName == "" {
		return
	}
	h.mu.Lock()
	sess := h.sessions[sidRaw]
	if sess != nil {
		sess.LastSeenAt = time.Now()
		sess.LastEvent = evName
		if m := strings.TrimSpace(str(req.Data["model"])); m != "" {
			sess.Model = m
		}
		if lvl := strings.TrimSpace(str(req.Data["level"])); lvl != "" {
			sess.ThinkingLevel = lvl
		}
		if name := strings.TrimSpace(str(req.Data["name"])); name != "" {
			sess.SessionName = name
		}
	}
	h.mu.Unlock()

	if store != nil {
		switch evName {
		case "agent_start", "user_bash":
			store.SetState(ToolPi, sidRaw, StateRunning, "")
		case "agent_end", "agent_settled":
			store.SetState(ToolPi, sidRaw, StateAwaitingInput, "")
		case "session_info_changed":
			if name := strings.TrimSpace(str(req.Data["name"])); name != "" {
				store.Upsert(UpsertInput{
					Tool: ToolPi, SessionID: sidRaw,
					Title: name, HasTitle: true,
					EventKind: "pi-ext-event",
				})
			}
		case "thinking_level_select":
			if lvl := strings.TrimSpace(str(req.Data["level"])); lvl != "" {
				setStoredThreadEffort(sid(ToolPi, sidRaw), lvl)
			}
		}
	}
	publishV3("pi-ext", sid(ToolPi, sidRaw), map[string]any{
		"event":     evName,
		"sessionId": sidRaw,
		"data":      req.Data,
	})
}

func (h *piExtHub) Poll(ctx context.Context, sessionID string, timeout time.Duration) ([]piExtMsg, bool) {
	h.mu.Lock()
	sess := h.sessions[sessionID]
	if sess == nil {
		h.mu.Unlock()
		return nil, false
	}
	sess.LastSeenAt = time.Now()
	if len(sess.queue) > 0 {
		out := append([]piExtMsg(nil), sess.queue...)
		sess.queue = nil
		h.mu.Unlock()
		return out, true
	}
	notify, closed := sess.notify, sess.closed
	h.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-notify:
		h.mu.Lock()
		cur := h.sessions[sessionID]
		if cur == nil {
			h.mu.Unlock()
			return nil, false
		}
		cur.LastSeenAt = time.Now()
		out := append([]piExtMsg(nil), cur.queue...)
		cur.queue = nil
		h.mu.Unlock()
		return out, true
	case <-closed:
		return nil, false
	case <-ctx.Done():
		return []piExtMsg{}, true
	case <-timer.C:
		h.Touch(sessionID)
		return []piExtMsg{}, true
	}
}

func (h *piExtHub) ResolveRecipient(recipient string) *PaneRegistration {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	var live []*piExtSession
	for _, s := range h.sessions {
		if now.Sub(s.LastSeenAt) <= piExtTTL {
			live = append(live, s)
		}
	}
	for _, s := range live {
		if s.StoreID == recipient || s.SessionID == recipient {
			return &PaneRegistration{AgentID: s.StoreID, Tool: ToolPi, SessionID: s.SessionID, Cwd: s.Cwd, Pid: s.Pid}
		}
	}
	if strings.EqualFold(strings.TrimSpace(recipient), "pi") && len(live) == 1 {
		s := live[0]
		return &PaneRegistration{AgentID: s.StoreID, Tool: ToolPi, SessionID: s.SessionID, Cwd: s.Cwd, Pid: s.Pid}
	}
	if len(recipient) >= 6 {
		var match *piExtSession
		for _, s := range live {
			if strings.HasPrefix(s.SessionID, recipient) {
				if match != nil {
					return nil
				}
				match = s
			}
		}
		if match != nil {
			return &PaneRegistration{AgentID: match.StoreID, Tool: ToolPi, SessionID: match.SessionID, Cwd: match.Cwd, Pid: match.Pid}
		}
	}
	return nil
}

func piNormalizeTool(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash":
		return "Bash"
	case "read":
		return "Read"
	case "write":
		return "Write"
	case "edit":
		return "Edit"
	case "grep":
		return "Grep"
	case "find":
		return "Glob"
	case "ls":
		return "LS"
	case "web_search":
		return "WebSearch"
	case "web_fetch":
		return "WebFetch"
	case "":
		return "tool"
	}
	return name
}

func piNormalizeInput(tool string, raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		out[k] = v
	}
	if str(out["file_path"]) == "" && str(out["path"]) != "" {
		switch tool {
		case "Read", "Write", "Edit":
			out["file_path"] = out["path"]
		}
	}
	return out
}

func piBuildApproval(req piExtCheckReq) *Approval {
	tool := piNormalizeTool(req.ToolName)
	in := piNormalizeInput(tool, req.Input)
	a := &Approval{
		ID:        newApprovalID(),
		Agent:     "pi",
		SessionID: sid(ToolPi, req.SessionID),
		Cwd:       req.Cwd,
		Kind:      "permission",
		ToolName:  tool,
		Input:     in,
		CreatedAt: time.Now().UnixMilli(),
		State:     "pending",
	}
	a.fullText = approvalText(a.Kind, a.ToolName, a.Input)
	flat := strings.Join(strings.Fields(a.fullText), " ")
	a.Summary = clipString(flat, 300)
	a.Risk, a.RiskReason = shownRisk(a.Kind, a.ToolName, flat)
	if isShellTool(a.ToolName) && isCompoundShell(a.fullText) && a.Risk == "low" {
		a.Risk, a.RiskReason = "medium", "chained, piped or redirected command"
	}
	a.AlwaysOK = a.Risk != "high" && !(isShellTool(a.ToolName) && isCompoundShell(a.fullText)) && alwaysPattern(a) != ""
	if a.AlwaysOK && a.Cwd != "" {
		a.GroupPattern = alwaysPattern(a)
		a.Group = suggestKey(a.Agent, a.ToolName, a.GroupPattern, a.Cwd)
	}
	return a
}

// piEvalCheck applies deny, allow, grant, hold and risk policy for a Pi tool call.
func piEvalCheck(as *ApprovalStore, req piExtCheckReq) piExtCheckResp {
	if as == nil {
		return piExtCheckResp{Decision: "run"}
	}
	a := piBuildApproval(req)
	if d := as.denyDecision(a); d != nil {
		return piExtCheckResp{Decision: "deny", Reason: firstOf(d.Message, "Denied by agent-monitor rule")}
	}
	if d := as.ruleDecision(a); d != nil {
		if d.Behavior == "deny" {
			return piExtCheckResp{Decision: "deny", Reason: firstOf(d.Message, "Denied by agent-monitor rule")}
		}
		return piExtCheckResp{Decision: "run"}
	}
	if d := as.grantDecision(a); d != nil {
		return piExtCheckResp{Decision: "run"}
	}
	as.mu.Lock()
	settings := as.settings
	as.mu.Unlock()
	holdAll := settings.ApprovalsMode == approvalsModeHold && settings.ModeSet
	shouldHold := a.RuleID != "" || a.Risk == "high" || (isShellTool(a.ToolName) && a.Risk != "low") || (holdAll && a.Risk != "low")
	if !shouldHold {
		return piExtCheckResp{Decision: "run"}
	}
	if a.RuleID == "" && settings.SkipWhenFocused && as.focused != nil && as.focused(a.SessionID) {
		a.State, a.DecidedBy = "passed", "terminal"
		as.recordFinal(a)
		return piExtCheckResp{Decision: "run"}
	}
	hold := settings.HoldSeconds
	if hold <= 0 {
		hold = piExtHoldDefault
	}
	a.HoldUntil = a.CreatedAt + int64(hold)*1000
	pa := &pendingApproval{a: a, hook: "pi-ext", reply: make(chan approvalDecision, 1)}
	as.mu.Lock()
	as.addPendingLocked(pa)
	snap := copyApproval(a)
	as.mu.Unlock()
	publishV3("approval", "approval", snap)
	notifyWatchedApproval(snap)
	return piExtCheckResp{Decision: "held", ID: a.ID, HoldSeconds: hold}
}

// piWaitHeld blocks until a held Pi approval is decided or times out; timeouts fail closed.
func piWaitHeld(ctx context.Context, as *ApprovalStore, id string, timeout time.Duration) piExtCheckResp {
	if as == nil || id == "" {
		return piExtCheckResp{Decision: "deny", Reason: "no answer from agent-monitor"}
	}
	as.mu.Lock()
	pa := as.pending[id]
	var done *Approval
	if pa == nil {
		for _, r := range as.recent {
			if r.ID == id {
				done = copyApproval(r)
				break
			}
		}
	}
	as.mu.Unlock()
	if pa == nil {
		if done != nil && (done.State == "allowed" || done.State == "auto-allowed") {
			return piExtCheckResp{Decision: "run"}
		}
		if done != nil && (done.State == "denied" || done.State == "auto-denied") {
			return piExtCheckResp{Decision: "deny", Reason: firstOf(done.Message, "Denied by agent-monitor")}
		}
		return piExtCheckResp{Decision: "deny", Reason: "no answer from agent-monitor"}
	}
	if timeout <= 0 {
		timeout = piExtHoldDefault * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case d := <-pa.reply:
		if d.Behavior == "allow" {
			return piExtCheckResp{Decision: "run"}
		}
		return piExtCheckResp{Decision: "deny", Reason: firstOf(d.Message, "Denied by agent-monitor")}
	case <-timer.C:
		as.finish(id, "timed-out", "", "no answer from agent-monitor", nil)
		return piExtCheckResp{Decision: "deny", Reason: "no answer from agent-monitor"}
	case <-ctx.Done():
		as.finish(id, "cancelled", "", "pi extension disconnected", nil)
		return piExtCheckResp{Decision: "deny", Reason: "no answer from agent-monitor"}
	}
}

func piExtRequireLocal(w http.ResponseWriter, r *http.Request) bool {
	if !localCaller(r) {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "loopback caller required"})
		return false
	}
	return true
}

func registerPiExtRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/pi/ext/register", func(w http.ResponseWriter, r *http.Request) {
		if !piExtRequireLocal(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req piExtRegisterReq
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if strings.TrimSpace(req.SessionID) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId required"})
			return
		}
		sess := piExt.Register(req)
		writeJSON(w, map[string]any{"ok": true, "agentId": sess.StoreID})
	})

	mux.HandleFunc("/api/pi/ext/unregister", func(w http.ResponseWriter, r *http.Request) {
		if !piExtRequireLocal(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		piExt.Unregister(req.SessionID)
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/pi/ext/check", func(w http.ResponseWriter, r *http.Request) {
		if !piExtRequireLocal(w, r) {
			return
		}
		if r.Method == http.MethodGet {
			id := strings.TrimSpace(r.URL.Query().Get("id"))
			if id == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "id required"})
				return
			}
			sec := piExtHoldDefault
			if v := r.URL.Query().Get("timeout"); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 600 {
					sec = n
				}
			}
			writeJSON(w, piWaitHeld(r.Context(), approvalStore, id, time.Duration(sec)*time.Second))
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req piExtCheckReq
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if req.SessionID != "" {
			piExt.Touch(req.SessionID)
		}
		writeJSON(w, piEvalCheck(approvalStore, req))
	})

	mux.HandleFunc("/api/pi/ext/poll", func(w http.ResponseWriter, r *http.Request) {
		if !piExtRequireLocal(w, r) {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		timeoutSec := piExtPollDefSec
		if v := r.URL.Query().Get("timeout"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				timeoutSec = min(n, piExtPollMaxSec)
			}
		}
		if sessionID == "" && r.Method == http.MethodPost {
			var body struct {
				SessionID string `json:"sessionId"`
				Timeout   int    `json:"timeout"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body)
			sessionID = strings.TrimSpace(body.SessionID)
			if body.Timeout > 0 {
				timeoutSec = min(body.Timeout, piExtPollMaxSec)
			}
		}
		if sessionID == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId required"})
			return
		}
		msgs, ok := piExt.Poll(r.Context(), sessionID, time.Duration(timeoutSec)*time.Second)
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "session not registered"})
			return
		}
		writeJSON(w, map[string]any{"messages": msgs})
	})

	mux.HandleFunc("/api/pi/ext/event", func(w http.ResponseWriter, r *http.Request) {
		if !piExtRequireLocal(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req piExtEventReq
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.Event) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId and event required"})
			return
		}
		piExt.RecordEvent(req)
		writeJSON(w, map[string]any{"ok": true})
	})
}

const piExtensionTemplate = `// Managed by agent-monitor. Do not edit if you want automatic updates and clean unwire.
import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const DAEMON = "http://127.0.0.1:" + (process.env.AGENT_MONITOR_PORT || "7777");
const BIN = __AGENT_MONITOR_BIN__;
const LOCAL_TOKEN_HEADER = "X-AM-Local";
const AUTH_REJECTED_REASON = "agent-monitor local authentication rejected; check local token";

let cachedLocalToken = "";

function localTokenPath(): string {
	const home = process.env.AGENT_MONITOR_HOME || join(homedir(), ".agent-monitor");
	return join(home, "local-token");
}

function readLocalToken(forceFile = false): string {
	if (!forceFile) {
		const envTok = (process.env.AGENT_MONITOR_LOCAL_TOKEN || "").trim();
		if (envTok) return envTok;
	}
	try {
		const diskTok = readFileSync(localTokenPath(), "utf8").trim();
		if (diskTok) return diskTok;
	} catch {}
	if (forceFile) {
		return (process.env.AGENT_MONITOR_LOCAL_TOKEN || "").trim();
	}
	return "";
}

function getLocalToken(refresh = false): string {
	if (refresh || !cachedLocalToken) {
		cachedLocalToken = readLocalToken(refresh);
	}
	return cachedLocalToken;
}

async function fetchDaemon(
	urlPath: string,
	opts: { method: string; body?: string; headers?: Record<string, string> },
	timeoutMs: number,
	externalAbort?: AbortController,
): Promise<Response> {
	for (let attempt = 0; attempt < 2; attempt++) {
		const tok = getLocalToken(attempt > 0);
		const headers: Record<string, string> = { ...(opts.headers || {}) };
		if (tok) {
			headers[LOCAL_TOKEN_HEADER] = tok;
		}
		const ac = new AbortController();
		const onExternalAbort = () => ac.abort();
		if (externalAbort) {
			if (externalAbort.signal.aborted) {
				ac.abort();
			} else {
				externalAbort.signal.addEventListener("abort", onExternalAbort, { once: true });
			}
		}
		const timer = setTimeout(() => ac.abort(), timeoutMs);
		try {
			const resp = await fetch(DAEMON + urlPath, {
				method: opts.method,
				headers,
				body: opts.body,
				signal: ac.signal,
			});
			// Refresh the local token once on 401/403 to pick up daemon restarts.
			if ((resp.status === 401 || resp.status === 403) && attempt === 0) {
				try {
					await resp.body?.cancel();
				} catch {}
				continue;
			}
			return resp;
		} finally {
			clearTimeout(timer);
			externalAbort?.signal.removeEventListener("abort", onExternalAbort);
		}
	}
	throw new Error("unreachable");
}

async function postJSON(path: string, body: unknown, timeoutMs: number): Promise<Response> {
	return fetchDaemon(path, {
		method: "POST",
		headers: { "Content-Type": "application/json" },
		body: JSON.stringify(body),
	}, timeoutMs);
}

export default function agentMonitorExtension(pi: any): void {
	// Driven RPC sessions handle steering and approvals natively; skip watched-mode MCP and hooks.
	const driven = (process.env.AGENT_MONITOR_DRIVEN || "").trim();
	if (process.env.AGENT_MONITOR_DRIVEN === "1" || driven === "true" || driven.startsWith("ot_")) {
		return;
	}

	if (typeof pi?.registerMcpServer === "function") {
		try {
			pi.registerMcpServer("agent-monitor", {
				command: BIN,
				args: ["mcp-perm-server"],
			});
		} catch {}
	}

	let sessionId = "";
	let cwd = "";
	let transcriptPath = "";
	let active = false;
	let latestCtx: any = null;
	let pollAbort: AbortController | null = null;

	async function register(): Promise<void> {
		if (!sessionId) return;
		try {
			await postJSON("/api/pi/ext/register", {
				sessionId,
				cwd,
				transcriptPath,
				pid: process.pid,
				paneId: process.env.TMUX_PANE || "",
				hostId: process.env.AM_HOST_ID || "",
			}, 3000);
		} catch {}
	}

	async function emitEvent(eventName: string, data: Record<string, unknown> = {}): Promise<void> {
		if (!sessionId) return;
		try {
			await postJSON("/api/pi/ext/event", {
				sessionId,
				event: eventName,
				cwd,
				data,
			}, 2500);
		} catch {}
	}

	function dispatchPollCommand(m: any): void {
		const kind = typeof m?.kind === "string" && m.kind ? m.kind : "steer";
		switch (kind) {
			case "steer":
				if (typeof m?.text === "string" && m.text.length > 0 && typeof pi?.sendUserMessage === "function") {
					pi.sendUserMessage(m.text, { deliverAs: "steer" });
				}
				break;
			case "follow_up":
				if (typeof m?.text === "string" && m.text.length > 0 && typeof pi?.sendUserMessage === "function") {
					pi.sendUserMessage(m.text, { deliverAs: "followUp" });
				}
				break;
			case "abort":
				if (typeof latestCtx?.abort === "function") {
					void latestCtx.abort();
				} else if (typeof pi?.abort === "function") {
					void pi.abort();
				}
				break;
			case "compact":
				if (typeof latestCtx?.compact === "function") {
					void latestCtx.compact(m?.text ? { customInstructions: m.text } : undefined);
				} else if (typeof pi?.compact === "function") {
					void pi.compact(m?.text ? { customInstructions: m.text } : undefined);
				}
				break;
			case "set_model":
				if (typeof pi?.setModel === "function") {
					const prov = typeof m?.provider === "string" ? m.provider : "";
					const mod = typeof m?.modelId === "string" ? m.modelId : (typeof m?.text === "string" ? m.text : "");
					if (prov && mod) {
						void pi.setModel({ provider: prov, id: mod });
					} else if (mod) {
						void pi.setModel(mod);
					}
				}
				break;
			case "set_thinking_level": {
				const lvl = typeof m?.level === "string" && m.level ? m.level : (typeof m?.text === "string" ? m.text : "");
				if (lvl && typeof pi?.setThinkingLevel === "function") {
					void pi.setThinkingLevel(lvl);
				}
				break;
			}
			case "set_session_name": {
				const nm = typeof m?.name === "string" && m.name ? m.name : (typeof m?.text === "string" ? m.text : "");
				if (nm && typeof pi?.setSessionName === "function") {
					void pi.setSessionName(nm);
				}
				break;
			}
		}
	}

	async function pollLoop(): Promise<void> {
		let backoffMs = 2000;
		while (active && sessionId) {
			pollAbort = new AbortController();
			try {
				const urlPath = "/api/pi/ext/poll?sessionId=" + encodeURIComponent(sessionId) + "&timeout=25";
				const resp = await fetchDaemon(urlPath, { method: "GET" }, 35000, pollAbort);
				if (resp.status === 404) {
					await register();
					continue;
				}
				if (!resp.ok) throw new Error("poll status " + resp.status);
				backoffMs = 2000;
				const data: any = await resp.json();
				for (const m of data?.messages ?? []) {
					dispatchPollCommand(m);
				}
			} catch {
				if (!active) break;
				await new Promise((r) => setTimeout(r, backoffMs));
				backoffMs = Math.min(backoffMs * 2, 10000);
			}
		}
	}

	pi.on("session_start", async (_event: any, ctx: any) => {
		latestCtx = ctx;
		const sm = ctx?.sessionManager;
		sessionId = sm?.getSessionId?.() || sessionId || ("pi-" + process.pid);
		transcriptPath = sm?.getSessionFile?.() || "";
		cwd = ctx?.cwd || process.cwd();
		await register();
		if (!active) {
			active = true;
			void pollLoop();
		}
	});

	for (const evName of [
		"session_tree",
		"model_select",
		"thinking_level_select",
		"session_info_changed",
		"agent_start",
		"agent_end",
		"agent_settled",
		"session_compact",
		"user_bash",
	]) {
		pi.on(evName, async (event: any, ctx: any) => {
			if (ctx) latestCtx = ctx;
			const payload: Record<string, unknown> = {};
			if (event?.model) {
				payload.model = typeof event.model === "string"
					? event.model
					: [event.model.provider, event.model.id].filter(Boolean).join("/");
			}
			if (typeof event?.level === "string") payload.level = event.level;
			if (typeof event?.thinkingLevel === "string") payload.level = event.thinkingLevel;
			if (typeof event?.name === "string") payload.name = event.name;
			if (typeof event?.leafId === "string") payload.leafId = event.leafId;
			if (typeof event?.command === "string") payload.command = event.command;
			void emitEvent(evName, payload);
		});
	}

	pi.on("session_shutdown", async () => {
		active = false;
		pollAbort?.abort();
		pollAbort = null;
		if (!sessionId) return;
		try {
			await postJSON("/api/pi/ext/unregister", { sessionId }, 2000);
		} catch {}
	});

	pi.on("tool_call", async (event: any, ctx: any) => {
		const sid = ctx?.sessionManager?.getSessionId?.() || sessionId;
		const dir = ctx?.cwd || cwd || process.cwd();
		let verdict: any;
		try {
			const resp = await postJSON("/api/pi/ext/check", {
				sessionId: sid,
				cwd: dir,
				toolName: event?.toolName || "",
				input: event?.input || {},
			}, 3000);
			if (resp.status === 401 || resp.status === 403) {
				return { block: true, reason: AUTH_REJECTED_REASON };
			}
			if (!resp.ok) return undefined;
			verdict = await resp.json();
		} catch {
			// Daemon unreachable on first check: keep Pi's default allow behavior.
			return undefined;
		}
		if (verdict?.decision === "deny") {
			return { block: true, reason: verdict.reason || "Denied by agent-monitor" };
		}
		if (verdict?.decision !== "held" || !verdict?.id) {
			return undefined;
		}
		const holdSec = Number(verdict.holdSeconds) > 0 ? Number(verdict.holdSeconds) : 120;
		try {
			const urlPath = "/api/pi/ext/check?id=" + encodeURIComponent(verdict.id) + "&timeout=" + holdSec;
			const resp = await fetchDaemon(urlPath, { method: "GET" }, (holdSec + 15) * 1000);
			if (resp.status === 401 || resp.status === 403) {
				return { block: true, reason: AUTH_REJECTED_REASON };
			}
			if (!resp.ok) {
				return { block: true, reason: "no answer from agent-monitor" };
			}
			const finalVerdict: any = await resp.json();
			if (finalVerdict?.decision === "run") return undefined;
			return { block: true, reason: finalVerdict?.reason || "no answer from agent-monitor" };
		} catch {
			// A call accepted as held always fails closed on timeout or disconnect.
			return { block: true, reason: "no answer from agent-monitor" };
		}
	});
}
`

func piExtensionSource(bin string) string {
	return strings.ReplaceAll(piExtensionTemplate, "__AGENT_MONITOR_BIN__", string(jsonText(bin)))
}
