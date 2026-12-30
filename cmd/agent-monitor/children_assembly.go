package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ── assembly ──

func sessionChildren(ref watchedRef) (*SessionChildren, error) {
	if ref.Tool == ToolCursor {
		return cursorChildren(ref), nil
	}
	s := childScanFor(ref.Path)
	defer s.release()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.update(ref); err != nil {
		return nil, err
	}
	out := &SessionChildren{ID: ref.ID, Agent: ref.Tool, Children: []*SessionChild{}}
	out.Pane, out.HostID = paneOf(ref.ID)
	now := time.Now().UnixMilli()
	used := map[string]bool{ref.ID: true}
	var agentDir string
	if ref.Tool == ToolClaude {
		agentDir = filepath.Join(filepath.Dir(ref.Path), strings.TrimSuffix(filepath.Base(ref.Path), ".jsonl"), "subagents")
	}
	metas := readSubagentMetas(agentDir)
	byToolUse := map[string]*subagentMeta{}
	for _, m := range metas {
		if m.ToolUseID != "" {
			byToolUse[m.ToolUseID] = m
		}
	}
	topByAgent := map[string]*SessionChild{}
	for _, c := range s.calls {
		ch := &SessionChild{Key: c.callID, Kind: c.kind, Agent: string(c.agent), ToolUseID: c.callID, ParentItemID: c.itemID, By: c.by, Name: c.name,
			SubagentType: c.subType, Description: c.desc, Prompt: clipString(strings.TrimSpace(c.prompt), 600), Command: clipString(c.cmd, 600),
			Cwd: c.cwd, Model: c.model, Background: c.bg, StartedAt: c.ts, EndedAt: c.endTs}
		if ch.Key == "" {
			ch.Key = c.itemID
		}
		s.setParent(ref.ID, ch, c.off)
		switch {
		case c.kind == "subagent" && c.agent == ToolClaude:
			m := byToolUse[c.callID]
			if m == nil && c.agentID != "" {
				m = metaForAgent(metas, c.agentID)
			}
			s.claudeSubagent(ch, c, m, now)
			if ch.AgentID != "" {
				topByAgent[ch.AgentID] = ch
			}
		case c.kind == "subagent":
			s.codexSubagent(ch, c, used, now)
		case c.kind == "agent":
			s.crossAgent(ref, ch, c, used, now)
		case c.kind == "talk":
			talkTarget(ch, c)
		}
		out.Children = append(out.Children, ch)
	}
	out.Children = append(out.Children, s.nestedSubagents(ref.ID, metas, topByAgent, now)...)
	if ref.Tool == ToolCodex {
		out.Children = append(out.Children, s.codexOrphans(ref, used, now)...)
	}
	out.Children = append(out.Children, paneChildren(ref, out.Pane, used)...)
	sort.SliceStable(out.Children, func(i, j int) bool { return out.Children[i].StartedAt < out.Children[j].StartedAt })
	out.Count = len(out.Children)
	return out, nil
}

// setParent fills the turn (run and user message) that holds the transcript offset.
func (s *childScan) setParent(thread string, ch *SessionChild, off int64) {
	starts := s.ix.starts
	k := sort.Search(len(starts), func(i int) bool { return starts[i] > off })
	if k == 0 {
		return
	}
	st := starts[k-1]
	ch.ParentRunID = fmt.Sprintf("%s@%d", thread, st)
	ch.ParentMsgID = fmt.Sprintf("%s@%d.0", thread, st)
	ch.ParentPrompt = clipString(firstLine(s.prompts[st]), 200)
}

// setParentByTs places a child with no tool call (an orphan) in the last turn that started at or before ts.
func (s *childScan) setParentByTs(thread string, ch *SessionChild, ts int64) {
	k := sort.Search(len(s.tsVal), func(i int) bool { return s.tsVal[i] > ts })
	if k > 0 {
		s.setParent(thread, ch, s.tsOff[k-1])
	}
}

func noteStatus(st string) string {
	switch strings.ToLower(st) {
	case "completed", "complete", "done", "finished", "success":
		return "completed"
	case "failed", "error", "errored":
		return "failed"
	case "killed", "stopped", "cancelled", "canceled", "interrupted", "shutdown":
		return "killed"
	case "running", "pending_init", "in_progress":
		return "running"
	}
	return ""
}

func (s *childScan) claudeSubagent(ch *SessionChild, c *childCall, m *subagentMeta, now int64) {
	ch.LinkBasis = "tool_use id"
	if c.agentID != "" {
		ch.AgentID = c.agentID
	}
	var st *subagentStats
	if m != nil {
		ch.AgentID = firstOf(ch.AgentID, m.AgentID)
		ch.SubagentType = firstOf(ch.SubagentType, m.AgentType)
		ch.Description = firstOf(ch.Description, m.Description)
		ch.LinkBasis = "tool_use id + subagent meta"
		st = subagentStatsFor(m.Path)
		ch.HasTranscript = st != nil
		if m.RequestShape == "background" {
			ch.Background = true
		}
	}
	if st != nil {
		ch.Model = firstOf(st.model, ch.Model, m.Model)
		ch.InTokens, ch.OutTokens = st.tok.Input+st.tok.CacheRead+st.tok.CacheCreate, st.tok.Output
		ch.CostUSD = estimateCost(ch.Model, st.tok)
		if st.firstTs > 0 && (ch.StartedAt == 0 || st.firstTs < ch.StartedAt) {
			ch.StartedAt = st.firstTs
		}
	}
	live := st != nil && now-st.mod < childLiveWindow.Milliseconds()
	n, hasNote := s.noteFor(c.callID, ch.AgentID)
	switch {
	case hasNote && n.interim && (live || now-n.ts < childLiveWindow.Milliseconds()):
		ch.Status, ch.EndedAt = "running", 0
	case hasNote && !n.interim && noteStatus(n.status) != "":
		ch.Status, ch.EndedAt = noteStatus(n.status), n.ts
		if live && st.lastTs > n.ts+2000 {
			ch.Status, ch.EndedAt = "running", 0
		}
	case c.done && c.failed:
		ch.Status, ch.EndedAt = "failed", c.endTs
	case c.done && !c.async && !ch.Background:
		ch.Status, ch.EndedAt = "completed", c.endTs
		if c.failed {
			ch.Status = "failed"
		}
	case m != nil && m.Finished:
		ch.Status = "completed"
		if st != nil {
			ch.EndedAt = st.lastTs
		}
	case live || (st == nil && !c.done && now-c.ts < childLiveWindow.Milliseconds()):
		ch.Status, ch.EndedAt = "running", 0
	default:
		ch.Status = "stopped"
		if st != nil {
			ch.EndedAt = st.lastTs
		}
	}
	if ch.Status != "running" && ch.EndedAt == 0 && st != nil {
		ch.EndedAt = st.lastTs
	}
}

// nestedSubagents lists subagents started by another subagent, and any whose call is not in the parent transcript.
func (s *childScan) nestedSubagents(thread string, metas []*subagentMeta, top map[string]*SessionChild, now int64) []*SessionChild {
	var out []*SessionChild
	calls := map[string]*nestedCall{}
	for _, m := range metas {
		if st := subagentStatsFor(m.Path); st != nil {
			for id, nc := range st.calls {
				cp := *nc // st is shared through subagentStatCache, so it stays read-only
				cp.owner = m.AgentID
				calls[id] = &cp
			}
		}
	}
	seen := map[string]bool{}
	for id := range top {
		seen[id] = true
	}
	for _, m := range metas {
		if seen[m.AgentID] {
			continue
		}
		seen[m.AgentID] = true
		ch := &SessionChild{Key: firstOf(m.ToolUseID, "agent-"+m.AgentID), Kind: "subagent", Agent: string(ToolClaude), ToolUseID: m.ToolUseID, Description: m.Description, SubagentType: m.AgentType, LinkBasis: "subagents dir"}
		c := &childCall{callID: m.ToolUseID, agentID: m.AgentID}
		if nc := calls[m.ToolUseID]; nc != nil && nc.owner != m.AgentID {
			ch.ParentAgentID, ch.Prompt, c.ts, c.bg = nc.owner, clipString(nc.prompt, 600), nc.ts, nc.bg
			ch.StartedAt = nc.ts
			if p := top[nc.owner]; p != nil {
				ch.ParentItemID, ch.ParentRunID, ch.ParentMsgID, ch.ParentPrompt = p.ParentItemID, p.ParentRunID, p.ParentMsgID, p.ParentPrompt
			}
		}
		s.claudeSubagent(ch, c, m, now)
		if ch.ParentAgentID != "" {
			ch.LinkBasis = "tool_use id in subagent " + ch.ParentAgentID
		} else if ch.ParentRunID == "" {
			s.setParentByTs(thread, ch, ch.StartedAt)
		}
		out = append(out, ch)
	}
	return out
}

func (s *childScan) codexSubagent(ch *SessionChild, c *childCall, used map[string]bool, now int64) {
	ch.LinkBasis = "spawn_agent call"
	if c.agentID == "" {
		ch.Status = "running"
		if c.failed {
			ch.Status = "failed"
		} else if now-c.ts > childLiveWindow.Milliseconds() {
			ch.Status = "stopped"
		}
		return
	}
	ch.SessionID = sid(ToolCodex, c.agentID)
	ch.Key = firstOf(ch.Key, ch.SessionID)
	used[ch.SessionID] = true
	ch.LinkBasis = "spawn_agent call + agent_id"
	if ch.Description == "" {
		ch.Description = codexSubagentLabel(c.agentID)
	}
	sess := sessionFor(ch.SessionID)
	fillFromSession(ch, sess)
	if n, ok := s.subNote[c.agentID]; ok && noteStatus(n.status) != "" {
		ch.Status, ch.EndedAt = noteStatus(n.status), n.ts
	} else if ch.Status == "" {
		ch.Status = "running"
		if sess == nil || now-sess.LastActivityAt > childLiveWindow.Milliseconds() {
			ch.Status = "stopped"
		}
	}
}

// codexOrphans adds Codex subagents known only by the child's parent_thread_id.
func (s *childScan) codexOrphans(ref watchedRef, used map[string]bool, now int64) []*SessionChild {
	var out []*SessionChild
	for _, r := range codexChildrenOf(ref.RawID) {
		id := sid(ToolCodex, r.SessionID)
		if used[id] {
			continue
		}
		used[id] = true
		ch := &SessionChild{Key: id, Kind: "subagent", Agent: string(ToolCodex), SessionID: id, SubagentType: r.Role, Description: firstOf(codexChildLabel(r), r.Nickname), StartedAt: r.FirstTs, LinkBasis: "parent_thread_id"}
		sess := sessionFor(id)
		fillFromSession(ch, sess)
		if n, ok := s.subNote[r.SessionID]; ok && noteStatus(n.status) != "" {
			ch.Status, ch.EndedAt = noteStatus(n.status), n.ts
		} else if ch.Status == "" {
			ch.Status = "stopped"
		}
		s.setParentByTs(ref.ID, ch, ch.StartedAt)
		out = append(out, ch)
	}
	return out
}

func sessionFor(id string) *Session {
	if store == nil {
		return nil
	}
	return store.Get(id)
}

// fillFromSession copies what the store knows about a child session.
func fillFromSession(ch *SessionChild, sess *Session) {
	if sess == nil {
		return
	}
	ch.Cwd = firstOf(sess.Cwd, ch.Cwd)
	ch.Model = firstOf(sess.Model, ch.Model)
	if ch.StartedAt == 0 {
		ch.StartedAt = sess.StartedAt
	}
	if ch.Prompt == "" {
		ch.Prompt = clipString(firstOf(sess.FirstMessage, sess.Title), 600)
	}
	t := sess.Tokens
	ch.InTokens, ch.OutTokens = t.Input+t.CacheRead+t.CacheCreate, t.Output
	ch.CostUSD = estimateCost(ch.Model, t)
	switch sess.State {
	case StateRunning, StateAwaitingPermission:
		ch.Status = "running"
	}
	ch.Pane, ch.HostID = paneOf(sess.ID)
}

// paneOf reads the host and pane registries without asking tmux.
func paneOf(id string) (pane, host string) {
	if h := hostForSession(id); h != nil {
		return h.TmuxPane, h.HostID
	}
	if paneRegistry != nil {
		if reg := paneRegistry.Get(id); reg != nil {
			return reg.PaneID, ""
		}
	}
	return "", ""
}

func talkTarget(ch *SessionChild, c *childCall) {
	ch.Status, ch.LinkBasis = "completed", "talk_to_agent recipient"
	if !c.done {
		ch.Status = "running"
	} else if c.failed {
		ch.Status = "failed"
	}
	ch.Description = c.recipient
	if paneRegistry != nil {
		if reg := paneRegistry.ResolveRecipient(c.recipient); reg != nil {
			ch.SessionID, ch.Agent, ch.Pane = reg.AgentID, string(reg.Tool), reg.PaneID
			ch.LinkBasis = "talk_to_agent recipient + pane registry"
			return
		}
	}
	if ref := resolveWatched(c.recipient); ref.Resolved {
		ch.SessionID, ch.Agent = ref.ID, string(ref.Tool)
	}
}
