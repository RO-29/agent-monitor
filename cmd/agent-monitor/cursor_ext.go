package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Cursor bridge: the agent-monitor extension in each Cursor window long-polls here and runs Cursor's own commands.

type cursorExtOp struct {
	ID         string `json:"id"`
	Op         string `json:"op"`
	ComposerID string `json:"composerId,omitempty"`
	Text       string `json:"text,omitempty"`
	Index      *int   `json:"index,omitempty"`
}

type cursorExtWin struct {
	folders       []string
	version       string
	cursorVersion string
	seen          time.Time
	ops           []cursorExtOp
	wake          chan struct{}
}

type cursorExtResult struct {
	ok  bool
	err string
}

var cursorExt = struct {
	sync.Mutex
	wins    map[string]*cursorExtWin
	waiters map[string]chan cursorExtResult
}{wins: map[string]*cursorExtWin{}, waiters: map[string]chan cursorExtResult{}}

const cursorExtLive = 60 * time.Second

var errCursorExtOff = errors.New("the agent-monitor extension is not running in Cursor; install it with bin/install-cursor-ext.sh, then reload Cursor")

// cursorExtWindows counts Cursor windows whose extension polled within a minute.
func cursorExtWindows(now time.Time) int {
	cursorExt.Lock()
	defer cursorExt.Unlock()
	n := 0
	for id, w := range cursorExt.wins {
		switch age := now.Sub(w.seen); {
		case age <= cursorExtLive:
			n++
		case age > 10*time.Minute:
			delete(cursorExt.wins, id)
		}
	}
	return n
}

func removeCursorExtOpLocked(w *cursorExtWin, id string) {
	if w == nil || len(w.ops) == 0 {
		return
	}
	out := w.ops[:0]
	for _, op := range w.ops {
		if op.ID != id {
			out = append(out, op)
		}
	}
	w.ops = out
}

// cursorExtRun sends an op to every live window (all) or to the window that best fits cwd, then waits for an answer.
// With all, the first ok wins: Cursor's commands do nothing in a window that has not loaded the chat.
func cursorExtRun(op, composerID, text, cwd string, all bool, wait time.Duration) error {
	return cursorExtRunWithIndex(op, composerID, text, cwd, nil, all, wait)
}

func cursorExtRunWithIndex(op, composerID, text, cwd string, index *int, all bool, wait time.Duration) error {
	id := "op_" + newApprovalID()[3:]
	ch := make(chan cursorExtResult, 16)
	now := time.Now()
	cursorExt.Lock()
	var targets []*cursorExtWin
	var best *cursorExtWin
	bestScore := -1
	for _, w := range cursorExt.wins {
		if now.Sub(w.seen) > cursorExtLive {
			continue
		}
		targets = append(targets, w)
		if s := cursorWinScore(w, cwd); s > bestScore || (s == bestScore && w.seen.After(best.seen)) {
			best, bestScore = w, s
		}
	}
	if !all && best != nil {
		targets = []*cursorExtWin{best}
	}
	for _, w := range targets {
		w.ops = append(w.ops, cursorExtOp{ID: id, Op: op, ComposerID: composerID, Text: text, Index: index})
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
	if len(targets) > 0 {
		cursorExt.waiters[id] = ch
	}
	cursorExt.Unlock()
	if len(targets) == 0 {
		return errCursorExtOff
	}
	defer func() {
		cursorExt.Lock()
		delete(cursorExt.waiters, id)
		for _, w := range targets {
			removeCursorExtOpLocked(w, id)
		}
		cursorExt.Unlock()
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	last := ""
	for range targets {
		select {
		case r := <-ch:
			if r.ok {
				return nil
			}
			last = r.err
		case <-timer.C:
			return errors.New("Cursor did not answer in time")
		}
	}
	return errors.New("Cursor: " + firstOf(last, "the command failed"))
}

// cursorWinScore prefers the window whose workspace folder holds cwd, the deepest folder first.
func cursorWinScore(w *cursorExtWin, cwd string) int {
	best := 0
	for _, f := range w.folders {
		if f != "" && cwd != "" && (cwd == f || strings.HasPrefix(cwd, strings.TrimSuffix(f, "/")+"/")) {
			best = max(best, len(f))
		}
	}
	return best
}

func registerCursorExtRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/cursor/ext/poll", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Window        string   `json:"window"`
			Folders       []string `json:"folders"`
			Version       string   `json:"version"`
			CursorVersion string   `json:"cursorVersion"`
			Wait          int      `json:"wait"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.Window == "" || len(in.Window) > 80 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "window required"})
			return
		}
		take := func() (*cursorExtWin, []cursorExtOp) {
			cursorExt.Lock()
			defer cursorExt.Unlock()
			win := cursorExt.wins[in.Window]
			if win == nil {
				win = &cursorExtWin{wake: make(chan struct{}, 1)}
				cursorExt.wins[in.Window] = win
			}
			if len(in.Folders) > 20 {
				in.Folders = in.Folders[:20]
			}
			win.folders, win.version, win.cursorVersion, win.seen = in.Folders, in.Version, in.CursorVersion, time.Now()
			ops := win.ops
			win.ops = nil
			return win, ops
		}
		win, ops := take()
		if len(ops) == 0 {
			wait := time.Duration(min(max(in.Wait, 0), 25)) * time.Second
			select {
			case <-win.wake:
			case <-time.After(wait):
			case <-r.Context().Done():
				return
			}
			_, ops = take()
		}
		if ops == nil {
			ops = []cursorExtOp{}
		}
		writeJSON(w, map[string]any{"ops": ops})
	})
	mux.HandleFunc("POST /api/cursor/ext/result", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID    string `json:"id"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		cursorExt.Lock()
		ch := cursorExt.waiters[in.ID]
		cursorExt.Unlock()
		if ch != nil {
			select {
			case ch <- cursorExtResult{ok: in.OK, err: cleanTitle(in.Error)}:
			default:
			}
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/cursor/status", func(w http.ResponseWriter, r *http.Request) {
		conn, ax, running, ready := deskAXStatus(time.Now())
		writeJSON(w, map[string]any{
			"windows":        cursorExtWindows(time.Now()),
			"officialBridge": cursorOfficialBridge(),
			"fullAuto":       cursorDesktopFullAuto(),
			"deskAx":         ready,
			"deskConnected":  conn,
			"deskAxTrusted":  ax,
			"cursorRunning":  running,
		})
	})
}

// ── chats that wait for an approval in Cursor's own window ──

type cursorWait struct {
	ID, Name, Ws        string
	Updated             int64
	Seq                 int
	BubbleKey           string
	ToolCallID          string
	PromptKind          string
	Message             string
	ToolName            string
	ToolHint            string
	PlanURI             string
	AllowlistCandidates []string
	Hints               []string
	SubagentID          string
	SubagentName        string
}

func cursorWaitOrigin(c cursorWait) string {
	return firstOf(c.SubagentID, c.ID)
}

func cursorWaitFP(c cursorWait) string {
	base := firstOf(c.BubbleKey, strconv.FormatInt(c.Updated, 10))
	if c.SubagentID != "" {
		return "sub:" + c.SubagentID + ":" + base
	}
	return base
}

type cursorRawWait struct {
	wait               cursorWait
	originID           string
	bubbleCreatedAt    int64
	parentTaskTerminal bool
	inGlassTab         bool
}

type cursorWaitSnapshot struct {
	at        time.Time
	stamp     string
	expiresAt int64
	list      []cursorWait
}

var cursorWaitCache struct {
	sync.Mutex
	gen       uint64
	at        time.Time
	stamp     string
	dbStamp   string
	expiresAt int64
	rawDBList []cursorRawWait
	list      []cursorWait
}

var cursorWaitNowHook = struct {
	sync.RWMutex
	fn func() time.Time
}{}

func cursorWaitNow() time.Time {
	cursorWaitNowHook.RLock()
	fn := cursorWaitNowHook.fn
	cursorWaitNowHook.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func cursorSetWaitNowForTest(fn func() time.Time) (restore func()) {
	cursorWaitNowHook.Lock()
	prev := cursorWaitNowHook.fn
	cursorWaitNowHook.fn = fn
	cursorWaitNowHook.Unlock()
	return func() {
		cursorWaitNowHook.Lock()
		cursorWaitNowHook.fn = prev
		cursorWaitNowHook.Unlock()
	}
}

var (
	cursorWaitRefreshMu        sync.Mutex
	cursorWaitRefreshOnce      sync.Once
	cursorWaitRefresherRunning atomic.Bool
	cursorWaitRefresherPaused  atomic.Bool
	cursorWaitWakeCh           = make(chan struct{}, 1)
	cursorWaitSnap             atomic.Pointer[cursorWaitSnapshot]
)

type cursorHeaderMeta struct {
	pageCount   int
	totalBytes  int64
	lastPageKey string
}

type cursorPendingMeta struct {
	updatedAt    int64
	checkpointAt int64
	blocking     bool
	header       cursorHeaderMeta
}

type cursorPendingCacheEntry struct {
	meta        cursorPendingMeta
	dbStamp     string
	headCount   int
	lastBid     string
	tailBaseSeq int
	tailHeads   []cursorBubbleHead
	infos       []cursorPendingInfo
	lastUsed    int64
}

var cursorPendingCache = struct {
	sync.Mutex
	m map[string]cursorPendingCacheEntry
}{m: map[string]cursorPendingCacheEntry{}}

var cursorParentTaskCache = struct {
	sync.Mutex
	stamp string
	m     map[string]bool
}{m: map[string]bool{}}

func clearCursorParentTaskCache() {
	cursorParentTaskCache.Lock()
	cursorParentTaskCache.stamp = ""
	cursorParentTaskCache.m = map[string]bool{}
	cursorParentTaskCache.Unlock()
}

func cursorWaitFileStampParts() (string, string) {
	dbStamp := cursorDesktopFileStamp()
	if dbStamp == "" {
		return "", ""
	}
	full := dbStamp
	if logStamp := cursorRendererLogStamp(); logStamp != "" {
		full += "|rlog:" + logStamp
	}
	if ahStamp := cursorAgentHostLogStamp(); ahStamp != "" {
		full += "|ah:" + ahStamp
	}
	return full, dbStamp
}

func cursorWaitFileStamp() string {
	stamp, _ := cursorWaitFileStampParts()
	return stamp
}

// cursorWaitingCached returns the last scanned waits without opening SQLite on hot paths.
func cursorWaitingCached() []cursorWait {
	if snap := cursorWaitSnap.Load(); snap != nil {
		if snap.expiresAt > 0 && cursorWaitNow().UnixMilli() >= snap.expiresAt {
			nudgeCursorWaitRefresher()
		}
		return snap.list
	}
	cursorWaitCache.Lock()
	list := cursorWaitCache.list
	cursorWaitCache.Unlock()
	return list
}

func nudgeCursorWaitRefresher() {
	select {
	case cursorWaitWakeCh <- struct{}{}:
	default:
	}
}

func startCursorWaitRefresher() {
	cursorWaitRefreshOnce.Do(func() {
		cursorWaitRefresherRunning.Store(true)
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			refresh := func() {
				if cursorWaitRefresherPaused.Load() {
					return
				}
				st := cursorWaitFileStamp()
				snap := cursorWaitSnap.Load()
				expired := snap != nil && snap.expiresAt > 0 && cursorWaitNow().UnixMilli() >= snap.expiresAt
				if st == "" || (snap != nil && snap.stamp == st && !expired) {
					return
				}
				cursorWaitingRefresh(false)
			}
			refresh()
			for {
				select {
				case <-ticker.C:
					refresh()
				case <-cursorWaitWakeCh:
					refresh()
				}
			}
		}()
	})
}

func cursorResolveRootDB(db *sql.DB, startID, directParent, rootParent string) (rootID, rootName, rootWs string, ok bool) {
	visited := map[string]bool{startID: true}
	cur := firstOf(directParent, rootParent)
	usedFallbackRoot := cur == rootParent && rootParent != ""
	for range 16 {
		if cur == "" || visited[cur] {
			return "", "", "", false
		}
		visited[cur] = true
		var arch, isSub int64
		var ws, val string
		err := db.QueryRow(`SELECT COALESCE(isArchived,0), COALESCE(isSubagent,0), COALESCE(workspaceId,''), COALESCE(value,'') FROM composerHeaders WHERE composerId=? LIMIT 1`, cur).Scan(&arch, &isSub, &ws, &val)
		if err == nil {
			if arch != 0 {
				return "", "", "", false
			}
			var h struct {
				Name         string `json:"name"`
				SubagentInfo struct {
					ParentComposerID         string `json:"parentComposerId"`
					RootParentConversationID string `json:"rootParentConversationId"`
				} `json:"subagentInfo"`
			}
			_ = json.Unmarshal([]byte(val), &h)
			if isSub == 0 {
				return cur, h.Name, ws, true
			}
			next := firstOf(h.SubagentInfo.ParentComposerID, h.SubagentInfo.RootParentConversationID)
			if next == "" {
				return "", "", "", false
			}
			cur = next
			continue
		}
		if !usedFallbackRoot && rootParent != "" && !visited[rootParent] {
			usedFallbackRoot = true
			cur = rootParent
			continue
		}
		cursorSubs.mu.Lock()
		sub, found := cursorSubs.byChild[cur]
		cursorSubs.mu.Unlock()
		if found && sub.Parent != "" {
			cur = sub.Parent
			continue
		}
		return cur, "", "", true
	}
	return "", "", "", false
}

func formatSubagentWaitMessage(subName, msg string) string {
	subName = strings.TrimSpace(subName)
	if subName == "" {
		return msg
	}
	if strings.TrimSpace(msg) == "" {
		msg = "Cursor waits for approval in this subagent."
	}
	return "[" + subName + "] " + msg
}

// cursorWaiting lists desktop chats (including non-archived subagents) blocked on a Cursor native approval.
func cursorWaiting(fresh bool) []cursorWait {
	if !fresh && cursorWaitRefresherRunning.Load() && !cursorWaitRefresherPaused.Load() {
		if snap := cursorWaitSnap.Load(); snap != nil && snap.stamp != "" {
			now := cursorWaitNow()
			if snap.expiresAt > 0 && now.UnixMilli() >= snap.expiresAt {
				return cursorWaitingRefresh(false)
			}
			if now.Sub(snap.at) >= 250*time.Millisecond {
				if st := cursorWaitFileStamp(); st != "" && st != snap.stamp {
					nudgeCursorWaitRefresher()
				}
			}
			return snap.list
		}
	}
	return cursorWaitingRefresh(fresh)
}

var cursorOpenDesktopHook = struct {
	sync.RWMutex
	fn func() (*sql.DB, error)
}{}

func cursorOpenDesktopForWaits() (*sql.DB, error) {
	cursorOpenDesktopHook.RLock()
	fn := cursorOpenDesktopHook.fn
	cursorOpenDesktopHook.RUnlock()
	if fn != nil {
		return fn()
	}
	return openCursorDesktop()
}

func cursorSetOpenDesktopForTest(fn func() (*sql.DB, error)) (restore func()) {
	cursorOpenDesktopHook.Lock()
	prev := cursorOpenDesktopHook.fn
	cursorOpenDesktopHook.fn = fn
	cursorOpenDesktopHook.Unlock()
	return func() {
		cursorOpenDesktopHook.Lock()
		cursorOpenDesktopHook.fn = prev
		cursorOpenDesktopHook.Unlock()
	}
}

func cursorWaitingRefresh(fresh bool) []cursorWait {
	stamp, dbStamp := cursorWaitFileStampParts()
	if !fresh {
		now := cursorWaitNow()
		nowMs := now.UnixMilli()
		cursorWaitCache.Lock()
		expired := cursorWaitCache.expiresAt > 0 && nowMs >= cursorWaitCache.expiresAt
		if !expired && ((stamp != "" && cursorWaitCache.stamp == stamp) || (stamp == "" && !cursorWaitCache.at.IsZero() && now.Sub(cursorWaitCache.at) < 500*time.Millisecond)) {
			list := cursorWaitCache.list
			cursorWaitCache.Unlock()
			return list
		}
		cursorWaitCache.Unlock()
	}

	cursorWaitRefreshMu.Lock()
	defer cursorWaitRefreshMu.Unlock()
	stamp, dbStamp = cursorWaitFileStampParts()
	now := cursorWaitNow()
	nowMs := now.UnixMilli()
	cursorWaitCache.Lock()
	startGen := cursorWaitCache.gen
	if !fresh {
		expired := cursorWaitCache.expiresAt > 0 && nowMs >= cursorWaitCache.expiresAt
		if !expired && ((stamp != "" && cursorWaitCache.stamp == stamp) || (stamp == "" && !cursorWaitCache.at.IsZero() && now.Sub(cursorWaitCache.at) < 500*time.Millisecond)) {
			list := cursorWaitCache.list
			cursorWaitCache.Unlock()
			return list
		}
	}
	var rawList []cursorRawWait
	reusedDB := false
	if !fresh && dbStamp != "" && cursorWaitCache.stamp != "" && cursorWaitCache.dbStamp == dbStamp {
		rawList = cursorWaitCache.rawDBList
		reusedDB = true
	}
	cursorWaitCache.Unlock()

	if !reusedDB {
		var ok bool
		rawList, ok = cursorScanRawWaitsDB(dbStamp, !fresh)
		if !ok {
			// Keep previous waits and leave stamps blank so the next tick retries openCursorDesktop.
			failNow := cursorWaitNow()
			cursorWaitCache.Lock()
			if cursorWaitCache.gen != startGen {
				cursorWaitCache.Unlock()
				return nil
			}
			cursorWaitCache.at = failNow
			cursorWaitCache.stamp = ""
			cursorWaitCache.dbStamp = ""
			prevList := cursorWaitCache.list
			if prev := cursorWaitSnap.Load(); prev != nil {
				if prevList == nil {
					prevList = prev.list
				}
				cursorWaitSnap.Store(&cursorWaitSnapshot{at: failNow, stamp: "", expiresAt: prev.expiresAt, list: prev.list})
			}
			cursorWaitCache.Unlock()
			return prevList
		}
	}

	list, expiresAt := cursorFilterRawWaits(rawList)
	// Keep pending prompts in deterministic oldest-first FIFO order across polls.
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.Updated != b.Updated {
			return a.Updated < b.Updated
		}
		if cursorWaitOrigin(a) == cursorWaitOrigin(b) && a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		if a.SubagentID != b.SubagentID {
			return a.SubagentID < b.SubagentID
		}
		if a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		return a.BubbleKey < b.BubbleKey
	})
	if cur := cursorWaitFileStamp(); cur == "" || cur == stamp {
		doneNow := cursorWaitNow()
		cursorWaitCache.Lock()
		if cursorWaitCache.gen == startGen {
			cursorWaitCache.at = doneNow
			cursorWaitCache.stamp = stamp
			cursorWaitCache.dbStamp = dbStamp
			cursorWaitCache.expiresAt = expiresAt
			cursorWaitCache.rawDBList = rawList
			cursorWaitCache.list = list
			cursorWaitSnap.Store(&cursorWaitSnapshot{at: doneNow, stamp: stamp, expiresAt: expiresAt, list: list})
		}
		cursorWaitCache.Unlock()
	}
	return list
}

func cursorScanRawWaitsDB(dbStamp string, useCache bool) ([]cursorRawWait, bool) {
	db, err := cursorOpenDesktopForWaits()
	if err != nil {
		return nil, false
	}
	defer db.Close()
	since := time.Now().Add(-12 * time.Hour).UnixMilli()

	type cand struct {
		id, ws, name       string
		parent, rootParent string
		parentToolCallID   string
		updated            int64
		checkpointAt       int64
		blocking, isSub    bool
	}
	var cands []cand
	seenCand := map[string]bool{}
	collect := func(query string, args ...any) {
		rows, err := db.Query(query, args...)
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var id, ws, val string
			var ts, cp, isSub int64
			if rows.Scan(&id, &ws, &ts, &cp, &val, &isSub) != nil || id == "" || seenCand[id] {
				continue
			}
			seenCand[id] = true
			var h struct {
				Name         string `json:"name"`
				Blocking     bool   `json:"hasBlockingPendingActions"`
				SubagentInfo struct {
					ParentComposerID         string   `json:"parentComposerId"`
					RootParentConversationID string   `json:"rootParentConversationId"`
					ToolCallID               string   `json:"toolCallId"`
					ToolCallIDHistory        []string `json:"toolCallIdHistory"`
				} `json:"subagentInfo"`
			}
			_ = json.Unmarshal([]byte(val), &h)
			parentTC := strings.TrimSpace(h.SubagentInfo.ToolCallID)
			if parentTC == "" {
				for i := len(h.SubagentInfo.ToolCallIDHistory) - 1; i >= 0; i-- {
					if s := strings.TrimSpace(h.SubagentInfo.ToolCallIDHistory[i]); s != "" {
						parentTC = s
						break
					}
				}
			}
			cands = append(cands, cand{
				id: id, ws: ws, name: h.Name, updated: ts, checkpointAt: cp, blocking: h.Blocking, isSub: isSub != 0,
				parent: h.SubagentInfo.ParentComposerID, rootParent: h.SubagentInfo.RootParentConversationID,
				parentToolCallID: parentTC,
			})
		}
	}
	// Separate slices keep finished subagent churn from crowding out active parents or blocking rows.
	const tsExpr = `MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0), COALESCE(createdAt,0))`
	collect(`SELECT composerId, COALESCE(workspaceId,''), `+tsExpr+` AS ts, COALESCE(checkpointAt,0), COALESCE(value,''), COALESCE(isSubagent,0)
		FROM composerHeaders
		WHERE COALESCE(isArchived,0)=0 AND `+tsExpr+` > ?
		  AND json_valid(value) AND COALESCE(json_extract(value,'$.hasBlockingPendingActions'),0)=1
		ORDER BY ts DESC LIMIT 200`, since)
	collect(`SELECT composerId, COALESCE(workspaceId,''), `+tsExpr+` AS ts, COALESCE(checkpointAt,0), COALESCE(value,''), COALESCE(isSubagent,0)
		FROM composerHeaders
		WHERE COALESCE(isArchived,0)=0 AND COALESCE(isSubagent,0)=0 AND `+tsExpr+` > ?
		ORDER BY ts DESC LIMIT 120`, since)
	collect(`SELECT composerId, COALESCE(workspaceId,''), `+tsExpr+` AS ts, COALESCE(checkpointAt,0), COALESCE(value,''), COALESCE(isSubagent,0)
		FROM composerHeaders
		WHERE COALESCE(isArchived,0)=0 AND COALESCE(isSubagent,0)=1 AND `+tsExpr+` > ?
		ORDER BY ts DESC LIMIT 300`, since)
	// Cursor often leaves subagent lastUpdatedAt NULL, so also scan subagents of active parents.
	var activeParents []string
	for _, c := range cands {
		if !c.isSub {
			activeParents = append(activeParents, c.id)
		}
	}
	if len(activeParents) > 0 {
		subSince := time.Now().Add(-72 * time.Hour).UnixMilli()
		ph := strings.Repeat("?,", len(activeParents))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, 1+2*len(activeParents))
		args = append(args, subSince)
		for _, pid := range activeParents {
			args = append(args, pid)
		}
		for _, pid := range activeParents {
			args = append(args, pid)
		}
		collect(`SELECT composerId, COALESCE(workspaceId,''), `+tsExpr+` AS ts, COALESCE(checkpointAt,0), COALESCE(value,''), COALESCE(isSubagent,0)
			FROM composerHeaders
			WHERE COALESCE(isArchived,0)=0 AND COALESCE(isSubagent,0)=1 AND `+tsExpr+` > ?
			  AND json_valid(value)
			  AND (json_extract(value,'$.subagentInfo.parentComposerId') IN (`+ph+`)
			    OR json_extract(value,'$.subagentInfo.rootParentConversationId') IN (`+ph+`))
			ORDER BY ts DESC LIMIT 300`, args...)
	}

	resolveTarget := func(c cand) (targetID, targetName, targetWs, subID, subName string, ok bool) {
		if !c.isSub {
			return c.id, c.name, c.ws, "", "", true
		}
		parentID, parentName, parentWs, valid := cursorResolveRootDB(db, c.id, c.parent, c.rootParent)
		if !valid || parentID == "" {
			return "", "", "", "", "", false
		}
		sn := strings.TrimSpace(c.name)
		if sn == "" {
			cursorSubs.mu.Lock()
			if sub, found := cursorSubs.byChild[c.id]; found {
				sn = strings.TrimSpace(sub.Name)
			}
			cursorSubs.mu.Unlock()
		}
		return parentID, parentName, firstOf(parentWs, c.ws), c.id, sn, true
	}

	headerMeta := cursorLoadHeaderMeta(db)
	glassTabCache := map[string]map[string]bool{}
	var rawList []cursorRawWait
	hasBubbleByComposer := map[string]bool{}
	hasChildBubbleForParent := map[string]bool{}
	var legacyCands []cand
	for _, c := range cands {
		meta := cursorPendingMeta{
			updatedAt:    c.updated,
			checkpointAt: c.checkpointAt,
			blocking:     c.blocking,
			header:       headerMeta[c.id],
		}
		if infos := cursorPendingBubbleInfoRaw(db, c.id, meta, dbStamp, useCache); len(infos) > 0 {
			tid, tname, tws, subID, subName, valid := resolveTarget(c)
			if !valid {
				continue
			}
			hasBubbleByComposer[c.id] = true
			if subID != "" {
				hasChildBubbleForParent[tid] = true
			}
			parentTerm := false
			inGlassTab := false
			if subID != "" {
				parentTerm = cursorParentTaskBubbleTerminal(db, firstOf(c.parent, tid), subID, c.parentToolCallID, dbStamp)
				if parentTerm {
					inGlassTab = cursorGlassTabHasAgent(db, tid, subID, glassTabCache)
				}
			}
			for _, info := range infos {
				msg := info.msg
				hints := append([]string{}, info.hints...)
				if subID != "" {
					msg = formatSubagentWaitMessage(subName, msg)
					if subName != "" {
						hints = append(hints, subName)
					}
				}
				updated := c.updated
				if info.createdAt > 0 {
					updated = info.createdAt
				}
				tcID := cursorExtractToolCallID(info.toolCallID, info.bubbleID)
				rawList = append(rawList, cursorRawWait{
					wait: cursorWait{
						ID: tid, Name: tname, Ws: tws, Updated: updated, Seq: info.seq, BubbleKey: info.bkey,
						ToolCallID: tcID, PromptKind: info.promptKind, Message: msg,
						ToolName: info.toolName, ToolHint: info.toolHint, PlanURI: info.planURI,
						AllowlistCandidates: info.allowlistCandidates, Hints: hints,
						SubagentID: subID, SubagentName: subName,
					},
					originID:           c.id,
					bubbleCreatedAt:    info.createdAt,
					parentTaskTerminal: parentTerm,
					inGlassTab:         inGlassTab,
				})
			}
			continue
		}
		if c.blocking {
			legacyCands = append(legacyCands, c)
		}
	}
	for _, c := range legacyCands {
		tid, tname, tws, subID, subName, valid := resolveTarget(c)
		if !valid || hasBubbleByComposer[c.id] || (!c.isSub && hasChildBubbleForParent[tid]) || !cursorLegacyChatActive(db, c.id) {
			continue
		}
		parentTerm := false
		inGlassTab := false
		if subID != "" {
			parentTerm = cursorParentTaskBubbleTerminal(db, firstOf(c.parent, tid), subID, c.parentToolCallID, dbStamp)
			if parentTerm {
				inGlassTab = cursorGlassTabHasAgent(db, tid, subID, glassTabCache)
			}
		}
		msg := ""
		var hints []string
		if subID != "" {
			msg = formatSubagentWaitMessage(subName, "")
			if subName != "" {
				hints = append(hints, subName)
			}
		}
		rawList = append(rawList, cursorRawWait{
			wait: cursorWait{
				ID: tid, Name: tname, Ws: tws, Updated: c.updated, Message: msg, Hints: hints,
				SubagentID: subID, SubagentName: subName,
			},
			originID:           c.id,
			parentTaskTerminal: parentTerm,
			inGlassTab:         inGlassTab,
		})
	}
	return rawList, true
}

func cursorFilterRawWaits(raw []cursorRawWait) ([]cursorWait, int64) {
	if len(raw) == 0 {
		return nil, 0
	}
	now := cursorWaitNow()
	held, resumedAt, releasedAt := scanCursorWakelocks()
	ah := cursorAgentHostSnapshot()
	out := make([]cursorWait, 0, len(raw))
	var earliestExpiry int64
	for _, rw := range raw {
		w := rw.wait
		if rw.bubbleCreatedAt > 0 {
			if res := resumedAt[rw.originID]; res > rw.bubbleCreatedAt && releasedAt[rw.originID] < res {
				continue
			}
		}
		if ah.isToolCallResolved(w.ToolCallID, rw.bubbleCreatedAt) {
			continue
		}
		var itemExp int64
		if w.SubagentID != "" {
			cleared, overrideExp := ah.isSubagentClearedWithExpiry(w.SubagentID, w.ToolCallID, rw.bubbleCreatedAt, w.Updated, held[w.SubagentID], now)
			if cleared {
				continue
			}
			itemExp = overrideExp
		}
		if rw.parentTaskTerminal && !rw.inGlassTab {
			exp, open := ah.openApprovalExpiryFor(rw.originID, w.ToolCallID, held[rw.originID], now)
			if !open {
				continue
			}
			if itemExp == 0 || (exp > 0 && exp < itemExp) {
				itemExp = exp
			}
		}
		if itemExp > 0 && (earliestExpiry == 0 || itemExp < earliestExpiry) {
			earliestExpiry = itemExp
		}
		out = append(out, w)
	}
	return out, earliestExpiry
}

func cursorLoadHeaderMeta(db *sql.DB) map[string]cursorHeaderMeta {
	rows, err := db.Query(`SELECT key, COALESCE(octet_length(value),0) FROM cursorDiskKV WHERE key >= 'composerConvHeaders:' AND key < 'composerConvHeaders;'`)
	if err != nil {
		rows, err = db.Query(`SELECT key, COALESCE(length(value),0) FROM cursorDiskKV WHERE key >= 'composerConvHeaders:' AND key < 'composerConvHeaders;'`)
		if err != nil {
			return nil
		}
	}
	defer rows.Close()
	out := map[string]cursorHeaderMeta{}
	const prefix = "composerConvHeaders:"
	for rows.Next() {
		var k string
		var n int64
		if rows.Scan(&k, &n) != nil {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		cid, _, ok := strings.Cut(rest, ":")
		if !ok || cid == "" {
			continue
		}
		m := out[cid]
		m.pageCount++
		m.totalBytes += n
		if k > m.lastPageKey {
			m.lastPageKey = k
		}
		out[cid] = m
	}
	return out
}

func cursorFetchBubblesBatched(db *sql.DB, composerID string, bids []string) (map[string][]byte, error) {
	if len(bids) == 0 {
		return nil, nil
	}
	prefix := "bubbleId:" + composerID + ":"
	out := make(map[string][]byte, len(bids))
	const chunkSize = 200
	for start := 0; start < len(bids); start += chunkSize {
		end := min(start+chunkSize, len(bids))
		chunk := bids[start:end]
		ph := strings.Repeat("?,", len(chunk))
		ph = ph[:len(ph)-1]
		args := make([]any, len(chunk))
		for i, bid := range chunk {
			args[i] = prefix + bid
		}
		rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k string
			var v []byte
			if err := rows.Scan(&k, &v); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if len(v) > 0 {
				out[strings.TrimPrefix(k, prefix)] = append([]byte(nil), v...)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func cursorIsTaskToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "task", "task_v2", "subagent":
		return true
	}
	return false
}

func cursorTaskBubbleIsTerminal(braw []byte) bool {
	var b struct {
		Tool *struct {
			Name           string `json:"name"`
			Status         string `json:"status"`
			AdditionalData *struct {
				Status                     string `json:"status"`
				TerminationReason          string `json:"terminationReason"`
				BackgroundCompletionStatus string `json:"backgroundCompletionStatus"`
			} `json:"additionalData"`
		} `json:"toolFormerData"`
	}
	if json.Unmarshal(braw, &b) != nil || b.Tool == nil {
		return false
	}
	name := strings.TrimSpace(b.Tool.Name)
	if name != "" && !cursorIsTaskToolName(name) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(b.Tool.Status)) {
	case "completed", "error", "cancelled", "canceled", "aborted", "failed":
		return true
	}
	if b.Tool.AdditionalData != nil {
		if strings.TrimSpace(b.Tool.AdditionalData.TerminationReason) != "" {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.BackgroundCompletionStatus)) {
		case "success", "error", "cancelled", "canceled", "completed", "failed", "aborted":
			return true
		}
		switch strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.Status)) {
		case "success", "error", "cancelled", "canceled", "completed", "failed", "aborted":
			return true
		}
	}
	return false
}

func cursorParentTaskBubbleFromRecentHeaders(db *sql.DB, parentID, childID, toolCallID string) (found, terminal bool, err error) {
	var heads []cursorBubbleHead
	if pages := cursorConvHeaderPages(db, parentID); len(pages) > 0 {
		from := max(0, len(pages)-2)
		for _, pg := range pages[from:] {
			heads = append(heads, parseCursorHeaderPage(pg.val)...)
		}
	}
	if len(heads) == 0 {
		var raw []byte
		qerr := db.QueryRow(`SELECT json_extract(value,'$.fullConversationHeadersOnly') FROM cursorDiskKV WHERE key=?`, "composerData:"+parentID).Scan(&raw)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return false, false, qerr
		}
		if qerr == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &heads)
		}
	}
	if len(heads) == 0 {
		return false, false, nil
	}
	start := max(0, len(heads)-60)
	seen := make(map[string]bool, len(heads)-start)
	bids := make([]string, 0, len(heads)-start)
	for i := len(heads) - 1; i >= start; i-- {
		bid := heads[i].BubbleID
		if bid == "" || heads[i].Type == 1 || seen[bid] {
			continue
		}
		seen[bid] = true
		bids = append(bids, bid)
	}
	rawByID, err := cursorFetchBubblesBatched(db, parentID, bids)
	if err != nil {
		return false, false, err
	}
	for i := len(heads) - 1; i >= start; i-- {
		braw := rawByID[heads[i].BubbleID]
		if len(braw) == 0 {
			continue
		}
		var b struct {
			Tool *struct {
				Name           string          `json:"name"`
				ToolCallID     string          `json:"toolCallId"`
				Result         json.RawMessage `json:"result"`
				AdditionalData *struct {
					SubagentComposerID string `json:"subagentComposerId"`
				} `json:"additionalData"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(braw, &b) != nil || b.Tool == nil || !cursorIsTaskToolName(b.Tool.Name) {
			continue
		}
		matched := false
		if childID != "" && b.Tool.AdditionalData != nil && strings.TrimSpace(b.Tool.AdditionalData.SubagentComposerID) == childID {
			matched = true
		}
		if !matched && childID != "" && len(b.Tool.Result) > 0 {
			var res struct {
				AgentID string `json:"agentId"`
			}
			if json.Unmarshal(cursorUnwrapJSON(b.Tool.Result), &res) == nil && strings.TrimSpace(res.AgentID) == childID {
				matched = true
			}
		}
		if !matched && toolCallID != "" && strings.TrimSpace(b.Tool.ToolCallID) == toolCallID {
			matched = true
		}
		if matched {
			return true, cursorTaskBubbleIsTerminal(braw), nil
		}
	}
	return false, false, nil
}

// cursorParentTaskBubbleByToolCallID verifies exact JSON toolCallId equality so instr key matches never collide.
func cursorParentTaskBubbleByToolCallID(db *sql.DB, parentID, toolCallID string) (found, terminal bool, err error) {
	if parentID == "" || toolCallID == "" {
		return false, false, nil
	}
	prefix := "bubbleId:" + parentID + ":"
	upper := "bubbleId:" + parentID + ";"
	rows, err := db.Query(`SELECT value FROM cursorDiskKV WHERE key >= ? AND key < ? AND instr(key, ?) > 0`, prefix, upper, toolCallID)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var braw []byte
		if err := rows.Scan(&braw); err != nil {
			return false, false, err
		}
		if len(braw) == 0 {
			continue
		}
		var b struct {
			Tool *struct {
				Name       string `json:"name"`
				ToolCallID string `json:"toolCallId"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(braw, &b) != nil || b.Tool == nil {
			continue
		}
		if !cursorIsTaskToolName(b.Tool.Name) || strings.TrimSpace(b.Tool.ToolCallID) != toolCallID {
			continue
		}
		return true, cursorTaskBubbleIsTerminal(braw), nil
	}
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	return false, false, nil
}

func cursorParentTaskBubbleTerminal(db *sql.DB, parentID, childID, toolCallID, dbStamp string) bool {
	if parentID == "" || (toolCallID == "" && childID == "") {
		return false
	}
	cacheKey := cursorDesktopDir() + "\x00" + parentID + "\x00" + childID + "\x00" + toolCallID
	if dbStamp != "" {
		cursorParentTaskCache.Lock()
		if cursorParentTaskCache.stamp != dbStamp {
			cursorParentTaskCache.stamp = dbStamp
			cursorParentTaskCache.m = map[string]bool{}
		}
		if v, ok := cursorParentTaskCache.m[cacheKey]; ok {
			cursorParentTaskCache.Unlock()
			return v
		}
		cursorParentTaskCache.Unlock()
	}

	// Scan recent parent headers newest-first so a resumed subagent's live task_v2 wins over an older completed one.
	found, term, err := cursorParentTaskBubbleFromRecentHeaders(db, parentID, childID, toolCallID)
	if err != nil {
		return false
	}
	if !found && toolCallID != "" {
		_, term, err = cursorParentTaskBubbleByToolCallID(db, parentID, toolCallID)
		if err != nil {
			return false
		}
	}
	if dbStamp != "" {
		cursorParentTaskCache.Lock()
		if cursorParentTaskCache.stamp == dbStamp {
			cursorParentTaskCache.m[cacheKey] = term
		}
		cursorParentTaskCache.Unlock()
	}
	return term
}

func cursorGlassTabHasAgent(db *sql.DB, rootID, childID string, cache map[string]map[string]bool) bool {
	if rootID == "" || childID == "" {
		return false
	}
	tabs, loaded := cache[rootID]
	if !loaded {
		tabs = map[string]bool{}
		for _, k := range []string{"glass.agentConversationPanes." + rootID, "glass.projectConversationPanes." + rootID} {
			var raw string
			if db.QueryRow(`SELECT value FROM ItemTable WHERE key=? LIMIT 1`, k).Scan(&raw) != nil || raw == "" {
				continue
			}
			var panes struct {
				TabAgentIDs []string `json:"tabAgentIds"`
			}
			if json.Unmarshal([]byte(raw), &panes) == nil && len(panes.TabAgentIDs) > 0 {
				for _, id := range panes.TabAgentIDs {
					if id = strings.TrimSpace(id); id != "" {
						tabs[id] = true
					}
				}
				break
			}
		}
		cache[rootID] = tabs
	}
	return tabs[childID]
}

func cursorLegacyChatActive(db *sql.DB, composerID string) bool {
	var st string
	if db.QueryRow(`SELECT COALESCE(json_extract(value,'$.status'),'') FROM cursorDiskKV WHERE key=?`, "composerData:"+composerID).Scan(&st) != nil {
		return false
	}
	switch st {
	case "", "completed", "aborted", "error", "none":
		return false
	}
	return true
}

type cursorPendingInfo struct {
	bubbleID            string
	headCreatedAt       string
	bkey                string
	toolCallID          string
	promptKind          string
	msg                 string
	toolName            string
	toolHint            string
	planURI             string
	allowlistCandidates []string
	hints               []string
	createdAt           int64
	seq                 int
}

func cursorBubbleTimeMillis(raw string) int64 {
	if t := parseCursorBubbleTime(raw); !t.IsZero() {
		return t.UnixMilli()
	}
	return 0
}

func cursorReviewDone(st string) bool {
	switch st {
	case "done", "approved", "accepted", "rejected", "cancelled", "canceled", "dismissed", "skipped", "resolved":
		return true
	}
	return false
}

func cursorReviewSelectedDone(sel string) bool {
	switch sel {
	case "run", "accept", "approve", "allow", "skip", "reject", "cancel", "deny":
		return true
	}
	return false
}

func cursorHasJSONObject(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}" && s != `""` && s != "false"
}

// cursorResultIsWaiting is true when toolFormerData.result is absent, empty, or an unresolved async placeholder.
func cursorResultIsWaiting(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == `""` || trimmed == "{}" {
		return true
	}
	u := cursorUnwrapJSON(raw)
	if len(u) == 0 {
		return true
	}
	var obj map[string]any
	if json.Unmarshal(u, &obj) != nil {
		return false
	}
	if len(obj) == 0 {
		return true
	}
	if ans, ok := obj["answers"]; ok && ans != nil {
		switch v := ans.(type) {
		case []any:
			if len(v) > 0 {
				return false
			}
		case map[string]any:
			if len(v) > 0 {
				return false
			}
		}
	}
	st := strings.ToLower(strings.TrimSpace(str(obj["status"])))
	switch st {
	case "submitted", "answered", "cancelled", "canceled", "rejected", "skipped", "completed", "done", "error", "failed":
		return false
	case "pending", "waiting", "async", "requested":
		return true
	}
	for _, ak := range []string{"async", "isAsync", "pending", "waiting"} {
		if b, ok := obj[ak].(bool); ok && b {
			return true
		}
	}
	return false
}

func cursorParseStringOrName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(firstOf(str(obj["name"]), str(obj["appName"]), str(obj["title"]), str(obj["bundleId"]), str(obj["command"]), str(obj["pattern"]), str(obj["label"])))
	}
	return ""
}

func cursorParseAllowlistCandidates(raw []json.RawMessage) []string {
	var out []string
	for _, item := range raw {
		if s := cursorParseStringOrName(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cursorPromptKindForTool(toolName string) string {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "ask_question", "askquestion":
		return "question"
	case "create_plan", "createplan":
		return "plan"
	case "switch_mode", "switchmode":
		return "switch_mode"
	case "mcp_auth", "mcpauth":
		return "mcp_auth"
	case "connect_scm", "connectscm":
		return "connect_scm"
	case "computer_use", "computeruse":
		return "computer_use"
	default:
		return "approval"
	}
}

var cursorConvHeaderPagesHook = struct {
	sync.RWMutex
	fn func(*sql.DB, string) []cursorHeaderPage
}{fn: cursorConvHeaderPages}

func cursorGetConvHeaderPagesFn() func(*sql.DB, string) []cursorHeaderPage {
	cursorConvHeaderPagesHook.RLock()
	fn := cursorConvHeaderPagesHook.fn
	cursorConvHeaderPagesHook.RUnlock()
	if fn != nil {
		return fn
	}
	return cursorConvHeaderPages
}

func cursorSetConvHeaderPagesFnForTest(fn func(*sql.DB, string) []cursorHeaderPage) (restore func()) {
	cursorConvHeaderPagesHook.Lock()
	prev := cursorConvHeaderPagesHook.fn
	cursorConvHeaderPagesHook.fn = fn
	cursorConvHeaderPagesHook.Unlock()
	return func() {
		cursorConvHeaderPagesHook.Lock()
		cursorConvHeaderPagesHook.fn = prev
		cursorConvHeaderPagesHook.Unlock()
	}
}

type cursorPendingBubbleRawDoc struct {
	Type      int    `json:"type"`
	Text      string `json:"text"`
	CreatedAt string `json:"createdAt"`
	Tool      *struct {
		Name           string          `json:"name"`
		Title          string          `json:"title"`
		Description    string          `json:"description"`
		Status         string          `json:"status"`
		ToolCallID     string          `json:"toolCallId"`
		RawArgs        string          `json:"rawArgs"`
		Params         json.RawMessage `json:"params"`
		Result         json.RawMessage `json:"result"`
		AdditionalData *struct {
			Status                  string            `json:"status"`
			StartedAtMs             int64             `json:"startedAtMs"`
			BlockReason             string            `json:"blockReason"`
			SmartModeApprovalReason string            `json:"smartModeApprovalReason"`
			ReasonForAcceptReject   json.RawMessage   `json:"reasonForAcceptReject"`
			ComputerUseApp          json.RawMessage   `json:"computerUseApp"`
			PlanURI                 string            `json:"planUri"`
			CandidatesForAllowlist  []json.RawMessage `json:"candidatesForAllowlist"`
			ReviewData              *struct {
				Status         string `json:"status"`
				SelectedOption string `json:"selectedOption"`
			} `json:"reviewData"`
		} `json:"additionalData"`
	} `json:"toolFormerData"`
}

func cursorEvalPendingBubble(bid, headCreatedAt string, seq int, b *cursorPendingBubbleRawDoc) (cursorPendingInfo, bool) {
	if b == nil || b.Tool == nil || b.Tool.Name == "" {
		return cursorPendingInfo{}, false
	}
	low := strings.ToLower(strings.TrimSpace(b.Tool.Name))
	st := strings.ToLower(strings.TrimSpace(b.Tool.Status))
	adSt := ""
	rdSt := ""
	rdSel := ""
	blockReason := ""
	smartReason := ""
	hasReason := false
	computerApp := ""
	planURI := ""
	var startedAtMs int64
	var candidates []string
	if b.Tool.AdditionalData != nil {
		adSt = strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.Status))
		startedAtMs = b.Tool.AdditionalData.StartedAtMs
		blockReason = b.Tool.AdditionalData.BlockReason
		smartReason = strings.TrimSpace(b.Tool.AdditionalData.SmartModeApprovalReason)
		hasReason = cursorHasJSONObject(b.Tool.AdditionalData.ReasonForAcceptReject)
		computerApp = cursorParseStringOrName(b.Tool.AdditionalData.ComputerUseApp)
		planURI = strings.TrimSpace(b.Tool.AdditionalData.PlanURI)
		candidates = cursorParseAllowlistCandidates(b.Tool.AdditionalData.CandidatesForAllowlist)
		if b.Tool.AdditionalData.ReviewData != nil {
			rdSt = strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.ReviewData.Status))
			rdSel = strings.ToLower(strings.TrimSpace(b.Tool.AdditionalData.ReviewData.SelectedOption))
		}
	}
	reviewPending := rdSt == "requested" || rdSt == "pending" || rdSt == "waiting"

	pending := false
	switch low {
	case "create_plan", "createplan":
		if !cursorToolFailedStatus(adSt) {
			if reviewPending {
				pending = true
			} else if (st == "loading" || st == "pending" || st == "waiting") && adSt == "pending" {
				pending = true
			}
		}
	case "ask_question", "askquestion":
		if !cursorToolFailedStatus(st) && st != "completed" &&
			!cursorToolFailedStatus(adSt) && adSt != "submitted" && adSt != "answered" &&
			adSt != "completed" && adSt != "done" && adSt != "success" &&
			cursorResultIsWaiting(b.Tool.Result) {
			pending = true
		} else if reviewPending && !cursorToolFailedStatus(adSt) {
			pending = true
		}
	case "switch_mode", "switchmode", "mcp_auth", "mcpauth", "connect_scm", "connectscm":
		if (st == "loading" || st == "pending" || st == "waiting") &&
			!cursorToolFailedStatus(adSt) && adSt != "success" && adSt != "done" && adSt != "completed" {
			if reviewPending || adSt == "pending" || ((rdSt == "" || rdSt == "none") && cursorResultIsWaiting(b.Tool.Result)) {
				pending = true
			}
		}
	default:
		if (st == "loading" || st == "pending" || st == "waiting") && b.Tool.AdditionalData != nil && startedAtMs == 0 {
			switch adSt {
			case "running", "cancelled", "canceled", "rejected", "aborted", "success", "error", "failed", "done", "completed":
			default:
				if reviewPending {
					pending = true
				} else if !cursorReviewDone(rdSt) && !cursorToolNoNativeApproval(b.Tool.Name) {
					if adSt == "pending" {
						pending = true
					} else if adSt == "" && (blockReason != "" || smartReason != "" || hasReason) && !cursorReviewSelectedDone(rdSel) {
						pending = true
					}
				}
			}
		}
	}
	if !pending {
		return cursorPendingInfo{}, false
	}
	createdMs := firstOfInt64(cursorBubbleTimeMillis(b.CreatedAt), cursorBubbleTimeMillis(headCreatedAt))
	sum := sha256.Sum256([]byte(firstOf(b.Tool.ToolCallID, bid)))
	bkey := hex.EncodeToString(sum[:6])

	var args map[string]any
	if merged := cursorMergeToolArgs(b.Tool.RawArgs, b.Tool.Params); len(merged) > 0 {
		_ = json.Unmarshal(merged, &args)
	}
	if planURI == "" && len(args) > 0 {
		planURI = strings.TrimSpace(firstOf(str(args["planUri"]), str(args["plan_uri"]), str(args["uri"])))
	}
	if smartReason == "" && len(args) > 0 {
		smartReason = strings.TrimSpace(firstOf(str(args["smartModeApprovalReason"]), str(args["smart_mode_approval_reason"])))
	}
	msg := cursorPendingSummaryWithMeta(b.Tool.Name, args, planURI, computerApp)
	fallbackDesc := strings.TrimSpace(firstOf(b.Tool.Title, b.Tool.Description, str(args["description"]), str(args["title"])))
	if strings.TrimSpace(b.Tool.RawArgs) == "" && fallbackDesc != "" && !strings.Contains(msg, fallbackDesc) {
		msg += "\n" + clipString(fallbackDesc, 180)
	}
	if smartReason != "" {
		msg += "\nAuto-review: " + clipString(smartReason, 180)
	}
	if why := formatCursorBlockReason(blockReason); why != "" {
		msg += "\n" + why
	}
	hint := cursorPendingToolHintWithMeta(b.Tool.Name, args, planURI, computerApp)
	if hint == "" && strings.TrimSpace(b.Tool.RawArgs) == "" {
		hint = cursorFirstLineHint(fallbackDesc)
	}
	var hints []string
	addHint := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		for _, ex := range hints {
			if strings.EqualFold(ex, h) {
				return
			}
		}
		hints = append(hints, h)
	}
	isShell := cursorToolFamily(b.Tool.Name) == "shell"
	if isShell {
		for _, h := range cursorCommandHints(str(args["command"])) {
			addHint(h)
		}
	}
	if hint != "" && (!isShell || len(hints) == 0) {
		addHint(hint)
	} else if hint == "" && (strings.HasPrefix(low, "mcp-") || strings.HasPrefix(low, "mcp__")) {
		addHint(formatCursorMCPName(b.Tool.Name))
	}
	if strings.TrimSpace(b.Tool.RawArgs) == "" {
		addHint(b.Tool.Title)
		addHint(b.Tool.Description)
		if len(hints) == 0 {
			addHint(b.Tool.Name)
		}
	}
	if computerApp != "" {
		addHint(computerApp)
	}
	return cursorPendingInfo{
		bubbleID: bid, headCreatedAt: headCreatedAt,
		bkey: bkey, toolCallID: b.Tool.ToolCallID, promptKind: cursorPromptKindForTool(b.Tool.Name),
		msg: msg, toolName: b.Tool.Name, toolHint: hint, planURI: planURI,
		allowlistCandidates: candidates, hints: hints,
		createdAt: createdMs, seq: seq,
	}, true
}

func evictOldestCursorPendingLocked(trim int) {
	if len(cursorPendingCache.m) <= 512 {
		return
	}
	type kv struct {
		k string
		t int64
	}
	items := make([]kv, 0, len(cursorPendingCache.m))
	for k, e := range cursorPendingCache.m {
		items = append(items, kv{k: k, t: e.lastUsed})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].t < items[j].t })
	n := min(trim, len(items))
	for i := 0; i < n; i++ {
		delete(cursorPendingCache.m, items[i].k)
	}
}

func cursorFilterPendingInfosByLogs(composerID string, raw []cursorPendingInfo) []cursorPendingInfo {
	if len(raw) == 0 {
		return nil
	}
	_, resumedAt, releasedAt := scanCursorWakelocks()
	ah := cursorAgentHostSnapshot()
	out := make([]cursorPendingInfo, 0, len(raw))
	for _, info := range raw {
		if info.createdAt > 0 {
			if res := resumedAt[composerID]; res > info.createdAt && releasedAt[composerID] < res {
				continue
			}
		}
		tcID := cursorExtractToolCallID(info.toolCallID, info.bubbleID)
		if ah.isToolCallResolved(tcID, info.createdAt) {
			continue
		}
		out = append(out, info)
	}
	return out
}

// cursorPendingBubble inspects the newest bubbles of a Cursor chat for a live native approval.
func cursorPendingBubble(db *sql.DB, composerID string) (string, string, bool) {
	infos := cursorPendingBubbleInfo(db, composerID)
	if len(infos) == 0 {
		return "", "", false
	}
	return infos[0].bkey, infos[0].msg, true
}

// cursorPendingBubbleInfo returns all pending native prompt bubbles in the current turn in oldest-first order.
func cursorPendingBubbleInfo(db *sql.DB, composerID string) []cursorPendingInfo {
	raw := cursorPendingBubbleInfoRaw(db, composerID, cursorPendingMeta{}, "", false)
	return cursorFilterPendingInfosByLogs(composerID, raw)
}

const cursorPendingActiveWindow = 30 * time.Minute

func cursorEvalTailHeads(db *sql.DB, composerID string, heads []cursorBubbleHead, baseSeq int) ([]cursorPendingInfo, error) {
	if len(heads) == 0 {
		return nil, nil
	}
	candBids := make([]string, 0, min(64, len(heads)))
	seenBid := make(map[string]bool, min(64, len(heads)))
	for i := len(heads) - 1; i >= 0; i-- {
		if heads[i].Type == 1 {
			break
		}
		if heads[i].groupingTerminal() {
			continue
		}
		bid := heads[i].BubbleID
		if bid == "" || seenBid[bid] {
			continue
		}
		seenBid[bid] = true
		candBids = append(candBids, bid)
	}
	rawByID, err := cursorFetchBubblesBatched(db, composerID, candBids)
	if err != nil {
		return nil, err
	}

	var out []cursorPendingInfo
	seenKey := map[string]bool{}
	seenToolAfter := false
	for i := len(heads) - 1; i >= 0; i-- {
		if heads[i].Type == 1 {
			break
		}
		if heads[i].groupingTerminal() {
			seenToolAfter = true
			continue
		}
		bid := heads[i].BubbleID
		if bid == "" {
			continue
		}
		braw := rawByID[bid]
		if len(braw) == 0 {
			continue
		}
		var b cursorPendingBubbleRawDoc
		if json.Unmarshal(braw, &b) != nil {
			continue
		}
		if b.Type == 1 {
			break
		}
		// Stop on a final assistant reply, but keep scanning past mid-turn commentary before later tools.
		if b.Type == 2 && b.Tool == nil && strings.TrimSpace(b.Text) != "" {
			if !seenToolAfter {
				break
			}
			continue
		}
		if b.Tool == nil || b.Tool.Name == "" {
			continue
		}
		seenToolAfter = true
		info, ok := cursorEvalPendingBubble(bid, heads[i].CreatedAt, baseSeq+i, &b)
		if !ok || seenKey[info.bkey] {
			continue
		}
		seenKey[info.bkey] = true
		out = append(out, info)
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out, nil
}

func cursorPendingBubbleInfoRaw(db *sql.DB, composerID string, meta cursorPendingMeta, dbStamp string, useCache bool) []cursorPendingInfo {
	cacheKey := cursorDesktopDir() + "\x00" + composerID
	isLayoutB := meta.header.pageCount > 0 && meta.header.lastPageKey != ""
	var prevInfos []cursorPendingInfo
	if useCache && meta.updatedAt > 0 {
		nowMs := time.Now().UnixMilli()
		nowNano := time.Now().UnixNano()
		cursorPendingCache.Lock()
		e, ok := cursorPendingCache.m[cacheKey]
		if ok {
			prevInfos = append([]cursorPendingInfo(nil), e.infos...)
		}
		if ok && e.meta == meta {
			if dbStamp != "" && e.dbStamp == dbStamp {
				e.lastUsed = nowNano
				cursorPendingCache.m[cacheKey] = e
				cursorPendingCache.Unlock()
				return prevInfos
			}
			isRecent := meta.blocking || nowMs-meta.updatedAt <= int64(cursorPendingActiveWindow/time.Millisecond)
			if isLayoutB && len(e.infos) == 0 && !isRecent {
				e.dbStamp = dbStamp
				e.lastUsed = nowNano
				cursorPendingCache.m[cacheKey] = e
				cursorPendingCache.Unlock()
				return nil
			}
			if isLayoutB && (len(e.tailHeads) > 0 || len(e.infos) == 0) {
				// Re-check cached Layout B tail bubbles without re-reading header pages.
				tailHeads := append([]cursorBubbleHead(nil), e.tailHeads...)
				tailBaseSeq := e.tailBaseSeq
				e.lastUsed = nowNano
				cursorPendingCache.m[cacheKey] = e
				cursorPendingCache.Unlock()

				still, err := cursorEvalTailHeads(db, composerID, tailHeads, tailBaseSeq)
				if err != nil {
					return prevInfos
				}
				cursorPendingCache.Lock()
				if cur, exists := cursorPendingCache.m[cacheKey]; exists && cur.meta == meta {
					cur.infos = still
					cur.dbStamp = dbStamp
					cur.lastUsed = time.Now().UnixNano()
					cursorPendingCache.m[cacheKey] = cur
				}
				cursorPendingCache.Unlock()
				return still
			}
		}
		cursorPendingCache.Unlock()
	}

	var heads []cursorBubbleHead
	pages := cursorGetConvHeaderPagesFn()(db, composerID)
	if len(pages) > 0 {
		from := max(0, len(pages)-3)
		for _, pg := range pages[from:] {
			heads = append(heads, parseCursorHeaderPage(pg.val)...)
		}
	} else if isLayoutB {
		// Header metadata observed pages, so empty pages means a transient query error.
		return prevInfos
	}
	if len(heads) == 0 && !isLayoutB {
		var raw []byte
		err := db.QueryRow(`SELECT json_extract(value,'$.fullConversationHeadersOnly') FROM cursorDiskKV WHERE key=?`, "composerData:"+composerID).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return prevInfos
		}
		if err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &heads)
		}
	}
	if len(heads) == 0 {
		if meta.updatedAt > 0 {
			cursorPendingCache.Lock()
			evictOldestCursorPendingLocked(128)
			cursorPendingCache.m[cacheKey] = cursorPendingCacheEntry{
				meta: meta, dbStamp: dbStamp, lastUsed: time.Now().UnixNano(),
			}
			cursorPendingCache.Unlock()
		}
		return nil
	}
	lastBid := heads[len(heads)-1].BubbleID
	start := max(0, len(heads)-256)
	tailStart := start
	for i := len(heads) - 1; i >= start; i-- {
		if heads[i].Type == 1 {
			tailStart = i + 1
			break
		}
	}
	tailHeads := append([]cursorBubbleHead(nil), heads[tailStart:]...)
	out, err := cursorEvalTailHeads(db, composerID, tailHeads, tailStart)
	if err != nil {
		return prevInfos
	}
	if meta.updatedAt > 0 {
		var cachedTail []cursorBubbleHead
		if isLayoutB {
			cachedTail = tailHeads
		}
		cursorPendingCache.Lock()
		evictOldestCursorPendingLocked(128)
		cursorPendingCache.m[cacheKey] = cursorPendingCacheEntry{
			meta: meta, dbStamp: dbStamp, headCount: len(heads), lastBid: lastBid,
			tailBaseSeq: tailStart, tailHeads: cachedTail, infos: out, lastUsed: time.Now().UnixNano(),
		}
		cursorPendingCache.Unlock()
	}
	return out
}

func splitCommandSegments(cmd string) []string {
	var segs []string
	var cur strings.Builder
	flush := func() {
		if s := trimSegmentQuotes(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == '\n' || c == ';' {
			flush()
			continue
		}
		if c == '&' && i+1 < len(cmd) && cmd[i+1] == '&' {
			flush()
			i++
			continue
		}
		if c == '|' {
			flush()
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return segs
}

func trimSegmentQuotes(s string) string {
	s = strings.TrimSpace(s)
	for len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			s = strings.TrimSpace(s[1 : len(s)-1])
			continue
		}
		break
	}
	if len(s) > 0 && (s[0] == '\'' || s[0] == '"') && strings.Count(s, string(s[0]))%2 == 1 {
		s = strings.TrimSpace(s[1:])
	}
	if len(s) > 0 && (s[len(s)-1] == '\'' || s[len(s)-1] == '"') && strings.Count(s, string(s[len(s)-1]))%2 == 1 {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	return s
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isGenericPipeFilter(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return true
	}
	switch strings.ToLower(fields[0]) {
	case "head", "tail", "cat", "wc", "sort", "uniq", "less", "more":
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "-") && !isAllDigits(f) {
				return false
			}
		}
		return true
	}
	return false
}

func isTrivialCommandSegment(seg string) bool {
	s := strings.TrimSpace(seg)
	if len(s) < 10 || strings.HasPrefix(s, "#") || isShellBoilerplateLine(s) || isGenericPipeFilter(s) {
		return true
	}
	// Skip wrapper prefixes cut mid-quote (e.g. "ssh host 'cd /dir").
	if strings.Count(s, "'")%2 == 1 || strings.Count(s, `"`)%2 == 1 {
		return true
	}
	low := strings.ToLower(s)
	return low == "true" || low == "false" || low == "pwd" || low == "exit 0" || strings.HasPrefix(low, "cd ")
}

func cursorCommandHints(cmd string) []string {
	const maxHints = 6
	const maxHintLen = 512
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if len(out) >= maxHints {
			return
		}
		s = strings.TrimSpace(s)
		if len(s) < 3 {
			return
		}
		clipped := clipString(s, maxHintLen)
		low := strings.ToLower(clipped)
		if seen[low] {
			return
		}
		seen[low] = true
		out = append(out, clipped)
	}
	full := strings.TrimSpace(cmd)
	if full == "" {
		return nil
	}
	add(full)
	// Emit only full distinctive pipeline/chain segments (len >= 10), never bare hosts or loose tokens.
	segs := splitCommandSegments(full)
	addedSegs := 0
	for i := len(segs) - 1; i >= 0 && addedSegs < 2; i-- {
		if isTrivialCommandSegment(segs[i]) {
			continue
		}
		add(segs[i])
		addedSegs++
	}
	if len(full) > maxHintLen && len(out) < maxHints {
		off := len(full) - 240
		for off < len(full) && (full[off]&0xc0) == 0x80 {
			off++
		}
		rest := strings.TrimSpace(full[off:])
		if sp := strings.IndexAny(rest, " \t"); sp >= 0 && sp < 24 && sp+1 < len(rest) {
			rest = strings.TrimSpace(rest[sp+1:])
		}
		if len(rest) >= 10 {
			add(rest)
		}
	}
	return out
}

func isShellBoilerplateLine(ln string) bool {
	low := strings.ToLower(strings.TrimSpace(ln))
	if low == "" || low == "{" || low == "}" || low == "fi" || low == "done" || low == "then" || low == "do" || low == "else" || low == ";;" {
		return true
	}
	return strings.HasPrefix(low, "set -") || strings.HasPrefix(low, "export path=") || strings.HasPrefix(low, "path=")
}

func cursorFirstLineHint(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			return clipString(ln, 120)
		}
	}
	return ""
}

func cursorPendingToolHint(toolName, rawArgs string, params json.RawMessage) string {
	var args map[string]any
	if merged := cursorMergeToolArgs(rawArgs, params); len(merged) > 0 {
		_ = json.Unmarshal(merged, &args)
	}
	return cursorPendingToolHintWithMeta(toolName, args, "", "")
}

func cursorPendingToolHintWithMeta(toolName string, args map[string]any, planURI, computerApp string) string {
	low := strings.ToLower(strings.TrimSpace(toolName))
	switch low {
	case "ask_question", "askquestion":
		_, hint := cursorFormatAskQuestion(args)
		return hint
	case "create_plan", "createplan":
		_, hint := cursorFormatCreatePlan(args, planURI)
		return hint
	case "switch_mode", "switchmode":
		_, hint := cursorFormatSwitchMode(args)
		return hint
	case "mcp_auth", "mcpauth":
		return cursorFirstLineHint(firstOf(str(args["server"]), str(args["serverName"]), str(args["mcpServerName"]), str(args["url"])))
	case "connect_scm", "connectscm":
		return cursorFirstLineHint(firstOf(str(args["provider"]), str(args["repo"]), str(args["url"])))
	case "computer_use", "computeruse":
		return cursorFirstLineHint(firstOf(computerApp, str(args["app"]), str(args["action"])))
	}
	return cursorExtractToolDetail(toolName, args)
}

func cursorExtractToolDetail(toolName string, args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	filePath := firstOf(str(args["relativeWorkspacePath"]), str(args["file_path"]), str(args["path"]), str(args["target_file"]), str(args["targetFile"]))
	low := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case low == "run_terminal_command_v2" || low == "run_terminal_command" || low == "run_terminal_cmd" || low == "shell" || low == "bash" || low == "terminal" || low == "exec_command":
		return cursorFirstLineHint(str(args["command"]))
	case low == "web_fetch" || low == "webfetch" || low == "fetch_url":
		return cursorFirstLineHint(firstOf(str(args["url"]), str(args["uri"])))
	case low == "web_search" || low == "websearch":
		return cursorFirstLineHint(firstOf(str(args["search_term"]), str(args["searchTerm"]), str(args["query"])))
	case strings.HasPrefix(low, "mcp-") || strings.HasPrefix(low, "mcp__") || low == "call_mcp_tool" || low == "callmcptool":
		return cursorFirstLineHint(firstOf(str(args["toolName"]), str(args["tool_name"]), str(args["query"]), str(args["url"]), filePath, str(args["command"])))
	default:
		return cursorFirstLineHint(firstOf(str(args["command"]), filePath, str(args["url"]), str(args["uri"]), str(args["query"])))
	}
}

func cursorToolFamily(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case low == "":
		return ""
	case low == "run_terminal_command_v2" || low == "run_terminal_command" || low == "run_terminal_cmd" || low == "shell" || low == "bash" || low == "terminal" || low == "exec_command":
		return "shell"
	case low == "read_file" || low == "read_file_v2" || low == "read":
		return "read"
	case cursorIsDelete(name):
		return "delete"
	case low == "web_fetch" || low == "webfetch" || low == "fetch_url":
		return "fetch"
	case low == "web_search" || low == "websearch":
		return "search"
	case low == "ask_question" || low == "askquestion":
		return "question"
	case low == "create_plan" || low == "createplan":
		return "plan"
	case low == "switch_mode" || low == "switchmode":
		return "switch_mode"
	case low == "mcp_auth" || low == "mcpauth":
		return "mcp_auth"
	case low == "connect_scm" || low == "connectscm":
		return "connect_scm"
	case low == "computer_use" || low == "computeruse":
		return "computer_use"
	case low == "edit_file_v2" || low == "edit_file" || low == "search_replace" || low == "write_to_file" || low == "create_file" || low == "write" || low == "edit" || low == "strreplace" || low == "str_replace" || low == "apply_patch" || low == "applypatch" || low == "edit_notebook" || low == "editnotebook":
		return "edit"
	case strings.HasPrefix(low, "mcp-") || strings.HasPrefix(low, "mcp__") || low == "mcp" || low == "call_mcp_tool" || low == "callmcptool":
		return "mcp"
	default:
		return low
	}
}

func cursorWaitMatchesApproval(c cursorWait, hookRaw string, a *Approval) bool {
	if cursorWaitOrigin(c) != hookRaw {
		return false
	}
	if a == nil {
		return true
	}
	if a.ToolUseID != "" && c.ToolCallID != "" {
		return a.ToolUseID == c.ToolCallID
	}
	if af, cf := cursorToolFamily(a.ToolName), cursorToolFamily(c.ToolName); af != "" && cf != "" && af != cf {
		return false
	}
	if ad, cd := strings.ToLower(cursorExtractToolDetail(a.ToolName, a.Input)), strings.ToLower(strings.TrimSpace(c.ToolHint)); ad != "" && cd != "" {
		if !strings.Contains(cd, ad) && !strings.Contains(ad, cd) {
			return false
		}
	}
	return true
}

// cursorCountNativeForParent counts all open native waits in parentID, including locally dismissed cards.
func cursorCountNativeForParent(waits []cursorWait, parentID string) int {
	n := 0
	for _, w := range waits {
		if w.ID == parentID {
			n++
		}
	}
	return n
}

// cursorToolNoNativeApproval lists tools that stay loading/pending while running without a native approval card.
func cursorToolNoNativeApproval(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "task", "task_v2", "subagent",
		"todo_write", "todowrite", "update_todos",
		"read_lints", "readlints", "update_current_step",
		"await_shell", "awaitshell",
		"codebase_search", "semantic_search",
		"ripgrep_raw_search", "grep_search", "grep",
		"glob_file_search", "file_search", "glob",
		"list_dir", "list_dir_v2":
		return true
	}
	return false
}

func formatCursorBlockReason(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if s == "outOfWorkspace" {
		return "Outside workspace"
	}
	s = strings.TrimPrefix(s, "Hook requested approval • ")
	s = strings.TrimSpace(strings.TrimPrefix(s, "Hook requested approval"))
	if s == "" {
		return ""
	}
	return clipString(s, 140)
}

func formatCursorMCPName(name string) string {
	low := strings.ToLower(name)
	if strings.HasPrefix(low, "mcp__") {
		rest := name[5:]
		if s, t, ok := strings.Cut(rest, "__"); ok {
			return s + "/" + t
		}
		return rest
	}
	if strings.HasPrefix(low, "mcp-") {
		rest := name[4:]
		if i := strings.LastIndex(rest, "-"); i > 0 {
			return rest[:i] + "/" + rest[i+1:]
		}
		return rest
	}
	return name
}

func cursorPendingSummary(toolName, rawArgs string, params json.RawMessage) string {
	var args map[string]any
	if merged := cursorMergeToolArgs(rawArgs, params); len(merged) > 0 {
		_ = json.Unmarshal(merged, &args)
	}
	return cursorPendingSummaryWithMeta(toolName, args, "", "")
}

func cursorPendingSummaryWithMeta(toolName string, args map[string]any, planURI, computerApp string) string {
	filePath := firstOf(str(args["relativeWorkspacePath"]), str(args["file_path"]), str(args["path"]), str(args["target_file"]), str(args["targetFile"]))
	low := strings.ToLower(strings.TrimSpace(toolName))
	switch {
	case low == "ask_question" || low == "askquestion":
		msg, _ := cursorFormatAskQuestion(args)
		return msg
	case low == "create_plan" || low == "createplan":
		msg, _ := cursorFormatCreatePlan(args, planURI)
		return msg
	case low == "switch_mode" || low == "switchmode":
		msg, _ := cursorFormatSwitchMode(args)
		return msg
	case low == "mcp_auth" || low == "mcpauth":
		srv := firstOf(str(args["server"]), str(args["serverName"]), str(args["mcpServerName"]), str(args["url"]))
		if srv != "" {
			return "Sign in to MCP " + clipString(srv, 180)
		}
		return "Cursor waits for MCP sign-in."
	case low == "connect_scm" || low == "connectscm":
		prov := firstOf(str(args["provider"]), str(args["repo"]), str(args["url"]))
		if prov != "" {
			return "Connect SCM: " + clipString(prov, 180)
		}
		return "Cursor waits to connect source control."
	case low == "computer_use" || low == "computeruse":
		app := firstOf(computerApp, str(args["app"]), str(args["application"]))
		act := firstOf(str(args["action"]), str(args["command"]))
		if app != "" && act != "" {
			return "Computer Use (" + clipString(app, 80) + "): " + clipString(act, 180)
		}
		if app != "" {
			return "Computer Use: " + clipString(app, 180)
		}
		if act != "" {
			return "Computer Use: " + clipString(act, 180)
		}
		return "Cursor waits for Computer Use approval."
	case low == "run_terminal_command_v2" || low == "run_terminal_command" || low == "run_terminal_cmd" || low == "shell" || low == "bash" || low == "terminal" || low == "exec_command":
		if cmd := strings.TrimSpace(str(args["command"])); cmd != "" {
			return "Run command:\n" + clipString(cmd, 300)
		}
		return "Cursor waits for approval to run a shell command."
	case low == "read_file" || low == "read_file_v2" || low == "read":
		if filePath != "" {
			return "Read " + clipString(filePath, 240)
		}
		return "Cursor waits for approval to read a file."
	case cursorIsDelete(toolName):
		if filePath != "" {
			return "Delete " + clipString(filePath, 240)
		}
		return "Cursor waits for approval to delete a file."
	case low == "web_fetch" || low == "webfetch" || low == "fetch_url":
		if u := firstOf(str(args["url"]), str(args["uri"])); u != "" {
			return "Fetch " + clipString(u, 240)
		}
		return "Cursor waits for approval to fetch a URL."
	case low == "web_search" || low == "websearch":
		if q := firstOf(str(args["search_term"]), str(args["searchTerm"]), str(args["query"])); q != "" {
			return "Search web: " + clipString(q, 240)
		}
		return "Cursor waits for approval to search the web."
	case low == "edit_file_v2" || low == "edit_file" || low == "search_replace" || low == "write_to_file" || low == "create_file" || low == "write" || low == "edit" || low == "strreplace" || low == "str_replace" || low == "apply_patch" || low == "applypatch" || low == "edit_notebook" || low == "editnotebook":
		if filePath != "" {
			return "Edit " + clipString(filePath, 240)
		}
		return "Cursor waits for approval to edit a file."
	case low == "call_mcp_tool" || low == "callmcptool":
		srv := firstOf(str(args["server"]), str(args["serverName"]), str(args["mcp_server_name"]))
		tn := firstOf(str(args["toolName"]), str(args["tool_name"]), str(args["name"]))
		label := strings.Trim(srv+"/"+tn, "/")
		if label != "" {
			return "MCP " + clipString(label, 240)
		}
		return "Cursor waits for MCP tool approval."
	case strings.HasPrefix(low, "mcp-") || strings.HasPrefix(low, "mcp__"):
		label := formatCursorMCPName(toolName)
		if detail := firstOf(str(args["query"]), str(args["url"]), filePath, str(args["command"])); detail != "" {
			return "MCP " + label + ": " + clipString(detail, 240)
		}
		return "MCP " + label
	}
	if toolName != "" {
		return "Cursor waits for approval: " + toolName
	}
	return "Cursor waits for your approval in this chat."
}

const cursorDismissTTL = 7 * 24 * time.Hour

var cursorDismissed = struct {
	sync.Mutex
	m         map[string]string
	at        map[string]time.Time
	fps       map[string]map[string]time.Time
	loadedDir string
}{m: map[string]string{}, at: map[string]time.Time{}, fps: map[string]map[string]time.Time{}}

func cursorDismissedPath() string { return filepath.Join(stateDir(), "cursor-dismissed.json") }

func parseCursorWaitPromptKey(key string) (raw, fp string, ok bool) {
	if !strings.HasPrefix(key, "cursor-wait:") {
		return "", "", false
	}
	raw, fp, ok = strings.Cut(strings.TrimPrefix(key, "cursor-wait:"), ":")
	if !ok || raw == "" || fp == "" {
		return "", "", false
	}
	return raw, fp, true
}

func loadCursorDismissedLocked() {
	dir := stateDir()
	if cursorDismissed.loadedDir == dir {
		return
	}
	cursorDismissed.loadedDir = dir
	cursorDismissed.m = map[string]string{}
	cursorDismissed.at = map[string]time.Time{}
	cursorDismissed.fps = map[string]map[string]time.Time{}
	b, err := os.ReadFile(filepath.Join(dir, "cursor-dismissed.json"))
	if err != nil {
		return
	}
	var saved map[string]int64
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	now := time.Now()
	pruned := false
	for promptKey, ms := range saved {
		t := time.UnixMilli(ms)
		if ms <= 0 || now.Sub(t) > cursorDismissTTL {
			pruned = true
			continue
		}
		raw, fp, ok := parseCursorWaitPromptKey(promptKey)
		if !ok {
			pruned = true
			continue
		}
		if cursorDismissed.fps[raw] == nil {
			cursorDismissed.fps[raw] = map[string]time.Time{}
		}
		if prev, exists := cursorDismissed.fps[raw][fp]; !exists || t.After(prev) {
			cursorDismissed.fps[raw][fp] = t
		}
		if curAt, exists := cursorDismissed.at[raw]; !exists || t.After(curAt) {
			cursorDismissed.at[raw] = t
			cursorDismissed.m[raw] = fp
		}
	}
	if pruned {
		saveCursorDismissedLocked()
	}
}

func saveCursorDismissedLocked() {
	now := time.Now()
	out := make(map[string]int64)
	for raw, byFP := range cursorDismissed.fps {
		for fp, t := range byFP {
			if now.Sub(t) > cursorDismissTTL {
				delete(byFP, fp)
				continue
			}
			k := "cursor-wait:" + raw + ":" + fp
			if ms := t.UnixMilli(); ms > out[k] {
				out[k] = ms
			}
		}
		if len(byFP) == 0 {
			delete(cursorDismissed.fps, raw)
		}
	}
	for raw, fp := range cursorDismissed.m {
		at, ok := cursorDismissed.at[raw]
		if !ok || now.Sub(at) > cursorDismissTTL {
			delete(cursorDismissed.m, raw)
			delete(cursorDismissed.at, raw)
			continue
		}
		k := "cursor-wait:" + raw + ":" + fp
		if ms := at.UnixMilli(); ms > out[k] {
			out[k] = ms
		}
	}
	dir := stateDir()
	_ = os.MkdirAll(dir, 0o700)
	_ = writeFileAtomic(filepath.Join(dir, "cursor-dismissed.json"), out)
}

// cursorDismissWait hides one Cursor native prompt bubble and persists it across restarts.
func cursorDismissWait(raw, key string) {
	raw = strings.TrimPrefix(raw, "cursor:")
	fp := strings.TrimPrefix(key, "cursor-wait:"+raw+":")
	if raw == "" || fp == "" {
		return
	}
	now := time.Now()
	cursorDismissed.Lock()
	loadCursorDismissedLocked()
	if len(cursorDismissed.m) > 256 {
		for k, t := range cursorDismissed.at {
			if now.Sub(t) > cursorDismissTTL || len(cursorDismissed.m) > 128 {
				delete(cursorDismissed.m, k)
				delete(cursorDismissed.at, k)
				delete(cursorDismissed.fps, k)
			}
		}
	}
	cursorDismissed.m[raw] = fp
	cursorDismissed.at[raw] = now
	if cursorDismissed.fps[raw] == nil {
		cursorDismissed.fps[raw] = map[string]time.Time{}
	}
	byFP := cursorDismissed.fps[raw]
	for k, t := range byFP {
		if now.Sub(t) > cursorDismissTTL {
			delete(byFP, k)
		}
	}
	for len(byFP) >= 64 {
		oldestKey := ""
		var oldestAt time.Time
		for k, t := range byFP {
			if oldestKey == "" || t.Before(oldestAt) {
				oldestKey, oldestAt = k, t
			}
		}
		if oldestKey == "" {
			break
		}
		delete(byFP, oldestKey)
	}
	byFP[fp] = now
	saveCursorDismissedLocked()
	cursorDismissed.Unlock()
}

func clearCursorWaitCache() {
	cursorWaitCache.Lock()
	cursorWaitCache.gen++
	cursorWaitCache.stamp = ""
	cursorWaitCache.dbStamp = ""
	cursorWaitCache.expiresAt = 0
	cursorWaitCache.at = time.Time{}
	cursorWaitCache.rawDBList = nil
	cursorWaitCache.list = nil
	cursorWaitSnap.Store(nil)
	cursorWaitCache.Unlock()
	cursorPendingCache.Lock()
	clear(cursorPendingCache.m)
	cursorPendingCache.Unlock()
	clearCursorParentTaskCache()
	clearCursorRendererGlobCache()
	clearCursorAgentHostLogCache()
	if cursorWaitRefresherRunning.Load() && !cursorWaitRefresherPaused.Load() {
		nudgeCursorWaitRefresher()
	}
}

type cursorGateEntry struct {
	mu   sync.Mutex
	refs int
}

var cursorChatGates = struct {
	sync.Mutex
	m map[string]*cursorGateEntry
}{m: map[string]*cursorGateEntry{}}

// lockCursorChat serializes native Cursor accept/reject actions per chat so cursorAnswerWait and cursorAfterDecision never race.
func lockCursorChat(raw string) func() {
	cursorChatGates.Lock()
	e := cursorChatGates.m[raw]
	if e == nil {
		e = &cursorGateEntry{}
		cursorChatGates.m[raw] = e
	}
	e.refs++
	cursorChatGates.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		cursorChatGates.Lock()
		e.refs--
		if e.refs == 0 {
			delete(cursorChatGates.m, raw)
		}
		cursorChatGates.Unlock()
	}
}

func cursorIsDismissed(raw, fp string) bool {
	if raw == "" || fp == "" {
		return false
	}
	cursorDismissed.Lock()
	defer cursorDismissed.Unlock()
	loadCursorDismissedLocked()
	at, hasAt := cursorDismissed.at[raw]
	if !hasAt {
		delete(cursorDismissed.fps, raw)
		return false
	}
	if byFP := cursorDismissed.fps[raw]; byFP != nil {
		if t, ok := byFP[fp]; ok {
			if time.Since(t) > cursorDismissTTL {
				delete(byFP, fp)
				saveCursorDismissedLocked()
				return false
			}
			return true
		}
	}
	k, ok := cursorDismissed.m[raw]
	if !ok {
		return false
	}
	if time.Since(at) > cursorDismissTTL {
		delete(cursorDismissed.m, raw)
		delete(cursorDismissed.at, raw)
		delete(cursorDismissed.fps, raw)
		saveCursorDismissedLocked()
		return false
	}
	return k == fp
}

// cursorWaitingMatch finds a pending wait by parent or subagent id; explicit fp requires an exact match.
func cursorWaitingMatch(raw, fp string) (cursorWait, bool) {
	return cursorWaitingMatchIn(cursorWaiting(true), raw, fp)
}

func cursorWaitingMatchIn(waits []cursorWait, raw, fp string) (cursorWait, bool) {
	var fallback *cursorWait
	for _, c := range waits {
		if c.ID != raw && c.SubagentID != raw {
			continue
		}
		cfp := cursorWaitFP(c)
		if fp != "" {
			if cfp == fp {
				return c, true
			}
			continue
		}
		if !cursorIsDismissed(c.ID, cfp) {
			return c, true
		}
		if fallback == nil {
			cp := c
			fallback = &cp
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return cursorWait{}, false
}

func cursorWaitingChat(raw string) (cursorWait, bool) {
	return cursorWaitingMatch(raw, "")
}

func cursorIsWaiting(raw string) bool {
	_, ok := cursorWaitingChat(raw)
	return ok
}

func cursorHeldMatch(c cursorWait, held map[string]bool, pendingBySession map[string][]*Approval) bool {
	origin := cursorWaitOrigin(c)
	originSid := sid(ToolCursor, origin)
	if c.ToolCallID != "" {
		if held[originSid+":"+c.ToolCallID] || held[origin+":"+c.ToolCallID] ||
			held[originSid+"\x00"+c.ToolCallID] || held[origin+"\x00"+c.ToolCallID] {
			return true
		}
	}
	if list := pendingBySession[originSid]; len(list) > 0 {
		for _, a := range list {
			if cursorWaitMatchesApproval(c, origin, a) {
				return true
			}
		}
		return false
	}
	return held[originSid] || held[origin]
}

// needsYouCursor lists Cursor prompts that agent-monitor holds no matching request for; classic ext or desk AX answers them.
func needsYouCursor(held map[string]bool) []NeedsYouItem {
	return needsYouCursorWithWaits(held, cursorWaiting(false))
}

func needsYouCursorWithWaits(held map[string]bool, waits []cursorWait) []NeedsYouItem {
	var out []NeedsYouItem
	now := time.Now()
	live := cursorExtWindows(now) > 0 || deskAXReady(now)
	pendingBySession := map[string][]*Approval{}
	if approvalStore != nil {
		if list, ok := approvalStore.list()["pending"].([]*Approval); ok {
			for _, a := range list {
				if a != nil && a.SessionID != "" {
					pendingBySession[a.SessionID] = append(pendingBySession[a.SessionID], a)
				}
			}
		}
	}
	var kept []cursorWait
	baseCount := map[string]int{}
	for _, c := range waits {
		if cursorHeldMatch(c, held, pendingBySession) {
			continue
		}
		fp := cursorWaitFP(c)
		if cursorIsDismissed(c.ID, fp) {
			continue
		}
		base := "cw:" + c.ID
		if c.SubagentID != "" {
			base = "cw:" + c.ID + ":" + c.SubagentID
		}
		baseCount[base]++
		kept = append(kept, c)
	}
	for _, c := range kept {
		id := sid(ToolCursor, c.ID)
		fp := cursorWaitFP(c)
		itemKey := "cw:" + c.ID
		if c.SubagentID != "" {
			itemKey = "cw:" + c.ID + ":" + c.SubagentID
		}
		if baseCount[itemKey] > 1 {
			itemKey += ":" + fp
		}
		subSID := ""
		if c.SubagentID != "" {
			subSID = sid(ToolCursor, c.SubagentID)
		}
		it := NeedsYouItem{Kind: "prompt", Key: itemKey, SessionID: id, Agent: string(ToolCursor), Cwd: cursorWorkspaceFolder(c.Ws),
			Title: firstOf(c.Name, sessionTitle(id)), Subagent: c.SubagentName, SubagentSessionID: subSID, At: c.Updated,
			Message:   firstOf(c.Message, "Cursor waits for your approval in this chat."),
			PromptKey: "cursor-wait:" + c.ID + ":" + fp, Answerable: live}
		if !live {
			it.Why = "Enable Auto-Run (Run Everything) in Cursor for hook approvals, or open AgentMonitor.app with Accessibility enabled."
		}
		out = append(out, it)
	}
	return out
}

var errCursorBridgeOff = errors.New("no Cursor bridge is ready; open AgentMonitor.app with Accessibility enabled, or enable Auto-Run (Run Everything) in Cursor")

var cursorAnswerRetryDelay = 300 * time.Millisecond

func isTransientCursorWindowErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "multiple cursor prompts") {
		return false
	}
	for _, needle := range []string{
		"no active window",
		"could not find an open cursor",
		"no active approve/run",
		"no active reject/skip",
		"could not verify active cursor chat",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// cursorAnswerWait answers a Cursor prompt card via ext or desk AX (yes, no, dismiss, allowlist, always, accept_plan, accept_all).
func cursorAnswerWait(id, answer, key string) (int, error) {
	code, _, err := cursorAnswerWaitStatus(id, answer, key)
	return code, err
}

func cursorAnswerWaitStatus(id, answer, key string) (int, bool, error) {
	raw := strings.TrimPrefix(id, "cursor:")
	if !strings.HasPrefix(key, "cursor-wait:"+raw+":") {
		return http.StatusConflict, false, errors.New("this Cursor prompt changed; reload and look again")
	}
	fp := strings.TrimPrefix(key, "cursor-wait:"+raw+":")
	if fp == "" {
		return http.StatusConflict, false, errors.New("this Cursor prompt changed; reload and look again")
	}
	if answer == "dismiss" {
		cursorDismissWait(raw, key)
		clearCursorWaitCache()
		publishV3("needs-you", "", nil)
		return http.StatusOK, false, nil
	}
	var extOp, axOp, axMode string
	preferDesk := false
	switch answer {
	case "yes":
		extOp, axOp = "accept", "accept"
	case "no":
		extOp, axOp = "reject", "reject"
	case "allowlist":
		extOp, axOp, axMode = "allowlist", "accept", "allowlist"
	case "always":
		extOp, axOp, axMode, preferDesk = "allowlist", "accept", "always", true
	case "accept_plan":
		extOp, axOp, axMode = "acceptPlan", "accept", "accept_plan"
	case "accept_all":
		extOp, axOp, axMode = "acceptAll", "accept", "accept_all"
	default:
		return http.StatusBadRequest, false, errors.New("answer must be yes, no, dismiss, allowlist, always, accept_plan or accept_all for a Cursor prompt")
	}
	sentKey := sid(ToolCursor, raw) + "\x00" + key
	unlock := lockCursorChat(raw)
	cursorAfterMu.Lock()
	startGen := cursorAfterMu.gen[raw]
	cursorAfterMu.Unlock()
	promptAnswerMu.Lock()
	loadPromptAnswered()
	if e, ok := promptAnswered[sentKey]; ok && e.state != "failed" && time.Since(e.at) < 10*time.Second {
		promptAnswerMu.Unlock()
		unlock()
		if e.state == "sent" && e.answer != "" && e.answer == answer {
			return http.StatusOK, true, nil
		}
		return http.StatusConflict, false, errors.New("an answer to this prompt was already sent")
	}
	if cursorIsDismissed(raw, fp) {
		promptAnswerMu.Unlock()
		unlock()
		return http.StatusConflict, false, errors.New("an answer to this prompt was already sent")
	}
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sending", answer: answer}
	savePromptAnswered()
	promptAnswerMu.Unlock()
	fail := func(code int, err error) (int, bool, error) {
		promptAnswerMu.Lock()
		promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "failed"}
		savePromptAnswered()
		promptAnswerMu.Unlock()
		unlock()
		return code, false, err
	}
	waits := cursorWaiting(true)
	c, ok := cursorWaitingMatchIn(waits, raw, fp)
	if !ok {
		if _, any := cursorWaitingMatchIn(waits, raw, ""); any {
			return fail(http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again"))
		}
		return fail(http.StatusConflict, errors.New("Cursor has no open prompt in this chat now"))
	}
	if key != "cursor-wait:"+c.ID+":"+cursorWaitFP(c) {
		return fail(http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again"))
	}
	multi := cursorCountNativeForParent(waits, c.ID) > 1
	var subStartGen uint64
	if c.SubagentID != "" {
		cursorAfterMu.Lock()
		subStartGen = cursorAfterMu.gen[c.SubagentID]
		cursorAfterMu.Unlock()
	}
	now := time.Now()
	runDesk := func(cur cursorWait, curMulti bool) error {
		title := firstOf(cur.Name, sessionTitle(sid(ToolCursor, cur.ID)))
		targetTab := firstOf(cur.SubagentID, cur.ID)
		return deskAXRunOp(deskAXOp{
			Op: axOp, ComposerID: cur.ID, TargetTabID: targetTab, Title: title,
			Match: cur.Hints, RequireMatch: curMulti, Mode: axMode,
			SubagentID: cur.SubagentID, SubagentName: cur.SubagentName,
		}, 20*time.Second)
	}
	runDeskWithRetry := func(cur cursorWait, curMulti bool) (int, error) {
		err := runDesk(cur, curMulti)
		if err == nil {
			return 0, nil
		}
		if !isTransientCursorWindowErr(err) {
			return http.StatusBadGateway, err
		}
		if cursorAnswerRetryDelay > 0 {
			time.Sleep(cursorAnswerRetryDelay)
		}
		// Re-verify the exact prompt fingerprint and recompute multi before retrying AX.
		fresh := cursorWaiting(true)
		cur2, still := cursorWaitingMatchIn(fresh, raw, fp)
		if !still {
			return http.StatusConflict, errors.New("this Cursor prompt was already answered")
		}
		multi2 := cursorCountNativeForParent(fresh, cur2.ID) > 1
		if err2 := runDesk(cur2, multi2); err2 != nil {
			return http.StatusBadGateway, err2
		}
		return 0, nil
	}
	if preferDesk && deskAXReady(now) {
		if code, err := runDeskWithRetry(c, multi); err != nil {
			return fail(code, err)
		}
	} else if cursorExtWindows(now) > 0 && !multi {
		if err := cursorExtRun(extOp, c.ID, "", "", true, 8*time.Second); err != nil {
			if deskAXReady(now) {
				fresh := cursorWaiting(true)
				cur2, still := cursorWaitingMatchIn(fresh, raw, fp)
				if !still {
					return fail(http.StatusConflict, errors.New("this Cursor prompt was already answered"))
				}
				multi2 := cursorCountNativeForParent(fresh, cur2.ID) > 1
				if code, derr := runDeskWithRetry(cur2, multi2); derr != nil {
					return fail(code, derr)
				}
			} else {
				return fail(http.StatusBadGateway, err)
			}
		}
	} else if deskAXReady(now) {
		if code, err := runDeskWithRetry(c, multi); err != nil {
			return fail(code, err)
		}
	} else if multi && cursorExtWindows(now) > 0 {
		return fail(http.StatusBadGateway, errors.New("multiple Cursor prompts are open in this chat; answer in Cursor or open AgentMonitor.app with Accessibility enabled"))
	} else {
		return fail(http.StatusBadGateway, errCursorBridgeOff)
	}
	promptAnswerMu.Lock()
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sent", answer: answer}
	savePromptAnswered()
	promptAnswerMu.Unlock()
	cursorDismissWait(raw, key)
	cancelCursorAfterIf(raw, startGen)
	if c.SubagentID != "" {
		cancelCursorAfterIf(c.SubagentID, subStartGen)
	}
	clearCursorWaitCache()
	unlock()
	publishV3("needs-you", "", nil)
	return http.StatusOK, false, nil
}

var cursorAfterMu = struct {
	sync.Mutex
	seq    uint64
	gen    map[string]uint64
	cancel map[string]context.CancelFunc
}{gen: map[string]uint64{}, cancel: map[string]context.CancelFunc{}}
var cursorAfterWG sync.WaitGroup

var (
	cursorAfterPollInterval = 800 * time.Millisecond
	cursorAfterPollMax      = 25
)

func cancelCursorAfter(raw string) {
	cursorAfterMu.Lock()
	if fn := cursorAfterMu.cancel[raw]; fn != nil {
		fn()
		delete(cursorAfterMu.cancel, raw)
	}
	delete(cursorAfterMu.gen, raw)
	cursorAfterMu.Unlock()
}

func cancelCursorAfterIf(raw string, expectedGen uint64) {
	if expectedGen == 0 {
		return
	}
	cursorAfterMu.Lock()
	if cursorAfterMu.gen[raw] == expectedGen {
		if fn := cursorAfterMu.cancel[raw]; fn != nil {
			fn()
			delete(cursorAfterMu.cancel, raw)
		}
		delete(cursorAfterMu.gen, raw)
	}
	cursorAfterMu.Unlock()
}

func cursorStoppedSince(s *Session, afterMs int64) bool {
	for i := len(s.RecentEvents) - 1; i >= 0; i-- {
		ev := s.RecentEvents[i]
		if ev.Ts <= afterMs {
			break
		}
		switch ev.Kind {
		case "Stop", "SessionEnd", "state:idle", "state:completed":
			return true
		}
	}
	return false
}

// cursorAfterDecision: when Cursor still opens a native prompt after hook "allow", ext or desk AX accepts it.
func cursorAfterDecision(hook string, a *Approval, d approvalDecision) {
	if hook != hookCursor || d.Behavior != "allow" || a == nil || cursorDesktopFullAuto() {
		return
	}
	now := time.Now()
	if cursorExtWindows(now) == 0 && !deskAXReady(now) {
		return
	}
	hookRaw := strings.TrimPrefix(a.SessionID, "cursor:")
	startedAt := now.UnixMilli()
	wasActive := false
	if store != nil {
		if s := store.Get(a.SessionID); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) {
			wasActive = true
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cursorAfterMu.Lock()
	if prevCancel := cursorAfterMu.cancel[hookRaw]; prevCancel != nil {
		prevCancel()
	}
	cursorAfterMu.seq++
	myGen := cursorAfterMu.seq
	cursorAfterMu.gen[hookRaw] = myGen
	cursorAfterMu.cancel[hookRaw] = cancel
	cursorAfterMu.Unlock()
	pollInterval := cursorAfterPollInterval
	pollMax := cursorAfterPollMax
	cursorAfterWG.Add(1)
	go func() {
		defer cursorAfterWG.Done()
		defer cancel()
		defer func() {
			cursorAfterMu.Lock()
			if cursorAfterMu.gen[hookRaw] == myGen {
				delete(cursorAfterMu.gen, hookRaw)
				delete(cursorAfterMu.cancel, hookRaw)
			}
			cursorAfterMu.Unlock()
		}()
		attempts := 0
		for range pollMax {
			select {
			case <-ctx.Done():
				return
			case <-time.After(pollInterval):
			}
			cursorAfterMu.Lock()
			stale := cursorAfterMu.gen[hookRaw] != myGen
			cursorAfterMu.Unlock()
			if stale {
				return
			}
			if store != nil {
				if s := store.Get(a.SessionID); s != nil {
					if s.State == StateRunning || s.State == StateAwaitingPermission {
						wasActive = true
					} else if s.State == StateIdle || s.State == StateCompleted {
						if wasActive || cursorStoppedSince(s, startedAt) {
							return
						}
					}
				}
			}
			findMatch := func(waits []cursorWait) (cursorWait, bool) {
				for _, w := range waits {
					if !cursorWaitMatchesApproval(w, hookRaw, a) {
						continue
					}
					if !cursorIsDismissed(w.ID, cursorWaitFP(w)) {
						return w, true
					}
				}
				return cursorWait{}, false
			}
			c, ok := findMatch(cursorWaiting(false))
			if !ok {
				continue
			}
			unlock := lockCursorChat(c.ID)
			cursorAfterMu.Lock()
			stale = cursorAfterMu.gen[hookRaw] != myGen
			cursorAfterMu.Unlock()
			if stale {
				unlock()
				return
			}
			waits := cursorWaiting(false)
			c, ok = findMatch(waits)
			if !ok {
				unlock()
				continue
			}
			multi := cursorCountNativeForParent(waits, c.ID) > 1
			attempts++
			var err error
			now := time.Now()
			title := firstOf(c.Name, sessionTitle(sid(ToolCursor, c.ID)))
			if cursorExtWindows(now) > 0 && !multi {
				err = cursorExtRun("accept", c.ID, "", a.Cwd, true, 8*time.Second)
			} else if deskAXReady(now) {
				err = deskAXRunOp(deskAXOp{
					Op: "accept", ComposerID: c.ID, TargetTabID: firstOf(c.SubagentID, c.ID), Title: title,
					Match: c.Hints, RequireMatch: multi, SubagentID: c.SubagentID, SubagentName: c.SubagentName,
				}, 15*time.Second)
			} else {
				unlock()
				return
			}
			if err == nil {
				if fp := cursorWaitFP(c); fp != "" && c.BubbleKey != "" {
					key := "cursor-wait:" + c.ID + ":" + fp
					promptAnswerMu.Lock()
					loadPromptAnswered()
					promptAnswered[sid(ToolCursor, c.ID)+"\x00"+key] = promptAnswerEntry{at: time.Now(), state: "sent"}
					savePromptAnswered()
					promptAnswerMu.Unlock()
					cursorDismissWait(c.ID, key)
				}
				clearCursorWaitCache()
				unlock()
				publishV3("needs-you", "", nil)
				return
			}
			unlock()
			if attempts >= 3 {
				return
			}
		}
	}()
}

// cursorOfficialBridge is true when a desktop-bridge discovery file points to a live PID or port.
func cursorOfficialBridge() bool {
	matches, _ := filepath.Glob(filepath.Join(homeDir(), ".cursor", "desktop-bridge", "*.json"))
	for _, p := range matches {
		if cursorBridgeFileLive(p) {
			return true
		}
	}
	return false
}

func cursorBridgeFileLive(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return false
	}
	var d struct {
		PID        int    `json:"pid"`
		Port       int    `json:"port"`
		URL        string `json:"url"`
		Address    string `json:"address"`
		SocketPath string `json:"socketPath"`
		Socket     string `json:"socket"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return false
	}
	checked := false
	if d.PID > 0 {
		checked = true
		if !pidAlive(d.PID) {
			return false
		}
	}
	addr := ""
	if d.Port > 0 {
		addr = fmt.Sprintf("127.0.0.1:%d", d.Port)
	} else if u, err := url.Parse(firstOf(d.URL, d.Address)); err == nil && u.Host != "" {
		addr = u.Host
	} else if strings.Contains(d.Address, ":") {
		addr = d.Address
	}
	if addr != "" {
		checked = true
		conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	if sock := firstOf(d.SocketPath, d.Socket); sock != "" {
		checked = true
		conn, err := net.DialTimeout("unix", sock, 150*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	if checked {
		return true
	}
	st, err := os.Stat(path)
	return err == nil && time.Since(st.ModTime()) < 24*time.Hour
}
