package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	cursorLivePromptMaxSessions   = 256
	cursorLivePromptMaxPerSess    = 8
	cursorLivePromptTTL           = 30 * time.Minute
	cursorLivePromptIdleGrace     = 5 * time.Second
	cursorLivePromptReconciledTTL = 60 * time.Second
	cursorLivePromptDupWindowMs   = 10_000
	cursorLivePromptColdSlackMs   = 5_000
)

var reCursorImgNoteSuffix = regexp.MustCompile(`(?:\n)?\[\d+\s+images?\s+attached\]\s*$`)

type cursorHookAttachment struct {
	Type     string `json:"type"`
	FilePath string `json:"file_path"`
	Path     string `json:"path"`
}

type cursorLivePrompt struct {
	ID             string
	TurnID         string
	Text           string
	BaseText       string
	ImageCount     int
	At             int64
	RecordedAt     int64
	SettledAt      int64
	AfterUserCount int // -1 when baseline persisted count was unknown at submit time
	Seq            uint64
}

type cursorPersistedBaseline struct {
	count int
	known bool
}

type cursorReconciledPrompt struct {
	turnID           string
	normText         string
	normBase         string
	committedOrdinal int
	at               int64
}

type cursorPromptProbe struct {
	turnID string
	cancel context.CancelFunc
}

var (
	cursorLivePromptSeq atomic.Uint64
	cursorLivePrompts   = struct {
		mu               sync.Mutex
		bySession        map[string][]cursorLivePrompt
		persistedUsers   map[string]cursorPersistedBaseline
		recentReconciled map[string][]cursorReconciledPrompt
		probing          map[string]*cursorPromptProbe
	}{
		bySession:        map[string][]cursorLivePrompt{},
		persistedUsers:   map[string]cursorPersistedBaseline{},
		recentReconciled: map[string][]cursorReconciledPrompt{},
		probing:          map[string]*cursorPromptProbe{},
	}
)

func normCursorPrompt(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func formatCursorLivePromptText(prompt string, imageCount int) (text, base string) {
	cleaned := strings.TrimSpace(prompt)
	if cleaned != "" && (strings.Contains(cleaned, "<user_query>") || strings.Contains(cleaned, "<image_files>")) {
		if out, isNotice := cleanCursorUserText(cleaned); !isNotice {
			cleaned = strings.TrimSpace(out)
		}
	}
	base = strings.TrimSpace(reCursorImgNoteSuffix.ReplaceAllString(cleaned, ""))
	text = cleaned
	if imageCount > 0 && !reCursorImgNoteSuffix.MatchString(text) {
		note := "[1 image attached]"
		if imageCount > 1 {
			note = fmt.Sprintf("[%d images attached]", imageCount)
		}
		if text == "" {
			text = note
		} else {
			text += "\n" + note
		}
	}
	return text, base
}

func countCursorHookImages(atts []cursorHookAttachment) int {
	n := 0
	for _, a := range atts {
		t := strings.ToLower(strings.TrimSpace(a.Type))
		if t == "image" || strings.HasPrefix(t, "image/") {
			n++
			continue
		}
		fp := strings.ToLower(strings.TrimSpace(firstOf(a.FilePath, a.Path)))
		switch filepath.Ext(fp) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".heic", ".heif", ".svg":
			n++
		}
	}
	return n
}

// captureCursorPromptBaseline snapshots the known persisted user message count before initiating a send.
func captureCursorPromptBaseline(sessionID string) int {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return -1
	}
	cursorLivePrompts.mu.Lock()
	b, ok := cursorLivePrompts.persistedUsers[sessionID]
	cursorLivePrompts.mu.Unlock()
	if !ok || !b.known {
		return -1
	}
	return b.count
}

func recordCursorLivePrompt(sessionID, turnOrMsgID, prompt string, imageCount int, atMs int64) bool {
	return recordCursorLivePromptWithBaseline(sessionID, turnOrMsgID, prompt, imageCount, atMs, -1)
}

// recordCursorLivePromptWithBaseline caches an in-flight user prompt so /items shows it before SQLite commits.
func recordCursorLivePromptWithBaseline(sessionID, turnOrMsgID, prompt string, imageCount int, atMs int64, baselineOverride int) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}
	text, base := formatCursorLivePromptText(prompt, imageCount)
	if text == "" {
		return false
	}
	now := time.Now().UnixMilli()
	if atMs <= 0 {
		atMs = now
	}
	turnOrMsgID = strings.TrimSpace(turnOrMsgID)
	normText := normCursorPrompt(text)
	normBase := normCursorPrompt(base)

	cursorLivePrompts.mu.Lock()
	pruneCursorLivePromptsLocked(now)
	afterCount := -1
	if baselineOverride >= 0 {
		afterCount = baselineOverride
	} else if b, ok := cursorLivePrompts.persistedUsers[sessionID]; ok && b.known {
		afterCount = b.count
	}

	// Suppress a late send acknowledgement or delayed probe for a turn already reconciled with SQLite.
	if isRecentlyReconciledLocked(sessionID, turnOrMsgID, normText, normBase, afterCount, now) {
		cursorLivePrompts.mu.Unlock()
		return false
	}

	list := cursorLivePrompts.bySession[sessionID]
	for i := range list {
		p := &list[i]
		sameID := turnOrMsgID != "" && (p.TurnID == turnOrMsgID || p.ID == turnOrMsgID)
		distinctIDs := turnOrMsgID != "" && p.TurnID != "" && turnOrMsgID != p.TurnID
		// Only match by text when at least one side lacks a turn ID, so distinct turns with identical text never collapse.
		sameText := !distinctIDs && (turnOrMsgID == "" || p.TurnID == "") &&
			(absInt64(atMs-p.At) <= cursorLivePromptDupWindowMs || absInt64(now-p.RecordedAt) <= cursorLivePromptDupWindowMs) &&
			(normCursorPrompt(p.Text) == normText || (normBase != "" && normCursorPrompt(p.BaseText) == normBase))
		if sameID || sameText {
			if imageCount > p.ImageCount || (len(base) > len(p.BaseText) && p.BaseText == "") {
				if imageCount > p.ImageCount {
					p.ImageCount = imageCount
				}
				p.Text = text
				if base != "" {
					p.BaseText = base
				}
				p.Seq = cursorLivePromptSeq.Add(1)
			}
			if p.TurnID == "" && turnOrMsgID != "" {
				p.TurnID = turnOrMsgID
			}
			if afterCount >= 0 && (p.AfterUserCount < 0 || afterCount < p.AfterUserCount) {
				p.AfterUserCount = afterCount
			}
			if atMs < p.At {
				p.At = atMs
			}
			p.RecordedAt = now
			p.SettledAt = 0
			cursorLivePrompts.bySession[sessionID] = list
			cursorLivePrompts.mu.Unlock()
			return true
		}
	}
	seq := cursorLivePromptSeq.Add(1)
	id := turnOrMsgID
	if id == "" {
		id = fmt.Sprintf("p%d", seq)
	}
	entry := cursorLivePrompt{
		ID:             id,
		TurnID:         turnOrMsgID,
		Text:           text,
		BaseText:       base,
		ImageCount:     imageCount,
		At:             atMs,
		RecordedAt:     now,
		AfterUserCount: afterCount,
		Seq:            seq,
	}
	list = append(list, entry)
	if len(list) > cursorLivePromptMaxPerSess {
		list = list[len(list)-cursorLivePromptMaxPerSess:]
	}
	cursorLivePrompts.bySession[sessionID] = list
	if len(cursorLivePrompts.bySession) > cursorLivePromptMaxSessions {
		evictOldestCursorLivePromptSessionLocked()
	}
	cursorLivePrompts.mu.Unlock()
	wakeThreadPush()
	return true
}

func isRecentlyReconciledLocked(sessionID, turnID, normText, normBase string, afterCount int, now int64) bool {
	recs := cursorLivePrompts.recentReconciled[sessionID]
	if len(recs) == 0 {
		return false
	}
	ttlMs := int64(cursorLivePromptReconciledTTL / time.Millisecond)
	for _, r := range recs {
		if now-r.at > ttlMs {
			continue
		}
		if turnID != "" && r.turnID != "" && r.turnID == turnID {
			return true
		}
		if turnID == "" && afterCount >= 0 && r.committedOrdinal >= afterCount {
			if (normText != "" && r.normText == normText) || (normBase != "" && r.normBase == normBase) {
				return true
			}
		}
	}
	return false
}

func markCursorLivePromptSettled(sessionID, turnID string) {
	sessionID = strings.TrimSpace(sessionID)
	turnID = strings.TrimSpace(turnID)
	if sessionID == "" {
		return
	}
	now := time.Now().UnixMilli()
	changed := false
	cursorLivePrompts.mu.Lock()
	list := cursorLivePrompts.bySession[sessionID]
	for i := range list {
		if turnID == "" || list[i].TurnID == "" || list[i].TurnID == turnID || list[i].ID == turnID {
			if list[i].SettledAt == 0 {
				list[i].SettledAt = now
				changed = true
			}
		}
	}
	if changed {
		cursorLivePrompts.bySession[sessionID] = list
	}
	cursorLivePrompts.mu.Unlock()
	if changed {
		wakeThreadPush()
	}
}

func clearCursorLivePrompt(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	cursorLivePrompts.mu.Lock()
	_, had := cursorLivePrompts.bySession[sessionID]
	delete(cursorLivePrompts.bySession, sessionID)
	delete(cursorLivePrompts.recentReconciled, sessionID)
	cursorLivePrompts.mu.Unlock()
	if had {
		wakeThreadPush()
	}
}

func hasCursorLivePrompt(sessionID, turnID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	turnID = strings.TrimSpace(turnID)
	if sessionID == "" {
		return false
	}
	now := time.Now().UnixMilli()
	cursorLivePrompts.mu.Lock()
	defer cursorLivePrompts.mu.Unlock()
	list := cursorLivePrompts.bySession[sessionID]
	for _, p := range list {
		if now-p.RecordedAt > int64(cursorLivePromptTTL/time.Millisecond) {
			continue
		}
		if p.SettledAt > 0 && now-p.SettledAt > int64(cursorLivePromptIdleGrace/time.Millisecond) {
			continue
		}
		if turnID != "" && p.TurnID != "" && p.TurnID != turnID && p.ID != turnID {
			continue
		}
		return true
	}
	return false
}

func cursorLivePromptStamp(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	active := isCursorSessionActiveForLivePrompt(sessionID)
	now := time.Now().UnixMilli()
	cursorLivePrompts.mu.Lock()
	defer cursorLivePrompts.mu.Unlock()
	list := cursorLivePrompts.bySession[sessionID]
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range list {
		if !cursorLivePromptVisible(p, active, now) {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("|lp=")
		} else {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d", p.Seq)
	}
	return b.String()
}

func isCursorSessionActiveForLivePrompt(sessionID string) bool {
	s := sessionFor(sid(ToolCursor, sessionID))
	return s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission)
}

func cursorLivePromptVisible(p cursorLivePrompt, active bool, now int64) bool {
	if now-p.RecordedAt > int64(cursorLivePromptTTL/time.Millisecond) {
		return false
	}
	if p.SettledAt > 0 && now-p.SettledAt > int64(cursorLivePromptIdleGrace/time.Millisecond) {
		return false
	}
	if !active && now-p.RecordedAt > int64(cursorLivePromptIdleGrace/time.Millisecond) {
		return false
	}
	return true
}

func cursorLivePromptMatchesPersisted(persistedText string, p cursorLivePrompt) bool {
	got := normCursorPrompt(persistedText)
	if got == "" {
		return false
	}
	wantFull := normCursorPrompt(p.Text)
	if wantFull != "" && got == wantFull {
		return true
	}
	wantBase := normCursorPrompt(p.BaseText)
	if wantBase == "" {
		return false
	}
	if got == wantBase {
		return true
	}
	gotBase := normCursorPrompt(reCursorImgNoteSuffix.ReplaceAllString(persistedText, ""))
	if gotBase != "" && gotBase == wantBase {
		return true
	}
	return false
}

// applyCursorLivePrompts overlays unpersisted user prompts onto a shallow copy at the presentation boundary.
func applyCursorLivePrompts(threadID, sessionID string, items []*OItem, runs []*ORun) ([]*OItem, []*ORun) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return items, runs
	}
	type persistedUser struct {
		ordinal   int
		startedAt int64
		text      string
	}
	var users []persistedUser
	var lastTs int64
	lastUserIdx := -1
	hasReplyAfterLastUser := false
	for idx, it := range items {
		if it == nil {
			continue
		}
		if it.EndedAt > lastTs {
			lastTs = it.EndedAt
		}
		if it.StartedAt > lastTs {
			lastTs = it.StartedAt
		}
		if it.Kind == "user" {
			lastUserIdx = idx
			hasReplyAfterLastUser = false
			users = append(users, persistedUser{ordinal: len(users), startedAt: it.StartedAt, text: it.Text})
		} else if lastUserIdx >= 0 && it.Kind != "reasoning" {
			hasReplyAfterLastUser = true
		}
	}
	for _, r := range runs {
		if r != nil && r.StartedAt > lastTs {
			lastTs = r.StartedAt
		}
	}

	now := time.Now().UnixMilli()
	active := isCursorSessionActiveForLivePrompt(sessionID)

	cursorLivePrompts.mu.Lock()
	if len(cursorLivePrompts.persistedUsers) > cursorLivePromptMaxSessions*4 {
		clear(cursorLivePrompts.persistedUsers)
	}
	cursorLivePrompts.persistedUsers[sessionID] = cursorPersistedBaseline{count: len(users), known: true}

	rawList := cursorLivePrompts.bySession[sessionID]
	if len(rawList) == 0 {
		cursorLivePrompts.mu.Unlock()
		return items, runs
	}
	usedUser := make([]bool, len(users))
	var kept []cursorLivePrompt
	var overlay []cursorLivePrompt
	for _, p := range rawList {
		if now-p.RecordedAt > int64(cursorLivePromptTTL/time.Millisecond) {
			continue
		}
		matchedIdx := -1
		for i, u := range users {
			if usedUser[i] {
				continue
			}
			if !cursorLivePromptMatchesPersisted(u.text, p) {
				continue
			}
			if p.AfterUserCount >= 0 {
				if u.ordinal >= p.AfterUserCount || (len(users) <= p.AfterUserCount && u.startedAt > 0 && u.startedAt >= p.At-cursorLivePromptColdSlackMs) {
					matchedIdx = i
					break
				}
			} else {
				// Cold cache: require tight timestamp proximity or an unresponded tail prompt so older identical turns stay distinct.
				if (u.startedAt > 0 && u.startedAt >= p.At-cursorLivePromptColdSlackMs) ||
					(u.startedAt == 0 && u.ordinal == len(users)-1 && !hasReplyAfterLastUser) {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			usedUser[matchedIdx] = true
			recs := append(cursorLivePrompts.recentReconciled[sessionID], cursorReconciledPrompt{
				turnID:           p.TurnID,
				normText:         normCursorPrompt(p.Text),
				normBase:         normCursorPrompt(p.BaseText),
				committedOrdinal: users[matchedIdx].ordinal,
				at:               now,
			})
			if len(recs) > cursorLivePromptMaxPerSess {
				recs = recs[len(recs)-cursorLivePromptMaxPerSess:]
			}
			cursorLivePrompts.recentReconciled[sessionID] = recs
			continue
		}
		if !cursorLivePromptVisible(p, active, now) {
			continue
		}
		kept = append(kept, p)
		overlay = append(overlay, p)
	}
	if len(kept) == 0 {
		delete(cursorLivePrompts.bySession, sessionID)
	} else {
		cursorLivePrompts.bySession[sessionID] = kept
	}
	cursorLivePrompts.mu.Unlock()

	if len(overlay) == 0 {
		return items, runs
	}

	outItems := make([]*OItem, len(items), len(items)+len(overlay))
	copy(outItems, items)
	outRuns := make([]*ORun, len(runs), len(runs)+len(overlay))
	for i, r := range runs {
		if r == nil {
			continue
		}
		cp := *r
		outRuns[i] = &cp
	}
	for i := len(outRuns) - 1; i >= 0; i-- {
		if outRuns[i] != nil && outRuns[i].Status == "running" {
			outRuns[i].Status = "completed"
			if outRuns[i].EndedAt == 0 {
				outRuns[i].EndedAt = max(lastTs, outRuns[i].StartedAt)
			}
			break
		}
	}
	nextTs := lastTs
	for i, p := range overlay {
		ts := p.At
		if ts <= nextTs {
			ts = nextTs + 1
		}
		nextTs = ts
		runStatus := "running"
		runEnded := int64(0)
		if i < len(overlay)-1 {
			runStatus = "completed"
			runEnded = ts
		}
		runID := sanitizeCursorID(threadID + "@live-" + p.ID)
		outRuns = append(outRuns, &ORun{
			ID:        runID,
			ThreadID:  threadID,
			Index:     len(outRuns),
			Prompt:    p.Text,
			Status:    runStatus,
			StartedAt: ts,
			EndedAt:   runEnded,
		})
		outItems = append(outItems, &OItem{
			ID:        sanitizeCursorID(threadID + "@live-" + p.ID + ".0"),
			ThreadID:  threadID,
			RunID:     runID,
			Kind:      "user",
			Status:    "completed",
			Text:      p.Text,
			StartedAt: ts,
			EndedAt:   ts,
		})
	}
	return outItems, outRuns
}

func pruneCursorLivePromptsLocked(now int64) {
	ttlMs := int64(cursorLivePromptTTL / time.Millisecond)
	for sidKey, list := range cursorLivePrompts.bySession {
		var kept []cursorLivePrompt
		for _, p := range list {
			if now-p.RecordedAt <= ttlMs {
				kept = append(kept, p)
			}
		}
		if len(kept) == 0 {
			delete(cursorLivePrompts.bySession, sidKey)
		} else {
			cursorLivePrompts.bySession[sidKey] = kept
		}
	}
	recTTL := int64(cursorLivePromptReconciledTTL / time.Millisecond)
	for sidKey, recs := range cursorLivePrompts.recentReconciled {
		var kept []cursorReconciledPrompt
		for _, r := range recs {
			if now-r.at <= recTTL {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(cursorLivePrompts.recentReconciled, sidKey)
		} else {
			cursorLivePrompts.recentReconciled[sidKey] = kept
		}
	}
}

func evictOldestCursorLivePromptSessionLocked() {
	var oldKey string
	var oldAt int64
	for k, list := range cursorLivePrompts.bySession {
		var last int64
		for _, p := range list {
			if p.RecordedAt > last {
				last = p.RecordedAt
			}
		}
		if oldKey == "" || last < oldAt {
			oldKey, oldAt = k, last
		}
	}
	if oldKey != "" {
		delete(cursorLivePrompts.bySession, oldKey)
	}
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// extractCursorAttachUserMessage parses an InteractionUpdate.userMessageAppended frame from AttachSession.
func extractCursorAttachUserMessage(raw json.RawMessage) (msgID, text string, imageCount int, startedAtMs int64, ok bool) {
	if len(raw) == 0 {
		return "", "", 0, 0, false
	}
	var upd struct {
		MessageStartedAtMs  CursorDaemonInt64 `json:"messageStartedAtMs"`
		UserMessageAppended *struct {
			UserMessage *struct {
				Text            string            `json:"text"`
				RichText        string            `json:"richText"`
				MessageID       string            `json:"messageId"`
				StartedAtMs     CursorDaemonInt64 `json:"startedAtMs"`
				CompletedAtMs   CursorDaemonInt64 `json:"completedAtMs"`
				SelectedContext *struct {
					SelectedImages []json.RawMessage `json:"selectedImages"`
				} `json:"selectedContext"`
			} `json:"userMessage"`
		} `json:"userMessageAppended"`
	}
	if json.Unmarshal(raw, &upd) != nil || upd.UserMessageAppended == nil || upd.UserMessageAppended.UserMessage == nil {
		return "", "", 0, 0, false
	}
	um := upd.UserMessageAppended.UserMessage
	text = strings.TrimSpace(um.Text)
	if text == "" && strings.TrimSpace(um.RichText) != "" {
		text = strings.TrimSpace(extractCursorRichText(um.RichText))
	}
	if um.SelectedContext != nil {
		imageCount = len(um.SelectedContext.SelectedImages)
	}
	if text == "" && imageCount == 0 {
		return "", "", 0, 0, false
	}
	startedAtMs = firstOfInt64(int64(um.StartedAtMs), int64(upd.MessageStartedAtMs), int64(um.CompletedAtMs))
	return strings.TrimSpace(um.MessageID), text, imageCount, startedAtMs, true
}

// scheduleCursorHostPromptProbe falls back to AttachSession when hooks did not supply an active turn's prompt.
func scheduleCursorHostPromptProbe(sockPath, sessionID, turnID string, delay time.Duration) {
	sockPath = filepath.Clean(strings.TrimSpace(sockPath))
	sessionID = strings.TrimSpace(sessionID)
	turnID = strings.TrimSpace(turnID)
	if sockPath == "" || sockPath == "." || !isSafeHostSessionID(sessionID) {
		return
	}
	if hasCursorLivePrompt(sessionID, turnID) {
		return
	}
	probeKey := sockPath + "\x00" + sessionID
	ctx, cancel := context.WithCancel(context.Background())
	probe := &cursorPromptProbe{turnID: turnID, cancel: cancel}

	cursorLivePrompts.mu.Lock()
	if prev := cursorLivePrompts.probing[probeKey]; prev != nil {
		if prev.turnID == turnID && turnID != "" {
			cursorLivePrompts.mu.Unlock()
			cancel()
			return
		}
		prev.cancel()
	}
	cursorLivePrompts.probing[probeKey] = probe
	cursorLivePrompts.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			cursorLivePrompts.mu.Lock()
			if cursorLivePrompts.probing[probeKey] == probe {
				delete(cursorLivePrompts.probing, probeKey)
			}
			cursorLivePrompts.mu.Unlock()
		}()
		wait := func(d time.Duration) bool {
			if d <= 0 {
				return ctx.Err() == nil
			}
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}
		if !wait(delay) {
			return
		}
		if hasCursorLivePrompt(sessionID, turnID) {
			return
		}
		// Retry briefly if Store has not flipped to Running yet; never attach to idle sessions.
		if !isCursorSessionActiveForLivePrompt(sessionID) {
			if !wait(300*time.Millisecond) || !isCursorSessionActiveForLivePrompt(sessionID) || hasCursorLivePrompt(sessionID, turnID) {
				return
			}
		}
		rpcCtx, rpcCancel := context.WithTimeout(ctx, 2*time.Second)
		defer rpcCancel()
		cl := NewCursorDaemonClient(sockPath,
			WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
			WithCursorDaemonDialTimeout(800*time.Millisecond),
		)
		defer cl.Close()
		probeCursorHostRunningPrompt(rpcCtx, cl, sessionID, turnID)
	}()
}

var errCursorAttachCaptured = fmt.Errorf("captured")

// probeCursorHostRunningPrompt reads AttachSession replay until it captures the requested turn's user message.
func probeCursorHostRunningPrompt(ctx context.Context, client *CursorDaemonClient, sessionID, turnID string) bool {
	if client == nil || !isSafeHostSessionID(sessionID) {
		return false
	}
	turnID = strings.TrimSpace(turnID)
	attachCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	captured := false
	frames := 0
	currentTurnID := ""
	type candidateMsg struct {
		msgID, text string
		imgs        int
		atMs        int64
	}
	var fallback *candidateMsg
	req := &CursorDaemonAttachSessionRequest{
		SessionID:        sessionID,
		TurnID:           turnID,
		ClientInstanceID: "agent-monitor-prompt-probe",
	}
	err := client.AttachSession(attachCtx, req, func(ev CursorDaemonSessionEvent) error {
		frames++
		if ev.TurnStarted != nil && strings.TrimSpace(ev.TurnStarted.TurnID) != "" {
			currentTurnID = strings.TrimSpace(ev.TurnStarted.TurnID)
		}
		if msgID, text, imgs, atMs, ok := extractCursorAttachUserMessage(ev.InteractionUpdate); ok {
			if turnID != "" && currentTurnID != "" && currentTurnID != turnID {
				return nil
			}
			if turnID == "" || currentTurnID == turnID {
				key := firstOf(currentTurnID, turnID, msgID)
				if recordCursorLivePrompt(sessionID, key, text, imgs, atMs) {
					captured = true
				}
				cancel()
				return errCursorAttachCaptured
			}
			fallback = &candidateMsg{msgID: msgID, text: text, imgs: imgs, atMs: atMs}
		}
		if ev.TurnSettled != nil || (ev.Keepalive != nil && *ev.Keepalive) || frames >= 64 {
			cancel()
			return errCursorAttachCaptured
		}
		return nil
	})
	if !captured && fallback != nil && ctx.Err() == nil {
		now := time.Now().UnixMilli()
		if fallback.atMs == 0 || absInt64(now-fallback.atMs) <= 15_000 {
			if recordCursorLivePrompt(sessionID, fallback.msgID, fallback.text, fallback.imgs, fallback.atMs) {
				captured = true
			}
		}
	}
	if err != nil && !errors.Is(err, errCursorAttachCaptured) && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
		log.Printf("cursor-host: prompt probe %s: %v", sessionID, err)
	}
	return captured
}
