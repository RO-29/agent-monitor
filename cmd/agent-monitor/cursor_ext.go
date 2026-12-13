package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cursor bridge: the agent-monitor extension in each Cursor window long-polls here and runs Cursor's own commands.

type cursorExtOp struct {
	ID         string `json:"id"`
	Op         string `json:"op"`
	ComposerID string `json:"composerId,omitempty"`
	Text       string `json:"text,omitempty"`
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

// cursorExtRun sends an op to every live window (all) or to the window that best fits cwd, then waits for an answer.
// With all, the first ok wins: Cursor's commands do nothing in a window that has not loaded the chat.
func cursorExtRun(op, composerID, text, cwd string, all bool, wait time.Duration) error {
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
		w.ops = append(w.ops, cursorExtOp{ID: id, Op: op, ComposerID: composerID, Text: text})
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
		conn, ax, running := deskAXStatus(time.Now())
		writeJSON(w, map[string]any{
			"windows":        cursorExtWindows(time.Now()),
			"officialBridge": cursorOfficialBridge(),
			"fullAuto":       cursorDesktopFullAuto(),
			"deskAx":         conn && ax && running,
			"deskConnected":  conn,
			"deskAxTrusted":  ax,
			"cursorRunning":  running,
		})
	})
}

// ── chats that wait for an approval in Cursor's own window ──

type cursorWait struct {
	ID, Name, Ws string
	Updated      int64
}

var cursorWaitCache struct {
	sync.Mutex
	at   time.Time
	list []cursorWait
}

// cursorWaiting lists desktop chats with a pending approval (composerHeaders hasBlockingPendingActions), cached 3 s.
func cursorWaiting(fresh bool) []cursorWait {
	cursorWaitCache.Lock()
	defer cursorWaitCache.Unlock()
	if !fresh && time.Since(cursorWaitCache.at) < 3*time.Second {
		return cursorWaitCache.list
	}
	cursorWaitCache.at = time.Now()
	cursorWaitCache.list = nil
	db, err := openCursorDesktop()
	if err != nil {
		return nil
	}
	defer db.Close()
	since := time.Now().Add(-12 * time.Hour).UnixMilli()
	// The header flag stays true after a turn ends, so the chat's own status must still be mid-turn.
	rows, err := db.Query(`SELECT h.composerId, COALESCE(h.workspaceId,''), COALESCE(h.lastUpdatedAt,0), COALESCE(h.value,'')
		FROM composerHeaders h JOIN cursorDiskKV d ON d.key = 'composerData:' || h.composerId
		WHERE COALESCE(h.isArchived,0)=0 AND h.lastUpdatedAt > ? AND h.value LIKE '%"hasBlockingPendingActions":true%'
		AND COALESCE(json_extract(d.value,'$.status'),'') NOT IN ('completed','aborted','error','none','')`, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var c cursorWait
		var val string
		if rows.Scan(&c.ID, &c.Ws, &c.Updated, &val) != nil {
			continue
		}
		var h struct {
			Name     string `json:"name"`
			Blocking bool   `json:"hasBlockingPendingActions"`
		}
		if json.Unmarshal([]byte(val), &h) != nil || !h.Blocking {
			continue
		}
		c.Name = h.Name
		cursorWaitCache.list = append(cursorWaitCache.list, c)
	}
	return cursorWaitCache.list
}

func cursorIsWaiting(raw string) bool {
	for _, c := range cursorWaiting(true) {
		if c.ID == raw {
			return true
		}
	}
	return false
}

// needsYouCursor lists Cursor prompts that agent-monitor holds no request for; classic ext or desk AX answers them.
func needsYouCursor(held map[string]bool) []NeedsYouItem {
	var out []NeedsYouItem
	now := time.Now()
	live := cursorExtWindows(now) > 0 || deskAXReady(now)
	for _, c := range cursorWaiting(false) {
		id := sid(ToolCursor, c.ID)
		if held[id] || held[c.ID] {
			continue
		}
		it := NeedsYouItem{Kind: "prompt", Key: "cw:" + c.ID, SessionID: id, Agent: string(ToolCursor), Cwd: cursorWorkspaceFolder(c.Ws),
			Title: firstOf(c.Name, sessionTitle(id)), At: c.Updated, Message: "Cursor waits for your approval in this chat.",
			PromptKey: "cursor-wait:" + c.ID + ":" + strconv.FormatInt(c.Updated, 10), Answerable: live}
		if !live {
			it.Why = "Enable Auto-Run (Run Everything) in Cursor for hook approvals, or open AgentMonitor.app with Accessibility enabled."
		}
		out = append(out, it)
	}
	return out
}

// cursorAnswerWait answers a Cursor prompt card: yes accepts and no rejects pending actions via ext or desk AX.
func cursorAnswerWait(id, answer, key string) (int, error) {
	raw := strings.TrimPrefix(id, "cursor:")
	if !strings.HasPrefix(key, "cursor-wait:"+raw+":") {
		return http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again")
	}
	op := map[string]string{"yes": "accept", "no": "reject"}[answer]
	if op == "" {
		return http.StatusBadRequest, errors.New("answer must be yes or no for a Cursor prompt")
	}
	if !cursorIsWaiting(raw) {
		return http.StatusConflict, errors.New("Cursor has no open prompt in this chat now")
	}
	now := time.Now()
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun(op, raw, "", "", true, 8*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
	} else if deskAXReady(now) {
		if err := deskAXRun(op, raw, sessionTitle(sid(ToolCursor, raw)), "", 10*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
	} else {
		return http.StatusBadGateway, errCursorExtOff
	}
	cursorWaiting(true)
	return http.StatusOK, nil
}

// cursorAfterDecision: when Cursor still opens a native prompt after hook "allow", ext or desk AX accepts it.
func cursorAfterDecision(hook string, a *Approval, d approvalDecision) {
	if hook != hookCursor || d.Behavior != "allow" || a == nil || cursorDesktopFullAuto() {
		return
	}
	now := time.Now()
	useExt := cursorExtWindows(now) > 0
	useAX := !useExt && deskAXReady(now)
	if !useExt && !useAX {
		return
	}
	raw := strings.TrimPrefix(a.SessionID, "cursor:")
	title := sessionTitle(a.SessionID)
	go func() {
		for range 8 {
			time.Sleep(time.Second)
			if cursorIsWaiting(raw) {
				if useExt {
					_ = cursorExtRun("accept", raw, "", a.Cwd, true, 8*time.Second)
				} else {
					_ = deskAXRun("accept", raw, title, "", 10*time.Second)
				}
				return
			}
		}
	}()
}

// cursorOfficialBridge is true when Cursor's own desktop bridge runs (it writes discovery files).
func cursorOfficialBridge() bool {
	m, _ := filepath.Glob(filepath.Join(homeDir(), ".cursor", "desktop-bridge", "*.json"))
	return len(m) > 0
}
