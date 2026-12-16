package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	claudeCoworkMaxMetaBytes      = 4 << 20
	claudeCoworkMaxIdxBytes       = 8 << 20
	claudeCoworkAuditTailBytes    = 64 << 10
	claudeCoworkMaxPromptChars    = 14336
	claudeCoworkMaxSnippetRunes   = 200
	claudeCoworkIdxTopActiveLimit = 200
	claudeCoworkActiveWindow      = 2 * time.Minute

	claudeCoworkIdxFlagArchived  = 1
	claudeCoworkIdxFlagStarred   = 2
	claudeCoworkIdxFlagScheduled = 4
)

var (
	claudeCoworkNowFn        = time.Now
	claudeCoworkUUIDRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	claudeCoworkLocalIDRe    = regexp.MustCompile(`^local_[A-Za-z0-9_-]{1,64}$`)
	claudeCoworkShortHexRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}$`)
	claudeCoworkControlChrRe = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

// ClaudeCoworkSession represents a Claude Desktop Cowork (local-agent-mode) session.
type ClaudeCoworkSession struct {
	SessionID       string   `json:"sessionId"`
	CLISessionID    string   `json:"cliSessionId,omitempty"`
	AccountID       string   `json:"accountId,omitempty"`
	OrgID           string   `json:"orgId,omitempty"`
	RecordPath      string   `json:"recordPath"`
	DataDir         string   `json:"dataDir,omitempty"`
	AuditPath       string   `json:"auditPath,omitempty"`
	TranscriptPaths []string `json:"transcriptPaths,omitempty"`

	Title           string   `json:"title,omitempty"`
	TitleSource     string   `json:"titleSource,omitempty"`
	InitialMessage  string   `json:"initialMessage,omitempty"`
	Model           string   `json:"model,omitempty"`
	PermissionMode  string   `json:"permissionMode,omitempty"`
	SessionType     string   `json:"sessionType,omitempty"`
	Cwd             string   `json:"cwd,omitempty"`
	SelectedFolders []string `json:"selectedFolders,omitempty"`
	ProcessName     string   `json:"processName,omitempty"`
	VMProcessName   string   `json:"vmProcessName,omitempty"`
	LifecycleState  string   `json:"lifecycleState,omitempty"`
	IsArchived      bool     `json:"isArchived,omitempty"`
	IsStarred       bool     `json:"isStarred,omitempty"`
	ScheduledTaskID string   `json:"scheduledTaskId,omitempty"`
	SpaceID         string   `json:"spaceId,omitempty"`
	ParentSessionID string   `json:"parentSessionId,omitempty"`
	Error           string   `json:"error,omitempty"`

	CreatedAt       int64  `json:"createdAt,omitempty"`
	LastActivityAt  int64  `json:"lastActivityAt,omitempty"`
	QuestionAskedAt int64  `json:"questionAskedAt,omitempty"`
	LastEventAt     int64  `json:"lastEventAt,omitempty"`
	LastEventType   string `json:"lastEventType,omitempty"`
	LastToolName    string `json:"lastToolName,omitempty"`
	LastSnippet     string `json:"lastSnippet,omitempty"`
	Status          string `json:"status"`

	LoadOrderRank  int  `json:"loadOrderRank,omitempty"`
	LoadOrderDay   int  `json:"loadOrderDay,omitempty"`
	LoadOrderFlags int  `json:"loadOrderFlags,omitempty"`
	InLoadOrderIdx bool `json:"inLoadOrderIdx,omitempty"`
}

// ClaudeDesktopExtraPendingEntry is one pending message inside waiting-input or limit-held.
type ClaudeDesktopExtraPendingEntry struct {
	UUID          string `json:"uuid,omitempty"`
	Initiator     string `json:"initiator,omitempty"`
	Cause         string `json:"cause,omitempty"`
	HeldForAge    bool   `json:"heldForAge,omitempty"`
	RewoundTo     string `json:"rewoundTo,omitempty"`
	LimitHeld     bool   `json:"limitHeld,omitempty"`
	LimitResetsAt int64  `json:"limitResetsAt,omitempty"`
	CLISessionID  string `json:"cliSessionId,omitempty"`
	Timestamp     int64  `json:"timestamp,omitempty"`
	Prompt        string `json:"prompt,omitempty"`
	HasBlob       bool   `json:"hasBlob,omitempty"`
}

// ClaudeDesktopExtraPendingItem represents one waiting-input or limit-held session file.
type ClaudeDesktopExtraPendingItem struct {
	Kind          string                           `json:"kind"`
	AccountID     string                           `json:"accountId,omitempty"`
	OrgID         string                           `json:"orgId,omitempty"`
	SessionID     string                           `json:"sessionId"`
	CLISessionID  string                           `json:"cliSessionId,omitempty"`
	FilePath      string                           `json:"filePath"`
	Version       int                              `json:"version,omitempty"`
	CleanShutdown bool                             `json:"cleanShutdown,omitempty"`
	ReadIfOpen    bool                             `json:"readIfOpen,omitempty"`
	SavedAt       int64                            `json:"savedAt,omitempty"`
	Summary       string                           `json:"summary,omitempty"`
	Entries       []ClaudeDesktopExtraPendingEntry `json:"entries,omitempty"`
}

// ClaudeDesktopExtraWorktree describes one entry from git-worktrees.json (schema v2).
type ClaudeDesktopExtraWorktree struct {
	Name         string `json:"name"`
	Path         string `json:"path,omitempty"`
	BaseRepo     string `json:"baseRepo,omitempty"`
	Branch       string `json:"branch,omitempty"`
	SourceBranch string `json:"sourceBranch,omitempty"`
	LeasedBy     string `json:"leasedBy,omitempty"`
	Status       string `json:"status,omitempty"`
	Remote       bool   `json:"remote,omitempty"`
	HookBased    bool   `json:"hookBased,omitempty"`
	Adopted      bool   `json:"adopted,omitempty"`
	PooledAt     int64  `json:"pooledAt,omitempty"`
	CreatedAt    int64  `json:"createdAt,omitempty"`
}

// ClaudeCodeTabExtras holds non-secret Code tab waiting-input, limit-held, and worktree state.
type ClaudeCodeTabExtras struct {
	WaitingInput      []ClaudeDesktopExtraPendingItem `json:"waitingInput"`
	LimitHeld         []ClaudeDesktopExtraPendingItem `json:"limitHeld"`
	Worktrees         []ClaudeDesktopExtraWorktree    `json:"worktrees"`
	WorktreeSchemaVer int                             `json:"worktreeSchemaVersion,omitempty"`
	UntrackedDirCwds  map[string]int64                `json:"untrackedDirCwds,omitempty"`
	UntrackedDirRoots map[string]string               `json:"untrackedDirRoots,omitempty"`
}

type claudeCoworkLoadOrderEntry struct {
	day          int
	flags        int
	explicitRank int
	hasExplicit  bool
}

type claudeCoworkLoadOrder struct {
	present bool
	entries map[string]claudeCoworkLoadOrderEntry
}

type claudeCoworkAuditTail struct {
	lastEventAt    int64
	lastEventType  string
	lastToolName   string
	lastSnippet    string
	pendingWait    bool
	turnInProgress bool
}

func claudeCoworkDefaultAppSupportDir() string {
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Join(h, "Library", "Application Support", "Claude")
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, "Library", "Application Support", "Claude")
	}
	return filepath.Join("Library", "Application Support", "Claude")
}

func claudeCoworkSkipDirName(name string) bool {
	switch name {
	case "", "skills-plugin", "rpm", "waiting-input", "limit-held":
		return true
	}
	return strings.HasPrefix(name, ".")
}

// claudeCoworkIsForbiddenFile blocks config, credentials, and quarantine files from ever being read.
func claudeCoworkIsForbiddenFile(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || strings.HasPrefix(lower, ".") {
		return true
	}
	switch lower {
	case "config.json", "config.json.journal", "remote-control-state.json",
		"buddy-tokens.json", "cookies", "local state", "ant-did", "preferences",
		"claude_desktop_config.json", "scheduled-tasks.json":
		return true
	}
	if strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".pem") ||
		strings.HasSuffix(lower, ".tmp") || strings.Contains(lower, ".unreadable-") {
		return true
	}
	return false
}

// ScanClaudeCoworkSessions walks local-agent-mode-sessions and enriches each session with audit and transcripts.
func ScanClaudeCoworkSessions(appSupportDir string) ([]ClaudeCoworkSession, error) {
	base := strings.TrimSpace(appSupportDir)
	if base == "" {
		base = claudeCoworkDefaultAppSupportDir()
	}
	root := filepath.Join(base, "local-agent-mode-sessions")
	rootInfo, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ClaudeCoworkSession{}, nil
		}
		return nil, err
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return []ClaudeCoworkSession{}, nil
	}

	accts, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var all []ClaudeCoworkSession
	for _, acct := range accts {
		if !acct.IsDir() || claudeCoworkSkipDirName(acct.Name()) {
			continue
		}
		acctDir := filepath.Join(root, acct.Name())
		if info, err := os.Lstat(acctDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		orgs, err := os.ReadDir(acctDir)
		if err != nil {
			continue
		}
		for _, org := range orgs {
			if !org.IsDir() || claudeCoworkSkipDirName(org.Name()) {
				continue
			}
			orgDir := filepath.Join(acctDir, org.Name())
			if info, err := os.Lstat(orgDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			orgSessions := claudeCoworkScanOrgDir(orgDir, acct.Name(), org.Name())
			all = append(all, orgSessions...)
		}
	}
	return all, nil
}

func claudeCoworkScanOrgDir(orgDir, acctID, orgID string) []ClaudeCoworkSession {
	loadIdx := claudeCoworkReadLoadOrder(filepath.Join(orgDir, "session-load-order.idx"))

	type candidate struct {
		path        string
		recordDir   string
		defaultType string
	}
	var cands []candidate

	collectDir := func(dir, defaultType string) {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() || claudeCoworkIsForbiddenFile(name) {
				continue
			}
			if !strings.HasPrefix(name, "local_") || !strings.HasSuffix(name, ".json") {
				continue
			}
			cands = append(cands, candidate{
				path:        filepath.Join(dir, name),
				recordDir:   dir,
				defaultType: defaultType,
			})
		}
	}

	collectDir(orgDir, "")
	agentDir := filepath.Join(orgDir, "agent")
	if info, err := os.Lstat(agentDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		collectDir(agentDir, "agent")
	}

	nowMs := claudeCoworkNowFn().UnixMilli()
	out := make([]ClaudeCoworkSession, 0, len(cands))
	for _, c := range cands {
		sess, ok := claudeCoworkParseSessionFile(c.path, c.recordDir, orgDir, acctID, orgID, c.defaultType, nowMs)
		if !ok {
			continue
		}
		if loadIdx.present {
			if ent, exists := loadIdx.entries[sess.SessionID]; exists {
				sess.InLoadOrderIdx = true
				sess.LoadOrderDay = ent.day
				sess.LoadOrderFlags = ent.flags
				if ent.hasExplicit {
					sess.LoadOrderRank = ent.explicitRank
				}
			}
		}
		out = append(out, sess)
	}

	claudeCoworkSortSessions(out, loadIdx)
	for i := range out {
		if loadIdx.present {
			out[i].LoadOrderRank = i + 1
		}
	}
	return out
}

func claudeCoworkReadLoadOrder(idxPath string) claudeCoworkLoadOrder {
	res := claudeCoworkLoadOrder{entries: map[string]claudeCoworkLoadOrderEntry{}}
	info, err := os.Lstat(idxPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > claudeCoworkMaxIdxBytes {
		return res
	}
	raw, err := os.ReadFile(idxPath)
	if err != nil {
		return res
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return res
	}

	// Canonical Desktop v1 schema: {"v":1,"s":{"local_<id>":[day,flags]}}.
	var v1 struct {
		V int              `json:"v"`
		S map[string][]int `json:"s"`
	}
	if json.Unmarshal(trimmed, &v1) == nil && v1.V == 1 && v1.S != nil {
		for id, pair := range v1.S {
			if !strings.HasPrefix(id, "local_") || len(pair) != 2 {
				continue
			}
			res.entries[id] = claudeCoworkLoadOrderEntry{
				day:   pair[0],
				flags: pair[1],
			}
		}
		res.present = true
		return res
	}

	// Fallback: JSON array of session IDs.
	var list []string
	if json.Unmarshal(trimmed, &list) == nil && len(list) > 0 {
		for i, id := range list {
			id = strings.TrimSpace(strings.TrimSuffix(id, ".json"))
			if strings.HasPrefix(id, "local_") {
				res.entries[id] = claudeCoworkLoadOrderEntry{explicitRank: i + 1, hasExplicit: true}
			}
		}
		if len(res.entries) > 0 {
			res.present = true
		}
		return res
	}

	// Fallback: newline-delimited session IDs.
	rank := 0
	for _, line := range strings.Split(string(trimmed), "\n") {
		id := strings.TrimSpace(strings.TrimSuffix(line, ".json"))
		if !strings.HasPrefix(id, "local_") {
			continue
		}
		rank++
		res.entries[id] = claudeCoworkLoadOrderEntry{explicitRank: rank, hasExplicit: true}
	}
	res.present = len(res.entries) > 0
	return res
}

func claudeCoworkSortSessions(sessions []ClaudeCoworkSession, idx claudeCoworkLoadOrder) {
	recency := func(s ClaudeCoworkSession) int64 {
		return claudeCoworkMaxInt64(s.LastEventAt, s.LastActivityAt, s.CreatedAt)
	}
	if !idx.present {
		sort.SliceStable(sessions, func(i, j int) bool {
			ri, rj := recency(sessions[i]), recency(sessions[j])
			if ri != rj {
				return ri > rj
			}
			return sessions[i].SessionID < sessions[j].SessionID
		})
		return
	}

	// Explicit rank list fallback ordering.
	hasExplicit := false
	for _, ent := range idx.entries {
		if ent.hasExplicit {
			hasExplicit = true
			break
		}
	}
	if hasExplicit {
		sort.SliceStable(sessions, func(i, j int) bool {
			ei, oki := idx.entries[sessions[i].SessionID]
			ej, okj := idx.entries[sessions[j].SessionID]
			if oki != okj {
				return !oki
			}
			if oki && ei.explicitRank != ej.explicitRank {
				return ei.explicitRank < ej.explicitRank
			}
			ri, rj := recency(sessions[i]), recency(sessions[j])
			if ri != rj {
				return ri > rj
			}
			return sessions[i].SessionID < sessions[j].SessionID
		})
		return
	}

	// Matches Desktop's mv(): unindexed + starred first, top 200 active by day desc, then archived/scheduled/tail.
	var first, active, rest []ClaudeCoworkSession
	for _, s := range sessions {
		ent, ok := idx.entries[s.SessionID]
		if !ok {
			first = append(first, s)
			continue
		}
		if ent.flags&claudeCoworkIdxFlagStarred != 0 {
			first = append(first, s)
		} else if ent.flags&(claudeCoworkIdxFlagArchived|claudeCoworkIdxFlagScheduled) != 0 {
			rest = append(rest, s)
		} else {
			active = append(active, s)
		}
	}

	byRecency := func(list []ClaudeCoworkSession) {
		sort.SliceStable(list, func(i, j int) bool {
			ri, rj := recency(list[i]), recency(list[j])
			if ri != rj {
				return ri > rj
			}
			return list[i].SessionID < list[j].SessionID
		})
	}
	byDay := func(list []ClaudeCoworkSession) {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].LoadOrderDay != list[j].LoadOrderDay {
				return list[i].LoadOrderDay > list[j].LoadOrderDay
			}
			ri, rj := recency(list[i]), recency(list[j])
			if ri != rj {
				return ri > rj
			}
			return list[i].SessionID < list[j].SessionID
		})
	}

	byRecency(first)
	byDay(active)
	if len(active) > claudeCoworkIdxTopActiveLimit {
		first = append(first, active[:claudeCoworkIdxTopActiveLimit]...)
		rest = append(rest, active[claudeCoworkIdxTopActiveLimit:]...)
	} else {
		first = append(first, active...)
	}
	byDay(rest)

	ordered := append(first, rest...)
	copy(sessions, ordered)
}

func claudeCoworkParseSessionFile(path, recordDir, orgDir, acctID, orgID, defaultType string, nowMs int64) (ClaudeCoworkSession, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > claudeCoworkMaxMetaBytes {
		return ClaudeCoworkSession{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ClaudeCoworkSession{}, false
	}

	// Only parse non-secret metadata fields; ignore remoteMcpServersConfig, systemPrompt, etc.
	var meta struct {
		SessionID           string          `json:"sessionId"`
		CLISessionID        string          `json:"cliSessionId"`
		Title               string          `json:"title"`
		TitleSource         string          `json:"titleSource"`
		InitialMessage      string          `json:"initialMessage"`
		Model               string          `json:"model"`
		PermissionMode      string          `json:"permissionMode"`
		SessionType         string          `json:"sessionType"`
		Cwd                 string          `json:"cwd"`
		UserSelectedFolders []string        `json:"userSelectedFolders"`
		SelectedFolders     []string        `json:"selectedFolders"`
		ProcessName         string          `json:"processName"`
		VMProcessName       string          `json:"vmProcessName"`
		LifecycleState      string          `json:"lifecycleState"`
		IsArchived          bool            `json:"isArchived"`
		IsStarred           bool            `json:"isStarred"`
		ScheduledTaskID     string          `json:"scheduledTaskId"`
		SpaceID             string          `json:"spaceId"`
		ParentSessionID     string          `json:"parentSessionId"`
		Error               string          `json:"error"`
		CreatedAt           json.RawMessage `json:"createdAt"`
		LastActivityAt      json.RawMessage `json:"lastActivityAt"`
		QuestionAskedAt     json.RawMessage `json:"questionAskedAt"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return ClaudeCoworkSession{}, false
	}

	sessionID := strings.TrimSpace(meta.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	if sessionID == "" {
		return ClaudeCoworkSession{}, false
	}

	folders := meta.UserSelectedFolders
	if len(folders) == 0 {
		folders = meta.SelectedFolders
	}
	cleanFolders := make([]string, 0, len(folders))
	for _, f := range folders {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			cleanFolders = append(cleanFolders, trimmed)
		}
	}

	sessType := strings.TrimSpace(meta.SessionType)
	if sessType == "" {
		sessType = defaultType
	}
	createdAt := claudeCoworkParseTimeMs(meta.CreatedAt)
	lastAct := claudeCoworkParseTimeMs(meta.LastActivityAt)
	qAt := claudeCoworkParseTimeMs(meta.QuestionAskedAt)

	initMsg := claudeCoworkClipSnippet(meta.InitialMessage)
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = initMsg
	}

	sess := ClaudeCoworkSession{
		SessionID:       sessionID,
		CLISessionID:    strings.TrimSpace(meta.CLISessionID),
		AccountID:       acctID,
		OrgID:           orgID,
		RecordPath:      path,
		Title:           title,
		TitleSource:     strings.TrimSpace(meta.TitleSource),
		InitialMessage:  initMsg,
		Model:           strings.TrimSpace(meta.Model),
		PermissionMode:  strings.TrimSpace(meta.PermissionMode),
		SessionType:     sessType,
		Cwd:             strings.TrimSpace(meta.Cwd),
		SelectedFolders: cleanFolders,
		ProcessName:     strings.TrimSpace(meta.ProcessName),
		VMProcessName:   strings.TrimSpace(meta.VMProcessName),
		LifecycleState:  strings.TrimSpace(meta.LifecycleState),
		IsArchived:      meta.IsArchived || strings.EqualFold(strings.TrimSpace(meta.LifecycleState), "archived"),
		IsStarred:       meta.IsStarred,
		ScheduledTaskID: strings.TrimSpace(meta.ScheduledTaskID),
		SpaceID:         strings.TrimSpace(meta.SpaceID),
		ParentSessionID: strings.TrimSpace(meta.ParentSessionID),
		Error:           strings.TrimSpace(meta.Error),
		CreatedAt:       createdAt,
		LastActivityAt:  lastAct,
		QuestionAskedAt: qAt,
	}

	dataDir := claudeCoworkFindDataDir(recordDir, orgDir, sessionID)
	if dataDir != "" {
		sess.DataDir = dataDir
		auditPath := filepath.Join(dataDir, "audit.jsonl")
		if aInfo, err := os.Lstat(auditPath); err == nil && aInfo.Mode().IsRegular() && aInfo.Mode()&os.ModeSymlink == 0 {
			sess.AuditPath = auditPath
			tail := claudeCoworkReadAuditTail(auditPath, aInfo.ModTime().UnixMilli())
			sess.LastEventAt = tail.lastEventAt
			sess.LastEventType = tail.lastEventType
			sess.LastToolName = tail.lastToolName
			sess.LastSnippet = tail.lastSnippet
			sess.Status = claudeCoworkComputeStatus(&sess, &tail, nowMs)
		} else {
			sess.Status = claudeCoworkComputeStatus(&sess, nil, nowMs)
		}
		sess.TranscriptPaths = claudeCoworkFindTranscripts(dataDir)
	} else {
		sess.Status = claudeCoworkComputeStatus(&sess, nil, nowMs)
	}

	if sess.LastEventAt == 0 {
		sess.LastEventAt = claudeCoworkMaxInt64(sess.LastActivityAt, sess.CreatedAt)
	}
	return sess, true
}

func claudeCoworkFindDataDir(recordDir, orgDir, sessionID string) string {
	shortHex := ""
	if after, ok := strings.CutPrefix(sessionID, "local_"); ok && len(after) >= 8 {
		cand := strings.ToLower(after[:8])
		if claudeCoworkShortHexRe.MatchString(cand) {
			shortHex = cand
		}
	}

	searchRoots := []string{recordDir}
	if orgDir != "" && orgDir != recordDir {
		searchRoots = append(searchRoots, orgDir)
	}
	for _, root := range searchRoots {
		for _, name := range []string{sessionID, shortHex} {
			if name == "" {
				continue
			}
			p := filepath.Join(root, name)
			if info, err := os.Lstat(p); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				return p
			}
		}
	}
	return ""
}

func claudeCoworkReadAuditTail(auditPath string, fallbackModMs int64) claudeCoworkAuditTail {
	var res claudeCoworkAuditTail
	f, err := os.Open(auditPath)
	if err != nil {
		return res
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return res
	}
	start := int64(0)
	if info.Size() > claudeCoworkAuditTailBytes {
		start = info.Size() - claudeCoworkAuditTailBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return res
	}
	buf, err := io.ReadAll(io.LimitReader(f, claudeCoworkAuditTailBytes))
	if err != nil || len(buf) == 0 {
		return res
	}
	if start > 0 {
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 {
			buf = buf[nl+1:]
		} else {
			return res
		}
	}

	for _, rawLine := range bytes.Split(buf, []byte{'\n'}) {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		if ts := claudeCoworkExtractAuditTimestamp(obj); ts > res.lastEventAt {
			res.lastEventAt = ts
		}
		typ := strings.ToLower(strings.TrimSpace(claudeCoworkStr(obj["type"])))
		sub := strings.ToLower(strings.TrimSpace(claudeCoworkStr(obj["subtype"])))
		if typ != "" {
			res.lastEventType = typ
		}

		toolName, snippet, stopReason, hasToolUse, hasToolResult := claudeCoworkExtractAuditContent(obj)
		if toolName != "" {
			res.lastToolName = toolName
		}
		if snippet != "" {
			res.lastSnippet = claudeCoworkClipSnippet(snippet)
		}

		switch typ {
		case "permission_request", "elicitation", "ask_user_question":
			res.pendingWait = true
			res.turnInProgress = false
		case "result":
			res.pendingWait = false
			res.turnInProgress = false
		case "system":
			if sub == "turn_duration" || sub == "stop_hook_summary" {
				res.turnInProgress = false
			}
		case "user":
			res.pendingWait = false
			res.turnInProgress = true
		case "tool_use":
			res.pendingWait = claudeCoworkIsInteractiveTool(toolName)
			res.turnInProgress = !res.pendingWait
		case "tool_result":
			res.pendingWait = false
			res.turnInProgress = true
		case "assistant":
			if hasToolUse {
				res.pendingWait = claudeCoworkIsInteractiveTool(toolName)
				res.turnInProgress = !res.pendingWait
			} else if stopReason == "end_turn" || stopReason == "stop_sequence" || stopReason == "max_tokens" {
				res.pendingWait = false
				res.turnInProgress = false
			} else if !hasToolResult {
				res.pendingWait = false
				res.turnInProgress = false
			}
		}
	}

	if res.lastEventAt == 0 {
		res.lastEventAt = fallbackModMs
	}
	return res
}

func claudeCoworkIsInteractiveTool(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "AskUserQuestion",
		"mcp__cowork__request_cowork_directory",
		"mcp__cowork__allow_cowork_file_delete",
		"request_cowork_directory",
		"allow_cowork_file_delete":
		return true
	}
	return false
}

func claudeCoworkExtractAuditTimestamp(obj map[string]any) int64 {
	for _, key := range []string{"_audit_timestamp", "timestamp", "ts"} {
		v, ok := obj[key]
		if !ok || v == nil {
			continue
		}
		if b, err := json.Marshal(v); err == nil {
			if ms := claudeCoworkParseTimeMs(b); ms > 0 {
				return ms
			}
		}
	}
	return 0
}

func claudeCoworkExtractAuditContent(obj map[string]any) (toolName, snippet, stopReason string, hasToolUse, hasToolResult bool) {
	toolName = claudeCoworkFirstNonEmpty(claudeCoworkStr(obj["tool_name"]), claudeCoworkStr(obj["toolName"]))
	if msg, ok := obj["message"].(map[string]any); ok {
		stopReason = strings.ToLower(strings.TrimSpace(claudeCoworkStr(msg["stop_reason"])))
		switch c := msg["content"].(type) {
		case string:
			snippet = c
		case []any:
			for _, item := range c {
				part, ok := item.(map[string]any)
				if !ok {
					continue
				}
				pt := strings.ToLower(strings.TrimSpace(claudeCoworkStr(part["type"])))
				switch pt {
				case "text":
					if t := strings.TrimSpace(claudeCoworkStr(part["text"])); t != "" {
						snippet = t
					}
				case "tool_use":
					hasToolUse = true
					if n := strings.TrimSpace(claudeCoworkStr(part["name"])); n != "" {
						toolName = n
						if snippet == "" {
							snippet = "tool: " + n
						}
					}
				case "tool_result":
					hasToolResult = true
					if snippet == "" {
						if s, ok := part["content"].(string); ok && strings.TrimSpace(s) != "" {
							snippet = s
						} else {
							snippet = "tool_result"
						}
					}
				}
			}
		}
	}
	if snippet == "" {
		snippet = claudeCoworkFirstNonEmpty(
			claudeCoworkStr(obj["result"]),
			claudeCoworkStr(obj["text"]),
			claudeCoworkStr(obj["summary"]),
			claudeCoworkStr(obj["message"]),
		)
	}
	if snippet == "" && toolName != "" {
		snippet = "tool: " + toolName
	}
	return toolName, snippet, stopReason, hasToolUse, hasToolResult
}

func claudeCoworkComputeStatus(sess *ClaudeCoworkSession, tail *claudeCoworkAuditTail, nowMs int64) string {
	if sess.IsArchived {
		return "idle"
	}
	lc := strings.ToLower(strings.TrimSpace(sess.LifecycleState))
	if lc == "archived" {
		return "idle"
	}
	if lc == "waiting" || lc == "waiting_input" || lc == "awaiting_input" {
		return "waiting"
	}
	if tail != nil && tail.pendingWait {
		return "waiting"
	}
	latestAct := claudeCoworkMaxInt64(sess.LastActivityAt, sess.LastEventAt)
	if sess.QuestionAskedAt > 0 && sess.QuestionAskedAt >= latestAct {
		return "waiting"
	}
	if lc == "running" {
		return "running"
	}
	if tail != nil && tail.turnInProgress && tail.lastEventAt > 0 {
		age := nowMs - tail.lastEventAt
		if age >= -int64(time.Minute/time.Millisecond) && age <= int64(claudeCoworkActiveWindow/time.Millisecond) {
			return "running"
		}
	}
	return "idle"
}

func claudeCoworkFindTranscripts(dataDir string) []string {
	projRoot := filepath.Join(dataDir, ".claude", "projects")
	pInfo, err := os.Lstat(projRoot)
	if err != nil || !pInfo.IsDir() || pInfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	projDirs, err := os.ReadDir(projRoot)
	if err != nil {
		return nil
	}

	type fileMod struct {
		path  string
		modMs int64
	}
	var found []fileMod
	for _, pd := range projDirs {
		if !pd.IsDir() || strings.HasPrefix(pd.Name(), ".") {
			continue
		}
		pDir := filepath.Join(projRoot, pd.Name())
		if info, err := os.Lstat(pDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		files, err := os.ReadDir(pDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			fp := filepath.Join(pDir, name)
			info, err := os.Lstat(fp)
			if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			found = append(found, fileMod{path: fp, modMs: info.ModTime().UnixMilli()})
		}
	}

	sort.SliceStable(found, func(i, j int) bool {
		if found[i].modMs != found[j].modMs {
			return found[i].modMs > found[j].modMs
		}
		return found[i].path < found[j].path
	})
	out := make([]string, len(found))
	for i, fm := range found {
		out[i] = fm.path
	}
	return out
}

// ScanClaudeCodeTabExtras reads non-secret waiting-input, limit-held, and git-worktrees.json (v2).
func ScanClaudeCodeTabExtras(appSupportDir string) (*ClaudeCodeTabExtras, error) {
	base := strings.TrimSpace(appSupportDir)
	if base == "" {
		base = claudeCoworkDefaultAppSupportDir()
	}
	out := &ClaudeCodeTabExtras{
		WaitingInput: []ClaudeDesktopExtraPendingItem{},
		LimitHeld:    []ClaudeDesktopExtraPendingItem{},
		Worktrees:    []ClaudeDesktopExtraWorktree{},
	}

	ccRoot := filepath.Join(base, "claude-code-sessions")
	if info, err := os.Lstat(ccRoot); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		accts, _ := os.ReadDir(ccRoot)
		for _, acct := range accts {
			if !acct.IsDir() || claudeCoworkSkipDirName(acct.Name()) {
				continue
			}
			acctDir := filepath.Join(ccRoot, acct.Name())
			if ai, err := os.Lstat(acctDir); err != nil || !ai.IsDir() || ai.Mode()&os.ModeSymlink != 0 {
				continue
			}
			orgs, _ := os.ReadDir(acctDir)
			for _, org := range orgs {
				if !org.IsDir() || claudeCoworkSkipDirName(org.Name()) {
					continue
				}
				orgDir := filepath.Join(acctDir, org.Name())
				if oi, err := os.Lstat(orgDir); err != nil || !oi.IsDir() || oi.Mode()&os.ModeSymlink != 0 {
					continue
				}
				out.WaitingInput = append(out.WaitingInput,
					claudeDesktopExtraScanPendingDir(filepath.Join(orgDir, "waiting-input"), "waiting-input", acct.Name(), org.Name())...)
				out.LimitHeld = append(out.LimitHeld,
					claudeDesktopExtraScanPendingDir(filepath.Join(orgDir, "limit-held"), "limit-held", acct.Name(), org.Name())...)
			}
		}
	}

	sortPending := func(items []ClaudeDesktopExtraPendingItem) {
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].SavedAt != items[j].SavedAt {
				return items[i].SavedAt > items[j].SavedAt
			}
			return items[i].SessionID < items[j].SessionID
		})
	}
	sortPending(out.WaitingInput)
	sortPending(out.LimitHeld)

	wtPath := filepath.Join(base, "git-worktrees.json")
	if _, err := os.Lstat(wtPath); err != nil {
		alt := filepath.Join(ccRoot, "git-worktrees.json")
		if _, err2 := os.Lstat(alt); err2 == nil {
			wtPath = alt
		}
	}
	claudeDesktopExtraParseWorktrees(wtPath, out)

	return out, nil
}

func claudeDesktopExtraScanPendingDir(dir, kind, acctID, orgID string) []ClaudeDesktopExtraPendingItem {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var items []ClaudeDesktopExtraPendingItem
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || claudeCoworkIsForbiddenFile(name) || !strings.HasSuffix(name, ".json") {
			continue
		}
		fp := filepath.Join(dir, name)
		fi, err := os.Lstat(fp)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || fi.Size() <= 0 || fi.Size() > claudeCoworkMaxMetaBytes {
			continue
		}
		raw, err := os.ReadFile(fp)
		if err != nil {
			continue
		}
		if item, ok := claudeDesktopExtraParsePendingFile(raw, fp, kind, acctID, orgID, fi.ModTime().UnixMilli()); ok {
			items = append(items, item)
		}
	}
	return items
}

func claudeDesktopExtraParsePendingFile(raw []byte, path, kind, acctID, orgID string, modMs int64) (ClaudeDesktopExtraPendingItem, bool) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return ClaudeDesktopExtraPendingItem{}, false
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".json")
	item := ClaudeDesktopExtraPendingItem{
		Kind:         kind,
		AccountID:    acctID,
		OrgID:        orgID,
		SessionID:    claudeCoworkFirstNonEmpty(claudeCoworkStr(obj["sessionId"]), claudeCoworkStr(obj["localId"]), stem),
		CLISessionID: strings.TrimSpace(claudeCoworkStr(obj["cliSessionId"])),
		FilePath:     path,
	}

	// Full Desktop v1 manifest format ({v:1, sessionId, cleanShutdown, savedAt, entries:[...]}).
	if rawEntries, hasEntries := obj["entries"].([]any); hasEntries {
		var manifest struct {
			V             int             `json:"v"`
			SessionID     string          `json:"sessionId"`
			CleanShutdown bool            `json:"cleanShutdown"`
			ReadIfOpen    bool            `json:"readIfOpen"`
			SavedAt       json.RawMessage `json:"savedAt"`
		}
		_ = json.Unmarshal(raw, &manifest)
		item.Version = manifest.V
		item.CleanShutdown = manifest.CleanShutdown
		item.ReadIfOpen = manifest.ReadIfOpen
		item.SavedAt = claudeCoworkParseTimeMs(manifest.SavedAt)

		for _, re := range rawEntries {
			em, ok := re.(map[string]any)
			if !ok {
				continue
			}
			pe := ClaudeDesktopExtraPendingEntry{
				UUID:       strings.TrimSpace(claudeCoworkStr(em["uuid"])),
				Initiator:  strings.TrimSpace(claudeCoworkStr(em["initiator"])),
				Cause:      strings.TrimSpace(claudeCoworkStr(em["cause"])),
				HeldForAge: claudeCoworkBool(em["heldForAge"]),
				RewoundTo:  strings.TrimSpace(claudeCoworkStr(em["rewoundTo"])),
				LimitHeld:  claudeCoworkBool(em["limitHeld"]) || kind == "limit-held",
			}
			if lr, ok := em["limitResetsAt"]; ok {
				if b, err := json.Marshal(lr); err == nil {
					pe.LimitResetsAt = claudeCoworkParseTimeMs(b)
				}
			}
			if msgMap, ok := em["msg"].(map[string]any); ok {
				pe.CLISessionID = strings.TrimSpace(claudeCoworkStr(msgMap["session_id"]))
				if tsVal, ok := msgMap["timestamp"]; ok {
					if b, err := json.Marshal(tsVal); err == nil {
						pe.Timestamp = claudeCoworkParseTimeMs(b)
					}
				}
				if inner, ok := msgMap["message"].(map[string]any); ok {
					pe.Prompt, pe.HasBlob = claudeDesktopExtraExtractPendingContent(inner["content"])
				}
			}
			if item.CLISessionID == "" && pe.CLISessionID != "" {
				item.CLISessionID = pe.CLISessionID
			}
			if item.Summary == "" && pe.Prompt != "" {
				item.Summary = claudeCoworkClipSnippet(pe.Prompt)
			}
			item.Entries = append(item.Entries, pe)
		}
		if item.SavedAt == 0 {
			item.SavedAt = modMs
		}
		return item, true
	}

	// Flat marker format ({sessionId, cliSessionId, message, prompt, reason, toolName}).
	msg := claudeCoworkFirstNonEmpty(
		claudeCoworkStr(obj["message"]),
		claudeCoworkStr(obj["prompt"]),
		claudeCoworkStr(obj["reason"]),
		claudeCoworkStr(obj["toolName"]),
		claudeCoworkStr(obj["tool_name"]),
	)
	item.Summary = claudeCoworkClipSnippet(msg)
	item.SavedAt = modMs
	if msg != "" || item.CLISessionID != "" {
		item.Entries = []ClaudeDesktopExtraPendingEntry{{
			Initiator:    "user",
			LimitHeld:    kind == "limit-held",
			CLISessionID: item.CLISessionID,
			Timestamp:    modMs,
			Prompt:       msg,
		}}
	}
	return item, true
}

func claudeDesktopExtraExtractPendingContent(content any) (text string, hasBlob bool) {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c), false
	case map[string]any:
		if claudeCoworkStr(c["blob"]) != "" {
			return "", true
		}
		return strings.TrimSpace(claudeCoworkStr(c["text"])), false
	case []any:
		var parts []string
		for _, raw := range c {
			pm, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			pt := strings.ToLower(strings.TrimSpace(claudeCoworkStr(pm["type"])))
			if pt == "text" {
				if s := strings.TrimSpace(claudeCoworkStr(pm["text"])); s != "" {
					parts = append(parts, s)
				} else if claudeCoworkStr(pm["blob"]) != "" {
					hasBlob = true
				}
			} else if pt == "image" || claudeCoworkStr(pm["blob"]) != "" {
				hasBlob = true
			}
		}
		return strings.Join(parts, "\n"), hasBlob
	}
	return "", false
}

func claudeDesktopExtraParseWorktrees(path string, out *ClaudeCodeTabExtras) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > claudeCoworkMaxMetaBytes {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}

	var doc struct {
		SchemaVersion  int                                  `json:"schemaVersion"`
		Worktrees      map[string]claudeDesktopExtraRawWT   `json:"worktrees"`
		UntrackedDirGC *claudeDesktopExtraUntrackedDirGCRec `json:"untrackedDirGc"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	out.WorktreeSchemaVer = doc.SchemaVersion

	if len(doc.Worktrees) > 0 {
		names := make([]string, 0, len(doc.Worktrees))
		for k := range doc.Worktrees {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			rw := doc.Worktrees[k]
			name := claudeCoworkFirstNonEmpty(rw.Name, k)
			leased := ""
			if rw.LeasedBy != nil {
				leased = strings.TrimSpace(*rw.LeasedBy)
			} else if rw.SessionID != "" {
				leased = strings.TrimSpace(rw.SessionID)
			}
			out.Worktrees = append(out.Worktrees, ClaudeDesktopExtraWorktree{
				Name:         name,
				Path:         strings.TrimSpace(rw.Path),
				BaseRepo:     claudeCoworkFirstNonEmpty(rw.BaseRepo, rw.RepoRoot, rw.RepoPath),
				Branch:       strings.TrimSpace(rw.Branch),
				SourceBranch: claudeCoworkFirstNonEmpty(rw.SourceBranch, rw.BaseBranch),
				LeasedBy:     leased,
				Status:       strings.TrimSpace(rw.Status),
				Remote:       rw.Remote,
				HookBased:    rw.HookBased,
				Adopted:      rw.Adopted,
				PooledAt:     claudeCoworkParseTimeMs(rw.PooledAt),
				CreatedAt:    claudeCoworkParseTimeMs(rw.CreatedAt),
			})
		}
	}

	if doc.UntrackedDirGC != nil {
		if len(doc.UntrackedDirGC.Cwds) > 0 {
			out.UntrackedDirCwds = make(map[string]int64, len(doc.UntrackedDirGC.Cwds))
			for k, v := range doc.UntrackedDirGC.Cwds {
				if p := strings.TrimSpace(k); p != "" {
					out.UntrackedDirCwds[p] = v
				}
			}
		}
		if len(doc.UntrackedDirGC.Roots) > 0 {
			out.UntrackedDirRoots = make(map[string]string, len(doc.UntrackedDirGC.Roots))
			for k, v := range doc.UntrackedDirGC.Roots {
				if p := strings.TrimSpace(k); p != "" {
					out.UntrackedDirRoots[p] = strings.TrimSpace(v)
				}
			}
		}
	}
}

type claudeDesktopExtraRawWT struct {
	Name         string          `json:"name"`
	Path         string          `json:"path"`
	BaseRepo     string          `json:"baseRepo"`
	RepoRoot     string          `json:"repoRoot"`
	RepoPath     string          `json:"repoPath"`
	Branch       string          `json:"branch"`
	SourceBranch string          `json:"sourceBranch"`
	BaseBranch   string          `json:"baseBranch"`
	LeasedBy     *string         `json:"leasedBy"`
	SessionID    string          `json:"sessionId"`
	Status       string          `json:"status"`
	Remote       bool            `json:"remote"`
	HookBased    bool            `json:"hookBased"`
	Adopted      bool            `json:"adopted"`
	PooledAt     json.RawMessage `json:"pooledAt"`
	CreatedAt    json.RawMessage `json:"createdAt"`
}

type claudeDesktopExtraUntrackedDirGCRec struct {
	Roots map[string]string `json:"roots"`
	Cwds  map[string]int64  `json:"cwds"`
}

// BuildClaudeDeepLink constructs a validated, URL-encoded claude:// deep link with prompt capped at 14336 chars.
func BuildClaudeDeepLink(kind, sessionID, folder, prompt string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	sid := strings.TrimSpace(sessionID)
	dir := strings.TrimSpace(folder)

	if dir != "" && claudeCoworkControlChrRe.MatchString(dir) {
		return "", errors.New("claude deep link folder contains control characters")
	}

	params := url.Values{}
	var baseURL string

	switch k {
	case "resume":
		if !claudeCoworkUUIDRe.MatchString(sid) {
			return "", fmt.Errorf("claude resume deep link requires a valid UUID session, got %q", sid)
		}
		baseURL = "claude://resume"
		params.Set("session", sid)

	case "code-needs-input":
		baseURL = "claude://code/needs-input"
		if sid != "" {
			if !claudeCoworkValidCodeSessionID(sid, false) {
				return "", fmt.Errorf("claude code-needs-input deep link invalid session id %q", sid)
			}
			params.Set("session", sid)
		}

	case "code-continue":
		if !claudeCoworkValidCodeSessionID(sid, true) {
			return "", fmt.Errorf("claude code-continue deep link requires a valid session id or \"last\", got %q", sid)
		}
		baseURL = "claude://code/continue"
		params.Set("session", sid)

	case "code-new":
		baseURL = "claude://code/new"
		if dir != "" {
			params.Set("folder", dir)
		}
		if capped := claudeCoworkTruncatePrompt(prompt, claudeCoworkMaxPromptChars); capped != "" {
			params.Set("q", capped)
		}

	case "cowork-new":
		baseURL = "claude://cowork/new"
		if dir != "" {
			params.Set("folder", dir)
		}
		if capped := claudeCoworkTruncatePrompt(prompt, claudeCoworkMaxPromptChars); capped != "" {
			params.Set("q", capped)
		}

	default:
		return "", fmt.Errorf("unsupported claude deep link kind %q", kind)
	}

	if len(params) == 0 {
		return baseURL, nil
	}
	encoded := strings.ReplaceAll(params.Encode(), "+", "%20")
	return baseURL + "?" + encoded, nil
}

func claudeCoworkValidCodeSessionID(id string, allowLast bool) bool {
	if id == "" || claudeCoworkControlChrRe.MatchString(id) {
		return false
	}
	if allowLast && id == "last" {
		return true
	}
	return claudeCoworkLocalIDRe.MatchString(id) || claudeCoworkUUIDRe.MatchString(id)
}

// claudeCoworkTruncatePrompt caps s to maxUnits UTF-16 code units without splitting a rune.
func claudeCoworkTruncatePrompt(s string, maxUnits int) string {
	if maxUnits <= 0 || s == "" {
		return ""
	}
	units := 0
	for i, r := range s {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > maxUnits {
			return s[:i]
		}
		units += n
	}
	return s
}

func claudeCoworkClipSnippet(s string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(clean)
	if len(runes) <= claudeCoworkMaxSnippetRunes {
		return clean
	}
	return string(runes[:claudeCoworkMaxSnippetRunes])
}

func claudeCoworkParseTimeMs(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n < 1e12 {
			return n * 1000
		}
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		n := int64(f)
		if n < 1e12 {
			return n * 1000
		}
		return n
	}
	var ts string
	if json.Unmarshal(raw, &ts) == nil && ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UnixMilli()
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func claudeCoworkStr(v any) string {
	s, _ := v.(string)
	return s
}

func claudeCoworkBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func claudeCoworkFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func claudeCoworkMaxInt64(vals ...int64) int64 {
	var best int64
	for _, v := range vals {
		if v > best {
			best = v
		}
	}
	return best
}
