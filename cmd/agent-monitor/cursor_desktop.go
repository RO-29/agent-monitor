package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cursor desktop keeps its agent chats in globalStorage/state.vscdb (cursorDiskKV). Three layouts exist:
// A: composerData.fullConversationHeadersOnly + bubbleId:<chat>:<bubble>
// B: composerConvHeaders:<chat>:<page> + bubbleId records
// C: composerData.conversationState (base64 protobuf ids) + agentKv:blob:<id> JSON messages (the CLI format)

const cursorDeskPrefix = "cursordb:"

func cursorDesktopDir() string {
	base := filepath.Join(homeDir(), "Library", "Application Support")
	primary := filepath.Join(base, "Cursor", "User")
	if _, err := os.Stat(filepath.Join(primary, "globalStorage", "state.vscdb")); err == nil {
		return primary
	}
	grokDir := filepath.Join(base, "Grok Build", "User")
	if _, err := os.Stat(filepath.Join(grokDir, "globalStorage", "state.vscdb")); err == nil {
		return grokDir
	}
	return primary
}

func cursorDesktopAppInstalled() bool {
	return len(cursorInstalledAppBundles()) > 0
}

func openCursorDesktop() (*sql.DB, error) {
	p := filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb")
	if _, err := os.Stat(p); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

var cursorWorkspaces = struct {
	mu sync.Mutex
	m  map[string]string
}{m: map[string]string{}}

func cursorFileURIPath(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	return u.Path
}

// stripJSONC strips // and /* */ comments and trailing commas outside string literals for .code-workspace files.
func stripJSONC(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	inStr, esc := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inStr {
			out = append(out, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i += 2; i < len(raw) && raw[i] != '\n'; i++ {
			}
			if i < len(raw) {
				out = append(out, '\n')
			}
			continue
		}
		if c == '/' && i+1 < len(raw) && raw[i+1] == '*' {
			for i += 2; i+1 < len(raw) && !(raw[i] == '*' && raw[i+1] == '/'); i++ {
			}
			i++
			continue
		}
		out = append(out, c)
	}
	clean := make([]byte, 0, len(out))
	inStr, esc = false, false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if inStr {
			clean = append(clean, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			clean = append(clean, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(out) && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
				j++
			}
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				continue
			}
		}
		clean = append(clean, c)
	}
	return clean
}

// cursorWorkspaceFolder reads workspaceStorage/<id>/workspace.json for folder or workspace path.
func cursorWorkspaceFolder(id string) string {
	if id == "" {
		return ""
	}
	key := cursorDesktopDir() + "\x00" + id
	cursorWorkspaces.mu.Lock()
	if f, ok := cursorWorkspaces.m[key]; ok {
		cursorWorkspaces.mu.Unlock()
		return f
	}
	cursorWorkspaces.mu.Unlock()

	var w struct {
		Folder    string `json:"folder"`
		Workspace string `json:"workspace"`
	}
	raw, _ := os.ReadFile(filepath.Join(cursorDesktopDir(), "workspaceStorage", id, "workspace.json"))
	_ = json.Unmarshal(raw, &w)
	f := cursorFileURIPath(w.Folder)
	if f == "" {
		if wsPath := cursorFileURIPath(w.Workspace); wsPath != "" {
			if wsRaw, err := os.ReadFile(wsPath); err == nil {
				var cw struct {
					Folders []struct {
						Path string `json:"path"`
						URI  string `json:"uri"`
					} `json:"folders"`
				}
				if json.Unmarshal(stripJSONC(wsRaw), &cw) == nil {
					for _, fld := range cw.Folders {
						if fld.Path != "" {
							if filepath.IsAbs(fld.Path) {
								f = filepath.Clean(fld.Path)
							} else {
								f = filepath.Clean(filepath.Join(filepath.Dir(wsPath), fld.Path))
							}
							break
						}
						if p := cursorFileURIPath(fld.URI); p != "" {
							f = p
							break
						}
					}
					if f == "" && len(cw.Folders) == 0 {
						f = filepath.Dir(wsPath)
					}
				}
			}
		}
	}
	cursorWorkspaces.mu.Lock()
	cursorWorkspaces.m[key] = f
	cursorWorkspaces.mu.Unlock()
	return f
}

func cursorDesktopFileStamp() string {
	dir := filepath.Join(cursorDesktopDir(), "globalStorage")
	st := ""
	for _, f := range []string{"state.vscdb", "state.vscdb-wal"} {
		if fi, err := os.Stat(filepath.Join(dir, f)); err == nil {
			st += fmt.Sprintf("%s=%d/%d;", f, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	if st == "" {
		return ""
	}
	return dir + ";" + st
}

func cursorDesktopHasChat(composerID string) bool {
	if composerID == "" {
		return false
	}
	db, err := openCursorDesktop()
	if err != nil {
		return false
	}
	defer db.Close()
	var one int
	return db.QueryRow(`SELECT 1 FROM cursorDiskKV WHERE key=? LIMIT 1`, "composerData:"+composerID).Scan(&one) == nil
}

func cursorDesktopHasHeader(composerID string) bool {
	if composerID == "" {
		return false
	}
	db, err := openCursorDesktop()
	if err != nil {
		return false
	}
	defer db.Close()
	var one int
	if db.QueryRow(`SELECT 1 FROM composerHeaders WHERE composerId=? LIMIT 1`, composerID).Scan(&one) == nil {
		return true
	}
	return db.QueryRow(`SELECT 1 FROM cursorDiskKV WHERE key=? LIMIT 1`, "composerData:"+composerID).Scan(&one) == nil
}

// isCursorDesktopSession is true for Cursor Desktop / Grok Build chats and subagents, which never live in a terminal pane.
func isCursorDesktopSession(s *Session) bool {
	if s == nil || s.Tool != ToolCursor {
		return false
	}
	if isCursorDesktopPath(s.TranscriptPath) {
		return true
	}
	if strings.Contains(s.TranscriptPath, "/agent-transcripts/") && strings.Contains(s.TranscriptPath, "/subagents/") {
		return true
	}
	if cursorRootParent(s.SessionID) != "" {
		return true
	}
	return cursorDesktopHasHeader(s.SessionID)
}

// startCursorDesktopWatcher checks the database every 2 s and tracks per-chat update timestamps.
func startCursorDesktopWatcher(s *Store) {
	startCursorWaitRefresher()
	go func() {
		var stamp string
		seen := map[string]int64{}
		for ; ; time.Sleep(2 * time.Second) {
			st := cursorDesktopFileStamp()
			if st == "" || st == stamp {
				continue
			}
			stamp = st
			_ = readCursorDesktopRules()
			if _, err := scanCursorDesktopSeen(s, 0, seen); err != nil {
				log.Printf("cursor desktop: %v", err)
			}
		}
	}()
}

// scanCursorDesktop upserts top-level chats updated after since; it returns the newest update time seen.
func scanCursorDesktop(s *Store, since int64) (int64, error) {
	return scanCursorDesktopSeen(s, since, nil)
}

func cursorDesktopHasData(db *sql.DB, composerID string) bool {
	if cursorDesktopHasBubbles(db, composerID) {
		return true
	}
	var state string
	if db.QueryRow(`SELECT COALESCE(json_extract(value,'$.conversationState'),'') FROM cursorDiskKV WHERE key=?`,
		"composerData:"+composerID).Scan(&state) == nil && len(cursorStateOrder(state)) > 0 {
		return true
	}
	return false
}

func cursorDesktopHasBubbles(db *sql.DB, composerID string) bool {
	var one int
	if db.QueryRow(`SELECT 1 FROM cursorDiskKV WHERE key >= ? AND key < ? LIMIT 1`,
		"bubbleId:"+composerID+":", "bubbleId:"+composerID+";").Scan(&one) == nil {
		return true
	}
	if db.QueryRow(`SELECT 1 FROM cursorDiskKV WHERE key >= ? AND key < ? LIMIT 1`,
		"composerConvHeaders:"+composerID+":", "composerConvHeaders:"+composerID+";").Scan(&one) == nil {
		return true
	}
	var hdrs string
	if db.QueryRow(`SELECT COALESCE(json_extract(value,'$.fullConversationHeadersOnly'),'') FROM cursorDiskKV WHERE key=?`,
		"composerData:"+composerID).Scan(&hdrs) == nil && len(strings.TrimSpace(hdrs)) > 2 {
		return true
	}
	return false
}

func cursorDesktopBubbleCount(db *sql.DB, composerID string) int {
	var n int
	if db.QueryRow(`SELECT COUNT(*) FROM cursorDiskKV WHERE key >= ? AND key < ?`,
		"bubbleId:"+composerID+":", "bubbleId:"+composerID+";").Scan(&n) == nil && n > 0 {
		return n
	}
	var hCount int
	if db.QueryRow(`SELECT COALESCE(json_extract(value,'$.headerLog.count'),0) FROM cursorDiskKV WHERE key=?`,
		"composerData:"+composerID).Scan(&hCount) == nil && hCount > 0 {
		return hCount
	}
	return 0
}

func recentlyStopped(prev *Session, now int64) bool {
	if prev == nil || (prev.State != StateIdle && prev.State != StateCompleted) {
		return false
	}
	for i := len(prev.RecentEvents) - 1; i >= 0; i-- {
		ev := prev.RecentEvents[i]
		if now-ev.Ts > 10_000 {
			break
		}
		switch ev.Kind {
		case "Stop", "SessionEnd", "state:idle", "state:completed":
			return true
		}
	}
	return false
}

func scanCursorDesktopSeen(s *Store, since int64, seen map[string]int64) (int64, error) {
	db, err := openCursorDesktop()
	if err != nil {
		return 0, nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT composerId, COALESCE(workspaceId,''), COALESCE(createdAt,0),
		MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0)),
		COALESCE(value,''), COALESCE(isSubagent,0), COALESCE(subagentTypeName,'')
		FROM composerHeaders
		WHERE COALESCE(isArchived,0)=0
		  AND (MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0)) > ?
		       OR (lastUpdatedAt IS NULL AND COALESCE(createdAt,0) > ?))`, since, since)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	waitingSet := map[string]bool{}
	for _, c := range cursorWaiting(false) {
		if !cursorIsDismissed(c.ID, cursorWaitFP(c)) {
			waitingSet[c.ID] = true
			if c.SubagentID != "" {
				waitingSet[c.SubagentID] = true
			}
		}
	}
	for id, n := range pendingApprovalsBySession() {
		if n > 0 {
			if raw, ok := strings.CutPrefix(id, string(ToolCursor)+":"); ok {
				waitingSet[raw] = true
			}
		}
	}
	type deskHdrRow struct {
		id, ws, val, subType string
		created, updated     int64
		isSub                int64
	}
	var hdrs []deskHdrRow
	for rows.Next() {
		var r deskHdrRow
		if rows.Scan(&r.id, &r.ws, &r.created, &r.updated, &r.val, &r.isSub, &r.subType) != nil {
			continue
		}
		hdrs = append(hdrs, r)
	}
	rowsErr := rows.Err()
	rows.Close() // Release the single pooled SQLite conn before per-row helper queries.

	newest := int64(0)
	now := time.Now().UnixMilli()
	wakelocks := cursorActiveWakelocks()
	wsByID := make(map[string]string, len(hdrs))
	for _, r := range hdrs {
		if r.ws != "" {
			wsByID[r.id] = r.ws
		}
	}
	for _, r := range hdrs {
		id, ws, val, subType := r.id, r.ws, r.val, r.subType
		created, updated, isSub := r.created, r.updated, r.isSub
		if updated == 0 {
			updated = created
		}
		wakeAt := wakelocks[id]
		if seen != nil {
			if prevUpd, ok := seen[id]; ok && updated <= prevUpd {
				prev := s.Get(sid(ToolCursor, id))
				if prev == nil || (prev.State != StateRunning && prev.State != StateAwaitingPermission) {
					if !waitingSet[id] && wakeAt == 0 {
						continue
					}
				}
			}
		}
		if id == "empty-state-draft" || (strings.HasPrefix(id, "draft-") && !cursorDesktopHasBubbles(db, id)) {
			if seen != nil {
				seen[id] = updated
			}
			continue
		}
		name, parent := cursorSubagentParent(val)
		if isSub != 0 && (parent == "" || now-updated > 3*24*3600_000) {
			if seen != nil {
				seen[id] = updated
			}
			continue // a subagent needs a parent; older ones stay out of the first scan
		}
		state := ClassifyAge(now - updated)
		hasState := true
		lastActivity := updated
		if wakeAt > 0 {
			state = StateRunning
			if wakeAt > lastActivity {
				lastActivity = wakeAt
			}
		}
		prev := s.Get(sid(ToolCursor, id))
		if prev != nil && strings.HasPrefix(prev.TranscriptPath, cursorHostPrefix) {
			if seen != nil {
				seen[id] = updated
			}
			continue
		}
		if waitingSet[id] && (state == StateIdle || state == StateCompleted) {
			if prev != nil && (prev.State == StateAwaitingPermission || prev.State == StateRunning) {
				hasState = false
			} else {
				state = StateAwaitingPermission
			}
		}
		if prev != nil {
			hookAuth := prev.State == StateRunning || prev.State == StateAwaitingPermission || prev.State == StateIdle || prev.State == StateCompleted
			if hookAuth && updated <= prev.LastActivityAt && wakeAt == 0 {
				hasState = false
				lastActivity = prev.LastActivityAt
			}
			if state == StateRunning && recentlyStopped(prev, now) && wakeAt == 0 {
				hasState = false
			}
			if waitingSet[id] && prev.State == StateAwaitingPermission && state != StateAwaitingPermission {
				hasState = false
			}
		}
		in := UpsertInput{
			Tool: ToolCursor, SessionID: id, State: state, HasState: hasState,
			EventKind: "cursor-desktop", TranscriptPath: cursorDeskPrefix + id, HasTranscript: true,
			StartedAtOverride: created, LastActivityAtOverride: lastActivity,
		}
		if cwd := cursorWorkspaceFolder(ws); cwd != "" {
			in.Cwd, in.HasCwd = cwd, true
		}
		if name != "" {
			in.Title, in.HasTitle = name, true
		}
		if cnt := cursorDesktopBubbleCount(db, id); cnt > 0 && (prev == nil || prev.MessageCount == 0) {
			in.MessageCountSet, in.HasMessageCount = cnt, true
		}
		if isSub != 0 {
			cursorRecordSub(cursorSub{ID: id, Parent: parent, Name: name, Type: subType, ToolCallID: cursorSubagentToolCallID(val), Started: created})
			if !in.HasCwd {
				parentCwd := ""
				if ps := s.Get(sid(ToolCursor, parent)); ps != nil && ps.Cwd != "" {
					parentCwd = ps.Cwd
				} else if pws := wsByID[parent]; pws != "" {
					parentCwd = cursorWorkspaceFolder(pws)
				} else if rootID, _, rootWs, ok := cursorResolveRootDB(db, id, parent, ""); ok {
					if ps := s.Get(sid(ToolCursor, rootID)); ps != nil && ps.Cwd != "" {
						parentCwd = ps.Cwd
					} else if rootWs != "" {
						parentCwd = cursorWorkspaceFolder(rootWs)
					}
				}
				if parentCwd != "" {
					in.Cwd, in.HasCwd = parentCwd, true
				}
			}
			if !cursorDesktopHasData(db, id) {
				if p := cursorSubTranscript(id); p != "" {
					in.TranscriptPath = p
				}
			}
		}
		s.Upsert(in)
		if cursorClearStoppedIfNewer(id, updated) {
			publishCursorChat(id)
			publishV3("needs-you", "", nil)
		}
		if seen != nil {
			seen[id] = updated
		}
		newest = max(newest, updated)
	}
	return newest, rowsErr
}

type cursorDeskCached struct {
	fileStamp string
	chatStamp string
	items     []*OItem
	runs      []*ORun
}

var cursorDeskCache = struct {
	mu sync.Mutex
	m  map[string]cursorDeskCached
}{m: map[string]cursorDeskCached{}}

type cursorDeskStampEntry struct {
	fileStamp string
	chatStamp string
}

var cursorDeskStampCache = struct {
	mu sync.Mutex
	m  map[string]cursorDeskStampEntry
}{m: map[string]cursorDeskStampEntry{}}

func cursorLatestBubblesHash(db *sql.DB, composerID string, rawMeta []byte) string {
	var heads []cursorBubbleHead
	if pages := cursorConvHeaderPages(db, composerID); len(pages) > 0 {
		heads = parseCursorHeaderPage(pages[len(pages)-1].val)
	}
	if len(heads) == 0 && len(rawMeta) > 0 {
		var cd struct {
			Headers []cursorBubbleHead `json:"fullConversationHeadersOnly"`
		}
		if json.Unmarshal(rawMeta, &cd) == nil {
			heads = cd.Headers
		}
	}
	h := sha256.New()
	if len(heads) > 0 {
		start := max(0, len(heads)-4)
		for i := start; i < len(heads); i++ {
			var v []byte
			if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "bubbleId:"+composerID+":"+heads[i].BubbleID).Scan(&v) == nil {
				h.Write([]byte(heads[i].BubbleID))
				h.Write(v)
			}
		}
	} else {
		bp := "bubbleId:" + composerID + ":"
		be := "bubbleId:" + composerID + ";"
		var v []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key DESC LIMIT 1`, bp, be).Scan(&v) == nil {
			h.Write(v)
		}
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:6])
}

func cursorDesktopChatMeta(db *sql.DB, composerID string) ([]byte, string, error) {
	var raw []byte
	err := db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "composerData:"+composerID).Scan(&raw)
	var meta struct {
		UpdatedAt    int64  `json:"lastUpdatedAt"`
		CheckpointAt int64  `json:"conversationCheckpointLastUpdatedAt"`
		Status       string `json:"status"`
		HeaderLog    struct {
			Count      int    `json:"count"`
			Generation string `json:"generation"`
		} `json:"headerLog"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &meta)
	}
	hp := "composerConvHeaders:" + composerID + ":"
	he := "composerConvHeaders:" + composerID + ";"
	var hCount, hBytes int64
	_ = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(length(value)), 0) FROM cursorDiskKV WHERE key >= ? AND key < ?`, hp, he).Scan(&hCount, &hBytes)

	bp := "bubbleId:" + composerID + ":"
	be := "bubbleId:" + composerID + ";"
	var bCount, bBytes int64
	_ = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(length(value)), 0) FROM cursorDiskKV WHERE key >= ? AND key < ?`, bp, be).Scan(&bCount, &bBytes)

	tailHash := cursorLatestBubblesHash(db, composerID, raw)
	stamp := fmt.Sprintf("%d/%d/%d/%s/%d/%s|%d/%d|%d/%d|%s",
		len(raw), meta.UpdatedAt, meta.CheckpointAt, meta.Status, meta.HeaderLog.Count, meta.HeaderLog.Generation,
		hCount, hBytes, bCount, bBytes, tailHash)
	return raw, stamp, err
}

func cursorDesktopChatStamp(db *sql.DB, composerID string) string {
	_, stamp, _ := cursorDesktopChatMeta(db, composerID)
	return stamp
}

func cursorSessionRunTag(composerID string) string {
	if s := sessionFor(sid(ToolCursor, composerID)); s != nil && s.State == StateRunning {
		return "|run=1"
	}
	return "|run=0"
}

// cursorDesktopItemsStamp returns a change stamp for one chat without opening SQLite while DB/WAL are unchanged.
func cursorDesktopItemsStamp(composerID string) string {
	fileStamp := cursorDesktopFileStamp()
	if fileStamp == "" {
		return ""
	}
	runTag := cursorSessionRunTag(composerID)
	liveTag := cursorLivePromptStamp(composerID)
	key := cursorDesktopDir() + "\x00" + composerID
	cursorDeskStampCache.mu.Lock()
	if e, ok := cursorDeskStampCache.m[key]; ok && e.fileStamp == fileStamp {
		cursorDeskStampCache.mu.Unlock()
		return e.chatStamp + runTag + liveTag
	}
	cursorDeskStampCache.mu.Unlock()

	db, err := openCursorDesktop()
	if err != nil {
		return ""
	}
	defer db.Close()
	chatStamp := cursorDesktopChatStamp(db, composerID)

	cursorDeskStampCache.mu.Lock()
	if len(cursorDeskStampCache.m) > 64 {
		for k := range cursorDeskStampCache.m {
			delete(cursorDeskStampCache.m, k)
			if len(cursorDeskStampCache.m) <= 32 {
				break
			}
		}
	}
	cursorDeskStampCache.m[key] = cursorDeskStampEntry{fileStamp: fileStamp, chatStamp: chatStamp}
	cursorDeskStampCache.mu.Unlock()
	return chatStamp + runTag + liveTag
}

// cursorDesktopItems reads one desktop chat; cached by DB/WAL fileStamp, per-chat chatStamp, and live running state.
func cursorDesktopItems(threadID, composerID string) ([]*OItem, []*ORun, error) {
	runTag := cursorSessionRunTag(composerID)
	fileStamp := cursorDesktopFileStamp()
	if fileStamp != "" {
		fileStamp += runTag
	}
	cacheKey := cursorDesktopDir() + "\x00" + threadID + "\x00" + composerID
	if fileStamp != "" {
		cursorDeskCache.mu.Lock()
		if c, ok := cursorDeskCache.m[cacheKey]; ok && c.fileStamp == fileStamp {
			items, runs := c.items, c.runs
			cursorDeskCache.mu.Unlock()
			return items, runs, nil
		}
		cursorDeskCache.mu.Unlock()
	}

	db, err := openCursorDesktop()
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	raw, chatStamp, err := cursorDesktopChatMeta(db, composerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("cursor chat %s: %w", composerID, os.ErrNotExist)
		}
		return nil, nil, fmt.Errorf("cursor chat %s: %w", composerID, err)
	}
	chatStamp += runTag
	cursorDeskCache.mu.Lock()
	if c, ok := cursorDeskCache.m[cacheKey]; ok && c.chatStamp == chatStamp {
		c.fileStamp = fileStamp
		cursorDeskCache.m[cacheKey] = c
		items, runs := c.items, c.runs
		cursorDeskCache.mu.Unlock()
		return items, runs, nil
	}
	cursorDeskCache.mu.Unlock()

	var cd struct {
		Headers         []cursorBubbleHead `json:"fullConversationHeadersOnly"`
		State           string             `json:"conversationState"`
		CreatedAt       int64              `json:"createdAt"`
		UpdatedAt       int64              `json:"lastUpdatedAt"`
		UnfinishedRunAt int64              `json:"unfinishedRunAt"`
		Status          string             `json:"status"`
	}
	if err := json.Unmarshal(raw, &cd); err != nil {
		return nil, nil, err
	}

	heads := cd.Headers
	if len(heads) == 0 {
		heads = cursorConvHeaders(db, composerID)
	}
	var items []*OItem
	var runs []*ORun
	if len(heads) > 0 {
		items, runs = cursorBubbleItems(db, threadID, composerID, heads, cd.CreatedAt)
	} else if order := cursorStateOrder(cd.State); len(order) > 0 {
		blobs := map[string][]byte{}
		for _, id := range order {
			var b []byte
			if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "agentKv:blob:"+id).Scan(&b) == nil {
				blobs[id] = b
			}
		}
		items, runs = cursorBuild(threadID, order, blobs, cd.CreatedAt)
	}
	if (cd.Status == "generating" || (cd.Status == "aborted" && cd.UnfinishedRunAt > 0 && !cursorSessionExplicitlyEnded(composerID))) && len(runs) > 0 {
		runs[len(runs)-1].Status, runs[len(runs)-1].EndedAt = "running", 0
	}
	if store != nil && len(items) > 0 {
		if sess := store.Get(sid(ToolCursor, composerID)); sess != nil && sess.MessageCount != len(items) {
			store.Upsert(UpsertInput{
				Tool: ToolCursor, SessionID: composerID,
				MessageCountSet: len(items), HasMessageCount: true,
				LastActivityAtOverride: sess.LastActivityAt,
			})
		}
	}
	cursorDeskCache.mu.Lock()
	if len(cursorDeskCache.m) > 16 {
		for k := range cursorDeskCache.m {
			delete(cursorDeskCache.m, k)
			if len(cursorDeskCache.m) <= 8 {
				break
			}
		}
	}
	cursorDeskCache.m[cacheKey] = cursorDeskCached{fileStamp: fileStamp, chatStamp: chatStamp, items: items, runs: runs}
	cursorDeskCache.mu.Unlock()
	return items, runs, nil
}

type cursorBubbleGrouping struct {
	ToolFormerStatus string `json:"toolFormerStatus"`
	ShellStatus      string `json:"shellStatus"`
}

type cursorBubbleHead struct {
	BubbleID  string                `json:"bubbleId"`
	Type      int                   `json:"type"`
	CreatedAt string                `json:"createdAt"`
	Grouping  *cursorBubbleGrouping `json:"grouping,omitempty"`
}

func (h cursorBubbleHead) groupingTerminal() bool {
	if h.Grouping == nil {
		return false
	}
	for _, raw := range []string{h.Grouping.ToolFormerStatus, h.Grouping.ShellStatus} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "completed", "error", "cancelled", "canceled":
			return true
		}
	}
	return false
}

func parseCursorHeaderPage(raw []byte) []cursorBubbleHead {
	var page []cursorBubbleHead
	if json.Unmarshal(raw, &page) == nil {
		return page
	}
	var wrap struct {
		Headers []cursorBubbleHead `json:"headers"`
	}
	if json.Unmarshal(raw, &wrap) == nil {
		return wrap.Headers
	}
	return nil
}

type cursorHeaderPage struct {
	key  string
	num  int
	hasN bool
	val  []byte
}

// cursorConvHeaderPages reads paged composerConvHeaders in numeric page order.
func cursorConvHeaderPages(db *sql.DB, composerID string) []cursorHeaderPage {
	p := "composerConvHeaders:" + composerID + ":"
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key >= ? AND key < ?`, p, "composerConvHeaders:"+composerID+";")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var pages []cursorHeaderPage
	for rows.Next() {
		var k string
		var v []byte
		if rows.Scan(&k, &v) != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(k, p))
		pages = append(pages, cursorHeaderPage{key: k, num: n, hasN: err == nil, val: append([]byte(nil), v...)})
	}
	sort.Slice(pages, func(i, j int) bool {
		if pages[i].hasN && pages[j].hasN && pages[i].num != pages[j].num {
			return pages[i].num < pages[j].num
		}
		return pages[i].key < pages[j].key
	})
	return pages
}

// cursorConvHeaders reads the paged composerConvHeaders:<chat>:<page> records in numeric order.
func cursorConvHeaders(db *sql.DB, composerID string) []cursorBubbleHead {
	var out []cursorBubbleHead
	for _, pg := range cursorConvHeaderPages(db, composerID) {
		out = append(out, parseCursorHeaderPage(pg.val)...)
	}
	return out
}

// cursorStateOrder decodes conversationState ("~" + base64 protobuf) to the message blob ids.
func cursorStateOrder(state string) []string {
	s := strings.TrimPrefix(strings.TrimSpace(state), "~")
	if s == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		if b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err != nil {
			return nil
		}
	}
	return cursorOrder(b)
}

type cursorBubbleTool struct {
	Name            string          `json:"name"`
	RawArgs         string          `json:"rawArgs"`
	Params          json.RawMessage `json:"params"`
	Status          string          `json:"status"`
	Result          json.RawMessage `json:"result"`
	PrecomputedDiff json.RawMessage `json:"precomputedDiff"`
	DiffString      string          `json:"diffString"`
	AdditionalData  *struct {
		Status      string `json:"status"`
		StartedAtMs int64  `json:"startedAtMs"`
		PlanURI     string `json:"planUri"`
		ReviewData  *struct {
			Status string `json:"status"`
		} `json:"reviewData"`
	} `json:"additionalData"`
}

type cursorBubble struct {
	Type            int               `json:"type"`
	RequestID       string            `json:"requestId"`
	Text            string            `json:"text"`
	Thinking        json.RawMessage   `json:"thinking"`
	IsError         bool              `json:"isError"`
	ErrorDetails    json.RawMessage   `json:"errorDetails"`
	PrecomputedDiff json.RawMessage   `json:"precomputedDiff"`
	DiffString      string            `json:"diffString"`
	Tool            *cursorBubbleTool `json:"toolFormerData"`
}

func cursorToolFailedStatus(st string) bool {
	switch st {
	case "error", "failed", "cancelled", "canceled", "rejected", "aborted":
		return true
	}
	return false
}

func cursorToolIsPendingApproval(t *cursorBubbleTool) bool {
	if t == nil {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(t.Name))
	st := strings.ToLower(strings.TrimSpace(t.Status))
	adSt := ""
	rdSt := ""
	if t.AdditionalData != nil {
		adSt = strings.ToLower(strings.TrimSpace(t.AdditionalData.Status))
		if t.AdditionalData.ReviewData != nil {
			rdSt = strings.ToLower(strings.TrimSpace(t.AdditionalData.ReviewData.Status))
		}
	}
	reviewPending := rdSt == "requested" || rdSt == "pending" || rdSt == "waiting"
	if low == "create_plan" || low == "createplan" {
		if cursorToolFailedStatus(adSt) {
			return false
		}
		if reviewPending {
			return true
		}
		return (st == "loading" || st == "pending" || st == "waiting") && adSt == "pending"
	}
	if low == "ask_question" || low == "askquestion" {
		if cursorToolFailedStatus(st) || st == "completed" {
			return reviewPending && !cursorToolFailedStatus(adSt)
		}
		if cursorToolFailedStatus(adSt) || adSt == "submitted" || adSt == "answered" || adSt == "completed" || adSt == "done" || adSt == "success" {
			return false
		}
		return cursorResultIsWaiting(t.Result)
	}
	if t.AdditionalData == nil {
		return false
	}
	switch st {
	case "loading", "pending", "waiting":
	default:
		return false
	}
	if cursorToolFailedStatus(adSt) || adSt == "running" || adSt == "success" || adSt == "done" || adSt == "completed" || t.AdditionalData.StartedAtMs > 0 {
		return false
	}
	return adSt == "pending" || reviewPending
}

func cursorBubbleErrorText(isErr bool, raw json.RawMessage) string {
	unwrapped := cursorUnwrapJSON(raw)
	if len(unwrapped) > 0 && string(unwrapped) != "null" {
		var s string
		if json.Unmarshal(unwrapped, &s) == nil && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		var ed struct {
			Title   string `json:"title"`
			Message string `json:"message"`
			Detail  string `json:"detail"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(unwrapped, &ed) == nil {
			msg := firstOf(strings.TrimSpace(ed.Message), strings.TrimSpace(ed.Detail))
			if msg == "" && ed.Error != nil {
				msg = strings.TrimSpace(ed.Error.Message)
			}
			title := strings.TrimSpace(ed.Title)
			if title != "" && msg != "" && !strings.Contains(msg, title) {
				return title + ": " + msg
			}
			if out := firstOf(msg, title); out != "" {
				return out
			}
		}
	}
	if isErr {
		return "The step failed"
	}
	return ""
}

type cursorParsedBubbleEntry struct {
	size   int
	hash   uint64
	bubble cursorBubble
}

var cursorBubbleParseCache = struct {
	sync.Mutex
	m map[string]cursorParsedBubbleEntry
}{m: map[string]cursorParsedBubbleEntry{}}

func fetchCursorBubblesBatch(db *sql.DB, composerID string, heads []cursorBubbleHead) map[string][]byte {
	prefix := "bubbleId:" + composerID + ":"
	seen := make(map[string]bool, len(heads))
	keys := make([]string, 0, len(heads))
	for _, h := range heads {
		if h.BubbleID == "" || seen[h.BubbleID] {
			continue
		}
		seen[h.BubbleID] = true
		keys = append(keys, prefix+h.BubbleID)
	}
	out := make(map[string][]byte, len(keys))
	const chunk = 200
	for start := 0; start < len(keys); start += chunk {
		end := min(start+chunk, len(keys))
		part := keys[start:end]
		args := make([]any, len(part))
		for i, k := range part {
			args[i] = k
		}
		ph := strings.Repeat("?,", len(part))
		ph = ph[:len(ph)-1]
		rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key IN (`+ph+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var k string
			var v []byte
			if rows.Scan(&k, &v) == nil {
				out[strings.TrimPrefix(k, prefix)] = append([]byte(nil), v...)
			}
		}
		rows.Close()
	}
	return out
}

func parseCursorBubbleCached(composerID, bubbleID string, raw []byte) (cursorBubble, bool) {
	h := fnv.New64a()
	_, _ = h.Write(raw)
	sum := h.Sum64()
	key := composerID + "\x00" + bubbleID
	cursorBubbleParseCache.Lock()
	if e, ok := cursorBubbleParseCache.m[key]; ok && e.size == len(raw) && e.hash == sum {
		cursorBubbleParseCache.Unlock()
		return e.bubble, true
	}
	cursorBubbleParseCache.Unlock()

	var b cursorBubble
	if json.Unmarshal(raw, &b) != nil {
		return cursorBubble{}, false
	}
	cursorBubbleParseCache.Lock()
	if len(cursorBubbleParseCache.m) > 8192 {
		clear(cursorBubbleParseCache.m)
	}
	cursorBubbleParseCache.m[key] = cursorParsedBubbleEntry{size: len(raw), hash: sum, bubble: b}
	cursorBubbleParseCache.Unlock()
	return b, true
}

// cursorBubbleItems turns layout A and B bubbles into items, in header order.
func cursorBubbleItems(db *sql.DB, threadID, composerID string, heads []cursorBubbleHead, createdAt int64) ([]*OItem, []*ORun) {
	rawByID := fetchCursorBubblesBatch(db, composerID, heads)
	var items []*OItem
	var runs []*ORun
	var run *ORun
	hasPendingBubble := false
	ts := createdAt
	closeStarted := func(endTs int64) {
		if run == nil {
			return
		}
		for k := len(items) - 1; k >= 0 && items[k].RunID == run.ID; k-- {
			if items[k].Status == "started" {
				items[k].Status, items[k].EndedAt = "completed", endTs
			}
		}
	}
	for i, h := range heads {
		if t, err := time.Parse(time.RFC3339Nano, h.CreatedAt); err == nil {
			ts = t.UnixMilli()
		} else if i > 0 {
			ts++ // no time recorded: keep the header order
		}
		raw := rawByID[h.BubbleID]
		if len(raw) == 0 {
			continue
		}
		b, ok := parseCursorBubbleCached(composerID, h.BubbleID, raw)
		if !ok {
			continue
		}
		// Keep full bubbleId with newlines sanitized; Glass Layout B shares one turn UUID prefix.
		bid := sanitizeCursorID(h.BubbleID)
		if bid == "" {
			bid = fmt.Sprintf("b%d", i)
		}
		add := func(n string, it *OItem) {
			it.ID, it.ThreadID, it.StartedAt = sanitizeCursorID(threadID+"@"+bid+n), threadID, ts
			if run != nil {
				it.RunID = run.ID
			}
			items = append(items, it)
		}
		if b.Type == 1 {
			if m := reCursorTime.FindStringSubmatch(b.Text); m != nil {
				if at := parseCursorTime(m[1]); at > 0 {
					ts = at
				}
			}
			text, isSystemNotice := cleanCursorUserText(b.Text)
			if text == "" {
				continue
			}
			if isSystemNotice {
				add(".n", &OItem{Kind: "other", Command: "notice", Status: "completed", Text: text, EndedAt: ts})
				continue
			}
			closeStarted(ts)
			hasPendingBubble = false
			if run != nil && run.Status == "running" {
				run.Status, run.EndedAt = "completed", ts
			}
			run = &ORun{ID: sanitizeCursorID(threadID + "@" + bid), ThreadID: threadID, Index: len(runs), TurnID: strings.TrimSpace(b.RequestID), Prompt: text, Status: "running", StartedAt: ts}
			runs = append(runs, run)
			add(".0", &OItem{Kind: "user", Status: "completed", Text: text, EndedAt: ts})
			continue
		}
		if t := cursorThinking(b.Thinking); t != "" {
			add(".r", &OItem{Kind: "reasoning", Status: "completed", Text: t})
		}
		if b.Tool != nil && b.Tool.Name != "" {
			args := cursorMergeToolArgs(b.Tool.RawArgs, b.Tool.Params)
			it := cursorToolItem(cursorPart{ToolName: b.Tool.Name, Args: args})
			lowName := strings.ToLower(strings.TrimSpace(b.Tool.Name))
			if (lowName == "create_plan" || lowName == "createplan") && b.Tool.AdditionalData != nil && b.Tool.AdditionalData.PlanURI != "" {
				var am map[string]any
				_ = json.Unmarshal(args, &am)
				it.Text, _ = cursorFormatCreatePlan(am, b.Tool.AdditionalData.PlanURI)
			}
			if it.Kind == "fileChange" && len(it.Files) > 0 {
				var dsSources []json.RawMessage
				dsSources = append(dsSources, b.Tool.Result, b.Tool.PrecomputedDiff, b.PrecomputedDiff)
				if b.Tool.DiffString != "" {
					if jb, err := json.Marshal(b.Tool.DiffString); err == nil {
						dsSources = append(dsSources, jb)
					}
				}
				if b.DiffString != "" {
					if jb, err := json.Marshal(b.DiffString); err == nil {
						dsSources = append(dsSources, jb)
					}
				}
				dsSources = append(dsSources, args)
				if add, del := cursorDiffCounts(dsSources...); add > 0 || del > 0 {
					it.Files[0].Add, it.Files[0].Del = add, del
				}
			}
			st := strings.ToLower(b.Tool.Status)
			adSt := ""
			if b.Tool.AdditionalData != nil {
				adSt = strings.ToLower(b.Tool.AdditionalData.Status)
			}
			if cursorToolFailedStatus(st) || cursorToolFailedStatus(adSt) {
				it.Status, it.EndedAt = "failed", ts
			} else if st == "completed" || adSt == "success" || adSt == "completed" || adSt == "done" {
				it.Status, it.EndedAt = "completed", ts
			}
			if cursorToolIsPendingApproval(b.Tool) {
				hasPendingBubble = true
			}
			if len(b.Tool.Result) > 0 {
				it.Output = clipString(cursorResultText(b.Tool.Result), 8192)
			}
			add(".t", it)
		}
		thinks, bodyText := splitCursorThinking(b.Text)
		for ti, t := range thinks {
			add(fmt.Sprintf(".r%d", ti), &OItem{Kind: "reasoning", Status: "completed", Text: t})
		}
		if errText := cursorBubbleErrorText(b.IsError, b.ErrorDetails); errText != "" {
			if b.IsError && bodyText != "" && errText == "The step failed" {
				errText, bodyText = bodyText, ""
			}
			add(".e", &OItem{Kind: "error", Status: "failed", Text: clipString(errText, 2000), EndedAt: ts})
		}
		if bodyText != "" {
			if b.Tool == nil {
				hasPendingBubble = false
			}
			add(".a", &OItem{Kind: "agent", Status: "completed", Text: bodyText})
		}
	}
	active := hasPendingBubble
	if !active {
		if s := sessionFor(sid(ToolCursor, composerID)); s != nil && s.State == StateRunning {
			active = true
		}
	}
	if run != nil && run.Status == "running" && !active {
		closeStarted(ts)
		run.Status, run.EndedAt = "completed", ts
	}
	return items, runs
}

func cursorThinking(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") {
			return cursorThinking(json.RawMessage(t)) // a string that holds the object
		}
		return strings.TrimSpace(s)
	}
	var o struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &o)
	return strings.TrimSpace(o.Text)
}

type cursorComposerMeta struct {
	Model         string
	Mode          string
	ContextUsed   int
	ContextWindow int
	ContextPct    float64
	HasContext    bool
}

// parseCursorComposerMeta extracts model, mode, and context usage from composerData JSON.
func parseCursorComposerMeta(data []byte) cursorComposerMeta {
	var m cursorComposerMeta
	if len(data) == 0 {
		return m
	}
	var raw struct {
		ContextUsagePercent *float64 `json:"contextUsagePercent"`
		ContextTokensUsed   int      `json:"contextTokensUsed"`
		ContextTokenLimit   int      `json:"contextTokenLimit"`
		UnifiedMode         string   `json:"unifiedMode"`
		ForceMode           string   `json:"forceMode"`
		ModelConfig         *struct {
			ModelName string `json:"modelName"`
		} `json:"modelConfig"`
	}
	if json.Unmarshal(data, &raw) != nil {
		return m
	}
	if raw.ModelConfig != nil {
		m.Model = strings.TrimSpace(raw.ModelConfig.ModelName)
	}
	m.Mode = strings.TrimSpace(firstOf(raw.UnifiedMode, raw.ForceMode))
	m.ContextUsed = max(0, raw.ContextTokensUsed)
	m.ContextWindow = max(0, raw.ContextTokenLimit)
	if raw.ContextUsagePercent != nil {
		m.ContextPct = *raw.ContextUsagePercent
		m.HasContext = true
	} else if m.ContextUsed > 0 && m.ContextWindow > 0 {
		m.ContextPct = float64(m.ContextUsed) * 100 / float64(m.ContextWindow)
		m.HasContext = true
	}
	return m
}

// cursorDesktopComposerMeta reads composerData:<raw> from state.vscdb and merges cached preCompact stats.
func cursorDesktopComposerMeta(raw string) cursorComposerMeta {
	if strings.TrimSpace(raw) == "" {
		return cursorComposerMeta{}
	}
	var m cursorComposerMeta
	if db, err := openCursorDesktop(); err == nil {
		defer db.Close()
		var val []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=? LIMIT 1`, "composerData:"+raw).Scan(&val) == nil {
			m = parseCursorComposerMeta(val)
		}
	}
	if cached, ok := lookupCursorContextStats(raw); ok {
		if m.Model == "" && cached.Model != "" {
			m.Model = cached.Model
		}
		if cached.ContextTokens > 0 {
			m.ContextUsed = cached.ContextTokens
		}
		if cached.ContextWindow > 0 {
			m.ContextWindow = cached.ContextWindow
		}
		if cached.ContextPct > 0 || cached.ContextTokens > 0 || cached.ContextWindow > 0 {
			m.ContextPct = cached.ContextPct
			m.HasContext = true
		}
	}
	return m
}
