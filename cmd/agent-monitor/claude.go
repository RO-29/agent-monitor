package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ClaudeHookPayload struct {
	SessionID        string          `json:"session_id"`
	TranscriptPath   string          `json:"transcript_path"`
	Cwd              string          `json:"cwd"`
	HookEventName    string          `json:"hook_event_name"`
	NotificationType string          `json:"notification_type"`
	Message          string          `json:"message"`
	ToolName         string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input,omitempty"`
	ToolUseID        string          `json:"tool_use_id,omitempty"`
	PermissionMode   string          `json:"permission_mode,omitempty"`
	AgentID          string          `json:"agent_id,omitempty"`
	AgentType        string          `json:"agent_type,omitempty"`
	CursorVersion    string          `json:"cursor_version,omitempty"`
	Reason           string          `json:"reason"`
	Source           string          `json:"source"` // SessionStart: startup, resume, clear or compact
}

var permissionRe = regexp.MustCompile(`(?i)permission|approve|allow|confirm`)

var (
	claudeTailMu          sync.Mutex
	claudeTails           = map[string]func(){} // sessionId -> closer
	claudeDeskSyncAt      atomic.Int64
	claudeDeskWatcherOnce sync.Once
)

func handleHook(s *Store, tool Tool, p ClaudeHookPayload) {
	if p.SessionID == "" || codexInternalCwd(tool, p.Cwd) {
		return
	}
	cwd := p.Cwd
	evt := p.HookEventName
	msg := p.Message
	if msg == "" {
		msg = p.Reason
	}

	base := UpsertInput{
		Tool: tool, SessionID: p.SessionID,
		Cwd: cwd, HasCwd: true,
	}
	if p.PermissionMode != "" {
		mode := normalizeClaudePermissionMode(p.PermissionMode)
		if mode == "" {
			mode = p.PermissionMode
		}
		base.Mode, base.HasMode = mode, true
	}
	// Persist the transcript path from every hook so /api/session/:id/full can read the JSONL.
	if p.TranscriptPath != "" {
		base.TranscriptPath, base.HasTranscript = p.TranscriptPath, true
		if tool == ToolClaude {
			learnClaudeDir(p.TranscriptPath)
		}
		WakeTail(p.TranscriptPath)
	}

	switch evt {
	case "SessionStart":
		markSessionEnded(sid(tool, p.SessionID), false)
		in := base
		in.State, in.HasState = StateRunning, true
		in.EventKind, in.EventText = evt, msg
		s.Upsert(in)
		if tool == ToolClaude {
			ensureClaudeTail(s, p.TranscriptPath, p.SessionID, cwd)
		}
		if p.Source == "" || p.Source == "startup" {
			go recordSessionBase(sid(tool, p.SessionID), cwd)
		}

	case "UserPromptSubmit", "PreToolUse", "PostToolUse":
		txt := p.ToolName
		if txt == "" {
			txt = msg
		}
		in := base
		in.State, in.HasState = StateRunning, true
		in.EventKind, in.EventText = evt, txt
		s.Upsert(in)
		if evt == "UserPromptSubmit" {
			wakeThreadPush()
		}

	case "Notification":
		isPerm := p.NotificationType == "permission_prompt" || p.NotificationType == "elicitation_dialog" || permissionRe.MatchString(msg)
		state := StateAwaitingInput
		if isPerm {
			state = StateAwaitingPermission
		}
		in := base
		in.State, in.HasState = state, true
		in.Message, in.HasMessage = msg, true
		if isPerm {
			in.PermissionMessage, in.HasPerm = msg, true
		}
		in.EventKind, in.EventText = evt, msg
		s.Upsert(in)

	case "Elicitation":
		txt := firstOf(msg, "Claude requested input")
		in := base
		in.State, in.HasState = StateAwaitingPermission, true
		in.Message, in.HasMessage = txt, true
		in.PermissionMessage, in.HasPerm = txt, true
		in.EventKind, in.EventText = evt, txt
		s.Upsert(in)

	case "ElicitationResult":
		in := base
		in.State, in.HasState = StateRunning, true
		in.EventKind, in.EventText = evt, msg
		s.Upsert(in)

	case "Stop":
		in := base
		in.State, in.HasState = StateAwaitingInput, true
		in.EventKind, in.EventText = evt, msg
		s.Upsert(in)
		if tool == ToolClaude && isClaudeDesktopSession(sid(tool, p.SessionID)) {
			drainClaudeDeskQueue(p.SessionID)
		}

	case "StopFailure":
		in := base
		in.State, in.HasState = StateAwaitingInput, true
		if msg != "" {
			in.Message, in.HasMessage = msg, true
		}
		in.EventKind, in.EventText = evt, msg
		s.Upsert(in)
		if tool == ToolClaude && isClaudeDesktopSession(sid(tool, p.SessionID)) {
			drainClaudeDeskQueue(p.SessionID)
		}

	case "SubagentStart", "SubagentStop", "PermissionDenied", "PostToolUseFailure":
		// Keep the parent session's state intact so awaiting-permission or idle states are not clobbered.
		in := base
		in.EventKind, in.EventText = evt, firstOf(p.ToolName, p.AgentType, msg)
		s.Upsert(in)

	case "SessionEnd":
		markSessionEnded(sid(tool, p.SessionID), true)
		s.SetState(tool, p.SessionID, StateCompleted, msg)

	default:
		kind := evt
		if kind == "" {
			kind = "event"
		}
		in := base
		in.State, in.HasState = StateRunning, true
		in.EventKind, in.EventText = kind, msg
		s.Upsert(in)
	}
	if tool == ToolClaude && evt != "SessionEnd" && p.TranscriptPath != "" && !claudeTailed(p.SessionID) {
		ensureClaudeTail(s, p.TranscriptPath, p.SessionID, cwd)
	}
}

// claudeLocalRecord is a transcript user line written by a ! command or a local slash command (/clear, /compact).
func claudeLocalRecord(line string) bool {
	for _, tag := range []string{`"content":"<bash-`, `"content":"<command-name>`, `"content":"<local-command`} {
		if strings.Contains(line, tag) {
			return true
		}
	}
	return false
}

const cliQueueStartupAge = 6 * time.Hour

func ensureClaudeTail(s *Store, transcriptPath, sessionID, cwd string) {
	if transcriptPath == "" {
		return
	}
	claudeTailMu.Lock()
	if _, ok := claudeTails[sessionID]; ok {
		claudeTailMu.Unlock()
		return
	}
	curCwd := cwd
	closer := TailFile(transcriptPath, func(line string) {
		var j map[string]any
		if err := json.Unmarshal([]byte(line), &j); err != nil {
			return
		}
		kind, _ := j["type"].(string)
		if kind == "" {
			kind = "event"
		}
		side, _ := j["isSidechain"].(bool)
		cwdFromLine := false
		if c, _ := j["cwd"].(string); c != "" && filepath.IsAbs(c) {
			if !side {
				curCwd = filepath.Clean(c)
				cwdFromLine = true
			} else if curCwd == "" {
				prev := s.Get(sid(ToolClaude, sessionID))
				if prev == nil || prev.Cwd == "" {
					curCwd = filepath.Clean(c)
					cwdFromLine = true
				}
			}
		}
		// Metadata and bookkeeping lines never change the state; content lines decide below.
		in := UpsertInput{
			Tool: ToolClaude, SessionID: sessionID,
		}
		if cwdFromLine {
			in.Cwd, in.HasCwd = curCwd, true
		} else if curCwd != "" {
			prev := s.Get(sid(ToolClaude, sessionID))
			if prev == nil || prev.Cwd == "" || (dirExists(curCwd) && !dirExists(prev.Cwd)) {
				in.Cwd, in.HasCwd = curCwd, true
			}
		}
		if ep, _ := j["entrypoint"].(string); ep != "" {
			in.Entrypoint, in.HasEntrypoint = ep, true
		}
		// Sidecar metadata records: title, permission mode. These live on their
		// own JSONL lines and don't change session state, so handle and return.
		switch kind {
		case "ai-title", "custom-title":
			t, _ := j["aiTitle"].(string)
			if kind == "custom-title" {
				t, _ = j["customTitle"].(string)
			}
			if t != "" {
				in.Title, in.HasTitle = t, true
				in.EventKind, in.EventText = kind, t
				s.Upsert(in)
			}
			return
		case "agent-name":
			if t := firstOf(str(j["agentName"]), str(j["name"]), str(j["title"])); t != "" {
				in.Title, in.HasTitle = t, true
				if prev := s.Get(sid(ToolClaude, sessionID)); prev != nil {
					in.LastActivityAtOverride = prev.LastActivityAt
				}
				in.EventKind, in.EventText = kind, t
				s.Upsert(in)
			}
			return
		case "system":
			sub, _ := j["subtype"].(string)
			switch sub {
			case "turn_duration", "stop_hook_summary", "informational", "compact_boundary", "away_summary", "":
				if prev := s.Get(sid(ToolClaude, sessionID)); prev != nil {
					if prev.State == StateCompleted || prev.State == StateAbandoned {
						return
					}
					in.LastActivityAtOverride = prev.LastActivityAt
				}
				in.EventKind, in.EventText = kind, sub
				s.Upsert(in)
				return
			}
		case "permission-mode":
			if m, _ := j["permissionMode"].(string); m != "" {
				in.Mode, in.HasMode = m, true
				in.EventKind, in.EventText = kind, m
				s.Upsert(in)
			}
			return
		case "last-prompt", "file-history-snapshot", "attachment", "cost-state", "repl-mode", "session-owner", "atis-latch",
			"api-request", "api-request-shape", "api-request-blob", "api-request-route", "mode", "environment", "model", "date", "instructions":
			// Bookkeeping written during or after exit must never refresh LastActivityAt or wake clients.
			if prev := s.Get(sid(ToolClaude, sessionID)); prev != nil {
				if prev.State == StateCompleted || prev.State == StateAbandoned {
					return
				}
				in.LastActivityAtOverride = prev.LastActivityAt
			}
			in.EventKind, in.EventText = kind, ""
			s.Upsert(in)
			return
		}

		// The CLI's queue count changes with queue records, and with user records that deliver one.
		if kind == "queue-operation" || kind == "user" {
			if prev := s.Get(sid(ToolClaude, sessionID)); kind == "queue-operation" || (prev != nil && prev.CLIQueued > 0) {
				in.CLIQueued, in.HasCLIQueued = cliQueuedCount(transcriptPath), true
			}
		}
		text, isToolResult, isUserText, isAssistantText := extractClaudeContent(j)
		if peerText, _, _, ok := claudePeerLine([]byte(line)); ok {
			text, isToolResult, isUserText, isAssistantText = peerText, false, true, false
		}
		// Keep waiting or explicitly ended states on delayed lines; still revive age-decayed sessions on real content.
		in.State, in.HasState = StateRunning, true
		if kind == "user" && claudeLocalRecord(line) {
			in.HasState = false // a ! command or a local slash command: no turn, and no Stop ever ends it
		} else if prev := s.Get(sid(ToolClaude, sessionID)); prev != nil {
			if (prev.State == StateAwaitingInput || prev.State == StateAwaitingPermission) && !(isUserText && !isToolResult) {
				in.HasState = false
			} else if (prev.State == StateCompleted || prev.State == StateAbandoned) &&
				(sessionEnded(sid(ToolClaude, sessionID)) || (!isUserText && !isAssistantText)) {
				in.HasState = false
				in.LastActivityAtOverride = prev.LastActivityAt
			}
		}
		if model, _ := getNested(j, "message", "model").(string); model != "" {
			in.Model, in.HasModel = model, true
		}
		if isUserText || isAssistantText {
			in.IncrementMsg = true
		}
		// Capture the first real user prompt as title fallback.
		if isUserText && !isToolResult {
			in.FirstMessage, in.HasFirst = clipString(text, 240), true
		}
		if text != "" {
			in.Message, in.HasMessage = text, true
		}
		in.EventKind, in.EventText = kind, text
		s.Upsert(in)
	})
	claudeTails[sessionID] = closer
	claudeTailMu.Unlock()
	// An old transcript holds no live queue; the tail counts again when the file grows.
	if st, err := os.Stat(transcriptPath); err != nil || time.Since(st.ModTime()) > cliQueueStartupAge {
		return
	}
	if prev := s.Get(sid(ToolClaude, sessionID)); prev != nil {
		if n := cliQueuedCount(transcriptPath); n > 0 {
			s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: sessionID, CLIQueued: n, HasCLIQueued: true, LastActivityAtOverride: prev.LastActivityAt})
		}
	}
}

// extractClaudeContent inspects a JSONL turn and returns:
//   - the user-facing text (first text part / tool name / tool result marker)
//   - isToolResult: turn is a tool_result (don't count as a user message)
//   - isUserText: turn has user role and at least one text part (real prompt)
//   - isAssistantText: turn has assistant role with text or tool_use
//
// The flags drive message counting and title fallback in the caller.
func extractClaudeContent(j map[string]any) (text string, isToolResult, isUserText, isAssistantText bool) {
	msg, ok := j["message"].(map[string]any)
	if !ok {
		return "", false, false, false
	}
	role, _ := msg["role"].(string)
	c := msg["content"]
	switch v := c.(type) {
	case string:
		text = v
		if role == "user" {
			isUserText = true
		}
		if role == "assistant" {
			isAssistantText = true
		}
	case []any:
		hasText := false
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			t, _ := pm["type"].(string)
			switch t {
			case "text":
				if s, _ := pm["text"].(string); s != "" && text == "" {
					text = s
				}
				hasText = true
			case "tool_use":
				if n, _ := pm["name"].(string); n != "" && text == "" {
					text = "→ " + n
				}
			case "tool_result":
				isToolResult = true
				if text == "" {
					text = "← tool_result"
				}
			}
		}
		if role == "user" && hasText && !isToolResult {
			isUserText = true
		}
		if role == "assistant" {
			isAssistantText = true
		}
	}
	return
}

// seedClaudeFromTranscript scans an existing JSONL once at startup and
// populates the Session with title, first prompt, model, mode, token totals,
// tool histogram, files touched, and bg-task count. Heavy on big transcripts
// (multi-MB) but only runs once per session at startup.
//
// fileModMs is the transcript's mtime; we anchor lastActivity there so the
// session doesn't appear "just now" simply because we got around to seeding it.
func seedClaudeFromTranscript(s *Store, path, sessionID, cwd string, state State, fileModMs int64) string {
	agg, err := seeds.claudeSeed(path)
	if err != nil {
		return cwd
	}
	effectiveCwd := firstOf(agg.Cwd, cwd)
	in := UpsertInput{
		Tool: ToolClaude, SessionID: sessionID,
		Cwd: effectiveCwd, HasCwd: effectiveCwd != "",
		State: state, HasState: true,
		EventKind: "seed", EventText: "seeded from " + filepathBase(path),
		TranscriptPath: path, HasTranscript: true,
		LastActivityAtOverride: fileModMs,
		// Anchor startedAt to the transcript's first record, not the seed time;
		// thread linking (/clear within 30 min) depends on real start times.
		StartedAtOverride: agg.FirstActivityMs,
	}
	if agg.Title != "" {
		in.Title, in.HasTitle = agg.Title, true
	}
	if agg.FirstMessage != "" {
		in.FirstMessage, in.HasFirst = agg.FirstMessage, true
	}
	if agg.Model != "" {
		in.Model, in.HasModel = agg.Model, true
	}
	if agg.Mode != "" {
		in.Mode, in.HasMode = agg.Mode, true
	}
	if agg.LastMessage != "" {
		in.Message, in.HasMessage = agg.LastMessage, true
	}
	tokens := agg.Tokens
	in.Tokens = &tokens
	in.ToolUsageDelta = agg.ToolUsage
	in.SubagentDelta = agg.Subagents
	in.FilesTouchedSet = len(agg.Files)
	in.HasFiles = true
	in.BgTasksSet = agg.BgTasks
	in.HasBgTasks = true
	in.MessageCountSet, in.HasMessageCount = agg.MessageCount, true
	setSpawns("claude:"+sessionID, agg.Spawns)
	setStartedWithClear("claude:"+sessionID, agg.StartedWithClear)
	s.Upsert(in)
	return effectiveCwd
}

func filepathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func getNested(m map[string]any, keys ...string) any {
	cur := any(m)
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

// startClaudeAdapter seeds sessions from recently-modified JSONL files so the
// dashboard shows long-running CC processes that started before the hook was
// installed.
func startClaudeAdapter(s *Store) {
	cutoff := time.Now().Add(-365 * 24 * time.Hour).UnixMilli()
	for _, root := range claudeProjectRoots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				scanClaudeProject(s, filepath.Join(root, e.Name()), e.Name(), cutoff, false)
			}
		}
	}
	syncClaudeDesktopSessions(s)
	if s != nil && s == store {
		claudeDeskWatcherOnce.Do(func() {
			go func() {
				for {
					time.Sleep(5 * time.Second)
					syncClaudeDesktopSessions(s)
				}
			}()
		})
	}
}

const claudeTailAge = 24 * time.Hour

// scanClaudeProject seeds transcripts of one project dir and tails recent ones; hooks attach resumed older ones.
func scanClaudeProject(s *Store, projectPath, enc string, cutoff int64, onlyNew bool) {
	if now, prev := time.Now().Unix(), claudeDeskSyncAt.Load(); now-prev >= 3 {
		if claudeDeskSyncAt.CompareAndSwap(prev, now) {
			syncClaudeDesktopSessions(s)
		}
	}
	files, err := os.ReadDir(projectPath)
	if err != nil {
		return
	}
	cwd := ""
	for _, f := range files {
		name := f.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		sessionID := strings.TrimSuffix(name, ".jsonl")
		if onlyNew && claudeTailed(sessionID) {
			continue
		}
		fp := filepath.Join(projectPath, name)
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().UnixMilli() < cutoff {
			continue
		}
		if cwd == "" {
			cwd = decodeClaudeProjectDir(enc)
		}
		age := time.Since(st.ModTime())
		state := ClassifyAge(age.Milliseconds())
		sessionCwd := seedClaudeFromTranscript(s, fp, sessionID, cwd, state, st.ModTime().UnixMilli())
		if age <= claudeTailAge {
			ensureClaudeTail(s, fp, sessionID, sessionCwd)
		}
	}
}

func claudeTailed(sessionID string) bool {
	claudeTailMu.Lock()
	defer claudeTailMu.Unlock()
	_, ok := claudeTails[sessionID]
	return ok
}

func decodeClaudeProjectDir(dir string) string {
	return decodePathFromDashEncoded(dir, true)
}
