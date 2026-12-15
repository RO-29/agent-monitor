package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cursorStopInfo struct {
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	Detail    string `json:"detail,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	At        int64  `json:"at"`
	Dismissed bool   `json:"dismissed,omitempty"`
}

type cursorStoppedDisk struct {
	Items        map[string]cursorStopInfo `json:"items,omitempty"`
	DismissedUnf map[string]int64          `json:"dismissedUnfinished,omitempty"`
}

var cursorStopped = struct {
	sync.Mutex
	items        map[string]cursorStopInfo
	dismissedUnf map[string]int64
	loadedDir    string
}{items: map[string]cursorStopInfo{}, dismissedUnf: map[string]int64{}}

func loadCursorStoppedLocked() {
	dir := stateDir()
	if cursorStopped.loadedDir == dir {
		return
	}
	cursorStopped.loadedDir = dir
	cursorStopped.items = map[string]cursorStopInfo{}
	cursorStopped.dismissedUnf = map[string]int64{}
	b, err := os.ReadFile(filepath.Join(dir, "cursor-stopped.json"))
	if err != nil {
		return
	}
	var saved cursorStoppedDisk
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	if saved.Items != nil {
		cursorStopped.items = saved.Items
	}
	if saved.DismissedUnf != nil {
		cursorStopped.dismissedUnf = saved.DismissedUnf
	}
}

func saveCursorStoppedLocked() {
	dir := stateDir()
	cursorStopped.loadedDir = dir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	path := filepath.Join(dir, "cursor-stopped.json")
	b, err := json.MarshalIndent(cursorStoppedDisk{
		Items:        cursorStopped.items,
		DismissedUnf: cursorStopped.dismissedUnf,
	}, "", "  ")
	if err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

func cursorSetStopped(raw string, info cursorStopInfo) {
	if raw == "" {
		return
	}
	if info.At == 0 {
		info.At = time.Now().UnixMilli()
	}
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	cursorStopped.items[raw] = info
	delete(cursorStopped.dismissedUnf, raw)
	saveCursorStoppedLocked()
	cursorStopped.Unlock()
}

func cursorClearStopped(raw string) bool {
	if raw == "" {
		return false
	}
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	_, hadItem := cursorStopped.items[raw]
	_, hadUnf := cursorStopped.dismissedUnf[raw]
	if hadItem {
		delete(cursorStopped.items, raw)
	}
	if hadUnf {
		delete(cursorStopped.dismissedUnf, raw)
	}
	if hadItem || hadUnf {
		saveCursorStoppedLocked()
	}
	cursorStopped.Unlock()
	return hadItem
}

func cursorClearStoppedIfNewer(raw string, updatedAt int64) bool {
	if raw == "" || updatedAt <= 0 {
		return false
	}
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	info, ok := cursorStopped.items[raw]
	if !ok || updatedAt <= info.At+2000 {
		cursorStopped.Unlock()
		return false
	}
	delete(cursorStopped.items, raw)
	cursorStopped.dismissedUnf[raw] = updatedAt
	saveCursorStoppedLocked()
	cursorStopped.Unlock()
	return true
}

func cursorDismissStopped(raw string) {
	if raw == "" {
		return
	}
	meta := cursorDesktopRunMeta(raw)
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	if info, ok := cursorStopped.items[raw]; ok {
		info.Dismissed = true
		cursorStopped.items[raw] = info
	}
	if meta.unfinishedRunAt > 0 {
		cursorStopped.dismissedUnf[raw] = meta.unfinishedRunAt
	}
	if _, _, endAt, ok := cursorTranscriptTailStop(raw); ok && endAt > 0 {
		cursorStopped.dismissedUnf[raw] = endAt
	}
	saveCursorStoppedLocked()
	cursorStopped.Unlock()
	publishCursorChat(raw)
	publishV3("needs-you", "", nil)
}

func cursorMarkAlreadyRunning(raw string) {
	if raw == "" {
		return
	}
	meta := cursorDesktopRunMeta(raw)
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	delete(cursorStopped.items, raw)
	if meta.unfinishedRunAt > 0 {
		cursorStopped.dismissedUnf[raw] = meta.unfinishedRunAt
	}
	saveCursorStoppedLocked()
	cursorStopped.Unlock()
	if store != nil && !claudeOwnsID(raw) {
		store.SetState(ToolCursor, raw, StateRunning, "")
	}
	publishCursorChat(raw)
	publishV3("needs-you", "", nil)
}

// cursorEffectiveStop resolves a chat's active stopped notice from hook state, transcript turn_ended, or idle DB fallback.
func cursorEffectiveStop(raw string, running, subRunning, listening bool, meta cursorDeskMeta) (cursorStopInfo, bool, bool) {
	if running || cursorActiveWakelock(raw) {
		return cursorStopInfo{}, false, false
	}
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	info, hasHook := cursorStopped.items[raw]
	dismissedUnf := cursorStopped.dismissedUnf[raw]
	if hasHook && (meta.status == "completed" || (meta.lastUpdatedAt > 0 && meta.lastUpdatedAt > info.At+2000)) {
		delete(cursorStopped.items, raw)
		if meta.unfinishedRunAt > 0 {
			cursorStopped.dismissedUnf[raw] = meta.unfinishedRunAt
			dismissedUnf = meta.unfinishedRunAt
		}
		saveCursorStoppedLocked()
		hasHook = false
	}
	cursorStopped.Unlock()

	if hasHook {
		if info.Dismissed {
			return cursorStopInfo{}, false, false
		}
		return info, true, info.Status == "error"
	}
	if subRunning || listening || meta.status == "completed" {
		return cursorStopInfo{}, false, false
	}
	if st, errMsg, endAt, ok := cursorTranscriptTailStop(raw); ok {
		if dismissedUnf == endAt {
			return cursorStopInfo{}, false, false
		}
		return cursorStopInfo{
			Status: st,
			Reason: firstOf(errMsg, "Turn did not finish"),
			At:     endAt,
		}, true, false
	}
	// Passive DB fallback waits 15m because long-thinking Cursor turns leave state.vscdb quiet for 5-15m.
	idleLongEnough := time.Now().UnixMilli()-max(meta.lastUpdatedAt, meta.unfinishedRunAt) >= 15*60*1000
	if idleLongEnough && meta.status == "aborted" && meta.unfinishedRunAt > 0 {
		if dismissedUnf == meta.unfinishedRunAt {
			return cursorStopInfo{}, false, false
		}
		return cursorStopInfo{
			Status: "aborted",
			Reason: "Turn did not finish",
			At:     meta.unfinishedRunAt,
		}, true, false
	}
	return cursorStopInfo{}, false, false
}

type cursorStoppedEntry struct {
	Raw  string
	Info cursorStopInfo
}

// cursorActiveStoppedErrors returns chats that fired a stop hook with status "error" and are still stopped.
func cursorActiveStoppedErrors() []cursorStoppedEntry {
	cursorStopped.Lock()
	loadCursorStoppedLocked()
	var snap []cursorStoppedEntry
	for raw, info := range cursorStopped.items {
		if info.Status == "error" && !info.Dismissed {
			snap = append(snap, cursorStoppedEntry{Raw: raw, Info: info})
		}
	}
	cursorStopped.Unlock()
	if len(snap) == 0 {
		return nil
	}
	var out []cursorStoppedEntry
	var stale []string
	for _, e := range snap {
		if cursorIsDraftID(e.Raw) {
			stale = append(stale, e.Raw)
			continue
		}
		meta := cursorDesktopRunMeta(e.Raw)
		if meta.archived || meta.subagent || meta.status == "completed" || (meta.lastUpdatedAt > 0 && meta.lastUpdatedAt > e.Info.At+2000) {
			stale = append(stale, e.Raw)
			continue
		}
		if s := sessionFor(sid(ToolCursor, e.Raw)); s != nil && s.State == StateRunning {
			continue
		}
		if cursorActiveWakelock(e.Raw) {
			continue
		}
		out = append(out, e)
	}
	if len(stale) > 0 {
		cursorStopped.Lock()
		loadCursorStoppedLocked()
		changed := false
		for _, raw := range stale {
			if cur, ok := cursorStopped.items[raw]; ok && cur.Status == "error" {
				delete(cursorStopped.items, raw)
				changed = true
			}
		}
		if changed {
			saveCursorStoppedLocked()
		}
		cursorStopped.Unlock()
	}
	return out
}

func cursorResumeKey(raw string, info cursorStopInfo) string {
	return "cursor-resume:" + raw + ":" + strconv.FormatInt(info.At, 10)
}

func needsYouCursorStopped() []NeedsYouItem {
	entries := cursorActiveStoppedErrors()
	if len(entries) == 0 {
		return nil
	}
	now := time.Now()
	live := deskAXReady(now) || cursorExtWindows(now) > 0
	var out []NeedsYouItem
	for _, e := range entries {
		id := sid(ToolCursor, e.Raw)
		cwd := ""
		if s := sessionFor(id); s != nil {
			cwd = s.Cwd
		}
		parts := []string{firstOf(e.Info.Reason, "Agent stopped with an error")}
		if e.Info.Detail != "" {
			parts = append(parts, e.Info.Detail)
		}
		if e.Info.RequestID != "" {
			parts = append(parts, "Request ID: "+e.Info.RequestID)
		}
		it := NeedsYouItem{
			Kind:       "error",
			Key:        "cursor-err:" + e.Raw,
			SessionID:  id,
			Agent:      string(ToolCursor),
			Cwd:        cwd,
			Title:      firstOf(sessionTitle(id), "Cursor chat"),
			At:         e.Info.At,
			Answerable: live,
			Message:    strings.Join(parts, "\n"),
			PromptKey:  cursorResumeKey(e.Raw, e.Info),
		}
		if !live {
			it.Why = "Open AgentMonitor.app with Accessibility enabled to resume Cursor from here, or open Cursor on your Mac."
		}
		out = append(out, it)
	}
	return out
}

// cursorLogsRoot locates Cursor's logs folder; tests can override it.
var cursorLogsRoot = func() string {
	return filepath.Join(homeDir(), "Library", "Application Support", "Cursor", "logs")
}

func readFileTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return ""
	}
	off := int64(0)
	if fi.Size() > maxBytes {
		off = fi.Size() - maxBytes
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return ""
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseCursorLogTime(line string) (time.Time, bool) {
	if len(line) < 19 {
		return time.Time{}, false
	}
	raw := line[:19]
	if len(line) > 20 && line[19] == '.' {
		end := 20
		for end < len(line) && end < 29 && line[end] >= '0' && line[end] <= '9' {
			end++
		}
		if end > 20 {
			raw = line[:end]
		}
	}
	for _, layout := range []string{"2006-01-02 15:04:05.000000", "2006-01-02 15:04:05.000", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

var (
	reWakelockLine   = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?)\s.*\[ComposerWakelockManager\]\s+(Acquired|Released) wakelock\b.*composerId=([0-9A-Za-z_-]+)`)
	reWakelockID     = regexp.MustCompile(`\bid=([0-9A-Za-z_-]+)`)
	reWakelockReason = regexp.MustCompile(`\breason="([^"]*)"`)
)

var wakelockCache = struct {
	sync.Mutex
	root               string
	stamp              string
	at                 time.Time
	held               map[string]int64
	resumedAt          map[string]int64
	approvalReleasedAt map[string]int64
}{}

const cursorLogGlobTTL = 30 * time.Second

var cursorRendererGlobCache = struct {
	sync.Mutex
	root      string
	rootMtime int64
	at        time.Time
	files     []string
}{}

func clearCursorRendererGlobCache() {
	cursorRendererGlobCache.Lock()
	cursorRendererGlobCache.root = ""
	cursorRendererGlobCache.rootMtime = 0
	cursorRendererGlobCache.at = time.Time{}
	cursorRendererGlobCache.files = nil
	cursorRendererGlobCache.Unlock()
}

func cursorRendererLogFiles(now time.Time) (root string, activeFiles []string, stamp string) {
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

	cursorRendererGlobCache.Lock()
	var files []string
	if cursorRendererGlobCache.root == root &&
		cursorRendererGlobCache.rootMtime == rootMtime &&
		len(cursorRendererGlobCache.files) > 0 &&
		now.Sub(cursorRendererGlobCache.at) < cursorLogGlobTTL {
		files = cursorRendererGlobCache.files
	}
	cursorRendererGlobCache.Unlock()

	if files == nil {
		globbed, _ := filepath.Glob(filepath.Join(root, "*", "window*", "renderer.log"))
		if len(globbed) > 1 {
			sortFilesByMtimeDesc(globbed)
		}
		cursorRendererGlobCache.Lock()
		cursorRendererGlobCache.root = root
		cursorRendererGlobCache.rootMtime = rootMtime
		cursorRendererGlobCache.at = now
		cursorRendererGlobCache.files = globbed
		cursorRendererGlobCache.Unlock()
		files = globbed
	}
	if len(files) == 0 {
		return root, nil, ""
	}
	const maxFiles = 6
	const maxFileAge = 2 * time.Hour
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

func cursorRendererLogStamp() string {
	_, _, stamp := cursorRendererLogFiles(time.Now())
	return stamp
}

func scanCursorWakelocks() (held, resumedAt, approvalReleasedAt map[string]int64) {
	now := time.Now()
	const maxHoldAge = 45 * time.Minute
	root, activeFiles, stamp := cursorRendererLogFiles(now)
	if len(activeFiles) == 0 {
		return nil, nil, nil
	}
	wakelockCache.Lock()
	if wakelockCache.root == root && wakelockCache.stamp == stamp && now.Sub(wakelockCache.at) < 2*time.Second {
		h, res, rel := wakelockCache.held, wakelockCache.resumedAt, wakelockCache.approvalReleasedAt
		wakelockCache.Unlock()
		return h, res, rel
	}
	wakelockCache.Unlock()

	type wlEvent struct {
		ts       time.Time
		ord      int
		cid      string
		wlID     string
		reason   string
		acquired bool
	}
	var evs []wlEvent
	ord := 0
	for _, fp := range activeFiles {
		txt := readFileTail(fp, 512<<10)
		for _, line := range strings.Split(txt, "\n") {
			if !strings.Contains(line, "ComposerWakelockManager") || !strings.Contains(line, "composerId=") {
				continue
			}
			m := reWakelockLine.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ts, ok := parseCursorLogTime(m[1])
			if !ok {
				continue
			}
			wlID, reason := "", ""
			if idm := reWakelockID.FindStringSubmatch(line); idm != nil {
				wlID = idm[1]
			}
			if rm := reWakelockReason.FindStringSubmatch(line); rm != nil {
				reason = rm[1]
			}
			ord++
			evs = append(evs, wlEvent{ts: ts, ord: ord, cid: m[3], wlID: wlID, reason: reason, acquired: m[2] == "Acquired"})
		}
	}
	sort.Slice(evs, func(i, j int) bool {
		if !evs[i].ts.Equal(evs[j].ts) {
			return evs[i].ts.Before(evs[j].ts)
		}
		return evs[i].ord < evs[j].ord
	})

	activeIDs := map[string]map[string]time.Time{}
	legacyLatest := map[string]wlEvent{}
	resumedAt = map[string]int64{}
	approvalReleasedAt = map[string]int64{}
	for _, ev := range evs {
		if ev.wlID != "" {
			if ev.acquired {
				if activeIDs[ev.cid] == nil {
					activeIDs[ev.cid] = map[string]time.Time{}
				}
				activeIDs[ev.cid][ev.wlID] = ev.ts
			} else if m := activeIDs[ev.cid]; m != nil {
				delete(m, ev.wlID)
			}
		} else {
			prev, ok := legacyLatest[ev.cid]
			if !ok || ev.ts.After(prev.ts) || (ev.ts.Equal(prev.ts) && !ev.acquired) {
				legacyLatest[ev.cid] = ev
			}
		}
		ms := ev.ts.UnixMilli()
		if ev.acquired && ev.reason == "agent-loop-resumed" && ms > resumedAt[ev.cid] {
			resumedAt[ev.cid] = ms
		}
		if !ev.acquired && ev.reason == "user-approval-requested" && ms > approvalReleasedAt[ev.cid] {
			approvalReleasedAt[ev.cid] = ms
		}
	}

	held = map[string]int64{}
	for cid, ids := range activeIDs {
		var newest time.Time
		for _, ts := range ids {
			if now.Sub(ts) <= maxHoldAge && ts.Sub(now) <= 5*time.Minute && ts.After(newest) {
				newest = ts
			}
		}
		if !newest.IsZero() {
			held[cid] = newest.UnixMilli()
		}
	}
	for cid, ev := range legacyLatest {
		if ev.acquired && now.Sub(ev.ts) <= maxHoldAge && ev.ts.Sub(now) <= 5*time.Minute {
			if ms := ev.ts.UnixMilli(); ms > held[cid] {
				held[cid] = ms
			}
		}
	}

	wakelockCache.Lock()
	wakelockCache.root = root
	wakelockCache.stamp = stamp
	wakelockCache.at = now
	wakelockCache.held = held
	wakelockCache.resumedAt = resumedAt
	wakelockCache.approvalReleasedAt = approvalReleasedAt
	wakelockCache.Unlock()
	return held, resumedAt, approvalReleasedAt
}

// cursorActiveWakelocks returns composer IDs currently holding a Cursor renderer agent-loop wakelock.
func cursorActiveWakelocks() map[string]int64 {
	held, _, _ := scanCursorWakelocks()
	return held
}

// cursorApprovalResumedAfter reports whether Cursor resumed the agent loop after createdAtMs without a later approval wait.
func cursorApprovalResumedAfter(composerID string, createdAtMs int64) bool {
	if composerID == "" || createdAtMs <= 0 {
		return false
	}
	_, resumedAt, releasedAt := scanCursorWakelocks()
	res := resumedAt[composerID]
	return res > createdAtMs && releasedAt[composerID] < res
}

func cursorActiveWakelock(raw string) bool {
	if raw == "" {
		return false
	}
	return cursorActiveWakelocks()[raw] > 0
}

// cursorTranscriptTailStop reports when a chat's transcript JSONL ends with an explicit error or aborted turn_ended.
func cursorTranscriptTailStop(raw string) (status, errMsg string, endedAt int64, ok bool) {
	p := cursorSubTranscript(raw)
	if p == "" {
		return "", "", 0, false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Size() == 0 {
		return "", "", 0, false
	}
	lines := strings.Split(readFileTail(p, 64<<10), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var rec struct {
			Type   string `json:"type"`
			Role   string `json:"role"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec.Type == "turn_ended" {
			if rec.Status == "error" || rec.Status == "aborted" {
				return rec.Status, strings.TrimSpace(rec.Error), fi.ModTime().UnixMilli(), true
			}
			return "", "", 0, false
		}
		if rec.Role == "user" || rec.Role == "assistant" {
			return "", "", 0, false
		}
	}
	return "", "", 0, false
}

// cursorRecentErrorDetails reads Cursor's recent structured and composer logs across active log dirs.
func cursorRecentErrorDetails(raw string, now time.Time) (reason, detail, reqID string) {
	root := cursorLogsRoot()
	if root == "" {
		return "", "", ""
	}
	const tailBytes = 64 << 10
	const window = 60 * time.Second

	// Pass 1: find the newest matching composerId error in Cursor Structured Logs to pin requestId and message.
	structFiles, _ := filepath.Glob(filepath.Join(root, "*", "window*", "exthost", "anysphere.cursor-always-local", "Cursor Structured Logs*.log"))
	sortFilesByMtimeDesc(structFiles)
	var fallbackMsg string
	var matchedAt time.Time
	for i, fp := range structFiles {
		if i >= 6 {
			break
		}
		lines := strings.Split(readFileTail(fp, tailBytes), "\n")
		for j := len(lines) - 1; j >= 0; j-- {
			line := lines[j]
			if !strings.Contains(line, raw) || !strings.Contains(line, "Error in AI response") {
				continue
			}
			ts, ok := parseCursorLogTime(line)
			if ok && (now.Sub(ts) > window || ts.Sub(now) > window) {
				continue
			}
			idx := strings.IndexByte(line, '{')
			if idx < 0 {
				continue
			}
			var rec struct {
				Metadata map[string]any `json:"metadata"`
			}
			if json.Unmarshal([]byte(line[idx:]), &rec) != nil || rec.Metadata == nil {
				continue
			}
			if str(rec.Metadata["composerId"]) != raw && str(rec.Metadata["sessionId"]) != raw {
				continue
			}
			reqID = str(rec.Metadata["requestId"])
			fallbackMsg = firstOf(str(rec.Metadata["error.message"]), str(rec.Metadata["errorMessage"]))
			matchedAt = ts
			break
		}
		if reqID != "" || fallbackMsg != "" {
			break
		}
	}

	// Pass 2: read displayInfo.title and detail from composer.log (matches requestId or very recent timestamp).
	compFiles, _ := filepath.Glob(filepath.Join(root, "*", "window*", "composer.log"))
	sortFilesByMtimeDesc(compFiles)
	const marker = "Error in AI response:"
	for i, fp := range compFiles {
		if i >= 4 {
			break
		}
		lines := strings.Split(readFileTail(fp, tailBytes), "\n")
		for j := len(lines) - 1; j >= 0; j-- {
			line := lines[j]
			pos := strings.Index(line, marker)
			if pos < 0 {
				continue
			}
			ts, ok := parseCursorLogTime(line)
			if ok && (now.Sub(ts) > window || ts.Sub(now) > window) {
				continue
			}
			arrStart := strings.IndexByte(line[pos:], '[')
			if arrStart < 0 {
				continue
			}
			var arr []json.RawMessage
			if json.Unmarshal([]byte(line[pos+arrStart:]), &arr) != nil {
				continue
			}
			for _, elem := range arr {
				var item struct {
					RequestID   string `json:"requestId"`
					DisplayInfo struct {
						Title       string `json:"title"`
						Detail      string `json:"detail"`
						IsRetryable *bool  `json:"isRetryable"`
					} `json:"displayInfo"`
				}
				if json.Unmarshal(elem, &item) != nil || item.DisplayInfo.Title == "" {
					continue
				}
				if reqID != "" && item.RequestID != "" && item.RequestID != reqID {
					// composer.log can log a retry requestId alongside the structured log requestId within 5 s.
					if matchedAt.IsZero() || !ok || absDuration(ts.Sub(matchedAt)) > 5*time.Second {
						continue
					}
				} else if reqID == "" && ok && absDuration(now.Sub(ts)) > 15*time.Second {
					continue
				}
				reason = strings.TrimSpace(item.DisplayInfo.Title)
				detail = strings.TrimSpace(item.DisplayInfo.Detail)
				if reqID == "" {
					reqID = strings.TrimSpace(item.RequestID)
				}
				return reason, detail, reqID
			}
		}
	}
	return strings.TrimSpace(fallbackMsg), "", reqID
}

func sortFilesByMtimeDesc(files []string) {
	if len(files) < 2 {
		return
	}
	mtimes := make(map[string]time.Time, len(files))
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			mtimes[f] = fi.ModTime()
		}
	}
	sort.Slice(files, func(i, j int) bool { return mtimes[files[i]].After(mtimes[files[j]]) })
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
