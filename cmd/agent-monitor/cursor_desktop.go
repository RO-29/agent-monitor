package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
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
	return filepath.Join(homeDir(), "Library", "Application Support", "Cursor", "User")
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

// cursorWorkspaceFolder reads workspaceStorage/<id>/workspace.json for the folder path.
func cursorWorkspaceFolder(id string) string {
	if id == "" {
		return ""
	}
	cursorWorkspaces.mu.Lock()
	defer cursorWorkspaces.mu.Unlock()
	if f, ok := cursorWorkspaces.m[id]; ok {
		return f
	}
	var w struct {
		Folder string `json:"folder"`
	}
	raw, _ := os.ReadFile(filepath.Join(cursorDesktopDir(), "workspaceStorage", id, "workspace.json"))
	_ = json.Unmarshal(raw, &w)
	f := ""
	if u, err := url.Parse(w.Folder); err == nil && u.Scheme == "file" {
		f = u.Path
	}
	cursorWorkspaces.m[id] = f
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

// startCursorDesktopWatcher checks the database every 2 s and files changed chats as cursor sessions.
func startCursorDesktopWatcher(s *Store) {
	go func() {
		var stamp string
		since := int64(0)
		for ; ; time.Sleep(2 * time.Second) {
			st := cursorDesktopFileStamp()
			if st == "" || st == stamp {
				continue
			}
			stamp = st
			_ = readCursorDesktopRules()
			if n, err := scanCursorDesktop(s, since); err != nil {
				log.Printf("cursor desktop: %v", err)
			} else if n > 0 {
				since = max(since, n)
			}
		}
	}()
}

// scanCursorDesktop upserts top-level chats updated after since; it returns the newest update time seen.
func scanCursorDesktop(s *Store, since int64) (int64, error) {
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
	newest := int64(0)
	now := time.Now().UnixMilli()
	for rows.Next() {
		var id, ws, val, subType string
		var created, updated, isSub int64
		if rows.Scan(&id, &ws, &created, &updated, &val, &isSub, &subType) != nil {
			continue
		}
		if updated == 0 {
			updated = created
		}
		name, parent := cursorSubagentParent(val)
		if isSub != 0 && (parent == "" || now-updated > 3*24*3600_000) {
			continue // a subagent needs a parent; older ones stay out of the first scan
		}
		state := ClassifyAge(now - updated)
		if state == StateRunning && now-updated > 60_000 {
			state = StateIdle
		}
		hasState := true
		// Keep a hook-reported idle or completed state until the DB timestamp advances past it.
		if prev := s.Get(sid(ToolCursor, id)); prev != nil && state == StateRunning &&
			(prev.State == StateIdle || prev.State == StateCompleted || prev.State == StateAwaitingPermission) &&
			updated <= prev.LastActivityAt {
			hasState = false
		}
		in := UpsertInput{
			Tool: ToolCursor, SessionID: id, State: state, HasState: hasState,
			EventKind: "cursor-desktop", TranscriptPath: cursorDeskPrefix + id, HasTranscript: true,
			StartedAtOverride: created, LastActivityAtOverride: updated,
		}
		if cwd := cursorWorkspaceFolder(ws); cwd != "" {
			in.Cwd, in.HasCwd = cwd, true
		}
		if name != "" {
			in.Title, in.HasTitle = name, true
		}
		if isSub != 0 {
			cursorRecordSub(cursorSub{ID: id, Parent: parent, Name: name, Type: subType, Started: created})
			if p := cursorSubTranscript(id); p != "" {
				in.TranscriptPath = p
			}
		}
		s.Upsert(in)
		newest = max(newest, updated)
	}
	return newest, rows.Err()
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

	stamp := fmt.Sprintf("%d/%d/%d/%s/%d/%s|%d/%d|%d/%d",
		len(raw), meta.UpdatedAt, meta.CheckpointAt, meta.Status, meta.HeaderLog.Count, meta.HeaderLog.Generation,
		hCount, hBytes, bCount, bBytes)
	return raw, stamp, err
}

func cursorDesktopChatStamp(db *sql.DB, composerID string) string {
	_, stamp, _ := cursorDesktopChatMeta(db, composerID)
	return stamp
}

// cursorDesktopItemsStamp returns a change stamp for one chat without opening SQLite while DB/WAL are unchanged.
func cursorDesktopItemsStamp(composerID string) string {
	fileStamp := cursorDesktopFileStamp()
	if fileStamp == "" {
		return ""
	}
	key := cursorDesktopDir() + "\x00" + composerID
	cursorDeskStampCache.mu.Lock()
	if e, ok := cursorDeskStampCache.m[key]; ok && e.fileStamp == fileStamp {
		cursorDeskStampCache.mu.Unlock()
		return e.chatStamp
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
	return chatStamp
}

// cursorDesktopItems reads one desktop chat; cached by DB/WAL fileStamp and per-chat chatStamp.
func cursorDesktopItems(threadID, composerID string) ([]*OItem, []*ORun, error) {
	fileStamp := cursorDesktopFileStamp()
	cacheKey := cursorDesktopDir() + "\x00" + threadID + "\x00" + composerID
	if fileStamp != "" {
		cursorDeskCache.mu.Lock()
		if c, ok := cursorDeskCache.m[cacheKey]; ok && c.fileStamp == fileStamp {
			cursorDeskCache.mu.Unlock()
			return c.items, c.runs, nil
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
		return nil, nil, fmt.Errorf("cursor chat %s: %w", composerID, err)
	}
	cursorDeskCache.mu.Lock()
	if c, ok := cursorDeskCache.m[cacheKey]; ok && c.chatStamp == chatStamp {
		c.fileStamp = fileStamp
		cursorDeskCache.m[cacheKey] = c
		cursorDeskCache.mu.Unlock()
		return c.items, c.runs, nil
	}
	cursorDeskCache.mu.Unlock()

	var cd struct {
		Headers   []cursorBubbleHead `json:"fullConversationHeadersOnly"`
		State     string             `json:"conversationState"`
		CreatedAt int64              `json:"createdAt"`
		UpdatedAt int64              `json:"lastUpdatedAt"`
		Status    string             `json:"status"`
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
	if cd.Status == "generating" && len(runs) > 0 {
		runs[len(runs)-1].Status, runs[len(runs)-1].EndedAt = "running", 0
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

type cursorBubbleHead struct {
	BubbleID  string `json:"bubbleId"`
	Type      int    `json:"type"`
	CreatedAt string `json:"createdAt"`
}

// cursorConvHeaders reads the paged composerConvHeaders:<chat>:<page> records of the newest layout.
func cursorConvHeaders(db *sql.DB, composerID string) []cursorBubbleHead {
	p := "composerConvHeaders:" + composerID + ":"
	rows, err := db.Query(`SELECT value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key`, p, "composerConvHeaders:"+composerID+";")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []cursorBubbleHead
	for rows.Next() {
		var v []byte
		var page []cursorBubbleHead
		if rows.Scan(&v) == nil && json.Unmarshal(v, &page) == nil {
			out = append(out, page...)
		}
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

type cursorBubble struct {
	Type     int             `json:"type"`
	Text     string          `json:"text"`
	Thinking json.RawMessage `json:"thinking"`
	Tool     *struct {
		Name    string          `json:"name"`
		RawArgs string          `json:"rawArgs"`
		Params  json.RawMessage `json:"params"`
		Status  string          `json:"status"`
		Result  json.RawMessage `json:"result"`
	} `json:"toolFormerData"`
}

// cursorBubbleItems turns layout A and B bubbles into items, in header order.
func cursorBubbleItems(db *sql.DB, threadID, composerID string, heads []cursorBubbleHead, createdAt int64) ([]*OItem, []*ORun) {
	var items []*OItem
	var runs []*ORun
	var run *ORun
	ts := createdAt
	for i, h := range heads {
		if t, err := time.Parse(time.RFC3339Nano, h.CreatedAt); err == nil {
			ts = t.UnixMilli()
		} else if i > 0 {
			ts++ // no time recorded: keep the header order
		}
		var raw []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "bubbleId:"+composerID+":"+h.BubbleID).Scan(&raw) != nil {
			continue
		}
		var b cursorBubble
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		// Keep full bubbleId: Glass Layout B prefixes every step in a turn with the same 36-char turn UUID.
		bid := h.BubbleID
		if bid == "" {
			bid = fmt.Sprintf("b%d", i)
		}
		add := func(n string, it *OItem) {
			it.ID, it.ThreadID, it.StartedAt = threadID+"@"+bid+n, threadID, ts
			if run != nil {
				it.RunID = run.ID
			}
			items = append(items, it)
		}
		if b.Type == 1 {
			text := strings.TrimSpace(b.Text)
			if text == "" {
				continue
			}
			if run != nil && run.Status == "running" {
				run.Status, run.EndedAt = "completed", ts
			}
			run = &ORun{ID: threadID + "@" + bid, ThreadID: threadID, Index: len(runs), Prompt: text, Status: "running", StartedAt: ts}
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
			if b.Tool.Status == "completed" || b.Tool.Status == "error" || b.Tool.Status == "cancelled" {
				it.Status, it.EndedAt = "completed", ts
				if b.Tool.Status != "completed" {
					it.Status = "failed"
				}
			}
			if len(b.Tool.Result) > 0 {
				it.Output = clipString(cursorResultText(b.Tool.Result), 8192)
			}
			add(".t", it)
		}
		if t := strings.TrimSpace(b.Text); t != "" {
			add(".a", &OItem{Kind: "agent", Status: "completed", Text: t})
		}
	}
	if run != nil && run.Status == "running" && len(items) > 0 && items[len(items)-1].Kind == "agent" {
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
