package main

import (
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
	StatusCategory string `json:"status_category"`
	StatusDetail   string `json:"status_detail"`
	NeedsAction    bool   `json:"needs_action"`
	Summary        string `json:"summary"`
	Headline       string `json:"headline"`
}

type claudeDesktopSession struct {
	LocalID                      string                `json:"localId"`
	CLISessionID                 string                `json:"cliSessionId"`
	Cwd                          string                `json:"cwd"`
	OriginCwd                    string                `json:"originCwd"`
	Title                        string                `json:"title"`
	Model                        string                `json:"model"`
	Effort                       string                `json:"effort"`
	PermissionMode               string                `json:"permissionMode"`
	IsArchived                   bool                  `json:"isArchived"`
	Entrypoint                   string                `json:"entrypoint"`
	CreatedAt                    int64                 `json:"createdAt"`
	TurnOpenAt                   int64                 `json:"turnOpenAt"`
	LastActivityAt               int64                 `json:"lastActivityAt"`
	LastFocusedAt                int64                 `json:"lastFocusedAt"`
	LastTurnEdgeAt               int64                 `json:"lastTurnEdgeAt"`
	LatestUserFrameAt            int64                 `json:"latestUserFrameAt"`
	PostTurnSummary              claudeDesktopPostTurn `json:"postTurnSummary"`
	InterruptedAtPermissionsCard bool                  `json:"interruptedAtPermissionsCard"`
	InterruptedAwaitingPerson    bool                  `json:"interruptedAwaitingPerson"`
	WaitingInput                 bool                  `json:"waitingInput"`
	WaitingMessage               string                `json:"waitingMessage"`
	LimitHeld                    bool                  `json:"limitHeld"`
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

func parseFlexBoolOrMsg(raw json.RawMessage) (bool, string) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "false" || s == `""` || s == "{}" || s == "[]" {
		return false, ""
	}
	if s == "true" {
		return true, ""
	}
	var txt string
	if json.Unmarshal(raw, &txt) == nil {
		txt = strings.TrimSpace(txt)
		return txt != "", txt
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil && len(obj) > 0 {
		msg := firstOf(str(obj["message"]), str(obj["reason"]), str(obj["summary"]), str(obj["toolName"]), str(obj["tool_name"]))
		return true, strings.TrimSpace(msg)
	}
	return false, ""
}

func parseClaudeDesktopFile(path, entrypoint string) *claudeDesktopSession {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var raw struct {
		SessionID                    string                `json:"sessionId"`
		CLISessionID                 string                `json:"cliSessionId"`
		Cwd                          string                `json:"cwd"`
		OriginCwd                    string                `json:"originCwd"`
		Title                        string                `json:"title"`
		Model                        string                `json:"model"`
		Effort                       string                `json:"effort"`
		PermissionMode               string                `json:"permissionMode"`
		IsArchived                   bool                  `json:"isArchived"`
		CreatedAt                    json.RawMessage       `json:"createdAt"`
		TurnOpenAt                   json.RawMessage       `json:"turnOpenAt"`
		LastActivityAt               json.RawMessage       `json:"lastActivityAt"`
		LastFocusedAt                json.RawMessage       `json:"lastFocusedAt"`
		LastTurnEdgeAt               json.RawMessage       `json:"lastTurnEdgeAt"`
		LatestUserFrameAt            json.RawMessage       `json:"latestUserFrameAt"`
		PostTurnSummary              claudeDesktopPostTurn `json:"postTurnSummary"`
		InterruptedAtPermissionsCard json.RawMessage       `json:"interruptedAtPermissionsCard"`
		InterruptedAwaitingPerson    json.RawMessage       `json:"interruptedAwaitingPerson"`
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
	permCard, permMsg := parseFlexBoolOrMsg(raw.InterruptedAtPermissionsCard)
	awaitPerson, awaitMsg := parseFlexBoolOrMsg(raw.InterruptedAwaitingPerson)
	return &claudeDesktopSession{
		LocalID:                      localID,
		CLISessionID:                 cliID,
		Cwd:                          strings.TrimSpace(raw.Cwd),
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
		PostTurnSummary:              raw.PostTurnSummary,
		InterruptedAtPermissionsCard: permCard,
		InterruptedAwaitingPerson:    awaitPerson,
		WaitingMessage:               firstOf(permMsg, awaitMsg),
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

	for _, sf := range sessionFiles {
		m := parseClaudeDesktopFile(sf.path, sf.entrypoint)
		if m == nil {
			continue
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
	if u.HasMode && prev.Mode != u.Mode {
		return false
	}
	if u.HasTitle && prev.Title != u.Title {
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
		blocked := strings.EqualFold(m.PostTurnSummary.StatusCategory, "blocked") || m.PostTurnSummary.NeedsAction || m.InterruptedAwaitingPerson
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
		title := cleanTitle(m.Title)
		cwd := firstOf(m.Cwd, m.OriginCwd)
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
		if mode != "" {
			u.Mode, u.HasMode = mode, true
		}
		if title != "" && (prev == nil || prev.Title == "" || prev.Entrypoint == "claude-desktop" || prev.Entrypoint == "local-agent") {
			u.Title, u.HasTitle = title, true
		}
		permMsg := firstOf(m.WaitingMessage, m.PostTurnSummary.Headline, m.PostTurnSummary.StatusDetail, m.PostTurnSummary.Summary, "Claude Desktop is waiting for approval.")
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
