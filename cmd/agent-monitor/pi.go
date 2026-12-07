package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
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
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type piMessage struct {
	Role       string    `json:"role"`
	Content    []piBlock `json:"content"`
	Model      string    `json:"model"`
	ToolCallID string    `json:"toolCallId"`
	ToolName   string    `json:"toolName"`
	Timestamp  int64     `json:"timestamp"`
	Usage      struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       *struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

type piLine struct {
	Type      string     `json:"type"`
	ID        string     `json:"id"`
	Timestamp string     `json:"timestamp"`
	Cwd       string     `json:"cwd"`
	ModelID   string     `json:"modelId"`
	Message   *piMessage `json:"message"`
}

type piAggregate struct {
	SessionID    string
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

// scanPiJSONL reads a Pi session file; lines over piLineMax are skipped. detail may be nil.
func scanPiJSONL(path string, det *SessionDetail, maxMessages int) (piAggregate, error) {
	agg := piAggregate{ToolUsage: map[string]int{}}
	f, err := os.Open(path)
	if err != nil {
		return agg, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	pending := map[string]*DetailTool{}
	var tools []*DetailTool
	for {
		line, tooLong, err := piReadLine(r)
		if !tooLong && len(line) > 0 {
			agg.addLine(line, det, pending, &tools)
		}
		if err != nil {
			break
		}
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

func (a *piAggregate) addLine(line []byte, det *SessionDetail, pending map[string]*DetailTool, tools *[]*DetailTool) {
	var rec piLine
	if json.Unmarshal(line, &rec) != nil {
		return
	}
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
