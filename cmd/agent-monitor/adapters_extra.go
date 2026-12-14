package main

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	extraScanAge    = 365 * 24 * time.Hour
	extraTickAge    = 7 * 24 * time.Hour
	extraPollEvery  = 10 * time.Second
	extraFileMax    = 4 << 20
	extraTextClip   = 4000
	extraResultClip = 2000

	gooseDBMark = "goose-db#"
	kiroDBMark  = "kiro-db#"
	crushDBMark = "crush-db#"
)

type extraToolCall struct {
	ID     string
	Name   string
	Args   string
	Result string
	Ts     int64
}

type extraMsg struct {
	Role      string // user | assistant
	Text      string
	Ts        int64
	Model     string
	ToolCalls []extraToolCall
}

type extraSession struct {
	Tool           Tool
	SessionID      string
	Cwd            string
	Title          string
	Model          string
	StartedMs      int64
	LastMs         int64
	Tokens         TokenUsage
	TranscriptPath string
	Messages       []extraMsg
	Ended          bool
	Pid            int
}

func isExtraTool(t Tool) bool {
	switch t {
	case ToolGemini, ToolAmp, ToolGoose, ToolQwen, ToolKiro, ToolCrush, ToolGrok, ToolAider, ToolMuse:
		return true
	}
	return false
}

func extraOpenRO(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(1000)&_pragma=query_only(1)")
}

func extraReadCapped(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Size() > extraFileMax {
		return nil, errors.New("file too large")
	}
	return os.ReadFile(path)
}

func parseFlexibleTs(v any) int64 {
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UnixMilli()
		}
		if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
			return t.UnixMilli()
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return hermesEpochMs(f)
		}
	case float64:
		return hermesEpochMs(x)
	case int64:
		if x > 1e12 {
			return x
		}
		if x > 0 {
			return x * 1000
		}
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return hermesEpochMs(f)
		}
	}
	return 0
}

func flattenContent(raw json.RawMessage) string {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content string `json:"content"`
		Data    *struct {
			Text    string `json:"text"`
			Content string `json:"content"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, p := range parts {
			dataText := ""
			if p.Data != nil {
				dataText = firstOf(p.Data.Text, p.Data.Content)
			}
			if t := strings.TrimSpace(firstOf(p.Text, p.Content, dataText)); t != "" {
				out = append(out, t)
			}
		}
		return strings.Join(out, "\n")
	}
	var objMap map[string]any
	if json.Unmarshal(raw, &objMap) == nil {
		return firstOf(str(objMap["text"]), str(objMap["content"]))
	}
	return ""
}

func normalizeExtraRole(r string) string {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "user", "human":
		return "user"
	case "assistant", "model", "gemini", "ai", "bot":
		return "assistant"
	}
	return ""
}

var extraSeen = struct {
	mu sync.Mutex
	m  map[string]string // storeID -> fingerprint
}{m: map[string]string{}}

func upsertExtraSession(s *Store, rec *extraSession) {
	if s == nil || rec == nil || rec.SessionID == "" {
		return
	}
	firstMsg, lastMsg := "", ""
	toolUsage := map[string]int{}
	lastMs := rec.LastMs
	if rec.StartedMs > lastMs {
		lastMs = rec.StartedMs
	}
	for _, m := range rec.Messages {
		if m.Ts > lastMs {
			lastMs = m.Ts
		}
		if m.Model != "" && rec.Model == "" {
			rec.Model = m.Model
		}
		if t := strings.TrimSpace(m.Text); t != "" {
			if m.Role == "user" && firstMsg == "" {
				firstMsg = clipString(t, 400)
			}
			lastMsg = clipString(t, 400)
		}
		for _, tc := range m.ToolCalls {
			if tc.Name != "" {
				toolUsage[tc.Name]++
			}
		}
	}
	if lastMs == 0 {
		lastMs = time.Now().UnixMilli()
	}
	key := sid(rec.Tool, rec.SessionID)
	fp := strconv.Itoa(len(rec.Messages)) + ":" + strconv.FormatInt(lastMs, 10) + ":" + rec.Title + ":" + strconv.Itoa(rec.Pid)
	extraSeen.mu.Lock()
	prev, known := extraSeen.m[key]
	extraSeen.m[key] = fp
	extraSeen.mu.Unlock()
	if known && prev == fp {
		return
	}

	state := ClassifyAge(time.Now().UnixMilli() - lastMs)
	if rec.Ended {
		state = StateCompleted
	} else if rec.Pid > 0 {
		state = StateRunning
	}
	kind := "update"
	if !known {
		kind = "seed"
	}
	tok := rec.Tokens
	in := UpsertInput{
		Tool:                   rec.Tool,
		SessionID:              rec.SessionID,
		Cwd:                    rec.Cwd,
		HasCwd:                 rec.Cwd != "",
		Pid:                    rec.Pid,
		HasPid:                 rec.Pid > 0,
		State:                  state,
		HasState:               true,
		EventKind:              kind,
		EventText:              firstOf(rec.Title, firstMsg),
		LastActivityAtOverride: lastMs,
		StartedAtOverride:      rec.StartedMs,
		TranscriptPath:         rec.TranscriptPath,
		HasTranscript:          rec.TranscriptPath != "",
		Tokens:                 &tok,
		MessageCountSet:        len(rec.Messages),
		HasMessageCount:        true,
	}
	if rec.Model != "" {
		in.Model, in.HasModel = rec.Model, true
	}
	if rec.Title != "" {
		in.Title, in.HasTitle = rec.Title, true
	} else if firstMsg != "" {
		in.Title, in.HasTitle = clipString(strings.SplitN(firstMsg, "\n", 2)[0], 80), true
	}
	if firstMsg != "" {
		in.FirstMessage, in.HasFirst = firstMsg, true
	}
	if lastMsg != "" {
		in.Message, in.HasMessage = lastMsg, true
	}
	if !known && len(toolUsage) > 0 {
		in.ToolUsageDelta = toolUsage
	}
	s.Upsert(in)
}

// ── 1. Gemini CLI (~/.gemini/tmp/<hash>/chats/session-*.json) ──

func parseGeminiSessionFile(path string) (*extraSession, error) {
	return parseGeminiLikeSessionFile(ToolGemini, path)
}

func parseGeminiLikeSessionFile(tool Tool, path string) (*extraSession, error) {
	raw, err := extraReadCapped(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		SessionID   string `json:"sessionId"`
		ID          string `json:"id"`
		Cwd         string `json:"cwd"`
		ProjectRoot string `json:"projectRoot"`
		Title       string `json:"title"`
		StartTime   any    `json:"startTime"`
		LastUpdated any    `json:"lastUpdated"`
		Messages    []struct {
			ID        string          `json:"id"`
			Timestamp any             `json:"timestamp"`
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Model     string          `json:"model"`
			Tokens    *struct {
				Input  int64 `json:"input"`
				Output int64 `json:"output"`
				Cached int64 `json:"cached"`
			} `json:"tokens"`
			ToolCalls []struct {
				ID     string          `json:"id"`
				Name   string          `json:"name"`
				Args   json.RawMessage `json:"args"`
				Result json.RawMessage `json:"result"`
			} `json:"toolCalls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	id := firstOf(doc.SessionID, doc.ID, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	st, _ := os.Stat(path)
	rec := &extraSession{
		Tool:           tool,
		SessionID:      id,
		Cwd:            firstOf(doc.Cwd, doc.ProjectRoot),
		Title:          doc.Title,
		StartedMs:      parseFlexibleTs(doc.StartTime),
		LastMs:         parseFlexibleTs(doc.LastUpdated),
		TranscriptPath: path,
	}
	if rec.LastMs == 0 && st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	for _, m := range doc.Messages {
		role := normalizeExtraRole(firstOf(m.Type, m.Role))
		if role == "" {
			continue
		}
		ts := parseFlexibleTs(m.Timestamp)
		if m.Tokens != nil {
			rec.Tokens.Input += m.Tokens.Input
			rec.Tokens.Output += m.Tokens.Output
			rec.Tokens.CacheRead += m.Tokens.Cached
		}
		var tcs []extraToolCall
		for _, tc := range m.ToolCalls {
			tcs = append(tcs, extraToolCall{
				ID:     tc.ID,
				Name:   tc.Name,
				Args:   clipString(string(tc.Args), extraResultClip),
				Result: clipString(flattenContent(tc.Result), extraResultClip),
				Ts:     ts,
			})
		}
		rec.Messages = append(rec.Messages, extraMsg{
			Role:      role,
			Text:      flattenContent(m.Content),
			Ts:        ts,
			Model:     m.Model,
			ToolCalls: tcs,
		})
	}
	return rec, nil
}

func scanGeminiDir(s *Store, root string, age time.Duration) {
	scanGeminiLikeDir(s, ToolGemini, root, age)
}

func scanGeminiLikeDir(s *Store, tool Tool, root string, age time.Duration) {
	if !pathExists(root) {
		return
	}
	cutoff := time.Now().Add(-age)
	var files []string
	tmpDir := filepath.Join(root, "tmp")
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			chatsDir := filepath.Join(tmpDir, e.Name(), "chats")
			if cfs, err := os.ReadDir(chatsDir); err == nil {
				for _, f := range cfs {
					if strings.HasSuffix(f.Name(), ".json") {
						files = append(files, filepath.Join(chatsDir, f.Name()))
					}
				}
			}
		}
	}
	for _, sub := range []string{"sessions", "chats"} {
		d := filepath.Join(root, sub)
		if entries, err := os.ReadDir(d); err == nil {
			for _, f := range entries {
				if strings.HasSuffix(f.Name(), ".json") {
					files = append(files, filepath.Join(d, f.Name()))
				}
			}
		}
	}
	for _, fp := range files {
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		if rec, err := parseGeminiLikeSessionFile(tool, fp); err == nil {
			upsertExtraSession(s, rec)
		}
	}
}

// ── 2. Amp (~/.local/share/amp/threads/T-*.json) ──

func parseAmpThreadFile(path string) (*extraSession, error) {
	raw, err := extraReadCapped(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Cwd     string `json:"cwd"`
		Model   string `json:"model"`
		Created any    `json:"created"`
		Updated any    `json:"updated"`
		Env     *struct {
			Initial *struct {
				Trees []struct {
					URI string `json:"uri"`
				} `json:"trees"`
			} `json:"initial"`
		} `json:"env"`
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Timestamp any             `json:"timestamp"`
			Model     string          `json:"model"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	cwd := doc.Cwd
	if cwd == "" && doc.Env != nil && doc.Env.Initial != nil {
		for _, tr := range doc.Env.Initial.Trees {
			if strings.HasPrefix(tr.URI, "file://") {
				if u, err := url.Parse(tr.URI); err == nil && u.Path != "" {
					cwd = u.Path
					break
				}
			}
		}
	}
	st, _ := os.Stat(path)
	rec := &extraSession{
		Tool:           ToolAmp,
		SessionID:      firstOf(doc.ID, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))),
		Cwd:            cwd,
		Title:          doc.Title,
		Model:          doc.Model,
		StartedMs:      parseFlexibleTs(doc.Created),
		LastMs:         parseFlexibleTs(doc.Updated),
		TranscriptPath: path,
	}
	if rec.LastMs == 0 && st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	for _, m := range doc.Messages {
		role := normalizeExtraRole(m.Role)
		if role == "" {
			continue
		}
		rec.Messages = append(rec.Messages, extraMsg{
			Role:  role,
			Text:  flattenContent(m.Content),
			Ts:    parseFlexibleTs(m.Timestamp),
			Model: m.Model,
		})
	}
	return rec, nil
}

func scanAmpDir(s *Store, root string, age time.Duration) {
	if !pathExists(root) {
		return
	}
	cutoff := time.Now().Add(-age)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		fp := filepath.Join(root, f.Name())
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		if rec, err := parseAmpThreadFile(fp); err == nil {
			upsertExtraSession(s, rec)
		}
	}
}

// ── 3. Goose (~/.local/share/goose/sessions/sessions.db or *.jsonl) ──

func parseGooseJSONLFile(path string) (*extraSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	rec := &extraSession{
		Tool:           ToolGoose,
		SessionID:      strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
		TranscriptPath: path,
	}
	if st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), extraFileMax)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID          string          `json:"id"`
			Description string          `json:"description"`
			WorkingDir  string          `json:"working_dir"`
			Role        string          `json:"role"`
			Created     any             `json:"created"`
			Content     json.RawMessage `json:"content"`
			TotalTokens int64           `json:"total_tokens"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		if row.WorkingDir != "" && rec.Cwd == "" {
			rec.Cwd = row.WorkingDir
		}
		if row.Description != "" && rec.Title == "" {
			rec.Title = row.Description
		}
		if row.ID != "" && row.Role == "" {
			rec.SessionID = row.ID
		}
		if role := normalizeExtraRole(row.Role); role != "" {
			ts := parseFlexibleTs(row.Created)
			if rec.StartedMs == 0 && ts > 0 {
				rec.StartedMs = ts
			}
			rec.Messages = append(rec.Messages, extraMsg{
				Role: role,
				Text: flattenContent(row.Content),
				Ts:   ts,
			})
		}
	}
	return rec, nil
}

func scanGooseDB(s *Store, dbPath string, age time.Duration) error {
	db, err := extraOpenRO(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	cols := tableColumns(db, "sessions")
	if !cols["id"] {
		return errors.New("goose sessions table missing")
	}
	q := "SELECT id, " +
		optTextCol(cols, "description") + ", " +
		optTextCol(cols, "working_dir") + ", " +
		optTextCol(cols, "created_at") + ", " +
		optTextCol(cols, "updated_at") + ", " +
		optIntCol(cols, "input_tokens") + ", " +
		optIntCol(cols, "output_tokens") +
		" FROM sessions ORDER BY updated_at DESC LIMIT 200"
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	defer rows.Close()
	cutoffMs := time.Now().Add(-age).UnixMilli()
	var ids []extraSession
	for rows.Next() {
		var id, desc, wd, created, updated string
		var inTok, outTok int64
		if rows.Scan(&id, &desc, &wd, &created, &updated, &inTok, &outTok) != nil {
			continue
		}
		lastMs := parseFlexibleTs(updated)
		startMs := parseFlexibleTs(created)
		if lastMs == 0 {
			lastMs = startMs
		}
		if lastMs > 0 && lastMs < cutoffMs {
			continue
		}
		ids = append(ids, extraSession{
			Tool:           ToolGoose,
			SessionID:      id,
			Cwd:            wd,
			Title:          desc,
			StartedMs:      startMs,
			LastMs:         lastMs,
			Tokens:         TokenUsage{Input: inTok, Output: outTok},
			TranscriptPath: gooseDBMark + dbPath + "#" + id,
		})
	}
	for i := range ids {
		ids[i].Messages = loadGooseDBMessages(db, ids[i].SessionID)
		upsertExtraSession(s, &ids[i])
	}
	return nil
}

func loadGooseDBMessages(db *sql.DB, sessionID string) []extraMsg {
	cols := tableColumns(db, "messages")
	if !cols["session_id"] || !cols["role"] {
		return nil
	}
	contentCol := "''"
	if cols["content_json"] {
		contentCol = "COALESCE(content_json, '')"
	} else if cols["content"] {
		contentCol = "COALESCE(content, '')"
	}
	tsCol := "''"
	if cols["created_timestamp"] {
		tsCol = "COALESCE(created_timestamp, '')"
	} else if cols["created_at"] {
		tsCol = "COALESCE(created_at, '')"
	}
	rows, err := db.Query("SELECT role, "+contentCol+", "+tsCol+" FROM messages WHERE session_id = ? ORDER BY id ASC", sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []extraMsg
	for rows.Next() {
		var role, content, tsRaw string
		if rows.Scan(&role, &content, &tsRaw) != nil {
			continue
		}
		r := normalizeExtraRole(role)
		if r == "" {
			continue
		}
		text := flattenContent(json.RawMessage(content))
		if text == "" {
			text = strings.TrimSpace(content)
		}
		out = append(out, extraMsg{Role: r, Text: text, Ts: parseFlexibleTs(tsRaw)})
	}
	return out
}

func scanGooseDir(s *Store, root string, age time.Duration) {
	if !pathExists(root) {
		return
	}
	dbPath := filepath.Join(root, "sessions.db")
	if pathExists(dbPath) {
		_ = scanGooseDB(s, dbPath, age)
	}
	cutoff := time.Now().Add(-age)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
			continue
		}
		fp := filepath.Join(root, f.Name())
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		if rec, err := parseGooseJSONLFile(fp); err == nil {
			upsertExtraSession(s, rec)
		}
	}
}

// ── 4. Qwen Code (~/.qwen/tmp/<hash>/chats/*.json or ~/.qwen/projects/*/*.jsonl) ──

func parseGenericJSONLFile(tool Tool, path string) (*extraSession, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	rec := &extraSession{
		Tool:           tool,
		SessionID:      strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
		TranscriptPath: path,
	}
	if st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), extraFileMax)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row struct {
			SessionID string          `json:"sessionId"`
			ID        string          `json:"id"`
			Cwd       string          `json:"cwd"`
			Title     string          `json:"title"`
			Model     string          `json:"model"`
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Timestamp any             `json:"timestamp"`
			Content   json.RawMessage `json:"content"`
			Message   *struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Model   string          `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &row) != nil {
			continue
		}
		if row.SessionID != "" {
			rec.SessionID = row.SessionID
		} else if row.Type == "session" && row.ID != "" {
			rec.SessionID = row.ID
		}
		if row.Cwd != "" && rec.Cwd == "" {
			rec.Cwd = row.Cwd
		}
		if row.Title != "" && rec.Title == "" {
			rec.Title = row.Title
		}
		if row.Model != "" {
			rec.Model = row.Model
		}
		ts := parseFlexibleTs(row.Timestamp)
		role := normalizeExtraRole(firstOf(row.Role, row.Type))
		text := flattenContent(row.Content)
		model := row.Model
		if row.Message != nil {
			if r := normalizeExtraRole(row.Message.Role); r != "" {
				role = r
			}
			if t := flattenContent(row.Message.Content); t != "" {
				text = t
			}
			if row.Message.Model != "" {
				model = row.Message.Model
			}
		}
		if role != "" {
			if rec.StartedMs == 0 && ts > 0 {
				rec.StartedMs = ts
			}
			rec.Messages = append(rec.Messages, extraMsg{Role: role, Text: text, Ts: ts, Model: model})
		}
	}
	return rec, nil
}

func scanQwenDir(s *Store, root string, age time.Duration) {
	if !pathExists(root) {
		return
	}
	scanGeminiLikeDir(s, ToolQwen, root, age)
	cutoff := time.Now().Add(-age)
	projDir := filepath.Join(root, "projects")
	if dirs, err := os.ReadDir(projDir); err == nil {
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			for _, sub := range []string{filepath.Join(projDir, d.Name()), filepath.Join(projDir, d.Name(), "chats")} {
				files, _ := os.ReadDir(sub)
				for _, f := range files {
					if !strings.HasSuffix(f.Name(), ".jsonl") {
						continue
					}
					fp := filepath.Join(sub, f.Name())
					if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
						continue
					}
					if rec, err := parseGenericJSONLFile(ToolQwen, fp); err == nil {
						upsertExtraSession(s, rec)
					}
				}
			}
		}
	}
}

// ── 5. Kiro CLI (~/.kiro/sessions/*.json and ~/.local/share/kiro-cli/data.sqlite3) ──

func parseKiroConversationJSON(id, raw, transcript string) (*extraSession, error) {
	var doc struct {
		ConversationID string `json:"conversation_id"`
		ID             string `json:"id"`
		Cwd            string `json:"cwd"`
		Title          string `json:"title"`
		Model          string `json:"model"`
		CreatedAt      any    `json:"created_at"`
		UpdatedAt      any    `json:"updated_at"`
		History        []struct {
			User *struct {
				Content   json.RawMessage `json:"content"`
				Timestamp any             `json:"timestamp"`
			} `json:"user"`
			Assistant *struct {
				Content   json.RawMessage `json:"content"`
				Response  json.RawMessage `json:"Response"`
				Timestamp any             `json:"timestamp"`
			} `json:"assistant"`
		} `json:"history"`
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Timestamp any             `json:"timestamp"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, err
	}
	rec := &extraSession{
		Tool:           ToolKiro,
		SessionID:      firstOf(doc.ConversationID, doc.ID, id),
		Cwd:            doc.Cwd,
		Title:          doc.Title,
		Model:          doc.Model,
		StartedMs:      parseFlexibleTs(doc.CreatedAt),
		LastMs:         parseFlexibleTs(doc.UpdatedAt),
		TranscriptPath: transcript,
	}
	for _, h := range doc.History {
		if h.User != nil {
			rec.Messages = append(rec.Messages, extraMsg{Role: "user", Text: flattenContent(h.User.Content), Ts: parseFlexibleTs(h.User.Timestamp)})
		}
		if h.Assistant != nil {
			txt := firstOf(flattenContent(h.Assistant.Content), flattenContent(h.Assistant.Response))
			rec.Messages = append(rec.Messages, extraMsg{Role: "assistant", Text: txt, Ts: parseFlexibleTs(h.Assistant.Timestamp)})
		}
	}
	for _, m := range doc.Messages {
		if role := normalizeExtraRole(m.Role); role != "" {
			rec.Messages = append(rec.Messages, extraMsg{Role: role, Text: flattenContent(m.Content), Ts: parseFlexibleTs(m.Timestamp)})
		}
	}
	return rec, nil
}

func scanKiroDB(s *Store, dbPath string) error {
	db, err := extraOpenRO(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	table := ""
	for _, cand := range []string{"conversations_v2", "conversations"} {
		cols := tableColumns(db, cand)
		if cols["key"] && cols["value"] {
			table = cand
			break
		}
	}
	if table == "" {
		return errors.New("kiro conversations table missing")
	}
	rows, err := db.Query("SELECT key, value FROM " + table + " LIMIT 200")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, val string
		if rows.Scan(&key, &val) != nil {
			continue
		}
		h := sha256.Sum256([]byte(key))
		fallbackID := hex.EncodeToString(h[:8])
		rec, err := parseKiroConversationJSON(fallbackID, val, kiroDBMark+dbPath+"#"+key)
		if err != nil {
			continue
		}
		if rec.Cwd == "" && strings.HasPrefix(key, "/") {
			rec.Cwd = key
		}
		upsertExtraSession(s, rec)
	}
	return nil
}

func scanKiroDir(s *Store, sessionsDir, dbPath string, age time.Duration) {
	if pathExists(dbPath) {
		_ = scanKiroDB(s, dbPath)
	}
	if !pathExists(sessionsDir) {
		return
	}
	cutoff := time.Now().Add(-age)
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		fp := filepath.Join(sessionsDir, f.Name())
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		raw, err := extraReadCapped(fp)
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(f.Name(), ".json")
		if rec, err := parseKiroConversationJSON(id, string(raw), fp); err == nil {
			if rec.LastMs == 0 {
				if st, err := os.Stat(fp); err == nil {
					rec.LastMs = st.ModTime().UnixMilli()
				}
			}
			upsertExtraSession(s, rec)
		}
	}
}

// ── 6. Crush (~/.local/share/crush/crush.db) ──

func scanCrushDB(s *Store, dbPath string, age time.Duration) error {
	db, err := extraOpenRO(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	cols := tableColumns(db, "sessions")
	if !cols["id"] {
		return errors.New("crush sessions table missing")
	}
	q := "SELECT id, " +
		optTextCol(cols, "title") + ", " +
		optIntCol(cols, "prompt_tokens") + ", " +
		optIntCol(cols, "completion_tokens") + ", " +
		optRealCol(cols, "created_at") + ", " +
		optRealCol(cols, "updated_at") +
		" FROM sessions ORDER BY updated_at DESC LIMIT 200"
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	defer rows.Close()
	cutoffMs := time.Now().Add(-age).UnixMilli()
	var list []extraSession
	for rows.Next() {
		var id, title string
		var pTok, cTok int64
		var created, updated float64
		if rows.Scan(&id, &title, &pTok, &cTok, &created, &updated) != nil {
			continue
		}
		lastMs := hermesEpochMs(updated)
		startMs := hermesEpochMs(created)
		if lastMs == 0 {
			lastMs = startMs
		}
		if lastMs > 0 && lastMs < cutoffMs {
			continue
		}
		list = append(list, extraSession{
			Tool:           ToolCrush,
			SessionID:      id,
			Title:          title,
			StartedMs:      startMs,
			LastMs:         lastMs,
			Tokens:         TokenUsage{Input: pTok, Output: cTok},
			TranscriptPath: crushDBMark + dbPath + "#" + id,
		})
	}
	for i := range list {
		list[i].Messages = loadCrushDBMessages(db, list[i].SessionID)
		upsertExtraSession(s, &list[i])
	}
	return nil
}

func loadCrushDBMessages(db *sql.DB, sessionID string) []extraMsg {
	cols := tableColumns(db, "messages")
	if !cols["session_id"] || !cols["role"] {
		return nil
	}
	bodyCol := "''"
	if cols["parts"] {
		bodyCol = "COALESCE(parts, '')"
	} else if cols["content"] {
		bodyCol = "COALESCE(content, '')"
	}
	rows, err := db.Query("SELECT role, "+bodyCol+", "+optTextCol(cols, "model")+", "+optRealCol(cols, "created_at")+
		" FROM messages WHERE session_id = ? ORDER BY created_at ASC, id ASC", sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []extraMsg
	for rows.Next() {
		var role, parts, model string
		var ts float64
		if rows.Scan(&role, &parts, &model, &ts) != nil {
			continue
		}
		r := normalizeExtraRole(role)
		if r == "" {
			continue
		}
		text := flattenContent(json.RawMessage(parts))
		if text == "" {
			text = strings.TrimSpace(parts)
		}
		out = append(out, extraMsg{Role: r, Text: text, Model: model, Ts: hermesEpochMs(ts)})
	}
	return out
}

// ── 7. Grok CLI (~/.grok/sessions/*.json|*.jsonl) and 9. Muse (~/.muse/sessions/*.json|*.jsonl) ──

func parseGenericSessionJSON(tool Tool, path string) (*extraSession, error) {
	raw, err := extraReadCapped(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		ID        string `json:"id"`
		SessionID string `json:"sessionId"`
		Cwd       string `json:"cwd"`
		Title     string `json:"title"`
		Model     string `json:"model"`
		CreatedAt any    `json:"createdAt"`
		UpdatedAt any    `json:"updatedAt"`
		Messages  []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Timestamp any             `json:"timestamp"`
			Model     string          `json:"model"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	st, _ := os.Stat(path)
	rec := &extraSession{
		Tool:           tool,
		SessionID:      firstOf(doc.SessionID, doc.ID, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))),
		Cwd:            doc.Cwd,
		Title:          doc.Title,
		Model:          doc.Model,
		StartedMs:      parseFlexibleTs(doc.CreatedAt),
		LastMs:         parseFlexibleTs(doc.UpdatedAt),
		TranscriptPath: path,
	}
	if rec.LastMs == 0 && st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	for _, m := range doc.Messages {
		if role := normalizeExtraRole(m.Role); role != "" {
			rec.Messages = append(rec.Messages, extraMsg{
				Role:  role,
				Text:  flattenContent(m.Content),
				Ts:    parseFlexibleTs(m.Timestamp),
				Model: m.Model,
			})
		}
	}
	return rec, nil
}

func scanGenericSessionsDir(s *Store, tool Tool, dir string, age time.Duration) {
	if !pathExists(dir) {
		return
	}
	cutoff := time.Now().Add(-age)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() {
			continue
		}
		fp := filepath.Join(dir, f.Name())
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		var rec *extraSession
		var err error
		switch {
		case strings.HasSuffix(f.Name(), ".json"):
			rec, err = parseGenericSessionJSON(tool, fp)
		case strings.HasSuffix(f.Name(), ".jsonl"):
			rec, err = parseGenericJSONLFile(tool, fp)
		default:
			continue
		}
		if err == nil && rec != nil {
			upsertExtraSession(s, rec)
		}
	}
}

// ── 8. Aider (.aider.chat.history.md + live process scan) ──

func parseAiderHistoryFile(path, cwd string, pid int) (*extraSession, error) {
	raw, err := extraReadCapped(path)
	if err != nil {
		return nil, err
	}
	st, _ := os.Stat(path)
	if cwd == "" {
		cwd = filepath.Dir(path)
	}
	h := sha256.Sum256([]byte(filepath.Clean(path)))
	rec := &extraSession{
		Tool:           ToolAider,
		SessionID:      "aider-" + hex.EncodeToString(h[:6]),
		Cwd:            cwd,
		TranscriptPath: path,
		Pid:            pid,
	}
	if st != nil {
		rec.LastMs = st.ModTime().UnixMilli()
	}
	var role string
	var cur []string
	var curTs int64
	flush := func() {
		text := strings.TrimSpace(strings.Join(cur, "\n"))
		if role != "" && text != "" {
			rec.Messages = append(rec.Messages, extraMsg{Role: role, Text: text, Ts: curTs})
		}
		cur = nil
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "# aider chat started at ") {
			flush()
			role = ""
			ts := parseFlexibleTs(strings.TrimPrefix(line, "# aider chat started at "))
			if ts > 0 {
				curTs = ts
				if rec.StartedMs == 0 {
					rec.StartedMs = ts
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#### ") {
			flush()
			role = "user"
			cur = append(cur, strings.TrimPrefix(line, "#### "))
			continue
		}
		if role == "user" && strings.TrimSpace(line) == "" && len(cur) > 0 {
			flush()
			role = "assistant"
			continue
		}
		if role == "" && strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "> ") {
			role = "assistant"
		}
		if role != "" {
			cur = append(cur, line)
		}
	}
	flush()
	return rec, nil
}

var aiderProcsFn = listAiderProcs

type aiderProc struct {
	Pid int
	Cwd string
}

func listAiderProcs() []aiderProc {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var res []aiderProc
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid <= 0 {
			continue
		}
		for i := 1; i < min(len(f), 4); i++ {
			if strings.EqualFold(filepath.Base(f[i]), "aider") {
				res = append(res, aiderProc{Pid: pid, Cwd: procCwd(pid)})
				break
			}
		}
	}
	return res
}

func scanAiderSessions(s *Store, histDir string, age time.Duration) {
	for _, p := range aiderProcsFn() {
		if p.Cwd == "" {
			continue
		}
		hist := filepath.Join(p.Cwd, ".aider.chat.history.md")
		if pathExists(hist) {
			if rec, err := parseAiderHistoryFile(hist, p.Cwd, p.Pid); err == nil {
				upsertExtraSession(s, rec)
				continue
			}
		}
		s.Upsert(UpsertInput{
			Tool: ToolAider, SessionID: "pid-" + strconv.Itoa(p.Pid),
			Cwd: p.Cwd, HasCwd: true, Pid: p.Pid, HasPid: true,
			State: StateRunning, HasState: true, Title: "aider", HasTitle: true, EventKind: "process-tick",
		})
	}
	if !pathExists(histDir) {
		return
	}
	cutoff := time.Now().Add(-age)
	entries, err := os.ReadDir(histDir)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".md") {
			continue
		}
		fp := filepath.Join(histDir, f.Name())
		if st, err := os.Stat(fp); err != nil || st.ModTime().Before(cutoff) {
			continue
		}
		if rec, err := parseAiderHistoryFile(fp, "", 0); err == nil {
			upsertExtraSession(s, rec)
		}
	}
}

// ── Unified startup, detail, and watched items for all Phase 6 agents ──

func scanAllExtraAdapters(s *Store, home string, age time.Duration) {
	scanGeminiDir(s, filepath.Join(home, ".gemini"), age)
	scanAmpDir(s, filepath.Join(home, ".local", "share", "amp", "threads"), age)
	scanGooseDir(s, filepath.Join(home, ".local", "share", "goose", "sessions"), age)
	scanQwenDir(s, filepath.Join(home, ".qwen"), age)
	scanKiroDir(s, filepath.Join(home, ".kiro", "sessions"), filepath.Join(home, ".local", "share", "kiro-cli", "data.sqlite3"), age)
	if crushDB := filepath.Join(home, ".local", "share", "crush", "crush.db"); pathExists(crushDB) {
		_ = scanCrushDB(s, crushDB, age)
	}
	scanGenericSessionsDir(s, ToolGrok, filepath.Join(home, ".grok", "sessions"), age)
	scanAiderSessions(s, filepath.Join(home, ".aider", "sessions"), age)
	scanGenericSessionsDir(s, ToolMuse, filepath.Join(home, ".muse", "sessions"), age)
}

func startExtraAdapters(s *Store) {
	home := homeDir()
	scanAllExtraAdapters(s, home, extraScanAge)
	go func() {
		t := time.NewTicker(extraPollEvery)
		defer t.Stop()
		for range t.C {
			scanAllExtraAdapters(s, home, extraTickAge)
		}
	}()
}

func loadExtraSessionByRef(tool Tool, transcript string) (*extraSession, error) {
	switch {
	case strings.HasPrefix(transcript, gooseDBMark):
		rest := strings.TrimPrefix(transcript, gooseDBMark)
		i := strings.LastIndexByte(rest, '#')
		if i <= 0 {
			return nil, fs.ErrNotExist
		}
		db, err := extraOpenRO(rest[:i])
		if err != nil {
			return nil, err
		}
		defer db.Close()
		return &extraSession{Tool: ToolGoose, SessionID: rest[i+1:], TranscriptPath: transcript, Messages: loadGooseDBMessages(db, rest[i+1:])}, nil
	case strings.HasPrefix(transcript, kiroDBMark):
		rest := strings.TrimPrefix(transcript, kiroDBMark)
		i := strings.LastIndexByte(rest, '#')
		if i <= 0 {
			return nil, fs.ErrNotExist
		}
		db, err := extraOpenRO(rest[:i])
		if err != nil {
			return nil, err
		}
		defer db.Close()
		var val string
		for _, tbl := range []string{"conversations_v2", "conversations"} {
			if err := db.QueryRow("SELECT value FROM "+tbl+" WHERE key = ?", rest[i+1:]).Scan(&val); err == nil {
				return parseKiroConversationJSON(rest[i+1:], val, transcript)
			}
		}
		return nil, fs.ErrNotExist
	case strings.HasPrefix(transcript, crushDBMark):
		rest := strings.TrimPrefix(transcript, crushDBMark)
		i := strings.LastIndexByte(rest, '#')
		if i <= 0 {
			return nil, fs.ErrNotExist
		}
		db, err := extraOpenRO(rest[:i])
		if err != nil {
			return nil, err
		}
		defer db.Close()
		return &extraSession{Tool: ToolCrush, SessionID: rest[i+1:], TranscriptPath: transcript, Messages: loadCrushDBMessages(db, rest[i+1:])}, nil
	}
	switch tool {
	case ToolGemini:
		return parseGeminiSessionFile(transcript)
	case ToolAmp:
		return parseAmpThreadFile(transcript)
	case ToolGoose:
		return parseGooseJSONLFile(transcript)
	case ToolQwen:
		if strings.HasSuffix(transcript, ".jsonl") {
			return parseGenericJSONLFile(ToolQwen, transcript)
		}
		return parseGeminiLikeSessionFile(ToolQwen, transcript)
	case ToolKiro:
		raw, err := extraReadCapped(transcript)
		if err != nil {
			return nil, err
		}
		return parseKiroConversationJSON(strings.TrimSuffix(filepath.Base(transcript), ".json"), string(raw), transcript)
	case ToolGrok, ToolMuse:
		if strings.HasSuffix(transcript, ".jsonl") {
			return parseGenericJSONLFile(tool, transcript)
		}
		return parseGenericSessionJSON(tool, transcript)
	case ToolAider:
		return parseAiderHistoryFile(transcript, "", 0)
	}
	return nil, fs.ErrNotExist
}

func buildExtraAgentDetail(sess *Session, det *SessionDetail) {
	rec, err := loadExtraSessionByRef(sess.Tool, sess.TranscriptPath)
	if err != nil || rec == nil {
		return
	}
	for _, m := range rec.Messages {
		det.Messages = append(det.Messages, DetailMsg{
			Ts:        m.Ts,
			Role:      m.Role,
			Text:      clipString(m.Text, extraTextClip),
			ToolCount: len(m.ToolCalls),
			Model:     firstOf(m.Model, sess.Model),
		})
		for _, tc := range m.ToolCalls {
			det.ToolCalls = append(det.ToolCalls, DetailTool{
				ID:     tc.ID,
				Name:   tc.Name,
				Ts:     tc.Ts,
				Args:   tc.Args,
				Result: tc.Result,
			})
		}
	}
}

func extraAgentItemsFor(threadID string, tool Tool, transcript string) ([]*OItem, []*ORun, error) {
	rec, err := loadExtraSessionByRef(tool, transcript)
	if err != nil {
		return nil, nil, err
	}
	var items []*OItem
	var runs []*ORun
	var curRun *ORun
	for i, m := range rec.Messages {
		mid := "m" + strconv.Itoa(i+1)
		if m.Role == "user" {
			curRun = &ORun{
				ID:        threadID + "@" + mid,
				ThreadID:  threadID,
				Index:     len(runs),
				Prompt:    strings.TrimSpace(m.Text),
				Status:    "completed",
				StartedAt: m.Ts,
				EndedAt:   m.Ts,
			}
			runs = append(runs, curRun)
			items = append(items, &OItem{
				ID:        threadID + "@" + mid,
				ThreadID:  threadID,
				RunID:     curRun.ID,
				Kind:      "user",
				Status:    "completed",
				Text:      clipString(strings.TrimSpace(m.Text), extraTextClip),
				StartedAt: m.Ts,
				EndedAt:   m.Ts,
			})
			continue
		}
		runID := ""
		if curRun != nil {
			runID = curRun.ID
			if m.Ts > curRun.EndedAt {
				curRun.EndedAt = m.Ts
			}
		}
		if t := strings.TrimSpace(m.Text); t != "" {
			items = append(items, &OItem{
				ID:        threadID + "@" + mid,
				ThreadID:  threadID,
				RunID:     runID,
				Kind:      "agent",
				Status:    "completed",
				Text:      clipString(t, extraTextClip),
				StartedAt: m.Ts,
				EndedAt:   m.Ts,
			})
		}
		for j, tc := range m.ToolCalls {
			items = append(items, &OItem{
				ID:        threadID + "@" + mid + "-tc" + strconv.Itoa(j),
				ThreadID:  threadID,
				RunID:     runID,
				Kind:      "other",
				Status:    "completed",
				Text:      strings.TrimSpace(tc.Name + " " + clipString(tc.Args, 200)),
				Output:    tc.Result,
				StartedAt: tc.Ts,
				EndedAt:   tc.Ts,
			})
		}
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Index < runs[j].Index })
	return items, runs, nil
}

func serveExtraAgentItems(w http.ResponseWriter, ref watchedRef, after int64) {
	items, runs, err := extraAgentItemsFor(ref.ID, ref.Tool, ref.Path)
	if errors.Is(err, fs.ErrNotExist) {
		items, runs, err = nil, nil, nil
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res := &WatchedItems{ID: ref.ID, Agent: ref.Tool, Items: items, Runs: runs, Cursor: cursorChatCursor(items, runs)}
	if after >= 0 && after == res.Cursor {
		items, runs = nil, nil
	}
	if items == nil {
		items = []*OItem{}
	}
	if runs == nil {
		runs = []*ORun{}
	}
	res.Items, res.Runs = items, runs
	writeJSON(w, res)
}
