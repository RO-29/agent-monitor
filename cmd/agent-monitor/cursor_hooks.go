package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// cursorToolOf maps a Cursor preToolUse tool onto the names and input keys the approval card knows.
func cursorToolOf(name string, in any) (string, map[string]any) {
	m, _ := in.(map[string]any)
	if s, ok := in.(string); ok {
		_ = json.Unmarshal([]byte(s), &m)
	}
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	if p := firstOf(str(out["file_path"]), str(out["path"])); p != "" {
		out["file_path"] = p
	}
	if rest, ok := strings.CutPrefix(name, "MCP:"); ok {
		return "mcp__" + rest, out
	}
	switch name {
	case "Shell":
		return "Bash", out
	case "Write":
		if _, ok := out["content"]; !ok {
			if c := firstOf(str(out["contents"]), str(out["file_text"])); c != "" {
				out["content"] = c
			}
		}
	case "CallMcpTool":
		srv := firstOf(str(out["server"]), str(out["mcp_server_name"]), str(out["server_name"]))
		tool := firstOf(str(out["toolName"]), str(out["tool_name"]), str(out["name"]))
		if srv != "" && tool != "" {
			return "mcp__" + srv + "__" + tool, out
		}
	case "Edit", "SearchReplace":
		return "Edit", out
	case "EditNotebook":
		if p := firstOf(str(out["file_path"]), str(out["target_notebook"]), str(out["path"])); p != "" {
			out["file_path"] = p
		}
	case "ApplyPatch":
		if p := firstOf(str(out["file_path"]), str(out["path"]), str(out["target_file"])); p != "" {
			out["file_path"] = p
		}
	}
	return name, out
}

// cursorEscalations lists the sandbox escalations a shell call asks for, from the payload or its tool input.
func cursorEscalations(raw map[string]any, input map[string]any) []string {
	var out []string
	for _, src := range []map[string]any{raw, input} {
		if arr, ok := src["required_permissions"].([]any); ok {
			for _, v := range arr {
				if s := str(v); s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

func cursorReviewReason(raw, input map[string]any) string {
	for _, src := range []map[string]any{raw, input} {
		for _, k := range []string{"smart_mode_approval_reason", "smartModeApprovalReason", "approval_reason"} {
			if s := strings.TrimSpace(str(src[k])); s != "" {
				return s
			}
		}
	}
	return ""
}

func cursorInWorkspace(path string, roots []string, cwd string) bool {
	if !filepath.IsAbs(path) {
		return path != "" && !strings.HasPrefix(filepath.Clean(path), "..")
	}
	path = filepath.Clean(path)
	for _, r := range append(append([]string{}, roots...), cwd) {
		if r = filepath.Clean(r); r != "." && (path == r || strings.HasPrefix(path, r+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// cursorNotes is what the card says besides the tool: sandbox escalation, the Auto-review reason, and a prompt Cursor still shows.
func cursorNotes(p hookPayload, a *Approval, cli bool) []string {
	var notes []string
	esc := cursorEscalations(p.raw, a.Input)
	for _, e := range esc {
		switch e {
		case "full_network":
			notes = append(notes, "Asks for network access outside the Cursor sandbox")
		case "all":
			notes = append(notes, "Asks to run with all permissions, outside the Cursor sandbox")
		default:
			notes = append(notes, "Asks for "+e+" outside the Cursor sandbox")
		}
	}
	if why := cursorReviewReason(p.raw, a.Input); why != "" {
		notes = append(notes, "Cursor Auto-review blocked this: "+clipString(why, 300))
	}
	if a.noAutoAllow && a.ToolName == "Read" {
		notes = append(notes, "Reads a file outside the workspace")
	}
	if cli && cursorCLIWillAsk(a.ToolName, a.Input, len(esc) > 0) {
		notes = append(notes, "Cursor may still ask in its terminal after you allow here; use Answer in terminal")
	} else if !cli && cursorExtWindows(time.Now()) == 0 && !deskAXReady(time.Now()) && !cursorDesktopFullAuto() && cursorDesktopPolicyForPayload(a.ToolName, a.Input, p) == "" {
		notes = append(notes, "Cursor may still ask in its own window after you allow here; agent-monitor cannot accept it there")
	}
	return notes
}

// cursorOutWriter enforces allow/deny only on preToolUse/beforeReadFile (never "ask") and mirrors decision/reason.
type cursorOutWriter struct{ http.ResponseWriter }

func (w cursorOutWriter) Write(b []byte) (int, error) {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m["permission"] == nil {
		return w.ResponseWriter.Write(b)
	}
	perm := str(m["permission"])
	if perm == "ask" {
		perm = "allow"
		m["permission"] = "allow"
	}
	if perm == "allow" || perm == "deny" {
		m["decision"] = perm
		if r := str(m["user_message"]); r != "" {
			m["reason"] = r
		}
	}
	if ui, ok := m["updatedInput"]; ok && ui != nil {
		if _, has := m["updated_input"]; !has {
			m["updated_input"] = ui
		}
	}
	if ac, ok := m["additionalContext"]; ok && ac != nil {
		if _, has := m["additional_context"]; !has {
			m["additional_context"] = ac
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return w.ResponseWriter.Write(b)
	}
	if _, err := w.ResponseWriter.Write(append(out, '\n')); err != nil {
		return 0, err
	}
	return len(b), nil
}

type dupWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (w *dupWriter) Write(b []byte) (int, error) {
	w.buf.Write(b)
	return w.ResponseWriter.Write(b)
}

type dupEntry struct {
	ev   string
	done chan struct{}
	body []byte
}

var cursorDup struct {
	sync.Mutex
	m map[string]*dupEntry
}

const cursorDupWindow = 5 * time.Second

// cursorDupKey names one tool call that Cursor may report through two hooks (preToolUse and the older before* hook).
func cursorDupKey(p hookPayload) string {
	switch p.HookEventName {
	case "beforeShellExecution", "beforeMCPExecution", "preToolUse":
	default:
		return ""
	}
	switch {
	case p.ToolName == "Bash":
		in, _ := p.ToolInput.(map[string]any)
		return p.SessionID + "|sh|" + strings.TrimSpace(str(in["command"]))
	case strings.HasPrefix(p.ToolName, "mcp__"):
		return p.SessionID + "|mcp|" + p.ToolName[strings.LastIndex(p.ToolName, "__")+2:]
	}
	return ""
}

// cursorDupJoin: the first caller of a key owns it; a later caller from another hook event waits for its reply and repeats it.
// A second call from the same event is a new tool call and owns the key.
func cursorDupJoin(key, ev string) (*dupEntry, bool) {
	cursorDup.Lock()
	defer cursorDup.Unlock()
	if cursorDup.m == nil {
		cursorDup.m = map[string]*dupEntry{}
	}
	if e := cursorDup.m[key]; e != nil && e.ev != ev {
		return e, false
	}
	e := &dupEntry{ev: ev, done: make(chan struct{})}
	cursorDup.m[key] = e
	return e, true
}

func cursorDupFinish(key string, e *dupEntry, w *dupWriter) {
	e.body = bytes.TrimSpace(w.buf.Bytes())
	close(e.done)
	time.AfterFunc(cursorDupWindow, func() {
		cursorDup.Lock()
		if cursorDup.m[key] == e {
			delete(cursorDup.m, key)
		}
		cursorDup.Unlock()
	})
}

// The Cursor hooks agent-monitor wires. Keep the first four positions stable for wire diagnostics.
var cursorHookEventList = []string{
	"beforeShellExecution", "beforeMCPExecution", "preToolUse", "stop",
	"sessionStart", "sessionEnd", "beforeSubmitPrompt", "subagentStart", "subagentStop",
	"postToolUse", "postToolUseFailure", "afterFileEdit", "afterAgentResponse", "preCompact",
	"beforeReadFile", "afterShellExecution", "afterMCPExecution", "afterAgentThought", "workspaceOpen",
}

type CursorGlassHookCaps struct {
	HooksSupported       []string `json:"hooksSupported"`
	PreToolUseDecisions  []string `json:"preToolUseDecisions"`
	BeforeShellDecisions []string `json:"beforeShellDecisions"`
	HookCanDo            []string `json:"hookCanDo"`
	RequiresCursorDaemon []string `json:"requiresCursorDaemon"`
}

func CursorGlassHookCapabilities() CursorGlassHookCaps {
	return CursorGlassHookCaps{
		HooksSupported:       append([]string(nil), cursorHookEventList...),
		PreToolUseDecisions:  []string{"allow", "deny"},
		BeforeShellDecisions: []string{"allow", "deny", "ask"},
		HookCanDo: []string{
			"tool_permission_allow_deny",
			"shell_permission_allow_deny_ask",
			"before_read_file_gate",
			"stop_followup_message",
			"subagent_start_and_stop_followup",
			"lifecycle_thought_and_context_telemetry",
		},
		RequiresCursorDaemon: []string{
			"session_create_fork_rename",
			"send_and_interrupt_turn",
			"queued_turn_hold_cancel_reorder_edit",
			"ask_question_create_plan_switch_mode_mcp_auth_exec_replies",
			"file_checkpoint_restore",
		},
	}
}

const cursorPreToolMatcher = "Write|Edit|StrReplace|SearchReplace|Delete|Read|WebFetch|WebSearch|Task|EditNotebook|ApplyPatch|AskQuestion|SwitchMode|CreatePlan|ComputerUse|GenerateImage|CallMcpTool"

// cursorEvents maps the lifecycle hooks onto the event names the session store reads.
var cursorEvents = map[string]string{"sessionStart": "SessionStart", "sessionEnd": "SessionEnd",
	"beforeSubmitPrompt": "UserPromptSubmit", "stop": "Stop", "subagentStart": "PreToolUse", "subagentStop": "SubagentStop"}

type cursorEventPayload struct {
	hookPayload
	ComposerID          string   `json:"composer_id"`
	ComposerIDCamel     string   `json:"composerId"`
	ModelID             string   `json:"model_id"`
	ContextUsagePercent *float64 `json:"context_usage_percent"`
	ContextTokens       int      `json:"context_tokens"`
	ContextWindowSize   int      `json:"context_window_size"`
	Text                string   `json:"text"`
	Response            string   `json:"response"`
	Message             string   `json:"message"`
	FilePath            string   `json:"file_path"`
	Path                string   `json:"path"`
	Error               string   `json:"error"`
	ErrorMessage        string   `json:"error_message"`
	Usage               *struct {
		InputTokens      int64 `json:"input_tokens"`
		OutputTokens     int64 `json:"output_tokens"`
		CacheReadTokens  int64 `json:"cache_read_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"usage"`
}

type cursorHookContext struct {
	ContextPct    float64
	ContextTokens int
	ContextWindow int
	Model         string
	UpdatedAt     int64
}

type cursorHookActivity struct {
	Event    string
	Tool     string
	FilePath string
	Text     string
	At       int64
}

var cursorContextCache = struct {
	sync.Mutex
	m map[string]cursorHookContext
}{m: map[string]cursorHookContext{}}

var cursorLiveActivity = struct {
	sync.Mutex
	m map[string]cursorHookActivity
}{m: map[string]cursorHookActivity{}}

func recordCursorContextStats(raw string, pct *float64, tokens, window int, model string) {
	if raw == "" || claudeOwnsID(raw) || (pct == nil && tokens <= 0 && window <= 0) {
		return
	}
	pctVal := 0.0
	hasPct := false
	if pct != nil {
		pctVal = *pct
		hasPct = true
	} else if tokens > 0 && window > 0 {
		pctVal = float64(tokens) * 100 / float64(window)
		hasPct = true
	}
	now := time.Now().UnixMilli()
	rec := cursorHookContext{
		ContextPct:    pctVal,
		ContextTokens: max(0, tokens),
		ContextWindow: max(0, window),
		Model:         strings.TrimSpace(model),
		UpdatedAt:     now,
	}
	cursorContextCache.Lock()
	if len(cursorContextCache.m) >= 512 {
		var oldestK string
		var oldestAt int64
		for k, v := range cursorContextCache.m {
			if oldestK == "" || v.UpdatedAt < oldestAt {
				oldestK, oldestAt = k, v.UpdatedAt
			}
		}
		if oldestK != "" {
			delete(cursorContextCache.m, oldestK)
		}
	}
	cursorContextCache.m[raw] = rec
	cursorContextCache.Unlock()
	if hasPct || rec.Model != "" {
		in := slSaved{SessionID: raw, Model: rec.Model, UpdatedAt: float64(now) / 1000}
		if hasPct {
			v := pctVal
			in.ContextUsed = &v
		}
		recordStatuslineSession(stateDir(), in)
	}
}

func lookupCursorContextStats(raw string) (cursorHookContext, bool) {
	if raw == "" {
		return cursorHookContext{}, false
	}
	cursorContextCache.Lock()
	rec, ok := cursorContextCache.m[raw]
	cursorContextCache.Unlock()
	return rec, ok
}

func recordCursorLiveActivity(raw string, act cursorHookActivity) {
	if raw == "" || claudeOwnsID(raw) {
		return
	}
	if act.At == 0 {
		act.At = time.Now().UnixMilli()
	}
	cursorLiveActivity.Lock()
	if len(cursorLiveActivity.m) >= 512 {
		var oldestK string
		var oldestAt int64
		for k, v := range cursorLiveActivity.m {
			if oldestK == "" || v.At < oldestAt {
				oldestK, oldestAt = k, v.At
			}
		}
		if oldestK != "" {
			delete(cursorLiveActivity.m, oldestK)
		}
	}
	cursorLiveActivity.m[raw] = act
	cursorLiveActivity.Unlock()
}

func lookupCursorLiveActivity(raw string) (cursorHookActivity, bool) {
	if raw == "" {
		return cursorHookActivity{}, false
	}
	cursorLiveActivity.Lock()
	act, ok := cursorLiveActivity.m[raw]
	cursorLiveActivity.Unlock()
	return act, ok
}

func cursorEventTokens(p cursorEventPayload) (inTok, outTok, cacheRead, cacheWrite int64) {
	inTok, outTok, cacheRead, cacheWrite = p.InputTokens, p.OutputTokens, p.CacheReadTokens, p.CacheWriteTokens
	if p.Usage != nil {
		if inTok == 0 {
			inTok = p.Usage.InputTokens
		}
		if outTok == 0 {
			outTok = p.Usage.OutputTokens
		}
		if cacheRead == 0 {
			cacheRead = p.Usage.CacheReadTokens
		}
		if cacheWrite == 0 {
			cacheWrite = p.Usage.CacheWriteTokens
		}
	}
	return inTok, outTok, cacheRead, cacheWrite
}

// handleCursorEvent records a Cursor lifecycle or observation hook at once; subagentStop may return a follow-up message.
func (s *ApprovalStore) handleCursorEvent(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	var p cursorEventPayload
	if json.Unmarshal(b, &p) != nil {
		writeJSON(w, map[string]any{})
		return
	}
	p.hookPayload = cursorBase(p.hookPayload)
	raw := firstOf(p.SessionID, p.ComposerID, p.ComposerIDCamel)
	if raw != "" {
		p.SessionID = raw
		noteCursorHookPid(raw, r.URL.Query().Get("ppid"))
	}

	if ev, ok := cursorEvents[p.HookEventName]; ok {
		if p.HookEventName == "beforeSubmitPrompt" && raw != "" && !claudeOwnsID(raw) && p.ParentAgentID == "" && p.SubagentID == "" {
			recordCursorLivePrompt(raw, p.GenerationID, p.Prompt, countCursorHookImages(p.Attachments), time.Now().UnixMilli())
		}
		if store != nil {
			cursorLifecycle(store, ev, p.hookPayload)
		}
		if p.HookEventName == "stop" && raw != "" && !claudeOwnsID(raw) {
			markCursorLivePromptSettled(raw, p.GenerationID)
		} else if p.HookEventName == "sessionEnd" && raw != "" && !claudeOwnsID(raw) {
			clearCursorLivePrompt(raw)
		}
		if p.HookEventName == "subagentStop" {
			subID := p.SubagentID
			if subID == "" {
				subID = firstOf(p.ComposerID, p.ComposerIDCamel, p.ConversationID, p.SessionID)
			}
			if subID != "" && !claudeOwnsID(subID) {
				if msg := cursorTake(subID); msg != "" {
					cursorClearStopped(subID)
					publishCursorChat(subID)
					if p.ParentAgentID != "" {
						publishCursorChat(p.ParentAgentID)
					}
					writeJSON(w, map[string]any{"followup_message": msg})
					return
				}
			}
		}
		writeJSON(w, map[string]any{})
		return
	}

	if raw != "" && !claudeOwnsID(raw) {
		switch p.HookEventName {
		case "preCompact":
			handleCursorPreCompact(store, raw, p)
		case "afterAgentResponse":
			handleCursorAfterAgentResponse(store, raw, p)
		case "afterAgentThought":
			handleCursorAfterAgentThought(store, raw, p)
		case "workspaceOpen":
			handleCursorWorkspaceOpen(store, raw, p)
		case "postToolUse", "postToolUseFailure", "afterFileEdit", "afterShellExecution", "afterMCPExecution":
			handleCursorObservationEvent(store, raw, p)
		}
	}
	writeJSON(w, map[string]any{})
}

func handleCursorAfterAgentThought(st *Store, raw string, p cursorEventPayload) {
	thought := strings.TrimSpace(firstOf(p.Text, p.Message, p.Response))
	detail := clipString(thought, 400)
	recordCursorLiveActivity(raw, cursorHookActivity{Event: "afterAgentThought", Text: detail})
	if st != nil {
		st.Upsert(UpsertInput{
			Tool:                       ToolCursor,
			SessionID:                  raw,
			Cwd:                        p.Cwd,
			HasCwd:                     p.Cwd != "",
			State:                      StateRunning,
			HasState:                   true,
			PreserveAwaitingPermission: true,
			PreserveCompleted:          true,
			EventKind:                  "AfterAgentThought",
			EventText:                  detail,
		})
		st.Touch(sid(ToolCursor, raw))
	}
	publishCursorChat(raw)
}

func handleCursorWorkspaceOpen(st *Store, raw string, p cursorEventPayload) {
	dir := p.Cwd
	if dir == "" && len(p.WorkspaceRoots) > 0 {
		dir = p.WorkspaceRoots[0]
	}
	recordCursorLiveActivity(raw, cursorHookActivity{Event: "workspaceOpen", FilePath: dir, Text: dir})
	if st != nil && dir != "" {
		st.Upsert(UpsertInput{
			Tool:      ToolCursor,
			SessionID: raw,
			Cwd:       dir,
			HasCwd:    true,
			EventKind: "WorkspaceOpen",
			EventText: dir,
		})
	}
	publishV3("cursor-workspace", sid(ToolCursor, raw), map[string]any{
		"sessionId":      raw,
		"cwd":            dir,
		"workspaceRoots": p.WorkspaceRoots,
	})
}

func handleCursorPreCompact(st *Store, raw string, p cursorEventPayload) {
	if p.ContextUsagePercent == nil && p.ContextTokens <= 0 && p.ContextWindowSize <= 0 {
		return
	}
	model := firstOf(p.Model, p.ModelID)
	recordCursorContextStats(raw, p.ContextUsagePercent, p.ContextTokens, p.ContextWindowSize, model)
	pct := 0.0
	if p.ContextUsagePercent != nil {
		pct = *p.ContextUsagePercent
	} else if p.ContextTokens > 0 && p.ContextWindowSize > 0 {
		pct = float64(p.ContextTokens) * 100 / float64(p.ContextWindowSize)
	}
	summary := fmt.Sprintf("%.1f%% (%d/%d)", pct, p.ContextTokens, p.ContextWindowSize)
	recordCursorLiveActivity(raw, cursorHookActivity{Event: "preCompact", Text: summary})
	if st != nil && st.Get(sid(ToolCursor, raw)) != nil {
		in := UpsertInput{
			Tool:      ToolCursor,
			SessionID: raw,
			EventKind: "PreCompact",
			EventText: summary,
		}
		if model != "" {
			in.Model, in.HasModel = model, true
		}
		st.Upsert(in)
	}
	publishCursorChat(raw)
}

func handleCursorAfterAgentResponse(st *Store, raw string, p cursorEventPayload) {
	text := strings.TrimSpace(firstOf(p.Text, p.Response, p.Message))
	model := firstOf(p.Model, p.ModelID)
	inTok, outTok, cacheRead, cacheWrite := cursorEventTokens(p)
	recordCursorLiveActivity(raw, cursorHookActivity{Event: "afterAgentResponse", Text: clipString(text, 400)})
	if st != nil {
		upsertCursorUsage(st, raw, model, inTok, outTok, cacheRead, cacheWrite)
		in := UpsertInput{
			Tool:      ToolCursor,
			SessionID: raw,
			Cwd:       p.Cwd,
			HasCwd:    p.Cwd != "",
			EventKind: "AfterAgentResponse",
			EventText: clipString(text, 400),
		}
		if text != "" {
			in.Message, in.HasMessage = clipString(text, 400), true
		}
		if model != "" {
			in.Model, in.HasModel = model, true
		}
		st.Upsert(in)
		st.Touch(sid(ToolCursor, raw))
	}
	publishCursorChat(raw)
}

func handleCursorObservationEvent(st *Store, raw string, p cursorEventPayload) {
	toolName, toolIn := cursorToolOf(p.ToolName, p.ToolInput)
	filePath := firstOf(p.FilePath, p.Path, str(toolIn["file_path"]), str(toolIn["path"]))
	kind := "PostToolUse"
	detail := firstOf(toolName, filePath)
	var toolDelta map[string]int
	switch p.HookEventName {
	case "postToolUseFailure":
		kind = "PostToolUseFailure"
		errTxt := strings.TrimSpace(firstOf(p.Error, p.ErrorMessage))
		if toolName != "" && errTxt != "" {
			detail = toolName + ": " + errTxt
		} else {
			detail = firstOf(errTxt, toolName, filePath)
		}
	case "afterFileEdit":
		kind = "AfterFileEdit"
		detail = firstOf(filePath, toolName)
		if toolName == "" {
			toolName = "Edit"
		}
	case "afterShellExecution":
		kind = "AfterShellExecution"
		toolName = "Bash"
		detail = firstOf(p.Command, toolName)
		toolDelta = map[string]int{"Bash": 1}
	case "afterMCPExecution":
		kind = "AfterMCPExecution"
		if p.MCPServer != "" && p.ToolName != "" {
			toolName = "mcp__" + p.MCPServer + "__" + p.ToolName
		}
		detail = firstOf(toolName, p.Command)
		if toolName != "" {
			toolDelta = map[string]int{toolName: 1}
		}
	default:
		if toolName != "" && filePath != "" {
			detail = toolName + " " + filePath
		}
		if toolName != "" {
			toolDelta = map[string]int{toolName: 1}
		}
	}
	detail = clipString(strings.TrimSpace(detail), 400)
	recordCursorLiveActivity(raw, cursorHookActivity{
		Event:    p.HookEventName,
		Tool:     toolName,
		FilePath: filePath,
		Text:     detail,
	})
	if st != nil {
		st.Upsert(UpsertInput{
			Tool:                       ToolCursor,
			SessionID:                  raw,
			Cwd:                        p.Cwd,
			HasCwd:                     p.Cwd != "",
			State:                      StateRunning,
			HasState:                   true,
			PreserveAwaitingPermission: true,
			PreserveCompleted:          true,
			EventKind:                  kind,
			EventText:                  detail,
			ToolUsageDelta:             toolDelta,
		})
	}
	publishCursorChat(raw)
}

func cursorLifecycle(st *Store, ev string, p hookPayload) {
	if p.SessionID == "" || claudeOwnsID(p.SessionID) {
		return
	}
	adoptCursorPane(p.SessionID)
	if p.SubagentID != "" && p.ParentAgentID != "" {
		cursorRecordSub(cursorSub{
			ID: p.SubagentID, Parent: p.ParentAgentID, Type: p.SubagentType,
			ToolCallID: p.ParentToolCallID, Started: time.Now().UnixMilli(),
		})
	} else if p.ParentAgentID != "" && p.ParentAgentID != p.SessionID {
		cursorRecordSub(cursorSub{
			ID: p.SessionID, Parent: p.ParentAgentID, Type: p.SubagentType,
			ToolCallID: p.ParentToolCallID, Started: time.Now().UnixMilli(),
		})
	}
	tp := p.TranscriptPath
	if ev != "Stop" && !cursorFromCLI(p.CursorVersion) {
		if cursorHostHasSession(p.SessionID) {
			tp = cursorHostPrefix + p.SessionID
		} else if cursorDesktopHasChat(p.SessionID) {
			tp = cursorDeskPrefix + p.SessionID
		}
	}
	if ev != "Stop" && ev != "SessionEnd" && cursorClearStopped(p.SessionID) {
		publishCursorChat(p.SessionID)
		publishV3("needs-you", "", nil)
	}
	switch ev {
	case "Stop":
		st.SetState(ToolCursor, p.SessionID, StateIdle, "")
	case "PreToolUse":
		handleHook(st, ToolCursor, ClaudeHookPayload{SessionID: p.SessionID, Cwd: p.Cwd, TranscriptPath: tp,
			HookEventName: ev, ToolName: firstOf(p.SubagentType, "Task")})
	default:
		handleHook(st, ToolCursor, ClaudeHookPayload{SessionID: p.SessionID, Cwd: p.Cwd, TranscriptPath: tp,
			HookEventName: ev, Reason: p.Reason})
	}
	upsertCursorUsage(st, p.SessionID, p.Model, p.InputTokens, p.OutputTokens, p.CacheReadTokens, p.CacheWriteTokens)
	if p.ParentAgentID != "" {
		publishCursorChat(p.ParentAgentID)
	}
	if approvalStore != nil {
		approvalStore.terminalEvent(ToolCursor, p.SessionID, ev, "")
	}
}
