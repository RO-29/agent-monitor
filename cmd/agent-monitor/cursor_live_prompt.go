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
	cursorLivePromptMaxKnownTurns = 64
	cursorLivePromptTTL           = 30 * time.Minute
	cursorLivePromptIdleGrace     = 5 * time.Second
	cursorLivePromptReconciledTTL = 60 * time.Second
	cursorLivePromptDupWindowMs   = 10_000
	cursorLivePromptProbeMergeMs  = 3_000
	cursorLivePromptColdSlackMs   = 5_000
	cursorLivePromptMinuteMs      = 60_000
)

var reCursorImgNoteSuffix = regexp.MustCompile(`(?:\n)?\[\d+\s+images?\s+attached\]\s*$`)

type cursorLivePromptSource uint8

const (
	cursorLiveSourceHook cursorLivePromptSource = iota
	cursorLiveSourceSend
	cursorLiveSourceProbe
)

func cursorLiveSourceMask(src cursorLivePromptSource) uint8 {
	return 1 << uint8(src)
}

type cursorHookAttachment struct {
	Type     string `json:"type"`
	FilePath string `json:"file_path"`
	Path     string `json:"path"`
}

// cursorPromptBaseline snapshots persisted user state before an explicit outbound send.
type cursorPromptBaseline struct {
	count          int
	lastUserItemID string
	capturedAt     int64
	explicit       bool
}

type cursorLivePrompt struct {
	ID                    string
	TurnID                string
	AltTurnIDs            []string
	ExcludedUserItemIDs   []string
	Text                  string
	BaseText              string
	ImageCount            int
	At                    int64
	RecordedAt            int64
	SettledAt             int64
	AfterUserCount        int // -1 when baseline persisted count was unknown or post-start
	PreExistingLastUserID string
	ExplicitPreSubmit     bool
	Sources               uint8
	Seq                   uint64
}

func (p cursorLivePrompt) excludesUserItem(itemID string) bool {
	if itemID == "" {
		return false
	}
	for _, id := range p.ExcludedUserItemIDs {
		if id == itemID {
			return true
		}
	}
	return false
}

func (p *cursorLivePrompt) addExcludedUserItem(itemID string) {
	if itemID == "" || p.excludesUserItem(itemID) {
		return
	}
	p.ExcludedUserItemIDs = append(p.ExcludedUserItemIDs, itemID)
}

func (p cursorLivePrompt) hasTurnID() bool {
	return p.TurnID != "" || len(p.AltTurnIDs) > 0
}

func (p cursorLivePrompt) matchesTurnID(turnID string) bool {
	if turnID == "" {
		return false
	}
	if p.TurnID == turnID {
		return true
	}
	for _, alt := range p.AltTurnIDs {
		if alt == turnID {
			return true
		}
	}
	return false
}

func (p *cursorLivePrompt) addTurnID(turnID string) bool {
	if turnID == "" || p.matchesTurnID(turnID) {
		return false
	}
	if p.TurnID == "" {
		p.TurnID = turnID
		return true
	}
	p.AltTurnIDs = append(p.AltTurnIDs, turnID)
	return true
}

type cursorPersistedBaseline struct {
	count             int
	known             bool
	lastUserItemID    string
	lastUserCompleted bool
	knownTurnIDs      map[string]string // persisted TurnID -> user item ID
	turnIDOrder       []string
}

type cursorPersistedUser struct {
	ordinal            int
	itemID             string
	turnID             string
	startedAt          int64
	runEndedAt         int64
	runStatus          string
	endsWithAgentReply bool
	hasAnyReply        bool
	text               string
}

type cursorReconciledPrompt struct {
	turnID           string
	altTurnIDs       []string
	normText         string
	normBase         string
	committedOrdinal int
	promptAt         int64
	at               int64
}

func (r cursorReconciledPrompt) matchesTurnID(turnID string) bool {
	if turnID == "" {
		return false
	}
	if r.turnID == turnID {
		return true
	}
	for _, alt := range r.altTurnIDs {
		if alt == turnID {
			return true
		}
	}
	return false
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

func isCursorImageOnlyNote(s string) bool {
	t := strings.TrimSpace(s)
	return t != "" && reCursorImgNoteSuffix.MatchString(t) && strings.TrimSpace(reCursorImgNoteSuffix.ReplaceAllString(t, "")) == ""
}

func hasWrappedCursorPromptTags(s string) bool {
	return (strings.Contains(s, "<user_query>") && strings.Contains(s, "</user_query>")) ||
		(strings.Contains(s, "<image_files>") && strings.Contains(s, "</image_files>"))
}

func formatCursorLivePromptText(prompt string, imageCount int) (text, base string) {
	cleaned := strings.TrimSpace(prompt)
	if cleaned != "" && hasWrappedCursorPromptTags(cleaned) {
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

// captureCursorPromptBaseline snapshots the known persisted user state before initiating a send.
func captureCursorPromptBaseline(sessionID string) cursorPromptBaseline {
	now := time.Now().UnixMilli()
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return cursorPromptBaseline{count: -1, capturedAt: now, explicit: true}
	}
	cursorLivePrompts.mu.Lock()
	b, ok := cursorLivePrompts.persistedUsers[sessionID]
	cursorLivePrompts.mu.Unlock()
	if !ok || !b.known {
		return cursorPromptBaseline{count: -1, capturedAt: now, explicit: true}
	}
	return cursorPromptBaseline{
		count:          b.count,
		lastUserItemID: b.lastUserItemID,
		capturedAt:     now,
		explicit:       true,
	}
}

func recordCursorLivePrompt(sessionID, turnOrMsgID, prompt string, imageCount int, atMs int64) bool {
	return recordCursorLivePromptInternal(sessionID, turnOrMsgID, prompt, imageCount, atMs, cursorPromptBaseline{count: -1}, cursorLiveSourceHook)
}

// recordCursorLivePromptWithBaseline caches an outbound send prompt using its pre-send baseline.
func recordCursorLivePromptWithBaseline(sessionID, turnOrMsgID, prompt string, imageCount int, atMs int64, baseline cursorPromptBaseline) bool {
	src := cursorLiveSourceHook
	if baseline.explicit {
		src = cursorLiveSourceSend
	}
	return recordCursorLivePromptInternal(sessionID, turnOrMsgID, prompt, imageCount, atMs, baseline, src)
}

func recordCursorLivePromptProbe(sessionID, turnID, prompt string, imageCount int, atMs int64) bool {
	return recordCursorLivePromptInternal(sessionID, turnID, prompt, imageCount, atMs, cursorPromptBaseline{count: -1}, cursorLiveSourceProbe)
}

func isCursorTurnPersistedLocked(sessionID, turnID string) bool {
	if turnID == "" {
		return false
	}
	b, ok := cursorLivePrompts.persistedUsers[sessionID]
	if !ok || len(b.knownTurnIDs) == 0 {
		return false
	}
	_, exists := b.knownTurnIDs[turnID]
	return exists
}

func isCursorTurnKnownPersistedOrReconciled(sessionID, turnID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	turnID = strings.TrimSpace(turnID)
	if sessionID == "" || turnID == "" {
		return false
	}
	now := time.Now().UnixMilli()
	cursorLivePrompts.mu.Lock()
	defer cursorLivePrompts.mu.Unlock()
	if isCursorTurnPersistedLocked(sessionID, turnID) {
		return true
	}
	ttlMs := int64(cursorLivePromptReconciledTTL / time.Millisecond)
	for _, r := range cursorLivePrompts.recentReconciled[sessionID] {
		if now-r.at <= ttlMs && r.matchesTurnID(turnID) {
			return true
		}
	}
	return false
}

func recordCursorLivePromptInternal(sessionID, turnID, prompt string, imageCount int, atMs int64, baseline cursorPromptBaseline, source cursorLivePromptSource) bool {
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
	turnID = strings.TrimSpace(turnID)
	normText := normCursorPrompt(text)
	normBase := normCursorPrompt(base)
	srcMask := cursorLiveSourceMask(source)

	cursorLivePrompts.mu.Lock()
	pruneCursorLivePromptsLocked(now)

	// Never overlay a turn whose TurnID is already committed; also clear any unsettled cross-source alias.
	if turnID != "" && isCursorTurnPersistedLocked(sessionID, turnID) {
		dropped := dropCrossSourcePersistedAliasLocked(sessionID, turnID, normText, normBase, srcMask, atMs, now)
		cursorLivePrompts.mu.Unlock()
		if dropped {
			wakeThreadPush()
		}
		return false
	}

	afterCount := -1
	preExistingLastUserID := ""
	explicitPreSubmit := false
	switch source {
	case cursorLiveSourceProbe:
		// Probes run after TurnStarted so count may be post-commit, but a completed prior turn still pre-dates this turn.
		afterCount = -1
		if b, ok := cursorLivePrompts.persistedUsers[sessionID]; ok && b.known && b.lastUserItemID != "" && b.lastUserCompleted {
			preExistingLastUserID = b.lastUserItemID
		}
	case cursorLiveSourceSend:
		afterCount = baseline.count
		preExistingLastUserID = baseline.lastUserItemID
		explicitPreSubmit = baseline.explicit
	default:
		if b, ok := cursorLivePrompts.persistedUsers[sessionID]; ok && b.known {
			afterCount = b.count
			// Only lock the last user item as pre-existing when it already ended with a final assistant reply.
			if b.lastUserItemID != "" && b.lastUserCompleted {
				preExistingLastUserID = b.lastUserItemID
			}
		}
	}

	if isRecentlyReconciledLocked(sessionID, turnID, normText, normBase, afterCount, baseline, source, atMs, now) {
		cursorLivePrompts.mu.Unlock()
		return false
	}

	list := cursorLivePrompts.bySession[sessionID]
	matchIdx := -1
	// Pass 1: prefer an exact TurnID match over any text heuristic.
	if turnID != "" {
		for i := range list {
			if list[i].matchesTurnID(turnID) || list[i].ID == turnID {
				matchIdx = i
				break
			}
		}
	}
	// Pass 2: merge by text into an unsettled entry when an ID is missing or another source reports this turn.
	if matchIdx < 0 {
		for i := range list {
			p := &list[i]
			if p.SettledAt != 0 {
				continue
			}
			distinctIDs := turnID != "" && p.hasTurnID() && !p.matchesTurnID(turnID)
			textMatch := normCursorPrompt(p.Text) == normText || (normBase != "" && normCursorPrompt(p.BaseText) == normBase)
			if !textMatch {
				continue
			}
			withinWindow := absInt64(atMs-p.At) <= cursorLivePromptDupWindowMs || absInt64(now-p.RecordedAt) <= cursorLivePromptDupWindowMs
			canTextDedup := !distinctIDs && (turnID == "" || !p.hasTurnID()) && withinWindow
			crossSourceMerge := (p.Sources&srcMask) == 0 &&
				absInt64(atMs-p.At) <= cursorLivePromptProbeMergeMs && absInt64(now-p.RecordedAt) <= cursorLivePromptProbeMergeMs
			if canTextDedup || crossSourceMerge {
				matchIdx = i
				break
			}
		}
	}
	if matchIdx >= 0 {
		p := &list[matchIdx]
		bumped := false
		if imageCount > p.ImageCount || (len(base) > len(p.BaseText) && p.BaseText == "") {
			if imageCount > p.ImageCount {
				p.ImageCount = imageCount
			}
			p.Text = text
			if base != "" {
				p.BaseText = base
			}
			bumped = true
		}
		prevTurnID := p.TurnID
		if p.addTurnID(turnID) && p.TurnID != prevTurnID {
			bumped = true
		}
		if bumped {
			p.Seq = cursorLivePromptSeq.Add(1)
		}
		if explicitPreSubmit {
			if afterCount >= 0 && (!p.ExplicitPreSubmit || p.AfterUserCount < 0 || afterCount < p.AfterUserCount) {
				p.AfterUserCount = afterCount
				p.PreExistingLastUserID = preExistingLastUserID
				p.ExplicitPreSubmit = true
			}
		} else if !p.ExplicitPreSubmit && afterCount >= 0 && (p.AfterUserCount < 0 || afterCount < p.AfterUserCount) {
			p.AfterUserCount = afterCount
			if preExistingLastUserID != "" && p.PreExistingLastUserID == "" {
				p.PreExistingLastUserID = preExistingLastUserID
			}
		}
		p.Sources |= srcMask
		if atMs < p.At {
			p.At = atMs
		}
		p.RecordedAt = now
		cursorLivePrompts.bySession[sessionID] = list
		cursorLivePrompts.mu.Unlock()
		if bumped {
			wakeThreadPush()
		}
		return true
	}
	seq := cursorLivePromptSeq.Add(1)
	id := turnID
	if id == "" {
		id = fmt.Sprintf("p%d", seq)
	}
	entry := cursorLivePrompt{
		ID:                    id,
		TurnID:                turnID,
		Text:                  text,
		BaseText:              base,
		ImageCount:            imageCount,
		At:                    atMs,
		RecordedAt:            now,
		AfterUserCount:        afterCount,
		PreExistingLastUserID: preExistingLastUserID,
		ExplicitPreSubmit:     explicitPreSubmit,
		Sources:               srcMask,
		Seq:                   seq,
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

func dropCrossSourcePersistedAliasLocked(sessionID, turnID, normText, normBase string, srcMask uint8, atMs, now int64) bool {
	list := cursorLivePrompts.bySession[sessionID]
	if len(list) == 0 {
		return false
	}
	persistedItemID := cursorLivePrompts.persistedUsers[sessionID].knownTurnIDs[turnID]
	dropIdx := -1
	for i, p := range list {
		if p.matchesTurnID(turnID) {
			dropIdx = i
			break
		}
	}
	if dropIdx < 0 {
		for i, p := range list {
			if p.SettledAt != 0 || (p.Sources&srcMask) != 0 {
				continue
			}
			if persistedItemID != "" && (p.excludesUserItem(persistedItemID) || p.PreExistingLastUserID == persistedItemID) {
				continue
			}
			textMatch := normCursorPrompt(p.Text) == normText || (normBase != "" && normCursorPrompt(p.BaseText) == normBase)
			if textMatch && absInt64(atMs-p.At) <= cursorLivePromptProbeMergeMs && absInt64(now-p.RecordedAt) <= cursorLivePromptProbeMergeMs {
				dropIdx = i
				break
			}
		}
	}
	if dropIdx < 0 {
		return false
	}
	p := list[dropIdx]
	var alts []string
	for _, alt := range p.AltTurnIDs {
		if alt != "" && alt != turnID {
			alts = append(alts, alt)
		}
	}
	if p.TurnID != "" && p.TurnID != turnID {
		alts = append(alts, p.TurnID)
	}
	recs := append(cursorLivePrompts.recentReconciled[sessionID], cursorReconciledPrompt{
		turnID:     turnID,
		altTurnIDs: alts,
		normText:   normCursorPrompt(p.Text),
		normBase:   normCursorPrompt(p.BaseText),
		promptAt:   p.At,
		at:         now,
	})
	if len(recs) > cursorLivePromptMaxPerSess {
		recs = recs[len(recs)-cursorLivePromptMaxPerSess:]
	}
	cursorLivePrompts.recentReconciled[sessionID] = recs

	kept := append(list[:dropIdx:dropIdx], list[dropIdx+1:]...)
	if len(kept) == 0 {
		delete(cursorLivePrompts.bySession, sessionID)
	} else {
		cursorLivePrompts.bySession[sessionID] = kept
	}
	return true
}

func isRecentlyReconciledLocked(sessionID, turnID, normText, normBase string, afterCount int, baseline cursorPromptBaseline, source cursorLivePromptSource, atMs, now int64) bool {
	recs := cursorLivePrompts.recentReconciled[sessionID]
	if len(recs) == 0 {
		return false
	}
	ttlMs := int64(cursorLivePromptReconciledTTL / time.Millisecond)
	for _, r := range recs {
		if now-r.at > ttlMs {
			continue
		}
		if turnID != "" && r.matchesTurnID(turnID) {
			return true
		}
		textMatches := (normText != "" && r.normText == normText) || (normBase != "" && r.normBase == normBase)
		if !textMatches {
			continue
		}
		if baseline.explicit && turnID == "" {
			if (afterCount >= 0 && r.committedOrdinal >= afterCount) ||
				(afterCount < 0 && baseline.capturedAt > 0 && baseline.capturedAt <= r.at) {
				return true
			}
		}
		if source == cursorLiveSourceProbe && (turnID == "" || r.turnID == "") &&
			!cursorLivePrompts.persistedUsers[sessionID].lastUserCompleted &&
			atMs > 0 && atMs <= r.at+1_000 && absInt64(atMs-r.promptAt) <= cursorLivePromptProbeMergeMs {
			return true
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
		if turnID == "" || !list[i].hasTurnID() || list[i].matchesTurnID(turnID) || list[i].ID == turnID {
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
		if turnID != "" && p.hasTurnID() && !p.matchesTurnID(turnID) && p.ID != turnID {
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
		return isCursorImageOnlyNote(p.Text) && isCursorImageOnlyNote(persistedText)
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

func cursorPersistedTimeMatchesLive(u cursorPersistedUser, p cursorLivePrompt, active bool) bool {
	if u.startedAt <= 0 {
		return false
	}
	minuteAligned := u.startedAt%cursorLivePromptMinuteMs == 0
	// Do not let a completed turn swallow a new active prompt with the same text.
	if minuteAligned && active && u.endsWithAgentReply {
		return false
	}
	if active && u.endsWithAgentReply && u.runEndedAt > 0 && u.runEndedAt%cursorLivePromptMinuteMs != 0 && u.runEndedAt < p.At-1_000 {
		return false
	}
	if u.startedAt >= p.At-cursorLivePromptColdSlackMs {
		return true
	}
	if minuteAligned && u.startedAt+cursorLivePromptMinuteMs >= p.At-cursorLivePromptColdSlackMs {
		if u.runEndedAt > 0 && u.runEndedAt%cursorLivePromptMinuteMs != 0 && u.runEndedAt < p.At-cursorLivePromptColdSlackMs {
			return false
		}
		return true
	}
	return false
}

func cursorPersistedUserMatchesLive(u cursorPersistedUser, p cursorLivePrompt, users []cursorPersistedUser, preIdx int, active bool) bool {
	// Skip persisted users before preIdx; at preIdx, keep hooks open if intermediate text later gained tool calls.
	if preIdx >= 0 && (u.ordinal < preIdx || (u.ordinal == preIdx && (p.ExplicitPreSubmit || u.endsWithAgentReply))) {
		return false
	}
	totalUsers := len(users)
	isTail := u.ordinal == totalUsers-1
	timeOK := cursorPersistedTimeMatchesLive(u, p, active)

	if p.AfterUserCount >= 0 {
		if u.ordinal >= p.AfterUserCount {
			return true
		}
		if totalUsers < p.AfterUserCount && timeOK {
			return true
		}
		// Post-commit hook race: SQLite committed this in-progress turn before beforeSubmitPrompt arrived.
		if !p.ExplicitPreSubmit && totalUsers == p.AfterUserCount && isTail && !u.endsWithAgentReply {
			if timeOK || active {
				return true
			}
		}
		return false
	}

	// Cold cache or delayed AttachSession probe.
	if timeOK {
		return true
	}
	if isTail && !u.hasAnyReply && u.startedAt == 0 {
		return true
	}
	if isTail && active && !u.endsWithAgentReply {
		return true
	}
	return false
}

func addKnownCursorTurnIDLocked(b *cursorPersistedBaseline, turnID, itemID string) {
	if turnID == "" {
		return
	}
	if b.knownTurnIDs == nil {
		b.knownTurnIDs = map[string]string{}
	}
	if _, exists := b.knownTurnIDs[turnID]; exists {
		if itemID != "" {
			b.knownTurnIDs[turnID] = itemID
		}
		return
	}
	b.knownTurnIDs[turnID] = itemID
	b.turnIDOrder = append(b.turnIDOrder, turnID)
	for len(b.turnIDOrder) > cursorLivePromptMaxKnownTurns {
		old := b.turnIDOrder[0]
		b.turnIDOrder = b.turnIDOrder[1:]
		delete(b.knownTurnIDs, old)
	}
}

// applyCursorLivePrompts overlays unpersisted user prompts onto a shallow copy at the presentation boundary.
func applyCursorLivePrompts(threadID, sessionID string, items []*OItem, runs []*ORun) ([]*OItem, []*ORun) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return items, runs
	}
	runByID := make(map[string]*ORun, len(runs))
	var lastTs int64
	for _, r := range runs {
		if r == nil {
			continue
		}
		runByID[r.ID] = r
		if r.StartedAt > lastTs {
			lastTs = r.StartedAt
		}
	}
	var users []cursorPersistedUser
	lastUserIdx := -1
	for _, it := range items {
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
			u := cursorPersistedUser{
				ordinal:   len(users),
				itemID:    it.ID,
				startedAt: it.StartedAt,
				text:      it.Text,
			}
			if r := runByID[it.RunID]; r != nil {
				u.turnID = strings.TrimSpace(r.TurnID)
				u.runStatus = r.Status
				u.runEndedAt = r.EndedAt
			}
			users = append(users, u)
			lastUserIdx = len(users) - 1
		} else if lastUserIdx >= 0 {
			if it.Kind != "reasoning" {
				users[lastUserIdx].hasAnyReply = true
			}
			users[lastUserIdx].endsWithAgentReply = it.Kind == "agent"
		}
	}

	now := time.Now().UnixMilli()
	active := isCursorSessionActiveForLivePrompt(sessionID)

	cursorLivePrompts.mu.Lock()
	if len(cursorLivePrompts.persistedUsers) > cursorLivePromptMaxSessions*4 {
		clear(cursorLivePrompts.persistedUsers)
	}
	b := cursorLivePrompts.persistedUsers[sessionID]
	if items != nil || !b.known {
		b.known = true
		b.count = len(users)
		if len(users) > 0 {
			tail := users[len(users)-1]
			b.lastUserItemID = tail.itemID
			b.lastUserCompleted = tail.endsWithAgentReply
		} else {
			b.lastUserItemID = ""
			b.lastUserCompleted = false
		}
	}
	for _, u := range users {
		addKnownCursorTurnIDLocked(&b, u.turnID, u.itemID)
	}
	cursorLivePrompts.persistedUsers[sessionID] = b

	rawList := cursorLivePrompts.bySession[sessionID]
	if len(rawList) == 0 {
		cursorLivePrompts.mu.Unlock()
		return items, runs
	}
	usedUser := make([]bool, len(users))
	var claimedItemIDs []string
	var kept []cursorLivePrompt
	var overlay []cursorLivePrompt
	for _, p := range rawList {
		if now-p.RecordedAt > int64(cursorLivePromptTTL/time.Millisecond) {
			continue
		}
		matchedIdx := -1
		// Pass 1: exact persisted TurnID match (providerOptions.cursor.requestId or bubble.requestId).
		if p.hasTurnID() {
			for i, u := range users {
				if usedUser[i] || u.turnID == "" {
					continue
				}
				if p.matchesTurnID(u.turnID) {
					matchedIdx = i
					break
				}
			}
		}
		// Pass 2: text + baseline/timestamp match when either side lacks a TurnID.
		if matchedIdx < 0 {
			preIdx := -1
			if p.PreExistingLastUserID != "" {
				for i, u := range users {
					if u.itemID == p.PreExistingLastUserID {
						preIdx = i
						break
					}
				}
			}
			for i, u := range users {
				if usedUser[i] || p.excludesUserItem(u.itemID) {
					continue
				}
				if p.hasTurnID() && u.turnID != "" && !p.matchesTurnID(u.turnID) {
					continue
				}
				if !cursorLivePromptMatchesPersisted(u.text, p) {
					continue
				}
				if cursorPersistedUserMatchesLive(u, p, users, preIdx, active) {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			usedUser[matchedIdx] = true
			mu := users[matchedIdx]
			if mu.itemID != "" {
				claimedItemIDs = append(claimedItemIDs, mu.itemID)
			}
			recTurnID := firstOf(p.TurnID, mu.turnID)
			var recAlts []string
			for _, alt := range p.AltTurnIDs {
				if alt != "" && alt != recTurnID {
					recAlts = append(recAlts, alt)
				}
			}
			if mu.turnID != "" && mu.turnID != recTurnID && !p.matchesTurnID(mu.turnID) {
				recAlts = append(recAlts, mu.turnID)
			}
			recs := append(cursorLivePrompts.recentReconciled[sessionID], cursorReconciledPrompt{
				turnID:           recTurnID,
				altTurnIDs:       recAlts,
				normText:         normCursorPrompt(p.Text),
				normBase:         normCursorPrompt(p.BaseText),
				committedOrdinal: mu.ordinal,
				promptAt:         p.At,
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
	if len(claimedItemIDs) > 0 {
		for i := range kept {
			for _, id := range claimedItemIDs {
				kept[i].addExcludedUserItem(id)
			}
		}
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
			TurnID:    p.TurnID,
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
	if hasCursorLivePrompt(sessionID, turnID) || isCursorTurnKnownPersistedOrReconciled(sessionID, turnID) {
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
		if hasCursorLivePrompt(sessionID, turnID) || isCursorTurnKnownPersistedOrReconciled(sessionID, turnID) {
			return
		}
		// Retry briefly if Store has not flipped to Running yet; never attach to idle sessions.
		if !isCursorSessionActiveForLivePrompt(sessionID) {
			if !wait(300*time.Millisecond) || !isCursorSessionActiveForLivePrompt(sessionID) ||
				hasCursorLivePrompt(sessionID, turnID) || isCursorTurnKnownPersistedOrReconciled(sessionID, turnID) {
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
	if isCursorTurnKnownPersistedOrReconciled(sessionID, turnID) {
		return false
	}
	attachCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	captured := false
	frames := 0
	currentTurnID := ""
	type candidateMsg struct {
		text string
		imgs int
		atMs int64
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
		if _, text, imgs, atMs, ok := extractCursorAttachUserMessage(ev.InteractionUpdate); ok {
			if turnID != "" && currentTurnID != "" && currentTurnID != turnID {
				return nil
			}
			if turnID == "" || currentTurnID == turnID {
				key := firstOf(currentTurnID, turnID)
				if recordCursorLivePromptProbe(sessionID, key, text, imgs, atMs) {
					captured = true
				}
				cancel()
				return errCursorAttachCaptured
			}
			fallback = &candidateMsg{text: text, imgs: imgs, atMs: atMs}
		}
		settledID := ""
		if ev.TurnSettled != nil {
			settledID = strings.TrimSpace(ev.TurnSettled.TurnID)
		}
		settledTarget := ev.TurnSettled != nil && (turnID == "" || settledID == "" || settledID == turnID)
		if settledTarget || (ev.Keepalive != nil && *ev.Keepalive) || frames >= 64 {
			cancel()
			return errCursorAttachCaptured
		}
		return nil
	})
	if !captured && fallback != nil && ctx.Err() == nil {
		now := time.Now().UnixMilli()
		if fallback.atMs == 0 || absInt64(now-fallback.atMs) <= 15_000 {
			if recordCursorLivePromptProbe(sessionID, "", fallback.text, fallback.imgs, fallback.atMs) {
				captured = true
			}
		}
	}
	if err != nil && !errors.Is(err, errCursorAttachCaptured) && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
		log.Printf("cursor-host: prompt probe %s: %v", sessionID, err)
	}
	return captured
}
