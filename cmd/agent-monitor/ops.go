package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ── child links: Claude subagents, Codex subagents, Codex runs started by a Bash call ──

type ChildLink struct {
	Parent string `json:"parent"` // parent store id
	Child  string `json:"child"`  // child store id
	Kind   string `json:"kind"`   // subagent | delegated
	SpanID string `json:"spanId,omitempty"`
	Ts     int64  `json:"ts"`
}

var reCodexExec = regexp.MustCompile(`(^|[\s/;&|(])codex\s+(exec|e)(\s|$)`)

var childCache = struct {
	sync.Mutex
	at    int64
	links []ChildLink
}{}

const childLookback = 3 * 24 * time.Hour

func invalidateChildLinks() {
	childCache.Lock()
	childCache.links = nil
	childCache.at = 0
	childCache.Unlock()
}

// childLinks returns every parent→child link among recent sessions, cached for 30 s.
func childLinks() []ChildLink {
	childCache.Lock()
	defer childCache.Unlock()
	now := time.Now().UnixMilli()
	if childCache.links != nil && now-childCache.at < 30_000 {
		return childCache.links
	}
	childCache.links = computeChildLinks(store.All(), now)
	childCache.at = now
	return childCache.links
}

func computeChildLinks(sessions []*Session, now int64) []ChildLink {
	links := []ChildLink{}
	used := map[string]bool{}
	var codex []*Session
	for _, s := range sessions {
		if s.Tool == ToolCodex {
			codex = append(codex, s)
			if p := firstOf(codexSubagentParentOf(s.SessionID), codexParentOf(s.SessionID)); p != "" {
				links = append(links, ChildLink{Parent: "codex:" + p, Child: s.ID, Kind: "subagent", Ts: s.StartedAt})
				used[s.ID] = true
			}
		}
	}
	links = append(links, cursorChildLinks()...)
	sort.Slice(codex, func(i, j int) bool { return codex[i].StartedAt < codex[j].StartedAt })
	cutoff := now - childLookback.Milliseconds()
	for _, s := range sessions {
		if s.Tool != ToolClaude || s.LastActivityAt < cutoff {
			continue
		}
		for _, call := range codexCallsOf(s) {
			var c *Session
			if d := cmdDir(call.cmd, s.Cwd); d != "" {
				c = matchCodexRun(codex, used, d, call.ts)
			} else {
				c = matchCodexRun(codex, used, s.Cwd, call.ts)
			}
			if c == nil {
				c = matchCodexByTime(codex, used, call.ts)
			}
			if c != nil {
				used[c.ID] = true
				links = append(links, ChildLink{Parent: s.ID, Child: c.ID, Kind: "delegated", SpanID: call.spanID, Ts: call.ts})
			}
		}
	}
	pruneCodexCalls(now)
	return links
}

// codexCall is a Bash call in a Claude trace that runs codex exec.
type codexCall struct {
	spanID string
	ts     int64
	cmd    string
}

// codexCalls keeps a scan of each session's files; a growing transcript costs only its new lines.
var codexCalls = struct {
	sync.Mutex
	m map[string]*codexScan
}{m: map[string]*codexScan{}}

type codexFileCursor struct {
	off   int64
	size  int64
	mtime int64
	ino   uint64
	dev   uint64
}

type codexScan struct {
	files         map[string]codexFileCursor
	seen          map[string]bool // tool_use ids, since a forked subagent replays its parent's
	calls         []codexCall
	at            int64
	path          string
	lastAct       int64
	state         State
	scanned       bool
	subDirChecked bool
	subDirMtime   int64
	subDirScanAt  int64
	subFiles      []string
}

const (
	codexReaderBufSize     = 64 << 10
	codexMaxPooledLine     = 128 << 10
	codexSettledAgeMs      = 5 * 60_000
	codexSettledSubCheckMs = 60_000
)

var (
	codexScanOpens   atomic.Int64 // test hook: counts transcript file opens in scanCodexCalls
	scanCodexLinesFn = scanCodexLines

	codexReaderPool = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, codexReaderBufSize) },
	}
	codexLinePool = sync.Pool{
		New: func() any { b := make([]byte, 0, 16<<10); return &b },
	}

	codexBWord       = []byte("codex")
	codexBToolUse    = []byte(`"tool_use"`)
	codexBCommand    = []byte(`"command"`)
	codexBUnicode    = []byte(`\u`)
	codexBBash       = []byte(`"Bash"`)
	codexBShell      = []byte(`"shell"`)
	codexBExecCmd    = []byte(`"exec_command"`)
	codexBLocalShell = []byte(`"local_shell"`)
)

func pruneCodexCalls(now int64) {
	codexCalls.Lock()
	for id, e := range codexCalls.m {
		if now-e.at > childLookback.Milliseconds() {
			delete(codexCalls.m, id)
		}
	}
	codexCalls.Unlock()
}

func cloneCodexCalls(calls []codexCall) []codexCall {
	if len(calls) == 0 {
		return nil
	}
	return append([]codexCall(nil), calls...)
}

func codexSubagentFiles(sc *codexScan, s *Session) ([]string, bool) {
	subDir := filepath.Join(filepath.Dir(s.TranscriptPath), s.SessionID, "subagents")
	dirSt, err := os.Stat(subDir)
	if err != nil {
		if os.IsNotExist(err) {
			sc.subDirChecked = true
			sc.subDirMtime = 0
			sc.subFiles = nil
			return nil, true
		}
		return sc.subFiles, false
	}
	dirMtime := dirSt.ModTime().UnixNano()
	if sc.subDirChecked && sc.subDirMtime == dirMtime && time.Since(dirSt.ModTime()) >= 2*time.Second {
		return sc.subFiles, true
	}
	entries, err := os.ReadDir(subDir)
	if err != nil {
		return sc.subFiles, false
	}
	var sub []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			sub = append(sub, filepath.Join(subDir, e.Name()))
		}
	}
	sc.subDirChecked = true
	sc.subDirMtime = dirMtime
	sc.subFiles = sub
	return sub, true
}

// codexCallsOf finds Bash calls that run codex exec without a full trace, which cost tens of MB per session.
func codexCallsOf(s *Session) []codexCall {
	if s.TranscriptPath == "" {
		return nil
	}
	if tr := peekTrace(s.ID); tr != nil {
		return codexCallsInTrace(tr) // a trace already in memory costs nothing more
	}
	now := time.Now().UnixMilli()
	codexCalls.Lock()
	defer codexCalls.Unlock()
	sc := codexCalls.m[s.ID]
	if sc == nil {
		sc = &codexScan{files: map[string]codexFileCursor{}, seen: map[string]bool{}}
		codexCalls.m[s.ID] = sc
	}
	sc.at = now
	if sc.path != "" && sc.path != s.TranscriptPath {
		sc.files = map[string]codexFileCursor{}
		sc.seen = map[string]bool{}
		sc.calls = nil
		sc.scanned = false
		sc.subDirChecked = false
		sc.subDirMtime = 0
		sc.subDirScanAt = 0
		sc.subFiles = nil
	}
	// Settled sessions skip main-file stats and only re-check subagents periodically within childLookback.
	settled := sc.scanned && sc.path == s.TranscriptPath && sc.lastAct == s.LastActivityAt && sc.state == s.State &&
		(s.State == StateCompleted || s.State == StateAbandoned) &&
		s.LastActivityAt > 0 && now-s.LastActivityAt > codexSettledAgeMs
	if settled {
		if now-s.LastActivityAt > childLookback.Milliseconds() || now-sc.subDirScanAt < codexSettledSubCheckMs {
			return cloneCodexCalls(sc.calls)
		}
		sub, subOK := codexSubagentFiles(sc, s)
		if subOK {
			sc.subDirScanAt = now
		}
		if len(sub) == 0 {
			return cloneCodexCalls(sc.calls)
		}
		grew := false
		for _, fp := range sub {
			st, err := os.Stat(fp)
			if err != nil {
				sc.subDirScanAt = 0
				continue
			}
			size, mtime := st.Size(), st.ModTime().UnixNano()
			ino, dev := fileInoDev(st)
			cur, ok := sc.files[fp]
			if ok && size == cur.size && mtime == cur.mtime && ino == cur.ino && dev == cur.dev {
				continue
			}
			if size == 0 && (!ok || cur.off == 0) {
				sc.files[fp] = codexFileCursor{size: 0, mtime: mtime, ino: ino, dev: dev}
				continue
			}
			if ok && (ino != cur.ino || dev != cur.dev || size < cur.size || size < cur.off) {
				allFiles := make([]string, 0, 1+len(sub))
				allFiles = append(allFiles, s.TranscriptPath)
				allFiles = append(allFiles, sub...)
				sc.files = map[string]codexFileCursor{}
				sc.seen = map[string]bool{}
				sc.calls = nil
				sc.scanned = rescanCodexCalls(allFiles, sc) && subOK
				return cloneCodexCalls(sc.calls)
			}
			grew = true
			if !scanCodexCalls(fp, sc, size, mtime, ino, dev) {
				sc.subDirScanAt = 0
			}
		}
		if grew {
			sort.SliceStable(sc.calls, func(i, j int) bool { return sc.calls[i].ts < sc.calls[j].ts })
		}
		return cloneCodexCalls(sc.calls)
	}
	sub, subOK := codexSubagentFiles(sc, s)
	files := make([]string, 0, 1+len(sub))
	files = append(files, s.TranscriptPath)
	files = append(files, sub...)
	grew := false
	allOK := subOK
	for _, fp := range files {
		st, err := os.Stat(fp)
		if err != nil {
			allOK = false
			continue
		}
		size, mtime := st.Size(), st.ModTime().UnixNano()
		ino, dev := fileInoDev(st)
		cur, ok := sc.files[fp]
		if ok && size == cur.size && mtime == cur.mtime && ino == cur.ino && dev == cur.dev {
			continue
		}
		if size == 0 && (!ok || cur.off == 0) {
			sc.files[fp] = codexFileCursor{size: 0, mtime: mtime, ino: ino, dev: dev}
			continue
		}
		if ok && (ino != cur.ino || dev != cur.dev || size < cur.size || size < cur.off) {
			sc.files = map[string]codexFileCursor{}
			sc.seen = map[string]bool{}
			sc.calls = nil
			rescanOK := rescanCodexCalls(files, sc) && subOK
			sc.path = s.TranscriptPath
			sc.lastAct = s.LastActivityAt
			sc.state = s.State
			sc.scanned = rescanOK
			if rescanOK {
				sc.subDirScanAt = now
			}
			return cloneCodexCalls(sc.calls)
		}
		grew = true
		if !scanCodexCalls(fp, sc, size, mtime, ino, dev) {
			allOK = false
		}
	}
	if grew {
		sort.SliceStable(sc.calls, func(i, j int) bool { return sc.calls[i].ts < sc.calls[j].ts })
	}
	sc.path = s.TranscriptPath
	sc.lastAct = s.LastActivityAt
	sc.state = s.State
	sc.scanned = allOK
	if allOK {
		sc.subDirScanAt = now
	}
	return cloneCodexCalls(sc.calls)
}

func codexCallsInTrace(tr *SessionTrace) []codexCall {
	var calls []codexCall
	for _, sp := range tr.Spans {
		if sp.Kind != "tool" || sp.Fam != "bash" {
			continue
		}
		cmd := sp.Res
		if !reCodexExec.MatchString(cmd) {
			full := tr.io.args(sp.ID)
			if !strings.Contains(full, "codex") || !reCodexExec.MatchString(full) {
				continue
			}
			cmd = full
		}
		calls = append(calls, codexCall{spanID: sp.ID, ts: sp.Ts, cmd: strings.Clone(cmd)})
	}
	return calls
}

func rescanCodexCalls(files []string, sc *codexScan) bool {
	allOK := true
	for _, fp := range files {
		st, err := os.Stat(fp)
		if err != nil {
			allOK = false
			continue
		}
		size, mtime := st.Size(), st.ModTime().UnixNano()
		ino, dev := fileInoDev(st)
		if size == 0 {
			sc.files[fp] = codexFileCursor{size: 0, mtime: mtime, ino: ino, dev: dev}
			continue
		}
		if !scanCodexCalls(fp, sc, size, mtime, ino, dev) {
			allOK = false
		}
	}
	sort.SliceStable(sc.calls, func(i, j int) bool { return sc.calls[i].ts < sc.calls[j].ts })
	return allOK
}

func hasCodexBashTool(line []byte) bool {
	if !bytes.Contains(line, codexBToolUse) {
		return false
	}
	if bytes.Contains(line, codexBUnicode) {
		return true
	}
	return bytes.Contains(line, codexBWord) &&
		bytes.Contains(line, codexBCommand) &&
		(bytes.Contains(line, codexBBash) ||
			bytes.Contains(line, codexBShell) ||
			bytes.Contains(line, codexBExecCmd) ||
			bytes.Contains(line, codexBLocalShell))
}

// scanCodexLines reads complete lines in [from, to) with pooled buffers to avoid per-scan 1 MiB allocs.
func scanCodexLines(f *os.File, from, to int64, fn func(line []byte)) (int64, error) {
	if from >= to {
		return from, nil
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, err
	}
	br := codexReaderPool.Get().(*bufio.Reader)
	br.Reset(io.LimitReader(f, to-from))
	defer func() {
		br.Reset(nil)
		codexReaderPool.Put(br)
	}()
	var overflow []byte
	var overflowPtr *[]byte
	defer func() {
		if overflowPtr != nil && cap(overflow) <= codexMaxPooledLine {
			*overflowPtr = overflow[:0]
			codexLinePool.Put(overflowPtr)
		}
	}()
	off := from
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			off += int64(len(frag))
			line := frag[:len(frag)-1]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if len(line) > 0 {
				fn(line)
			}
			continue
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				return off, nil
			}
			return off, err
		}
		if overflowPtr == nil {
			overflowPtr = codexLinePool.Get().(*[]byte)
			overflow = (*overflowPtr)[:0]
		} else {
			overflow = overflow[:0]
		}
		n := len(frag)
		overflow = append(overflow, frag...)
		tooBig := n > watchedLineMax
		for errors.Is(err, bufio.ErrBufferFull) {
			frag, err = br.ReadSlice('\n')
			n += len(frag)
			if !tooBig {
				if n > watchedLineMax {
					tooBig = true
					overflow = nil
					overflowPtr = nil
				} else {
					overflow = append(overflow, frag...)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return off, nil
			}
			return off, err
		}
		off += int64(n)
		if tooBig {
			continue
		}
		line := overflow
		if len(line) > 0 && line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) > 0 {
			fn(line)
		}
	}
}

func scanCodexCalls(fp string, sc *codexScan, size, mtime int64, ino, dev uint64) bool {
	codexScanOpens.Add(1)
	f, err := os.Open(fp)
	if err != nil {
		return false
	}
	defer f.Close()
	off, err := scanCodexLinesFn(f, sc.files[fp].off, size, func(line []byte) {
		if !hasCodexBashTool(line) {
			return
		}
		var j struct {
			Timestamp any `json:"timestamp"`
			Message   struct {
				Content []struct {
					Type  string          `json:"type"`
					ID    string          `json:"id"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &j) != nil {
			return
		}
		for _, b := range j.Message.Content {
			if b.Type != "tool_use" || b.ID == "" || sc.seen[b.ID] || toolFamily(b.Name) != "bash" {
				continue
			}
			var in struct {
				Command string `json:"command"`
			}
			if len(b.Input) == 0 || json.Unmarshal(b.Input, &in) != nil {
				continue
			}
			if reCodexExec.MatchString(in.Command) {
				sc.seen[b.ID] = true
				sc.calls = append(sc.calls, codexCall{spanID: spanID("s", b.ID), ts: parseTimestamp(j.Timestamp), cmd: in.Command})
			}
		}
	})
	if err != nil {
		// Keep parsed offset to avoid duplicates; invalidate size/mtime so the next call retries.
		sc.files[fp] = codexFileCursor{off: off, size: -1, mtime: 0, ino: ino, dev: dev}
		return false
	}
	sc.files[fp] = codexFileCursor{off: off, size: size, mtime: mtime, ino: ino, dev: dev}
	return true
}

var reCdDir = regexp.MustCompile(`(?:^|&&|;)\s*cd\s+("[^"]+"|'[^']+'|\S+)|\s(?:-C|--cd)\s+("[^"]+"|'[^']+'|\S+)`)

// cmdDir returns the directory a command runs Codex in (cd <dir> or -C <dir>), resolved against cwd.
func cmdDir(cmd, cwd string) string {
	m := reCdDir.FindStringSubmatch(cmd)
	if m == nil {
		return ""
	}
	d := strings.Trim(firstOf(m[1], m[2]), `"'`)
	switch {
	case strings.HasPrefix(d, "~"):
		d = homeDir() + d[1:]
	case !strings.HasPrefix(d, "/"):
		d = strings.TrimRight(cwd, "/") + "/" + d
	}
	return filepath.Clean(d)
}

// matchCodexByTime accepts a Codex run in any folder only when exactly one started 0 to 10 s after ts.
func matchCodexByTime(codex []*Session, used map[string]bool, ts int64) *Session {
	var hit *Session
	for _, c := range codex {
		if d := c.StartedAt - ts; !used[c.ID] && d >= 0 && d <= 10_000 {
			if hit != nil {
				return nil
			}
			hit = c
		}
	}
	return hit
}

// matchCodexRun picks the Codex session in the same cwd that started closest after ts (within 20 s).
func matchCodexRun(codex []*Session, used map[string]bool, cwd string, ts int64) *Session {
	cwd = strings.TrimRight(cwd, "/")
	var best *Session
	for _, c := range codex {
		if used[c.ID] || strings.TrimRight(c.Cwd, "/") != cwd {
			continue
		}
		d := c.StartedAt - ts
		if d < -2000 || d > 20_000 {
			continue
		}
		if best == nil || abs64(d) < abs64(best.StartedAt-ts) {
			best = c
		}
	}
	return best
}

// ── thread helpers ──

type threadView struct {
	threads  []Thread
	threadOf map[string]string
	byID     map[string]*Session
	idx      map[string]int // thread id → index
}

func loadThreads() *threadView {
	sessions := store.All()
	kept := sessions[:0:0]
	for _, s := range sessions {
		// Codex memories sessions, and the Claude-hook twin of a Cursor CLI chat, are not threads of their own.
		if !codexInternalCwd(s.Tool, s.Cwd) && !(s.Tool == ToolClaude && s.TranscriptPath == "" && cursorChatExists(s.SessionID)) && !cursorEcho(s) {
			kept = append(kept, s)
		}
	}
	sessions = dropCursorProcessTwins(kept)
	threads, threadOf := computeThreads(sessions, panesBySession())
	byID := map[string]*Session{}
	for _, s := range sessions {
		byID[s.ID] = s
	}
	attachTraceSummaries(threads, byID)
	idx := map[string]int{}
	for i, t := range threads {
		idx[t.ID] = i
	}
	return &threadView{threads: threads, threadOf: threadOf, byID: byID, idx: idx}
}

func (v *threadView) threadFor(sessionID string) string {
	if t := v.threadOf[sessionID]; t != "" {
		return t
	}
	return sessionID
}

func (v *threadView) thread(id string) *Thread {
	if i, ok := v.idx[v.threadFor(id)]; ok {
		return &v.threads[i]
	}
	return nil
}

type ThreadV3 struct {
	Thread
	ParentThread   string `json:"parentThread,omitempty"`
	ChildKind      string `json:"childKind,omitempty"`
	ChildCount     int    `json:"childCount"`
	ChildAttention int    `json:"childAttention"`
	ChildErrors    int    `json:"childErrors"`
	Approvals      int    `json:"approvals"`
	LiveActivity   string `json:"liveActivity,omitempty"`
	LiveStatus     string `json:"liveStatus,omitempty"`
	LiveName       string `json:"liveName,omitempty"`
	ClaudeUDSReady bool   `json:"claudeUdsReady,omitempty"`
	Profile        string `json:"profile,omitempty"` // Claude config dir name of the newest session, when not the default
	Account        string `json:"account,omitempty"` // its masked login, when this machine has several
	DrivenID       string `json:"drivenId,omitempty"`
	// Handover on a driven row with a native session: "driven" or "terminal"; TerminalSession names the session then.
	Handover        string `json:"handover,omitempty"`
	TerminalSession string `json:"terminalSession,omitempty"`
	// Kind "driven" marks an orchestrator thread row (id = drivenId); watched rows leave it empty.
	Kind     string      `json:"kind,omitempty"`
	Status   string      `json:"status,omitempty"`
	Group    string      `json:"group,omitempty"` // a driven thread's server group: need, working, ready or settled
	Phase    string      `json:"phase,omitempty"` // needs-you, working, ready or done, from threadPhase
	Mark     *threadMark `json:"mark,omitempty"`  // pin, done and snooze of a watched thread
	SpendUSD float64     `json:"spendUsd,omitempty"`
	V4Fields
}

// parentage maps child thread → (parent thread, kind) for links whose threads differ.
func (v *threadView) parentage(links []ChildLink) map[string][2]string {
	out := map[string][2]string{}
	for _, l := range links {
		pt, ct := v.threadFor(l.Parent), v.threadFor(l.Child)
		if pt == ct || v.thread(pt) == nil || v.thread(ct) == nil {
			continue
		}
		if _, ok := out[ct]; !ok {
			out[ct] = [2]string{pt, l.Kind}
		}
	}
	return out
}

func liveActivity(s *Session) string {
	if s == nil {
		return ""
	}
	switch s.State {
	case StateAwaitingPermission:
		return firstOf(s.PermissionMessage, "waiting for permission")
	case StateAwaitingInput:
		return firstOf(clipString(firstLine(s.LastMessage), 140), "waiting for input")
	case StateRunning:
		if n := len(s.RecentEvents); n > 0 {
			return clipString(firstLine(s.RecentEvents[n-1].Text), 140)
		}
	}
	return clipString(firstLine(s.LastMessage), 140)
}

func pendingBySession() map[string]int {
	if pendingApprovalsFn == nil {
		return map[string]int{}
	}
	return pendingApprovalsFn()
}

// pendingApprovalsFn is set by approvals.go (store id → pending count).
var pendingApprovalsFn func() map[string]int

// threadsV3All returns every thread, children included, with parentage and approval counts.
func threadsV3All(v *threadView) []ThreadV3 {
	par := v.parentage(childLinks())
	pend := pendingBySession()
	need, today := needSet(), startOfDay(time.Now())
	out := make([]ThreadV3, 0, len(v.threads))
	pos := map[string]int{}
	for _, t := range v.threads {
		tv := ThreadV3{Thread: t, DrivenID: orchDrivenFor(t.Sessions)}
		for _, sid := range t.Sessions {
			tv.Approvals += pend[sid]
		}
		if tv.Approvals > 0 {
			tv.Attention = true
		}
		if n := len(t.Sessions); n > 0 {
			lastSess := v.byID[t.Sessions[n-1]]
			tv.LiveActivity = liveActivity(lastSess)
			if lastSess != nil && lastSess.Tool == ToolClaude {
				if live, ok := lookupClaudeLiveCached(lastSess.SessionID, ""); ok {
					tv.LiveStatus = live.Status
					tv.LiveName = live.Name
					tv.ClaudeUDSReady = live.MessagingReady
				}
			}
		}
		if p, ok := par[t.ID]; ok {
			tv.ParentThread, tv.ChildKind = p[0], p[1]
		}
		tv.Phase = threadPhase(&tv, v.byID, need, today)
		if m := markOf(t.ID); m != (threadMark{}) {
			tv.Mark = &m
		}
		pos[t.ID] = len(out)
		out = append(out, tv)
	}
	for i := range out {
		p := out[i].ParentThread
		if p == "" {
			continue
		}
		if j, ok := pos[p]; ok {
			out[j].ChildCount++
			if out[i].Attention {
				out[j].ChildAttention++
			}
			out[j].ChildErrors += out[i].Errors
		}
	}
	return out
}

type ChildInfo struct {
	ThreadID  string `json:"threadId"`
	SessionID string `json:"sessionId"`
	Kind      string `json:"kind"`
	SpanID    string `json:"spanId,omitempty"`
	Ts        int64  `json:"ts"`
	Title     string `json:"title"`
	State     State  `json:"state"`
	Tool      string `json:"tool"`
	Errors    int    `json:"errors"`
	Attention bool   `json:"attention"`
	Outcome   string `json:"outcome,omitempty"`
}

type ParentInfo struct {
	ThreadID  string `json:"threadId"`
	SessionID string `json:"sessionId"`
	SpanID    string `json:"spanId,omitempty"`
	Ts        int64  `json:"ts"`
	Title     string `json:"title"`
	Kind      string `json:"kind"`
}

func childrenOf(threadID string) (*ParentInfo, []ChildInfo) {
	v := loadThreads()
	th := v.thread(threadID)
	if th == nil {
		return nil, nil
	}
	members := map[string]bool{}
	for _, s := range th.Sessions {
		members[s] = true
	}
	pend := pendingBySession()
	var parent *ParentInfo
	kids := []ChildInfo{}
	seen := map[string]bool{}
	for _, l := range childLinks() {
		switch {
		case members[l.Parent] && !members[l.Child]:
			ct := v.thread(l.Child)
			c := v.byID[l.Child]
			if ct == nil || c == nil || seen[l.Child] {
				continue
			}
			seen[l.Child] = true
			kids = append(kids, ChildInfo{ThreadID: ct.ID, SessionID: l.Child, Kind: l.Kind, SpanID: l.SpanID, Ts: l.Ts,
				Title: ct.Title, State: c.State, Tool: string(c.Tool), Errors: ct.Errors,
				Attention: ct.Attention || pend[l.Child] > 0, Outcome: ct.LastOutcome})
		case members[l.Child] && !members[l.Parent] && parent == nil:
			pt := v.thread(l.Parent)
			if pt == nil {
				continue
			}
			parent = &ParentInfo{ThreadID: pt.ID, SessionID: l.Parent, SpanID: l.SpanID, Ts: l.Ts, Title: pt.Title, Kind: l.Kind}
		}
	}
	sort.Slice(kids, func(i, j int) bool { return kids[i].Ts < kids[j].Ts })
	return parent, kids
}

// ── cross-agent trace for one turn ──

type TraceRow struct {
	ID      string `json:"id"`
	Depth   int    `json:"depth"`
	Kind    string `json:"kind"`  // turn | tool | agent | child | wait
	Agent   string `json:"agent"` // claude | codex | subagent
	Name    string `json:"name"`
	Res     string `json:"res,omitempty"`
	Ts      int64  `json:"ts"`
	Dur     int64  `json:"dur"`
	Err     bool   `json:"err,omitempty"`
	Wait    bool   `json:"wait,omitempty"`
	Fam     string `json:"fam,omitempty"`
	Child   string `json:"child,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Session string `json:"session"` // owning store id, for /api/trace/<session>/span/<id>
	By      string `json:"by,omitempty"`
}

type CrossTrace struct {
	SessionID string           `json:"sessionId"`
	ThreadID  string           `json:"threadId"`
	Turn      int              `json:"turn"`
	Turns     int              `json:"turns"`
	Prompt    string           `json:"prompt"`
	Rows      []TraceRow       `json:"rows"`
	ByAgent   map[string]int64 `json:"byAgent"`
	WallMs    int64            `json:"wallMs"`
	WorkMs    int64            `json:"workMs"`
	WaitMs    int64            `json:"waitMs"`
	Errors    int              `json:"errors"`
	Agents    int              `json:"agents"`
	From      int64            `json:"from"`
	To        int64            `json:"to"`
}

// waitIntervalsFn is set by approvals.go: decided approval intervals for a store id.
var waitIntervalsFn func(sessionID string, from, to int64) [][2]int64

func agentOf(s *Session) string {
	if s == nil {
		return "claude"
	}
	return string(s.Tool)
}

// turnBounds returns the start of every turn in a trace (user prompt time, else turn span time).
func turnBounds(tr *SessionTrace) ([]int64, []string) {
	var starts []int64
	var prompts []string
	pending := ""
	for _, sp := range tr.Spans {
		if sp.Depth != 0 {
			continue
		}
		switch sp.Kind {
		case "user":
			pending = sp.Text
		case "turn":
			starts = append(starts, sp.Ts)
			prompts = append(prompts, pending)
			pending = ""
		}
	}
	return starts, prompts
}

func buildCrossTrace(sessionID string, turn int) *CrossTrace {
	s := store.Get(sessionID)
	if s == nil {
		return nil
	}
	tr := buildTrace(s)
	if tr == nil {
		return nil
	}
	starts, prompts := turnBounds(tr)
	if len(starts) == 0 {
		return &CrossTrace{SessionID: sessionID, Rows: []TraceRow{}, ByAgent: map[string]int64{}}
	}
	if turn < 0 || turn >= len(starts) {
		turn = len(starts) - 1
	}
	from := starts[turn]
	to := tr.LastTs
	if turn+1 < len(starts) {
		to = starts[turn+1]
	}
	v := loadThreads()
	ct := &CrossTrace{SessionID: sessionID, ThreadID: v.threadFor(sessionID), Turn: turn, Turns: len(starts), Prompt: prompts[turn], ByAgent: map[string]int64{}, From: from}
	agent := agentOf(s)
	childBySpan := map[string]ChildLink{}
	for _, l := range childLinks() {
		if l.Parent == sessionID && l.SpanID != "" {
			childBySpan[l.SpanID] = l
		}
	}
	agents := map[string]bool{agent: true}
	end := from
	ct.Rows = append(ct.Rows, TraceRow{ID: "root", Depth: 0, Kind: "turn", Agent: agent, Name: "turn " + strconv.Itoa(turn+1), Ts: from, Prompt: prompts[turn], Session: sessionID})
	for _, sp := range tr.Spans {
		if sp.Depth == 0 || sp.Ts < from || sp.Ts >= to {
			continue
		}
		a := agent
		if sp.Kind == "agent" || sp.Fam == "agent" {
			a = "subagent"
		}
		if sp.Depth > 1 && strings.HasPrefix(sp.Parent, "a") {
			a = "subagent"
		}
		row := TraceRow{ID: sp.ID, Depth: sp.Depth, Kind: sp.Kind, Agent: a, Name: sp.Name, Res: sp.Res, Ts: sp.Ts, Dur: sp.Dur, Err: sp.Err, Fam: sp.Fam, Child: sp.Child, Session: sessionID, By: sp.By}
		ct.Rows = append(ct.Rows, row)
		if sp.Err {
			ct.Errors++
		}
		if sp.Depth == 1 {
			ct.ByAgent[a] += sp.Dur
			agents[a] = true
		}
		if e := sp.Ts + sp.Dur; e > end {
			end = e
		}
		if l, ok := childBySpan[sp.ID]; ok {
			if c := store.Get(l.Child); c != nil {
				if ctr := buildTrace(c); ctr != nil {
					ca := agentOf(c)
					agents[ca] = true
					ct.Rows = append(ct.Rows, TraceRow{ID: "child:" + c.ID, Depth: sp.Depth + 1, Kind: "child", Agent: ca, Name: firstOf(v.thread(c.ID).titleOr(), firstOf(c.Title, "child run")), Ts: ctr.FirstTs, Dur: ctr.LastTs - ctr.FirstTs, Child: c.ID, Thread: v.threadFor(c.ID), Session: c.ID})
					for _, csp := range ctr.Spans {
						if csp.Depth == 0 || csp.Depth > 2 {
							continue
						}
						ct.Rows = append(ct.Rows, TraceRow{ID: csp.ID, Depth: sp.Depth + 1 + csp.Depth, Kind: csp.Kind, Agent: ca, Name: csp.Name, Res: csp.Res, Ts: csp.Ts, Dur: csp.Dur, Err: csp.Err, Fam: csp.Fam, Session: c.ID})
						if csp.Err {
							ct.Errors++
						}
						if csp.Depth == 1 {
							ct.ByAgent[ca] += csp.Dur
						}
						if e := csp.Ts + csp.Dur; e > end {
							end = e
						}
					}
				}
			}
		}
	}
	if waitIntervalsFn != nil {
		for _, iv := range waitIntervalsFn(sessionID, from, to) {
			ct.Rows = append(ct.Rows, TraceRow{ID: "wait:" + strconv.FormatInt(iv[0], 10), Depth: 1, Kind: "wait", Agent: agent, Name: "waiting for you", Ts: iv[0], Dur: iv[1] - iv[0], Wait: true, Session: sessionID})
			ct.WaitMs += iv[1] - iv[0]
		}
		ct.ByAgent["wait"] = ct.WaitMs
	}
	ct.To = end
	ct.WallMs = end - from
	for k, ms := range ct.ByAgent {
		if k != "wait" {
			ct.WorkMs += ms
		}
	}
	ct.Rows[0].Dur = ct.WallMs
	ct.Agents = len(agents)
	return ct
}

func (t *Thread) titleOr() string {
	if t == nil {
		return ""
	}
	return t.Title
}

// ── timeline (Gantt) ──

type TimelineBar struct {
	From  int64  `json:"from"`
	To    int64  `json:"to"`
	Kind  string `json:"kind"` // work | wait | idle | error
	Agent string `json:"agent"`
}

type TimelineLane struct {
	ThreadID    string          `json:"threadId"`
	Title       string          `json:"title"`
	Agent       string          `json:"agent"`
	State       State           `json:"state"`
	Parent      string          `json:"parent,omitempty"`
	ChildKind   string          `json:"childKind,omitempty"`
	StartTurnTs int64           `json:"startTurnTs,omitempty"`
	Errors      int             `json:"errors"`
	Outcome     string          `json:"outcome,omitempty"`
	Bars        []TimelineBar   `json:"bars"`
	Display     string          `json:"display,omitempty"`
	Density     []DensityBucket `json:"density,omitempty"`
	Kind        string          `json:"kind,omitempty"` // "stack" for a collapsed stack lane
	Stack       *LaneStack      `json:"stack,omitempty"`
	Members     []string        `json:"members,omitempty"`
	DrivenID    string          `json:"drivenId,omitempty"`
}

const idleFoldMs = 20 * 60_000

func buildTimeline(dayStart, dayEnd int64, stacks bool) map[string]any {
	v := loadThreads()
	links := childLinks()
	par := v.parentage(links)
	startOf := map[string]int64{}
	for _, l := range links {
		ct := v.threadFor(l.Child)
		if _, ok := startOf[ct]; !ok {
			startOf[ct] = l.Ts
		}
	}
	lanes := []TimelineLane{}
	var waitTotal int64
	for _, t := range v.threads {
		if t.LastAt < dayStart || t.StartedAt > dayEnd || orchDrivenFor(t.Sessions) != "" {
			continue
		}
		lane := TimelineLane{ThreadID: t.ID, Title: t.Title, State: t.State, Errors: t.Errors, Outcome: t.LastOutcome,
			Display: displayTitle(t.Title, repoBase(t.Cwd), firstPromptOf(v, t.Sessions))}
		if p, ok := par[t.ID]; ok {
			lane.Parent, lane.ChildKind, lane.StartTurnTs = p[0], p[1], startOf[t.ID]
		}
		for _, sid := range t.Sessions {
			s := v.byID[sid]
			if s == nil || s.LastActivityAt < dayStart || s.StartedAt > dayEnd {
				continue
			}
			agent := agentOf(s)
			if lane.Agent == "" {
				lane.Agent = agent
			}
			tr := buildTrace(s)
			if tr == nil {
				continue
			}
			lane.Bars = append(lane.Bars, workBars(tr, agent, dayStart, dayEnd)...)
			lane.Density = append(lane.Density, densityOf(tr.Spans, dayStart, dayEnd)...)
			if waitIntervalsFn != nil {
				for _, iv := range waitIntervalsFn(sid, dayStart, dayEnd) {
					lane.Bars = append(lane.Bars, TimelineBar{From: iv[0], To: iv[1], Kind: "wait", Agent: agent})
					waitTotal += iv[1] - iv[0]
				}
			}
		}
		if len(lane.Bars) == 0 {
			continue
		}
		sort.Slice(lane.Bars, func(i, j int) bool { return lane.Bars[i].From < lane.Bars[j].From })
		if len(t.Sessions) > 1 {
			lane.Density = sumDensity(lane.Density)
		}
		lanes = append(lanes, lane)
	}
	now := time.Now().UnixMilli()
	dl, dw := drivenLanes(dayStart, dayEnd, now)
	lanes = append(lanes, dl...)
	waitTotal += dw
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].Bars[0].From < lanes[j].Bars[0].From })
	if stacks {
		lanes = collapseStacks(lanes, enrichV4(append(withoutDriven(threadsV3All(v)), drivenRowsV3(now)...), v, now))
	}
	return map[string]any{"from": dayStart, "to": dayEnd, "lanes": orderLanes(lanes), "waitMs": waitTotal}
}

// workBars merges turn and tool spans into work intervals; gaps over idleFoldMs become idle bars.
func workBars(tr *SessionTrace, agent string, from, to int64) []TimelineBar {
	return workBarsOf(workSpansOf(tr, 0), agent, from, to)
}

func workBarsOf(spans []workSpan, agent string, from, to int64) []TimelineBar {
	type iv struct{ a, b int64 }
	var ivs []iv
	var errs []TimelineBar
	for _, sp := range spans {
		a, b := sp.ts, sp.ts+max(sp.dur, 1000)
		if b < from || a > to {
			continue
		}
		ivs = append(ivs, iv{max(a, from), min(b, to)})
		if sp.err {
			errs = append(errs, TimelineBar{From: sp.ts, To: sp.ts + max(sp.dur, 30_000), Kind: "error", Agent: agent})
		}
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].a < ivs[j].a })
	var out []TimelineBar
	for _, x := range ivs {
		if n := len(out); n > 0 && x.a-out[n-1].To <= 2*60_000 {
			if x.b > out[n-1].To {
				out[n-1].To = x.b
			}
			continue
		} else if n > 0 && x.a-out[n-1].To > idleFoldMs {
			out = append(out, TimelineBar{From: out[n-1].To, To: x.a, Kind: "idle", Agent: agent})
		}
		out = append(out, TimelineBar{From: x.a, To: x.b, Kind: "work", Agent: agent})
	}
	return append(out, errs...)
}

// orderLanes puts each child lane right under its parent.
func orderLanes(lanes []TimelineLane) []TimelineLane {
	kids := map[string][]TimelineLane{}
	present := map[string]bool{}
	for _, l := range lanes {
		present[l.ThreadID] = true
	}
	var tops []TimelineLane
	for _, l := range lanes {
		if l.Parent != "" && present[l.Parent] {
			kids[l.Parent] = append(kids[l.Parent], l)
		} else {
			tops = append(tops, l)
		}
	}
	out := make([]TimelineLane, 0, len(lanes))
	var add func(l TimelineLane)
	add = func(l TimelineLane) {
		out = append(out, l)
		for _, k := range kids[l.ThreadID] {
			add(k)
		}
	}
	for _, t := range tops {
		add(t)
	}
	return out
}

// ── monitors ──

type Monitor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Condition string `json:"condition"`
	State     string `json:"state"` // ok | warn | alert
	Detail    string `json:"detail"`
	Link      string `json:"link,omitempty"`
	Since     int64  `json:"since,omitempty"`
}

// Extra signals set by other parts; nil means not available.
var (
	pendingApprovalAgesFn func() []struct {
		SessionID string
		Since     int64
	}
	repeatErrorsFn func(since int64) []struct {
		Sig, Sample, SessionID string
		Count                  int
	}
	repeatDeniesFn func(since int64) []struct {
		SessionID, Summary string
		Count              int
	}
)

var monState = struct {
	sync.Mutex
	list    []Monitor
	cost    []costSample
	started bool
}{}

type costSample struct {
	at    int64
	total float64
}

func evalMonitors(now int64) []Monitor {
	sessions := store.All()
	v := loadThreads()
	link := func(sid string) string { return "/t/" + v.threadFor(sid) }
	var out []Monitor

	wait := Monitor{ID: "waiting", Name: "Waiting on you", Condition: "a prompt waits for you longer than 5 min", State: "ok"}
	var oldest int64
	var oldestSID string
	consider := func(sid string, since int64) {
		if now-since > 5*60_000 && (oldest == 0 || since < oldest) {
			oldest, oldestSID = since, sid
		}
	}
	if pendingApprovalAgesFn != nil {
		for _, p := range pendingApprovalAgesFn() {
			consider(p.SessionID, p.Since)
		}
	}
	for _, s := range sessions {
		if s.State == StateAwaitingPermission || s.State == StateAwaitingInput {
			consider(s.ID, s.LastActivityAt)
		}
	}
	if oldest > 0 {
		wait.State, wait.Detail, wait.Link, wait.Since = "alert", titleOf(v, oldestSID)+" · "+humanDur(now-oldest), link(oldestSID), oldest
	}
	out = append(out, wait)

	stuck := Monitor{ID: "stuck", Name: "Stuck thread", Condition: "running, no new activity for 10 min", State: "ok"}
	for _, s := range sessions {
		if s.State == StateRunning && now-s.LastActivityAt > 10*60_000 && now-s.LastActivityAt < 6*3600_000 {
			stuck.State, stuck.Detail, stuck.Link = "warn", titleOf(v, s.ID)+" · quiet "+humanDur(now-s.LastActivityAt), link(s.ID)
			break
		}
	}
	out = append(out, stuck)

	ctx := Monitor{ID: "context", Name: "Context pressure", Condition: "a live session above 90% of its context window", State: "ok"}
	for _, s := range sessions {
		if s.State != StateRunning && s.State != StateIdle && s.State != StateAwaitingInput && s.State != StateAwaitingPermission {
			continue
		}
		if sum := cachedSummary(s); sum != nil && sum.ContextWindow > 0 && float64(sum.ContextUsed) > 0.9*float64(sum.ContextWindow) {
			ctx.State, ctx.Detail, ctx.Link = "warn", titleOf(v, s.ID)+" · "+strconv.Itoa(int(100*sum.ContextUsed/sum.ContextWindow))+"%", link(s.ID)
			break
		}
	}
	out = append(out, ctx)

	spend := Monitor{ID: "spend", Name: "Spend rate", Condition: "more than $25 per hour across agents", State: "ok"}
	var total float64
	for _, s := range sessions {
		if now-s.LastActivityAt > 26*3600_000 {
			continue
		}
		if sum := cachedSummary(s); sum != nil {
			total += sum.CostUSD
		}
	}
	monState.cost = append(monState.cost, costSample{now, total})
	for len(monState.cost) > 1 && now-monState.cost[0].at > 3600_000 {
		monState.cost = monState.cost[1:]
	}
	if first := monState.cost[0]; now-first.at > 10*60_000 {
		rate := (total - first.total) * 3600_000 / float64(now-first.at)
		if rate < 0 {
			rate = 0
		}
		spend.Detail = "$" + strconv.FormatFloat(rate, 'f', 2, 64) + " per hour"
		switch {
		case rate > 25:
			spend.State = "alert"
		case rate > 15:
			spend.State = "warn"
		}
	} else {
		spend.Detail = "measuring"
	}
	out = append(out, spend)

	rep := Monitor{ID: "repeat-error", Name: "Same failure again", Condition: "one error signature 3 times in 1 hour", State: "ok"}
	if repeatErrorsFn != nil {
		if errs := repeatErrorsFn(now - 3600_000); len(errs) > 0 && errs[0].Count >= 3 {
			rep.State, rep.Detail, rep.Link = "alert", clipString(errs[0].Sample, 90)+" · "+strconv.Itoa(errs[0].Count)+"×", link(errs[0].SessionID)
		}
	} else {
		rep.Detail = "needs the search index"
	}
	out = append(out, rep)

	den := Monitor{ID: "repeat-deny", Name: "Repeat denies", Condition: "the same request denied twice in 1 hour", State: "ok"}
	if repeatDeniesFn != nil {
		if ds := repeatDeniesFn(now - 3600_000); len(ds) > 0 && ds[0].Count >= 2 {
			den.State, den.Detail, den.Link = "warn", titleOf(v, ds[0].SessionID)+" · "+clipString(ds[0].Summary, 60), link(ds[0].SessionID)
		}
	} else {
		den.Detail = "needs approvals"
	}
	out = append(out, den)
	return out
}

func titleOf(v *threadView, sid string) string {
	if t := v.thread(sid); t != nil {
		return clipString(t.Title, 60)
	}
	return sid
}

func humanDur(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d >= time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h " + strconv.Itoa(int(d.Minutes())%60) + "m"
	case d >= time.Minute:
		return strconv.Itoa(int(d.Minutes())) + "m"
	default:
		return strconv.Itoa(int(d.Seconds())) + "s"
	}
}

func startMonitorLoop() {
	monState.Lock()
	if monState.started {
		monState.Unlock()
		return
	}
	monState.started = true
	monState.Unlock()
	go func() {
		for {
			tick()
			time.Sleep(30 * time.Second)
		}
	}()
}

func tick() {
	monState.Lock()
	prev := map[string]string{}
	for _, m := range monState.list {
		prev[m.ID] = m.State
	}
	list := evalMonitors(time.Now().UnixMilli())
	monState.list = list
	monState.Unlock()
	for _, m := range list {
		if p, ok := prev[m.ID]; ok && p != m.State {
			publishV3("monitor", "monitor", m)
		}
	}
	tickUserMonitors(time.Now().UnixMilli())
}

func currentMonitors() []Monitor {
	monState.Lock()
	defer monState.Unlock()
	if monState.list == nil {
		monState.list = evalMonitors(time.Now().UnixMilli())
	}
	return append([]Monitor(nil), monState.list...)
}

// ── intelligence ──

func buildIntel(from, to int64) map[string]any {
	v := loadThreads()
	workByAgent := map[string]int64{}
	timeByFam := map[string]int64{}
	spendByRepo := map[string]float64{}
	estimated := false
	type shipped struct {
		Kind   string `json:"kind"`
		Label  string `json:"label"`
		Ref    string `json:"ref"`
		Thread string `json:"thread"`
		Ts     int64  `json:"ts"`
	}
	ships := []shipped{}
	threadsActive := 0
	var waitMs int64
	for _, t := range v.threads {
		if t.LastAt < from || t.StartedAt > to {
			continue
		}
		threadsActive++
		for _, sid := range t.Sessions {
			s := v.byID[sid]
			if s == nil || s.LastActivityAt < from || s.StartedAt > to {
				continue
			}
			tr := buildTrace(s)
			if tr == nil {
				continue
			}
			agent := agentOf(s)
			for _, sp := range tr.Spans {
				if sp.Ts < from || sp.Ts > to {
					continue
				}
				switch {
				case sp.Kind == "turn":
					workByAgent[agent] += sp.Dur
				case sp.Depth == 1 && sp.Kind == "tool":
					timeByFam[sp.Fam] += sp.Dur
				case sp.Depth == 1 && sp.Kind == "agent":
					timeByFam["subagent"] += sp.Dur
				}
			}
			for _, seg := range tr.Segments {
				span := seg.ToTs - seg.FromTs
				if span <= 0 || seg.ToTs < from || seg.FromTs > to {
					continue
				}
				overlap := min(seg.ToTs, to) - max(seg.FromTs, from)
				spendByRepo[repoName(s.Cwd)] += seg.UsdEst * float64(overlap) / float64(span)
			}
			if tr.CostEstimated {
				estimated = true
			}
			for _, o := range tr.Outputs {
				if o.Ts >= from && o.Ts <= to {
					ships = append(ships, shipped{o.Kind, o.Label, o.Ref, t.ID, o.Ts})
				}
			}
			if waitIntervalsFn != nil {
				for _, iv := range waitIntervalsFn(sid, from, to) {
					waitMs += iv[1] - iv[0]
				}
			}
		}
	}
	sort.Slice(ships, func(i, j int) bool { return ships[i].Ts > ships[j].Ts })
	if len(ships) > 40 {
		ships = ships[:40]
	}
	type repeat struct {
		Sig     string `json:"sig"`
		Sample  string `json:"sample"`
		Session string `json:"session"`
		Thread  string `json:"thread"`
		Count   int    `json:"count"`
	}
	errs := []repeat{}
	if repeatErrorsFn != nil {
		for _, e := range repeatErrorsFn(from) {
			errs = append(errs, repeat{e.Sig, e.Sample, e.SessionID, v.threadFor(e.SessionID), e.Count})
		}
	}
	return map[string]any{
		"from": from, "to": to, "threads": threadsActive,
		"workByAgent": workByAgent, "timeByFamily": timeByFam,
		"spendByRepo": spendByRepo, "spendEstimated": estimated,
		"waitMs": waitMs, "waitKnown": waitIntervalsFn != nil,
		"shipped": ships, "repeatFailures": errs,
	}
}

func repoName(cwd string) string {
	cwd = strings.TrimRight(cwd, "/")
	if cwd == "" {
		return "(none)"
	}
	if cwd == homeDir() {
		return "~"
	}
	if i := strings.LastIndex(cwd, "/"); i >= 0 {
		return cwd[i+1:]
	}
	return cwd
}

// ── health ──

func hooksInstalled() map[string]bool {
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return string(b)
	}
	cl := read(homeDir() + "/.claude/settings.json")
	cx := read(homeDir()+"/.codex/hooks.json") + read(homeDir()+"/.codex/config.toml")
	return map[string]bool{
		"claudeHttp":    strings.Contains(cl, "/api/approvals/hook/claude-permission"),
		"claudePreTool": strings.Contains(cl, "/api/approvals/hook/claude-pretool"),
		"codex":         strings.Contains(cx, "PermissionRequest") && strings.Contains(cx, "codex-hook.sh"),
	}
}

// searchStatusFn is set by search.go.
var searchStatusFn func() any

// ── routes ──

func registerOpsRoutes(mux *http.ServeMux) {
	startMonitorLoop()

	// ?all=1 children, ?driven=1 owned rows, ?compact=1 list fields only, ?since=<ms> lastAt floor, ?limit=<n> newest n,
	// ?days=<n> recent plus pinned/open rows, ?before=<ms>&limit=<n> older page.
	mux.HandleFunc("/api/v3/threads", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := pageThreads(cachedThreadsResponse(q.Get("all") == "1", q.Get("driven") == "1"), q, time.Now().UnixMilli())
		if q.Get("before") != "" {
			q.Del("limit")
		}
		writeJSON(w, shapeThreads(res, q))
	})
	mux.HandleFunc("/api/v3/mark", handleMark)
	mux.HandleFunc("/api/v3/now", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, buildNow(time.Now().UnixMilli()))
	})
	mux.HandleFunc("/api/v3/thread/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/v3/thread/")
		id, sub, _ := strings.Cut(rest, "/")
		if sub != "children" {
			http.NotFound(w, r)
			return
		}
		parent, kids := childrenOf(id)
		if kids == nil && parent == nil && loadThreads().thread(id) == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "thread not found"})
			return
		}
		writeJSON(w, map[string]any{"parent": parent, "children": kids})
	})
	mux.HandleFunc("/api/v3/trace/", func(w http.ResponseWriter, r *http.Request) {
		sid := strings.TrimPrefix(r.URL.Path, "/api/v3/trace/")
		turn := -1
		if v := r.URL.Query().Get("turn"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				turn = n
			}
		}
		ct := buildCrossTrace(sid, turn)
		if ct == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		writeJSON(w, ct)
	})
	mux.HandleFunc("/api/v3/timeline", func(w http.ResponseWriter, r *http.Request) {
		day := r.URL.Query().Get("day")
		t, err := time.ParseInLocation("2006-01-02", day, time.Local)
		if err != nil {
			t = time.Now()
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
		}
		days := 1
		if r.URL.Query().Get("range") == "week" {
			t, days = t.AddDate(0, 0, -6), 7
		}
		writeJSON(w, buildTimeline(t.UnixMilli(), t.AddDate(0, 0, days).UnixMilli(), r.URL.Query().Get("stacks") == "1")) // AddDate: a DST day is 23 or 25 h
	})
	mux.HandleFunc("/api/v3/monitors", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"monitors": currentMonitors()})
	})
	mux.HandleFunc("/api/v3/intel", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
		if r.URL.Query().Get("range") == "7d" {
			from = from.AddDate(0, 0, -6)
		}
		writeJSON(w, buildIntel(from.UnixMilli(), now.UnixMilli()))
	})
	mux.HandleFunc("/api/v3/health", func(w http.ResponseWriter, r *http.Request) {
		pending := 0
		for _, n := range pendingBySession() {
			pending += n
		}
		var search any
		if searchStatusFn != nil {
			search = searchStatusFn()
		}
		writeJSON(w, map[string]any{"hooks": hooksInstalled(), "search": search, "approvals": map[string]any{"pending": pending}})
	})
}

// dropCursorProcessTwins hides a process-only cursor-agent session once a Cursor chat row carries the same pid (see cursorJoin).
func dropCursorProcessTwins(ss []*Session) []*Session {
	chatPid := map[int]bool{}
	for _, s := range ss {
		if s.Tool == ToolCursor && s.Pid > 0 {
			chatPid[s.Pid] = true
		}
	}
	out := ss[:0:0]
	for _, s := range ss {
		if s.Tool == ToolCursorAgent && strings.HasPrefix(s.SessionID, "pid-") && chatPid[s.Pid] {
			continue
		}
		out = append(out, s)
	}
	return out
}
