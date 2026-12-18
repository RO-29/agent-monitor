package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── agents started by a shell command ──

type childCand struct {
	id, cwd, prompt, originator string
	tool                        Tool
	started                     int64
	sess                        *Session
}

// crossHit is a cached command-to-child match; a miss (id "") expires at until, a hit never does.
type crossHit struct {
	id, cwd, basis string
	started, until int64
}

var crossMatchCache = struct {
	mu sync.Mutex
	m  map[string]crossHit
}{m: map[string]crossHit{}}

// crossStartWindow caps how long after its command a child may start; a child starts within seconds.
const crossStartWindow = 60_000

func (s *childScan) crossAgent(ref watchedRef, ch *SessionChild, c *childCall, used map[string]bool, now int64) {
	ch.Prompt = firstOf(ch.Prompt, commandPrompt(c.cmd, c.agent))
	ch.Description = firstOf(ch.Description, firstLine(ch.Prompt))
	dir := firstOf(cmdDir(c.cmd, c.cwd), c.cwd)
	end := c.endTs
	if !c.done || c.bg {
		if n, ok := s.notes[c.callID]; ok {
			end = n.ts
		} else {
			end = now
		}
	}
	to := min(end, c.ts+crossStartWindow)
	cacheKey := ref.Path + "|" + ch.Key
	var best *childCand
	basis := ""
	crossMatchCache.mu.Lock()
	h, hit := crossMatchCache.m[cacheKey]
	crossMatchCache.mu.Unlock()
	if hit && h.id == "" && now >= h.until {
		hit = false
	}
	if hit {
		if h.id != "" {
			best = &childCand{id: h.id, tool: c.agent, cwd: h.cwd, started: h.started, sess: sessionFor(h.id)}
			basis = h.basis
		}
	} else {
		best, basis = matchChild(crossCandidates(c.agent, dir, c.ts, to), used, dir, ch.Prompt, c.ts, to)
		h = crossHit{until: now + 60_000}
		if best != nil {
			h = crossHit{id: best.id, cwd: best.cwd, basis: basis, started: best.started}
		}
		crossMatchCache.mu.Lock()
		if len(crossMatchCache.m) > 2048 {
			crossMatchCache.m = map[string]crossHit{}
		}
		crossMatchCache.m[cacheKey] = h
		crossMatchCache.mu.Unlock()
	}
	ch.Status = "completed"
	switch {
	case c.failed:
		ch.Status = "failed"
	case !c.done || c.bg:
		ch.Status = "running"
		if n, ok := s.notes[c.callID]; ok && noteStatus(n.status) != "" {
			ch.Status, ch.EndedAt = noteStatus(n.status), n.ts
		} else if now-c.ts > 24*time.Hour.Milliseconds() {
			ch.Status = "stopped"
		}
	}
	ch.LinkBasis = "command"
	if best == nil {
		return
	}
	used[best.id] = true
	ch.SessionID, ch.LinkBasis = best.id, basis
	ch.Cwd = firstOf(best.cwd, ch.Cwd)
	if best.started > 0 {
		ch.StartedAt = best.started
	}
	sess := best.sess
	if sess == nil {
		sess = sessionFor(best.id)
	}
	callStatus := ch.Status
	ch.Status = ""
	fillFromSession(ch, sess)
	// The child's own transcript decides: a detached run outlives the command that started it.
	var mod int64
	if p := resolveWatched(best.id).Path; p != "" {
		if fi, err := os.Stat(p); err == nil {
			mod = fi.ModTime().UnixMilli()
		}
	}
	switch {
	case ch.Status == "running" || sess == nil && mod > 0 && now-mod < childLiveWindow.Milliseconds() && (c.bg || !c.done):
		ch.Status, ch.EndedAt = "running", 0
	case callStatus == "running":
		ch.Status, ch.EndedAt = "completed", max(mod, ch.EndedAt)
	default:
		ch.Status = callStatus
		ch.EndedAt = max(ch.EndedAt, mod)
	}
	if pp, _ := paneOf(ref.ID); ch.Pane != "" && ch.Pane == pp {
		ch.LinkBasis += " + pane"
	}
}

// matchChild prefers a matching inline prompt, then the command's folder, then the closest start.
func matchChild(cands []*childCand, used map[string]bool, dir, prompt string, from, to int64) (*childCand, string) {
	np := normPrompt(prompt)
	dir = strings.TrimRight(dir, "/")
	var best *childCand
	bestScore, bestDelta, inWindow := -1, int64(1<<62), 0
	for _, c := range cands {
		if used[c.id] || c.started < from-2000 || c.started > to+5000 {
			continue
		}
		inWindow++
		score := 0
		if np != "" && len(np) >= 8 {
			if nc := normPrompt(c.prompt); nc != "" && (strings.HasPrefix(nc, np[:min(len(np), len(nc))]) || strings.HasPrefix(np, nc[:min(len(np), len(nc))])) {
				score += 4
			}
		}
		if dir != "" && strings.TrimRight(c.cwd, "/") == dir {
			score += 2
		}
		d := abs64(c.started - from)
		if score > bestScore || score == bestScore && d < bestDelta {
			best, bestScore, bestDelta = c, score, d
		}
	}
	if best == nil {
		return nil, ""
	}
	if bestScore == 0 && (inWindow > 1 || best.started-from > 10_000) {
		return nil, ""
	}
	basis := "command + time"
	if bestScore&2 != 0 {
		basis += " + cwd"
	}
	if bestScore&4 != 0 {
		basis += " + prompt"
	}
	return best, basis
}

// crossCandidates lists sessions of the tool that started in [from, to]: the store first, then the transcripts on disk.
func crossCandidates(tool Tool, dir string, from, to int64) []*childCand {
	var out []*childCand
	seen := map[string]bool{}
	if store != nil {
		for _, s := range store.All() {
			if s.Tool == tool && s.StartedAt >= from-2000 && s.StartedAt <= to+5000 {
				seen[s.ID] = true
				out = append(out, &childCand{id: s.ID, tool: tool, cwd: s.Cwd, prompt: firstOf(s.FirstMessage, s.Title), started: s.StartedAt, sess: s})
			}
		}
	}
	var disk []*childCand
	if tool == ToolCodex {
		disk = codexRolloutsBetween(from-2000, to+5000)
	} else if dir != "" {
		disk = claudeTranscriptsBetween(dir, from-2000, to+5000)
	}
	for _, c := range disk {
		if !seen[c.id] {
			out = append(out, c)
		}
	}
	return out
}

var reRolloutName = regexp.MustCompile(`^rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})-(.+)\.jsonl$`)

func codexRolloutsBetween(from, to int64) []*childCand {
	if to-from > 7*24*time.Hour.Milliseconds() {
		from = to - 7*24*time.Hour.Milliseconds()
	}
	var out []*childCand
	days := map[string]bool{}
	for t := time.UnixMilli(from).Add(-24 * time.Hour); !t.After(time.UnixMilli(to).Add(24 * time.Hour)); t = t.Add(24 * time.Hour) {
		days[t.Format("2006/01/02")] = true
	}
	for d := range days {
		ents, _ := os.ReadDir(filepath.Join(codexHome(), "sessions", filepath.FromSlash(d)))
		for _, e := range ents {
			m := reRolloutName.FindStringSubmatch(e.Name())
			if m == nil {
				continue
			}
			t, err := time.ParseInLocation("2006-01-02T15-04-05", m[1], time.Local)
			if err != nil || t.UnixMilli() < from-1000 || t.UnixMilli() > to {
				continue
			}
			if c := codexCandFromFile(filepath.Join(codexHome(), "sessions", filepath.FromSlash(d), e.Name())); c != nil {
				out = append(out, c)
			}
		}
	}
	return out
}

func codexCandFromFile(path string) *childCand {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var c *childCand
	for i := 0; i < 40 && sc.Scan(); i++ {
		line := sc.Bytes()
		if c == nil {
			var rec codexLineRec
			if json.Unmarshal(line, &rec) != nil || rec.Type != "session_meta" {
				return nil
			}
			var meta struct {
				ID         string `json:"id"`
				Cwd        string `json:"cwd"`
				Originator string `json:"originator"`
				Timestamp  string `json:"timestamp"`
			}
			if json.Unmarshal(rec.Payload, &meta) != nil || meta.ID == "" {
				return nil
			}
			c = &childCand{id: sid(ToolCodex, meta.ID), tool: ToolCodex, cwd: meta.Cwd, originator: meta.Originator, started: firstNonZero(parseTimestamp(meta.Timestamp), parseTimestamp(rec.Timestamp))}
			continue
		}
		if t, _ := codexPromptLine(line); t != "" {
			c.prompt = t
			break
		}
	}
	return c
}

func claudeTranscriptsBetween(dir string, from, to int64) []*childCand {
	var out []*childCand
	for _, pd := range claudeProjectDirs(dir) {
		out = append(out, claudeTranscriptsIn(pd, from, to)...)
	}
	return out
}

func claudeTranscriptsIn(pd string, from, to int64) []*childCand {
	ents, _ := os.ReadDir(pd)
	var out []*childCand
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err != nil || info.ModTime().UnixMilli() < from {
			continue
		}
		c := claudeCandFromFile(filepath.Join(pd, e.Name()))
		if c != nil && c.started >= from && c.started <= to {
			out = append(out, c)
		}
	}
	return out
}

func claudeCandFromFile(path string) *childCand {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	c := &childCand{id: sid(ToolClaude, strings.TrimSuffix(filepath.Base(path), ".jsonl")), tool: ToolClaude}
	for i := 0; i < 60 && sc.Scan(); i++ {
		var j struct {
			Timestamp string `json:"timestamp"`
			Cwd       string `json:"cwd"`
		}
		line := sc.Bytes()
		if json.Unmarshal(line, &j) != nil {
			continue
		}
		if c.started == 0 {
			c.started = parseTimestamp(j.Timestamp)
		}
		c.cwd = firstOf(c.cwd, j.Cwd)
		if t, _ := claudePromptLine(line); t != "" {
			c.prompt = t
			break
		}
	}
	if c.started == 0 {
		return nil
	}
	return c
}

func firstNonZero(v ...int64) int64 {
	for _, x := range v {
		if x != 0 {
			return x
		}
	}
	return 0
}

// paneChildren lists other agents registered on the parent's tmux pane while the parent ran.
func paneChildren(ref watchedRef, pane string, used map[string]bool) []*SessionChild {
	if pane == "" || paneRegistry == nil {
		return nil
	}
	parent := sessionFor(ref.ID)
	if parent == nil {
		return nil
	}
	var out []*SessionChild
	for _, reg := range paneRegistry.List() {
		if reg.PaneID != pane || used[reg.AgentID] || reg.AgentID == ref.ID {
			continue
		}
		if reg.RegisteredAt < parent.StartedAt || reg.RegisteredAt > parent.LastActivityAt {
			continue
		}
		used[reg.AgentID] = true
		ch := &SessionChild{Key: reg.AgentID, Kind: "agent", Agent: string(reg.Tool), SessionID: reg.AgentID, Pane: pane, Cwd: reg.Cwd, StartedAt: reg.RegisteredAt, Status: "stopped", LinkBasis: "pane + time"}
		fillFromSession(ch, sessionFor(reg.AgentID))
		out = append(out, ch)
	}
	return out
}

// ── claude subagent files ──

type subagentMeta struct {
	AgentID      string
	Path         string // agent-<id>.jsonl
	AgentType    string `json:"agentType"`
	Description  string `json:"description"`
	ToolUseID    string `json:"toolUseId"`
	RequestShape string `json:"requestShape"`
	Model        string `json:"pickedEffortModel"`
	Finished     bool   `json:"finished"`
}

func readSubagentMetas(dir string) []*subagentMeta {
	if dir == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "agent-*.jsonl"))
	var out []*subagentMeta
	for _, jf := range files {
		m := &subagentMeta{Path: jf, AgentID: strings.TrimPrefix(strings.TrimSuffix(filepath.Base(jf), ".jsonl"), "agent-")}
		if raw, err := os.ReadFile(strings.TrimSuffix(jf, ".jsonl") + ".meta.json"); err == nil {
			_ = json.Unmarshal(raw, m)
		}
		out = append(out, m)
	}
	return out
}

func metaForAgent(metas []*subagentMeta, agentID string) *subagentMeta {
	for _, m := range metas {
		if m.AgentID == agentID {
			return m
		}
	}
	return nil
}

type nestedCall struct {
	owner, prompt string
	ts            int64
	bg            bool
}

type subagentStats struct {
	size, mod       int64
	firstTs, lastTs int64
	model           string
	tok             TokenUsage
	calls           map[string]*nestedCall
}

type subagentStatEntry struct {
	mu              sync.Mutex
	fi              os.FileInfo
	off             int64
	firstTs, lastTs int64
	model           string
	msgTok          map[string]TokenUsage
	calls           map[string]*nestedCall
	sawForkRef      bool
	skippedLaunch   bool
	snap            *subagentStats
}

var (
	bForkContextRef   = []byte(`"fork-context-ref"`)
	bForkBoilerplate  = []byte(`<fork-boilerplate>`)
	bIsSidechainWord  = []byte(`"isSidechain"`)
	reIsSidechainTrue = regexp.MustCompile(`"isSidechain"\s*:\s*true`)
	reForkBoilerplate = regexp.MustCompile(`(?is)<fork-boilerplate>.*?</fork-boilerplate>`)
)

func stripSidechainFlag(line []byte) []byte {
	if !bytes.Contains(line, bIsSidechainWord) {
		return line
	}
	if bytes.Contains(line, bIsSidechain) {
		return bytes.Replace(line, bIsSidechain, []byte(`"isSidechain":false`), 1)
	}
	return reIsSidechainTrue.ReplaceAll(line, []byte(`"isSidechain":false`))
}

func isForkContextRef(line []byte) bool {
	if !bytes.Contains(line, bForkContextRef) {
		return false
	}
	var h struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(line, &h) == nil && h.Type == "fork-context-ref"
}

// claudeForkLaunchLine detects the parent Agent/Task call copied into line 1 of a fork transcript.
func claudeForkLaunchLine(line []byte) (map[string]string, string, bool) {
	if claudeRecordKind(line) != claudeKindAsst {
		return nil, "", false
	}
	if !bytes.Contains(line, []byte("Agent")) && !bytes.Contains(line, []byte("Task")) {
		return nil, "", false
	}
	var j wClaudeLine
	if json.Unmarshal(line, &j) != nil || j.Type != "assistant" || j.Message == nil {
		return nil, "", false
	}
	var parts []wClaudePart
	if json.Unmarshal(j.Message.Content, &parts) != nil || len(parts) == 0 {
		return nil, "", false
	}
	prompts := map[string]string{}
	first := ""
	for _, p := range parts {
		if p.Type != "tool_use" || (p.Name != "Agent" && p.Name != "Task") {
			continue
		}
		pr := strings.TrimSpace(firstOf(claudeStr(p.Input, "prompt"), claudeStr(p.Input, "description")))
		if p.ID != "" {
			prompts[p.ID] = pr
		}
		if first == "" && pr != "" {
			first = pr
		}
	}
	if len(prompts) == 0 {
		return nil, "", false
	}
	return prompts, first, true
}

func cleanForkDirective(raw string) string {
	s := reForkBoilerplate.ReplaceAllString(raw, "")
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "Your directive:"); ok {
		s = strings.TrimSpace(rest)
	}
	return s
}

// claudeForkPromptLine extracts the opening directive from a fork transcript's boot user line.
func claudeForkPromptLine(line []byte, sawForkRef bool, launchPrompts map[string]string, fallback string) (string, int64, bool) {
	if !bytes.Contains(line, []byte("tool_result")) {
		return "", 0, false
	}
	hasBoilerplate := bytes.Contains(line, bForkBoilerplate)
	if !sawForkRef && !hasBoilerplate {
		return "", 0, false
	}
	var j wClaudeLine
	if json.Unmarshal(line, &j) != nil || j.Type != "user" || j.Message == nil || j.IsMeta || j.IsCompactSummary {
		return "", 0, false
	}
	var parts []wClaudePart
	if json.Unmarshal(j.Message.Content, &parts) != nil {
		return "", 0, false
	}
	var hasResult bool
	var matchedPrompt string
	var texts []string
	for _, p := range parts {
		if p.Type == "tool_result" {
			hasResult = true
			if matchedPrompt == "" && launchPrompts != nil {
				matchedPrompt = launchPrompts[p.ToolUseID]
			}
		} else if p.Type == "text" {
			t := cleanForkDirective(p.Text)
			if t != "" && !claudeLooksLikeMeta(t) {
				texts = append(texts, t)
			}
		}
	}
	if !hasResult {
		return "", 0, false
	}
	prompt := strings.TrimSpace(strings.Join(texts, "\n"))
	if prompt == "" {
		prompt = firstOf(matchedPrompt, fallback, "Fork")
	}
	return prompt, parseTimestamp(j.Timestamp), true
}

// readSubagentFinished reports whether the sibling .meta.json marks this subagent finished.
func readSubagentFinished(jsonlPath string) bool {
	metaPath := strings.TrimSuffix(jsonlPath, ".jsonl") + ".meta.json"
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var m struct {
		Finished bool `json:"finished"`
	}
	return json.Unmarshal(b, &m) == nil && m.Finished
}

var subagentStatCache = struct {
	mu sync.Mutex
	m  map[string]*subagentStatEntry
}{m: map[string]*subagentStatEntry{}}

var bTimestampKey = []byte(`"timestamp":"`)

// quickTimestamp reads an ISO timestamp field without full JSON decoding.
func quickTimestamp(line []byte) int64 {
	if len(line) > 1024 {
		if ts := quickTimestampIn(line[:512]); ts > 0 {
			return ts
		}
		if ts := quickTimestampIn(line[len(line)-512:]); ts > 0 {
			return ts
		}
		return quickTimestampIn(line[480 : len(line)-480])
	}
	return quickTimestampIn(line)
}

func quickTimestampIn(b []byte) int64 {
	i := bytes.Index(b, bTimestampKey)
	if i < 0 {
		return 0
	}
	s := b[i+len(bTimestampKey):]
	end := bytes.IndexByte(s, '"')
	if end <= 0 || end > 40 {
		return 0
	}
	return parseTimestamp(string(s[:end]))
}

// subagentStatsFor sums a subagent transcript's usage incrementally, returning an immutable snapshot.
func subagentStatsFor(path string) *subagentStats {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	subagentStatCache.mu.Lock()
	e := subagentStatCache.m[path]
	if e == nil {
		if len(subagentStatCache.m) > 512 {
			subagentStatCache.m = map[string]*subagentStatEntry{}
		}
		e = &subagentStatEntry{}
		subagentStatCache.m[path] = e
	}
	subagentStatCache.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	mod := st.ModTime().UnixMilli()
	if e.snap != nil && e.snap.size == st.Size() && e.snap.mod == mod {
		return e.snap
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if e.fi == nil || !os.SameFile(e.fi, st) || st.Size() < e.off || st.ModTime().Before(e.fi.ModTime()) {
		e.off, e.firstTs, e.lastTs, e.model = 0, 0, 0, ""
		e.msgTok = map[string]TokenUsage{}
		e.calls = map[string]*nestedCall{}
		e.sawForkRef, e.skippedLaunch = false, false
	}
	e.fi = st
	type slimAsst struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Message   *struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input       int64 `json:"input_tokens"`
				Output      int64 `json:"output_tokens"`
				CacheRead   int64 `json:"cache_read_input_tokens"`
				CacheCreate int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	end, _ := forEachLine(f, e.off, st.Size(), func(_ int64, line []byte) {
		if len(line) == 0 {
			if e.sawForkRef && !e.skippedLaunch {
				e.skippedLaunch = true
			}
			return
		}
		if !e.sawForkRef && e.firstTs == 0 && isForkContextRef(line) {
			e.sawForkRef = true
			return
		}
		if claudeRecordKind(line) != claudeKindAsst {
			if e.sawForkRef && !e.skippedLaunch {
				e.skippedLaunch = true
			}
			if ts := quickTimestamp(line); ts > 0 {
				if e.firstTs == 0 {
					e.firstTs = ts
				}
				e.lastTs = max(e.lastTs, ts)
			}
			return
		}
		if e.sawForkRef && !e.skippedLaunch {
			e.skippedLaunch = true
			if _, _, ok := claudeForkLaunchLine(line); ok {
				return
			}
		}
		hasSpawn := bytes.Contains(line, bNameAgent) || bytes.Contains(line, bNameTask)
		if !hasSpawn {
			var j slimAsst
			if json.Unmarshal(line, &j) != nil {
				return
			}
			if ts := parseTimestamp(j.Timestamp); ts > 0 {
				if e.firstTs == 0 {
					e.firstTs = ts
				}
				e.lastTs = max(e.lastTs, ts)
			}
			m := j.Message
			if m == nil || j.Type != "assistant" {
				return
			}
			if m.Model != "" && m.Model != "<synthetic>" {
				e.model = m.Model
			}
			if u := m.Usage; u != nil {
				e.msgTok[firstOf(m.ID, strconv.Itoa(len(e.msgTok)))] = TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheCreate: u.CacheCreate}
			}
			return
		}
		var j wClaudeLine
		if json.Unmarshal(line, &j) != nil {
			return
		}
		ts := parseTimestamp(j.Timestamp)
		if ts > 0 {
			if e.firstTs == 0 {
				e.firstTs = ts
			}
			e.lastTs = max(e.lastTs, ts)
		}
		m := j.Message
		if m == nil || j.Type != "assistant" {
			return
		}
		if m.Model != "" && m.Model != "<synthetic>" {
			e.model = m.Model
		}
		if u := m.Usage; u != nil {
			e.msgTok[firstOf(m.ID, strconv.Itoa(len(e.msgTok)))] = TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheCreate: u.CacheCreate}
		}
		var parts []wClaudePart
		_ = json.Unmarshal(m.Content, &parts)
		for _, p := range parts {
			if p.Type == "tool_use" && (p.Name == "Agent" || p.Name == "Task") {
				e.calls[p.ID] = &nestedCall{prompt: firstOf(claudeStr(p.Input, "prompt"), claudeStr(p.Input, "description")), ts: ts, bg: p.Input["run_in_background"] == true}
			}
		}
	})
	e.off = end
	snap := &subagentStats{
		size: st.Size(), mod: mod, firstTs: e.firstTs, lastTs: e.lastTs, model: e.model,
		calls: make(map[string]*nestedCall, len(e.calls)),
	}
	for _, u := range e.msgTok {
		snap.tok.Input += u.Input
		snap.tok.Output += u.Output
		snap.tok.CacheRead += u.CacheRead
		snap.tok.CacheCreate += u.CacheCreate
	}
	for k, v := range e.calls {
		cp := *v
		snap.calls[k] = &cp
	}
	e.snap = snap
	return snap
}

// subItemsCap caps the items of one subagent transcript response; More says older ones were left out.
const subItemsCap = 400

// subTranscript is the incremental parse of one subagent transcript.
type subTranscript struct {
	mu                sync.Mutex
	fi                os.FileInfo
	p                 *wParser
	sawForkRef        bool
	skippedLaunch     bool
	forkLaunchPrompt  string
	forkLaunchPrompts map[string]string
	lastUse           time.Time // guarded by subTranscripts.mu
}

var subTranscripts = struct {
	mu sync.Mutex
	m  map[string]*subTranscript
}{m: map[string]*subTranscript{}}

func subTranscriptFor(path string) *subTranscript {
	subTranscripts.mu.Lock()
	defer subTranscripts.mu.Unlock()
	s := subTranscripts.m[path]
	if s == nil {
		if len(subTranscripts.m) >= watchedCacheMax {
			oldK := ""
			var old time.Time
			for k, v := range subTranscripts.m {
				if oldK == "" || v.lastUse.Before(old) {
					oldK, old = k, v.lastUse
				}
			}
			delete(subTranscripts.m, oldK)
		}
		s = &subTranscript{}
		subTranscripts.m[path] = s
	}
	s.lastUse = time.Now()
	return s
}

// subagentItems parses a Claude subagent transcript into chat items; its lines are sidechain lines.
// after>=0 returns only what changed at or after that byte cursor, like /items.
func subagentItems(ref watchedRef, agentID string, after int64) (*WatchedItems, error) {
	if ref.Tool != ToolClaude || strings.ContainsAny(agentID, `/\.`) || agentID == "" {
		return nil, os.ErrNotExist
	}
	path := filepath.Join(filepath.Dir(ref.Path), strings.TrimSuffix(filepath.Base(ref.Path), ".jsonl"), "subagents", "agent-"+agentID+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	thread := ref.ID + "/agent-" + agentID
	s := subTranscriptFor(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	reset := false
	if s.p == nil || s.fi == nil || !os.SameFile(s.fi, st) || st.Size() < s.p.off || st.ModTime().Before(s.fi.ModTime()) {
		reset = s.p != nil
		s.p = &wParser{tool: ToolClaude, thread: thread, ix: &wIndex{}, pending: map[string]*wItem{}, cwd: ref.Cwd, dup: map[string]int64{}, bgByID: map[string]*wItem{}}
		s.fi = nil
		s.sawForkRef, s.skippedLaunch = false, false
		s.forkLaunchPrompt, s.forkLaunchPrompts = "", nil
	}
	if s.fi == nil || st.Size() != s.fi.Size() || !st.ModTime().Equal(s.fi.ModTime()) {
		p := s.p
		end, err := forEachLine(f, p.off, st.Size(), func(off int64, line []byte) {
			line = stripSidechainFlag(line)
			if p.cur == nil {
				if len(line) == 0 {
					if s.sawForkRef && !s.skippedLaunch {
						s.skippedLaunch = true
					}
					return
				}
				if isForkContextRef(line) {
					s.sawForkRef = true
					return
				}
				if s.sawForkRef && !s.skippedLaunch {
					s.skippedLaunch = true
					if prompts, first, ok := claudeForkLaunchLine(line); ok {
						s.forkLaunchPrompts = prompts
						s.forkLaunchPrompt = first
						return
					}
				}
				if t, _ := claudePromptLine(line); t != "" {
					p.ix.starts = append(p.ix.starts, off)
					p.line(off, line)
					return
				}
				if prompt, ts, ok := claudeForkPromptLine(line, s.sawForkRef, s.forkLaunchPrompts, s.forkLaunchPrompt); ok {
					p.ix.starts = append(p.ix.starts, off)
					p.si = len(p.ix.starts)
					p.startTurn(off, ts, prompt)
					return
				}
				if claudeRecordKind(line) == claudeKindAsst {
					prompt := s.forkLaunchPrompt
					ts := quickTimestamp(line)
					p.ix.starts = append(p.ix.starts, off)
					p.si = len(p.ix.starts)
					p.startTurn(off, ts, prompt)
					if prompt != "" && p.cur != nil && p.cur.user != nil {
						p.cur.user.it.ID = p.thread + "@" + strconv.FormatInt(off, 10) + ".prompt"
					} else if p.cur != nil {
						p.cur.items, p.cur.user = p.cur.items[:0], nil
					}
					p.claudeLine(off, line, false)
				}
				return
			}
			if t, _ := claudePromptLine(line); t != "" {
				p.ix.starts = append(p.ix.starts, off)
			}
			p.line(off, line)
		})
		if err != nil {
			s.p = nil
			return nil, err
		}
		p.off, p.ix.off = end, end
	}
	s.fi = st
	out := &WatchedItems{ID: thread, Agent: ToolClaude, Items: []*OItem{}, Runs: []*ORun{}, Cursor: s.p.off}
	if after > s.p.off || (reset && after >= 0) {
		out.Reset, after = true, -1
	}
	s.p.collect(out, after, -1, -1)
	if len(out.Items) > subItemsCap {
		out.Items, out.More = out.Items[len(out.Items)-subItemsCap:], true
		out.Reset = out.Reset || after >= 0
	}
	// Every run goes out each time: a subagent has few, and the quiet check below changes them without a new line.
	out.Runs = out.Runs[:0]
	hasRunning := false
	for _, t := range s.p.turns {
		r := *t.run
		if r.Status == "running" {
			hasRunning = true
		}
		out.Runs = append(out.Runs, &r)
	}
	// A subagent ends with a hand-back call or .meta.json finished=true, not always end_turn.
	if hasRunning && (time.Since(st.ModTime()) > childLiveWindow || readSubagentFinished(path)) {
		for _, r := range out.Runs {
			if r.Status == "running" {
				r.Status, r.EndedAt = "completed", max(r.StartedAt, st.ModTime().UnixMilli())
			}
		}
	}
	return out, nil
}
