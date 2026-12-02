package main

import (
	"database/sql"
	"encoding/json"

	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// BTask is one item on the task board. Agents claim it for a lease, post updates and complete it.
type BTask struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	Labels    []string `json:"labels"`
	After     []string `json:"after"`
	Status    string   `json:"status"` // open | claimed | review | done | failed | cancelled
	Claimer   string   `json:"claimer,omitempty"`
	LeaseTill int64    `json:"leaseUntil,omitempty"`
	Result    string   `json:"result,omitempty"`
	Cwd       string   `json:"cwd,omitempty"`
	Agent     string   `json:"agent,omitempty"` // set: the daemon starts this agent when the task is ready
	Workspace string   `json:"workspace,omitempty"`
	ThreadID  string   `json:"threadId,omitempty"`
	Ext       string   `json:"ext,omitempty"` // external key, for example gh:owner/name#123
	CreatedAt int64    `json:"createdAt"`
	UpdatedAt int64    `json:"updatedAt"`
	// Derived on read.
	Blocked bool `json:"blocked"`
}

type BEvent struct {
	Seq  int64  `json:"seq"`
	At   int64  `json:"at"`
	Who  string `json:"who"`
	Kind string `json:"kind"` // created | claimed | renewed | post | completed | failed | released | cancelled | reopened | started | expired
	Text string `json:"text,omitempty"`
}

type boardStore struct {
	mu  sync.Mutex
	db  *sql.DB
	now func() int64
}

var board *boardStore

const (
	boardLeaseDefault = 30 * 60_000
	boardLeaseMax     = 6 * 3600_000
	boardAutoMax      = 3
)

func openBoard(dir string) (*boardStore, error) {
	db, err := sql.Open("sqlite", filepath.Join(dir, "board.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY, created_at INTEGER, json TEXT)`,
		`CREATE TABLE IF NOT EXISTS task_events(seq INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT, at INTEGER, who TEXT, kind TEXT, text TEXT)`,
		`CREATE INDEX IF NOT EXISTS task_events_task ON task_events(task_id, seq)`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &boardStore{db: db, now: func() int64 { return time.Now().UnixMilli() }}, nil
}

func (b *boardStore) all() ([]BTask, error) {
	rows, err := b.db.Query(`SELECT json FROM tasks ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BTask
	for rows.Next() {
		var js string
		var t BTask
		if rows.Scan(&js) == nil && json.Unmarshal([]byte(js), &t) == nil {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

func (b *boardStore) get(id string) (*BTask, error) {
	var js string
	if err := b.db.QueryRow(`SELECT json FROM tasks WHERE id=?`, id).Scan(&js); err != nil {
		return nil, &orchHTTPError{404, "no task " + id}
	}
	var t BTask
	if err := json.Unmarshal([]byte(js), &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (b *boardStore) put(t *BTask) error {
	t.UpdatedAt = b.now()
	t.Blocked = false
	js, _ := json.Marshal(t)
	_, err := b.db.Exec(`INSERT INTO tasks(id, created_at, json) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET json=excluded.json`, t.ID, t.CreatedAt, string(js))
	return err
}

func (b *boardStore) event(id, who, kind, text string) {
	_, _ = b.db.Exec(`INSERT INTO task_events(task_id, at, who, kind, text) VALUES(?,?,?,?,?)`, id, b.now(), who, kind, bclip(text, 8000))
}

func (b *boardStore) events(id string) []BEvent {
	rows, err := b.db.Query(`SELECT seq, at, who, kind, text FROM task_events WHERE task_id=? ORDER BY seq`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []BEvent{}
	for rows.Next() {
		var e BEvent
		if rows.Scan(&e.Seq, &e.At, &e.Who, &e.Kind, &e.Text) == nil {
			out = append(out, e)
		}
	}
	return out
}

// derive marks blocked tasks and returns claims whose lease ended to open. Callers hold b.mu.
func (b *boardStore) derive(ts []BTask) []BTask {
	done := map[string]bool{}
	for _, t := range ts {
		done[t.ID] = t.Status == "done"
	}
	now := b.now()
	for i := range ts {
		t := &ts[i]
		if t.Status == "claimed" && t.ThreadID == "" && t.LeaseTill > 0 && t.LeaseTill < now {
			b.event(t.ID, t.Claimer, "expired", "the lease ended with no renew")
			t.Status, t.Claimer, t.LeaseTill = "open", "", 0
			_ = b.put(t)
		}
		for _, a := range t.After {
			if !done[a] {
				t.Blocked = true
			}
		}
	}
	return ts
}

func (b *boardStore) list() ([]BTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ts, err := b.all()
	if err != nil {
		return nil, err
	}
	return b.derive(ts), nil
}

type boardCreateIn struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels"`
	After     []string `json:"after"`
	Cwd       string   `json:"cwd"`
	Agent     string   `json:"agent"`
	Workspace string   `json:"workspace"`
	Who       string   `json:"who"`
}

func (b *boardStore) create(in boardCreateIn) (*BTask, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return nil, orchBadRequest("title is required")
	}
	if in.Agent != "" && in.Cwd == "" {
		return nil, orchBadRequest("a task that starts an agent needs cwd")
	}
	if in.Cwd != "" && !filepath.IsAbs(in.Cwd) {
		return nil, orchBadRequest("cwd must be an absolute path")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, a := range in.After {
		if _, err := b.get(a); err != nil {
			return nil, orchBadRequest("after: no task " + a)
		}
	}
	now := b.now()
	t := &BTask{ID: orchID("tk_"), Title: bclip(in.Title, 200), Body: bclip(in.Body, 20000), Labels: cleanLabels(in.Labels), After: in.After, Status: "open", Cwd: in.Cwd, Agent: in.Agent, Workspace: in.Workspace, CreatedAt: now}
	if t.After == nil {
		t.After = []string{}
	}
	if err := b.put(t); err != nil {
		return nil, err
	}
	b.event(t.ID, whoOr(in.Who), "created", "")
	return t, nil
}

func bclip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func cleanLabels(in []string) []string {
	out := []string{}
	for _, l := range in {
		if l = strings.TrimSpace(strings.ToLower(l)); l != "" && !slices.Contains(out, l) && len(out) < 12 {
			out = append(out, bclip(l, 40))
		}
	}
	return out
}

func whoOr(w string) string {
	if w = strings.TrimSpace(w); w != "" {
		return bclip(w, 120)
	}
	return "you"
}

func hasLabels(t BTask, want []string) bool {
	for _, w := range want {
		if !slices.Contains(t.Labels, w) {
			return false
		}
	}
	return true
}

// claimNext gives the oldest ready task that carries every label to who.
func (b *boardStore) claimNext(who string, labels []string, lease int64) (*BTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ts, err := b.all()
	if err != nil {
		return nil, err
	}
	for _, t := range b.derive(ts) {
		if t.Status == "open" && !t.Blocked && t.Agent == "" && hasLabels(t, cleanLabels(labels)) {
			return b.claimLocked(&t, who, lease)
		}
	}
	return nil, nil
}

func (b *boardStore) claimLocked(t *BTask, who string, lease int64) (*BTask, error) {
	if lease <= 0 {
		lease = boardLeaseDefault
	}
	t.Status, t.Claimer, t.LeaseTill = "claimed", whoOr(who), b.now()+min(lease, boardLeaseMax)
	if err := b.put(t); err != nil {
		return nil, err
	}
	b.event(t.ID, t.Claimer, "claimed", "")
	return t, nil
}

// act applies one action to a task; who must hold the claim for renew, complete and fail by an agent.
func (b *boardStore) act(id, action, who, text string, lease int64) (*BTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.get(id)
	if err != nil {
		return nil, err
	}
	who = whoOr(who)
	holder := t.Claimer == who || who == "you"
	conflict := func(msg string) (*BTask, error) { return nil, &orchHTTPError{409, msg} }
	switch action {
	case "claim":
		ts, _ := b.all()
		for _, x := range b.derive(ts) {
			if x.ID == id && x.Blocked {
				return conflict("this task waits for another task")
			}
		}
		if t.Status != "open" {
			return conflict("the task is " + t.Status)
		}
		return b.claimLocked(t, who, lease)
	case "renew":
		if t.Status != "claimed" || !holder {
			return conflict("you do not hold this task")
		}
		if lease <= 0 {
			lease = boardLeaseDefault
		}
		t.LeaseTill = b.now() + min(lease, boardLeaseMax)
	case "post":
		if strings.TrimSpace(text) == "" {
			return nil, orchBadRequest("text is required")
		}
	case "complete", "fail":
		if t.Status != "claimed" && t.Status != "review" && t.Status != "open" {
			return conflict("the task is " + t.Status)
		}
		if t.Status == "claimed" && !holder {
			return conflict("you do not hold this task")
		}
		t.Status, t.LeaseTill = map[string]string{"complete": "done", "fail": "failed"}[action], 0
		if text != "" {
			t.Result = bclip(text, 20000)
		}
	case "release", "reopen":
		if action == "release" && (t.Status != "claimed" || !holder) {
			return conflict("you do not hold this task")
		}
		t.Status, t.Claimer, t.LeaseTill, t.ThreadID = "open", "", 0, ""
	case "cancel":
		t.Status, t.LeaseTill = "cancelled", 0
	default:
		return nil, orchBadRequest("unknown action " + action)
	}
	if err := b.put(t); err != nil {
		return nil, err
	}
	kind := map[string]string{"complete": "completed", "fail": "failed", "release": "released", "cancel": "cancelled", "reopen": "reopened", "renew": "renewed", "post": "post"}[action]
	b.event(t.ID, who, kind, text)
	return t, nil
}

// boardEdit holds the fields a person may change; nil leaves a field as it is.
type boardEdit struct {
	Title  *string   `json:"title"`
	Body   *string   `json:"body"`
	Labels *[]string `json:"labels"`
	After  *[]string `json:"after"`
}

func (b *boardStore) edit(id, who string, e boardEdit) (*BTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.get(id)
	if err != nil {
		return nil, err
	}
	if e.Title != nil {
		if strings.TrimSpace(*e.Title) == "" {
			return nil, orchBadRequest("title is required")
		}
		t.Title = bclip(strings.TrimSpace(*e.Title), 200)
	}
	if e.Body != nil {
		t.Body = bclip(*e.Body, 20000)
	}
	if e.Labels != nil {
		t.Labels = cleanLabels(*e.Labels)
	}
	if e.After != nil {
		after := []string{}
		for _, a := range *e.After {
			if a == id {
				return nil, orchBadRequest("a task cannot wait for itself")
			}
			if _, err := b.get(a); err != nil {
				return nil, orchBadRequest("after: no task " + a)
			}
			after = append(after, a)
		}
		t.After = after
	}
	if err := b.put(t); err != nil {
		return nil, err
	}
	b.event(t.ID, whoOr(who), "edited", "")
	return t, nil
}

// boardTick starts agents on ready auto tasks and moves finished agent runs to review.
func (b *boardStore) tick() bool {
	if orchMgr == nil {
		return false
	}
	b.mu.Lock()
	ts, err := b.all()
	if err != nil {
		b.mu.Unlock()
		return false
	}
	ts = b.derive(ts)
	changed := false
	running := 0
	var reviewed []BTask
	for i := range ts {
		t := &ts[i]
		if t.Status != "claimed" || t.ThreadID == "" {
			continue
		}
		th, err := orchMgr.store.Thread(t.ThreadID)
		if err != nil {
			continue
		}
		if activeStatus(th.Status) {
			running++
			continue
		}
		// The agent stopped without board_complete: a person decides.
		res := orchMgr.taskResults([]OThread{*th})
		t.Status, t.LeaseTill = "review", 0
		if len(res) > 0 && t.Result == "" {
			t.Result = bclip(res[0].Result, 20000)
		}
		_ = b.put(t)
		b.event(t.ID, "thread:"+t.ThreadID, "post", "The agent stopped. Review its result, then mark the task done or reopen it.")
		reviewed = append(reviewed, *t)
		changed = true
	}
	var start []BTask
	for _, t := range ts {
		if t.Status == "open" && !t.Blocked && t.Agent != "" && running+len(start) < boardAutoMax {
			start = append(start, t)
		}
	}
	b.mu.Unlock()
	for _, t := range reviewed {
		orchMgr.notify(notifyEvent{Kind: "task", Title: "Task to review: " + t.Title, Body: clipString(firstLine(t.Result), 300), URL: "/tasks?open=" + t.ID})
	}
	for _, t := range start {
		if b.start(t.ID, "board") == nil {
			changed = true
		}
	}
	return changed
}

func boardPrompt(t *BTask) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Task %s from the agent-monitor task board: %s\n\n", t.ID, t.Title)
	if t.Body != "" {
		sb.WriteString(t.Body + "\n\n")
	}
	if len(t.Labels) > 0 {
		sb.WriteString("Labels: " + strings.Join(t.Labels, ", ") + "\n\n")
	}
	fmt.Fprintf(&sb, "Post short progress notes with the board_post tool (taskId %s). When you finish, call board_complete with a summary and any PR link; if you cannot finish, call board_fail with the reason.", t.ID)
	return sb.String()
}

// start opens a driven thread on the task and marks the thread as its claimer.
func (b *boardStore) start(id, who string) error {
	if orchMgr == nil {
		return &orchHTTPError{503, "the thread manager is not running"}
	}
	b.mu.Lock()
	t, err := b.get(id)
	if err != nil {
		b.mu.Unlock()
		return err
	}
	if t.Status != "open" {
		b.mu.Unlock()
		return &orchHTTPError{409, "the task is " + t.Status}
	}
	agent, cwd := t.Agent, t.Cwd
	if agent == "" {
		agent = "claude"
	}
	if cwd == "" || !knownCwd(cwd) {
		b.mu.Unlock()
		return orchBadRequest("set a project folder that agent-monitor knows")
	}
	t.Status, t.Claimer, t.LeaseTill = "claimed", "starting", 0
	_ = b.put(t)
	b.mu.Unlock()
	th, err := orchMgr.CreateThread(orchCreate{Agent: agent, Cwd: cwd, Prompt: boardPrompt(t), Workspace: t.Workspace})
	b.mu.Lock()
	defer b.mu.Unlock()
	t, _ = b.get(id)
	if err != nil {
		t.Status, t.Claimer = "open", ""
		_ = b.put(t)
		b.event(id, whoOr(who), "post", "Could not start the agent: "+err.Error())
		return err
	}
	t.Claimer, t.ThreadID = "thread:"+th.ID, th.ID
	_ = b.put(t)
	b.event(id, whoOr(who), "started", agent+" thread "+th.ID)
	return nil
}

func startBoard() {
	var err error
	if board, err = openBoard(stateDir()); err != nil {
		log.Printf("board: %v", err)
		return
	}
	go func() {
		for range time.Tick(10 * time.Second) {
			if board.tick() {
				publishV3("board", "", nil)
			}
		}
	}()
}

func registerBoardRoutes(mux *http.ServeMux) {
	ready := func(w http.ResponseWriter) bool {
		if board == nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "the task board did not open"})
			return false
		}
		return true
	}
	changed := func() { publishV3("board", "", nil) }
	mux.HandleFunc("GET /api/board/tasks", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		ts, err := board.list()
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		if ls := r.URL.Query().Get("labels"); ls != "" {
			want := cleanLabels(strings.Split(ls, ","))
			ts = slices.DeleteFunc(ts, func(t BTask) bool { return !hasLabels(t, want) })
		}
		if ts == nil {
			ts = []BTask{}
		}
		writeJSON(w, map[string]any{"tasks": ts})
	})
	mux.HandleFunc("GET /api/board/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		t, err := board.get(r.PathValue("id"))
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"task": t, "events": board.events(t.ID)})
	})
	mux.HandleFunc("POST /api/board/tasks", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		var in boardCreateIn
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		t, err := board.create(in)
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		changed()
		if t.Agent != "" {
			go func() {
				if board.tick() {
					changed()
				}
			}()
		}
		writeJSON(w, map[string]any{"task": t})
	})
	mux.HandleFunc("POST /api/board/claim", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		var in struct {
			Who      string   `json:"who"`
			Labels   []string `json:"labels"`
			LeaseSec int64    `json:"leaseSec"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		t, err := board.claimNext(in.Who, in.Labels, in.LeaseSec*1000)
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		if t != nil {
			changed()
		}
		writeJSON(w, map[string]any{"task": t})
	})
	mux.HandleFunc("POST /api/board/tasks/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		var in struct {
			Who      string `json:"who"`
			Text     string `json:"text"`
			LeaseSec int64  `json:"leaseSec"`
			boardEdit
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in)
		id, action := r.PathValue("id"), r.PathValue("action")
		if action == "edit" {
			t, err := board.edit(id, in.Who, in.boardEdit)
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			changed()
			writeJSON(w, map[string]any{"task": t})
			return
		}
		if action == "start" {
			if err := board.start(id, in.Who); err != nil {
				orchWriteErr(w, err)
				return
			}
			changed()
			t, _ := board.get(id)
			writeJSON(w, map[string]any{"task": t})
			return
		}
		t, err := board.act(id, action, in.Who, in.Text, in.LeaseSec*1000)
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		changed()
		writeJSON(w, map[string]any{"task": t})
	})
}
