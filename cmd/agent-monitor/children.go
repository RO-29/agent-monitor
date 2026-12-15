package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Children of a watched session: Claude and Codex subagents, agents started by a shell command, talk_to_agent targets.

// SessionChild is one row of GET /api/session/{id}/children.
type SessionChild struct {
	Key           string  `json:"key"`  // stable within the parent: tool call id or child session id
	Kind          string  `json:"kind"` // subagent | agent | talk
	Agent         string  `json:"agent"`
	SessionID     string  `json:"sessionId,omitempty"` // child store id when it has its own thread
	AgentID       string  `json:"agentId,omitempty"`   // claude subagent id; its transcript is served by /children/{agentId}/items
	ParentAgentID string  `json:"parentAgentId,omitempty"`
	ToolUseID     string  `json:"toolUseId,omitempty"`
	ParentItemID  string  `json:"parentItemId,omitempty"`
	ParentRunID   string  `json:"parentRunId,omitempty"`
	ParentMsgID   string  `json:"parentMessageId,omitempty"`
	ParentPrompt  string  `json:"parentPrompt,omitempty"`
	By            string  `json:"by,omitempty"` // "user" for a ! command
	Name          string  `json:"name,omitempty"`
	SubagentType  string  `json:"subagentType,omitempty"`
	Description   string  `json:"description,omitempty"`
	Prompt        string  `json:"prompt,omitempty"`
	Command       string  `json:"command,omitempty"`
	Cwd           string  `json:"cwd,omitempty"`
	Model         string  `json:"model,omitempty"`
	Pane          string  `json:"pane,omitempty"`
	HostID        string  `json:"hostId,omitempty"`
	Status        string  `json:"status"` // running | completed | failed | killed | stopped
	Background    bool    `json:"background,omitempty"`
	StartedAt     int64   `json:"startedAt"`
	EndedAt       int64   `json:"endedAt,omitempty"`
	InTokens      int64   `json:"inTokens,omitempty"`
	OutTokens     int64   `json:"outTokens,omitempty"`
	CostUSD       float64 `json:"costUsd,omitempty"`
	LinkBasis     string  `json:"linkBasis"`
	HasTranscript bool    `json:"hasTranscript,omitempty"`
}

// SessionChildren is the GET /api/session/{id}/children answer.
type SessionChildren struct {
	ID       string          `json:"id"`
	Agent    Tool            `json:"agent"`
	Pane     string          `json:"pane,omitempty"`
	HostID   string          `json:"hostId,omitempty"`
	Count    int             `json:"count"`
	Children []*SessionChild `json:"children"`
}

var (
	reCmdHead     = `(?:^|&&|\|\||[;|(\n]|\$\()\s*(?:(?:command|exec|nohup|env|time|timeout\s+\S+|[A-Za-z_][A-Za-z0-9_]*=\S*)\s+)*(?:[~\w./-]*/)?`
	reFlags       = `(?:\s+-[-\w]+(?:[ =](?:"[^"]*"|'[^']*'|[^-\s]\S*))?)*`
	reCodexRun    = regexp.MustCompile(reCmdHead + `codex` + reFlags + `\s+(?:exec|e|review)(?:\s|$)`)
	reClaudeRun   = regexp.MustCompile(reCmdHead + `claude(?:\s+(?:"[^"]*"|'[^']*'|[^\s|;&]+))*?\s+(?:-p|--print)(?:\s|=|$)`)
	reDetach      = regexp.MustCompile(`(?:[^&]&\s*\)?\s*(?:;|\n|$))|\b(?:nohup|setsid)\s`)
	reHeredoc     = regexp.MustCompile(`<<-?\s*['"]?(\w+)['"]?`)
	reQuoted      = regexp.MustCompile(`"((?:[^"\\]|\\.){8,})"|'([^']{8,})'`)
	reNoteToolID  = regexp.MustCompile(`<tool-use-id>([^<]+)</tool-use-id>`)
	reNoteTaskID  = regexp.MustCompile(`<task-id>([^<]+)</task-id>`)
	reNoteStatus  = regexp.MustCompile(`<status>([^<]+)</status>`)
	bTaskNoteTag  = []byte("task-notification")
	bSubNote      = []byte("subagent_notification")
	bToolUseType  = []byte(`"tool_use"`)
	bNameAgent    = []byte(`"name":"Agent"`)
	bNameTask     = []byte(`"name":"Task"`)
	bNameBash     = []byte(`"name":"Bash"`)
	bTalkTool     = []byte(`talk_to_agent"`)
	bToolUseIDKey = []byte(`"tool_use_id":"`)
	bCwdKey       = []byte(`"cwd":"`)
)

const childLiveWindow = 5 * time.Minute

// stripHeredocs drops heredoc bodies, so a script or message that mentions an agent does not count as running it.
func stripHeredocs(cmd string) string {
	for i := 0; i < 8; i++ {
		loc := reHeredoc.FindStringSubmatchIndex(cmd)
		if loc == nil {
			return cmd
		}
		delim := cmd[loc[2]:loc[3]]
		nl := strings.IndexByte(cmd[loc[1]:], '\n')
		if nl < 0 {
			return cmd[:loc[0]]
		}
		body := cmd[loc[1]+nl+1:]
		end := len(body)
		for off := 0; off < len(body); {
			ln, _, _ := strings.Cut(body[off:], "\n")
			if strings.TrimSpace(ln) == delim {
				end = off + len(ln)
				break
			}
			off += len(ln) + 1
		}
		cmd = cmd[:loc[0]] + body[end:]
	}
	return cmd
}

// agentInCommand names the agent a shell command starts, or "".
func agentInCommand(cmd string) Tool {
	if !strings.Contains(cmd, "codex") && !strings.Contains(cmd, "claude") {
		return ""
	}
	cmd = stripHeredocs(cmd)
	switch {
	case reCodexRun.MatchString(cmd):
		return ToolCodex
	case reClaudeRun.MatchString(cmd):
		return ToolClaude
	}
	return ""
}

// commandPrompt is the first quoted argument after the agent's subcommand, when the prompt is inline.
func commandPrompt(cmd string, tool Tool) string {
	re := reCodexRun
	if tool == ToolClaude {
		re = reClaudeRun
	}
	cmd = stripHeredocs(cmd)
	loc := re.FindStringIndex(cmd)
	if loc == nil {
		return ""
	}
	rest := cmd[loc[1]-1:]
	m := reQuoted.FindStringSubmatchIndex(rest)
	if m == nil || strings.ContainsAny(rest[:m[0]], "|;&") {
		return ""
	}
	q := reQuoted.FindStringSubmatch(rest)
	return strings.ReplaceAll(firstOf(q[1], q[2]), `\"`, `"`)
}

type childCall struct {
	kind, callID, itemID, name, by string
	agent                          Tool
	off, ts, endTs                 int64
	desc, prompt, subType, cmd     string
	cwd, recipient, model          string
	bg, async, done, failed        bool
	agentID                        string // claude agentId or codex child thread id
}

type childNote struct {
	status  string
	ts      int64
	interim bool // the agent stopped to wait on its own background work and may resume
}

// childScan is the incremental parse of one parent transcript.
type childScan struct {
	mu      sync.Mutex
	path    string
	fi      os.FileInfo
	ix      *wIndex
	off     int64
	prompts map[int64]string
	tsOff   []int64 // turn starts that carry a timestamp, in file order
	tsVal   []int64 // the timestamp of each tsOff entry
	calls   []*childCall
	byID    map[string]*childCall
	notes   map[string]childNote // claude tool-use-id -> latest task notification
	subNote map[string]childNote // codex child thread id -> latest subagent notification
	cwd     string
	bang    *childCall
	refs    int       // requests holding the scan; guarded by childScans.mu
	lastUse time.Time // guarded by childScans.mu
}

const childScanMax = 64

var childScans = struct {
	mu sync.Mutex
	m  map[string]*childScan
}{m: map[string]*childScan{}}

// childScanFor returns the one scan of path; the caller must call release.
func childScanFor(path string) *childScan {
	childScans.mu.Lock()
	defer childScans.mu.Unlock()
	s := childScans.m[path]
	if s == nil {
		if len(childScans.m) >= childScanMax {
			var old *childScan
			for _, v := range childScans.m {
				if v.refs == 0 && (old == nil || v.lastUse.Before(old.lastUse)) {
					old = v
				}
			}
			if old != nil {
				delete(childScans.m, old.path)
			}
		}
		s = &childScan{path: path}
		childScans.m[path] = s
	}
	s.refs++
	s.lastUse = time.Now()
	return s
}

func (s *childScan) release() {
	childScans.mu.Lock()
	s.refs--
	childScans.mu.Unlock()
}

func (s *childScan) reset() {
	s.fi, s.ix, s.off, s.cwd, s.bang = nil, &wIndex{}, 0, "", nil
	s.prompts, s.byID = map[int64]string{}, map[string]*childCall{}
	s.notes, s.subNote = map[string]childNote{}, map[string]childNote{}
	s.calls, s.tsOff, s.tsVal = nil, nil, nil
}

// update reads what the transcript gained since the last call.
func (s *childScan) update(ref watchedRef) error {
	f, err := os.Open(ref.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if s.ix == nil || s.fi == nil || !os.SameFile(s.fi, st) || st.Size() < s.off || st.ModTime().Before(s.fi.ModTime()) {
		s.reset()
	}
	s.fi = st
	if s.cwd == "" {
		s.cwd = ref.Cwd
	}
	end, err := forEachLine(f, s.off, st.Size(), func(off int64, line []byte) {
		if len(line) == 0 {
			return
		}
		if s.ix.scanLine(ref.Tool, off, line) {
			var ts int64
			s.prompts[off], ts = turnPromptOf(ref.Tool, line)
			if ts > 0 {
				s.tsOff, s.tsVal = append(s.tsOff, off), append(s.tsVal, ts)
			}
		}
		if ref.Tool == ToolClaude {
			s.claudeLine(ref.ID, off, line)
		} else {
			s.codexLine(ref.ID, off, line)
		}
	})
	s.ix.off = end
	s.off = end
	return err
}

// turnPromptOf is the prompt and the timestamp of a turn start line.
func turnPromptOf(tool Tool, line []byte) (string, int64) {
	text, ts := "", int64(0)
	if tool == ToolClaude {
		if text, ts = claudePromptLine(line); text == "" {
			if lbl, wts, ok := claudeWakeupLine(line); ok {
				text, ts = lbl, wts
			} else if c, cts, ok := claudeSlashLine(line); ok {
				text, ts = c.line(), cts
			}
		}
	} else if text, ts = codexPromptLine(line); text == "" {
		if cmd, _, ok := codexUserShellLine(line); ok {
			text = "!" + cmd
		}
	}
	if ts == 0 {
		var j struct {
			Timestamp string `json:"timestamp"`
		}
		_ = json.Unmarshal(line, &j)
		ts = parseTimestamp(j.Timestamp)
	}
	return text, ts
}

// noteBlocks records each <task-notification> in text; the later notice of a task wins.
func (s *childScan) noteBlocks(text string, ts int64) {
	for _, blk := range strings.Split(text, "</task-notification>") {
		key := ""
		if m := reNoteToolID.FindStringSubmatch(blk); m != nil {
			key = strings.TrimSpace(m[1])
		} else if m := reNoteTaskID.FindStringSubmatch(blk); m != nil {
			key = noteTaskKey(m[1]) // a repeat notice names the task id only
		}
		if key == "" {
			continue
		}
		st := ""
		if sm := reNoteStatus.FindStringSubmatch(blk); sm != nil {
			st = strings.TrimSpace(sm[1])
		}
		s.notes[key] = childNote{status: st, ts: ts, interim: noticeInterim(blk)}
	}
}

func noteTaskKey(task string) string { return "task:" + strings.TrimSpace(task) }

// noteFor is the latest notice of a subagent, found by its tool-use id or its task id.
func (s *childScan) noteFor(toolUseID, agentID string) (childNote, bool) {
	a, okA := s.notes[toolUseID]
	b, okB := s.notes[noteTaskKey(agentID)]
	switch {
	case okA && okB && b.ts >= a.ts:
		return b, true
	case okA:
		return a, true
	}
	return b, okB && agentID != ""
}

// noticeInterim: the agent stopped with background work of its own still running, so the notice is not its end.
func noticeInterim(notice string) bool {
	return strings.Contains(notice, "stopped with background work of its own still running")
}

func (s *childScan) add(c *childCall) {
	if c.callID != "" {
		if _, dup := s.byID[c.callID]; dup {
			return
		}
		s.byID[c.callID] = c
	}
	s.calls = append(s.calls, c)
}

// ── claude parent ──

func (s *childScan) claudeLine(thread string, off int64, line []byte) {
	kind := claudeRecordKind(line)
	hasUse := kind == claudeKindAsst && bytes.Contains(line, bToolUseType) && (bytes.Contains(line, bNameAgent) || bytes.Contains(line, bNameTask) ||
		bytes.Contains(line, bNameBash) || bytes.Contains(line, bTalkTool))
	hasRes := kind == claudeKindUser && bytes.Contains(line, bToolResult)
	hasNote := (kind == claudeKindOther || (kind == claudeKindUser && !hasRes)) && bytes.Contains(line, bTaskNoteTag)
	hasBang := kind == claudeKindUser && !hasRes && (bytes.Contains(line, bBashInput) || bytes.Contains(line, bBashOut))
	if !hasUse && !hasNote && !hasBang && !(hasRes && s.knownResult(line)) {
		if kind != claudeKindOther {
			if cwd := quickCwdMeta(line); cwd != "" {
				s.cwd = cwd
			}
		}
		return
	}
	var j struct {
		wClaudeLine
		Operation     string          `json:"operation"`
		ToolUseResult json.RawMessage `json:"toolUseResult"`
	}
	if json.Unmarshal(line, &j) != nil {
		return
	}
	if j.Cwd != "" {
		s.cwd = j.Cwd
	}
	ts := parseTimestamp(j.Timestamp)
	if hasNote && !j.IsSidechain {
		// A repeat notice of a task is logged only as a queue entry or an attachment, not as a user line.
		switch {
		case j.Type == "queue-operation" && j.Operation == "enqueue":
			s.noteBlocks(j.Content, ts)
		case j.Type == "attachment" && j.Attachment != nil && j.Attachment.Type == "queued_command":
			var prompt string
			if json.Unmarshal(j.Attachment.Prompt, &prompt) == nil {
				s.noteBlocks(prompt, ts)
			}
		}
	}
	if j.IsSidechain || j.Message == nil {
		return
	}
	if j.Type == "user" && (hasNote || hasBang) && !hasRes {
		text, _ := claudeUserText(j.Message.Content)
		if hasNote {
			s.noteBlocks(text, ts)
		}
		if hasBang && !j.IsMeta {
			cmd, in, out, hasOut := bangParts(text)
			if in {
				s.bang = nil
				if a := agentInCommand(cmd); a != "" {
					c := &childCall{kind: "agent", agent: a, by: "user", name: "!", itemID: fmt.Sprintf("%s@%d.0", thread, off), off: off, ts: ts, cmd: cmd, cwd: s.cwd}
					s.add(c)
					s.bang = c
				}
			}
			if hasOut && s.bang != nil {
				s.bang.done, s.bang.endTs = true, ts
				if reBgMoved.MatchString(out) {
					s.bang.done, s.bang.bg = false, true
				}
				s.bang = nil
			}
		}
		return
	}
	var parts []wClaudePart
	if len(j.Message.Content) == 0 || j.Message.Content[0] != '[' || json.Unmarshal(j.Message.Content, &parts) != nil {
		return
	}
	for _, p := range parts {
		switch {
		case j.Type == "assistant" && p.Type == "tool_use" && p.ID != "":
			s.claudeToolUse(thread, off, ts, p)
		case j.Type == "user" && p.Type == "tool_result":
			c := s.byID[p.ToolUseID]
			if c == nil {
				continue
			}
			c.done, c.endTs, c.failed = true, ts, p.IsError
			var r struct {
				Status  string `json:"status"`
				IsAsync bool   `json:"isAsync"`
				AgentID string `json:"agentId"`
			}
			if len(j.ToolUseResult) > 0 && j.ToolUseResult[0] == '{' && json.Unmarshal(j.ToolUseResult, &r) == nil {
				if r.AgentID != "" {
					c.agentID = r.AgentID
				}
				if r.IsAsync || r.Status == "async_launched" {
					c.async = true
				}
			}
			if c.kind == "agent" && !p.IsError {
				res := claudeResultText(p.Content)
				if strings.Contains(res, "running in background") || strings.Contains(res, "moved to the background (ID: ") {
					c.bg = true
				} else if mm := reExitCode.FindStringSubmatch(res[:min(len(res), 200)]); mm != nil && mm[1] != "0" {
					c.failed = true
				}
			}
		}
	}
}

// knownResult reports whether the line answers a tool call this scan tracks.
func (s *childScan) knownResult(line []byte) bool {
	for rest := line; ; {
		i := bytes.Index(rest, bToolUseIDKey)
		if i < 0 {
			return false
		}
		rest = rest[i+len(bToolUseIDKey):]
		if j := bytes.IndexByte(rest, '"'); j > 0 && s.byID[string(rest[:j])] != nil {
			return true
		}
	}
}

// quickCwdMeta checks head and tail metadata slices first so long tool outputs are not scanned for cwd.
func quickCwdMeta(line []byte) string {
	if len(line) <= 1024 {
		return quickCwd(line)
	}
	if cwd := quickCwd(line[:512]); cwd != "" {
		return cwd
	}
	return quickCwd(line[len(line)-512:])
}

// quickCwd reads the first "cwd" string of a Claude line without decoding the line; top-level cwd comes before message.
func quickCwd(line []byte) string {
	i := bytes.Index(line, bCwdKey)
	if i < 0 {
		return ""
	}
	rest := line[i+len(bCwdKey)-1:]
	esc := false
	for j := 1; j < len(rest); j++ {
		switch {
		case esc:
			esc = false
		case rest[j] == '\\':
			esc = true
		case rest[j] == '"':
			var v string
			if json.Unmarshal(rest[:j+1], &v) == nil {
				return v
			}
			return ""
		}
	}
	return ""
}

func (s *childScan) claudeToolUse(thread string, off, ts int64, p wClaudePart) {
	in := p.Input
	c := &childCall{callID: p.ID, itemID: thread + "/" + p.ID, name: p.Name, off: off, ts: ts, cwd: s.cwd}
	switch {
	case p.Name == "Agent" || p.Name == "Task":
		c.kind, c.agent = "subagent", ToolClaude
		c.desc, c.prompt, c.subType, c.model = claudeStr(in, "description"), claudeStr(in, "prompt"), claudeStr(in, "subagent_type"), claudeStr(in, "model")
		c.bg = in["run_in_background"] == true || in["run_in_background"] == "true"
	case p.Name == "Bash":
		cmd := shellCommandOf(in)
		a := agentInCommand(cmd)
		if a == "" {
			return
		}
		c.kind, c.agent, c.cmd, c.desc = "agent", a, cmd, claudeStr(in, "description")
		c.bg = in["run_in_background"] == true || reDetach.MatchString(stripHeredocs(cmd))
	case strings.HasSuffix(p.Name, "talk_to_agent"):
		c.kind, c.recipient, c.prompt = "talk", claudeStr(in, "recipient"), claudeStr(in, "message")
	default:
		return
	}
	s.add(c)
}

// ── codex parent ──

func (s *childScan) codexLine(thread string, off int64, line []byte) {
	var rec codexLineRec
	if json.Unmarshal(line, &rec) != nil || len(rec.Payload) == 0 || rec.Payload[0] != '{' || codexSkipTop[rec.Type] {
		return
	}
	var pl wCodexPayload
	if json.Unmarshal(rec.Payload, &pl) != nil {
		return
	}
	ts := parseTimestamp(rec.Timestamp)
	switch {
	case rec.Type == "turn_context" || rec.Type == "session_meta":
		if pl.Cwd != "" {
			s.cwd = pl.Cwd
		}
	case rec.Type == "response_item" && (pl.Type == "function_call" || pl.Type == "custom_tool_call"):
		s.codexCall(thread, off, ts, &pl)
	case rec.Type == "response_item" && (pl.Type == "function_call_output" || pl.Type == "custom_tool_call_output"):
		c := s.byID[pl.CallID]
		if c == nil {
			return
		}
		out := ""
		if len(pl.Output) > 0 && pl.Output[0] == '"' {
			_ = json.Unmarshal(pl.Output, &out)
		} else {
			out = codexFlattenContent(rawToAny(pl.Output))
		}
		if c.kind == "subagent" {
			var r struct {
				AgentID string `json:"agent_id"`
			}
			if json.Unmarshal([]byte(out), &r) == nil && r.AgentID != "" {
				c.agentID = r.AgentID
			} else {
				c.failed = true
			}
			c.done, c.endTs = true, ts
			return
		}
		if !c.done {
			c.done, c.endTs = true, ts
			var meta struct {
				Metadata struct {
					ExitCode *int `json:"exit_code"`
				} `json:"metadata"`
			}
			if json.Unmarshal([]byte(out), &meta) == nil && meta.Metadata.ExitCode != nil {
				c.failed = *meta.Metadata.ExitCode != 0
			} else if mm := reExitCode.FindStringSubmatch(out[:min(len(out), 200)]); mm != nil {
				c.failed = mm[1] != "0"
			}
		}
	case rec.Type == "event_msg" && pl.Type == "exec_command_end":
		if c := s.byID[pl.CallID]; c != nil {
			c.done, c.endTs = true, ts
			c.failed = pl.ExitCode != nil && *pl.ExitCode != 0
		}
	case rec.Type == "event_msg" && pl.Type == "item_completed" && pl.Item != nil && pl.Item.Type == "CommandExecution":
		ci := pl.Item
		cmd := codexCommandString(ci.Command)
		a := agentInCommand(cmd)
		if a == "" {
			return
		}
		start, end := pl.StartedAtMs, pl.CompletedAtMs
		if start == 0 {
			start = ts - ci.Duration.ms()
		}
		if end == 0 {
			end = ts
		}
		c := &childCall{kind: "agent", agent: a, callID: ci.ID, itemID: thread + "/" + ci.ID, name: "shell", off: off, ts: start, endTs: end, done: true,
			cmd: cmd, cwd: firstOf(strings.TrimPrefix(ci.Cwd, "file://"), s.cwd), failed: ci.ExitCode != nil && *ci.ExitCode != 0}
		if ci.Source == "user_shell" {
			c.by, c.name = "user", "!"
		}
		s.add(c)
	case rec.Type == "response_item" && pl.Type == "message" && pl.Role == "user" && bytes.Contains(line, bSubNote):
		s.codexSubNote(codexFlattenContent(rawToAny(pl.Content)), ts)
	}
}

func (s *childScan) codexCall(thread string, off, ts int64, pl *wCodexPayload) {
	args := pl.Input
	if args == "" && len(pl.Arguments) > 0 {
		if pl.Arguments[0] == '"' {
			_ = json.Unmarshal(pl.Arguments, &args)
		} else {
			args = string(pl.Arguments)
		}
	}
	var in map[string]any
	_ = json.Unmarshal([]byte(args), &in)
	if in == nil {
		in = map[string]any{}
	}
	c := &childCall{callID: pl.CallID, name: pl.Name, off: off, ts: ts, cwd: s.cwd}
	if pl.CallID != "" {
		c.itemID = thread + "/" + pl.CallID
	}
	switch {
	case pl.Name == "spawn_agent":
		c.kind, c.agent = "subagent", ToolCodex
		c.subType, c.prompt, c.model = claudeStr(in, "agent_type"), claudeStr(in, "message", "prompt"), claudeStr(in, "model")
	case codexShellTools[pl.Name]:
		cmd := shellCommandOf(in)
		a := agentInCommand(cmd)
		if a == "" {
			return
		}
		c.kind, c.agent, c.cmd, c.cwd = "agent", a, cmd, firstOf(claudeStr(in, "workdir"), s.cwd)
	case strings.HasSuffix(pl.Name, "talk_to_agent"):
		c.kind, c.recipient, c.prompt = "talk", claudeStr(in, "recipient"), claudeStr(in, "message")
	default:
		return
	}
	s.add(c)
}

// codexSubNote reads <subagent_notification>{"agent_path":..,"status":{"completed":..}}.
func (s *childScan) codexSubNote(text string, ts int64) {
	for _, blk := range strings.Split(text, "<subagent_notification>")[1:] {
		body, _, _ := strings.Cut(blk, "</subagent_notification>")
		var n struct {
			AgentPath string                     `json:"agent_path"`
			Status    map[string]json.RawMessage `json:"status"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(body)), &n) != nil || n.AgentPath == "" {
			continue
		}
		for k := range n.Status {
			s.subNote[filepath.Base(n.AgentPath)] = childNote{status: k, ts: ts}
		}
	}
}
func serveSessionChildren(w http.ResponseWriter, id string) {
	ref := resolveWatched(id)
	if !ref.Resolved {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no transcript for session"})
		return
	}
	emptyChildren := func() *SessionChildren {
		out := &SessionChildren{ID: ref.ID, Agent: ref.Tool, Children: []*SessionChild{}}
		out.Pane, out.HostID = paneOf(ref.ID)
		return out
	}
	if (ref.Path == "" && ref.Tool != ToolCursor) || (ref.Tool != ToolClaude && ref.Tool != ToolCodex && ref.Tool != ToolCursor) {
		writeJSON(w, emptyChildren())
		return
	}
	res, err := sessionChildren(ref)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSON(w, emptyChildren())
		return
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, res)
}

func serveSubagentItems(w http.ResponseWriter, r *http.Request, id, agentID string) {
	after := int64(-1)
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "after must be a byte offset"})
			return
		}
		after = n
	}
	ref := resolveWatched(id)
	if !ref.Resolved || ref.Path == "" {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no transcript for session"})
		return
	}
	res, err := subagentItems(ref, agentID, after)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no transcript for subagent"})
		return
	}
	writeJSON(w, res)
}

// childrenRoute serves {id}/children and {id}/children/{agentId}/items.
func childrenRoute(w http.ResponseWriter, r *http.Request, path string) bool {
	if id, ok := strings.CutSuffix(path, "/children"); ok {
		serveSessionChildren(w, id)
		return true
	}
	i := strings.LastIndex(path, "/children/")
	if i < 0 || !strings.HasSuffix(path, "/items") {
		return false
	}
	agentID := strings.TrimSuffix(path[i+len("/children/"):], "/items")
	serveSubagentItems(w, r, path[:i], agentID)
	return true
}
