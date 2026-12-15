package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hermesDBMark     = "hermes-state.db#"
	hermesScanAge    = 365 * 24 * time.Hour
	hermesPollEvery  = 5 * time.Second
	hermesTextClip   = 4000
	hermesResultClip = 2000
)

func hermesDBPath() string {
	if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
		return filepath.Join(v, "state.db")
	}
	return filepath.Join(homeDir(), ".hermes", "state.db")
}

func hermesTranscriptRef(dbPath, sessionID string) string {
	return hermesDBMark + dbPath + "#" + sessionID
}

func hermesParseTranscript(transcript string) (dbPath, sessionID string, ok bool) {
	rest, has := strings.CutPrefix(transcript, hermesDBMark)
	if !has || rest == "" {
		return "", "", false
	}
	if i := strings.LastIndexByte(rest, '#'); i > 0 {
		return rest[:i], rest[i+1:], true
	}
	return hermesDBPath(), rest, true
}

func hermesOpenRO(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(1000)&_pragma=query_only(1)")
}

func hermesEpochMs(v float64) int64 {
	if v <= 0 {
		return 0
	}
	if v > 1e12 {
		return int64(v)
	}
	return int64(v * 1000)
}

func tableColumns(db *sql.DB, table string) map[string]bool {
	cols := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return cols
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil {
			cols[strings.ToLower(name)] = true
		}
	}
	return cols
}

func optTextCol(cols map[string]bool, name string) string {
	if cols[name] {
		return "COALESCE(" + name + ", '')"
	}
	return "''"
}

func optIntCol(cols map[string]bool, name string) string {
	if cols[name] {
		return "COALESCE(" + name + ", 0)"
	}
	return "0"
}

func optRealCol(cols map[string]bool, name string) string {
	if cols[name] {
		return "COALESCE(" + name + ", 0)"
	}
	return "0"
}

type hermesSessionRow struct {
	ID          string
	Source      string
	Model       string
	Title       string
	StartedAt   float64
	EndedAt     float64
	EndReason   string
	MsgCount    int
	ToolCount   int
	InTokens    int64
	OutTokens   int64
	CacheRead   int64
	CacheWrite  int64
}

type hermesMsgRow struct {
	ID         int64
	Role       string
	Content    string
	ToolCallID string
	ToolCalls  string
	ToolName   string
	Timestamp  float64
	Reasoning  string
}

type hermesToolCall struct {
	ID        string
	Name      string
	ArgsText  string
	ArgsMap   map[string]any
}

func parseHermesToolCalls(raw string) []hermesToolCall {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var list []json.RawMessage
	if json.Unmarshal([]byte(raw), &list) != nil {
		var single json.RawMessage
		if json.Unmarshal([]byte(raw), &single) == nil && len(single) > 0 && single[0] == '{' {
			list = []json.RawMessage{single}
		}
	}
	var out []hermesToolCall
	for i, item := range list {
		var rec struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Function *struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(item, &rec) != nil {
			continue
		}
		name := rec.Name
		argRaw := rec.Arguments
		if rec.Function != nil {
			if rec.Function.Name != "" {
				name = rec.Function.Name
			}
			if len(rec.Function.Arguments) > 0 {
				argRaw = rec.Function.Arguments
			}
		}
		if name == "" {
			continue
		}
		id := rec.ID
		if id == "" {
			id = "tc_" + strconv.Itoa(i+1)
		}
		argsText, argsMap := decodeHermesArgs(argRaw)
		out = append(out, hermesToolCall{ID: id, Name: name, ArgsText: argsText, ArgsMap: argsMap})
	}
	return out
}

func decodeHermesArgs(raw json.RawMessage) (string, map[string]any) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		var m map[string]any
		_ = json.Unmarshal([]byte(s), &m)
		return s, m
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return string(raw), m
}

func hermesQuerySessions(db *sql.DB, sinceSec float64) ([]hermesSessionRow, error) {
	cols := tableColumns(db, "sessions")
	if !cols["id"] || !cols["started_at"] {
		return nil, errors.New("hermes sessions table missing required columns")
	}
	q := "SELECT id, " +
		optTextCol(cols, "source") + ", " +
		optTextCol(cols, "model") + ", " +
		optTextCol(cols, "title") + ", " +
		"started_at, " +
		optRealCol(cols, "ended_at") + ", " +
		optTextCol(cols, "end_reason") + ", " +
		optIntCol(cols, "message_count") + ", " +
		optIntCol(cols, "tool_call_count") + ", " +
		optIntCol(cols, "input_tokens") + ", " +
		optIntCol(cols, "output_tokens") + ", " +
		optIntCol(cols, "cache_read_tokens") + ", " +
		optIntCol(cols, "cache_write_tokens") +
		" FROM sessions WHERE started_at >= ? ORDER BY started_at DESC LIMIT 500"
	rows, err := db.Query(q, sinceSec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []hermesSessionRow
	for rows.Next() {
		var r hermesSessionRow
		if rows.Scan(&r.ID, &r.Source, &r.Model, &r.Title, &r.StartedAt, &r.EndedAt, &r.EndReason,
			&r.MsgCount, &r.ToolCount, &r.InTokens, &r.OutTokens, &r.CacheRead, &r.CacheWrite) == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

func hermesQueryMessages(db *sql.DB, sessionID string) ([]hermesMsgRow, error) {
	cols := tableColumns(db, "messages")
	if !cols["session_id"] || !cols["role"] {
		return nil, errors.New("hermes messages table missing required columns")
	}
	q := "SELECT " +
		optIntCol(cols, "id") + ", " +
		"role, " +
		optTextCol(cols, "content") + ", " +
		optTextCol(cols, "tool_call_id") + ", " +
		optTextCol(cols, "tool_calls") + ", " +
		optTextCol(cols, "tool_name") + ", " +
		optRealCol(cols, "timestamp") + ", " +
		optTextCol(cols, "reasoning") +
		" FROM messages WHERE session_id = ? ORDER BY timestamp ASC, id ASC"
	rows, err := db.Query(q, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []hermesMsgRow
	for rows.Next() {
		var m hermesMsgRow
		if rows.Scan(&m.ID, &m.Role, &m.Content, &m.ToolCallID, &m.ToolCalls, &m.ToolName, &m.Timestamp, &m.Reasoning) == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

// hermesLiveProcFn, hermesListPSFn, and hermesProcCwdFn are swapped by tests without shelling out.
var (
	hermesLiveProcFn = findHermesLiveProc
	hermesListPSFn   = func() ([]byte, error) { return exec.Command("ps", "-axo", "pid=,command=").Output() }
	hermesProcCwdFn  = procCwd
)

// hermesCmdMatchesSession reports whether a Hermes process cmdline explicitly names sessionID.
func hermesCmdMatchesSession(fields []string, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	isHermes := false
	for i := 0; i < min(len(fields), 3); i++ {
		base := strings.ToLower(filepath.Base(fields[i]))
		if base == "hermes" || base == "hermes-agent" {
			isHermes = true
			break
		}
	}
	if !isHermes {
		return false
	}
	for i, arg := range fields {
		switch arg {
		case "--resume", "--session", "--session-id":
			if i+1 < len(fields) && fields[i+1] == sessionID {
				return true
			}
		default:
			for _, pref := range []string{"--resume=", "--session=", "--session-id="} {
				if v, ok := strings.CutPrefix(arg, pref); ok && v == sessionID {
					return true
				}
			}
		}
	}
	return false
}

func findHermesLiveProc(sessionID string) (pid int, cwd string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, ""
	}
	if paneRegistry != nil {
		if reg := paneRegistry.Get(sid(ToolHermes, sessionID)); reg != nil && reg.Tool == ToolHermes && reg.SessionID == sessionID {
			if reg.Cwd != "" || reg.Pid > 0 {
				return reg.Pid, reg.Cwd
			}
		}
	}
	out, err := hermesListPSFn()
	if err != nil {
		return 0, ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		p, err := strconv.Atoi(f[0])
		if err != nil || p <= 0 {
			continue
		}
		if hermesCmdMatchesSession(f[1:], sessionID) {
			return p, hermesProcCwdFn(p)
		}
	}
	return 0, ""
}

type hermesScanCache struct {
	mu   sync.Mutex
	seen map[string]string // sessionID -> fingerprint
}

var hermesCache = &hermesScanCache{seen: map[string]string{}}

func hermesSyncDB(s *Store, dbPath string, sinceSec float64) error {
	db, err := hermesOpenRO(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := hermesQuerySessions(db, sinceSec)
	if err != nil {
		return err
	}
	for _, r := range rows {
		msgs, _ := hermesQueryMessages(db, r.ID)
		lastMs := hermesEpochMs(r.StartedAt)
		if em := hermesEpochMs(r.EndedAt); em > lastMs {
			lastMs = em
		}
		firstMsg, lastMsg := "", ""
		toolCounts := map[string]int{}
		msgCount := 0
		for _, m := range msgs {
			if mt := hermesEpochMs(m.Timestamp); mt > lastMs {
				lastMs = mt
			}
			switch m.Role {
			case "user":
				msgCount++
				if t := strings.TrimSpace(m.Content); t != "" {
					if firstMsg == "" {
						firstMsg = clipString(t, 400)
					}
					lastMsg = clipString(t, 400)
				}
			case "assistant":
				msgCount++
				if t := strings.TrimSpace(m.Content); t != "" {
					lastMsg = clipString(t, 400)
				}
				for _, tc := range parseHermesToolCalls(m.ToolCalls) {
					toolCounts[tc.Name]++
				}
			}
		}
		if r.MsgCount > msgCount {
			msgCount = r.MsgCount
		}
		fp := strconv.Itoa(msgCount) + ":" + strconv.FormatInt(lastMs, 10) + ":" + strconv.FormatInt(r.InTokens+r.OutTokens, 10) + ":" + strconv.FormatFloat(r.EndedAt, 'f', 0, 64)
		hermesCache.mu.Lock()
		prevFP, known := hermesCache.seen[r.ID]
		hermesCache.seen[r.ID] = fp
		hermesCache.mu.Unlock()
		if known && prevFP == fp {
			continue
		}

		state := StateCompleted
		pid, cwd := 0, ""
		if r.EndedAt == 0 {
			state = ClassifyAge(time.Now().UnixMilli() - lastMs)
			if state == StateRunning || state == StateAwaitingInput || state == StateIdle {
				pid, cwd = hermesLiveProcFn(r.ID)
			}
		}
		kind := "update"
		if !known {
			kind = "seed"
		}
		tok := TokenUsage{
			Input:       r.InTokens,
			Output:      r.OutTokens,
			CacheRead:   r.CacheRead,
			CacheCreate: r.CacheWrite,
		}
		in := UpsertInput{
			Tool:                   ToolHermes,
			SessionID:              r.ID,
			Cwd:                    cwd,
			HasCwd:                 cwd != "",
			Pid:                    pid,
			HasPid:                 pid > 0,
			State:                  state,
			HasState:               true,
			EventKind:              kind,
			EventText:              firstOf(r.Title, firstMsg),
			LastActivityAtOverride: lastMs,
			StartedAtOverride:      hermesEpochMs(r.StartedAt),
			TranscriptPath:         hermesTranscriptRef(dbPath, r.ID),
			HasTranscript:          true,
			Tokens:                 &tok,
			MessageCountSet:        msgCount,
			HasMessageCount:        true,
		}
		if r.Model != "" {
			in.Model, in.HasModel = r.Model, true
		}
		if r.Title != "" {
			in.Title, in.HasTitle = r.Title, true
		} else if firstMsg != "" {
			in.Title, in.HasTitle = clipString(strings.SplitN(firstMsg, "\n", 2)[0], 80), true
		}
		if firstMsg != "" {
			in.FirstMessage, in.HasFirst = firstMsg, true
		}
		if lastMsg != "" {
			in.Message, in.HasMessage = lastMsg, true
		}
		if !known && len(toolCounts) > 0 {
			in.ToolUsageDelta = toolCounts
		}
		s.Upsert(in)
	}
	return nil
}

func startHermesAdapter(s *Store) {
	dbPath := hermesDBPath()
	if !pathExists(dbPath) {
		return
	}
	_ = hermesSyncDB(s, dbPath, float64(time.Now().Add(-hermesScanAge).Unix()))
	go func() {
		t := time.NewTicker(hermesPollEvery)
		defer t.Stop()
		for range t.C {
			if !pathExists(dbPath) {
				continue
			}
			_ = hermesSyncDB(s, dbPath, float64(time.Now().Add(-7*24*time.Hour).Unix()))
		}
	}()
}

// buildHermesDetail populates SessionDetail from Hermes state.db messages.
func buildHermesDetail(sess *Session, det *SessionDetail) {
	dbPath, rawID, ok := hermesParseTranscript(sess.TranscriptPath)
	if !ok {
		return
	}
	db, err := hermesOpenRO(dbPath)
	if err != nil {
		return
	}
	defer db.Close()
	msgs, err := hermesQueryMessages(db, rawID)
	if err != nil {
		return
	}
	pending := map[string]*DetailTool{}
	var tools []*DetailTool
	for _, m := range msgs {
		ts := hermesEpochMs(m.Timestamp)
		switch m.Role {
		case "user", "assistant":
			tcs := parseHermesToolCalls(m.ToolCalls)
			for _, tc := range tcs {
				dt := &DetailTool{
					ID:   tc.ID,
					Name: tc.Name,
					Ts:   ts,
					Args: clipString(tc.ArgsText, hermesResultClip),
				}
				pending[tc.ID] = dt
				tools = append(tools, dt)
			}
			det.Messages = append(det.Messages, DetailMsg{
				Ts:        ts,
				Role:      m.Role,
				Text:      clipString(strings.TrimSpace(m.Content), hermesTextClip),
				ToolCount: len(tcs),
				Model:     sess.Model,
			})
		case "tool":
			if m.ToolCallID != "" {
				if dt := pending[m.ToolCallID]; dt != nil {
					dt.Result = clipString(m.Content, hermesResultClip)
					continue
				}
			}
			for i := len(tools) - 1; i >= 0; i-- {
				if tools[i].Result == "" && (m.ToolName == "" || tools[i].Name == m.ToolName) {
					tools[i].Result = clipString(m.Content, hermesResultClip)
					break
				}
			}
		}
	}
	for _, t := range tools {
		det.ToolCalls = append(det.ToolCalls, *t)
	}
}

// hermesItemsFor renders Hermes messages from state.db as OItem and ORun slices.
func hermesItemsFor(threadID, transcript string) ([]*OItem, []*ORun, error) {
	dbPath, rawID, ok := hermesParseTranscript(transcript)
	if !ok {
		return nil, nil, fs.ErrNotExist
	}
	db, err := hermesOpenRO(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	msgs, err := hermesQueryMessages(db, rawID)
	if err != nil {
		return nil, nil, err
	}
	return hermesBuildItems(threadID, msgs), hermesBuildRuns(threadID, msgs), nil
}

func hermesBuildRuns(threadID string, msgs []hermesMsgRow) []*ORun {
	var runs []*ORun
	var cur *ORun
	lastTs := int64(0)
	for _, m := range msgs {
		ts := hermesEpochMs(m.Timestamp)
		if ts > lastTs {
			lastTs = ts
		}
		if m.Role == "user" {
			if cur != nil {
				cur.Status = "completed"
				cur.EndedAt = lastTs
			}
			cur = &ORun{
				ID:        threadID + "@m" + strconv.FormatInt(m.ID, 10),
				ThreadID:  threadID,
				Index:     len(runs),
				Prompt:    strings.TrimSpace(m.Content),
				Status:    "completed",
				StartedAt: ts,
				EndedAt:   ts,
			}
			runs = append(runs, cur)
		} else if cur != nil && ts > cur.EndedAt {
			cur.EndedAt = ts
		}
	}
	return runs
}

func hermesBuildItems(threadID string, msgs []hermesMsgRow) []*OItem {
	var items []*OItem
	var runID string
	toolByID := map[string]*OItem{}
	var openTools []*OItem
	for _, m := range msgs {
		ts := hermesEpochMs(m.Timestamp)
		mid := "m" + strconv.FormatInt(m.ID, 10)
		add := func(suffix string, it *OItem) {
			it.ID = threadID + "@" + suffix
			it.ThreadID = threadID
			it.RunID = runID
			if it.StartedAt == 0 {
				it.StartedAt = ts
			}
			items = append(items, it)
		}
		switch m.Role {
		case "user":
			runID = threadID + "@" + mid
			text := strings.TrimSpace(m.Content)
			if text != "" {
				add(mid, &OItem{Kind: "user", Status: "completed", Text: text, EndedAt: ts})
			}
		case "assistant":
			if r := strings.TrimSpace(m.Reasoning); r != "" {
				add(mid+"-r", &OItem{Kind: "reasoning", Status: "completed", Text: clipString(r, hermesTextClip), EndedAt: ts})
			}
			if t := strings.TrimSpace(m.Content); t != "" {
				add(mid, &OItem{Kind: "agent", Status: "completed", Text: clipString(t, hermesTextClip), EndedAt: ts})
			}
			for i, tc := range parseHermesToolCalls(m.ToolCalls) {
				it := hermesToolOItem(tc, ts)
				add(mid+"-tc"+strconv.Itoa(i), it)
				toolByID[tc.ID] = it
				openTools = append(openTools, it)
			}
		case "tool":
			out := clipString(m.Content, 8192)
			var target *OItem
			if m.ToolCallID != "" {
				target = toolByID[m.ToolCallID]
			}
			if target == nil {
				for i := len(openTools) - 1; i >= 0; i-- {
					if openTools[i].Output == "" {
						target = openTools[i]
						break
					}
				}
			}
			if target != nil {
				target.Output = out
				target.Status = "completed"
				target.EndedAt = ts
			}
		}
	}
	return items
}

func hermesToolOItem(tc hermesToolCall, ts int64) *OItem {
	it := &OItem{Status: "started", StartedAt: ts}
	low := strings.ToLower(tc.Name)
	switch low {
	case "terminal", "bash", "shell", "execute_command", "run_command":
		it.Kind = "command"
		it.Text = tc.Name
		it.Command = firstOf(str(tc.ArgsMap["command"]), str(tc.ArgsMap["cmd"]), clipString(tc.ArgsText, 240))
		it.Cwd = firstOf(str(tc.ArgsMap["workdir"]), str(tc.ArgsMap["cwd"]))
	case "write_file", "edit_file", "patch", "apply_patch", "replace_in_file":
		path := firstOf(str(tc.ArgsMap["path"]), str(tc.ArgsMap["file_path"]), str(tc.ArgsMap["filename"]))
		it.Kind = "fileChange"
		it.Text = firstOf(path, tc.Name)
		if path != "" {
			kind := "update"
			if low == "write_file" {
				kind = "add"
			}
			it.Files = []OFile{{Path: path, Kind: kind}}
		}
	default:
		detail := firstOf(str(tc.ArgsMap["path"]), str(tc.ArgsMap["query"]), str(tc.ArgsMap["url"]), clipString(tc.ArgsText, 200))
		it.Kind = "other"
		it.Text = strings.TrimSpace(tc.Name + " " + detail)
	}
	return it
}

func serveHermesItems(w http.ResponseWriter, ref watchedRef, after int64) {
	items, runs, err := hermesItemsFor(ref.ID, ref.Path)
	if errors.Is(err, fs.ErrNotExist) {
		items, runs, err = nil, nil, nil
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res := &WatchedItems{ID: ref.ID, Agent: ToolHermes, Items: items, Runs: runs, Cursor: cursorChatCursor(items, runs)}
	if after >= 0 && after == res.Cursor {
		items, runs = nil, nil
	} else if after >= 0 {
		res.Reset = true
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
