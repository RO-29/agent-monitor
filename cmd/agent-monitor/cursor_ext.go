package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	BubbleKey    string
	Message      string
}

var cursorWaitCache struct {
	sync.Mutex
	at    time.Time
	stamp string
	list  []cursorWait
}

// cursorWaiting lists desktop chats blocked on a Cursor native approval, cached by state.vscdb/WAL stamp.
func cursorWaiting(fresh bool) []cursorWait {
	stamp := cursorDesktopFileStamp()
	cursorWaitCache.Lock()
	defer cursorWaitCache.Unlock()
	if !fresh && stamp != "" && cursorWaitCache.stamp == stamp {
		return cursorWaitCache.list
	}
	if !fresh && time.Since(cursorWaitCache.at) < time.Second {
		return cursorWaitCache.list
	}
	cursorWaitCache.at = time.Now()
	cursorWaitCache.stamp = stamp
	cursorWaitCache.list = nil
	db, err := openCursorDesktop()
	if err != nil {
		return nil
	}
	defer db.Close()
	since := time.Now().Add(-12 * time.Hour).UnixMilli()
	rows, err := db.Query(`SELECT composerId, COALESCE(workspaceId,''),
		MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0), COALESCE(createdAt,0)) AS ts,
		COALESCE(value,'')
		FROM composerHeaders
		WHERE COALESCE(isArchived,0)=0
		  AND MAX(COALESCE(lastUpdatedAt,0), COALESCE(checkpointAt,0), COALESCE(recency,0), COALESCE(createdAt,0)) > ?
		ORDER BY ts DESC LIMIT 25`, since)
	if err != nil {
		return nil
	}
	type cand struct {
		id, ws, name string
		updated      int64
		blocking     bool
	}
	var cands []cand
	for rows.Next() {
		var id, ws, val string
		var ts int64
		if rows.Scan(&id, &ws, &ts, &val) != nil {
			continue
		}
		var h struct {
			Name     string `json:"name"`
			Blocking bool   `json:"hasBlockingPendingActions"`
		}
		_ = json.Unmarshal([]byte(val), &h)
		cands = append(cands, cand{id: id, ws: ws, name: h.Name, updated: ts, blocking: h.Blocking})
	}
	rows.Close()

	for _, c := range cands {
		if bkey, msg, ok := cursorPendingBubble(db, c.id); ok {
			cursorWaitCache.list = append(cursorWaitCache.list, cursorWait{
				ID: c.id, Name: c.name, Ws: c.ws, Updated: c.updated, BubbleKey: bkey, Message: msg,
			})
			continue
		}
		if c.blocking && cursorLegacyChatActive(db, c.id) {
			cursorWaitCache.list = append(cursorWaitCache.list, cursorWait{
				ID: c.id, Name: c.name, Ws: c.ws, Updated: c.updated,
			})
		}
	}
	return cursorWaitCache.list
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

// cursorPendingBubble inspects the latest bubbles of a Cursor chat for a tool call waiting on native approval.
func cursorPendingBubble(db *sql.DB, composerID string) (string, string, bool) {
	var heads []cursorBubbleHead
	var pageRaw []byte
	lo := "composerConvHeaders:" + composerID + ":"
	hi := "composerConvHeaders:" + composerID + ";"
	if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key DESC LIMIT 1`, lo, hi).Scan(&pageRaw) == nil && len(pageRaw) > 0 {
		if json.Unmarshal(pageRaw, &heads) != nil {
			var wrap struct {
				Headers []cursorBubbleHead `json:"headers"`
			}
			if json.Unmarshal(pageRaw, &wrap) == nil {
				heads = wrap.Headers
			}
		}
	}
	if len(heads) == 0 {
		var raw []byte
		if db.QueryRow(`SELECT json_extract(value,'$.fullConversationHeadersOnly') FROM cursorDiskKV WHERE key=?`, "composerData:"+composerID).Scan(&raw) == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &heads)
		}
	}
	if len(heads) == 0 {
		return "", "", false
	}
	start := max(0, len(heads)-12)
	for i := len(heads) - 1; i >= start; i-- {
		bid := heads[i].BubbleID
		if bid == "" {
			continue
		}
		var braw []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "bubbleId:"+composerID+":"+bid).Scan(&braw) != nil || len(braw) == 0 {
			continue
		}
		var b struct {
			Tool *struct {
				Name           string          `json:"name"`
				Status         string          `json:"status"`
				ToolCallID     string          `json:"toolCallId"`
				RawArgs        string          `json:"rawArgs"`
				Params         json.RawMessage `json:"params"`
				AdditionalData *struct {
					Status     string `json:"status"`
					ReviewData *struct {
						Status string `json:"status"`
					} `json:"reviewData"`
				} `json:"additionalData"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(braw, &b) != nil || b.Tool == nil {
			continue
		}
		switch strings.ToLower(b.Tool.Status) {
		case "loading", "pending", "waiting":
		default:
			continue
		}
		if b.Tool.AdditionalData == nil {
			continue
		}
		adSt := strings.ToLower(b.Tool.AdditionalData.Status)
		switch adSt {
		case "cancelled", "canceled", "rejected", "success", "error", "done", "completed":
			continue
		}
		rdSt := ""
		if b.Tool.AdditionalData.ReviewData != nil {
			rdSt = strings.ToLower(b.Tool.AdditionalData.ReviewData.Status)
		}
		if adSt != "pending" && rdSt != "requested" {
			continue
		}
		sum := sha256.Sum256([]byte(firstOf(b.Tool.ToolCallID, bid)))
		bkey := hex.EncodeToString(sum[:6])
		return bkey, cursorPendingSummary(b.Tool.Name, b.Tool.RawArgs, b.Tool.Params), true
	}
	return "", "", false
}

func cursorPendingSummary(toolName, rawArgs string, params json.RawMessage) string {
	var args map[string]any
	if merged := cursorMergeToolArgs(rawArgs, params); len(merged) > 0 {
		_ = json.Unmarshal(merged, &args)
	}
	switch toolName {
	case "run_terminal_command_v2", "run_terminal_cmd", "Shell":
		if cmd := strings.TrimSpace(str(args["command"])); cmd != "" {
			return "Run command:\n" + clipString(cmd, 300)
		}
		return "Cursor waits for approval to run a shell command."
	case "edit_file_v2", "write", "Write", "StrReplace":
		if p := firstOf(str(args["relativeWorkspacePath"]), str(args["file_path"]), str(args["path"])); p != "" {
			return "Edit " + p
		}
	}
	if toolName != "" {
		return "Cursor waits for approval: " + toolName
	}
	return "Cursor waits for your approval in this chat."
}

func cursorWaitingChat(raw string) (cursorWait, bool) {
	for _, c := range cursorWaiting(true) {
		if c.ID == raw {
			return c, true
		}
	}
	return cursorWait{}, false
}

func cursorIsWaiting(raw string) bool {
	_, ok := cursorWaitingChat(raw)
	return ok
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
		fp := firstOf(c.BubbleKey, strconv.FormatInt(c.Updated, 10))
		it := NeedsYouItem{Kind: "prompt", Key: "cw:" + c.ID, SessionID: id, Agent: string(ToolCursor), Cwd: cursorWorkspaceFolder(c.Ws),
			Title: firstOf(c.Name, sessionTitle(id)), At: c.Updated, Message: firstOf(c.Message, "Cursor waits for your approval in this chat."),
			PromptKey: "cursor-wait:" + c.ID + ":" + fp, Answerable: live}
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
	c, ok := cursorWaitingChat(raw)
	if !ok {
		return http.StatusConflict, errors.New("Cursor has no open prompt in this chat now")
	}
	if c.BubbleKey != "" && key != "cursor-wait:"+raw+":"+c.BubbleKey {
		return http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again")
	}
	now := time.Now()
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun(op, raw, "", "", true, 8*time.Second); err != nil {
			return http.StatusBadGateway, err
		}
	} else if deskAXReady(now) {
		if err := deskAXRun(op, raw, firstOf(c.Name, sessionTitle(sid(ToolCursor, raw))), "", 10*time.Second); err != nil {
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
		attempts := 0
		for range 10 {
			time.Sleep(800 * time.Millisecond)
			if !cursorIsWaiting(raw) {
				continue
			}
			attempts++
			var err error
			if useExt {
				err = cursorExtRun("accept", raw, "", a.Cwd, true, 8*time.Second)
			} else {
				err = deskAXRun("accept", raw, title, "", 10*time.Second)
			}
			if err == nil || attempts >= 3 {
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
