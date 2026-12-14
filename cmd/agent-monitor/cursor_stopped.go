package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	saveCursorStoppedLocked()
	cursorStopped.Unlock()
	publishCursorChat(raw)
	publishV3("needs-you", "", nil)
}

// cursorEffectiveStop resolves a chat's active stopped notice from hook state or an idle unfinished DB run.
func cursorEffectiveStop(raw string, running, subRunning, listening bool, meta cursorDeskMeta) (cursorStopInfo, bool, bool) {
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
		if info.Dismissed || running {
			return cursorStopInfo{}, false, false
		}
		return info, true, info.Status == "error"
	}
	idleLongEnough := time.Now().UnixMilli()-max(meta.lastUpdatedAt, meta.unfinishedRunAt) >= 2*60*1000
	if !running && !subRunning && !listening && idleLongEnough && meta.status == "aborted" && meta.unfinishedRunAt > 0 {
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
			PromptKey:  "cursor-resume:" + e.Raw + ":" + strconv.FormatInt(e.Info.At, 10),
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
	t, err := time.ParseInLocation("2006-01-02 15:04:05", line[:19], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func latestCursorLogDir(root string) string {
	ents, err := os.ReadDir(root)
	if err != nil || len(ents) == 0 {
		return ""
	}
	type dirMod struct {
		path string
		mod  time.Time
	}
	var dirs []dirMod
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, dirMod{path: filepath.Join(root, e.Name()), mod: fi.ModTime()})
	}
	if len(dirs) == 0 {
		return ""
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	return dirs[0].path
}

// cursorRecentErrorDetails reads Cursor's recent structured and composer logs for the banner title, detail and request ID.
func cursorRecentErrorDetails(raw string, now time.Time) (reason, detail, reqID string) {
	dir := latestCursorLogDir(cursorLogsRoot())
	if dir == "" {
		return "", "", ""
	}
	const tailBytes = 64 << 10
	const window = 60 * time.Second

	// Pass 1: find the newest matching composerId error in Cursor Structured Logs to pin requestId and message.
	structFiles, _ := filepath.Glob(filepath.Join(dir, "window*", "exthost", "anysphere.cursor-always-local", "Cursor Structured Logs*.log"))
	sortFilesByMtimeDesc(structFiles)
	var fallbackMsg string
	var matchedAt time.Time
	for i, fp := range structFiles {
		if i >= 4 {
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
	compFiles, _ := filepath.Glob(filepath.Join(dir, "window*", "composer.log"))
	sortFilesByMtimeDesc(compFiles)
	const marker = "Error in AI response:"
	for i, fp := range compFiles {
		if i >= 2 {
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
