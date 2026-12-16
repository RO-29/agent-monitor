package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Read-only scanner for Claude Desktop's local session metadata, waiting-input, and limit-held markers.

type claudeDesktopPostTurn struct {
	Title           string `json:"title,omitempty"`
	Description     string `json:"description,omitempty"`
	StatusCategory  string `json:"status_category,omitempty"`
	StatusDetail    string `json:"status_detail,omitempty"`
	RecentAction    string `json:"recent_action,omitempty"`
	NeedsAction     bool   `json:"needs_action,omitempty"`
	NeedsActionText string `json:"needs_action_text,omitempty"`
	AsksUser        bool   `json:"asks_user,omitempty"`
	AsksUserText    string `json:"asks_user_text,omitempty"`
	GoesOn          bool   `json:"goes_on,omitempty"`
	IsNoteworthy    bool   `json:"is_noteworthy,omitempty"`
	SummarizesUUID  string `json:"summarizes_uuid,omitempty"`
	Summary         string `json:"summary,omitempty"`
	Headline        string `json:"headline,omitempty"`
}

func (p *claudeDesktopPostTurn) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = claudeDesktopPostTurn{}
		return nil
	}
	var w struct {
		Title          string          `json:"title"`
		Description    string          `json:"description"`
		StatusCategory string          `json:"status_category"`
		StatusDetail   string          `json:"status_detail"`
		RecentAction   string          `json:"recent_action"`
		NeedsAction    json.RawMessage `json:"needs_action"`
		AsksUser       json.RawMessage `json:"asks_user"`
		GoesOn         json.RawMessage `json:"goes_on"`
		IsNoteworthy   json.RawMessage `json:"is_noteworthy"`
		SummarizesUUID string          `json:"summarizes_uuid"`
		Summary        string          `json:"summary"`
		Headline       string          `json:"headline"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	needsAction, needsText := parseFlexBoolAndText(w.NeedsAction)
	asksUser, asksText := parseFlexBoolAndText(w.AsksUser)
	goesOn, _ := parseFlexBoolAndText(w.GoesOn)
	noteworthy, _ := parseFlexBoolAndText(w.IsNoteworthy)
	*p = claudeDesktopPostTurn{
		Title:           strings.TrimSpace(w.Title),
		Description:     strings.TrimSpace(w.Description),
		StatusCategory:  strings.TrimSpace(w.StatusCategory),
		StatusDetail:    strings.TrimSpace(w.StatusDetail),
		RecentAction:    strings.TrimSpace(w.RecentAction),
		NeedsAction:     needsAction,
		NeedsActionText: needsText,
		AsksUser:        asksUser,
		AsksUserText:    asksText,
		GoesOn:          goesOn,
		IsNoteworthy:    noteworthy,
		SummarizesUUID:  strings.TrimSpace(w.SummarizesUUID),
		Summary:         strings.TrimSpace(w.Summary),
		Headline:        strings.TrimSpace(w.Headline),
	}
	return nil
}

type claudeDesktopTurnWrapUp struct {
	Description string `json:"description,omitempty"`
	NeedsUser   bool   `json:"needsUser,omitempty"`
	AsksUser    bool   `json:"asksUser,omitempty"`
}

func (u *claudeDesktopTurnWrapUp) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*u = claudeDesktopTurnWrapUp{}
		return nil
	}
	var w struct {
		Description  string          `json:"description"`
		NeedsUser    json.RawMessage `json:"needsUser"`
		NeedsUserSnk json.RawMessage `json:"needs_user"`
		AsksUser     json.RawMessage `json:"asksUser"`
		AsksUserSnk  json.RawMessage `json:"asks_user"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	nu1, _ := parseFlexBoolAndText(w.NeedsUser)
	nu2, _ := parseFlexBoolAndText(w.NeedsUserSnk)
	au1, _ := parseFlexBoolAndText(w.AsksUser)
	au2, _ := parseFlexBoolAndText(w.AsksUserSnk)
	*u = claudeDesktopTurnWrapUp{
		Description: strings.TrimSpace(w.Description),
		NeedsUser:   nu1 || nu2,
		AsksUser:    au1 || au2,
	}
	return nil
}

type claudeDesktopStandingAsk struct {
	At   int64  `json:"at,omitempty"`
	Text string `json:"text,omitempty"`
	ID   string `json:"id,omitempty"`
}

func (a *claudeDesktopStandingAsk) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*a = claudeDesktopStandingAsk{}
		return nil
	}
	var w struct {
		At   json.RawMessage `json:"at"`
		Text string          `json:"text"`
		ID   string          `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	*a = claudeDesktopStandingAsk{
		At:   parseFlexTimeMs(w.At),
		Text: strings.TrimSpace(w.Text),
		ID:   strings.TrimSpace(w.ID),
	}
	return nil
}

type claudeDesktopWorktree struct {
	Path       string `json:"path,omitempty"`
	Branch     string `json:"branch,omitempty"`
	RepoRoot   string `json:"repoRoot,omitempty"`
	BaseBranch string `json:"baseBranch,omitempty"`
	SessionID  string `json:"sessionId,omitempty"`
}

type claudeDesktopSession struct {
	LocalID                      string                   `json:"localId"`
	CLISessionID                 string                   `json:"cliSessionId"`
	Cwd                          string                   `json:"cwd"`
	OriginCwd                    string                   `json:"originCwd"`
	Title                        string                   `json:"title"`
	Model                        string                   `json:"model"`
	Effort                       string                   `json:"effort"`
	PermissionMode               string                   `json:"permissionMode"`
	IsArchived                   bool                     `json:"isArchived"`
	Entrypoint                   string                   `json:"entrypoint"`
	CreatedAt                    int64                    `json:"createdAt"`
	TurnOpenAt                   int64                    `json:"turnOpenAt"`
	LastActivityAt               int64                    `json:"lastActivityAt"`
	LastFocusedAt                int64                    `json:"lastFocusedAt"`
	LastTurnEdgeAt               int64                    `json:"lastTurnEdgeAt"`
	LatestUserFrameAt            int64                    `json:"latestUserFrameAt"`
	PostTurnSummary              claudeDesktopPostTurn    `json:"postTurnSummary"`
	PostTurnSummaryFor           string                   `json:"postTurnSummaryFor,omitempty"`
	TurnWrapUp                   claudeDesktopTurnWrapUp  `json:"turnWrapUp,omitempty"`
	StandingAsk                  claudeDesktopStandingAsk `json:"standingAsk,omitempty"`
	TaskSummary                  string                   `json:"taskSummary,omitempty"`
	StoppedUntilPersonSends      bool                     `json:"stoppedUntilPersonSends,omitempty"`
	InterruptedAtPermissionsCard bool                     `json:"interruptedAtPermissionsCard"`
	InterruptedAwaitingPerson    bool                     `json:"interruptedAwaitingPerson"`
	WaitingInput                 bool                     `json:"waitingInput"`
	WaitingMessage               string                   `json:"waitingMessage"`
	LimitHeld                    bool                     `json:"limitHeld"`
	WorktreePath                 string                   `json:"worktreePath,omitempty"`
	WorktreeBranch               string                   `json:"worktreeBranch,omitempty"`
	WorktreeRepo                 string                   `json:"worktreeRepo,omitempty"`
}

func (m *claudeDesktopSession) needsUserInput() bool {
	if m == nil {
		return false
	}
	cat := strings.ToLower(strings.TrimSpace(m.PostTurnSummary.StatusCategory))
	return cat == "blocked" || cat == "need_input" || cat == "needs_input" || cat == "failed" ||
		m.PostTurnSummary.NeedsAction || m.PostTurnSummary.AsksUser ||
		m.TurnWrapUp.NeedsUser || m.TurnWrapUp.AsksUser ||
		m.StandingAsk.Text != "" ||
		m.StoppedUntilPersonSends || m.InterruptedAwaitingPerson
}

func (m *claudeDesktopSession) summaryHeadline() string {
	if m == nil {
		return ""
	}
	return firstOf(
		m.StandingAsk.Text,
		m.PostTurnSummary.NeedsActionText,
		m.PostTurnSummary.AsksUserText,
		m.PostTurnSummary.Headline,
		m.PostTurnSummary.StatusDetail,
		m.PostTurnSummary.Title,
		m.PostTurnSummary.Description,
		m.TurnWrapUp.Description,
		m.PostTurnSummary.RecentAction,
		m.PostTurnSummary.Summary,
		m.TaskSummary,
	)
}

func (m *claudeDesktopSession) summaryMessage() string {
	if m == nil {
		return ""
	}
	return firstOf(m.WaitingMessage, m.summaryHeadline())
}

type claudeDesktopSnapshot struct {
	byCLI   map[string]*claudeDesktopSession
	byLocal map[string]*claudeDesktopSession
	all     []*claudeDesktopSession
}

var claudeDeskCache = struct {
	sync.Mutex
	baseDir string
	stamp   string
	snap    *claudeDesktopSnapshot
}{}

func claudeDesktopBaseDir() string {
	return filepath.Join(homeDir(), "Library", "Application Support", "Claude")
}

func claudeDesktopRawID(id string) string {
	s := strings.TrimSpace(id)
	if strings.HasPrefix(s, "claude:") {
		return strings.TrimPrefix(s, "claude:")
	}
	return s
}

func claudeDesktopSkipDir(name string) bool {
	switch name {
	case "", "skills-plugin", "rpm", "waiting-input", "limit-held":
		return true
	}
	return strings.HasPrefix(name, ".")
}

func claudeDesktopCollectFiles(baseDir string) (sessionFiles []struct{ path, entrypoint string }, waitDirs, limitDirs []string, stamp string) {
	var b strings.Builder
	addStat := func(p string, info os.FileInfo) {
		b.WriteString(p)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(info.Size(), 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
		b.WriteByte('\n')
	}
	checkMarkerDir := func(dir string, dest *[]string) {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return
		}
		*dest = append(*dest, dir)
		addStat(dir, info)
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if fi, err := e.Info(); err == nil {
				addStat(filepath.Join(dir, e.Name()), fi)
			}
		}
	}

	checkMarkerDir(filepath.Join(baseDir, "waiting-input"), &waitDirs)
	checkMarkerDir(filepath.Join(baseDir, "limit-held"), &limitDirs)
	wtPath := filepath.Join(baseDir, "git-worktrees.json")
	if fi, err := os.Stat(wtPath); err == nil && !fi.IsDir() {
		addStat(wtPath, fi)
	}

	roots := []struct {
		rel        string
		entrypoint string
	}{
		{"claude-code-sessions", "claude-desktop"},
		{"local-agent-mode-sessions", "local-agent"},
	}
	for _, root := range roots {
		rdir := filepath.Join(baseDir, root.rel)
		rinfo, err := os.Stat(rdir)
		if err != nil || !rinfo.IsDir() {
			continue
		}
		addStat(rdir, rinfo)
		checkMarkerDir(filepath.Join(rdir, "waiting-input"), &waitDirs)
		checkMarkerDir(filepath.Join(rdir, "limit-held"), &limitDirs)

		orgs, err := os.ReadDir(rdir)
		if err != nil {
			continue
		}
		for _, org := range orgs {
			if !org.IsDir() || claudeDesktopSkipDir(org.Name()) {
				continue
			}
			orgDir := filepath.Join(rdir, org.Name())
			if fi, err := org.Info(); err == nil {
				addStat(orgDir, fi)
			}
			checkMarkerDir(filepath.Join(orgDir, "waiting-input"), &waitDirs)
			checkMarkerDir(filepath.Join(orgDir, "limit-held"), &limitDirs)

			spaces, err := os.ReadDir(orgDir)
			if err != nil {
				continue
			}
			for _, sp := range spaces {
				if !sp.IsDir() || claudeDesktopSkipDir(sp.Name()) {
					continue
				}
				spDir := filepath.Join(orgDir, sp.Name())
				if fi, err := sp.Info(); err == nil {
					addStat(spDir, fi)
				}
				checkMarkerDir(filepath.Join(spDir, "waiting-input"), &waitDirs)
				checkMarkerDir(filepath.Join(spDir, "limit-held"), &limitDirs)

				files, err := os.ReadDir(spDir)
				if err != nil {
					continue
				}
				for _, f := range files {
					name := f.Name()
					if f.IsDir() || !strings.HasPrefix(name, "local_") || !strings.HasSuffix(name, ".json") {
						continue
					}
					fp := filepath.Join(spDir, name)
					if fi, err := f.Info(); err == nil {
						addStat(fp, fi)
					}
					sessionFiles = append(sessionFiles, struct{ path, entrypoint string }{fp, root.entrypoint})
				}
			}
		}
	}
	return sessionFiles, waitDirs, limitDirs, b.String()
}

func parseFlexTimeMs(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 0 && n < 1e12 {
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

// parseFlexBoolAndText handles JSON bool, string, or object flags without dropping sessions.
func parseFlexBoolAndText(raw json.RawMessage) (bool, string) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "false" || s == `""` || s == "{}" || s == "[]" || s == "0" {
		return false, ""
	}
	if s == "true" {
		return true, ""
	}
	var txt string
	if json.Unmarshal(raw, &txt) == nil {
		txt = strings.TrimSpace(txt)
		switch strings.ToLower(txt) {
		case "", "false", "none", "no", "null", "n/a", "0":
			return false, ""
		case "true", "yes":
			return true, ""
		default:
			return true, txt
		}
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && len(obj) > 0 {
		msg := firstOf(str(obj["message"]), str(obj["text"]), str(obj["reason"]), str(obj["summary"]), str(obj["detail"]), str(obj["toolName"]), str(obj["tool_name"]))
		return true, strings.TrimSpace(msg)
	}
	return false, ""
}

func parseFlexBoolOrMsg(raw json.RawMessage) (bool, string) {
	return parseFlexBoolAndText(raw)
}

func parseFlexText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var txt string
	if json.Unmarshal(raw, &txt) == nil {
		return strings.TrimSpace(txt)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(firstOf(str(obj["summary"]), str(obj["description"]), str(obj["text"]), str(obj["title"]), str(obj["headline"])))
	}
	return ""
}

type claudeDesktopWorktreeIndex struct {
	bySession map[string]claudeDesktopWorktree
	byPath    map[string]claudeDesktopWorktree
}

func cleanDesktopPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func (idx *claudeDesktopWorktreeIndex) add(wt claudeDesktopWorktree, keys ...string) {
	wt.Path = cleanDesktopPath(wt.Path)
	wt.RepoRoot = cleanDesktopPath(wt.RepoRoot)
	wt.Branch = strings.TrimSpace(wt.Branch)
	wt.BaseBranch = strings.TrimSpace(wt.BaseBranch)
	wt.SessionID = strings.TrimSpace(wt.SessionID)
	if wt.Path == "" && wt.Branch == "" {
		return
	}
	merge := func(prev, next claudeDesktopWorktree) claudeDesktopWorktree {
		if next.Path != "" {
			prev.Path = next.Path
		}
		if next.Branch != "" {
			prev.Branch = next.Branch
		}
		if next.RepoRoot != "" {
			prev.RepoRoot = next.RepoRoot
		}
		if next.BaseBranch != "" {
			prev.BaseBranch = next.BaseBranch
		}
		if next.SessionID != "" {
			prev.SessionID = next.SessionID
		}
		return prev
	}
	if wt.Path != "" {
		idx.byPath[wt.Path] = merge(idx.byPath[wt.Path], wt)
	}
	if wt.SessionID != "" {
		idx.bySession[wt.SessionID] = merge(idx.bySession[wt.SessionID], wt)
	}
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k != "" {
			idx.bySession[k] = merge(idx.bySession[k], wt)
		}
	}
}

func (idx claudeDesktopWorktreeIndex) lookup(m *claudeDesktopSession) (claudeDesktopWorktree, bool) {
	if m == nil {
		return claudeDesktopWorktree{}, false
	}
	for _, id := range []string{m.LocalID, m.CLISessionID} {
		if id != "" {
			if wt, ok := idx.bySession[id]; ok {
				return wt, true
			}
		}
	}
	for _, p := range []string{cleanDesktopPath(m.Cwd), cleanDesktopPath(m.OriginCwd)} {
		if p != "" {
			if wt, ok := idx.byPath[p]; ok {
				return wt, true
			}
		}
	}
	return claudeDesktopWorktree{}, false
}

// parseClaudeDesktopWorktrees extracts session/path worktree metadata from Desktop's git-worktrees.json.
func parseClaudeDesktopWorktrees(data []byte) claudeDesktopWorktreeIndex {
	idx := claudeDesktopWorktreeIndex{
		bySession: map[string]claudeDesktopWorktree{},
		byPath:    map[string]claudeDesktopWorktree{},
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return idx
	}
	var root any
	if json.Unmarshal(data, &root) != nil {
		return idx
	}
	var walk func(v any, keyHint, parentKey string, depth int)
	walk = func(v any, keyHint, parentKey string, depth int) {
		if depth > 6 || v == nil {
			return
		}
		switch x := v.(type) {
		case []any:
			for _, item := range x {
				walk(item, "", parentKey, depth+1)
			}
		case map[string]any:
			if keyHint == "roots" {
				for k, rv := range x {
					if repo, ok := rv.(string); ok && filepath.IsAbs(k) {
						idx.add(claudeDesktopWorktree{Path: k, RepoRoot: repo})
					} else {
						walk(rv, k, keyHint, depth+1)
					}
				}
				return
			}
			wtPath := firstOf(str(x["worktreePath"]), str(x["worktree_path"]), str(x["path"]), str(x["dir"]), str(x["cwd"]))
			branch := firstOf(str(x["branch"]), str(x["branchName"]), str(x["branch_name"]), str(x["gitBranch"]), str(x["headBranch"]))
			repo := firstOf(str(x["repoPath"]), str(x["repo_path"]), str(x["repoRoot"]), str(x["repo_root"]), str(x["originCwd"]), str(x["rootPath"]), str(x["sourceRepo"]))
			baseBranch := firstOf(str(x["baseBranch"]), str(x["base_branch"]), str(x["originBranch"]))
			sessID := firstOf(str(x["sessionId"]), str(x["session_id"]), str(x["cliSessionId"]), str(x["localId"]))
			if wtPath == "" && filepath.IsAbs(keyHint) && (branch != "" || repo != "" || sessID != "") {
				wtPath = keyHint
			}
			if sessID == "" && keyHint != "" && !filepath.IsAbs(keyHint) &&
				(strings.HasPrefix(keyHint, "local_") || parentKey == "sessions" || parentKey == "bySession" || parentKey == "sessionWorktrees") {
				sessID = keyHint
			}
			if wtPath != "" || branch != "" {
				var extraKeys []string
				if ids, ok := x["sessionIds"].([]any); ok {
					for _, rawID := range ids {
						if s := strings.TrimSpace(str(rawID)); s != "" {
							extraKeys = append(extraKeys, s)
						}
					}
				}
				idx.add(claudeDesktopWorktree{
					Path: wtPath, Branch: branch, RepoRoot: repo, BaseBranch: baseBranch, SessionID: sessID,
				}, extraKeys...)
			}
			for k, child := range x {
				switch child.(type) {
				case map[string]any, []any:
					walk(child, k, keyHint, depth+1)
				}
			}
		}
	}
	walk(root, "", "", 0)
	return idx
}

func loadClaudeDesktopWorktrees(baseDir string) claudeDesktopWorktreeIndex {
	b, err := os.ReadFile(filepath.Join(baseDir, "git-worktrees.json"))
	if err != nil || len(b) == 0 {
		return claudeDesktopWorktreeIndex{
			bySession: map[string]claudeDesktopWorktree{},
			byPath:    map[string]claudeDesktopWorktree{},
		}
	}
	return parseClaudeDesktopWorktrees(b)
}

func parseClaudeDesktopFile(path, entrypoint string) *claudeDesktopSession {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var raw struct {
		SessionID                    string          `json:"sessionId"`
		CLISessionID                 string          `json:"cliSessionId"`
		Cwd                          string          `json:"cwd"`
		OriginCwd                    string          `json:"originCwd"`
		FolderPlace                  json.RawMessage `json:"folderPlace"`
		Title                        string          `json:"title"`
		Model                        string          `json:"model"`
		Effort                       string          `json:"effort"`
		PermissionMode               string          `json:"permissionMode"`
		IsArchived                   bool            `json:"isArchived"`
		CreatedAt                    json.RawMessage `json:"createdAt"`
		TurnOpenAt                   json.RawMessage `json:"turnOpenAt"`
		LastActivityAt               json.RawMessage `json:"lastActivityAt"`
		LastFocusedAt                json.RawMessage `json:"lastFocusedAt"`
		LastTurnEdgeAt               json.RawMessage `json:"lastTurnEdgeAt"`
		LatestUserFrameAt            json.RawMessage `json:"latestUserFrameAt"`
		PostTurnSummary              json.RawMessage `json:"postTurnSummary"`
		PostTurnSummaryFor           string          `json:"postTurnSummaryFor"`
		TurnWrapUp                   json.RawMessage `json:"turnWrapUp"`
		StandingAsk                  json.RawMessage `json:"standingAsk"`
		TaskSummary                  json.RawMessage `json:"taskSummary"`
		StoppedUntilPersonSends      json.RawMessage `json:"stoppedUntilPersonSends"`
		InterruptedAtPermissionsCard json.RawMessage `json:"interruptedAtPermissionsCard"`
		InterruptedAwaitingPerson    json.RawMessage `json:"interruptedAwaitingPerson"`
		WorktreePath                 string          `json:"worktreePath"`
		WorktreeBranch               string          `json:"worktreeBranch"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	localID := strings.TrimSpace(raw.SessionID)
	if localID == "" {
		localID = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	cliID := strings.TrimSpace(raw.CLISessionID)
	if localID == "" && cliID == "" {
		return nil
	}
	var pts claudeDesktopPostTurn
	_ = json.Unmarshal(raw.PostTurnSummary, &pts)
	var wrap claudeDesktopTurnWrapUp
	_ = json.Unmarshal(raw.TurnWrapUp, &wrap)
	var ask claudeDesktopStandingAsk
	_ = json.Unmarshal(raw.StandingAsk, &ask)

	cwd := strings.TrimSpace(raw.Cwd)
	if cwd == "" && len(raw.FolderPlace) > 0 {
		var fp struct {
			Cwd      string `json:"cwd"`
			RealPath string `json:"realPath"`
		}
		if json.Unmarshal(raw.FolderPlace, &fp) == nil {
			cwd = strings.TrimSpace(firstOf(fp.Cwd, fp.RealPath))
		}
	}
	permCard, permMsg := parseFlexBoolAndText(raw.InterruptedAtPermissionsCard)
	awaitPerson, awaitMsg := parseFlexBoolAndText(raw.InterruptedAwaitingPerson)
	stoppedUntil, stoppedMsg := parseFlexBoolAndText(raw.StoppedUntilPersonSends)
	return &claudeDesktopSession{
		LocalID:                      localID,
		CLISessionID:                 cliID,
		Cwd:                          cwd,
		OriginCwd:                    strings.TrimSpace(raw.OriginCwd),
		Title:                        strings.TrimSpace(raw.Title),
		Model:                        strings.TrimSpace(raw.Model),
		Effort:                       strings.TrimSpace(raw.Effort),
		PermissionMode:               strings.TrimSpace(raw.PermissionMode),
		IsArchived:                   raw.IsArchived,
		Entrypoint:                   entrypoint,
		CreatedAt:                    parseFlexTimeMs(raw.CreatedAt),
		TurnOpenAt:                   parseFlexTimeMs(raw.TurnOpenAt),
		LastActivityAt:               parseFlexTimeMs(raw.LastActivityAt),
		LastFocusedAt:                parseFlexTimeMs(raw.LastFocusedAt),
		LastTurnEdgeAt:               parseFlexTimeMs(raw.LastTurnEdgeAt),
		LatestUserFrameAt:            parseFlexTimeMs(raw.LatestUserFrameAt),
		PostTurnSummary:              pts,
		PostTurnSummaryFor:           strings.TrimSpace(raw.PostTurnSummaryFor),
		TurnWrapUp:                   wrap,
		StandingAsk:                  ask,
		TaskSummary:                  parseFlexText(raw.TaskSummary),
		StoppedUntilPersonSends:      stoppedUntil,
		InterruptedAtPermissionsCard: permCard,
		InterruptedAwaitingPerson:    awaitPerson,
		WaitingMessage:               firstOf(permMsg, awaitMsg, stoppedMsg),
		WorktreePath:                 cleanDesktopPath(raw.WorktreePath),
		WorktreeBranch:               strings.TrimSpace(raw.WorktreeBranch),
	}
}

func readClaudeDesktopMarkers(dirs []string) map[string]string {
	out := map[string]string{}
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			msg := ""
			var ids []string
			if stem != "" {
				ids = append(ids, stem)
			}
			if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil && len(b) > 0 && len(b) < 64<<10 {
				var obj map[string]any
				if json.Unmarshal(b, &obj) == nil {
					for _, k := range []string{"cliSessionId", "sessionId", "localId", "id"} {
						if v := strings.TrimSpace(str(obj[k])); v != "" {
							ids = append(ids, v)
						}
					}
					msg = strings.TrimSpace(firstOf(str(obj["message"]), str(obj["prompt"]), str(obj["reason"]), str(obj["toolName"]), str(obj["tool_name"])))
				}
			}
			for _, id := range ids {
				if _, exists := out[id]; !exists || msg != "" {
					out[id] = msg
				}
			}
		}
	}
	return out
}

func loadClaudeDesktopSnapshot() *claudeDesktopSnapshot {
	baseDir := claudeDesktopBaseDir()
	sessionFiles, waitDirs, limitDirs, stamp := claudeDesktopCollectFiles(baseDir)

	claudeDeskCache.Lock()
	if claudeDeskCache.snap != nil && claudeDeskCache.baseDir == baseDir && claudeDeskCache.stamp == stamp {
		snap := claudeDeskCache.snap
		claudeDeskCache.Unlock()
		return snap
	}
	claudeDeskCache.Unlock()

	snap := &claudeDesktopSnapshot{
		byCLI:   map[string]*claudeDesktopSession{},
		byLocal: map[string]*claudeDesktopSession{},
	}
	waiting := readClaudeDesktopMarkers(waitDirs)
	limited := readClaudeDesktopMarkers(limitDirs)
	worktrees := loadClaudeDesktopWorktrees(baseDir)

	for _, sf := range sessionFiles {
		m := parseClaudeDesktopFile(sf.path, sf.entrypoint)
		if m == nil {
			continue
		}
		if wt, ok := worktrees.lookup(m); ok {
			if m.WorktreePath == "" {
				m.WorktreePath = wt.Path
			}
			if m.WorktreeBranch == "" {
				m.WorktreeBranch = wt.Branch
			}
			if m.WorktreeRepo == "" {
				m.WorktreeRepo = wt.RepoRoot
			}
			if m.Cwd == "" && wt.Path != "" {
				m.Cwd = wt.Path
			}
			if m.OriginCwd == "" && wt.RepoRoot != "" {
				m.OriginCwd = wt.RepoRoot
			}
		}
		if msg, ok := waiting[m.CLISessionID]; ok {
			m.WaitingInput = true
			if m.WaitingMessage == "" {
				m.WaitingMessage = msg
			}
		}
		if msg, ok := waiting[m.LocalID]; ok {
			m.WaitingInput = true
			if m.WaitingMessage == "" {
				m.WaitingMessage = msg
			}
		}
		if _, ok := limited[m.CLISessionID]; ok {
			m.LimitHeld = true
		}
		if _, ok := limited[m.LocalID]; ok {
			m.LimitHeld = true
		}
		if m.CLISessionID != "" {
			if prev := snap.byCLI[m.CLISessionID]; prev == nil || m.LastActivityAt > prev.LastActivityAt {
				snap.byCLI[m.CLISessionID] = m
			}
		}
		if m.LocalID != "" {
			if prev := snap.byLocal[m.LocalID]; prev == nil || m.LastActivityAt > prev.LastActivityAt {
				snap.byLocal[m.LocalID] = m
			}
		}
		snap.all = append(snap.all, m)
	}
	sort.SliceStable(snap.all, func(i, j int) bool { return snap.all[i].LastActivityAt > snap.all[j].LastActivityAt })

	claudeDeskCache.Lock()
	claudeDeskCache.baseDir = baseDir
	claudeDeskCache.stamp = stamp
	claudeDeskCache.snap = snap
	claudeDeskCache.Unlock()
	return snap
}

func cloneClaudeDesktopSession(m *claudeDesktopSession) *claudeDesktopSession {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func claudeDesktopMeta(rawID string) *claudeDesktopSession {
	raw := claudeDesktopRawID(rawID)
	if raw == "" {
		return nil
	}
	snap := loadClaudeDesktopSnapshot()
	if m := snap.byCLI[raw]; m != nil {
		return cloneClaudeDesktopSession(m)
	}
	if m := snap.byLocal[raw]; m != nil {
		return cloneClaudeDesktopSession(m)
	}
	return nil
}

func claudeDesktopAll() []*claudeDesktopSession {
	snap := loadClaudeDesktopSnapshot()
	out := make([]*claudeDesktopSession, 0, len(snap.all))
	for _, m := range snap.all {
		out = append(out, cloneClaudeDesktopSession(m))
	}
	return out
}

// isClaudeDesktopSession reports whether sessionID belongs to Claude Desktop or local-agent mode.
func isClaudeDesktopSession(sessionID string) bool {
	s := strings.TrimSpace(sessionID)
	if s == "" {
		return false
	}
	if strings.Contains(s, ":") && !strings.HasPrefix(s, "claude:") {
		return false
	}
	if store != nil {
		if sess := sessionFor(s); sess != nil && (sess.Entrypoint == "claude-desktop" || sess.Entrypoint == "local-agent") {
			return true
		}
	}
	return claudeDesktopMeta(s) != nil
}

func normalizeClaudePermissionMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case "default", "manual":
		return "manual"
	case "acceptEdits", "auto", "bypassPermissions", "dontAsk", "plan":
		return strings.TrimSpace(mode)
	default:
		return ""
	}
}

func firstOfInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func claudeDesktopUpsertNoop(prev *Session, u UpsertInput) bool {
	if prev == nil {
		return false
	}
	if u.HasCwd && prev.Cwd != u.Cwd {
		return false
	}
	if u.HasEntrypoint && prev.Entrypoint != u.Entrypoint {
		return false
	}
	if u.HasModel && prev.Model != u.Model {
		return false
	}
	if u.HasBranch && prev.Branch != u.Branch {
		return false
	}
	if u.HasMode && prev.Mode != u.Mode {
		return false
	}
	if u.HasTitle && prev.Title != stripHeadingMark(u.Title) {
		return false
	}
	if u.HasMessage && prev.LastMessage != u.Message {
		return false
	}
	if u.LastActivityAtOverride != prev.LastActivityAt {
		return false
	}
	if u.HasState && prev.State != u.State {
		return false
	}
	if u.HasPerm && prev.PermissionMessage != u.PermissionMessage {
		return false
	}
	return true
}

// syncClaudeDesktopSessions enriches Store sessions with Claude Desktop metadata and live waiting state.
func syncClaudeDesktopSessions(st *Store) {
	if st == nil {
		return
	}
	now := time.Now()
	for _, m := range claudeDesktopAll() {
		if m.IsArchived {
			continue
		}
		rawID := firstOf(m.CLISessionID, m.LocalID)
		if rawID == "" {
			continue
		}
		fullID := sid(ToolClaude, rawID)
		prev := st.Get(fullID)
		act := firstOfInt64(m.LastActivityAt, m.LastTurnEdgeAt, m.LatestUserFrameAt, m.TurnOpenAt, m.CreatedAt)
		waitingPerm := m.WaitingInput || m.InterruptedAtPermissionsCard
		blocked := m.needsUserInput()
		if prev == nil {
			// Only synthesize brand-new Store entries for recent or actively waiting Desktop sessions.
			if m.CLISessionID == "" && !waitingPerm && !blocked {
				continue
			}
			if !waitingPerm && !blocked && (act == 0 || now.Sub(time.UnixMilli(act)) > 24*time.Hour) {
				continue
			}
		}

		ep := firstOf(m.Entrypoint, "claude-desktop")
		mode := normalizeClaudePermissionMode(m.PermissionMode)
		title := cleanTitle(firstOf(m.Title, m.PostTurnSummary.Title, m.TaskSummary))
		cwd := firstOf(m.Cwd, m.WorktreePath, m.OriginCwd)
		u := UpsertInput{
			Tool:          ToolClaude,
			SessionID:     rawID,
			Cwd:           cwd,
			HasCwd:        cwd != "",
			Entrypoint:    ep,
			HasEntrypoint: true,
		}
		if m.Model != "" {
			u.Model, u.HasModel = m.Model, true
		}
		if m.WorktreeBranch != "" {
			u.Branch, u.HasBranch = m.WorktreeBranch, true
		}
		if mode != "" {
			u.Mode, u.HasMode = mode, true
		}
		if title != "" && (prev == nil || prev.Title == "" || prev.Entrypoint == "claude-desktop" || prev.Entrypoint == "local-agent") {
			u.Title, u.HasTitle = title, true
		}
		if summary := m.summaryMessage(); summary != "" && (prev == nil || prev.LastMessage == "" || prev.Entrypoint == "claude-desktop" || prev.Entrypoint == "local-agent") {
			u.Message, u.HasMessage = summary, true
		}
		permMsg := firstOf(m.summaryMessage(), "Claude Desktop is waiting for approval.")
		if prev != nil {
			if prev.LastActivityAt >= act {
				u.LastActivityAtOverride = prev.LastActivityAt
			} else if act > 0 {
				u.LastActivityAtOverride = act
			}
			if waitingPerm {
				if prev.State != StateAwaitingPermission || prev.PermissionMessage != permMsg {
					u.State, u.HasState = StateAwaitingPermission, true
					u.PermissionMessage, u.HasPerm = permMsg, true
				}
			} else if prev.State == StateAwaitingPermission {
				if blocked || (act > 0 && now.Sub(time.UnixMilli(act)) < idleAfter) {
					u.State, u.HasState = StateAwaitingInput, true
				} else {
					u.State, u.HasState = StateIdle, true
				}
				u.PermissionMessage, u.HasPerm = "", true
			} else if blocked && prev.State == StateRunning {
				u.State, u.HasState = StateAwaitingInput, true
			}
			if claudeDesktopUpsertNoop(prev, u) {
				continue
			}
		} else {
			if act > 0 {
				u.LastActivityAtOverride = act
			}
			switch {
			case waitingPerm:
				u.State, u.HasState = StateAwaitingPermission, true
				u.PermissionMessage, u.HasPerm = permMsg, true
			case blocked:
				u.State, u.HasState = StateAwaitingInput, true
			case m.TurnOpenAt > 0 && m.TurnOpenAt >= m.LastActivityAt && now.Sub(time.UnixMilli(m.TurnOpenAt)) < idleAfter:
				u.State, u.HasState = StateRunning, true
			case act > 0 && now.Sub(time.UnixMilli(act)) < idleAfter:
				u.State, u.HasState = StateAwaitingInput, true
			default:
				u.State, u.HasState = StateIdle, true
			}
		}
		st.Upsert(u)
	}
}
