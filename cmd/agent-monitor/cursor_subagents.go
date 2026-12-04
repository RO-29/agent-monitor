package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// Cursor subagent chats are composerHeaders rows with isSubagent=1 and subagentInfo.parentComposerId.

type cursorSub struct {
	ID, Parent, Name, Type string
	Started                int64
}

var cursorSubs = struct {
	mu      sync.Mutex
	byChild map[string]cursorSub
}{byChild: map[string]cursorSub{}}

// cursorSubagentParent reads the title and parent composer id from a composerHeaders value.
func cursorSubagentParent(val string) (name, parent string) {
	var h struct {
		Name         string `json:"name"`
		SubagentInfo struct {
			ParentComposerID string `json:"parentComposerId"`
		} `json:"subagentInfo"`
	}
	_ = json.Unmarshal([]byte(val), &h)
	return h.Name, h.SubagentInfo.ParentComposerID
}

func cursorRecordSub(c cursorSub) {
	cursorSubs.mu.Lock()
	cursorSubs.byChild[c.ID] = c
	cursorSubs.mu.Unlock()
}

// cursorSubsOf lists the known subagents of one parent composer, oldest first.
func cursorSubsOf(parent string) []cursorSub {
	cursorSubs.mu.Lock()
	var out []cursorSub
	for _, c := range cursorSubs.byChild {
		if c.Parent == parent {
			out = append(out, c)
		}
	}
	cursorSubs.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Started < out[j].Started })
	return out
}

// cursorSubTranscript returns the agent-transcripts file of a composer, or "" when none exists.
func cursorSubTranscript(id string) string {
	m, _ := filepath.Glob(filepath.Join(homeDir(), ".cursor", "projects", "*", "agent-transcripts", id, id+".jsonl"))
	if len(m) > 0 {
		if _, err := os.Stat(m[0]); err == nil {
			return m[0]
		}
	}
	return ""
}

// cursorChildLinks gives computeChildLinks the parent to subagent links of Cursor sessions.
func cursorChildLinks() []ChildLink {
	cursorSubs.mu.Lock()
	defer cursorSubs.mu.Unlock()
	var out []ChildLink
	for _, c := range cursorSubs.byChild {
		out = append(out, ChildLink{Parent: sid(ToolCursor, c.Parent), Child: sid(ToolCursor, c.ID), Kind: "subagent", Ts: c.Started})
	}
	return out
}

// cursorChildren answers GET /api/session/{id}/children for a Cursor parent.
func cursorChildren(ref watchedRef) *SessionChildren {
	out := &SessionChildren{ID: ref.ID, Agent: ref.Tool, Children: []*SessionChild{}}
	out.Pane, out.HostID = paneOf(ref.ID)
	for _, c := range cursorSubsOf(ref.RawID) {
		id := sid(ToolCursor, c.ID)
		ch := &SessionChild{Key: id, Kind: "subagent", Agent: string(ToolCursor), SessionID: id, Name: c.Name, Description: c.Name,
			SubagentType: c.Type, StartedAt: c.Started, LinkBasis: "parentComposerId", Status: "completed", HasTranscript: true}
		fillFromSession(ch, sessionFor(id))
		out.Children = append(out.Children, ch)
	}
	out.Count = len(out.Children)
	return out
}
