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
	q     map[string][]string    // chat id -> messages waiting for the turn to end
	holds map[string]*cursorHold // chat id -> an open stop hook, woken when a message arrives
	since map[string]int64       // chat id -> when its stop hook started to wait
}{q: map[string][]string{}, holds: map[string]*cursorHold{}, since: map[string]int64{}}

func publishCursorChat(raw string) {
	publishV3Event(V3Event{
		"kind":    "cursor",
		"key":     sid(ToolCursor, raw),
		"payload": cursorChatState(raw),
	})
}

func cursorQueue(raw, text string) {
	cursorMsgs.Lock()
	cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
	cursorMsgs.holds[raw].signalLocked()
	cursorMsgs.Unlock()
	publishCursorChat(raw)
}

func cursorTake(raw string) string {
	cursorMsgs.Lock()
	defer cursorMsgs.Unlock()
	m := cursorMsgs.q[raw]
	delete(cursorMsgs.q, raw)
	return strings.Join(m, "\n\n")
}

func cursorRemoveItem(raw string, idx int, expected string) bool {
	cursorMsgs.Lock()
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
		ID              string `json:"id"`
		Query           string `json:"query"`
		RichText        string `json:"richText"`
		QueuedAtMs      int64  `json:"queuedAtMs"`
		ContextOverride *struct {
			SelectedImages []json.RawMessage `json:"selectedImages"`
		} `json:"contextOverride"`
	}
	if json.Unmarshal(rawJSON, &rows) != nil || len(rows) == 0 {
		return []cursorNativeQueuedItem{}
	}
	out := make([]cursorNativeQueuedItem, 0, len(rows))
	for _, r := range rows {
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

var cursorFlagsCache = struct {
	sync.Mutex
	stamp string
	m     map[string][2]bool
}{m: map[string][2]bool{}}

// cursorDesktopChatFlags reports whether raw is archived or a subagent chat.
func cursorDesktopChatFlags(raw string) (archived, subagent bool) {
	cursorSubs.mu.Lock()
	_, subagent = cursorSubs.byChild[raw]
	cursorSubs.mu.Unlock()
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return false, subagent
	}
	cursorFlagsCache.Lock()
	if cursorFlagsCache.stamp != stamp {
		cursorFlagsCache.stamp = stamp
		cursorFlagsCache.m = map[string][2]bool{}
	}
	if fl, ok := cursorFlagsCache.m[raw]; ok {
		cursorFlagsCache.Unlock()
		return fl[0], subagent || fl[1]
	}
	cursorFlagsCache.Unlock()

	var dbArch, dbSub bool
	if db, err := openCursorDesktop(); err == nil {
		var arch, sub int64
		if db.QueryRow(`SELECT COALESCE(isArchived,0), COALESCE(isSubagent,0) FROM composerHeaders WHERE composerId=? LIMIT 1`, raw).Scan(&arch, &sub) == nil {
			dbArch, dbSub = arch != 0, sub != 0
		}
		db.Close()
	}
	cursorFlagsCache.Lock()
	if cursorFlagsCache.stamp == stamp {
		cursorFlagsCache.m[raw] = [2]bool{dbArch, dbSub}
	}
	cursorFlagsCache.Unlock()
	return dbArch, subagent || dbSub
}

// cursorChatState reports delivery and approval modes for a Cursor desktop chat.
func cursorChatState(raw string) map[string]any {
	cursorMsgs.Lock()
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
	running := s != nil && s.State == StateRunning
	archived, subagent := cursorDesktopChatFlags(raw)
	unsendable := cursorIsDraftID(raw) || archived || subagent
	subRunning := !unsendable && cursorHasRunningSubagents(raw)

	deliveryMode := "idle"
	if !unsendable {
		switch {
		case official:
			deliveryMode = "official-bridge"
		case open:
			deliveryMode = "hook-hold"
		case running:
			deliveryMode = "running-queue"
		case deskReady:
			deliveryMode = "desk-ax"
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

	return map[string]any{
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
		"canSend":         !unsendable && (open || official || running || deskReady || subRunning),
	}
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

func handleCursorStop(w http.ResponseWriter, r *http.Request) {
	var p struct {
		ConversationID string `json:"conversation_id"`
		SessionID      string `json:"session_id"`
		Status         string `json:"status"`
		CursorVersion  string `json:"cursor_version"`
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
	markIdle := func() {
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
	// CLI runs in a reachable terminal; aborted turns drop queued follow-ups instead of delivering them.
	if cursorFromCLI(p.CursorVersion) {
		markIdle()
		writeJSON(w, map[string]any{})
		return
	}
	if p.Status == "aborted" {
		had := cursorTake(raw) != ""
		markIdle()
		if had {
			publishCursorChat(raw)
		}
		writeJSON(w, map[string]any{})
		return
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
	if len(cursorMsgs.q[raw]) > 0 {
		m := strings.Join(cursorMsgs.q[raw], "\n\n")
		delete(cursorMsgs.q, raw)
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
		if len(cursorMsgs.q[raw]) == 0 {
			return ""
		}
		m := strings.Join(cursorMsgs.q[raw], "\n\n")
		delete(cursorMsgs.q, raw)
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
			if len(cursorMsgs.q[raw]) > 0 {
				m := strings.Join(cursorMsgs.q[raw], "\n\n")
				delete(cursorMsgs.q, raw)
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
func cursorSend(raw, text string) (string, int, error) {
	if strings.TrimSpace(text) == "" {
		return "", http.StatusBadRequest, errors.New("text required")
	}
	if len(text) > cursorMsgMax {
		return "", http.StatusRequestEntityTooLarge, errors.New("the message is too long for Cursor (32 KB at most)")
	}
	archived, subagent := cursorDesktopChatFlags(raw)
	if cursorIsDraftID(raw) || archived || subagent {
		return "", http.StatusConflict, errors.New("cannot send to an archived chat, empty draft, or subagent")
	}
	// Tier 1: Cursor's own desktopBridge when enabled.
	if cursorOfficialBridge() {
		if st, err := cursorBridgeSend(raw, text); err == nil {
			return st, http.StatusOK, nil
		}
	}
	// Tier 2: live stop-hook hold or running turn queue (atomic under cursorMsgs.Lock).
	s := sessionFor(sid(ToolCursor, raw))
	running := s != nil && s.State == StateRunning
	cursorMsgs.Lock()
	if h := cursorMsgs.holds[raw]; h != nil {
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		h.signalLocked()
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "sent", http.StatusOK, nil
	}
	if running {
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "queued", http.StatusOK, nil
	}
	cursorMsgs.Unlock()
	// Tier 3: signed AgentMonitor.app Accessibility bridge for idle Glass chats.
	if deskAXReady(time.Now()) {
		title := sessionTitle(sid(ToolCursor, raw))
		if err := deskAXRun("send", raw, title, text, 15*time.Second); err != nil {
			return "", http.StatusBadGateway, err
		}
		return "sent", http.StatusOK, nil
	}
	// Tier 4: background subagents are still running, so queue for the parent's wake-up turn.
	if cursorHasRunningSubagents(raw) {
		cursorMsgs.Lock()
		if h := cursorMsgs.holds[raw]; h != nil {
			cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
			h.signalLocked()
			cursorMsgs.Unlock()
			publishCursorChat(raw)
			return "sent", http.StatusOK, nil
		}
		cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
		cursorMsgs.Unlock()
		publishCursorChat(raw)
		return "queued", http.StatusOK, nil
	}
	return "", http.StatusConflict, errors.New("this Cursor chat is idle. Open AgentMonitor.app with Accessibility enabled to send to idle Cursor chats, or use Continue in Cursor ACP")
}

// cursorBridgeSend uses Cursor's own `cursor desktop send`, which reads its bridge token itself.
func cursorBridgeSend(raw, text string) (string, error) {
	bin := "/Applications/Cursor.app/Contents/Resources/app/bin/cursor"
	if _, err := os.Stat(bin); err != nil {
		if bin, err = exec.LookPath("cursor"); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "desktop", "send", raw, "--stdin", "--json")
	cmd.Stdin = strings.NewReader(text)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", err
	}
	var res struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(out.Bytes(), &res)
	switch res.Status {
	case "submitted":
		return "sent", nil
	case "queued":
		return "queued", nil
	}
	return "", errors.New("cursor desktop send: " + firstOf(res.Status, "no answer"))
}

// cursorContinueACP hands an idle Cursor desktop chat off to a headless driven Cursor ACP thread.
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
		cwd = homeDir()
	}
	items, _, _ := cursorDesktopItems(storeID, raw)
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

// cursorOpen shows the chat in Cursor and copies the text, for an idle chat the user finishes at the Mac.
func cursorOpen(raw, text string) error {
	cwd := ""
	title := ""
	if s := sessionFor(sid(ToolCursor, raw)); s != nil {
		cwd = s.Cwd
		title = s.Title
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
		if err := deskAXRun("open", raw, title, "", 8*time.Second); err == nil {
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
			Text  string `json:"text"`
			Index *int   `json:"index"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, cursorMsgMax+4096)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		switch action {
		case "send":
			st, code, err := cursorSend(raw, in.Text)
			if err != nil {
				writeJSONStatus(w, code, map[string]any{"error": err.Error(), "idle": code == http.StatusConflict})
				return
			}
			writeJSON(w, map[string]any{"status": st})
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
