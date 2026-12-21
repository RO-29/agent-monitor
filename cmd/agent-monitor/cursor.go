package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

const cursorScanAge = 365 * 24 * time.Hour

type cursorChatMeta struct {
	AgentID   string `json:"agentId"`
	Name      string `json:"name"`
	Mode      string `json:"mode"`
	CreatedAt int64  `json:"createdAt"`

	LastUsedModel string `json:"lastUsedModel"`

	IsSubagent   bool `json:"isSubagent"`
	SubagentInfo *struct {
		ParentAgentID string `json:"parentAgentId"`
	} `json:"subagentInfo"`
}

// cursorIsSubagentChat reads named fields only; the store meta row also holds a key that must not leave this function.
func cursorIsSubagentChat(chatDir, storeDB string) bool {
	if raw, err := os.ReadFile(filepath.Join(chatDir, "meta.json")); err == nil {
		var m cursorChatMeta
		if json.Unmarshal(raw, &m) == nil {
			return m.IsSubagent || m.SubagentInfo != nil
		}
	}
	m := cursorReadMeta(chatDir, storeDB)
	return m != nil && (m.IsSubagent || m.SubagentInfo != nil)
}

var (
	cursorWorkspaceMu sync.RWMutex
	// MD5(absPath) -> absPath. Cursor stores chats in
	// ~/.cursor/chats/<md5(cwd)>/<chat-uuid>/store.db
	cursorWorkspaceMap = map[string]string{}
	cursorMetaCache    sync.Map // chat dir path -> *cursorChatMeta
	cursorLastMtime    sync.Map // chatID -> last seen mtime; skip re-upsert if unchanged
)

func startCursorAdapter(s *Store) {
	root := filepath.Join(homeDir(), ".cursor", "chats")
	if !pathExists(root) {
		return
	}
	rebuildCursorWorkspaceMap()
	tick := func() { cursorScan(s, root) }
	tick()
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for range t.C {
			rebuildCursorWorkspaceMap()
			tick()
		}
	}()
}

// rebuildCursorWorkspaceMap walks ~/.cursor/projects/ and builds an MD5 →
// path map. Cursor encodes paths as dirnames like "Users-me-web-app"
// (i.e. "/Users/me/web-app" with "/" replaced by "-"); MD5 of the
// decoded path matches the workspace hash used as the chats subdirectory.
func rebuildCursorWorkspaceMap() {
	projectsDir := filepath.Join(homeDir(), ".cursor", "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return
	}
	next := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Cursor doesn't prefix the dir name with "-"; e.g. "Users-me-web-
		// app-api-core" decodes to "/Users/me/web-app/api-core". The encoding
		// is lossy on hyphens-in-names so we use the shared disk-walking
		// decoder.
		decoded := decodePathFromDashEncoded(e.Name(), false)
		sum := md5.Sum([]byte(decoded))
		next[hex.EncodeToString(sum[:])] = decoded
	}
	cursorWorkspaceMu.Lock()
	cursorWorkspaceMap = next
	cursorWorkspaceMu.Unlock()
}

func cursorLookupWorkspace(hash string) string {
	cursorWorkspaceMu.RLock()
	defer cursorWorkspaceMu.RUnlock()
	return cursorWorkspaceMap[hash]
}

func cursorScan(s *Store, root string) {
	cutoff := time.Now().Add(-cursorScanAge).UnixMilli()
	workspaces, err := os.ReadDir(root)
	if err != nil {
		return
	}
	// The first scan parses every chat; four at a time keeps start-up short.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	defer wg.Wait()
	for _, ws := range workspaces {
		if !ws.IsDir() {
			continue
		}
		hash := ws.Name()
		cwd := cursorLookupWorkspace(hash)
		if cwd == "" {
			cwd = "cursor:" + hash[:8]
		}
		wsDir := filepath.Join(root, hash)
		chats, err := os.ReadDir(wsDir)
		if err != nil {
			continue
		}
		for _, chat := range chats {
			if !chat.IsDir() {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(id, cwd string) {
				defer func() { <-sem; wg.Done() }()
				cursorRecordChat(s, wsDir, id, cwd, cutoff)
			}(chat.Name(), cwd)
		}
	}
}

func cursorRecordChat(s *Store, wsDir, chatID, cwd string, cutoff int64) {
	chatDir := filepath.Join(wsDir, chatID)
	storeDB := filepath.Join(chatDir, "store.db")
	wal := filepath.Join(chatDir, "store.db-wal")

	st, err := os.Stat(chatDir)
	if err != nil {
		return
	}
	mtime := st.ModTime().UnixMilli()
	if ws, err := os.Stat(wal); err == nil {
		if w := ws.ModTime().UnixMilli(); w > mtime {
			mtime = w
		}
	}
	if mtime < cutoff {
		return
	}
	// Skip upserts when nothing changed since the last scan — otherwise the
	// 10s tick floods the timeline with "wal-tick" events.
	if prev, ok := cursorLastMtime.Load(chatID); ok {
		if pm, _ := prev.(int64); pm == mtime {
			return
		}
	}
	cursorLastMtime.Store(chatID, mtime)
	if cursorIsSubagentChat(chatDir, storeDB) {
		s.Remove(ToolCursor, chatID) // a subagent chat is not a thread; an earlier run may have listed it
		return
	}

	meta := cursorReadMeta(chatDir, storeDB)
	title := ""
	createdAt := int64(0)
	mode, model := "", ""
	if meta != nil {
		title = meta.Name
		mode = meta.Mode
		model = meta.LastUsedModel
		createdAt = meta.CreatedAt
	}
	if title == "" || title == "New Agent" {
		if p := cursorChatFirstPrompt(chatID, chatDir); p != "" {
			title = p
		}
	}

	if strings.HasPrefix(cwd, "cursor:") {
		if c := cursorChatCwd(chatDir); c != "" {
			cwd = c
		}
	}
	prevSess := s.Get(sid(ToolCursor, chatID))
	if prevSess != nil && strings.HasPrefix(prevSess.TranscriptPath, cursorHostPrefix) {
		return
	}
	ageMs := time.Now().UnixMilli() - mtime
	state := ClassifyAge(ageMs)
	printRunning := prevSess != nil && prevSess.Pid > 0 && cursorAgentIsRunningPrintPid(prevSess.Pid)

	in := UpsertInput{
		Tool: ToolCursor, SessionID: chatID,
		Cwd: cwd, HasCwd: true,
		State: state, HasState: true,
		EventKind: "wal-tick", EventText: "",
		LastActivityAtOverride: mtime,
		TranscriptPath:         chatDir, HasTranscript: true,
	}
	if title != "" {
		in.Title, in.HasTitle = title, true
	}
	if mode != "" {
		in.Mode, in.HasMode = mode, true
	}
	if model != "" {
		in.Model, in.HasModel = model, true
	}
	if createdAt > 0 {
		in.StartedAtOverride = createdAt
	}
	// The parsed chat gives the message count, and an ended turn (its last item an answer) reads as idle.
	if items, _, err := cursorItemsFor(sid(ToolCursor, chatID), chatDir); err == nil {
		in.MessageCountSet, in.HasMessageCount = len(items), true
		if state == StateRunning && len(items) > 0 && items[len(items)-1].Kind == "agent" {
			in.State = StateIdle
		}
	}
	if printRunning {
		if prevSess.State == StateAwaitingPermission {
			in.State = StateAwaitingPermission
		} else {
			in.State = StateRunning
		}
	} else if prevSess != nil && prevSess.State == StateRunning && cursorLivePromptStamp(chatID) != "" {
		in.State = StateRunning
	}
	s.Upsert(in)
}

// cursorReadMeta caches per-chat metadata. The store.db file is small but it's
// a SQLite DB — reading it on every poll across all chats would be wasteful.
// Cache by chatDir; metadata is essentially immutable (name only changes when
// the user renames, which is rare enough that cache invalidation can wait).
func cursorReadMeta(chatDir, storeDB string) *cursorChatMeta {
	if v, ok := cursorMetaCache.Load(chatDir); ok {
		return v.(*cursorChatMeta)
	}
	if !pathExists(storeDB) {
		return nil
	}
	raw := cursorMetaJSON(storeDB)
	if raw == nil {
		return nil
	}
	var m cursorChatMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	cursorMetaCache.Store(chatDir, &m)
	return &m
}

var cursorPromptCache sync.Map

// cursorChatFirstPrompt names a chat that Cursor left as "New Agent": the first line of its first user message.
func cursorChatFirstPrompt(chatID, chatDir string) string {
	if v, ok := cursorPromptCache.Load(chatDir); ok {
		return v.(string)
	}
	items, _, err := cursorItemsFor(chatID, chatDir)
	if err != nil {
		return ""
	}
	for _, it := range items {
		if it.Kind == "user" {
			if t := cursorPromptTitle(it.Text); t != "" {
				t = clipString(t, 80)
				cursorPromptCache.Store(chatDir, t)
				return t
			}
		}
	}
	return ""
}

var reRoleHeader = regexp.MustCompile(`^[A-Z][A-Z _-]{1,20}:$`)

// cursorTitleLine is the first line that says something; a bare role header such as "SYSTEM:" is skipped.
func cursorTitleLine(text string) string {
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" && !reRoleHeader.MatchString(l) {
			return l
		}
	}
	return ""
}

var reCursorLabel = regexp.MustCompile(`(?mi)^[ \t]*(follow-up question|user question|user request|question|user|task|original goal|sql query)[ \t]*:[ \t]*(.*)$`)

// cursorPromptTitle names a chat from its first message. An app template (DataStoria, QueryDog) starts
// with "You are" or a role header; its last question, else its goal, else its SQL names the chat.
func cursorPromptTitle(text string) string {
	first := cursorTitleLine(text)
	if !strings.HasPrefix(first, "You are") && !reRoleHeader.MatchString(firstLine(text)) {
		return clipString(first, 80)
	}
	best, rank := "", 0
	for _, m := range reCursorLabel.FindAllStringSubmatchIndex(text, -1) {
		label := strings.ToLower(text[m[2]:m[3]])
		r := 1
		if label == "original goal" {
			r = 2
		} else if label != "sql query" {
			r = 3
		}
		v := strings.TrimSpace(text[m[4]:m[5]])
		if v == "" {
			v = cursorTitleLine(text[m[1]:])
		}
		v = strings.TrimSpace(strings.TrimPrefix(v, "Goal:"))
		if letters(v) >= 3 && r >= rank {
			best, rank = v, r
		}
	}
	if best == "" {
		best = first
	}
	return clipString(strings.Join(strings.Fields(best), " "), 80)
}

func letters(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}
