package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Cursor subagent chats are composerHeaders rows with isSubagent=1 and subagentInfo.parentComposerId.

type cursorSub struct {
	ID, Parent, Name, Type string
	Started                int64
	Path                   string // agent-transcripts subagents file; empty for a desktop-database subagent
	Prompt                 string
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
	cursorSubScan.mu.Lock()
	due := time.Since(cursorSubScan.at) > 5*time.Second
	if due {
		cursorSubScan.at = time.Now()
	}
	cursorSubScan.mu.Unlock()
	if due && store != nil {
		cursorScanSubDirs(store, "")
	}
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
	if store != nil {
		cursorScanSubDirs(store, ref.RawID)
	}
	for _, c := range cursorSubsOf(ref.RawID) {
		id := sid(ToolCursor, c.ID)
		basis := "parentComposerId"
		if c.Path != "" {
			basis = "agent-transcripts/subagents"
		}
		ch := &SessionChild{Key: id, Kind: "subagent", Agent: string(ToolCursor), SessionID: id, Name: c.Name, Description: c.Name,
			Prompt: clipString(c.Prompt, 600), SubagentType: c.Type, StartedAt: c.Started, LinkBasis: basis, Status: "completed", HasTranscript: true}
		fillFromSession(ch, sessionFor(id))
		out.Children = append(out.Children, ch)
	}
	out.Count = len(out.Children)
	return out
}

var cursorSubScan = struct {
	mu     sync.Mutex
	at     time.Time
	stamps map[string]string
}{stamps: map[string]string{}}

// cursorScanSubDirs registers each <project>/agent-transcripts/<parent>/subagents/<sub>.jsonl as a subagent session.
// parent "" scans every parent.
func cursorScanSubDirs(s *Store, parent string) {
	if parent == "" {
		parent = "*"
	}
	files, _ := filepath.Glob(filepath.Join(homeDir(), ".cursor", "projects", "*", "agent-transcripts", parent, "subagents", "*.jsonl"))
	now := time.Now().UnixMilli()
	for _, f := range files {
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		par := filepath.Base(filepath.Dir(filepath.Dir(f)))
		cursorSubs.mu.Lock()
		prev, known := cursorSubs.byChild[id]
		cursorSubs.mu.Unlock()
		if known && prev.Path == "" {
			continue // the desktop scan owns this one
		}
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		stamp := fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
		cursorSubScan.mu.Lock()
		same := cursorSubScan.stamps[f] == stamp
		cursorSubScan.mu.Unlock()
		if same && known && s.Get(sid(ToolCursor, id)) != nil {
			continue
		}
		items, runs, err := cursorTranscriptItems(sid(ToolCursor, id), f)
		if err != nil {
			continue
		}
		c := cursorSub{ID: id, Parent: par, Started: st.ModTime().UnixMilli(), Path: f}
		if len(runs) > 0 {
			c.Prompt, c.Started = runs[0].Prompt, runs[0].StartedAt
		}
		c.Name = clipString(cursorPromptTitle(c.Prompt), 80)
		cursorRecordSub(c)
		state := ClassifyAge(now - st.ModTime().UnixMilli())
		in := UpsertInput{Tool: ToolCursor, SessionID: id, State: state, HasState: true, EventKind: "cursor-subagent",
			TranscriptPath: f, HasTranscript: true, StartedAtOverride: c.Started, LastActivityAtOverride: st.ModTime().UnixMilli(),
			MessageCountSet: len(items), HasMessageCount: true}
		if c.Name != "" {
			in.Title, in.HasTitle = c.Name, true
		}
		if ps := s.Get(sid(ToolCursor, par)); ps != nil && ps.Cwd != "" {
			in.Cwd, in.HasCwd = ps.Cwd, true
		}
		s.Upsert(in)
		cursorSubScan.mu.Lock()
		cursorSubScan.stamps[f] = stamp
		cursorSubScan.mu.Unlock()
	}
}
