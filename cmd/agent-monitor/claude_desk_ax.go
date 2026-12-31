package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Loopback AX bridge, message queue, and Needs-You integration for Claude Desktop (desk/ClaudeAX.swift).

const claudeDeskMsgMax = 32 << 10
const claudeDeskAXLive = 60 * time.Second

type claudeDeskPendingCard struct {
	WindowTitle string   `json:"windowTitle,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Buttons     []string `json:"buttons,omitempty"`
}

type claudeDeskAXOp struct {
	ID           string   `json:"id"`
	Op           string   `json:"op"` // inspect | open | send | stop | accept | reject
	SessionID    string   `json:"sessionId,omitempty"`
	Title        string   `json:"title,omitempty"`
	Text         string   `json:"text,omitempty"`
	Label        string   `json:"label,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	Match        []string `json:"match,omitempty"`
	RequireMatch bool     `json:"requireMatch,omitempty"`
}

type claudeDeskAXClient struct {
	axTrusted    bool
	appRunning   bool
	screenLocked bool
	proto        int
	seen         time.Time
	ops          []claudeDeskAXOp
	wake         chan struct{}
	pendingCard  *claudeDeskPendingCard
	cardSeen     time.Time
}

type claudeDeskAXResult struct {
	ok   bool
	err  string
	data json.RawMessage
}

var claudeDeskAX = struct {
	sync.Mutex
	clients map[string]*claudeDeskAXClient
	waiters map[string]chan claudeDeskAXResult
}{clients: map[string]*claudeDeskAXClient{}, waiters: map[string]chan claudeDeskAXResult{}}

var claudeDeskQueue = struct {
	sync.Mutex
	loadedPath string
	q          map[string][]string
	draining   map[string]bool
}{q: map[string][]string{}, draining: map[string]bool{}}

const claudeDeskFallbackCardPrefix = "claude-wait:desktop:card:"

var claudeDeskDismissed = struct {
	sync.Mutex
	loadedPath string
	items      map[string]time.Time // promptKey -> dismissedAt (persisted for session-backed prompts)
	ephemeral  map[string]time.Time // in-memory only for unmatched fallback cards
}{items: map[string]time.Time{}, ephemeral: map[string]time.Time{}}

var openClaudeDesktopApp = func() error {
	return exec.Command("open", "-b", claudeDesktopBundle).Run()
}

var openClaudeDesktopExec = func(args ...string) error {
	return exec.Command("open", args...).Run()
}

var openClaudeDesktopURL = func(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rawURL, "claude://") || len(rawURL) == len("claude://") || strings.ContainsAny(rawURL, "\r\n\x00") {
		return errors.New("claude deep-link url must use claude:// scheme")
	}
	return openClaudeDesktopExec("-b", claudeDesktopBundle, "--", rawURL)
}

func claudeDeepLinkEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// claudeDesktopDeepLinkContinue builds a deep link that opens a Claude Desktop Code session.
func claudeDesktopDeepLinkContinue(sessionID string) string {
	id := claudeDesktopRawID(sessionID)
	if id == "" {
		return ""
	}
	return "claude://code/continue?session=" + claudeDeepLinkEscape(id) + "&source=agent-monitor"
}

// claudeDesktopDeepLinkNeedsInput builds a deep link focused on a waiting Desktop session.
func claudeDesktopDeepLinkNeedsInput(sessionID string) string {
	id := claudeDesktopRawID(sessionID)
	if id == "" {
		return ""
	}
	return "claude://code/needs-input?session=" + claudeDeepLinkEscape(id)
}

// claudeDesktopDeepLinkNew builds a deep link to start a new Claude Desktop Code session.
func claudeDesktopDeepLinkNew(folder, prompt string) string {
	var parts []string
	if dir := strings.TrimSpace(folder); dir != "" {
		parts = append(parts, "folder="+claudeDeepLinkEscape(dir))
	}
	if text := strings.TrimSpace(prompt); text != "" {
		parts = append(parts, "prompt="+claudeDeepLinkEscape(text))
	}
	parts = append(parts, "source=agent-monitor")
	return "claude://code/new?" + strings.Join(parts, "&")
}

// claudeDesktopDeepLinkResumeCLI builds a deep link to hand a Claude CLI session to Desktop.
func claudeDesktopDeepLinkResumeCLI(cliSessionID string) string {
	id := claudeDesktopRawID(cliSessionID)
	if id == "" {
		return ""
	}
	return "claude://resume?session=" + claudeDeepLinkEscape(id)
}

func claudeDesktopDeepLinkForSession(rawID string) string {
	m := claudeDesktopMeta(rawID)
	if m == nil {
		return ""
	}
	targetID := firstOf(m.LocalID, m.CLISessionID, claudeDesktopRawID(rawID))
	if m.WaitingInput || m.InterruptedAtPermissionsCard || m.needsUserInput() {
		return claudeDesktopDeepLinkNeedsInput(targetID)
	}
	return claudeDesktopDeepLinkContinue(targetID)
}

func openClaudeDesktopContinue(sessionID string) error {
	u := claudeDesktopDeepLinkContinue(sessionID)
	if u == "" {
		return errors.New("session id required")
	}
	return openClaudeDesktopURL(u)
}

func openClaudeDesktopNeedsInput(sessionID string) error {
	u := claudeDesktopDeepLinkNeedsInput(sessionID)
	if u == "" {
		return errors.New("session id required")
	}
	return openClaudeDesktopURL(u)
}

func openClaudeDesktopNew(folder, prompt string) error {
	return openClaudeDesktopURL(claudeDesktopDeepLinkNew(folder, prompt))
}

func openClaudeDesktopResumeCLI(cliSessionID string) error {
	u := claudeDesktopDeepLinkResumeCLI(cliSessionID)
	if u == "" {
		return errors.New("cli session id required")
	}
	return openClaudeDesktopURL(u)
}

func claudeDeskAXStatus(now time.Time) (connected, axTrusted, appRunning, ready bool) {
	claudeDeskAX.Lock()
	defer claudeDeskAX.Unlock()
	for id, c := range claudeDeskAX.clients {
		age := now.Sub(c.seen)
		if age > 10*time.Minute {
			delete(claudeDeskAX.clients, id)
			continue
		}
		if age <= claudeDeskAXLive {
			connected = true
			if c.axTrusted {
				axTrusted = true
			}
			if c.appRunning {
				appRunning = true
			}
			if c.axTrusted && c.appRunning && !c.screenLocked {
				ready = true
			}
		}
	}
	return connected, axTrusted, appRunning, ready
}

func claudeDeskLatestPendingCard(now time.Time) *claudeDeskPendingCard {
	claudeDeskAX.Lock()
	defer claudeDeskAX.Unlock()
	var best *claudeDeskPendingCard
	var bestAt time.Time
	for _, c := range claudeDeskAX.clients {
		if now.Sub(c.seen) > claudeDeskAXLive || c.pendingCard == nil || now.Sub(c.cardSeen) > 45*time.Second {
			continue
		}
		if best == nil || c.cardSeen.After(bestAt) {
			cp := *c.pendingCard
			cp.Buttons = append([]string(nil), c.pendingCard.Buttons...)
			best = &cp
			bestAt = c.cardSeen
		}
	}
	return best
}

func removeClaudeDeskAXOpLocked(c *claudeDeskAXClient, id string) {
	if c == nil || len(c.ops) == 0 {
		return
	}
	out := c.ops[:0]
	for _, op := range c.ops {
		if op.ID != id {
			out = append(out, op)
		}
	}
	c.ops = out
}

func claudeDeskAXCallOp(req claudeDeskAXOp, wait time.Duration) (json.RawMessage, error) {
	id := "cdx_" + newApprovalID()[3:]
	req.ID = id
	ch := make(chan claudeDeskAXResult, 4)
	now := time.Now()
	claudeDeskAX.Lock()
	var target *claudeDeskAXClient
	for _, c := range claudeDeskAX.clients {
		if now.Sub(c.seen) > claudeDeskAXLive || !c.axTrusted || !c.appRunning || c.screenLocked {
			continue
		}
		if target == nil || c.proto > target.proto || (c.proto == target.proto && c.seen.After(target.seen)) {
			target = c
		}
	}
	if target == nil {
		claudeDeskAX.Unlock()
		return nil, errors.New("AgentMonitor.app Accessibility bridge for Claude Desktop is not ready; open AgentMonitor.app and allow Accessibility in System Settings")
	}
	target.ops = append(target.ops, req)
	select {
	case target.wake <- struct{}{}:
	default:
	}
	claudeDeskAX.waiters[id] = ch
	claudeDeskAX.Unlock()

	defer func() {
		claudeDeskAX.Lock()
		delete(claudeDeskAX.waiters, id)
		removeClaudeDeskAXOpLocked(target, id)
		claudeDeskAX.Unlock()
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-ch:
		if r.ok {
			return r.data, nil
		}
		return nil, errors.New(firstOf(r.err, "AgentMonitor.app could not drive Claude Desktop"))
	case <-timer.C:
		return nil, errors.New("AgentMonitor.app did not answer in time")
	}
}

func claudeDeskQueuePath() string {
	return filepath.Join(stateDir(), "claude-desk-queue.json")
}

func ensureClaudeDeskQueueLoadedLocked() {
	p := claudeDeskQueuePath()
	if claudeDeskQueue.loadedPath == p {
		return
	}
	claudeDeskQueue.loadedPath = p
	claudeDeskQueue.q = map[string][]string{}
	b, err := os.ReadFile(p)
	if err != nil || len(b) == 0 {
		return
	}
	var saved map[string][]string
	if json.Unmarshal(b, &saved) == nil && saved != nil {
		for k, v := range saved {
			if len(v) > 0 {
				claudeDeskQueue.q[k] = append([]string(nil), v...)
			}
		}
	}
}

func saveClaudeDeskQueueLocked() {
	p := claudeDeskQueuePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	_ = writeFileAtomic(p, claudeDeskQueue.q)
}

func claudeDeskQueuedList(rawID string) []string {
	claudeDeskQueue.Lock()
	defer claudeDeskQueue.Unlock()
	ensureClaudeDeskQueueLoadedLocked()
	items := claudeDeskQueue.q[rawID]
	if len(items) == 0 {
		return []string{}
	}
	out := make([]string, len(items))
	copy(out, items)
	return out
}

func claudeDeskEnqueue(rawID, text string) {
	claudeDeskQueue.Lock()
	ensureClaudeDeskQueueLoadedLocked()
	claudeDeskQueue.q[rawID] = append(claudeDeskQueue.q[rawID], text)
	saveClaudeDeskQueueLocked()
	claudeDeskQueue.Unlock()
	publishClaudeDeskChat(rawID)
}

func claudeDeskClearQueue(rawID string) {
	claudeDeskQueue.Lock()
	ensureClaudeDeskQueueLoadedLocked()
	delete(claudeDeskQueue.q, rawID)
	saveClaudeDeskQueueLocked()
	claudeDeskQueue.Unlock()
	publishClaudeDeskChat(rawID)
}

func claudeDeskSessionTitle(rawID string) string {
	if m := claudeDesktopMeta(rawID); m != nil && m.Title != "" {
		return cleanTitle(m.Title)
	}
	return sessionTitle(sid(ToolClaude, rawID))
}

func claudeDeskSessionRunning(rawID string) bool {
	if store != nil {
		if s := store.Get(sid(ToolClaude, rawID)); s != nil {
			return s.State == StateRunning
		}
	}
	if m := claudeDesktopMeta(rawID); m != nil {
		if m.WaitingInput || m.InterruptedAtPermissionsCard || m.InterruptedAwaitingPerson || m.StoppedUntilPersonSends {
			return false
		}
		if m.TurnOpenAt > 0 && m.TurnOpenAt >= m.LastActivityAt && time.Since(time.UnixMilli(m.TurnOpenAt)) < idleAfter {
			return true
		}
	}
	return false
}

// drainClaudeDeskQueue delivers the next queued message when a Claude Desktop turn finishes.
func drainClaudeDeskQueue(sessionID string) {
	rawID := claudeDesktopRawID(sessionID)
	if rawID == "" {
		return
	}
	_, _, _, ready := claudeDeskAXStatus(time.Now())
	if !ready {
		return
	}
	claudeDeskQueue.Lock()
	ensureClaudeDeskQueueLoadedLocked()
	items := claudeDeskQueue.q[rawID]
	if len(items) == 0 || claudeDeskQueue.draining[rawID] {
		claudeDeskQueue.Unlock()
		return
	}
	next := items[0]
	if len(items) == 1 {
		delete(claudeDeskQueue.q, rawID)
	} else {
		claudeDeskQueue.q[rawID] = append([]string(nil), items[1:]...)
	}
	claudeDeskQueue.draining[rawID] = true
	saveClaudeDeskQueueLocked()
	claudeDeskQueue.Unlock()

	publishClaudeDeskChat(rawID)
	go func() {
		_, err := claudeDeskAXCallOp(claudeDeskAXOp{
			Op:        "send",
			SessionID: rawID,
			Title:     claudeDeskSessionTitle(rawID),
			Text:      next,
		}, 15*time.Second)
		claudeDeskQueue.Lock()
		delete(claudeDeskQueue.draining, rawID)
		if err != nil {
			ensureClaudeDeskQueueLoadedLocked()
			claudeDeskQueue.q[rawID] = append([]string{next}, claudeDeskQueue.q[rawID]...)
			saveClaudeDeskQueueLocked()
		}
		claudeDeskQueue.Unlock()
		publishClaudeDeskChat(rawID)
	}()
}

func claudeDeskLocked() bool {
	claudeDeskAX.Lock()
	defer claudeDeskAX.Unlock()
	for _, c := range claudeDeskAX.clients {
		if c.screenLocked && c.axTrusted && c.appRunning && time.Since(c.seen) <= claudeDeskAXLive {
			return true
		}
	}
	return false
}

func claudeDeskNativeID(m *claudeDesktopSession) string {
	if m == nil || m.IsArchived || m.WaitingInput || m.InterruptedAtPermissionsCard || m.InterruptedAwaitingPerson || m.LimitHeld {
		return ""
	}
	if !CodexHookIsValidUUID(m.CLISessionID) || isNoApprovalsMode(m.PermissionMode) {
		return ""
	}
	return m.CLISessionID
}

var claudeDeskResumeMu sync.Mutex

func claudeDeskBackgroundSend(ctx context.Context, raw, native, text string) (string, error) {
	claudeDeskResumeMu.Lock()
	defer claudeDeskResumeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if native == "" || claudeDeskNativeID(claudeDesktopMeta(raw)) != native || sessionWaitsForPermission(sid(ToolClaude, raw)) {
		return "", orchConflict("Claude session changed or needs approval")
	}
	if id := orchMgr.DrivenID(native); id != "" {
		th, err := orchMgr.store.Thread(id)
		if err != nil || th.Agent != "claude" || th.NativeID != native || isNoApprovalsMode(th.PermissionMode) {
			return "", orchConflict("Check the active Claude thread before sending")
		}
		_, err = orchMgr.Send(id, text)
		if err != nil {
			return "", err
		}
		return "sent", nil
	}
	if live, ok := FindClaudeLiveSessionByID(getWave5ClaudeSessionsDir(), native); ok {
		if !live.MessagingReady {
			return "", orchConflict("Claude is active without a messaging socket")
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		accepted, _, err := tryClaudeUDSSend(ctx, sid(ToolClaude, native), "", text)
		if err != nil || !accepted {
			return "", orchConflict("Claude delivery unknown. Check the thread before sending again.")
		}
		return "sent", nil
	}
	res, err := orchMgr.resolveContinue(orchContinue{SessionID: "claude-desk:" + raw, FollowUp: text, PermissionMode: "default"})
	if err != nil {
		return "", err
	}
	if !res.nativeResume || res.resumeNativeID != native || res.w.Live || res.destAgent != "claude" || res.cwd == "" {
		return "", orchConflict("Cannot resume this exact Claude session")
	}
	if _, _, err := orchMgr.continueResolved(res); err != nil {
		return "", err
	}
	return "sent", nil
}

func claudeDeskChatState(rawID string) map[string]any {
	conn, ax, appRun, ready := claudeDeskAXStatus(time.Now())
	running := claudeDeskSessionRunning(rawID)
	queued := claudeDeskQueuedList(rawID)
	if queued == nil {
		queued = []string{}
	}
	model, effort, mode := "", "", ""
	if m := claudeDesktopMeta(rawID); m != nil {
		model, effort = m.Model, m.Effort
		mode = normalizeClaudePermissionMode(m.PermissionMode)
	}
	if store != nil {
		if s := store.Get(sid(ToolClaude, rawID)); s != nil {
			if model == "" {
				model = s.Model
			}
			if mode == "" {
				mode = s.Mode
			}
		}
	}
	deliveryMode := "unavailable"
	canSend := false
	if !ready && orchMgr != nil && !running && len(queued) == 0 && claudeDeskNativeID(claudeDesktopMeta(rawID)) != "" {
		canSend = true
		deliveryMode = "native-resume"
	} else if claudeDeskLocked() {
		canSend = true
		deliveryMode = "queue-until-unlock"
	} else if ready {
		canSend = true
		if running {
			deliveryMode = "queue"
		} else {
			deliveryMode = "ax"
		}
	}
	return map[string]any{
		"sessionId":     rawID,
		"bridgeReady":   ready,
		"deskConnected": conn,
		"axTrusted":     ax,
		"appRunning":    appRun,
		"running":       running,
		"canSend":       canSend,
		"deliveryMode":  deliveryMode,
		"queued":        queued,
		"model":         model,
		"effort":        effort,
		"mode":          mode,
	}
}

func publishClaudeDeskChat(rawID string) {
	publishV3Event(V3Event{
		"kind":    "claude-desk",
		"key":     sid(ToolClaude, rawID),
		"payload": claudeDeskChatState(rawID),
	})
}

func claudeDeskDismissedPath() string {
	return filepath.Join(stateDir(), "claude-desk-dismissed.json")
}

func ensureClaudeDeskDismissedLoadedLocked() {
	p := claudeDeskDismissedPath()
	if claudeDeskDismissed.loadedPath == p {
		return
	}
	claudeDeskDismissed.loadedPath = p
	claudeDeskDismissed.items = map[string]time.Time{}
	b, err := os.ReadFile(p)
	if err != nil || len(b) == 0 {
		return
	}
	var saved map[string]int64
	if json.Unmarshal(b, &saved) == nil && saved != nil {
		for k, ms := range saved {
			if k != "" && ms > 0 && !strings.HasPrefix(k, claudeDeskFallbackCardPrefix) {
				claudeDeskDismissed.items[k] = time.UnixMilli(ms)
			}
		}
	}
}

func saveClaudeDeskDismissedLocked() {
	p := claudeDeskDismissedPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	out := make(map[string]int64, len(claudeDeskDismissed.items))
	for k, at := range claudeDeskDismissed.items {
		if !strings.HasPrefix(k, claudeDeskFallbackCardPrefix) {
			out[k] = at.UnixMilli()
		}
	}
	_ = writeFileAtomic(p, out)
}

func claudeDeskFallbackCardKey(card *claudeDeskPendingCard) string {
	if card == nil {
		return ""
	}
	norm := func(s string) string {
		return strings.ToLower(strings.Join(strings.Fields(s), " "))
	}
	btns := make([]string, 0, len(card.Buttons))
	for _, b := range card.Buttons {
		if nb := norm(b); nb != "" {
			btns = append(btns, nb)
		}
	}
	raw := norm(card.WindowTitle) + "\x00" + norm(card.Summary) + "\x00" + strings.Join(btns, ",")
	sum := sha256.Sum256([]byte(raw))
	return claudeDeskFallbackCardPrefix + hex.EncodeToString(sum[:8])
}

// claudeDeskPruneFallbackDismissed drops ephemeral suppressions once a fallback card leaves the AX scan.
func claudeDeskPruneFallbackDismissed(liveKey string) {
	claudeDeskDismissed.Lock()
	for k := range claudeDeskDismissed.ephemeral {
		if k != liveKey {
			delete(claudeDeskDismissed.ephemeral, k)
		}
	}
	claudeDeskDismissed.Unlock()
}

func claudeDeskDismissWait(key string) {
	if key == "" {
		return
	}
	claudeDeskDismissed.Lock()
	if strings.HasPrefix(key, claudeDeskFallbackCardPrefix) {
		if claudeDeskDismissed.ephemeral == nil {
			claudeDeskDismissed.ephemeral = map[string]time.Time{}
		}
		claudeDeskDismissed.ephemeral[key] = time.Now()
	} else {
		ensureClaudeDeskDismissedLoadedLocked()
		claudeDeskDismissed.items[key] = time.Now()
		saveClaudeDeskDismissedLocked()
	}
	claudeDeskDismissed.Unlock()
	publishV3("needs-you", "", nil)
}

func claudeDeskIsDismissed(key string, _ time.Time) bool {
	claudeDeskDismissed.Lock()
	defer claudeDeskDismissed.Unlock()
	if strings.HasPrefix(key, claudeDeskFallbackCardPrefix) {
		_, hit := claudeDeskDismissed.ephemeral[key]
		return hit
	}
	ensureClaudeDeskDismissedLoadedLocked()
	_, hit := claudeDeskDismissed.items[key]
	return hit
}

func claudeDeskNotReadyWhy(conn, axTrusted, appRunning bool) string {
	switch {
	case !conn:
		return "Open AgentMonitor.app on the Mac to answer Claude Desktop prompts."
	case !axTrusted:
		return "Allow Accessibility for AgentMonitor.app in System Settings to answer Claude Desktop prompts."
	case !appRunning:
		return "Open Claude Desktop on the Mac to answer this prompt."
	default:
		return ""
	}
}

func cardMatchesTitle(winTitle, sessTitle string) bool {
	wt := strings.ToLower(strings.TrimSpace(winTitle))
	st := strings.ToLower(strings.TrimSpace(sessTitle))
	if wt == "" || st == "" {
		return false
	}
	return wt == st || strings.Contains(wt, st) || strings.Contains(st, wt)
}

// needsYouClaudeDesktop surfaces blocked or waiting Claude Desktop sessions not already held by HTTP hooks.
func needsYouClaudeDesktop(held map[string]bool) []NeedsYouItem {
	now := time.Now()
	conn, axTrusted, appRunning, ready := claudeDeskAXStatus(now)
	card := claudeDeskLatestPendingCard(now)
	cardMatched := false
	why := ""
	if !ready {
		why = claudeDeskNotReadyWhy(conn, axTrusted, appRunning)
	}
	var out []NeedsYouItem

	for _, m := range claudeDesktopAll() {
		if m.IsArchived {
			continue
		}
		rawID := firstOf(m.CLISessionID, m.LocalID)
		if rawID == "" {
			continue
		}
		fullID := sid(ToolClaude, rawID)
		if held[fullID] || held[rawID] || (m.LocalID != "" && held[m.LocalID]) {
			if card != nil && cardMatchesTitle(card.WindowTitle, m.Title) {
				cardMatched = true
			}
			continue
		}
		if store != nil {
			if s := store.Get(fullID); s != nil && s.State == StateAbandoned {
				continue
			}
		}

		waitingPerm := m.InterruptedAtPermissionsCard || m.WaitingInput
		blocked := m.needsUserInput()
		hitCard := card != nil && cardMatchesTitle(card.WindowTitle, m.Title)
		if hitCard {
			cardMatched = true
		}
		if !waitingPerm && !blocked && !hitCard {
			continue
		}

		stamp := firstOfInt64(m.LastActivityAt, m.LastTurnEdgeAt, m.LatestUserFrameAt, m.TurnOpenAt, m.CreatedAt)
		if !appRunning && !hitCard && stamp > 0 && now.Sub(time.UnixMilli(stamp)) > 24*time.Hour {
			continue
		}

		reason := "blocked"
		switch {
		case m.WaitingInput:
			reason = "waiting"
		case m.InterruptedAtPermissionsCard:
			reason = "perm"
		case m.StandingAsk.Text != "":
			reason = "standing_ask"
		case strings.EqualFold(m.PostTurnSummary.StatusCategory, "need_input"), strings.EqualFold(m.PostTurnSummary.StatusCategory, "needs_input"):
			reason = "need_input"
		case strings.EqualFold(m.PostTurnSummary.StatusCategory, "failed"):
			reason = "failed"
		case hitCard:
			reason = "card"
		}
		key := "claude-wait:" + rawID + ":" + reason + ":" + strconv.FormatInt(stamp, 10)
		if claudeDeskIsDismissed(key, now) {
			continue
		}

		msg := m.summaryMessage()
		if hitCard && card.Summary != "" {
			msg = firstOf(msg, card.Summary)
		}
		if msg == "" {
			if waitingPerm || hitCard {
				msg = "Claude Desktop is waiting for approval."
			} else {
				msg = "Claude Desktop is waiting for your input."
			}
		}
		at := stamp
		if at == 0 {
			at = now.UnixMilli()
		}
		out = append(out, NeedsYouItem{
			Kind:       "prompt",
			Key:        key,
			PromptKey:  key,
			SessionID:  fullID,
			Agent:      string(ToolClaude),
			Cwd:        firstOf(m.Cwd, m.OriginCwd),
			Title:      firstOf(cleanTitle(m.Title), sessionTitle(fullID), "Claude Desktop"),
			At:         at,
			Answerable: ready,
			Why:        why,
			Message:    msg,
		})
	}

	// Mirror a live native Claude Desktop approval card even before local_*.json marks the session blocked.
	liveFallbackKey := ""
	if card != nil && !cardMatched && !anyClaudeDesktopHeld(held) {
		liveFallbackKey = claudeDeskFallbackCardKey(card)
	}
	claudeDeskPruneFallbackDismissed(liveFallbackKey)
	if liveFallbackKey != "" && !claudeDeskIsDismissed(liveFallbackKey, now) {
		out = append(out, NeedsYouItem{
			Kind:       "prompt",
			Key:        liveFallbackKey,
			PromptKey:  liveFallbackKey,
			SessionID:  sid(ToolClaude, "desktop"),
			Agent:      string(ToolClaude),
			Title:      firstOf(cleanTitle(card.WindowTitle), "Claude Desktop"),
			At:         now.UnixMilli(),
			Answerable: ready,
			Why:        why,
			Message:    firstOf(card.Summary, "Claude Desktop is waiting for approval."),
		})
	}
	return out
}

func anyClaudeDesktopHeld(held map[string]bool) bool {
	for id := range held {
		if isClaudeDesktopSession(id) {
			return true
		}
	}
	return false
}

// claudeDesktopAnswerWait handles Needs-You actions for "claude-wait:" prompts (yes, no, dismiss).
func claudeDesktopAnswerWait(id, answer, key string) (int, error) {
	rawID := claudeDesktopRawID(id)
	if !strings.HasPrefix(key, "claude-wait:") {
		return http.StatusBadRequest, errors.New("not a Claude Desktop wait prompt")
	}
	if rawID != "" && !strings.HasPrefix(key, "claude-wait:"+rawID+":") {
		return http.StatusConflict, errors.New("this Claude Desktop prompt changed; reload and look again")
	}
	ans := strings.ToLower(strings.TrimSpace(answer))
	if ans == "dismiss" {
		claudeDeskDismissWait(key)
		return http.StatusOK, nil
	}

	var op, mode, label string
	switch ans {
	case "yes", "allow", "once", "approve":
		op, mode = "accept", "once"
	case "session":
		op, mode = "accept", "session"
	case "always":
		op, mode = "accept", "always"
	case "submit":
		op, label = "accept", "Submit"
	case "no", "deny":
		op, mode = "reject", "deny"
	case "reject":
		op, mode = "reject", "reject"
	case "cancel":
		op, mode = "reject", "cancel"
	default:
		return http.StatusBadRequest, errors.New("answer must be yes, no, or dismiss")
	}

	title := ""
	if rawID != "" && rawID != "desktop" {
		title = claudeDeskSessionTitle(rawID)
	}
	if _, err := claudeDeskAXCallOp(claudeDeskAXOp{
		Op:        op,
		SessionID: rawID,
		Title:     title,
		Label:     label,
		Mode:      mode,
	}, 15*time.Second); err != nil {
		return http.StatusBadGateway, err
	}
	claudeDeskDismissWait(key)
	return http.StatusOK, nil
}

func registerClaudeDeskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/claude-desk/bridge/poll", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			AppID        string                 `json:"appId"`
			AXTrusted    bool                   `json:"axTrusted"`
			AppRunning   bool                   `json:"appRunning"`
			ScreenLocked bool                   `json:"screenLocked"`
			Proto        int                    `json:"proto"`
			Wait         int                    `json:"wait"`
			PendingCard  *claudeDeskPendingCard `json:"pendingCard,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.AppID == "" || len(in.AppID) > 80 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "appId required"})
			return
		}
		take := func(updateCard bool) (*claudeDeskAXClient, []claudeDeskAXOp, bool, bool) {
			now := time.Now()
			claudeDeskAX.Lock()
			prevReady := false
			for _, ex := range claudeDeskAX.clients {
				if now.Sub(ex.seen) <= claudeDeskAXLive && ex.axTrusted && ex.appRunning && !ex.screenLocked {
					prevReady = true
					break
				}
			}
			c := claudeDeskAX.clients[in.AppID]
			if c == nil {
				c = &claudeDeskAXClient{wake: make(chan struct{}, 1)}
				claudeDeskAX.clients[in.AppID] = c
			}
			prevCard := c.pendingCard
			c.screenLocked = in.ScreenLocked
			c.axTrusted, c.appRunning, c.proto, c.seen = in.AXTrusted, in.AppRunning, in.Proto, now
			cardChanged := false
			if updateCard {
				if in.PendingCard != nil && len(in.PendingCard.Buttons) > 0 {
					cp := *in.PendingCard
					cp.Buttons = append([]string(nil), in.PendingCard.Buttons...)
					cardChanged = claudeDeskFallbackCardKey(prevCard) != claudeDeskFallbackCardKey(&cp)
					c.pendingCard = &cp
					c.cardSeen = now
				} else {
					cardChanged = prevCard != nil
					c.pendingCard = nil
					c.cardSeen = time.Time{}
				}
			}
			nextReady := false
			for _, ex := range claudeDeskAX.clients {
				if now.Sub(ex.seen) <= claudeDeskAXLive && ex.axTrusted && ex.appRunning && !ex.screenLocked {
					nextReady = true
					break
				}
			}
			ops := c.ops
			c.ops = nil
			claudeDeskAX.Unlock()
			if updateCard {
				claudeDeskPruneFallbackDismissed(claudeDeskFallbackCardKey(claudeDeskLatestPendingCard(now)))
			}
			return c, ops, prevReady != nextReady || cardChanged, !prevReady && nextReady
		}
		onBridgeReady := func() {
			seen := map[string]bool{}
			add := func(rawID string, queued bool) {
				if rawID == "" || seen[rawID] {
					return
				}
				seen[rawID] = true
				publishClaudeDeskChat(rawID)
				if queued && !claudeDeskSessionRunning(rawID) {
					drainClaudeDeskQueue(rawID)
				}
			}
			claudeDeskQueue.Lock()
			ensureClaudeDeskQueueLoadedLocked()
			queuedIDs := make([]string, 0, len(claudeDeskQueue.q))
			for id, items := range claudeDeskQueue.q {
				if len(items) > 0 {
					queuedIDs = append(queuedIDs, id)
				}
			}
			claudeDeskQueue.Unlock()
			for _, id := range queuedIDs {
				add(id, true)
			}
			for _, m := range claudeDesktopAll() {
				if !m.IsArchived {
					add(firstOf(m.CLISessionID, m.LocalID), false)
				}
			}
			if store != nil {
				for _, s := range store.All() {
					if s.Tool == ToolClaude && (s.Entrypoint == "claude-desktop" || s.Entrypoint == "local-agent") {
						add(s.SessionID, false)
					}
				}
			}
		}
		c, ops, changed, becameReady := take(true)
		if changed {
			publishV3("needs-you", "", nil)
		}
		if becameReady {
			onBridgeReady()
		}
		if len(ops) == 0 {
			wait := time.Duration(min(max(in.Wait, 0), 25)) * time.Second
			select {
			case <-c.wake:
			case <-time.After(wait):
			case <-r.Context().Done():
				return
			}
			_, ops, changed, becameReady = take(false)
			if changed {
				publishV3("needs-you", "", nil)
			}
			if becameReady {
				onBridgeReady()
			}
		}
		if ops == nil {
			ops = []claudeDeskAXOp{}
		}
		writeJSON(w, map[string]any{"ops": ops})
	})

	mux.HandleFunc("POST /api/claude-desk/bridge/result", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID    string          `json:"id"`
			OK    bool            `json:"ok"`
			Error string          `json:"error"`
			Data  json.RawMessage `json:"data,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		claudeDeskAX.Lock()
		ch := claudeDeskAX.waiters[in.ID]
		claudeDeskAX.Unlock()
		if ch != nil {
			select {
			case ch <- claudeDeskAXResult{ok: in.OK, err: cleanTitle(in.Error), data: in.Data}:
			default:
			}
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/claude-desk/bridge/status", func(w http.ResponseWriter, r *http.Request) {
		conn, ax, appRun, ready := claudeDeskAXStatus(time.Now())
		cowork, _ := claudeCoworkSnapshotCached()
		if cowork == nil {
			cowork = []ClaudeCoworkSession{}
		}
		writeJSON(w, map[string]any{
			"connected":      conn,
			"axTrusted":      ax,
			"appRunning":     appRun,
			"ready":          ready,
			"coworkCount":    len(cowork),
			"coworkSessions": cowork,
		})
	})

	mux.HandleFunc("GET /api/claude-desk/bridge/inspect", func(w http.ResponseWriter, r *http.Request) {
		data, err := claudeDeskAXCallOp(claudeDeskAXOp{
			Op:        "inspect",
			SessionID: r.URL.Query().Get("sessionId"),
			Title:     r.URL.Query().Get("title"),
		}, 10*time.Second)
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if len(data) == 0 {
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("GET /api/claude-desk/chat/{id}", func(w http.ResponseWriter, r *http.Request) {
		rawID := claudeDesktopRawID(r.PathValue("id"))
		writeJSON(w, claudeDeskChatState(rawID))
	})

	mux.HandleFunc("POST /api/claude-desk/chat/{id}/send", func(w http.ResponseWriter, r *http.Request) {
		rawID := claudeDesktopRawID(r.PathValue("id"))
		var in struct {
			CommandID string `json:"commandId"`
			Text      string `json:"text"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, claudeDeskMsgMax+1024)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		text := strings.TrimSpace(in.Text)
		if text == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "text required"})
			return
		}
		if len(text) > claudeDeskMsgMax {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "text too long"})
			return
		}
		thread := sid(ToolClaude, rawID)
		if !checkGeneration(w, r, thread) || denyBang(w, r, text) {
			return
		}
		receipt, err := watchedDelivery(r, thread, in.CommandID, "claude-desktop", text, func() (string, error) {
			_, _, _, ready := claudeDeskAXStatus(time.Now())
			if !ready && orchMgr != nil && !claudeDeskSessionRunning(rawID) && len(claudeDeskQueuedList(rawID)) == 0 {
				if native := claudeDeskNativeID(claudeDesktopMeta(rawID)); native != "" {
					return claudeDeskBackgroundSend(r.Context(), rawID, native, text)
				}
			}
			if claudeDeskSessionRunning(rawID) || claudeDeskLocked() {
				claudeDeskEnqueue(rawID, text)
				if !claudeDeskSessionRunning(rawID) {
					drainClaudeDeskQueue(rawID)
				}
				return "queued", nil
			}
			if !ready {
				return "", &orchHTTPError{http.StatusServiceUnavailable, "AgentMonitor.app Accessibility bridge for Claude Desktop is not ready"}
			}
			if _, err := claudeDeskAXCallOp(claudeDeskAXOp{
				Op:        "send",
				SessionID: rawID,
				Title:     claudeDeskSessionTitle(rawID),
				Text:      text,
			}, 15*time.Second); err != nil {
				return "", &orchHTTPError{http.StatusBadGateway, err.Error()}
			}
			publishClaudeDeskChat(rawID)
			return "sent", nil
		})
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"status": receipt.Mode, "receipt": receipt})
	})

	mux.HandleFunc("POST /api/claude-desk/chat/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		rawID := claudeDesktopRawID(r.PathValue("id"))
		_, _, _, ready := claudeDeskAXStatus(time.Now())
		if !ready {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": "AgentMonitor.app Accessibility bridge for Claude Desktop is not ready"})
			return
		}
		if _, err := claudeDeskAXCallOp(claudeDeskAXOp{
			Op:        "stop",
			SessionID: rawID,
			Title:     claudeDeskSessionTitle(rawID),
		}, 10*time.Second); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		publishClaudeDeskChat(rawID)
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/claude-desk/chat/{id}/open", func(w http.ResponseWriter, r *http.Request) {
		rawID := claudeDesktopRawID(r.PathValue("id"))
		var in struct {
			Text string `json:"text"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, claudeDeskMsgMax+1024)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
				return
			}
		}
		text := strings.TrimSpace(in.Text)
		_, _, _, ready := claudeDeskAXStatus(time.Now())
		// Prefer a verified claude:// deep link over AX sidebar clicking when focusing a Desktop session.
		if deepURL := claudeDesktopDeepLinkForSession(rawID); deepURL != "" {
			if err := openClaudeDesktopURL(deepURL); err == nil {
				if text != "" {
					if ready && !claudeDeskSessionRunning(rawID) {
						if _, sendErr := claudeDeskAXCallOp(claudeDeskAXOp{
							Op:        "send",
							SessionID: rawID,
							Title:     claudeDeskSessionTitle(rawID),
							Text:      text,
						}, 15*time.Second); sendErr != nil {
							writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": sendErr.Error()})
							return
						}
					} else {
						claudeDeskEnqueue(rawID, text)
					}
				}
				writeJSON(w, map[string]any{"ok": true, "deepLink": deepURL})
				return
			}
		}
		if ready {
			if _, err := claudeDeskAXCallOp(claudeDeskAXOp{
				Op:        "open",
				SessionID: rawID,
				Title:     claudeDeskSessionTitle(rawID),
			}, 10*time.Second); err != nil {
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			if text != "" {
				if claudeDeskSessionRunning(rawID) {
					claudeDeskEnqueue(rawID, text)
				} else if _, err := claudeDeskAXCallOp(claudeDeskAXOp{
					Op:        "send",
					SessionID: rawID,
					Title:     claudeDeskSessionTitle(rawID),
					Text:      text,
				}, 15*time.Second); err != nil {
					writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
					return
				}
			}
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		if err := openClaudeDesktopApp(); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if text != "" {
			claudeDeskEnqueue(rawID, text)
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/claude-desk/chat/{id}/clear", func(w http.ResponseWriter, r *http.Request) {
		rawID := claudeDesktopRawID(r.PathValue("id"))
		claudeDeskClearQueue(rawID)
		writeJSON(w, map[string]any{"ok": true})
	})
}
