package main

import (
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
		  AND COALESCE(isSubagent,0)=0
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

// cursorPendingBubble inspects the newest bubbles of a Cursor chat for a live native approval.
func cursorPendingBubble(db *sql.DB, composerID string) (string, string, bool) {
	var heads []cursorBubbleHead
	if pages := cursorConvHeaderPages(db, composerID); len(pages) > 0 {
		from := max(0, len(pages)-2)
		for _, pg := range pages[from:] {
			heads = append(heads, parseCursorHeaderPage(pg.val)...)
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
	start := max(0, len(heads)-16)
	for i := len(heads) - 1; i >= start; i-- {
		if heads[i].Type == 1 {
			break
		}
		bid := heads[i].BubbleID
		if bid == "" {
			continue
		}
		var braw []byte
		if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=?`, "bubbleId:"+composerID+":"+bid).Scan(&braw) != nil || len(braw) == 0 {
			continue
		}
		var b struct {
			Type int    `json:"type"`
			Text string `json:"text"`
			Tool *struct {
				Name           string          `json:"name"`
				Status         string          `json:"status"`
				ToolCallID     string          `json:"toolCallId"`
				RawArgs        string          `json:"rawArgs"`
				Params         json.RawMessage `json:"params"`
				AdditionalData *struct {
					Status      string `json:"status"`
					BlockReason string `json:"blockReason"`
					ReviewData  *struct {
						Status string `json:"status"`
					} `json:"reviewData"`
				} `json:"additionalData"`
			} `json:"toolFormerData"`
		}
		if json.Unmarshal(braw, &b) != nil {
			continue
		}
		if b.Type == 1 || (b.Type == 2 && b.Tool == nil && strings.TrimSpace(b.Text) != "") {
			break
		}
		if b.Tool == nil {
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
		case "cancelled", "canceled", "rejected", "aborted", "success", "error", "failed", "done", "completed":
			continue
		}
		rdSt := ""
		if b.Tool.AdditionalData.ReviewData != nil {
			rdSt = strings.ToLower(b.Tool.AdditionalData.ReviewData.Status)
		}
		reviewPending := rdSt == "requested" || rdSt == "pending" || rdSt == "waiting"
		if b.Tool.AdditionalData.ReviewData != nil && rdSt != "" {
			if !reviewPending {
				continue
			}
		} else if adSt != "pending" || cursorToolNoNativeApproval(b.Tool.Name) {
			continue
		}
		sum := sha256.Sum256([]byte(firstOf(b.Tool.ToolCallID, bid)))
		bkey := hex.EncodeToString(sum[:6])
		msg := cursorPendingSummary(b.Tool.Name, b.Tool.RawArgs, b.Tool.Params)
		if why := formatCursorBlockReason(b.Tool.AdditionalData.BlockReason); why != "" {
			msg += "\n" + why
		}
		return bkey, msg, true
	}
	return "", "", false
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
	filePath := firstOf(str(args["relativeWorkspacePath"]), str(args["file_path"]), str(args["path"]), str(args["target_file"]), str(args["targetFile"]))
	low := strings.ToLower(toolName)
	switch {
	case low == "run_terminal_command_v2" || low == "run_terminal_cmd" || low == "shell" || low == "bash":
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
	case low == "edit_file_v2" || low == "write" || low == "strreplace" || low == "str_replace" || low == "apply_patch":
		if filePath != "" {
			return "Edit " + clipString(filePath, 240)
		}
		return "Cursor waits for approval to edit a file."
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

const cursorDismissTTL = 2 * time.Hour

var cursorDismissed = struct {
	sync.Mutex
	m  map[string]string
	at map[string]time.Time
}{m: map[string]string{}, at: map[string]time.Time{}}

// cursorDismissWait hides one Cursor native prompt bubble until a newer bubble appears or TTL expires.
func cursorDismissWait(raw, key string) {
	raw = strings.TrimPrefix(raw, "cursor:")
	fp := strings.TrimPrefix(key, "cursor-wait:"+raw+":")
	if raw == "" || fp == "" {
		return
	}
	now := time.Now()
	cursorDismissed.Lock()
	if len(cursorDismissed.m) > 256 {
		for k, t := range cursorDismissed.at {
			if now.Sub(t) > cursorDismissTTL || len(cursorDismissed.m) > 128 {
				delete(cursorDismissed.m, k)
				delete(cursorDismissed.at, k)
			}
		}
	}
	cursorDismissed.m[raw] = fp
	cursorDismissed.at[raw] = now
	cursorDismissed.Unlock()
}

func clearCursorWaitCache() {
	cursorWaitCache.Lock()
	cursorWaitCache.stamp = ""
	cursorWaitCache.at = time.Time{}
	cursorWaitCache.Unlock()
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
	k, ok := cursorDismissed.m[raw]
	if !ok {
		return false
	}
	if time.Since(cursorDismissed.at[raw]) > cursorDismissTTL {
		delete(cursorDismissed.m, raw)
		delete(cursorDismissed.at, raw)
		return false
	}
	return k == fp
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
		if cursorIsDismissed(c.ID, fp) {
			continue
		}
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

var errCursorBridgeOff = errors.New("no Cursor bridge is ready; open AgentMonitor.app with Accessibility enabled, or enable Auto-Run (Run Everything) in Cursor")

// cursorAnswerWait answers a Cursor prompt card: yes accepts and no rejects pending actions via ext or desk AX.
func cursorAnswerWait(id, answer, key string) (int, error) {
	raw := strings.TrimPrefix(id, "cursor:")
	if !strings.HasPrefix(key, "cursor-wait:"+raw+":") {
		return http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again")
	}
	fp := strings.TrimPrefix(key, "cursor-wait:"+raw+":")
	if fp == "" {
		return http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again")
	}
	if answer == "dismiss" {
		cursorDismissWait(raw, key)
		clearCursorWaitCache()
		publishV3("needs-you", "", nil)
		return http.StatusOK, nil
	}
	op := map[string]string{"yes": "accept", "no": "reject"}[answer]
	if op == "" {
		return http.StatusBadRequest, errors.New("answer must be yes, no or dismiss for a Cursor prompt")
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
		return http.StatusConflict, errors.New("an answer to this prompt was already sent")
	}
	if cursorIsDismissed(raw, fp) {
		promptAnswerMu.Unlock()
		unlock()
		return http.StatusConflict, errors.New("an answer to this prompt was already sent")
	}
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sending"}
	savePromptAnswered()
	promptAnswerMu.Unlock()
	fail := func(code int, err error) (int, error) {
		promptAnswerMu.Lock()
		promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "failed"}
		savePromptAnswered()
		promptAnswerMu.Unlock()
		unlock()
		return code, err
	}
	c, ok := cursorWaitingChat(raw)
	if !ok {
		return fail(http.StatusConflict, errors.New("Cursor has no open prompt in this chat now"))
	}
	if c.BubbleKey != "" && key != "cursor-wait:"+raw+":"+c.BubbleKey {
		return fail(http.StatusConflict, errors.New("this Cursor prompt changed; reload and look again"))
	}
	now := time.Now()
	if cursorExtWindows(now) > 0 {
		if err := cursorExtRun(op, raw, "", "", true, 8*time.Second); err != nil {
			return fail(http.StatusBadGateway, err)
		}
	} else if deskAXReady(now) {
		if err := deskAXRun(op, raw, firstOf(c.Name, sessionTitle(sid(ToolCursor, raw))), "", 10*time.Second); err != nil {
			return fail(http.StatusBadGateway, err)
		}
	} else {
		return fail(http.StatusBadGateway, errCursorBridgeOff)
	}
	promptAnswerMu.Lock()
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sent"}
	savePromptAnswered()
	promptAnswerMu.Unlock()
	cursorDismissWait(raw, key)
	cancelCursorAfterIf(raw, startGen)
	clearCursorWaitCache()
	unlock()
	publishV3("needs-you", "", nil)
	return http.StatusOK, nil
}

var cursorAfterMu = struct {
	sync.Mutex
	seq uint64
	gen map[string]uint64
}{gen: map[string]uint64{}}

var (
	cursorAfterPollInterval = 800 * time.Millisecond
	cursorAfterPollMax      = 25
)

func cancelCursorAfter(raw string) {
	cursorAfterMu.Lock()
	delete(cursorAfterMu.gen, raw)
	cursorAfterMu.Unlock()
}

func cancelCursorAfterIf(raw string, expectedGen uint64) {
	if expectedGen == 0 {
		return
	}
	cursorAfterMu.Lock()
	if cursorAfterMu.gen[raw] == expectedGen {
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
	raw := strings.TrimPrefix(a.SessionID, "cursor:")
	startedAt := now.UnixMilli()
	wasActive := false
	if store != nil {
		if s := store.Get(a.SessionID); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) {
			wasActive = true
		}
	}
	cursorAfterMu.Lock()
	cursorAfterMu.seq++
	myGen := cursorAfterMu.seq
	cursorAfterMu.gen[raw] = myGen
	cursorAfterMu.Unlock()
	title := sessionTitle(a.SessionID)
	pollInterval := cursorAfterPollInterval
	pollMax := cursorAfterPollMax
	go func() {
		defer func() {
			cursorAfterMu.Lock()
			if cursorAfterMu.gen[raw] == myGen {
				delete(cursorAfterMu.gen, raw)
			}
			cursorAfterMu.Unlock()
		}()
		attempts := 0
		for range pollMax {
			time.Sleep(pollInterval)
			cursorAfterMu.Lock()
			stale := cursorAfterMu.gen[raw] != myGen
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
			c, ok := cursorWaitingChat(raw)
			if !ok {
				continue
			}
			fp := firstOf(c.BubbleKey, strconv.FormatInt(c.Updated, 10))
			if cursorIsDismissed(raw, fp) {
				continue
			}
			unlock := lockCursorChat(raw)
			cursorAfterMu.Lock()
			stale = cursorAfterMu.gen[raw] != myGen
			cursorAfterMu.Unlock()
			if stale {
				unlock()
				return
			}
			c, ok = cursorWaitingChat(raw)
			if !ok {
				unlock()
				continue
			}
			fp = firstOf(c.BubbleKey, strconv.FormatInt(c.Updated, 10))
			if cursorIsDismissed(raw, fp) {
				unlock()
				continue
			}
			attempts++
			var err error
			now := time.Now()
			if cursorExtWindows(now) > 0 {
				err = cursorExtRun("accept", raw, "", a.Cwd, true, 8*time.Second)
			} else if deskAXReady(now) {
				err = deskAXRun("accept", raw, firstOf(c.Name, title), "", 10*time.Second)
			} else {
				unlock()
				return
			}
			if err == nil {
				if c.BubbleKey != "" {
					key := "cursor-wait:" + raw + ":" + c.BubbleKey
					promptAnswerMu.Lock()
					loadPromptAnswered()
					promptAnswered[sid(ToolCursor, raw)+"\x00"+key] = promptAnswerEntry{at: time.Now(), state: "sent"}
					savePromptAnswered()
					promptAnswerMu.Unlock()
					cursorDismissWait(raw, key)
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
