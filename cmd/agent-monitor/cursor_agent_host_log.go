package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var cursorLogsDirTest = struct {
	sync.RWMutex
	dir string
}{}

func cursorGetLogsDirForTest() string {
	cursorLogsDirTest.RLock()
	dir := cursorLogsDirTest.dir
	cursorLogsDirTest.RUnlock()
	return dir
}

func cursorSetLogsDirForTest(dir string) (restore func()) {
	cursorLogsDirTest.Lock()
	prev := cursorLogsDirTest.dir
	cursorLogsDirTest.dir = dir
	cursorLogsDirTest.Unlock()
	return func() {
		cursorLogsDirTest.Lock()
		cursorLogsDirTest.dir = prev
		cursorLogsDirTest.Unlock()
	}
}

func cursorEffectiveLogsRoot() string {
	if dir := cursorGetLogsDirForTest(); dir != "" {
		return dir
	}
	return cursorLogsRoot()
}

var (
	reAgentHostSubCleared = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+\[cursor-agent-host\]\s+subagent inherit cleared child=([0-9A-Za-z_-]+)`)
	reAgentHostReq        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+Shell permissions:\s+requesting shell approval\b`)
	reAgentHostRes        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+(?:Shell stream|Background shell):\s+approval gate (?:allowed|blocked|denied|rejected|cancelled|canceled)\b`)
	reAgentHostToolDone   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+nal\.tool_call\.(?:success|failure|aborted|error|cancelled|canceled|rejected)\b`)
	reAgentHostTurnStart  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+Selected Agent Host turn runtime\b`)
	reAgentHostRetry      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+\[managed_local_agent_retries\]\s+Retrying attempt\b`)
	reAgentHostDisposed   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+\[local-loop client stall detector\]\s+Stream stall detector disposed\b`)

	bAgentHostSubCleared = []byte("subagent inherit cleared child=")
	bAgentHostReq        = []byte("requesting shell approval")
	bAgentHostGate       = []byte("approval gate ")
	bAgentHostToolCall   = []byte("nal.tool_call.")
	bAgentHostShellTool  = []byte(`"toolName":"shell"`)
	bAgentHostShellHarn  = []byte(`"harnessToolName":"Shell"`)
	bAgentHostTurnStart  = []byte("Selected Agent Host turn runtime")
	bAgentHostRetry      = []byte("Retrying attempt")
	bAgentHostDisposed   = []byte("Stream stall detector disposed")
)

var cursorAgentHostGlobCache = struct {
	sync.Mutex
	root      string
	rootMtime int64
	at        time.Time
	files     []string
}{}

type cursorAgentHostFileState struct {
	ino      uint64
	dev      uint64
	offset   int64
	modNano  int64
	size     int64
	partial  string
	dropLine bool
}

type agentHostStrEntry struct {
	val string
	ms  int64
}

type cursorAgentHostState struct {
	stamp             string
	approvalRequested map[string]int64
	approvalResolved  map[string]int64
	subagentCleared   map[string]int64
	convDisposed      map[string]int64
}

const (
	defaultAgentHostMaxInitialRead     = 4 << 20
	defaultAgentHostMaxDeltaRead       = 8 << 20
	agentHostMaxFileAge                = 24 * time.Hour
	agentHostMaxEntryAge               = 24 * time.Hour
	agentHostMaxMapEntries             = 2048
	agentHostMaxPartialBytes           = 64 << 10
	agentHostOpenApprovalNoWakelockTTL = 30 * time.Minute
	agentHostOpenApprovalWakelockTTL   = 2 * time.Hour
	agentHostWakelockRecheckWindow     = 45*time.Minute + 3*time.Second
)

// cursorAgentHostMaxDeltaRead overrides the per-scan delta cap in tests when > 0.
var cursorAgentHostMaxDeltaRead atomic.Int64

func agentHostMaxDeltaRead() int64 {
	if n := cursorAgentHostMaxDeltaRead.Load(); n > 0 {
		return n
	}
	return defaultAgentHostMaxDeltaRead
}

var cursorAgentHostTailer = struct {
	sync.Mutex
	root              string
	stamp             string
	hasBacklog        bool
	drainSeq          uint64
	files             map[string]*cursorAgentHostFileState
	approvalRequested map[string]int64
	approvalResolved  map[string]int64
	subagentCleared   map[string]int64
	convDisposed      map[string]int64
	reqToConv         map[string]agentHostStrEntry
	convLatestReq     map[string]agentHostStrEntry
	snap              *cursorAgentHostState
}{
	files:             map[string]*cursorAgentHostFileState{},
	approvalRequested: map[string]int64{},
	approvalResolved:  map[string]int64{},
	subagentCleared:   map[string]int64{},
	convDisposed:      map[string]int64{},
	reqToConv:         map[string]agentHostStrEntry{},
	convLatestReq:     map[string]agentHostStrEntry{},
}

func resetAgentHostTailerLocked(root string) {
	cursorAgentHostTailer.root = root
	cursorAgentHostTailer.stamp = ""
	cursorAgentHostTailer.hasBacklog = false
	cursorAgentHostTailer.drainSeq = 0
	cursorAgentHostTailer.files = map[string]*cursorAgentHostFileState{}
	cursorAgentHostTailer.approvalRequested = map[string]int64{}
	cursorAgentHostTailer.approvalResolved = map[string]int64{}
	cursorAgentHostTailer.subagentCleared = map[string]int64{}
	cursorAgentHostTailer.convDisposed = map[string]int64{}
	cursorAgentHostTailer.reqToConv = map[string]agentHostStrEntry{}
	cursorAgentHostTailer.convLatestReq = map[string]agentHostStrEntry{}
	cursorAgentHostTailer.snap = nil
}

func clearCursorAgentHostLogCache() {
	cursorAgentHostGlobCache.Lock()
	cursorAgentHostGlobCache.root = ""
	cursorAgentHostGlobCache.rootMtime = 0
	cursorAgentHostGlobCache.at = time.Time{}
	cursorAgentHostGlobCache.files = nil
	cursorAgentHostGlobCache.Unlock()

	cursorAgentHostTailer.Lock()
	resetAgentHostTailerLocked("")
	cursorAgentHostTailer.Unlock()
}

func cursorAgentHostLogFiles(now time.Time) (root string, activeFiles []string, stamp string) {
	if cursorDesktopConfirmedStopped(now) {
		return "", nil, ""
	}
	root = cursorEffectiveLogsRoot()
	if root == "" {
		return "", nil, ""
	}
	rfi, err := os.Stat(root)
	if err != nil {
		return root, nil, ""
	}
	rootMtime := rfi.ModTime().UnixNano()

	cursorAgentHostGlobCache.Lock()
	var files []string
	if cursorAgentHostGlobCache.root == root &&
		cursorAgentHostGlobCache.rootMtime == rootMtime &&
		len(cursorAgentHostGlobCache.files) > 0 &&
		now.Sub(cursorAgentHostGlobCache.at) < cursorLogGlobTTL {
		files = cursorAgentHostGlobCache.files
	}
	cursorAgentHostGlobCache.Unlock()

	if files == nil {
		pattern := filepath.Join(root, "*", "window*", "exthost", "anysphere.cursor-agent-host", "Cursor Agent Host.*.log")
		globbed, _ := filepath.Glob(pattern)
		// Drop archived log files older than 24h before sorting and caching.
		type recentFile struct {
			path string
			mod  int64
		}
		recent := make([]recentFile, 0, len(globbed))
		for _, f := range globbed {
			fi, err := os.Stat(f)
			if err != nil || now.Sub(fi.ModTime()) > agentHostMaxFileAge {
				continue
			}
			recent = append(recent, recentFile{path: f, mod: fi.ModTime().UnixNano()})
		}
		sort.Slice(recent, func(i, j int) bool {
			if recent[i].mod != recent[j].mod {
				return recent[i].mod > recent[j].mod
			}
			return recent[i].path < recent[j].path
		})
		files = make([]string, len(recent))
		for i, rf := range recent {
			files[i] = rf.path
		}
		cursorAgentHostGlobCache.Lock()
		cursorAgentHostGlobCache.root = root
		cursorAgentHostGlobCache.rootMtime = rootMtime
		cursorAgentHostGlobCache.at = now
		cursorAgentHostGlobCache.files = files
		cursorAgentHostGlobCache.Unlock()
	}
	if len(files) == 0 {
		return root, nil, ""
	}
	const maxFiles = 8
	var sb strings.Builder
	for _, f := range files {
		if len(activeFiles) >= maxFiles {
			break
		}
		fi, err := os.Stat(f)
		if err != nil || now.Sub(fi.ModTime()) > agentHostMaxFileAge {
			continue
		}
		activeFiles = append(activeFiles, f)
		fmt.Fprintf(&sb, "%s:%d:%d;", f, fi.Size(), fi.ModTime().UnixNano())
	}
	return root, activeFiles, sb.String()
}

func cursorAgentHostLogStamp() string {
	_, _, stamp := cursorAgentHostLogFiles(time.Now())
	if stamp == "" {
		return ""
	}
	cursorAgentHostTailer.Lock()
	hasBacklog := cursorAgentHostTailer.hasBacklog
	seq := cursorAgentHostTailer.drainSeq
	cursorAgentHostTailer.Unlock()
	if hasBacklog {
		return fmt.Sprintf("%s|backlog:%d", stamp, seq)
	}
	return stamp
}

func fileInoDev(fi os.FileInfo) (uint64, uint64) {
	if fi == nil {
		return 0, 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino, uint64(st.Dev)
	}
	return 0, 0
}

func readAgentHostDelta(path string, offset, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	}
	if maxBytes > 0 {
		return io.ReadAll(io.LimitReader(f, maxBytes))
	}
	return io.ReadAll(f)
}

func parseAgentHostToolCallID(line string) string {
	idx := strings.IndexByte(line, '{')
	if idx < 0 {
		return ""
	}
	var rec struct {
		ToolCallID string `json:"toolCallId"`
		ToolID     string `json:"toolId"`
	}
	if json.Unmarshal([]byte(line[idx:]), &rec) != nil {
		return ""
	}
	return firstOf(strings.TrimSpace(rec.ToolCallID), strings.TrimSpace(rec.ToolID))
}

// parseAgentHostLineBytes clones extracted IDs so map keys never pin large read buffers.
func parseAgentHostLineBytes(raw []byte, cutoffMs int64, req, res, cleared, disposed map[string]int64, reqToConv, convLatestReq map[string]agentHostStrEntry) bool {
	hasSub := bytes.Contains(raw, bAgentHostSubCleared)
	hasReq := !hasSub && bytes.Contains(raw, bAgentHostReq)
	hasGate := !hasSub && !hasReq && bytes.Contains(raw, bAgentHostGate)
	hasToolDone := !hasSub && !hasReq && !hasGate && bytes.Contains(raw, bAgentHostToolCall) &&
		(bytes.Contains(raw, bAgentHostShellTool) || bytes.Contains(raw, bAgentHostShellHarn))
	hasTurn := !hasSub && !hasReq && !hasGate && !hasToolDone && bytes.Contains(raw, bAgentHostTurnStart)
	hasRetry := !hasSub && !hasReq && !hasGate && !hasToolDone && !hasTurn && bytes.Contains(raw, bAgentHostRetry)
	hasDisp := !hasSub && !hasReq && !hasGate && !hasToolDone && !hasTurn && !hasRetry && bytes.Contains(raw, bAgentHostDisposed)
	if !hasSub && !hasReq && !hasGate && !hasToolDone && !hasTurn && !hasRetry && !hasDisp {
		return false
	}
	line := string(raw)
	ts, ok := parseCursorLogTime(line)
	if !ok {
		return false
	}
	ms := ts.UnixMilli()
	if ms < cutoffMs {
		return false
	}
	if hasSub {
		if m := reAgentHostSubCleared.FindStringSubmatch(line); m != nil {
			child := strings.Clone(m[1])
			if ms > cleared[child] {
				cleared[child] = ms
				return true
			}
		}
		return false
	}
	if hasReq {
		if reAgentHostReq.MatchString(line) {
			if tcid := parseAgentHostToolCallID(line); tcid != "" && ms > req[tcid] {
				req[strings.Clone(tcid)] = ms
				return true
			}
		}
		return false
	}
	if hasGate {
		if reAgentHostRes.MatchString(line) {
			if tcid := parseAgentHostToolCallID(line); tcid != "" && ms > res[tcid] {
				res[strings.Clone(tcid)] = ms
				return true
			}
		}
		return false
	}
	if hasToolDone {
		if reAgentHostToolDone.MatchString(line) {
			if tcid := parseAgentHostToolCallID(line); tcid != "" && ms > res[tcid] {
				res[strings.Clone(tcid)] = ms
				return true
			}
		}
		return false
	}
	if hasTurn {
		if reAgentHostTurnStart.MatchString(line) {
			if idx := strings.IndexByte(line, '{'); idx >= 0 {
				var rec struct {
					ConversationID string `json:"conversationId"`
					GenerationUUID string `json:"generationUUID"`
				}
				if json.Unmarshal([]byte(line[idx:]), &rec) == nil {
					cid := strings.TrimSpace(rec.ConversationID)
					gen := strings.TrimSpace(rec.GenerationUUID)
					if cid != "" && gen != "" {
						cidCopy := strings.Clone(cid)
						genCopy := strings.Clone(gen)
						reqToConv[genCopy] = agentHostStrEntry{val: cidCopy, ms: ms}
						if prev, ok := convLatestReq[cidCopy]; !ok || ms >= prev.ms {
							convLatestReq[cidCopy] = agentHostStrEntry{val: genCopy, ms: ms}
						}
					}
				}
			}
		}
		return false
	}
	if hasRetry {
		if reAgentHostRetry.MatchString(line) {
			if idx := strings.IndexByte(line, '{'); idx >= 0 {
				var rec struct {
					RequestID         string `json:"requestId"`
					OriginalRequestID string `json:"originalRequestId"`
				}
				if json.Unmarshal([]byte(line[idx:]), &rec) == nil {
					rid := strings.TrimSpace(rec.RequestID)
					orig := strings.TrimSpace(rec.OriginalRequestID)
					if rid != "" && orig != "" {
						if ent, ok := reqToConv[orig]; ok && ent.val != "" {
							ridCopy := strings.Clone(rid)
							reqToConv[ridCopy] = agentHostStrEntry{val: ent.val, ms: ms}
							if prev, ok := convLatestReq[ent.val]; !ok || ms >= prev.ms {
								convLatestReq[ent.val] = agentHostStrEntry{val: ridCopy, ms: ms}
							}
						}
					}
				}
			}
		}
		return false
	}
	if reAgentHostDisposed.MatchString(line) {
		if idx := strings.IndexByte(line, '{'); idx >= 0 {
			var rec struct {
				ReqID string `json:"reqId"`
			}
			if json.Unmarshal([]byte(line[idx:]), &rec) == nil {
				rid := strings.TrimSpace(rec.ReqID)
				if ent, ok := reqToConv[rid]; ok && ent.val != "" {
					// Ignore delayed disposal from a request already superseded by a retry or newer turn.
					if latest := convLatestReq[ent.val]; latest.val != "" && latest.val != rid {
						return false
					}
					if ms > disposed[ent.val] {
						disposed[ent.val] = ms
						return true
					}
				}
			}
		}
	}
	return false
}

// consumeAgentHostBytes streams lines directly from buf while capping fs.partial at 64 KiB.
func consumeAgentHostBytes(fs *cursorAgentHostFileState, buf []byte, cutoffMs int64, req, res, cleared, disposed map[string]int64, reqToConv, convLatestReq map[string]agentHostStrEntry) bool {
	changed := false
	rem := buf
	for len(rem) > 0 {
		nl := bytes.IndexByte(rem, '\n')
		if fs.dropLine {
			if nl < 0 {
				fs.partial = ""
				return changed
			}
			rem = rem[nl+1:]
			fs.dropLine = false
			continue
		}
		if nl < 0 {
			maxPartial := agentHostMaxPartialBytes
			if rem[len(rem)-1] == '\r' {
				maxPartial++
			}
			if len(fs.partial)+len(rem) > maxPartial {
				fs.partial = ""
				fs.dropLine = true
			} else {
				fs.partial += string(rem)
			}
			return changed
		}
		rawLine := rem[:nl]
		rem = rem[nl+1:]
		if fs.partial != "" {
			if len(fs.partial)+len(rawLine) <= agentHostMaxPartialBytes+1 {
				full := make([]byte, 0, len(fs.partial)+len(rawLine))
				full = append(full, fs.partial...)
				full = append(full, rawLine...)
				full = bytes.TrimSuffix(full, []byte{'\r'})
				fs.partial = ""
				if len(full) > 0 && len(full) <= agentHostMaxPartialBytes {
					if parseAgentHostLineBytes(full, cutoffMs, req, res, cleared, disposed, reqToConv, convLatestReq) {
						changed = true
					}
				}
			} else {
				fs.partial = ""
			}
			continue
		}
		lineBytes := bytes.TrimSuffix(rawLine, []byte{'\r'})
		if len(lineBytes) == 0 || len(lineBytes) > agentHostMaxPartialBytes {
			continue
		}
		if parseAgentHostLineBytes(lineBytes, cutoffMs, req, res, cleared, disposed, reqToConv, convLatestReq) {
			changed = true
		}
	}
	return changed
}

func pruneAgentHostMap(m map[string]int64, cutoffMs int64, maxEntries int) bool {
	changed := false
	for k, ms := range m {
		if ms < cutoffMs {
			delete(m, k)
			changed = true
		}
	}
	if maxEntries <= 0 || len(m) <= maxEntries {
		return changed
	}
	type kv struct {
		k  string
		ms int64
	}
	items := make([]kv, 0, len(m))
	for k, ms := range m {
		items = append(items, kv{k: k, ms: ms})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ms < items[j].ms })
	for i := 0; i < len(items)-maxEntries; i++ {
		delete(m, items[i].k)
		changed = true
	}
	return changed
}

// pruneAgentHostRequestedMap evicts already-resolved approvals before open unanswered ones.
func pruneAgentHostRequestedMap(req, res map[string]int64, cutoffMs int64, maxEntries int) bool {
	changed := false
	for k, ms := range req {
		if ms < cutoffMs {
			delete(req, k)
			changed = true
		}
	}
	if maxEntries <= 0 || len(req) <= maxEntries {
		return changed
	}
	type kv struct {
		k        string
		ms       int64
		resolved bool
	}
	items := make([]kv, 0, len(req))
	for k, ms := range req {
		items = append(items, kv{k: k, ms: ms, resolved: res[k] >= ms})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].resolved != items[j].resolved {
			return items[i].resolved
		}
		if items[i].ms != items[j].ms {
			return items[i].ms < items[j].ms
		}
		return items[i].k < items[j].k
	})
	for i := 0; i < len(items)-maxEntries; i++ {
		delete(req, items[i].k)
		changed = true
	}
	return changed
}

// pruneAgentHostResolvedMap evicts entries absent from req first so known requests never lose resolution state.
func pruneAgentHostResolvedMap(res, req map[string]int64, cutoffMs int64, maxEntries int) bool {
	changed := false
	for k, ms := range res {
		if ms < cutoffMs {
			delete(res, k)
			changed = true
		}
	}
	if maxEntries <= 0 || len(res) <= maxEntries {
		return changed
	}
	type kv struct {
		k      string
		ms     int64
		hasReq bool
	}
	items := make([]kv, 0, len(res))
	for k, ms := range res {
		items = append(items, kv{k: k, ms: ms, hasReq: req[k] > 0})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].hasReq != items[j].hasReq {
			return !items[i].hasReq
		}
		if items[i].ms != items[j].ms {
			return items[i].ms < items[j].ms
		}
		return items[i].k < items[j].k
	})
	for i := 0; i < len(items)-maxEntries; i++ {
		delete(res, items[i].k)
		changed = true
	}
	return changed
}

func pruneAgentHostStrMap(m map[string]agentHostStrEntry, cutoffMs int64, maxEntries int) {
	for k, e := range m {
		if e.ms < cutoffMs {
			delete(m, k)
		}
	}
	if maxEntries <= 0 || len(m) <= maxEntries {
		return
	}
	type kv struct {
		k  string
		ms int64
	}
	items := make([]kv, 0, len(m))
	for k, e := range m {
		items = append(items, kv{k: k, ms: e.ms})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ms < items[j].ms })
	for i := 0; i < len(items)-maxEntries; i++ {
		delete(m, items[i].k)
	}
}

func pruneAgentHostTailerMapsLocked(cutoffMs int64) bool {
	changed := pruneAgentHostRequestedMap(cursorAgentHostTailer.approvalRequested, cursorAgentHostTailer.approvalResolved, cutoffMs, agentHostMaxMapEntries)
	if pruneAgentHostResolvedMap(cursorAgentHostTailer.approvalResolved, cursorAgentHostTailer.approvalRequested, cutoffMs, agentHostMaxMapEntries) {
		changed = true
	}
	if pruneAgentHostMap(cursorAgentHostTailer.subagentCleared, cutoffMs, agentHostMaxMapEntries) {
		changed = true
	}
	if pruneAgentHostMap(cursorAgentHostTailer.convDisposed, cutoffMs, agentHostMaxMapEntries) {
		changed = true
	}
	pruneAgentHostStrMap(cursorAgentHostTailer.reqToConv, cutoffMs, agentHostMaxMapEntries)
	pruneAgentHostStrMap(cursorAgentHostTailer.convLatestReq, cutoffMs, agentHostMaxMapEntries)
	return changed
}

func buildAgentHostSnapLocked(snapStamp string) *cursorAgentHostState {
	snap := &cursorAgentHostState{
		stamp:             snapStamp,
		approvalRequested: copyInt64Map(cursorAgentHostTailer.approvalRequested),
		approvalResolved:  copyInt64Map(cursorAgentHostTailer.approvalResolved),
		subagentCleared:   copyInt64Map(cursorAgentHostTailer.subagentCleared),
		convDisposed:      copyInt64Map(cursorAgentHostTailer.convDisposed),
	}
	cursorAgentHostTailer.snap = snap
	return snap
}

func copyInt64Map(src map[string]int64) map[string]int64 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]int64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// cursorAgentHostSnapshot incrementally tails active Agent Host logs and returns an immutable snapshot.
func cursorAgentHostSnapshot() *cursorAgentHostState {
	now := time.Now()
	cutoffMs := now.Add(-agentHostMaxEntryAge).UnixMilli()
	root, activeFiles, stamp := cursorAgentHostLogFiles(now)

	cursorAgentHostTailer.Lock()
	defer cursorAgentHostTailer.Unlock()

	if root == "" || len(activeFiles) == 0 {
		if cursorAgentHostTailer.root != root {
			resetAgentHostTailerLocked(root)
		} else {
			clear(cursorAgentHostTailer.files)
			cursorAgentHostTailer.stamp = ""
			cursorAgentHostTailer.hasBacklog = false
			if pruneAgentHostTailerMapsLocked(cutoffMs) {
				cursorAgentHostTailer.snap = nil
			}
		}
		if cursorAgentHostTailer.snap != nil {
			return cursorAgentHostTailer.snap
		}
		return buildAgentHostSnapLocked("")
	}

	if cursorAgentHostTailer.root == root && !cursorAgentHostTailer.hasBacklog && cursorAgentHostTailer.stamp == stamp && cursorAgentHostTailer.snap != nil {
		if !pruneAgentHostTailerMapsLocked(cutoffMs) {
			return cursorAgentHostTailer.snap
		}
		return buildAgentHostSnapLocked(cursorAgentHostTailer.stamp)
	}
	if cursorAgentHostTailer.root != root {
		resetAgentHostTailerLocked(root)
	}

	maxInitialRead := int64(defaultAgentHostMaxInitialRead)
	maxDeltaRead := agentHostMaxDeltaRead()
	hasBacklog := false
	stateChanged := false
	activeSet := make(map[string]bool, len(activeFiles))
	for _, fp := range activeFiles {
		activeSet[fp] = true
	}
	// Read oldest-to-newest so turn-start lines precede retries and disposals across rotated files.
	for i := len(activeFiles) - 1; i >= 0; i-- {
		fp := activeFiles[i]
		fi, err := os.Stat(fp)
		if err != nil {
			hasBacklog = true
			continue
		}
		ino, dev := fileInoDev(fi)
		size := fi.Size()
		modNano := fi.ModTime().UnixNano()
		fs := cursorAgentHostTailer.files[fp]
		if fs != nil && fs.ino == ino && fs.dev == dev && fs.size == size && fs.modNano == modNano && fs.offset >= size {
			continue
		}
		if fs == nil || fs.ino != ino || fs.dev != dev || size < fs.offset {
			fs = &cursorAgentHostFileState{ino: ino, dev: dev, size: -1}
			if size > maxInitialRead {
				fs.offset = size - maxInitialRead
				fs.dropLine = true
			}
			cursorAgentHostTailer.files[fp] = fs
		}
		buf, err := readAgentHostDelta(fp, fs.offset, maxDeltaRead)
		if err != nil {
			hasBacklog = true
			continue
		}
		fs.offset += int64(len(buf))
		fileBacklog := fs.offset < size
		if fileBacklog {
			// Unread bytes remain; leave size/modNano unset so the next scan drains immediately.
			hasBacklog = true
			fs.size = -1
			fs.modNano = 0
		} else {
			fs.size = size
			fs.modNano = modNano
		}
		if len(buf) > 0 {
			if consumeAgentHostBytes(fs, buf, cutoffMs,
				cursorAgentHostTailer.approvalRequested,
				cursorAgentHostTailer.approvalResolved,
				cursorAgentHostTailer.subagentCleared,
				cursorAgentHostTailer.convDisposed,
				cursorAgentHostTailer.reqToConv,
				cursorAgentHostTailer.convLatestReq) {
				stateChanged = true
			}
		}
		if fileBacklog {
			// Finish draining older files before reading newer ones to preserve turn/disposal order.
			break
		}
	}

	for fp := range cursorAgentHostTailer.files {
		if !activeSet[fp] {
			delete(cursorAgentHostTailer.files, fp)
		}
	}
	if pruneAgentHostTailerMapsLocked(cutoffMs) {
		stateChanged = true
	}

	snapStamp := stamp
	if hasBacklog {
		snapStamp = ""
		cursorAgentHostTailer.hasBacklog = true
		cursorAgentHostTailer.drainSeq++
	} else {
		cursorAgentHostTailer.hasBacklog = false
	}
	cursorAgentHostTailer.stamp = snapStamp
	if !stateChanged && cursorAgentHostTailer.snap != nil {
		return cursorAgentHostTailer.snap
	}
	return buildAgentHostSnapLocked(snapStamp)
}

func (s *cursorAgentHostState) openApprovalExpiryFor(composerID, toolCallID string, wlHeldAt int64, now time.Time) (int64, bool) {
	if s == nil || toolCallID == "" {
		return 0, false
	}
	req := s.approvalRequested[toolCallID]
	if req <= 0 || s.approvalResolved[toolCallID] >= req {
		return 0, false
	}
	if composerID != "" {
		if s.subagentCleared[composerID] > req || s.convDisposed[composerID] >= req {
			return 0, false
		}
	}
	nowMs := now.UnixMilli()
	noWLExp := req + int64(agentHostOpenApprovalNoWakelockTTL/time.Millisecond)
	if wlHeldAt > 0 {
		wlExp := req + int64(agentHostOpenApprovalWakelockTTL/time.Millisecond)
		if nowMs >= wlExp {
			return 0, false
		}
		recheck := wlExp
		if wlDrop := max(noWLExp, wlHeldAt+int64(agentHostWakelockRecheckWindow/time.Millisecond)); wlDrop > nowMs && wlDrop < recheck {
			recheck = wlDrop
		}
		return recheck, true
	}
	if nowMs >= noWLExp {
		return 0, false
	}
	return noWLExp, true
}

func (s *cursorAgentHostState) hasOpenApproval(toolCallID string, now time.Time) bool {
	return s.hasOpenApprovalFor("", toolCallID, now)
}

func (s *cursorAgentHostState) hasOpenApprovalFor(composerID, toolCallID string, now time.Time) bool {
	if s == nil || toolCallID == "" {
		return false
	}
	req := s.approvalRequested[toolCallID]
	if req <= 0 || s.approvalResolved[toolCallID] >= req {
		return false
	}
	if composerID != "" {
		if s.subagentCleared[composerID] > req || s.convDisposed[composerID] >= req {
			return false
		}
	}
	var wlHeldAt int64
	if composerID != "" {
		wlHeldAt = cursorActiveWakelocks()[composerID]
	}
	_, ok := s.openApprovalExpiryFor(composerID, toolCallID, wlHeldAt, now)
	return ok
}

func (s *cursorAgentHostState) isConvDisposedAfter(composerID string, afterMs int64) bool {
	if s == nil || composerID == "" {
		return false
	}
	disp := s.convDisposed[composerID]
	return disp > 0 && (afterMs <= 0 || disp >= afterMs)
}

func (s *cursorAgentHostState) isToolCallResolved(toolCallID string, createdMs int64) bool {
	if s == nil || toolCallID == "" {
		return false
	}
	res := s.approvalResolved[toolCallID]
	if res <= 0 {
		return false
	}
	if req := s.approvalRequested[toolCallID]; req > 0 && res < req {
		return false
	}
	return createdMs <= 0 || res >= createdMs
}

func (s *cursorAgentHostState) isSubagentClearedWithExpiry(subagentID, toolCallID string, createdMs, fallbackUpdatedMs, wlHeldAt int64, now time.Time) (bool, int64) {
	if s == nil || subagentID == "" {
		return false, 0
	}
	cleared := s.subagentCleared[subagentID]
	if cleared <= 0 {
		return false, 0
	}
	refMs := firstOfInt64(createdMs, fallbackUpdatedMs)
	if refMs <= 0 || cleared < refMs {
		return false, 0
	}
	if toolCallID != "" {
		if req := s.approvalRequested[toolCallID]; req > cleared {
			if exp, open := s.openApprovalExpiryFor(subagentID, toolCallID, wlHeldAt, now); open {
				return false, exp
			}
		}
	}
	return true, 0
}

func (s *cursorAgentHostState) isSubagentCleared(subagentID, toolCallID string, createdMs, fallbackUpdatedMs int64, now time.Time) bool {
	if s == nil || subagentID == "" {
		return false
	}
	var wlHeldAt int64
	if cleared := s.subagentCleared[subagentID]; cleared > 0 && toolCallID != "" && s.approvalRequested[toolCallID] > cleared {
		wlHeldAt = cursorActiveWakelocks()[subagentID]
	}
	cleared, _ := s.isSubagentClearedWithExpiry(subagentID, toolCallID, createdMs, fallbackUpdatedMs, wlHeldAt, now)
	return cleared
}

func cursorExtractToolCallID(toolCallID, bubbleID string) string {
	if s := strings.TrimSpace(toolCallID); s != "" {
		return s
	}
	if bubbleID == "" {
		return ""
	}
	if _, after, ok := strings.Cut(bubbleID, "/t:"); ok {
		if s := strings.TrimSpace(after); s != "" {
			return s
		}
	}
	if strings.Contains(bubbleID, "_tool_") {
		if i := strings.LastIndexByte(bubbleID, ':'); i >= 0 && i+1 < len(bubbleID) {
			return strings.TrimSpace(bubbleID[i+1:])
		}
		return strings.TrimSpace(bubbleID)
	}
	return ""
}
