package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	piScanAge    = 365 * 24 * time.Hour // first listing only
	piTickAge    = 7 * 24 * time.Hour
	piLineMax    = 4 << 20
	piSeenTTL    = 24 * time.Hour
	piPollEvery  = 5 * time.Second
	piTextClip   = 4000
	piResultClip = 2000
)

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type piMessage struct {
	Role         string    `json:"role"`
	Content      []piBlock `json:"-"`
	Model        string    `json:"model"`
	ToolCallID   string    `json:"toolCallId"`
	ToolName     string    `json:"toolName"`
	IsError      bool      `json:"isError"`
	StopReason   string    `json:"stopReason"`
	ErrorMessage string    `json:"errorMessage"`
	Command      string    `json:"command"`
	Output       string    `json:"output"`
	ExitCode     *int      `json:"exitCode"`
	Cancelled    bool      `json:"cancelled"`
	Timestamp    int64     `json:"timestamp"`
	Usage        struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       *struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

// UnmarshalJSON accepts both plain string content and arrays of Pi content blocks.
func (m *piMessage) UnmarshalJSON(data []byte) error {
	type alias piMessage
	var aux struct {
		alias
		RawContent json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*m = piMessage(aux.alias)
	m.Content = parsePiContent(aux.RawContent)
	return nil
}

func parsePiContent(raw json.RawMessage) []piBlock {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return []piBlock{{Type: "text", Text: s}}
		}
	case '[':
		var blocks []piBlock
		if json.Unmarshal(raw, &blocks) == nil {
			return blocks
		}
	case '{':
		var b piBlock
		if json.Unmarshal(raw, &b) == nil && (b.Type != "" || b.Text != "" || b.Thinking != "") {
			return []piBlock{b}
		}
	}
	return nil
}

type piLine struct {
	Type             string          `json:"type"`
	Version          int             `json:"version"`
	ID               string          `json:"id"`
	ParentID         *string         `json:"parentId"`
	Timestamp        string          `json:"timestamp"`
	Cwd              string          `json:"cwd"`
	Provider         string          `json:"provider"`
	ModelID          string          `json:"modelId"`
	ThinkingLevel    string          `json:"thinkingLevel"`
	Summary          string          `json:"summary"`
	FirstKeptEntryID string          `json:"firstKeptEntryId"`
	TokensBefore     int64           `json:"tokensBefore"`
	FromID           string          `json:"fromId"`
	Name             string          `json:"name"`
	CustomType       string          `json:"customType"`
	RawContent       json.RawMessage `json:"content"`
	Display          bool            `json:"display"`
	Message          *piMessage      `json:"message"`
}

type piAggregate struct {
	SessionID    string
	SessionName  string
	Cwd          string
	Model        string
	StartedMs    int64
	LastMs       int64
	Tokens       TokenUsage
	ToolUsage    map[string]int
	MessageCount int
	FirstMessage string
	LastMessage  string
}

type piSeenEntry struct {
	mtime time.Time
	size  int64
	seen  time.Time
}

var (
	piSeenMu sync.Mutex
	piSeen   = map[string]piSeenEntry{} // jsonl path -> last parsed stat
)

func piSessionsRoot() string {
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		return filepath.Join(v, "sessions")
	}
	return filepath.Join(homeDir(), ".pi", "agent", "sessions")
}

func piText(blocks []piBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func parseRFC3339Ms(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// readPiSession parses a Pi JSONL file and resolves the active root-to-leaf branch.
func readPiSession(path string) (piLine, []piLine, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return piLine{}, nil, "", err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	var header piLine
	var entries []piLine
	var unIDName string
	for {
		line, tooLong, err := piReadLine(r)
		if !tooLong && len(line) > 0 {
			var rec piLine
			if json.Unmarshal(line, &rec) == nil {
				if rec.Type == "session" {
					header = rec
				} else {
					if rec.Type == "session_info" && rec.ID == "" && strings.TrimSpace(rec.Name) != "" {
						unIDName = strings.TrimSpace(rec.Name)
					}
					entries = append(entries, rec)
				}
			}
		}
		if err != nil {
			break
		}
	}
	active := piActiveEntries(entries)
	name := unIDName
	for _, rec := range active {
		if rec.Type == "session_info" && strings.TrimSpace(rec.Name) != "" {
			name = strings.TrimSpace(rec.Name)
		}
	}
	return header, active, name, nil
}

// piActiveEntries walks parentId links from the latest leaf entry back to root for JSONL v3 trees.
func piActiveEntries(entries []piLine) []piLine {
	if len(entries) == 0 {
		return nil
	}
	lastIdx := -1
	byID := make(map[string]piLine, len(entries))
	for i, e := range entries {
		if e.ID != "" {
			byID[e.ID] = e
			lastIdx = i
		}
	}
	if lastIdx < 0 {
		return entries
	}
	var chain []piLine
	visited := make(map[string]bool, len(entries))
	cur := entries[lastIdx]
	for {
		if visited[cur.ID] {
			break
		}
		visited[cur.ID] = true
		chain = append(chain, cur)
		if cur.ParentID == nil || *cur.ParentID == "" {
			break
		}
		parent, ok := byID[*cur.ParentID]
		if !ok {
			break
		}
		cur = parent
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// scanPiJSONL reads a Pi session file; lines over piLineMax are skipped. detail may be nil.
func scanPiJSONL(path string, det *SessionDetail, maxMessages int) (piAggregate, error) {
	agg := piAggregate{ToolUsage: map[string]int{}}
	header, active, sessionName, err := readPiSession(path)
	if err != nil {
		return agg, err
	}
	pending := map[string]*DetailTool{}
	var tools []*DetailTool
	if header.Type == "session" {
		agg.addRecord(&header, det, pending, &tools)
	}
	for i := range active {
		agg.addRecord(&active[i], det, pending, &tools)
	}
	if sessionName != "" {
		agg.SessionName = sessionName
	}
	if det != nil {
		for _, t := range tools {
			det.ToolCalls = append(det.ToolCalls, *t)
		}
		if maxMessages > 0 && len(det.Messages) > maxMessages {
			det.Messages = det.Messages[len(det.Messages)-maxMessages:]
		}
		if maxMessages > 0 && len(det.ToolCalls) > maxMessages {
			det.ToolCalls = det.ToolCalls[len(det.ToolCalls)-maxMessages:]
		}
	}
	return agg, nil
}

// piReadLine returns one line; an oversize line is drained and flagged.
func piReadLine(r *bufio.Reader) ([]byte, bool, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(buf)+len(chunk) > piLineMax {
			for isPrefix && err == nil {
				_, isPrefix, err = r.ReadLine()
			}
			return nil, true, err
		}
		buf = append(buf, chunk...)
		if err != nil || !isPrefix {
			return bytes.TrimRight(buf, "\r"), false, err
		}
	}
}

func (a *piAggregate) addRecord(rec *piLine, det *SessionDetail, pending map[string]*DetailTool, tools *[]*DetailTool) {
	ts := parseRFC3339Ms(rec.Timestamp)
	if ts > a.LastMs {
		a.LastMs = ts
	}
	switch rec.Type {
	case "session":
		a.SessionID, a.Cwd, a.StartedMs = rec.ID, rec.Cwd, ts
	case "model_change":
		if rec.ModelID != "" {
			a.Model = rec.ModelID
		}
	case "session_info":
		if s := strings.TrimSpace(rec.Name); s != "" {
			a.SessionName = s
		}
	case "message":
		if rec.Message != nil {
			a.addMessage(rec.Message, ts, det, pending, tools)
		}
	}
}

func (a *piAggregate) addMessage(m *piMessage, ts int64, det *SessionDetail, pending map[string]*DetailTool, tools *[]*DetailTool) {
	if m.Timestamp > a.LastMs {
		a.LastMs = m.Timestamp
	}
	switch m.Role {
	case "user", "assistant":
		a.MessageCount++
		text := piText(m.Content)
		if text != "" {
			if m.Role == "user" && a.FirstMessage == "" {
				a.FirstMessage = clipString(text, 400)
			}
			a.LastMessage = clipString(text, 400)
		}
		if m.Role == "assistant" {
			if m.Model != "" {
				a.Model = m.Model
			}
			a.Tokens.Input += m.Usage.Input
			a.Tokens.Output += m.Usage.Output
			a.Tokens.CacheRead += m.Usage.CacheRead
			a.Tokens.CacheCreate += m.Usage.CacheWrite
		}
		calls := 0
		for _, b := range m.Content {
			if b.Type != "toolCall" {
				continue
			}
			calls++
			a.ToolUsage[b.Name]++
			if det != nil {
				dt := &DetailTool{ID: b.ID, Name: b.Name, Ts: ts, Args: clipString(string(b.Arguments), piResultClip)}
				pending[b.ID] = dt
				*tools = append(*tools, dt)
			}
		}
		if det != nil {
			mts := m.Timestamp
			if mts == 0 {
				mts = ts
			}
			det.Messages = append(det.Messages, DetailMsg{Ts: mts, Role: m.Role, Text: clipString(text, piTextClip), ToolCount: calls, Model: m.Model})
		}
	case "toolResult":
		if det != nil {
			if dt := pending[m.ToolCallID]; dt != nil {
				dt.Result = clipString(piText(m.Content), piResultClip)
			}
		}
	}
}

// piItemsFor builds structured watched chat items and runs from a Pi JSONL session file.
func piItemsFor(threadID, path string) ([]*OItem, []*ORun, error) {
	header, active, _, err := readPiSession(path)
	if err != nil {
		return nil, nil, err
	}
	cwd := header.Cwd
	var items []*OItem
	var runs []*ORun
	var run *ORun
	pendingTools := map[string]*OItem{}
	lastAt := parseRFC3339Ms(header.Timestamp)
	lastStop := ""
	lastErr := ""

	closeRun := func(at int64, final bool) {
		if run == nil {
			return
		}
		switch {
		case lastStop == "error" || lastErr != "":
			run.Status = "failed"
		case lastStop == "aborted":
			run.Status = "interrupted"
		case final && len(pendingTools) > 0:
			run.Status = "running"
		default:
			run.Status = "completed"
		}
		if run.Status != "running" {
			if at < run.StartedAt {
				at = run.StartedAt
			}
			run.EndedAt = at
		}
	}

	addItem := func(suffix string, ts int64, it *OItem) {
		it.ID = threadID + "@" + suffix
		it.ThreadID = threadID
		if run != nil {
			it.RunID = run.ID
		}
		if it.StartedAt == 0 {
			it.StartedAt = ts
		}
		items = append(items, it)
	}

	ensureRun := func(eid, prompt string, ts int64) {
		if run != nil {
			return
		}
		run = &ORun{
			ID: threadID + "@" + eid, ThreadID: threadID, Index: len(runs),
			Prompt: prompt, Status: "running", StartedAt: ts,
		}
		runs = append(runs, run)
		lastStop, lastErr = "", ""
	}

	for idx, rec := range active {
		eid := firstOf(rec.ID, strconv.Itoa(idx))
		ts := parseRFC3339Ms(rec.Timestamp)
		if rec.Message != nil && rec.Message.Timestamp > 0 {
			ts = rec.Message.Timestamp
		}
		if ts > lastAt {
			lastAt = ts
		}
		switch rec.Type {
		case "compaction":
			label := "Context compacted"
			if rec.TokensBefore > 0 {
				label = fmt.Sprintf("Context compacted (%d tokens)", rec.TokensBefore)
			}
			addItem(eid, ts, &OItem{
				Kind: "other", Command: "compact", Status: "completed",
				Text: label, Output: strings.TrimSpace(rec.Summary), StartedAt: ts, EndedAt: ts,
			})
		case "branch_summary":
			addItem(eid, ts, &OItem{
				Kind: "other", Command: "branch_summary", Status: "completed",
				Text: "Branch summary", Output: strings.TrimSpace(rec.Summary), StartedAt: ts, EndedAt: ts,
			})
		case "custom_message":
			if rec.Display {
				if text := strings.TrimSpace(piText(parsePiContent(rec.RawContent))); text != "" {
					addItem(eid, ts, &OItem{
						Kind: "other", Command: firstOf(rec.CustomType, "custom"), Status: "completed",
						Text: text, StartedAt: ts, EndedAt: ts,
					})
				}
			}
		case "message":
			m := rec.Message
			if m == nil {
				continue
			}
			switch m.Role {
			case "user":
				text := strings.TrimSpace(piText(m.Content))
				if text == "" {
					continue
				}
				closeRun(lastAt, false)
				pendingTools = map[string]*OItem{}
				run = &ORun{
					ID: threadID + "@" + eid, ThreadID: threadID, Index: len(runs),
					Prompt: text, Status: "running", StartedAt: ts,
				}
				runs = append(runs, run)
				lastStop, lastErr = "", ""
				addItem(eid, ts, &OItem{Kind: "user", Status: "completed", Text: text, StartedAt: ts, EndedAt: ts})
			case "assistant":
				ensureRun(eid, "", ts)
				u := m.Usage
				if u.Input+u.Output+u.CacheRead+u.CacheWrite > 0 || (u.Cost != nil && u.Cost.Total > 0) {
					if run.Usage == nil {
						run.Usage = &OUsage{}
					}
					run.Usage.InTokens += u.Input + u.CacheRead + u.CacheWrite
					run.Usage.CachedIn += u.CacheRead
					run.Usage.OutTokens += u.Output
					if u.Cost != nil {
						run.Usage.CostUSD += u.Cost.Total
					}
				}
				lastStop, lastErr = m.StopReason, m.ErrorMessage
				for bi, b := range m.Content {
					switch b.Type {
					case "thinking":
						if s := strings.TrimSpace(firstOf(b.Thinking, b.Text)); s != "" {
							addItem(eid+".th."+strconv.Itoa(bi), ts, &OItem{
								Kind: "reasoning", Status: "completed", Text: s, StartedAt: ts, EndedAt: ts,
							})
						}
					case "text":
						if s := strings.TrimSpace(b.Text); s != "" {
							addItem(eid+".tx."+strconv.Itoa(bi), ts, &OItem{
								Kind: "agent", Status: "completed", Text: s, StartedAt: ts, EndedAt: ts,
							})
						}
					case "toolCall":
						var args map[string]any
						if len(b.Arguments) > 0 {
							_ = json.Unmarshal(b.Arguments, &args)
						}
						it := &OItem{Status: "started", StartedAt: ts}
						piFillTool(it, b.Name, args, cwd)
						callKey := firstOf(b.ID, strconv.Itoa(bi))
						addItem(eid+".tc."+callKey, ts, it)
						if b.ID != "" {
							pendingTools[b.ID] = it
						}
					}
				}
				if m.StopReason == "error" && strings.TrimSpace(m.ErrorMessage) != "" {
					addItem(eid+".err", ts, &OItem{
						Kind: "error", Status: "failed", Text: strings.TrimSpace(m.ErrorMessage), StartedAt: ts, EndedAt: ts,
					})
				}
			case "toolResult":
				out := strings.TrimSpace(piText(m.Content))
				if len(out) > orchOutputCap {
					out = out[len(out)-orchOutputCap:]
				}
				if it := pendingTools[m.ToolCallID]; it != nil {
					it.Output = out
					it.EndedAt = ts
					it.Status = "completed"
					if m.IsError {
						it.Status = "failed"
					}
					if it.Kind == "command" {
						code := 0
						if match := piExitCodeRe.FindStringSubmatch(out); match != nil {
							code, _ = strconv.Atoi(match[1])
						} else if m.IsError {
							code = 1
						}
						it.ExitCode = &code
					}
					delete(pendingTools, m.ToolCallID)
				}
			case "bashExecution":
				ensureRun(eid, m.Command, ts)
				status := "completed"
				if m.Cancelled || (m.ExitCode != nil && *m.ExitCode != 0) {
					status = "failed"
				}
				out := m.Output
				if len(out) > orchOutputCap {
					out = out[len(out)-orchOutputCap:]
				}
				addItem(eid, ts, &OItem{
					Kind: "command", Command: m.Command, Cwd: cwd, Text: m.Command,
					Output: out, ExitCode: m.ExitCode, Status: status, StartedAt: ts, EndedAt: ts,
				})
			case "branchSummary", "compactionSummary":
				if text := strings.TrimSpace(piText(m.Content)); text != "" {
					addItem(eid, ts, &OItem{
						Kind: "other", Command: m.Role, Status: "completed", Text: text, StartedAt: ts, EndedAt: ts,
					})
				}
			}
		}
	}
	closeRun(lastAt, true)
	return items, runs, nil
}

func piCollectFiles(age time.Duration) []string {
	root := piSessionsRoot()
	cutoff := time.Now().Add(-age)
	var out []string
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, d.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".jsonl") {
				fp := filepath.Join(root, d.Name(), f.Name())
				if st, err := os.Stat(fp); err == nil && st.ModTime().After(cutoff) {
					out = append(out, fp)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// piSync parses a file when its mtime or size changed since the last pass.
func piSync(s *Store, fp string) {
	st, err := os.Stat(fp)
	if err != nil {
		return
	}
	piSeenMu.Lock()
	prev, known := piSeen[fp]
	piSeen[fp] = piSeenEntry{mtime: st.ModTime(), size: st.Size(), seen: time.Now()}
	piSeenMu.Unlock()
	if known && prev.mtime.Equal(st.ModTime()) && prev.size == st.Size() {
		return
	}
	agg, err := scanPiJSONL(fp, nil, 0)
	if err != nil || agg.SessionID == "" {
		return
	}
	last := agg.LastMs
	if m := st.ModTime().UnixMilli(); m > last {
		last = m
	}
	kind := "update"
	if !known {
		kind = "seed"
	}
	in := UpsertInput{
		Tool: ToolPi, SessionID: agg.SessionID,
		Cwd: agg.Cwd, HasCwd: true,
		State: ClassifyAge(time.Now().UnixMilli() - last), HasState: true,
		EventKind: kind, EventText: agg.FirstMessage,
		LastActivityAtOverride: last,
		StartedAtOverride:      agg.StartedMs,
		TranscriptPath:         fp, HasTranscript: true,
	}
	t := agg.Tokens
	in.Tokens = &t
	if agg.FirstMessage != "" {
		in.FirstMessage, in.HasFirst = agg.FirstMessage, true
		in.Title, in.HasTitle = clipString(strings.TrimSpace(strings.SplitN(strings.TrimSpace(agg.FirstMessage), "\n", 2)[0]), 80), true
	}
	if agg.SessionName != "" {
		in.Title, in.HasTitle = clipString(agg.SessionName, 80), true
	}
	if agg.LastMessage != "" {
		in.Message, in.HasMessage = agg.LastMessage, true
	}
	if agg.Model != "" {
		in.Model, in.HasModel = agg.Model, true
	}
	in.MessageCountSet, in.HasMessageCount = agg.MessageCount, true
	s.Upsert(in)
}

func piPrune() {
	cut := time.Now().Add(-piSeenTTL)
	piSeenMu.Lock()
	for k, v := range piSeen {
		if v.seen.Before(cut) {
			delete(piSeen, k)
		}
	}
	piSeenMu.Unlock()
}

func startPiAdapter(s *Store) {
	if !pathExists(piSessionsRoot()) {
		return
	}
	scan := func(age time.Duration) {
		for _, fp := range piCollectFiles(age) {
			piSync(s, fp)
		}
	}
	scan(piScanAge)
	go func() {
		t := time.NewTicker(piPollEvery)
		defer t.Stop()
		for range t.C {
			scan(piTickAge)
			piPrune()
		}
	}()
}
