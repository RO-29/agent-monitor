package main

import (
	"database/sql"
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
	ToolCallID             string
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

func cursorSubagentToolCallID(val string) string {
	var h struct {
		SubagentInfo struct {
			ToolCallID string `json:"toolCallId"`
		} `json:"subagentInfo"`
	}
	_ = json.Unmarshal([]byte(val), &h)
	return strings.TrimSpace(h.SubagentInfo.ToolCallID)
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

func cursorProjectRoots() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = filepath.Clean(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(filepath.Join(homeDir(), ".cursor", "projects"))
	for _, root := range cursorHostRoots() {
		add(filepath.Join(root, "projects"))
	}
	return out
}

// cursorSubTranscript returns the agent-transcripts file of a composer, or "" when none exists.
func cursorSubTranscript(id string) string {
	for _, root := range cursorProjectRoots() {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		m, _ := filepath.Glob(filepath.Join(root, "*", "agent-transcripts", id, id+".jsonl"))
		for _, cand := range m {
			if resolved, ok := isContainedWithin(rootEval, cand); ok {
				if fi, err := os.Stat(resolved); err == nil && fi.Mode().IsRegular() {
					return resolved
				}
			}
		}
	}
	return ""
}

// cursorSubagentJSONL finds a Cursor or Grok Build subagent JSONL under any parent's subagents directory.
func cursorSubagentJSONL(id string) string {
	for _, root := range cursorProjectRoots() {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		m, _ := filepath.Glob(filepath.Join(root, "*", "agent-transcripts", "*", "subagents", id+".jsonl"))
		for _, cand := range m {
			if resolved, ok := isContainedWithin(rootEval, cand); ok {
				if fi, err := os.Stat(resolved); err == nil && fi.Mode().IsRegular() {
					return resolved
				}
			}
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

// cursorRootParent resolves a known subagent composer id to its top-level parent, or "" on a cycle.
func cursorRootParent(id string) string {
	if id == "" {
		return ""
	}
	cursorSubs.mu.Lock()
	defer cursorSubs.mu.Unlock()
	visited := map[string]bool{id: true}
	cur := id
	parent := ""
	for range 16 {
		c, ok := cursorSubs.byChild[cur]
		if !ok || c.Parent == "" {
			return parent
		}
		if visited[c.Parent] {
			return ""
		}
		visited[c.Parent] = true
		parent = c.Parent
		cur = parent
	}
	if c, ok := cursorSubs.byChild[cur]; ok && c.Parent != "" {
		return ""
	}
	return parent
}

type cursorSubTaskState struct {
	active    bool
	createdAt time.Time
}

const cursorSubTaskMaxAge = 12 * time.Hour

var cursorSubStateCache = struct {
	sync.Mutex
	stamp string
	m     map[string]map[string]cursorSubTaskState
}{m: map[string]map[string]cursorSubTaskState{}}

func clearCursorSubStateCache() {
	cursorSubStateCache.Lock()
	cursorSubStateCache.stamp = ""
	cursorSubStateCache.m = map[string]map[string]cursorSubTaskState{}
	cursorSubStateCache.Unlock()
}

func evalCursorSubTaskStates(raw map[string]cursorSubTaskState, now time.Time) map[string]bool {
	out := make(map[string]bool, len(raw))
	for id, st := range raw {
		out[id] = st.active && !st.createdAt.IsZero() && now.Sub(st.createdAt) <= cursorSubTaskMaxAge
	}
	return out
}

func cursorHeaderTimestampDB(db *sql.DB, composerID string) time.Time {
	if composerID == "" {
		return time.Time{}
	}
	var ts int64
	if db.QueryRow(`SELECT MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0), COALESCE(createdAt,0)) FROM composerHeaders WHERE composerId=? LIMIT 1`, composerID).Scan(&ts) != nil || ts <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ts)
}

func parseCursorBubbleTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

// cursorTaskSubagentDetail inspects recent parent task_v2 bubbles for active state and timestamps.
func cursorTaskSubagentDetail(parentRaw string) map[string]cursorSubTaskState {
	if parentRaw == "" || cursorIsDraftID(parentRaw) {
		return nil
	}
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return nil
	}
	now := time.Now()
	cursorSubStateCache.Lock()
	if cursorSubStateCache.stamp != stamp {
		cursorSubStateCache.stamp = stamp
		cursorSubStateCache.m = map[string]map[string]cursorSubTaskState{}
	}
	if cached, ok := cursorSubStateCache.m[parentRaw]; ok {
		out := evalCursorSubTaskDetail(cached, now)
		cursorSubStateCache.Unlock()
		return out
	}
	cursorSubStateCache.Unlock()

	states := map[string]cursorSubTaskState{}
	if db, err := openCursorDesktop(); err == nil {
		states = cursorTaskSubagentStatesDB(db, parentRaw)
		db.Close()
	}
	cursorSubStateCache.Lock()
	if cursorSubStateCache.stamp == stamp {
		cursorSubStateCache.m[parentRaw] = states
	}
	cursorSubStateCache.Unlock()
	return evalCursorSubTaskDetail(states, now)
}

func evalCursorSubTaskDetail(raw map[string]cursorSubTaskState, now time.Time) map[string]cursorSubTaskState {
	out := make(map[string]cursorSubTaskState, len(raw))
	for id, st := range raw {
		active := st.active && !st.createdAt.IsZero() && now.Sub(st.createdAt) <= cursorSubTaskMaxAge
		out[id] = cursorSubTaskState{active: active, createdAt: st.createdAt}
	}
	return out
}

// cursorTaskSubagentStates inspects recent parent task_v2 bubbles for running vs finished subagents.
func cursorTaskSubagentStates(parentRaw string) map[string]bool {
	detail := cursorTaskSubagentDetail(parentRaw)
	if detail == nil {
		return nil
	}
	out := make(map[string]bool, len(detail))
	for id, st := range detail {
		out[id] = st.active
	}
	return out
}

func cursorTaskSubagentStatesDB(db *sql.DB, parentRaw string) map[string]cursorSubTaskState {
	var heads []cursorBubbleHead
	if pages := cursorConvHeaderPages(db, parentRaw); len(pages) > 0 {
		from := max(0, len(pages)-2)
		for _, pg := range pages[from:] {
			heads = append(heads, parseCursorHeaderPage(pg.val)...)
		}
	}
	if len(heads) == 0 {
		var raw []byte
		if db.QueryRow(`SELECT json_extract(value,'$.fullConversationHeadersOnly') FROM cursorDiskKV WHERE key=?`, "composerData:"+parentRaw).Scan(&raw) == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &heads)
		}
	}
	if len(heads) == 0 {
		return nil
	}
	states := map[string]cursorSubTaskState{}
	var parentTS time.Time
	parentTSLoaded := false
	start := max(0, len(heads)-60)
	for i := start; i < len(heads); i++ {
		bid := heads[i].BubbleID
		if bid == "" || heads[i].Type == 1 {
			continue
		}
		var braw []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "bubbleId:"+parentRaw+":"+bid).Scan(&braw) != nil || len(braw) == 0 {
			continue
		}
		var b struct {
			CreatedAt string `json:"createdAt"`
			Tool      *struct {
				Name           string          `json:"name"`
				Status         string          `json:"status"`
				Result         json.RawMessage `json:"result"`
				AdditionalData *struct {
					Status             string `json:"status"`
					SubagentComposerID string `json:"subagentComposerId"`
				} `json:"additionalData"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(braw, &b) != nil || b.Tool == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(b.Tool.Name)) {
		case "task", "task_v2", "subagent":
		default:
			continue
		}
		subID := ""
		adSt := ""
		if b.Tool.AdditionalData != nil {
			subID = strings.TrimSpace(b.Tool.AdditionalData.SubagentComposerID)
			adSt = strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.Status))
		}
		if subID == "" && len(b.Tool.Result) > 0 {
			var res struct {
				AgentID string `json:"agentId"`
			}
			if json.Unmarshal(cursorUnwrapJSON(b.Tool.Result), &res) == nil {
				subID = strings.TrimSpace(res.AgentID)
			}
		}
		if subID == "" {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(b.Tool.Status))
		switch {
		case cursorToolFailedStatus(st) || cursorToolFailedStatus(adSt) ||
			st == "completed" || st == "success" || st == "done" ||
			adSt == "completed" || adSt == "success" || adSt == "done":
			ts := parseCursorBubbleTime(heads[i].CreatedAt)
			if ts.IsZero() {
				ts = parseCursorBubbleTime(b.CreatedAt)
			}
			// Prefer the next parent bubble's timestamp as a closer lower bound on task completion time.
			if i+1 < len(heads) {
				if nextTS := parseCursorBubbleTime(heads[i+1].CreatedAt); !nextTS.IsZero() && nextTS.After(ts) {
					ts = nextTS
				}
			}
			states[subID] = cursorSubTaskState{active: false, createdAt: ts}
		case st == "loading" || st == "pending" || st == "running" || st == "waiting":
			if adSt == "" || adSt == "running" || adSt == "pending" || adSt == "starting" || adSt == "loading" || adSt == "waiting" {
				ts := parseCursorBubbleTime(heads[i].CreatedAt)
				if ts.IsZero() {
					ts = parseCursorBubbleTime(b.CreatedAt)
				}
				if ts.IsZero() {
					ts = cursorHeaderTimestampDB(db, subID)
				}
				if ts.IsZero() {
					if !parentTSLoaded {
						parentTS = cursorHeaderTimestampDB(db, parentRaw)
						parentTSLoaded = true
					}
					ts = parentTS
				}
				states[subID] = cursorSubTaskState{active: !ts.IsZero(), createdAt: ts}
			}
		}
	}
	return states
}

func cursorDesktopConfirmedStopped(now time.Time) bool {
	conn, _, running, _ := deskAXStatus(now)
	return conn && !running
}

// cursorSessionExplicitlyEnded is true only after an observed stop/end event, not age-based scan or decay.
func cursorSessionExplicitlyEnded(rawID string) bool {
	id := sid(ToolCursor, rawID)
	if sess := sessionFor(id); sess != nil {
		for i := len(sess.RecentEvents) - 1; i >= 0; i-- {
			switch sess.RecentEvents[i].Kind {
			case "SessionEnd", "Stop", "state:completed", "state:abandoned", "state:idle", "process-exit":
				return true
			case "SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Notification", "state:running", "state:awaiting-permission":
				return false
			}
		}
	}
	return sessionEnded(id)
}

// cursorSessionRepromptSignal checks RecentEvents for evidence of a newer run or approval after a completed task.
func cursorSessionRepromptSignal(sess *Session, doneMs int64) bool {
	if sess == nil {
		return false
	}
	latestActiveKind := ""
	var latestActiveTs int64
	sawStopBefore := false
	for i := len(sess.RecentEvents) - 1; i >= 0; i-- {
		ev := sess.RecentEvents[i]
		switch ev.Kind {
		case "SessionEnd", "Stop", "state:completed", "state:abandoned", "state:idle", "process-exit":
			if latestActiveKind == "" {
				return false
			}
			sawStopBefore = true
		case "UserPromptSubmit", "state:awaiting-permission", "SessionStart", "PreToolUse", "PostToolUse", "Notification", "state:running":
			if latestActiveKind == "" {
				latestActiveKind = ev.Kind
				latestActiveTs = ev.Ts
			}
		}
		if sawStopBefore {
			break
		}
	}
	if latestActiveKind == "" {
		return false
	}
	// A new run started after a prior Stop/SessionEnd, or a new prompt/approval arrived after task creation/completion.
	if sawStopBefore {
		return doneMs == 0 || latestActiveTs >= doneMs
	}
	if latestActiveKind == "UserPromptSubmit" || latestActiveKind == "state:awaiting-permission" {
		return doneMs == 0 || latestActiveTs > doneMs
	}
	return false
}

func cursorSubagentHasOpenApproval(subID string, ah *cursorAgentHostState, now time.Time) bool {
	if subID == "" || ah == nil || len(ah.approvalRequested) == 0 {
		return false
	}
	for _, w := range cursorWaiting(false) {
		if (w.SubagentID == subID || w.ID == subID) && w.ToolCallID != "" && ah.hasOpenApprovalFor(subID, w.ToolCallID, now) {
			return true
		}
	}
	return false
}

// cursorSubagentHasNewerRun preserves a re-prompted multitask subagent that became active after its parent task_v2 completed.
func cursorSubagentHasNewerRun(subID string, st cursorSubTaskState, sess *Session, wakelocks map[string]int64) bool {
	if cursorSessionExplicitlyEnded(subID) {
		return false
	}
	if wakelocks[subID] > 0 || (wakelocks == nil && cursorActiveWakelock(subID)) {
		return true
	}
	if sess == nil || (sess.State != StateRunning && sess.State != StateAwaitingPermission) {
		return false
	}
	meta := cursorDesktopRunMeta(subID)
	switch strings.ToLower(strings.TrimSpace(meta.status)) {
	case "running", "generating", "streaming", "loading":
		return true
	case "aborted":
		if meta.unfinishedRunAt > 0 {
			ah := cursorAgentHostSnapshot()
			if ah.isConvDisposedAfter(subID, meta.unfinishedRunAt) {
				return false
			}
			now := cursorWaitNow()
			if now.UnixMilli()-meta.unfinishedRunAt < int64(agentHostOpenApprovalNoWakelockTTL/time.Millisecond) {
				return true
			}
			return cursorSubagentHasOpenApproval(subID, ah, now)
		}
	}
	var doneMs int64
	if !st.createdAt.IsZero() {
		doneMs = st.createdAt.UnixMilli()
	}
	return cursorSessionRepromptSignal(sess, doneMs)
}

// cursorHasRunningSubagents reports whether a Cursor parent chat has any active subagent.
func cursorHasRunningSubagents(parentRaw string) bool {
	if parentRaw == "" || cursorIsDraftID(parentRaw) || cursorDesktopConfirmedStopped(time.Now()) {
		return false
	}
	dbDetail := cursorTaskSubagentDetail(parentRaw)
	wakelocks := cursorActiveWakelocks()
	for subID, st := range dbDetail {
		if st.active && !cursorSessionExplicitlyEnded(subID) {
			return true
		}
	}
	for _, c := range cursorSubsOf(parentRaw) {
		sess := sessionFor(sid(ToolCursor, c.ID))
		if st, known := dbDetail[c.ID]; known && !st.active {
			if cursorSubagentHasNewerRun(c.ID, st, sess, wakelocks) {
				return true
			}
			continue
		}
		if cursorSessionExplicitlyEnded(c.ID) {
			continue
		}
		if wakelocks[c.ID] > 0 {
			return true
		}
		if sess != nil && (sess.State == StateRunning || sess.State == StateAwaitingPermission) {
			return true
		}
	}
	for _, w := range cursorWaiting(false) {
		if w.ID != parentRaw || w.SubagentID == "" || cursorIsDismissed(w.ID, cursorWaitFP(w)) {
			continue
		}
		if st, known := dbDetail[w.SubagentID]; known && !st.active {
			sess := sessionFor(sid(ToolCursor, w.SubagentID))
			if !cursorSubagentHasNewerRun(w.SubagentID, st, sess, wakelocks) {
				continue
			}
		}
		if cursorSessionExplicitlyEnded(w.SubagentID) {
			continue
		}
		return true
	}
	return false
}

type cursorParentTaskLink struct {
	itemID     string
	runID      string
	msgID      string
	toolCallID string
}

func cursorParentTaskLinksDB(db *sql.DB, parentThreadID, parentRaw string) (bySubID, byToolCallID map[string]cursorParentTaskLink) {
	bySubID = map[string]cursorParentTaskLink{}
	byToolCallID = map[string]cursorParentTaskLink{}
	if db == nil || parentRaw == "" {
		return bySubID, byToolCallID
	}
	heads := cursorConvHeaders(db, parentRaw)
	if len(heads) == 0 {
		var raw []byte
		if db.QueryRow(`SELECT json_extract(value,'$.fullConversationHeadersOnly') FROM cursorDiskKV WHERE key=?`, "composerData:"+parentRaw).Scan(&raw) == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &heads)
		}
	}
	if len(heads) == 0 {
		return bySubID, byToolCallID
	}
	rawByID := fetchCursorBubblesBatch(db, parentRaw, heads)
	curRunID, curMsgID := "", ""
	for i, h := range heads {
		raw := rawByID[h.BubbleID]
		if len(raw) == 0 {
			continue
		}
		bid := sanitizeCursorID(h.BubbleID)
		if bid == "" {
			bid = fmt.Sprintf("b%d", i)
		}
		var b struct {
			Type int    `json:"type"`
			Text string `json:"text"`
			Tool *struct {
				Name           string          `json:"name"`
				ToolCallID     string          `json:"toolCallId"`
				Result         json.RawMessage `json:"result"`
				AdditionalData *struct {
					SubagentComposerID string `json:"subagentComposerId"`
				} `json:"additionalData"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		if b.Type == 1 {
			if txt, isNotice := cleanCursorUserText(b.Text); txt != "" && !isNotice {
				curRunID = sanitizeCursorID(parentThreadID + "@" + bid)
				curMsgID = sanitizeCursorID(parentThreadID + "@" + bid + ".0")
			}
			continue
		}
		if b.Tool == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(b.Tool.Name)) {
		case "task", "task_v2", "subagent":
		default:
			continue
		}
		subID := ""
		if b.Tool.AdditionalData != nil {
			subID = strings.TrimSpace(b.Tool.AdditionalData.SubagentComposerID)
		}
		if subID == "" && len(b.Tool.Result) > 0 {
			var res struct {
				AgentID string `json:"agentId"`
			}
			if json.Unmarshal(cursorUnwrapJSON(b.Tool.Result), &res) == nil {
				subID = strings.TrimSpace(res.AgentID)
			}
		}
		tcID := strings.TrimSpace(b.Tool.ToolCallID)
		link := cursorParentTaskLink{
			itemID:     sanitizeCursorID(parentThreadID + "@" + bid + ".t"),
			runID:      curRunID,
			msgID:      curMsgID,
			toolCallID: tcID,
		}
		if subID != "" {
			bySubID[subID] = link
		}
		if tcID != "" {
			byToolCallID[tcID] = link
		}
	}
	return bySubID, byToolCallID
}

func cursorSubHeadersMetaDB(db *sql.DB, ids []string) (updated map[string]int64, toolCall map[string]string) {
	updated = map[string]int64{}
	toolCall = map[string]string{}
	if db == nil || len(ids) == 0 {
		return updated, toolCall
	}
	ph := strings.Repeat("?,", len(ids))
	ph = ph[:len(ph)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.Query(`SELECT composerId, MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0)), COALESCE(value,'') FROM composerHeaders WHERE composerId IN (`+ph+`)`, args...)
	if err != nil {
		return updated, toolCall
	}
	defer rows.Close()
	for rows.Next() {
		var id, val string
		var ts int64
		if rows.Scan(&id, &ts, &val) == nil {
			updated[id] = ts
			if tc := cursorSubagentToolCallID(val); tc != "" {
				toolCall[id] = tc
			}
		}
	}
	return updated, toolCall
}

// cursorChildren answers GET /api/session/{id}/children for a Cursor parent.
func cursorChildren(ref watchedRef) *SessionChildren {
	out := &SessionChildren{ID: ref.ID, Agent: ref.Tool, Children: []*SessionChild{}}
	out.Pane, out.HostID = paneOf(ref.ID)
	if store != nil {
		cursorScanSubDirs(store, ref.RawID)
	}
	cursorDown := cursorDesktopConfirmedStopped(time.Now())
	dbDetail := cursorTaskSubagentDetail(ref.RawID)
	wakelocks := cursorActiveWakelocks()
	subs := cursorSubsOf(ref.RawID)
	subIDs := make([]string, 0, len(subs))
	for _, c := range subs {
		subIDs = append(subIDs, c.ID)
	}
	var bySubID, byToolCallID map[string]cursorParentTaskLink
	var subUpdated map[string]int64
	var subToolCall map[string]string
	if db, err := openCursorDesktop(); err == nil {
		bySubID, byToolCallID = cursorParentTaskLinksDB(db, ref.ID, ref.RawID)
		subUpdated, subToolCall = cursorSubHeadersMetaDB(db, subIDs)
		_ = db.Close()
	}
	for _, c := range subs {
		id := sid(ToolCursor, c.ID)
		basis := "parentComposerId"
		if c.Path != "" {
			basis = "agent-transcripts/subagents"
		}
		ch := &SessionChild{Key: id, Kind: "subagent", Agent: string(ToolCursor), SessionID: id, Name: c.Name, Description: c.Name,
			Prompt: clipString(c.Prompt, 600), SubagentType: c.Type, StartedAt: c.Started, LinkBasis: basis, Status: "completed", HasTranscript: true}
		sess := sessionFor(id)
		fillFromSession(ch, sess)
		tcID := firstOf(c.ToolCallID, subToolCall[c.ID])
		if link, ok := bySubID[c.ID]; ok {
			ch.ParentItemID, ch.ParentRunID, ch.ParentMsgID = link.itemID, link.runID, link.msgID
			if ch.ToolUseID == "" {
				ch.ToolUseID = firstOf(link.toolCallID, tcID)
			}
		} else if tcID != "" {
			if link, ok := byToolCallID[tcID]; ok {
				ch.ParentItemID, ch.ParentRunID, ch.ParentMsgID = link.itemID, link.runID, link.msgID
				ch.ToolUseID = tcID
			}
		}
		ended := cursorSessionExplicitlyEnded(c.ID)
		if st, known := dbDetail[c.ID]; known {
			if st.active && !cursorDown && !ended {
				ch.Status = "running"
			} else if !cursorDown && !ended && cursorSubagentHasNewerRun(c.ID, st, sess, wakelocks) {
				ch.Status = "running"
			} else if ch.Status == "running" {
				ch.Status = "completed"
			}
		} else if (cursorDown || ended) && ch.Status == "running" {
			ch.Status = "completed"
		}
		if ch.Status != "running" {
			var sessAct int64
			if sess != nil {
				sessAct = sess.LastActivityAt
			}
			if endAt := firstOfInt64(subUpdated[c.ID], sessAct); endAt > 0 {
				ch.EndedAt = endAt
			}
		}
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
	now := time.Now().UnixMilli()
	for _, root := range cursorProjectRoots() {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(root, "*", "agent-transcripts", parent, "subagents", "*.jsonl"))
		for _, f := range files {
			resolved, ok := isContainedWithin(rootEval, f)
			if !ok {
				continue
			}
			id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
			par := filepath.Base(filepath.Dir(filepath.Dir(f)))
			if cursorHostSessionReadable(id) {
				continue
			}
			cursorSubs.mu.Lock()
			prev, known := cursorSubs.byChild[id]
			cursorSubs.mu.Unlock()
			if known && prev.Path == "" {
				continue // the desktop scan owns this one
			}
			st, err := os.Stat(resolved)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			stamp := fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
			cursorSubScan.mu.Lock()
			same := cursorSubScan.stamps[resolved] == stamp
			cursorSubScan.mu.Unlock()
			if same && known && s.Get(sid(ToolCursor, id)) != nil {
				continue
			}
			items, runs, err := cursorTranscriptItems(sid(ToolCursor, id), resolved)
			if err != nil {
				continue
			}
			c := cursorSub{ID: id, Parent: par, Started: st.ModTime().UnixMilli(), Path: resolved}
			if len(runs) > 0 {
				c.Prompt, c.Started = runs[0].Prompt, runs[0].StartedAt
			}
			c.Name = clipString(cursorPromptTitle(c.Prompt), 80)
			cursorRecordSub(c)
			state := ClassifyAge(now - st.ModTime().UnixMilli())
			in := UpsertInput{Tool: ToolCursor, SessionID: id, State: state, HasState: true, EventKind: "cursor-subagent",
				TranscriptPath: resolved, HasTranscript: true, StartedAtOverride: c.Started, LastActivityAtOverride: st.ModTime().UnixMilli(),
				MessageCountSet: len(items), HasMessageCount: true}
			if c.Name != "" {
				in.Title, in.HasTitle = c.Name, true
			}
			if ps := s.Get(sid(ToolCursor, par)); ps != nil && ps.Cwd != "" {
				in.Cwd, in.HasCwd = ps.Cwd, true
			}
			s.Upsert(in)
			cursorSubScan.mu.Lock()
			cursorSubScan.stamps[resolved] = stamp
			cursorSubScan.mu.Unlock()
		}
	}
}
