package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Messages to Cursor desktop chats: 1) official desktopBridge, 2) stop-hook hold/queue, 3) desk AX bridge, 4) ACP handoff.

const cursorMsgMax = 32 << 10

type cursorHold struct {
	ch     chan struct{}
	closed bool
}

// signalLocked wakes an open hold; caller holds cursorMsgs.Lock().
func (h *cursorHold) signalLocked() {
	if h == nil || h.closed {
		return
	}
	select {
	case h.ch <- struct{}{}:
	default:
	}
}

// closeLocked closes a hold once; caller holds cursorMsgs.Lock().
func (h *cursorHold) closeLocked() {
	if h == nil || h.closed {
		return
	}
	h.closed = true
	close(h.ch)
}

var cursorMsgs = struct {
	sync.Mutex
	q         map[string][]string    // chat id -> messages waiting for the turn to end
	holds     map[string]*cursorHold // chat id -> an open stop hook, woken when a message arrives
	since     map[string]int64       // chat id -> when its stop hook started to wait
	loadedDir string                 // stateDir() that q was last loaded from
}{q: map[string][]string{}, holds: map[string]*cursorHold{}, since: map[string]int64{}}

// loadCursorQueueLocked loads persisted queued messages lazily for the active stateDir().
func loadCursorQueueLocked() {
	dir := stateDir()
	if cursorMsgs.loadedDir == dir {
		return
	}
	cursorMsgs.loadedDir = dir
	b, err := os.ReadFile(filepath.Join(dir, "cursor-queue.json"))
	if err != nil {
		return
	}
	var saved map[string][]string
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	for k, v := range saved {
		if len(v) > 0 && len(cursorMsgs.q[k]) == 0 {
			cursorMsgs.q[k] = append([]string{}, v...)
		}
	}
}

func saveCursorQueueLocked() {
	dir := stateDir()
	cursorMsgs.loadedDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	path := filepath.Join(dir, "cursor-queue.json")
	b, err := json.MarshalIndent(cursorMsgs.q, "", "  ")
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

func publishCursorChat(raw string) {
	publishV3Event(V3Event{
		"kind":    "cursor",
		"key":     sid(ToolCursor, raw),
		"payload": cursorChatState(raw),
	})
}

func cursorQueue(raw, text string) {
	cursorMsgs.Lock()
	loadCursorQueueLocked()
	cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
	saveCursorQueueLocked()
	cursorMsgs.holds[raw].signalLocked()
	cursorMsgs.Unlock()
	publishCursorChat(raw)
}

func cursorTake(raw string) string {
	cursorMsgs.Lock()
	defer cursorMsgs.Unlock()
	loadCursorQueueLocked()
	m := cursorMsgs.q[raw]
	if len(m) > 0 {
		delete(cursorMsgs.q, raw)
		saveCursorQueueLocked()
	}
	return strings.Join(m, "\n\n")
}

func cursorRemoveItem(raw string, idx int, expected string) bool {
	cursorMsgs.Lock()
	loadCursorQueueLocked()
	q := cursorMsgs.q[raw]
	target := -1
	if expected != "" {
		if idx >= 0 && idx < len(q) && q[idx] == expected {
			target = idx
		} else {
			for i, item := range q {
				if item == expected {
					target = i
					break
				}
			}
		}
	} else if idx >= 0 && idx < len(q) {
		target = idx
	}
	if target < 0 {
		cursorMsgs.Unlock()
		return false
	}
	next := append(append([]string{}, q[:target]...), q[target+1:]...)
	if len(next) == 0 {
		delete(cursorMsgs.q, raw)
	} else {
		cursorMsgs.q[raw] = next
	}
	saveCursorQueueLocked()
	cursorMsgs.Unlock()
	publishCursorChat(raw)
	return true
}

type cursorNativeQueuedItem struct {
	ID         string `json:"id,omitempty"`
	Text       string `json:"text"`
	Images     int    `json:"images,omitempty"`
	QueuedAtMs int64  `json:"queuedAtMs,omitempty"`
}

func extractCursorRichText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var doc any
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return ""
	}
	var parts []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if t, ok := x["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
			for _, k := range []string{"content", "children"} {
				if arr, ok := x[k].([]any); ok {
					for _, child := range arr {
						walk(child)
					}
				}
			}
			if root, ok := x["root"]; ok {
				walk(root)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(doc)
	return strings.TrimSpace(strings.Join(parts, " "))
}

func parseCursorNativeQueue(rawJSON []byte) []cursorNativeQueuedItem {
	rawJSON = bytes.TrimSpace(rawJSON)
	if len(rawJSON) == 0 || bytes.Equal(rawJSON, []byte("null")) {
		return []cursorNativeQueuedItem{}
	}
	var rows []struct {
		ID              string          `json:"id"`
		Query           string          `json:"query"`
		RichText        string          `json:"richText"`
		QueuedAtMs      int64           `json:"queuedAtMs"`
		Delivery        json.RawMessage `json:"delivery"`
		ContextOverride *struct {
			SelectedImages []json.RawMessage `json:"selectedImages"`
		} `json:"contextOverride"`
	}
	if json.Unmarshal(rawJSON, &rows) != nil || len(rows) == 0 {
		return []cursorNativeQueuedItem{}
	}
	out := make([]cursorNativeQueuedItem, 0, len(rows))
	for _, r := range rows {
		// Match Cursor Glass's t.delivery === undefined filter so steered/in-flight items do not ghost.
		if del := bytes.TrimSpace(r.Delivery); len(del) > 0 && !bytes.Equal(del, []byte("null")) {
			continue
		}
		txt := strings.TrimSpace(r.Query)
		if txt == "" {
			txt = extractCursorRichText(r.RichText)
		}
		imgs := 0
		if r.ContextOverride != nil {
			imgs = len(r.ContextOverride.SelectedImages)
		}
		if txt == "" && imgs == 0 {
			continue
		}
		out = append(out, cursorNativeQueuedItem{
			ID:         r.ID,
			Text:       clipString(txt, 2000),
			Images:     imgs,
			QueuedAtMs: r.QueuedAtMs,
		})
	}
	return out
}

var cursorNativeQueueCache = struct {
	sync.Mutex
	stamp string
	m     map[string][]cursorNativeQueuedItem
}{m: map[string][]cursorNativeQueuedItem{}}

var cursorNativeQueueSettle = 200 * time.Millisecond

func clearCursorNativeQueueCache(raw string) {
	cursorNativeQueueCache.Lock()
	cursorNativeQueueCache.stamp = ""
	if raw == "" {
		cursorNativeQueueCache.m = map[string][]cursorNativeQueuedItem{}
	} else {
		delete(cursorNativeQueueCache.m, raw)
	}
	cursorNativeQueueCache.Unlock()
}

// cursorNativeQueue reads Cursor Desktop's own composerData.queueItems for raw, cached by DB/WAL stamp.
func cursorNativeQueue(raw string) []cursorNativeQueuedItem {
	if raw == "" || cursorIsDraftID(raw) {
		return []cursorNativeQueuedItem{}
	}
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return []cursorNativeQueuedItem{}
	}
	cursorNativeQueueCache.Lock()
	if cursorNativeQueueCache.stamp != stamp {
		cursorNativeQueueCache.stamp = stamp
		cursorNativeQueueCache.m = map[string][]cursorNativeQueuedItem{}
	}
	if items, ok := cursorNativeQueueCache.m[raw]; ok {
		cursorNativeQueueCache.Unlock()
		return append([]cursorNativeQueuedItem{}, items...)
	}
	cursorNativeQueueCache.Unlock()

	items := []cursorNativeQueuedItem{}
	if db, err := openCursorDesktop(); err == nil {
		var qraw []byte
		if db.QueryRow(`SELECT json_extract(value,'$.queueItems') FROM cursorDiskKV WHERE key=? LIMIT 1`, "composerData:"+raw).Scan(&qraw) == nil {
			items = parseCursorNativeQueue(qraw)
		}
		db.Close()
	}
	cursorNativeQueueCache.Lock()
	if cursorNativeQueueCache.stamp == stamp {
		cursorNativeQueueCache.m[raw] = items
	}
	cursorNativeQueueCache.Unlock()
	return append([]cursorNativeQueuedItem{}, items...)
}

var cursorQueueWatch = struct {
	sync.Mutex
	stamp string
	sigs  map[string]string
}{sigs: map[string]string{}}

func cursorNativeQueueSig(items []cursorNativeQueuedItem) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "%s:%d:%d:%s|", it.ID, it.Images, it.QueuedAtMs, it.Text)
	}
	return b.String()
}

// cursorQueueWatchTick pushes "cursor" events when Cursor Desktop's own queueItems change in state.vscdb.
func cursorQueueWatchTick() {
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return
	}
	cursorQueueWatch.Lock()
	if cursorQueueWatch.stamp == stamp {
		cursorQueueWatch.Unlock()
		return
	}
	prev := make(map[string]string, len(cursorQueueWatch.sigs))
	for k, v := range cursorQueueWatch.sigs {
		prev[k] = v
	}
	cursorQueueWatch.Unlock()

	db, err := openCursorDesktop()
	if err != nil {
		return
	}
	since := time.Now().Add(-12 * time.Hour).UnixMilli()
	rows, err := db.Query(`SELECT h.composerId, COALESCE(json_extract(d.value,'$.queueItems'),'')
		FROM composerHeaders h
		JOIN cursorDiskKV d ON d.key = 'composerData:' || h.composerId
		WHERE COALESCE(h.isArchived,0)=0
		  AND COALESCE(h.isSubagent,0)=0
		  AND MAX(COALESCE(h.lastUpdatedAt,0), COALESCE(h.checkpointAt,0), COALESCE(h.recency,0), COALESCE(h.createdAt,0)) > ?
		ORDER BY MAX(COALESCE(h.lastUpdatedAt,0), COALESCE(h.checkpointAt,0), COALESCE(h.recency,0), COALESCE(h.createdAt,0)) DESC
		LIMIT 30`, since)
	if err != nil {
		db.Close()
		return
	}
	next := map[string]string{}
	for rows.Next() {
		var id string
		var qraw []byte
		if rows.Scan(&id, &qraw) != nil || id == "" {
			continue
		}
		if sig := cursorNativeQueueSig(parseCursorNativeQueue(qraw)); sig != "" {
			next[id] = sig
		}
	}
	rows.Close()
	db.Close()

	var changed []string
	for id, sig := range next {
		if prev[id] != sig {
			changed = append(changed, id)
		}
	}
	for id := range prev {
		if _, ok := next[id]; !ok {
			changed = append(changed, id)
		}
	}
	cursorQueueWatch.Lock()
	cursorQueueWatch.stamp = stamp
	cursorQueueWatch.sigs = next
	cursorQueueWatch.Unlock()
	for _, id := range changed {
		publishCursorChat(id)
	}
}

func cursorACPInstalled() bool {
	if orchMgr == nil {
		return false
	}
	a, ok := orchMgr.acpAgent("cursor")
	return ok && resolveBinary(a.Command) != ""
}

func cursorIsDraftID(raw string) bool {
	return raw == "" || raw == "empty-state-draft" || strings.HasPrefix(raw, "draft-")
}

type cursorDeskMeta struct {
	archived        bool
	subagent        bool
	parentID        string
	parentTitle     string
	parentWs        string
	subagentName    string
	status          string
	unfinishedRunAt int64
	lastUpdatedAt   int64
}

var cursorFlagsCache = struct {
	sync.Mutex
	stamp string
	m     map[string]cursorDeskMeta
}{m: map[string]cursorDeskMeta{}}

func cursorSubagentParentFor(raw string, meta cursorDeskMeta) string {
	if p := cursorRootParent(raw); p != "" {
		return p
	}
	cursorSubs.mu.Lock()
	sub, ok := cursorSubs.byChild[raw]
	cursorSubs.mu.Unlock()
	if ok && sub.Parent != "" && sub.Parent != raw {
		if root := cursorRootParent(sub.Parent); root != "" {
			return root
		}
		return sub.Parent
	}
	if meta.parentID != "" {
		return meta.parentID
	}
	if p, _, ok := cursorHostSessionParent(raw); ok {
		return p
	}
	return ""
}

func cursorSubagentNameFor(raw string, meta cursorDeskMeta) string {
	if t := sessionTitle(sid(ToolCursor, raw)); t != "" {
		return t
	}
	cursorSubs.mu.Lock()
	name := strings.TrimSpace(cursorSubs.byChild[raw].Name)
	cursorSubs.mu.Unlock()
	return firstOf(name, meta.subagentName)
}

// cursorDesktopRunMeta reads archived/subagent flags and run status for raw from state.vscdb.
func cursorDesktopRunMeta(raw string) cursorDeskMeta {
	cursorSubs.mu.Lock()
	_, subagent := cursorSubs.byChild[raw]
	cursorSubs.mu.Unlock()
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return cursorDeskMeta{subagent: subagent}
	}
	cursorFlagsCache.Lock()
	if cursorFlagsCache.stamp != stamp {
		cursorFlagsCache.stamp = stamp
		cursorFlagsCache.m = map[string]cursorDeskMeta{}
	}
	if meta, ok := cursorFlagsCache.m[raw]; ok {
		cursorFlagsCache.Unlock()
		meta.subagent = subagent || meta.subagent
		return meta
	}
	cursorFlagsCache.Unlock()

	var meta cursorDeskMeta
	if db, err := openCursorDesktop(); err == nil {
		var arch, sub, hdrUpd int64
		var hdrVal string
		if db.QueryRow(`SELECT COALESCE(isArchived,0), COALESCE(isSubagent,0), MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0)), COALESCE(value,'') FROM composerHeaders WHERE composerId=? LIMIT 1`, raw).Scan(&arch, &sub, &hdrUpd, &hdrVal) == nil {
			meta.archived = arch != 0
			meta.subagent = sub != 0
			meta.lastUpdatedAt = hdrUpd
			if hdrVal != "" {
				var h struct {
					Name         string `json:"name"`
					SubagentInfo struct {
						ParentComposerID         string `json:"parentComposerId"`
						RootParentConversationID string `json:"rootParentConversationId"`
					} `json:"subagentInfo"`
				}
				if json.Unmarshal([]byte(hdrVal), &h) == nil {
					meta.subagentName = strings.TrimSpace(h.Name)
					if h.SubagentInfo.ParentComposerID != "" || h.SubagentInfo.RootParentConversationID != "" {
						meta.subagent = true
						if rootID, rootName, rootWs, ok := cursorResolveRootDB(db, raw, h.SubagentInfo.ParentComposerID, h.SubagentInfo.RootParentConversationID); ok && rootID != "" {
							meta.parentID = rootID
							meta.parentTitle = strings.TrimSpace(rootName)
							meta.parentWs = rootWs
						} else {
							meta.parentID = firstOf(h.SubagentInfo.RootParentConversationID, h.SubagentInfo.ParentComposerID)
						}
					}
				}
			}
		}
		var st string
		var unf, dataUpd int64
		if db.QueryRow(`SELECT COALESCE(json_extract(value,'$.status'),''), COALESCE(json_extract(value,'$.unfinishedRunAt'),0), COALESCE(json_extract(value,'$.lastUpdatedAt'),0) FROM cursorDiskKV WHERE key=? LIMIT 1`, "composerData:"+raw).Scan(&st, &unf, &dataUpd) == nil {
			meta.status = st
			meta.unfinishedRunAt = unf
			if dataUpd > meta.lastUpdatedAt {
				meta.lastUpdatedAt = dataUpd
			}
		}
		db.Close()
	}
	cursorFlagsCache.Lock()
	if cursorFlagsCache.stamp == stamp {
		cursorFlagsCache.m[raw] = meta
	}
	cursorFlagsCache.Unlock()
	meta.subagent = subagent || meta.subagent
	return meta
}

// cursorDesktopChatFlags reports whether raw is archived or a subagent chat.
func cursorDesktopChatFlags(raw string) (archived, subagent bool) {
	m := cursorDesktopRunMeta(raw)
	return m.archived, m.subagent
}

// cursorChatState reports delivery and approval modes for a Cursor desktop chat.
func cursorChatState(raw string) map[string]any {
	cursorMsgs.Lock()
	loadCursorQueueLocked()
	q := append([]string{}, cursorMsgs.q[raw]...)
	open := cursorMsgs.holds[raw] != nil
	since := cursorMsgs.since[raw]
	cursorMsgs.Unlock()

	now := time.Now()
	official := cursorOfficialBridge()
	ext := cursorExtWindows(now) > 0
	deskConn, deskTrusted, cursorRunning, deskReady := deskAXStatus(now)
	fullAuto := cursorDesktopFullAuto()
	s := sessionFor(sid(ToolCursor, raw))
	running := (s != nil && s.State == StateRunning) || cursorActiveWakelock(raw)
	meta := cursorDesktopRunMeta(raw)
	archived, subagent := meta.archived, meta.subagent
	draft := cursorIsDraftID(raw)
	unsendable := draft || archived || subagent
	subRunning := !unsendable && cursorHasRunningSubagents(raw)
	stopInfo, stopped, _ := cursorEffectiveStop(raw, running, subRunning, open, meta)
	if unsendable {
		stopped = false
		stopInfo = cursorStopInfo{}
	}

	host := !unsendable && !deskReady && !running && !open && !subRunning && cursorAgentHostDaemonAvailable() && cursorHostHasSession(raw)
	deliveryMode := "idle"
	if !unsendable {
		switch {
		case official:
			deliveryMode = "official-bridge"
		case open:
			deliveryMode = "hook-hold"
		case running:
			deliveryMode = "running-queue"
		case host:
			deliveryMode = "agent-host"
		case deskReady:
			deliveryMode = "desk-ax"
		case ext:
			deliveryMode = "classic-ext"
		case subRunning:
			deliveryMode = "running-queue"
		}
	}

	approvalMode := "manual"
	switch {
	case fullAuto:
		approvalMode = "hook-gate"
	case ext:
		approvalMode = "classic-ext"
	case deskReady:
		approvalMode = "desk-ax"
	}

	out := map[string]any{
		"sessionId":       sid(ToolCursor, raw),
		"listening":       open,
		"listeningSince":  since,
		"queued":          q,
		"cursorQueued":    cursorNativeQueue(raw),
		"bridge":          ext,
		"officialBridge":  official,
		"extInstalled":    cursorExtInstalled(),
		"deskAx":          deskReady,
		"deskConnected":   deskConn,
		"deskAxTrusted":   deskTrusted,
		"cursorRunning":   cursorRunning,
		"fullAuto":        fullAuto,
		"subagentRunning": subRunning,
		"deliveryMode":    deliveryMode,
		"approvalMode":    approvalMode,
		"canContinueAcp":  cursorACPInstalled(),
		"canSend":         !unsendable && (open || official || running || deskReady || ext || subRunning || host),
		"stopped":         stopped,
		"stopStatus":      stopInfo.Status,
		"stopReason":      stopInfo.Reason,
		"stopDetail":      stopInfo.Detail,
		"stopReqId":       stopInfo.RequestID,
		"stoppedAt":       stopInfo.At,
		"canResume":       !unsendable && !running && (deskReady || ext),
		"isSubagent":      subagent,
		"archived":        archived,
		"draft":           draft,
	}
	if subagent {
		if parentRaw := cursorSubagentParentFor(raw, meta); parentRaw != "" {
			parentSID := sid(ToolCursor, parentRaw)
			out["parentSessionId"] = parentSID
			out["parentTitle"] = firstOf(sessionTitle(parentSID), meta.parentTitle)
		}
	}
	return out
}

// cursorHoldMinutes: how long a finished turn may wait for a message; 0 turns waiting off.
func cursorHoldMinutes() int {
	if approvalStore == nil {
		return 30
	}
	approvalStore.mu.Lock()
	defer approvalStore.mu.Unlock()
	if v := approvalStore.settings.CursorHoldMin; v != nil {
		return max(0, min(*v, 55))
	}
	return 30
}

var cursorAway = func(raw string) bool {
	return threadOnScreen(sid(ToolCursor, raw), time.Now()) || macIdle() >= 30*time.Second || !cursorDesktopChatInFront(raw)
}

func upsertCursorUsage(st *Store, raw, model string, inTok, outTok, cacheRead, cacheWrite int64) {
	if st == nil || raw == "" || claudeOwnsID(raw) {
		return
	}
	hasTok := inTok > 0 || outTok > 0 || cacheRead > 0 || cacheWrite > 0
	if model == "" && !hasTok {
		return
	}
	u := UpsertInput{Tool: ToolCursor, SessionID: raw}
	if prev := st.Get(sid(ToolCursor, raw)); prev != nil {
		u.LastActivityAtOverride = prev.LastActivityAt
	}
	if model != "" {
		u.Model, u.HasModel = model, true
	}
	if hasTok {
		u.Tokens = &TokenUsage{Input: inTok, Output: outTok, CacheRead: cacheRead, CacheCreate: cacheWrite}
	}
	st.Upsert(u)
}

func handleCursorStop(w http.ResponseWriter, r *http.Request) {
	var p struct {
		ConversationID   string `json:"conversation_id"`
		SessionID        string `json:"session_id"`
		Status           string `json:"status"`
		CursorVersion    string `json:"cursor_version"`
		SubagentID       string `json:"subagent_id"`
		ParentAgentID    string `json:"parent_agent_id"`
		Model            string `json:"model"`
		InputTokens      int64  `json:"input_tokens"`
		OutputTokens     int64  `json:"output_tokens"`
		CacheReadTokens  int64  `json:"cache_read_tokens"`
		CacheWriteTokens int64  `json:"cache_write_tokens"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&p); err != nil {
		writeJSON(w, map[string]any{})
		return
	}
	raw := firstOf(p.ConversationID, p.SessionID)
	if raw == "" {
		writeJSON(w, map[string]any{})
		return
	}
	adoptCursorPane(raw)
	noteCursorHookPid(raw, r.URL.Query().Get("ppid"))
	upsertCursorUsage(store, raw, p.Model, p.InputTokens, p.OutputTokens, p.CacheReadTokens, p.CacheWriteTokens)
	markIdle := func() {
		if !claudeOwnsID(raw) {
			markCursorLivePromptSettled(raw, "")
		}
		if store != nil && !claudeOwnsID(raw) {
			store.SetState(ToolCursor, raw, StateIdle, "")
		}
		if approvalStore != nil {
			approvalStore.terminalEvent(ToolCursor, raw, "Stop", "")
		}
	}
	keepRunning := func() {
		if store != nil && !claudeOwnsID(raw) {
			store.SetState(ToolCursor, raw, StateRunning, "")
		}
	}
	// Subagent turns never hold for follow-up messages; holding one blocks the parent turn for 30 min.
	_, isSub := cursorDesktopChatFlags(raw)
	if p.ParentAgentID != "" || isSub {
		markIdle()
		publishCursorChat(raw)
		if parentID := firstOf(p.ParentAgentID, cursorSubagentParentFor(raw, cursorDesktopRunMeta(raw))); parentID != "" {
			publishCursorChat(parentID)
		}
		writeJSON(w, map[string]any{})
		return
	}
	// CLI runs in a reachable terminal; keep queued messages intact when a desktop turn aborts.
	if cursorFromCLI(p.CursorVersion) {
		markIdle()
		writeJSON(w, map[string]any{})
		return
	}
	if p.Status == "aborted" || p.Status == "error" {
		info := cursorStopInfo{Status: p.Status, At: time.Now().UnixMilli()}
		if p.Status == "error" {
			reason, detail, reqID := cursorRecentErrorDetails(raw, time.Now())
			info.Reason = firstOf(reason, "Turn stopped with an error")
			info.Detail = detail
			info.RequestID = reqID
		} else {
			info.Reason = "Turn was stopped"
		}
		cursorSetStopped(raw, info)
		markIdle()
		publishCursorChat(raw)
		if p.Status == "error" {
			publishV3("needs-you", "", nil)
			notifyCursorStopped(raw, info)
		}
		writeJSON(w, map[string]any{})
		return
	}
	if cursorClearStopped(raw) {
		if notifier != nil {
			notifier.Resolve("cursor-err:" + raw)
		}
		publishV3("needs-you", "", nil)
	}
	if m := cursorTake(raw); m != "" {
		keepRunning()
		writeJSON(w, map[string]any{"followup_message": m})
		publishCursorChat(raw)
		return
	}
	limit := time.Duration(cursorHoldMinutes()) * time.Minute
	if limit == 0 || !cursorAway(raw) {
		markIdle()
		if m := cursorTake(raw); m != "" {
			keepRunning()
			writeJSON(w, map[string]any{"followup_message": m})
			publishCursorChat(raw)
			return
		}
		writeJSON(w, map[string]any{})
		return
	}
	hold := &cursorHold{ch: make(chan struct{}, 1)}
	cursorMsgs.Lock()
	loadCursorQueueLocked()
	if len(cursorMsgs.q[raw]) > 0 {
		m := strings.Join(cursorMsgs.q[raw], "\n\n")
		delete(cursorMsgs.q, raw)
		saveCursorQueueLocked()
		cursorMsgs.Unlock()
		keepRunning()
		writeJSON(w, map[string]any{"followup_message": m})
		publishCursorChat(raw)
		return
	}
	if old := cursorMsgs.holds[raw]; old != nil {
		old.closeLocked() // a newer stop of the same chat replaces the older wait
	}
	cursorMsgs.holds[raw], cursorMsgs.since[raw] = hold, time.Now().UnixMilli()
	cursorMsgs.Unlock()
	markIdle()
	publishCursorChat(raw)
	defer func() {
		cursorMsgs.Lock()
		if cursorMsgs.holds[raw] == hold {
			delete(cursorMsgs.holds, raw)
			delete(cursorMsgs.since, raw)
			hold.closeLocked()
		}
		cursorMsgs.Unlock()
		publishCursorChat(raw)
	}()
	unregisterAndTake := func() string {
		cursorMsgs.Lock()
		defer cursorMsgs.Unlock()
		if cursorMsgs.holds[raw] != hold {
			return ""
		}
		delete(cursorMsgs.holds, raw)
		delete(cursorMsgs.since, raw)
		hold.closeLocked()
		loadCursorQueueLocked()
		if len(cursorMsgs.q[raw]) == 0 {
			return ""
		}
		m := strings.Join(cursorMsgs.q[raw], "\n\n")
		delete(cursorMsgs.q, raw)
		saveCursorQueueLocked()
		return m
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	present := 0
	for {
		select {
		case _, ok := <-hold.ch:
			if !ok {
				writeJSON(w, map[string]any{})
				return
			}
			cursorMsgs.Lock()
			loadCursorQueueLocked()
			if len(cursorMsgs.q[raw]) > 0 {
				m := strings.Join(cursorMsgs.q[raw], "\n\n")
				delete(cursorMsgs.q, raw)
				saveCursorQueueLocked()
				if cursorMsgs.holds[raw] == hold {
					delete(cursorMsgs.holds, raw)
					delete(cursorMsgs.since, raw)
					hold.closeLocked()
				}
				cursorMsgs.Unlock()
				keepRunning()
				writeJSON(w, map[string]any{"followup_message": m})
				return
			}
			cursorMsgs.Unlock()
		case <-tick.C:
			// Someone works in Cursor on the Mac again: end the hold within about 10 s.
			if cursorAway(raw) {
				present = 0
			} else if present++; present >= 3 {
				if m := unregisterAndTake(); m != "" {
					keepRunning()
					writeJSON(w, map[string]any{"followup_message": m})
					return
				}
				writeJSON(w, map[string]any{})
				return
			}
		case <-deadline.C:
			if m := unregisterAndTake(); m != "" {
				keepRunning()
				writeJSON(w, map[string]any{"followup_message": m})
				return
			}
			writeJSON(w, map[string]any{})
			return
		case <-r.Context().Done():
			// Never consume queued messages on a disconnected hook; keep them for the next turn/retry.
			cursorMsgs.Lock()
			removed := cursorMsgs.holds[raw] == hold
			if removed {
				delete(cursorMsgs.holds, raw)
				delete(cursorMsgs.since, raw)
				hold.closeLocked()
			}
			cursorMsgs.Unlock()
			if removed {
				publishCursorChat(raw)
			}
			return
		}
	}
}

// cursorSend delivers a message to a Cursor desktop chat across all available tiers.
func cursorDesktopListRequest() *CursorDaemonListSessionsRequest {
	all := true
	return &CursorDaemonListSessionsRequest{AllWorkspaces: &all}
}

func cursorHostIdleTarget(list *CursorDaemonListSessionsResponse, raw string) bool {
	if list == nil || raw == "" {
		return false
	}
	for _, s := range list.Sessions {
		if s.SessionID == raw {
			return s.RunningTurnID == "" && len(s.QueuedTurnIDs) == 0 && len(s.Parent) == 0 &&
				s.ManagerSessionID == "" && (s.Marks == nil || !s.Marks.IsArchived)
		}
	}
	return false
}

func cursorSend(raw, text string) (string, int, error) {
	return cursorSendWithMode(raw, text, "")
}

func cursorSendWithMode(raw, text, deliveryMode string) (string, int, error) {
	if strings.TrimSpace(text) == "" {
		return "", http.StatusBadRequest, errors.New("text required")
	}
	if len(text) > cursorMsgMax {
		return "", http.StatusRequestEntityTooLarge, errors.New("the message is too long for Cursor (32 KB at most)")
	}
	switch deliveryMode {
	case "", "send", "queue", "steer":
	default:
		return "", http.StatusBadRequest, errors.New("deliveryMode must be send, queue or steer")
	}
	archived, subagent := cursorDesktopChatFlags(raw)
	if cursorIsDraftID(raw) || archived || subagent {
		return "", http.StatusConflict, errors.New("cannot send to an archived chat, empty draft, or subagent")
	}
	s := sessionFor(sid(ToolCursor, raw))
	cwd := ""
	if s != nil {
		cwd = s.Cwd
	}
	title := sessionTitle(sid(ToolCursor, raw))
	now := time.Now()
	promptBaseline := captureCursorPromptBaseline(raw)

	clearOnSend := func() {
		if cursorClearStopped(raw) {
			publishCursorChat(raw)
			publishV3("needs-you", "", nil)
		}
	}

	// Tier 1: Cursor's direct desktopBridge Unix socket (zero focus steal for send, queue, and steer).
	if cursorOfficialBridge() {
		if st, err := cursorBridgeSend(raw, text, deliveryMode == "steer"); err == nil {
			clearOnSend()
			if st == "sent" {
				recordCursorLivePromptWithBaseline(raw, "", text, 0, time.Now().UnixMilli(), promptBaseline)
			}
			return st, http.StatusOK, nil
		} else if !errors.Is(err, errNoCursorDesktopBridge) {
			return "", http.StatusBadGateway, err
		}
	}
	// Explicit steer fallback via desk AX when desktopBridge is absent or declined the thread.
	if deliveryMode == "steer" && deskAXReady(now) {
		if err := deskAXRunOp(deskAXOp{Op: "send", ComposerID: raw, TargetTabID: raw, Title: title, Text: text, DeliveryMode: "steer"}, 15*time.Second); err == nil {
			clearOnSend()
			recordCursorLivePromptWithBaseline(raw, "", text, 0, time.Now().UnixMilli(), promptBaseline)
			return "sent", http.StatusOK, nil
		} else {
			return "", http.StatusBadGateway, err
		}
	}
	// Tier 2: live stop-hook hold or running turn queue (atomic under cursorMsgs.Lock).
	running := (s != nil && s.State == StateRunning) || cursorActiveWakelock(raw)
	cursorMsgs.Lock()
	loadCursorQueueLocked()
	if h := cursorMsgs.holds[raw]; h != nil {
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		saveCursorQueueLocked()
		h.signalLocked()
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "sent", http.StatusOK, nil
	}
	if running {
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		saveCursorQueueLocked()
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "queued", http.StatusOK, nil
	}
	cursorMsgs.Unlock()
	// Tier 3: signed AgentMonitor.app Accessibility bridge for idle Glass or Classic chats.
	if deskAXReady(now) {
		op := deskAXOp{Op: "send", ComposerID: raw, TargetTabID: raw, Title: title, Text: text}
		if deliveryMode != "" && deliveryMode != "send" {
			op.DeliveryMode = deliveryMode
		}
		if err := deskAXRunOp(op, 15*time.Second); err == nil {
			clearOnSend()
			if deliveryMode == "queue" {
				return "queued", http.StatusOK, nil
			}
			recordCursorLivePromptWithBaseline(raw, "", text, 0, time.Now().UnixMilli(), promptBaseline)
			return "sent", http.StatusOK, nil
		} else {
			return "", http.StatusBadGateway, err
		}
	}
	if info, ok := cursorAgentHostDaemonSocket(); ok && deliveryMode != "steer" && cursorHostHasSession(raw) && !cursorHasRunningSubagents(raw) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client := NewCursorDaemonClient(info.SocketPath)
		defer client.Close()
		list, err := client.ListSessions(ctx, cursorDesktopListRequest())
		if err == nil && cursorHostIdleTarget(list, raw) {
			if code, err := wave5CheckSendAllowed(sid(ToolCursor, raw)); err != nil {
				return "", code, err
			}
			resp, err := client.SendMessage(ctx, &CursorDaemonSendMessageRequest{SessionID: raw, Text: text})
			if err != nil || resp == nil || strings.TrimSpace(resp.TurnID) == "" {
				return "", http.StatusBadGateway, errors.New("Agent host delivery unknown. Check the thread before sending again")
			}
			clearOnSend()
			recordCursorLivePromptWithBaseline(raw, resp.TurnID, text, 0, time.Now().UnixMilli(), promptBaseline)
			if resp.DeliveredAs == CursorDaemonSendDeliveryQueue {
				return "queued", http.StatusOK, nil
			}
			return "sent", http.StatusOK, nil
		}
	}
	// Tier 3b: cursor-ext send fallback for Classic IDE windows.
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun("send", raw, text, cwd, true, 12*time.Second); err == nil {
			clearOnSend()
			recordCursorLivePromptWithBaseline(raw, "", text, 0, time.Now().UnixMilli(), promptBaseline)
			return "sent", http.StatusOK, nil
		} else {
			return "", http.StatusBadGateway, err
		}
	}
	// Tier 4: background subagents are still running, so queue for the parent's wake-up turn.
	if cursorHasRunningSubagents(raw) {
		cursorMsgs.Lock()
		loadCursorQueueLocked()
		if h := cursorMsgs.holds[raw]; h != nil {
			cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
			saveCursorQueueLocked()
			h.signalLocked()
			cursorMsgs.Unlock()
			publishCursorChat(raw)
			return "sent", http.StatusOK, nil
		}
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		saveCursorQueueLocked()
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "queued", http.StatusOK, nil
	}
	return "", http.StatusConflict, errors.New("this Cursor chat is idle. Open AgentMonitor.app with Accessibility enabled to send to idle Cursor chats, or use Continue in Cursor ACP")
}

// cursorStopChat stops an active Cursor chat via cursor-ext or desk AX, routing subagents to stop-subagent.
func cursorStopChat(raw string) (int, error) {
	now := time.Now()
	meta := cursorDesktopRunMeta(raw)
	if meta.subagent {
		parentRaw := cursorSubagentParentFor(raw, meta)
		if parentRaw == "" {
			return http.StatusConflict, errors.New("cannot locate parent Cursor chat for this subagent")
		}
		if !deskAXReady(now) {
			return http.StatusBadGateway, errCursorBridgeOff
		}
		parentTitle := firstOf(sessionTitle(sid(ToolCursor, parentRaw)), meta.parentTitle)
		subName := cursorSubagentNameFor(raw, meta)
		if err := deskAXRunOp(deskAXOp{
			Op:           "stop-subagent",
			ComposerID:   parentRaw,
			TargetTabID:  parentRaw,
			Title:        parentTitle,
			SubagentID:   raw,
			SubagentName: subName,
		}, 12*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
		publishCursorChat(raw)
		publishCursorChat(parentRaw)
		return http.StatusOK, nil
	}
	s := sessionFor(sid(ToolCursor, raw))
	cwd := ""
	if s != nil {
		cwd = s.Cwd
	}
	title := sessionTitle(sid(ToolCursor, raw))
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun("stop", raw, "", cwd, true, 8*time.Second); err == nil {
			return http.StatusOK, nil
		} else if !deskAXReady(now) {
			return http.StatusBadGateway, err
		}
	}
	if deskAXReady(now) {
		if err := deskAXRunOp(deskAXOp{Op: "stop", ComposerID: raw, TargetTabID: raw, Title: title}, 10*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
		return http.StatusOK, nil
	}
	return http.StatusBadGateway, errCursorBridgeOff
}

// cursorStopSubagents stops all running subagents on a Cursor parent composer via desk AX.
func cursorStopSubagents(raw string) (int, error) {
	meta := cursorDesktopRunMeta(raw)
	if cursorIsDraftID(raw) || meta.archived || meta.subagent {
		return http.StatusConflict, errors.New("stop-subagents requires an active parent Cursor chat")
	}
	now := time.Now()
	if !deskAXReady(now) {
		return http.StatusBadGateway, errCursorBridgeOff
	}
	title := sessionTitle(sid(ToolCursor, raw))
	if err := deskAXRunOp(deskAXOp{
		Op:          "stop-all-subagents",
		ComposerID:  raw,
		TargetTabID: raw,
		Title:       title,
	}, 12*time.Second); err != nil {
		return http.StatusBadGateway, err
	}
	publishCursorChat(raw)
	return http.StatusOK, nil
}

func cursorAfterResume(raw string) {
	cursorClearStopped(raw)
	if notifier != nil {
		notifier.Resolve("cursor-err:" + raw)
	}
	if store != nil && !claudeOwnsID(raw) {
		store.SetState(ToolCursor, raw, StateRunning, "")
	}
	publishCursorChat(raw)
	publishV3("needs-you", "", nil)
}

// cursorResumeChat resumes a stopped Cursor chat via desk AX (clicking Resume/Try again) or cursor-ext.
func cursorResumeChat(raw, key string) (int, bool, bool, error) {
	meta := cursorDesktopRunMeta(raw)
	if cursorIsDraftID(raw) || meta.archived || meta.subagent {
		return http.StatusConflict, false, false, errors.New("cannot resume an archived chat, empty draft, or subagent")
	}
	cursorMsgs.Lock()
	open := cursorMsgs.holds[raw] != nil
	cursorMsgs.Unlock()
	s := sessionFor(sid(ToolCursor, raw))
	wakelock := cursorActiveWakelock(raw)
	running := (s != nil && s.State == StateRunning) || wakelock
	subRunning := cursorHasRunningSubagents(raw)
	stopInfo, hasActiveStop, _ := cursorEffectiveStop(raw, running, subRunning, open, meta)

	key = strings.TrimSpace(key)
	if key != "" {
		if !hasActiveStop || cursorResumeKey(raw, stopInfo) != key {
			return http.StatusConflict, false, true, errors.New("that stop is no longer active")
		}
	}
	if wakelock {
		cursorMarkAlreadyRunning(raw)
		return http.StatusOK, true, false, nil
	}
	now := time.Now()
	cwd := ""
	if s != nil {
		cwd = s.Cwd
	}
	title := sessionTitle(sid(ToolCursor, raw))
	var lastErr error
	if deskAXReady(now) {
		if err := deskAXRunOp(deskAXOp{Op: "resume", ComposerID: raw, TargetTabID: raw, Title: title}, 15*time.Second); err == nil {
			cursorAfterResume(raw)
			return http.StatusOK, false, false, nil
		} else {
			low := strings.ToLower(err.Error())
			if strings.Contains(low, "already running") {
				cursorMarkAlreadyRunning(raw)
				return http.StatusOK, true, false, nil
			}
			// Guard Continue fallback: only send it when an active stopped run exists and the chat is not running.
			if strings.Contains(low, "no active resume or try again button") {
				if !hasActiveStop || running {
					return http.StatusConflict, false, true, errors.New("no active stopped run to resume")
				}
				nowRunning := cursorActiveWakelock(raw)
				if cur := sessionFor(sid(ToolCursor, raw)); cur != nil && cur.State == StateRunning {
					nowRunning = true
				}
				if nowRunning {
					cursorMarkAlreadyRunning(raw)
					return http.StatusOK, true, false, nil
				}
				if _, code, serr := cursorSendWithMode(raw, "Continue", "send"); serr == nil && code == http.StatusOK {
					cursorAfterResume(raw)
					return http.StatusOK, false, false, nil
				}
			}
			lastErr = err
		}
	}
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun("resume", raw, "", cwd, true, 10*time.Second); err == nil {
			cursorAfterResume(raw)
			return http.StatusOK, false, false, nil
		} else if lastErr == nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return http.StatusBadGateway, false, false, lastErr
	}
	return http.StatusBadGateway, false, false, errCursorBridgeOff
}

// cursorNativeQueueAction steers, edits, removes, or moves a native queued item in Cursor.
func cursorNativeQueueAction(raw, action string, index *int, text string) (int, error) {
	switch action {
	case "steer", "send_now", "edit", "remove", "move_to_new_chat":
	default:
		return http.StatusBadRequest, errors.New("action must be steer, send_now, edit, remove or move_to_new_chat")
	}
	if action == "edit" && strings.TrimSpace(text) == "" {
		return http.StatusBadRequest, errors.New("text required for edit")
	}
	now := time.Now()
	s := sessionFor(sid(ToolCursor, raw))
	cwd := ""
	if s != nil {
		cwd = s.Cwd
	}
	title := sessionTitle(sid(ToolCursor, raw))
	var match []string
	items := cursorNativeQueue(raw)
	idx := 0
	if index != nil {
		idx = *index
	}
	if idx >= 0 && idx < len(items) {
		if snippet := strings.TrimSpace(items[idx].Text); snippet != "" {
			match = []string{snippet}
		}
	}
	// Skip dead composer.queue.* VS Code commands when desk AX is ready; fall back to ext only if desk AX is off.
	if deskAXReady(now) {
		if err := deskAXRunOp(deskAXOp{
			Op: "queueAction", ComposerID: raw, TargetTabID: raw, Title: title, Action: action, Index: index, Text: text, Match: match,
		}, 12*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
		if cursorNativeQueueSettle > 0 {
			time.Sleep(cursorNativeQueueSettle)
		}
		clearCursorNativeQueueCache(raw)
		publishCursorChat(raw)
		return http.StatusOK, nil
	}
	extOp := map[string]string{
		"steer":            "queueSteer",
		"send_now":         "queueInterrupt",
		"move_to_new_chat": "queueMoveToNewChat",
	}[action]
	if extOp != "" && cursorExtWindows(now) > 0 {
		if err := cursorExtRunWithIndex(extOp, raw, text, cwd, index, true, 8*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
		if cursorNativeQueueSettle > 0 {
			time.Sleep(cursorNativeQueueSettle)
		}
		clearCursorNativeQueueCache(raw)
		publishCursorChat(raw)
		return http.StatusOK, nil
	}
	return http.StatusBadGateway, errCursorBridgeOff
}

// cursorBridgeSend posts sendMessage directly to Cursor's desktopBridge Unix socket.
func cursorBridgeSend(raw, text string, force bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := cursorDesktopBridgeSend(ctx, raw, text, force)
	if err != nil {
		return "", err
	}
	switch res.Status {
	case "submitted":
		return "sent", nil
	case "queued":
		return "queued", nil
	case "not-sendable":
		return "", errors.New("desktopBridge not-sendable: " + firstOf(res.Reason, "thread cannot accept messages"))
	case "unknown-thread":
		return "", errNoCursorDesktopBridge
	case "error":
		return "", errors.New("Cursor delivery unknown. Check the thread before sending again")
	default:
		return "", errors.New("Cursor delivery unknown. Check the thread before sending again")
	}
}

// cursorContinueACP hands a Cursor chat off to a headless driven Cursor ACP thread, using session/load for CLI sessions.
func cursorContinueACP(raw, followUp string) (*OThread, int, error) {
	if orchMgr == nil || !cursorACPInstalled() {
		return nil, http.StatusServiceUnavailable, errors.New("Cursor ACP (cursor-agent) is not installed on this Mac")
	}
	storeID := sid(ToolCursor, raw)
	s := sessionFor(storeID)
	cwd := ""
	title := ""
	if s != nil {
		cwd = s.Cwd
		title = s.Title
	}
	if cwd == "" {
		meta := cursorDesktopRunMeta(raw)
		if meta.subagent {
			if parentRaw := cursorSubagentParentFor(raw, meta); parentRaw != "" {
				if ps := sessionFor(sid(ToolCursor, parentRaw)); ps != nil && ps.Cwd != "" {
					cwd = ps.Cwd
				} else if meta.parentWs != "" {
					cwd = cursorWorkspaceFolder(meta.parentWs)
				}
			}
		}
	}
	if cwd == "" {
		cwd = homeDir()
	}
	if !isCursorDesktopPath(raw) && ((s != nil && cursorCLIChat(s)) || (s == nil && cursorChatExists(raw))) {
		if existing := orchMgr.DrivenID(raw); existing != "" {
			if th, err := orchMgr.store.Thread(existing); err == nil && th.Status != "closed" {
				if strings.TrimSpace(followUp) != "" {
					if _, err := orchMgr.Send(existing, strings.TrimSpace(followUp)); err != nil {
						return nil, http.StatusBadGateway, err
					}
				}
				th, err := orchMgr.store.Thread(existing)
				if err != nil {
					return nil, http.StatusBadGateway, err
				}
				return th, http.StatusOK, nil
			}
		}
		if err := orchMgr.spendGate(""); err != nil {
			return nil, http.StatusPaymentRequired, err
		}
		prompt := strings.TrimSpace(followUp)
		if prompt == "" {
			prompt = "Review our earlier conversation and tell me the current status and next step."
		}
		th, err := orchMgr.newThread(orchCreate{
			Agent:          "cursor",
			Cwd:            cwd,
			Prompt:         prompt,
			PermissionMode: "manual",
		}, raw)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		th.Title = firstOf(orchTitle(title), orchTitle(prompt))
		th.Status = "starting"
		if err := orchMgr.insertOrDrop(th); err != nil {
			return nil, http.StatusBadGateway, err
		}
		th, err = orchMgr.startThread(th.ID, prompt)
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		return th, http.StatusOK, nil
	}
	sPath := ""
	if s != nil {
		sPath = s.TranscriptPath
	}
	items, _, _ := cursorReadItems(storeID, firstOf(sPath, cursorDeskPrefix+raw))
	prompt := buildCursorHandoffPrompt(title, items, followUp)
	th, err := orchMgr.CreateThread(orchCreate{
		Agent:          "cursor",
		Cwd:            cwd,
		Prompt:         prompt,
		PermissionMode: "manual",
	})
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	return th, http.StatusOK, nil
}

// buildCursorHandoffPrompt builds a bounded context summary of recent turns for Cursor ACP continuation.
func buildCursorHandoffPrompt(title string, items []*OItem, followUp string) string {
	const maxContextChars = 12000
	var turns []string
	for _, it := range items {
		txt := strings.TrimSpace(it.Text)
		if txt == "" {
			continue
		}
		role := ""
		switch it.Kind {
		case "user":
			role = "User"
		case "agent":
			role = "Assistant"
		default:
			continue
		}
		if len(txt) > 2000 {
			txt = txt[:2000] + "\n...[truncated]"
		}
		turns = append(turns, fmt.Sprintf("%s:\n%s", role, txt))
	}
	if len(turns) > 8 {
		turns = turns[len(turns)-8:]
	}
	var b strings.Builder
	b.WriteString("Continuing an earlier Cursor Desktop conversation")
	if title != "" {
		fmt.Fprintf(&b, " (%s)", title)
	}
	b.WriteString(".\n\n")
	if len(turns) > 0 {
		b.WriteString("Recent conversation context:\n")
		used := 0
		for _, t := range turns {
			if used+len(t) > maxContextChars {
				break
			}
			b.WriteString(t)
			b.WriteString("\n\n")
			used += len(t)
		}
	}
	followUp = strings.TrimSpace(followUp)
	if followUp == "" {
		b.WriteString("New request:\nReview the context above and tell me the current status and next step.")
	} else {
		b.WriteString("New request:\n")
		b.WriteString(followUp)
	}
	return b.String()
}

// cursorOpen shows the chat in Cursor and copies the text, routing subagents through their parent chat.
func cursorOpen(raw, text string) error {
	cwd := ""
	title := ""
	if s := sessionFor(sid(ToolCursor, raw)); s != nil {
		cwd = s.Cwd
		title = s.Title
	}
	meta := cursorDesktopRunMeta(raw)
	parentRaw := ""
	if meta.subagent {
		parentRaw = cursorSubagentParentFor(raw, meta)
	}
	if meta.subagent && parentRaw != "" {
		parentTitle := firstOf(sessionTitle(sid(ToolCursor, parentRaw)), meta.parentTitle)
		subName := cursorSubagentNameFor(raw, meta)
		if text == "" && deskAXReady(time.Now()) {
			if err := deskAXRunOp(deskAXOp{
				Op:           "open",
				ComposerID:   parentRaw,
				TargetTabID:  parentRaw,
				Title:        parentTitle,
				SubagentID:   raw,
				SubagentName: subName,
			}, 10*time.Second); err == nil {
				return nil
			}
		}
		if cursorExtWindows(time.Now()) > 0 {
			if text != "" {
				if err := cursorExtRun("clipboard", "", text, cwd, false, 5*time.Second); err != nil {
					return err
				}
			}
			return cursorExtRun("open", parentRaw, "", cwd, false, 8*time.Second)
		}
		return cursorOpenPlain(text)
	}
	if cursorExtWindows(time.Now()) > 0 {
		if text != "" {
			if err := cursorExtRun("clipboard", "", text, cwd, false, 5*time.Second); err != nil {
				return err
			}
		}
		return cursorExtRun("open", raw, "", cwd, false, 8*time.Second)
	}
	if text == "" && deskAXReady(time.Now()) {
		if err := deskAXRunOp(deskAXOp{Op: "open", ComposerID: raw, TargetTabID: raw, Title: title}, 8*time.Second); err == nil {
			return nil
		}
	}
	return cursorOpenPlain(text)
}

// cursorOpenPlain works without the extension: the Agent Window loads none. It copies the text and shows Cursor.
var cursorOpenPlain = func(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if text != "" {
		cp := exec.CommandContext(ctx, "/usr/bin/pbcopy")
		cp.Stdin = strings.NewReader(text)
		if err := cp.Run(); err != nil {
			return errors.New("the text was not copied on the Mac: " + err.Error())
		}
	}
	if bundle := cursorDesktopAppBundlePath(); bundle != "" {
		if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", bundle).Run(); err == nil {
			return nil
		}
	}
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-b", cursorDesktopBundle).Run(); err != nil {
		return errors.New("Cursor did not open on the Mac: " + err.Error())
	}
	return nil
}

func cursorExtInstalled() bool {
	m, _ := filepath.Glob(filepath.Join(homeDir(), ".cursor", "extensions", "agent-monitor.agent-monitor-cursor-*"))
	return len(m) > 0
}

func registerCursorSendRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/approvals/hook/cursor-stop", handleCursorStop)
	mux.HandleFunc("GET /api/cursor/chat/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, cursorChatState(strings.TrimPrefix(r.PathValue("id"), "cursor:")))
	})
	mux.HandleFunc("POST /api/cursor/chat/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimPrefix(r.PathValue("id"), "cursor:")
		action := r.PathValue("action")
		var in struct {
			CommandID    string `json:"commandId"`
			Text         string `json:"text"`
			Index        *int   `json:"index"`
			DeliveryMode string `json:"deliveryMode"`
			Action       string `json:"action"`
			Key          string `json:"key"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, cursorMsgMax+4096)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		switch action {
		case "send":
			thread := sid(ToolCursor, raw)
			if !checkGeneration(w, r, thread) {
				return
			}
			receipt, err := watchedDelivery(r, thread, in.CommandID, "cursor", in, func() (string, error) {
				st, code, err := cursorSendWithMode(raw, in.Text, strings.ToLower(strings.TrimSpace(in.DeliveryMode)))
				if err != nil {
					return "", &orchHTTPError{code, err.Error()}
				}
				return st, nil
			})
			if err != nil {
				var he *orchHTTPError
				if errors.As(err, &he) {
					writeJSONStatus(w, he.code, map[string]any{"error": he.msg, "idle": he.code == http.StatusConflict && receipt.State == "failed"})
				} else {
					orchWriteErr(w, err)
				}
				return
			}
			writeJSON(w, map[string]any{"status": receipt.Mode, "receipt": receipt})
		case "stop":
			code, err := cursorStopChat(raw)
			if err != nil {
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "stop-subagents":
			code, err := cursorStopSubagents(raw)
			if err != nil {
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "resume":
			code, alreadyRunning, alreadyResolved, err := cursorResumeChat(raw, in.Key)
			if err != nil {
				resp := map[string]any{"ok": false, "error": err.Error()}
				if alreadyResolved {
					resp["alreadyResolved"] = true
				}
				writeJSONStatus(w, code, resp)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "alreadyRunning": alreadyRunning})
		case "dismiss-stop":
			cursorDismissStopped(raw)
			if notifier != nil {
				notifier.Resolve("cursor-err:" + raw)
			}
			writeJSON(w, map[string]any{"ok": true})
		case "native-queue":
			code, err := cursorNativeQueueAction(raw, strings.ToLower(strings.TrimSpace(in.Action)), in.Index, in.Text)
			if err != nil {
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "continue-acp":
			th, code, err := cursorContinueACP(raw, in.Text)
			if err != nil {
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"thread": th})
		case "open":
			if err := cursorOpen(raw, in.Text); err != nil {
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "plain": cursorExtWindows(time.Now()) == 0})
		case "remove":
			if in.Index == nil && in.Text == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "index or text required"})
				return
			}
			idx := -1
			if in.Index != nil {
				idx = *in.Index
			}
			if !cursorRemoveItem(raw, idx, in.Text) {
				writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "queued item no longer exists"})
				return
			}
			writeJSON(w, map[string]any{"ok": true})
		case "clear":
			cursorTake(raw)
			publishCursorChat(raw)
			writeJSON(w, map[string]any{"ok": true})
		case "release":
			cursorMsgs.Lock()
			if h := cursorMsgs.holds[raw]; h != nil {
				delete(cursorMsgs.holds, raw)
				h.closeLocked()
			}
			delete(cursorMsgs.since, raw)
			cursorMsgs.Unlock()
			publishCursorChat(raw)
			writeJSON(w, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	})
}

// ── how long since the last keyboard or mouse input on this Mac ──

var hidIdleRe = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

var macIdleCache struct {
	sync.Mutex
	at time.Time
	d  time.Duration
}

var macIdle = func() time.Duration {
	macIdleCache.Lock()
	defer macIdleCache.Unlock()
	if time.Since(macIdleCache.at) < 2*time.Second {
		return macIdleCache.d
	}
	macIdleCache.at = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-c", "IOHIDSystem", "-d", "4").Output()
	if err != nil {
		macIdleCache.d = 0
		return 0
	}
	if m := hidIdleRe.FindSubmatch(out); m != nil {
		if ns, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
			macIdleCache.d = time.Duration(ns)
			return macIdleCache.d
		}
	}
	macIdleCache.d = 0
	return 0
}
