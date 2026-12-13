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

var cursorMsgs = struct {
	sync.Mutex
	q     map[string][]string      // chat id -> messages waiting for the turn to end
	holds map[string]chan struct{} // chat id -> an open stop hook, woken when a message arrives
	since map[string]int64         // chat id -> when its stop hook started to wait
}{q: map[string][]string{}, holds: map[string]chan struct{}{}, since: map[string]int64{}}

func cursorQueue(raw, text string) {
	cursorMsgs.Lock()
	cursorMsgs.q[raw] = append(cursorMsgs.q[raw], text)
	ch := cursorMsgs.holds[raw]
	cursorMsgs.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
}

func cursorTake(raw string) string {
	cursorMsgs.Lock()
	defer cursorMsgs.Unlock()
	m := cursorMsgs.q[raw]
	delete(cursorMsgs.q, raw)
	return strings.Join(m, "\n\n")
}

func cursorACPInstalled() bool {
	if orchMgr == nil {
		return false
	}
	a, ok := orchMgr.acpAgent("cursor")
	return ok && resolveBinary(a.Command) != ""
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
	deskConn, deskTrusted, cursorRunning := deskAXStatus(now)
	deskReady := deskConn && deskTrusted && cursorRunning
	fullAuto := cursorDesktopFullAuto()
	s := sessionFor(sid(ToolCursor, raw))
	running := s != nil && s.State == StateRunning

	deliveryMode := "idle"
	switch {
	case official:
		deliveryMode = "official-bridge"
	case open:
		deliveryMode = "hook-hold"
	case running:
		deliveryMode = "running-queue"
	case deskReady:
		deliveryMode = "desk-ax"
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
		"sessionId":      sid(ToolCursor, raw),
		"listening":      open,
		"listeningSince": since,
		"queued":         q,
		"bridge":         ext,
		"officialBridge": official,
		"extInstalled":   cursorExtInstalled(),
		"deskAx":         deskReady,
		"deskConnected":  deskConn,
		"deskAxTrusted":  deskTrusted,
		"cursorRunning":  cursorRunning,
		"fullAuto":       fullAuto,
		"deliveryMode":   deliveryMode,
		"approvalMode":   approvalMode,
		"canContinueAcp": cursorACPInstalled(),
		"canSend":        open || official || running || deskReady,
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
		Status         string `json:"status"`
		CursorVersion  string `json:"cursor_version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&p); err != nil || p.ConversationID == "" {
		writeJSON(w, map[string]any{})
		return
	}
	raw := p.ConversationID
	// CLI runs in a reachable terminal; aborted turns drop queued follow-ups instead of delivering them.
	if cursorFromCLI(p.CursorVersion) {
		writeJSON(w, map[string]any{})
		return
	}
	if p.Status == "aborted" {
		if cursorTake(raw) != "" {
			publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
		}
		writeJSON(w, map[string]any{})
		return
	}
	if m := cursorTake(raw); m != "" {
		writeJSON(w, map[string]any{"followup_message": m})
		publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
		return
	}
	limit := time.Duration(cursorHoldMinutes()) * time.Minute
	if limit == 0 || !cursorAway(raw) {
		writeJSON(w, map[string]any{})
		return
	}
	wake := make(chan struct{}, 1)
	cursorMsgs.Lock()
	if old := cursorMsgs.holds[raw]; old != nil {
		close(old) // a newer stop of the same chat replaces the older wait
	}
	cursorMsgs.holds[raw], cursorMsgs.since[raw] = wake, time.Now().UnixMilli()
	cursorMsgs.Unlock()
	publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
	defer func() {
		cursorMsgs.Lock()
		if cursorMsgs.holds[raw] == wake {
			delete(cursorMsgs.holds, raw)
			delete(cursorMsgs.since, raw)
		}
		cursorMsgs.Unlock()
		publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
	}()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	present := 0
	for {
		select {
		case _, ok := <-wake:
			if !ok {
				writeJSON(w, map[string]any{})
				return
			}
			if m := cursorTake(raw); m != "" {
				writeJSON(w, map[string]any{"followup_message": m})
				return
			}
		case <-tick.C:
			// Someone works in Cursor on the Mac again: end the hold within about 10 s.
			if cursorAway(raw) {
				present = 0
			} else if present++; present >= 3 {
				writeJSON(w, map[string]any{})
				return
			}
		case <-deadline.C:
			writeJSON(w, map[string]any{})
			return
		case <-r.Context().Done():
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
	// Tier 1: Cursor's own desktopBridge when enabled.
	if cursorOfficialBridge() {
		if st, err := cursorBridgeSend(raw, text); err == nil {
			return st, http.StatusOK, nil
		}
	}
	// Tier 2: live stop-hook hold or running turn queue.
	cursorMsgs.Lock()
	open := cursorMsgs.holds[raw] != nil
	cursorMsgs.Unlock()
	s := sessionFor(sid(ToolCursor, raw))
	running := s != nil && s.State == StateRunning
	if open || running {
		cursorQueue(raw, text)
		if open {
			return "sent", http.StatusOK, nil
		}
		return "queued", http.StatusOK, nil
	}
	// Tier 3A: signed AgentMonitor.app Accessibility bridge for idle Glass chats.
	if deskAXReady(time.Now()) {
		title := sessionTitle(sid(ToolCursor, raw))
		if err := deskAXRun("send", raw, title, text, 15*time.Second); err != nil {
			return "", http.StatusBadGateway, err
		}
		return "sent", http.StatusOK, nil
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
			Text string `json:"text"`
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
		case "clear":
			cursorTake(raw)
			publishV3("cursor", sid(ToolCursor, raw), cursorChatState(raw))
			writeJSON(w, map[string]any{"ok": true})
		case "release":
			cursorMsgs.Lock()
			if ch := cursorMsgs.holds[raw]; ch != nil {
				close(ch)
				delete(cursorMsgs.holds, raw)
			}
			cursorMsgs.Unlock()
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
