package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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
	reAgentHostRes        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?\s+\[[^\]]+\]\s+Shell stream:\s+approval gate (?:allowed|blocked|denied|rejected|cancelled|canceled)\b`)
)

var cursorAgentHostGlobCache = struct {
	sync.Mutex
	root      string
	rootMtime int64
	at        time.Time
	files     []string
}{}

type cursorAgentHostFileState struct {
	ino     uint64
	dev     uint64
	offset  int64
	modNano int64
	size    int64
	partial string
}

type cursorAgentHostState struct {
	stamp             string
	approvalRequested map[string]int64
	approvalResolved  map[string]int64
	subagentCleared   map[string]int64
}

const (
	defaultAgentHostMaxInitialRead = 4 << 20
	defaultAgentHostMaxDeltaRead   = 8 << 20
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
	snap              *cursorAgentHostState
}{
	files:             map[string]*cursorAgentHostFileState{},
	approvalRequested: map[string]int64{},
	approvalResolved:  map[string]int64{},
	subagentCleared:   map[string]int64{},
}

func clearCursorAgentHostLogCache() {
	cursorAgentHostGlobCache.Lock()
	cursorAgentHostGlobCache.root = ""
	cursorAgentHostGlobCache.rootMtime = 0
	cursorAgentHostGlobCache.at = time.Time{}
	cursorAgentHostGlobCache.files = nil
	cursorAgentHostGlobCache.Unlock()

	cursorAgentHostTailer.Lock()
	cursorAgentHostTailer.root = ""
	cursorAgentHostTailer.stamp = ""
	cursorAgentHostTailer.hasBacklog = false
	cursorAgentHostTailer.drainSeq = 0
	cursorAgentHostTailer.files = map[string]*cursorAgentHostFileState{}
	cursorAgentHostTailer.approvalRequested = map[string]int64{}
	cursorAgentHostTailer.approvalResolved = map[string]int64{}
	cursorAgentHostTailer.subagentCleared = map[string]int64{}
	cursorAgentHostTailer.snap = nil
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
		if len(globbed) > 1 {
			sortFilesByMtimeDesc(globbed)
		}
		cursorAgentHostGlobCache.Lock()
		cursorAgentHostGlobCache.root = root
		cursorAgentHostGlobCache.rootMtime = rootMtime
		cursorAgentHostGlobCache.at = now
		cursorAgentHostGlobCache.files = globbed
		cursorAgentHostGlobCache.Unlock()
		files = globbed
	}
	if len(files) == 0 {
		return root, nil, ""
	}
	const maxFiles = 8
	const maxFileAge = 24 * time.Hour
	var sb strings.Builder
	for _, f := range files {
		if len(activeFiles) >= maxFiles {
			break
		}
		fi, err := os.Stat(f)
		if err != nil || now.Sub(fi.ModTime()) > maxFileAge {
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

func parseAgentHostLine(line string, req, res, cleared map[string]int64) {
	hasSub := strings.Contains(line, "subagent inherit cleared child=")
	hasReq := !hasSub && strings.Contains(line, "requesting shell approval")
	hasRes := !hasSub && !hasReq && strings.Contains(line, "approval gate ")
	if !hasSub && !hasReq && !hasRes {
		return
	}
	ts, ok := parseCursorLogTime(line)
	if !ok {
		return
	}
	ms := ts.UnixMilli()
	if hasSub {
		if m := reAgentHostSubCleared.FindStringSubmatch(line); m != nil && ms > cleared[m[1]] {
			cleared[m[1]] = ms
		}
		return
	}
	if hasReq {
		if reAgentHostReq.MatchString(line) {
			if tcid := parseAgentHostToolCallID(line); tcid != "" && ms > req[tcid] {
				req[tcid] = ms
			}
		}
		return
	}
	if reAgentHostRes.MatchString(line) {
		if tcid := parseAgentHostToolCallID(line); tcid != "" && ms > res[tcid] {
			res[tcid] = ms
		}
	}
}

func pruneAgentHostMap(m map[string]int64, cutoffMs int64) {
	if len(m) <= 2048 {
		return
	}
	for k, ms := range m {
		if ms < cutoffMs {
			delete(m, k)
		}
	}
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
	root, activeFiles, stamp := cursorAgentHostLogFiles(now)
	if root == "" || len(activeFiles) == 0 {
		cursorAgentHostTailer.Lock()
		if cursorAgentHostTailer.root != root {
			cursorAgentHostTailer.root = root
			cursorAgentHostTailer.stamp = ""
			cursorAgentHostTailer.hasBacklog = false
			cursorAgentHostTailer.drainSeq = 0
			cursorAgentHostTailer.files = map[string]*cursorAgentHostFileState{}
			cursorAgentHostTailer.approvalRequested = map[string]int64{}
			cursorAgentHostTailer.approvalResolved = map[string]int64{}
			cursorAgentHostTailer.subagentCleared = map[string]int64{}
			cursorAgentHostTailer.snap = nil
		}
		cursorAgentHostTailer.Unlock()
		return &cursorAgentHostState{}
	}

	cursorAgentHostTailer.Lock()
	defer cursorAgentHostTailer.Unlock()
	if cursorAgentHostTailer.root == root && !cursorAgentHostTailer.hasBacklog && cursorAgentHostTailer.stamp == stamp && cursorAgentHostTailer.snap != nil {
		return cursorAgentHostTailer.snap
	}
	if cursorAgentHostTailer.root != root {
		cursorAgentHostTailer.root = root
		cursorAgentHostTailer.stamp = ""
		cursorAgentHostTailer.hasBacklog = false
		cursorAgentHostTailer.drainSeq = 0
		cursorAgentHostTailer.files = map[string]*cursorAgentHostFileState{}
		cursorAgentHostTailer.approvalRequested = map[string]int64{}
		cursorAgentHostTailer.approvalResolved = map[string]int64{}
		cursorAgentHostTailer.subagentCleared = map[string]int64{}
		cursorAgentHostTailer.snap = nil
	}

	maxInitialRead := int64(defaultAgentHostMaxInitialRead)
	maxDeltaRead := agentHostMaxDeltaRead()
	hasBacklog := false
	activeSet := make(map[string]bool, len(activeFiles))
	for _, fp := range activeFiles {
		activeSet[fp] = true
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
		dropFirst := false
		if fs == nil || fs.ino != ino || fs.dev != dev || size < fs.offset {
			fs = &cursorAgentHostFileState{ino: ino, dev: dev, size: -1}
			if size > maxInitialRead {
				fs.offset = size - maxInitialRead
				dropFirst = true
			}
			cursorAgentHostTailer.files[fp] = fs
		}
		buf, err := readAgentHostDelta(fp, fs.offset, maxDeltaRead)
		if err != nil {
			hasBacklog = true
			continue
		}
		fs.offset += int64(len(buf))
		if fs.offset < size {
			// Unread bytes remain; leave size/modNano unset so the next scan drains immediately.
			hasBacklog = true
			fs.size = -1
			fs.modNano = 0
		} else {
			fs.size = size
			fs.modNano = modNano
		}
		if len(buf) == 0 {
			continue
		}
		if dropFirst {
			if nl := strings.IndexByte(string(buf), '\n'); nl >= 0 {
				buf = buf[nl+1:]
			} else {
				continue
			}
		}
		chunk := fs.partial + string(buf)
		fs.partial = ""
		lines := strings.Split(chunk, "\n")
		if !strings.HasSuffix(chunk, "\n") {
			rem := lines[len(lines)-1]
			if len(rem) <= 64<<10 {
				fs.partial = rem
			}
			lines = lines[:len(lines)-1]
		}
		for _, ln := range lines {
			if ln != "" {
				parseAgentHostLine(ln, cursorAgentHostTailer.approvalRequested, cursorAgentHostTailer.approvalResolved, cursorAgentHostTailer.subagentCleared)
			}
		}
	}

	if len(cursorAgentHostTailer.files) > 32 {
		for fp := range cursorAgentHostTailer.files {
			if !activeSet[fp] {
				delete(cursorAgentHostTailer.files, fp)
			}
		}
	}
	cutoffMs := now.Add(-48 * time.Hour).UnixMilli()
	pruneAgentHostMap(cursorAgentHostTailer.approvalRequested, cutoffMs)
	pruneAgentHostMap(cursorAgentHostTailer.approvalResolved, cutoffMs)
	pruneAgentHostMap(cursorAgentHostTailer.subagentCleared, cutoffMs)

	snapStamp := stamp
	if hasBacklog {
		snapStamp = ""
		cursorAgentHostTailer.hasBacklog = true
		cursorAgentHostTailer.drainSeq++
	} else {
		cursorAgentHostTailer.hasBacklog = false
	}
	snap := &cursorAgentHostState{
		stamp:             snapStamp,
		approvalRequested: copyInt64Map(cursorAgentHostTailer.approvalRequested),
		approvalResolved:  copyInt64Map(cursorAgentHostTailer.approvalResolved),
		subagentCleared:   copyInt64Map(cursorAgentHostTailer.subagentCleared),
	}
	cursorAgentHostTailer.stamp = snapStamp
	cursorAgentHostTailer.snap = snap
	return snap
}

func (s *cursorAgentHostState) hasOpenApproval(toolCallID string, now time.Time) bool {
	if s == nil || toolCallID == "" {
		return false
	}
	req := s.approvalRequested[toolCallID]
	if req <= 0 || now.UnixMilli()-req > int64(12*time.Hour/time.Millisecond) {
		return false
	}
	return s.approvalResolved[toolCallID] < req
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

func (s *cursorAgentHostState) isSubagentCleared(subagentID, toolCallID string, createdMs, fallbackUpdatedMs int64) bool {
	if s == nil || subagentID == "" {
		return false
	}
	cleared := s.subagentCleared[subagentID]
	if cleared <= 0 {
		return false
	}
	if toolCallID != "" {
		if req := s.approvalRequested[toolCallID]; req > cleared && s.approvalResolved[toolCallID] < req {
			return false
		}
	}
	refMs := firstOfInt64(createdMs, fallbackUpdatedMs)
	return refMs > 0 && cleared >= refMs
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
