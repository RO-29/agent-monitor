package main

import (
	"bytes"
	"encoding/json"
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

// cursorOutWriter adds preToolUse "decision" and "reason" keys and preserves updated_input and additional_context.
type cursorOutWriter struct{ http.ResponseWriter }

func (w cursorOutWriter) Write(b []byte) (int, error) {
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m["permission"] == nil {
		return w.ResponseWriter.Write(b)
	}
	if perm := str(m["permission"]); perm == "allow" || perm == "deny" {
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

// The Cursor hooks agent-monitor wires. Shell and MCP calls use their own hooks, so preToolUse matches the other tools.
var cursorHookEventList = []string{"beforeShellExecution", "beforeMCPExecution", "preToolUse", "stop",
	"sessionStart", "sessionEnd", "beforeSubmitPrompt", "subagentStart", "subagentStop"}

const cursorPreToolMatcher = "Write|Edit|StrReplace|SearchReplace|Delete|Read|WebFetch|WebSearch|Task|EditNotebook|ApplyPatch|AskQuestion|SwitchMode|CreatePlan|ComputerUse|GenerateImage|CallMcpTool"

// cursorEvents maps the lifecycle hooks onto the event names the session store reads.
var cursorEvents = map[string]string{"sessionStart": "SessionStart", "sessionEnd": "SessionEnd",
	"beforeSubmitPrompt": "UserPromptSubmit", "stop": "Stop", "subagentStart": "PreToolUse", "subagentStop": "SubagentStop"}

// handleCursorEvent records a Cursor lifecycle hook at once; the hook script prints the reply Cursor needs.
func (s *ApprovalStore) handleCursorEvent(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	var p hookPayload
	if json.Unmarshal(b, &p) == nil {
		if ev, ok := cursorEvents[p.HookEventName]; ok && store != nil {
			p = cursorBase(p)
			noteCursorHookPid(p.SessionID, r.URL.Query().Get("ppid"))
			cursorLifecycle(store, ev, p)
		}
	}
	writeJSON(w, map[string]any{})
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
	if ev != "Stop" && !cursorFromCLI(p.CursorVersion) && cursorDesktopHasChat(p.SessionID) {
		tp = cursorDeskPrefix + p.SessionID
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
