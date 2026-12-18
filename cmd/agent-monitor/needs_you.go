package main

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// NeedsYouItem is one thing that waits for the user; every surface draws this list and nothing else.
type NeedsYouItem struct {
	// Kind: "approval" (a hook request agent-monitor holds), "mcp" (an MCP permission prompt),
	// "question" (a question or plan form open in a terminal), "prompt" (a terminal permission prompt with no hook request),
	// "error" (a driven thread that stopped with an error; Dismiss settles it).
	Kind              string             `json:"kind"`
	Key               string             `json:"key"`
	SessionID         string             `json:"sessionId,omitempty"`
	ThreadID          string             `json:"threadId,omitempty"` // a driven thread for "error" items; the resumed thread for a Resume start menu
	Agent             string             `json:"agent,omitempty"`
	Cwd               string             `json:"cwd,omitempty"`
	Title             string             `json:"title,omitempty"`
	Subagent          string             `json:"subagent,omitempty"`
	SubagentSessionID string             `json:"subagentSessionId,omitempty"`
	QueueIndex        int                `json:"queueIndex,omitempty"`
	QueueTotal        int                `json:"queueTotal,omitempty"`
	At                int64              `json:"at"`
	Answerable        bool               `json:"answerable"`
	Why               string             `json:"why,omitempty"`
	Approval          *Approval          `json:"approval,omitempty"`
	MCP               *PermissionRequest `json:"mcp,omitempty"`
	Question          *TermQuestion      `json:"question,omitempty"`
	Message           string             `json:"message,omitempty"`   // a "prompt" item's text from the agent
	PromptKey         string             `json:"promptKey,omitempty"` // the open prompt's fingerprint; POST /api/session/prompt/{id} checks it
	Menu              *hostPrompt        `json:"menu,omitempty"`      // a "prompt" item's menu choices, answered with answer "option"
}

// needsYou builds the list: held approvals, MCP prompts, then waiting sessions with an open form or a terminal prompt.
// A session that only finished its turn is idle, not a request.
func needsYou() []NeedsYouItem {
	out := []NeedsYouItem{}
	held := map[string]bool{}
	if approvalStore != nil {
		for _, a := range approvalStore.list()["pending"].([]*Approval) {
			held[a.SessionID] = true
			out = append(out, NeedsYouItem{Kind: "approval", Key: a.ID, SessionID: a.SessionID, Agent: a.Agent, Cwd: a.Cwd,
				Title: sessionTitle(a.SessionID), At: a.CreatedAt, Answerable: true, Approval: a})
		}
	}
	cursorDaemonItems := needsYouCursorDaemon()
	for _, it := range cursorDaemonItems {
		if it.SessionID != "" {
			held[it.SessionID] = true
		}
	}
	if permStore != nil {
		for _, p := range permStore.List() {
			out = append(out, NeedsYouItem{Kind: "mcp", Key: "perm:" + p.ID, SessionID: p.SessionID, Cwd: p.Cwd,
				Title: sessionTitle(p.SessionID), At: p.CreatedAt, Answerable: true, MCP: p})
		}
	}
	cursorWaits := cursorWaiting(false)
	cursorCovered := map[string]bool{}
	for _, c := range cursorWaits {
		if c.ID != "" {
			cursorCovered[c.ID] = true
			cursorCovered[sid(ToolCursor, c.ID)] = true
		}
		if c.SubagentID != "" {
			cursorCovered[c.SubagentID] = true
			cursorCovered[sid(ToolCursor, c.SubagentID)] = true
		}
	}
	if store != nil {
		for _, s := range waitingSessions(store.All()) {
			if held[s.ID] || held[s.SessionID] || cursorCovered[s.ID] || cursorCovered[s.SessionID] || isCursorDesktopSession(s) || isClaudeDesktopSession(s.ID) {
				continue
			}
			if it, ok := needsYouSession(s); ok {
				out = append(out, it)
			}
		}
	}
	out = append(out, needsYouCursorWithWaits(held, cursorWaits)...)
	out = append(out, needsYouCursorStopped()...)
	out = append(out, needsYouClaudeDesktop(held)...)
	out = append(out, needsYouOpencodeWatched(held)...)
	out = append(out, needsYouCodexHooks()...)
	out = append(out, needsYouCodexBridge()...)
	out = append(out, cursorDaemonItems...)
	out = append(out, needsYouHosts()...)
	out = append(out, needsYouDrift()...)
	if orchMgr != nil && orchMgr.store != nil {
		if ths, _, err := orchMgr.store.Threads(); err == nil {
			out = append(out, needsYouErrors(ths)...)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })
	// Number multiple pending prompts/approvals in one chat in oldest-first FIFO order.
	sessTotal := map[string]int{}
	for _, it := range out {
		if it.SessionID != "" && (it.Kind == "approval" || it.Kind == "prompt" || it.Kind == "question" || it.Kind == "mcp") {
			sessTotal[it.SessionID]++
		}
	}
	sessIdx := map[string]int{}
	for i := range out {
		it := &out[i]
		if it.SessionID != "" && sessTotal[it.SessionID] > 1 && (it.Kind == "approval" || it.Kind == "prompt" || it.Kind == "question" || it.Kind == "mcp") {
			sessIdx[it.SessionID]++
			it.QueueIndex = sessIdx[it.SessionID]
			it.QueueTotal = sessTotal[it.SessionID]
		}
	}
	return out
}

func needsYouSession(s *Session) (NeedsYouItem, bool) {
	if isCursorDesktopSession(s) || isClaudeDesktopSession(s.ID) {
		return NeedsYouItem{}, false
	}
	base := NeedsYouItem{SessionID: s.ID, Agent: string(s.Tool), Cwd: s.Cwd, Title: firstOf(s.Title, firstLine(s.FirstMessage)), At: s.LastActivityAt}
	if s.Tool == ToolClaude || s.Tool == ToolCodex || s.Tool == ToolCursor || s.Tool == ToolCursorAgent {
		if q := cachedTermQuestion(s); q != nil && q.Pending && !q.Held && q.SentAt == 0 && (len(q.Questions) > 0 || q.Tool == "ExitPlanMode") {
			it := base
			it.Kind, it.Key, it.Question = "question", "tq:"+s.ID+":"+q.ToolUseID, q
			it.Answerable, it.Why = q.OnScreen && q.Sendable, q.Why
			if q.AskedAt > 0 {
				it.At = q.AskedAt
			}
			return it, true
		}
	}
	if s.State != StateAwaitingPermission {
		return NeedsYouItem{}, false // the turn ended: idle, not a request
	}
	it := base
	it.Kind, it.Key, it.Message = "prompt", "tp:"+s.ID, firstOf(s.PermissionMessage, s.LastMessage)
	pane := watchedPane(s.ID)
	it.Answerable = pane.Sendable
	if !it.Answerable {
		it.Why = "agent-monitor cannot reach this terminal. Answer it in the terminal on the Mac, or dismiss this card if it is already answered."
	} else if scr, err := targetCapture(pane.Target(), 0, true); err == nil {
		// Check Claude permission options before generic menu detection so numbered Yes/No cards keep direct digits.
		if claudePermOptions(scr) != nil {
			it.PromptKey = promptKey(scr)
		} else if m := screenMenu(scr); m != nil {
			m.Agent = string(s.Tool)
			it.Menu = m
			it.PromptKey = promptKey(scr)
		} else if promptAnswerKeys(scr, "yes") != nil {
			it.PromptKey = promptKey(scr)
		}
	}
	if it.Answerable && it.PromptKey == "" {
		it.Answerable, it.Why = false, "agent-monitor cannot read this prompt; answer it in the terminal"
	}
	return it, true
}

// needsYouErrors lists driven threads the server groups as "need" because they failed.
func needsYouErrors(ths []OThread) []NeedsYouItem {
	var out []NeedsYouItem
	for _, th := range ths {
		if th.Status != "error" || th.Group != "need" {
			continue
		}
		out = append(out, NeedsYouItem{Kind: "error", Key: "err:" + th.ID, ThreadID: th.ID, Agent: th.Agent, Cwd: th.Cwd,
			Title: th.Title, At: th.UpdatedAt, Answerable: true, Message: firstOf(strings.TrimSpace(reANSI.ReplaceAllString(th.Error, "")), "the agent stopped with an error")})
	}
	return out
}

func sessionTitle(id string) string {
	if store == nil || id == "" {
		return ""
	}
	if s := store.Get(id); s != nil {
		return firstOf(s.Title, firstLine(s.FirstMessage))
	}
	return ""
}

// The transcript read behind a terminal question is cached until the file changes; the pane is read each time.
var tqCache = struct {
	mu sync.Mutex
	m  map[string]tqCached
}{m: map[string]tqCached{}}

type tqCached struct {
	stamp  string
	absent bool
	q      *TermQuestion // an open question, kept for tqFresh so several clients share one read
	at     time.Time
}

const tqFresh = time.Second

func cachedTermQuestion(s *Session) *TermQuestion {
	if s.Tool == ToolCursor || s.Tool == ToolCursorAgent {
		key := "screen:" + s.ID
		tqCache.mu.Lock()
		c, ok := tqCache.m[key]
		tqCache.mu.Unlock()
		if ok && time.Since(c.at) < tqFresh {
			return c.q
		}
		q, _, _, err := termQuestionFor(s.ID)
		if err != nil {
			q = nil
		}
		tqCache.mu.Lock()
		tqCache.m[key] = tqCached{absent: q == nil || !q.Pending, q: q, at: time.Now()}
		tqCache.mu.Unlock()
		return q
	}
	path := s.TranscriptPath
	if path == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	stamp := fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size())
	tqCache.mu.Lock()
	c, ok := tqCache.m[path]
	tqCache.mu.Unlock()
	if ok && c.stamp == stamp && c.absent {
		return nil // nothing open in this transcript, and it has not changed
	}
	if ok && c.stamp == stamp && c.q != nil && time.Since(c.at) < tqFresh {
		return c.q
	}
	q, _, _, err := termQuestionFor(s.ID)
	if err != nil {
		return nil
	}
	tqCache.mu.Lock()
	if len(tqCache.m) > 256 {
		for k := range tqCache.m {
			delete(tqCache.m, k)
			if len(tqCache.m) <= 128 {
				break
			}
		}
	}
	c = tqCached{stamp: stamp, absent: q == nil || !q.Pending}
	if !c.absent {
		c.q, c.at = q, time.Now()
	}
	tqCache.m[path] = c
	tqCache.mu.Unlock()
	return q
}

// GET /api/needs-you: {items, count}.
func registerNeedsYouRoutes(mux *http.ServeMux) {
	registerPromptAnswerRoute(mux)
	registerCursorExtRoutes(mux)
	registerCursorDeskAXRoutes(mux)
	registerClaudeDeskRoutes(mux)
	registerCursorSendRoutes(mux)
	registerPromptDriftRoute(mux)
	registerSessionLifecycleRoutes(mux)
	registerSessionOwnerRoutes(mux)
	registerPeerRoutes(mux)
	registerFleetRoutes(mux)
	mux.HandleFunc("GET /api/needs-you", func(w http.ResponseWriter, r *http.Request) {
		items := needsYou()
		writeJSON(w, map[string]any{"items": items, "count": len(items)})
	})
}

// needsYouHosts lists menus on session hosts that have no session yet (OpenCode never links one).
// The item's session id is "host:<id>", which the prompt answer route accepts.
func needsYouHosts() []NeedsYouItem {
	if hostRegistry == nil {
		return nil
	}
	var out []NeedsYouItem
	for _, h := range hostRegistry.List() {
		if h.AgentID != "" {
			hostResumes.Delete(h.HostID)
			continue
		}
		if recentlyAnswered(h.HostID) {
			continue
		}
		if hostMenuStale(&h) {
			continue
		}
		t := hostTargetPrefix + h.HostID
		scr, err := targetCapture(t, 0, true)
		if err != nil {
			continue
		}
		m := screenMenu(scr)
		key := promptKey(scr)
		if m == nil || key == "" {
			continue
		}
		m.Agent, m.Folder = hostAgentName(&h), h.Cwd
		out = append(out, NeedsYouItem{Kind: "prompt", Key: "hp:" + h.HostID, SessionID: t, Agent: m.Agent, Cwd: h.Cwd,
			Title: firstOf(m.Title, clipString(m.Text, 80), "A question in the terminal"), At: h.RegisteredAt, Answerable: true,
			Message: strings.TrimSpace(m.Title + "\n" + m.Text), PromptKey: key, Menu: m, ThreadID: resumedThread(h.HostID)})
	}
	return out
}

var resumeThreadOf = cachedThreadOf

// hostResumes maps a terminal started by Resume to the session it resumes, until the agent links.
var hostResumes sync.Map

// resumedThread is the thread a resumed terminal belongs to, so its start menu shows on that thread's page.
func resumedThread(hostID string) string {
	v, ok := hostResumes.Load(hostID)
	if !ok {
		// After a daemon restart the map is empty; the tmux start command still names the session.
		v = resumeFromPane(hostID)
		hostResumes.Store(hostID, v)
	}
	sid, _ := v.(string)
	if sid == "" {
		return ""
	}
	return firstOf(resumeThreadOf()[sid], sid)
}

var (
	reRunAgent  = regexp.MustCompile(`\brun '?(claude|codex)'?`)
	reResumeArg = regexp.MustCompile(`\bresume\b.*?'?([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})'?`)
)

// startingResumeFor is true while a Resume terminal for id runs and its agent has not linked yet.
func startingResumeFor(id string) bool {
	found := false
	hostResumes.Range(func(k, v any) bool {
		if v != id || hostRegistry == nil {
			return true
		}
		if h := hostRegistry.Get(k.(string)); h != nil && h.AgentID == "" {
			found = true
			return false
		}
		return true
	})
	return found
}

// resumeArg is "<agent>:<session>" for a start command that resumes a session, else "".
func resumeArg(cmd string) string {
	a, r := reRunAgent.FindStringSubmatch(cmd), reResumeArg.FindStringSubmatch(cmd)
	if a == nil || r == nil {
		return ""
	}
	return a[1] + ":" + strings.ToLower(r[1])
}

func resumeFromPane(hostID string) string {
	if hostRegistry == nil {
		return ""
	}
	h := hostRegistry.Get(hostID)
	if h == nil || h.TmuxPane == "" {
		return ""
	}
	panes, err := listPanesFn()
	if err != nil {
		return ""
	}
	for _, p := range panes {
		if p.PaneID == h.TmuxPane {
			return resumeArg(p.StartCommand)
		}
	}
	return ""
}

// hostMenuStale is true when the host's tmux pane is gone, or the host is over a day old and no live pane shows its screen.
func hostMenuStale(h *HostInfo) bool {
	if h.TmuxPane != "" {
		s, err := tmuxCaptureFn(h.TmuxPane, 0, true)
		return err != nil || strings.TrimSpace(s) == ""
	}
	return h.RegisteredAt > 0 && time.Since(time.UnixMilli(h.RegisteredAt)) > 24*time.Hour
}

func opencodeQuestionToTermQuestion(q opencodeHTTPQuestion) *TermQuestion {
	tq := &TermQuestion{
		Pending:   true,
		Tool:      "AskUserQuestion",
		ToolUseID: q.ID,
		Sendable:  true,
		OnScreen:  true,
	}
	for i, qi := range q.Questions {
		opts := make([]tqOption, 0, len(qi.Options))
		for _, o := range qi.Options {
			opts = append(opts, tqOption{Label: o.Label, Description: o.Description})
		}
		tq.Questions = append(tq.Questions, tqQuestion{
			ID:          fmt.Sprintf("q%d", i+1),
			Question:    qi.Question,
			Header:      qi.Header,
			MultiSelect: qi.Multiple,
			IsOther:     qi.Custom,
			Options:     opts,
		})
	}
	return tq
}

// needsYouOpencodeWatched exposes live OpenCode HTTP permissions and questions in needs-you.
func needsYouOpencodeWatched(held map[string]bool) []NeedsYouItem {
	var out []NeedsYouItem
	now := time.Now().UnixMilli()
	meta := func(rawSID string) (sessID, cwd, title string, at int64) {
		sessID = sid(ToolOpencode, rawSID)
		at = now
		if store != nil {
			if s := store.Get(sessID); s != nil {
				cwd = s.Cwd
				title = firstOf(s.Title, firstLine(s.FirstMessage))
				if s.LastActivityAt > 0 {
					at = s.LastActivityAt
				}
			}
		}
		return sessID, cwd, title, at
	}
	for _, p := range opencodeWatchedPendingPermissions("") {
		if p.ID == "" || p.SessionID == "" {
			continue
		}
		sessID, cwd, title, at := meta(p.SessionID)
		if held[sessID] || held[p.SessionID] {
			continue
		}
		msg := firstOf(strings.TrimSpace(p.Title), strings.TrimSpace(p.Permission), "OpenCode permission")
		if len(p.Patterns) > 0 {
			msg += ": " + strings.Join(p.Patterns, ", ")
		} else if p.Pattern != "" {
			msg += ": " + p.Pattern
		}
		key := "oc-perm:" + p.SessionID + ":" + p.ID
		out = append(out, NeedsYouItem{
			Kind:       "prompt",
			Key:        key,
			PromptKey:  key,
			SessionID:  sessID,
			Agent:      string(ToolOpencode),
			Cwd:        cwd,
			Title:      title,
			At:         at,
			Answerable: true,
			Message:    msg,
			Menu: &hostPrompt{
				Kind:  "permission",
				Agent: string(ToolOpencode),
				Title: firstOf(p.Permission, "Permission"),
				Text:  msg,
				Options: []hostPromptOption{
					{ID: "once", Label: "Allow once"},
					{ID: "always", Label: "Always allow"},
					{ID: "reject", Label: "Reject"},
				},
			},
		})
	}
	for _, q := range opencodeWatchedPendingQuestions("") {
		if q.ID == "" || q.SessionID == "" {
			continue
		}
		sessID, cwd, title, at := meta(q.SessionID)
		if held[sessID] || held[q.SessionID] {
			continue
		}
		key := "oc-q:" + q.SessionID + ":" + q.ID
		out = append(out, NeedsYouItem{
			Kind:       "question",
			Key:        key,
			PromptKey:  key,
			SessionID:  sessID,
			Agent:      string(ToolOpencode),
			Cwd:        cwd,
			Title:      title,
			At:         at,
			Answerable: true,
			Question:   opencodeQuestionToTermQuestion(q),
		})
	}
	return out
}
