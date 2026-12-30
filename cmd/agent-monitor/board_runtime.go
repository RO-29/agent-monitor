package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type boardAttempt struct {
	ID        string  `json:"id"`
	ThreadID  string  `json:"threadId,omitempty"`
	Agent     string  `json:"agent,omitempty"`
	Cwd       string  `json:"cwd,omitempty"`
	StartedAt int64   `json:"startedAt"`
	EndedAt   int64   `json:"endedAt,omitempty"`
	Status    string  `json:"status"`
	Result    string  `json:"result,omitempty"`
	CostUSD   float64 `json:"costUsd,omitempty"`
}

func (t *BTask) beginAttempt(now int64, agent string) {
	t.Result = ""
	t.Attempts = append(t.Attempts, boardAttempt{ID: orchID("ba_"), ThreadID: t.ThreadID, Agent: agent, Cwd: t.Cwd, StartedAt: now})
}

func (t *BTask) endAttempt(status string, now int64) {
	if len(t.Attempts) > 0 {
		a := &t.Attempts[len(t.Attempts)-1]
		if a.EndedAt == 0 {
			a.Status, a.EndedAt, a.Result = status, now, t.Result
		}
	}
}

func (t *BTask) syncAttempt() {
	if t.Status == "open" || len(t.Attempts) == 0 {
		return
	}
	a := &t.Attempts[len(t.Attempts)-1]
	a.Status, a.Result = t.Status, t.Result
	if t.Status != "claimed" {
		t.endAttempt(t.Status, t.UpdatedAt)
	} else if t.Stopping {
		a.Status = "stopping"
	} else if t.ThreadID != "" && t.LeaseTill != 0 {
		a.Status = "starting"
	}
}

func (b *boardStore) pause(v bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, err := b.db.Exec("UPDATE board_settings SET paused=? WHERE id=1", v)
	return err
}

func (b *boardStore) paused() (bool, error) {
	var v bool
	err := b.db.QueryRow("SELECT paused FROM board_settings WHERE id=1").Scan(&v)
	return v, err
}

func (b *boardStore) checkCycle(id string, after []string) error {
	ts, err := b.all()
	if err != nil {
		return err
	}
	graph := map[string][]string{}
	for _, t := range ts {
		graph[t.ID] = t.After
	}
	graph[id] = after
	path := []string{}
	seen := map[string]bool{}
	stack := map[string]bool{}
	var visit func(string) error
	visit = func(k string) error {
		if stack[k] {
			return orchBadRequest("dependency cycle: " + strings.Join(append(path, k), " -> "))
		}
		if seen[k] {
			return nil
		}
		stack[k], seen[k] = true, true
		path = append(path, k)
		for _, dep := range graph[k] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		delete(stack, k)
		return nil
	}
	return visit(id)
}

func boardRoot(cwd string) string {
	root := resolveDir(cwd)
	for p := root; p != filepath.Dir(p); p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, ".git")); err == nil {
			return p
		}
	}
	return root
}

func boardWriter(t BTask) string {
	if t.Cwd == "" || t.Workspace == "worktree" || (t.Agent == "codex" && t.Workspace == "read-only") {
		return ""
	}
	return boardRoot(t.Cwd)
}

func boardConflict(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// Save the identity before crossing the board and thread database boundary.
func (b *boardStore) reserve(id string) (*BTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := b.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var paused bool
	if err := tx.QueryRow("SELECT paused FROM board_settings WHERE id=1").Scan(&paused); err != nil {
		return nil, err
	}
	if paused {
		return nil, &orchHTTPError{409, "task starts are paused"}
	}
	ts, err := boardRows(tx)
	if err != nil {
		return nil, err
	}
	var task *BTask
	done := map[string]bool{}
	var busy []string
	for i := range ts {
		t := &ts[i]
		if t.ID == id {
			task = t
		}
		done[t.ID] = t.Status == "done"
		if t.Status == "claimed" && (t.ThreadID != "" || t.Claimer == "starting") {
			busy = append(busy, boardWriter(*t))
		}
	}
	if task == nil {
		return nil, &orchHTTPError{404, "unknown task"}
	}
	if task.Status != "open" {
		return nil, &orchHTTPError{409, "the task is " + task.Status}
	}
	for _, dep := range task.After {
		if !done[dep] {
			return nil, &orchHTTPError{409, "waiting for " + dep}
		}
	}
	if len(busy) >= boardAutoMax {
		return nil, &orchHTTPError{409, "all task slots are in use"}
	}
	root := boardWriter(*task)
	for _, other := range busy {
		if boardConflict(root, other) {
			return nil, &orchHTTPError{409, "another task writes to this worktree"}
		}
	}
	agent := task.Agent
	if agent == "" {
		agent = "claude"
	}
	task.ThreadID = orchID("ot_")
	task.Status, task.Claimer, task.LeaseTill = "claimed", "thread:"+task.ThreadID, b.now()+120_000
	task.beginAttempt(b.now(), agent)
	if err := b.writeTask(tx, task); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	b.launching[task.ThreadID] = true
	return task, nil
}

func (b *boardStore) start(id, who string) error {
	if orchMgr == nil {
		return &orchHTTPError{503, "the thread manager is not running"}
	}
	t, err := b.get(id)
	if err != nil {
		return err
	}
	if !knownCwd(t.Cwd) {
		return orchBadRequest("set a project folder that agent-monitor knows")
	}
	t, err = b.reserve(id)
	if err != nil {
		return err
	}
	a := t.Attempts[len(t.Attempts)-1]
	_, launchErr := orchMgr.CreateThread(orchCreate{ReservedID: t.ThreadID, Agent: a.Agent, Cwd: t.Cwd, Prompt: boardPrompt(t), Workspace: t.Workspace})
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.launching, t.ThreadID)
	current, err := b.get(id)
	if err != nil {
		return err
	}
	if current.Status != "claimed" || current.ThreadID != a.ThreadID || len(current.Attempts) == 0 || current.Attempts[len(current.Attempts)-1].ID != a.ID {
		if launchErr == nil {
			go b.stop(*t)
		}
		return &orchHTTPError{409, "the task attempt changed during launch"}
	}
	if launchErr != nil {
		_, lookup := orchMgr.store.Thread(a.ThreadID)
		if errors.Is(lookup, errOrchNotFound) {
			if err := b.launchFailed(current, launchErr.Error()); err != nil {
				return err
			}
			return launchErr
		}
		current.FinishAs = "failed"
		b.event(id, whoOr(who), "post", "Launch error: "+launchErr.Error())
	}
	current.LeaseTill = 0
	if err := b.put(current); err != nil {
		return err
	}
	if launchErr == nil {
		b.event(id, whoOr(who), "started", a.Agent+" thread "+a.ThreadID)
	}
	if current.Stopping {
		go b.stop(*current)
	}
	return launchErr
}

func (b *boardStore) launchFailed(t *BTask, reason string) error {
	t.Status, t.Result, t.LeaseTill = "failed", reason, 0
	if t.Stopping {
		t.Status = "cancelled"
	}
	t.Stopping, t.StopTree, t.StopReadError, t.FinishAs = false, false, false, ""
	if err := b.put(t); err != nil {
		return err
	}
	b.event(t.ID, "board", t.Status, reason)
	return nil
}

func (b *boardStore) stop(t BTask) {
	if err := orchMgr.InterruptTree(t.ThreadID, t.StopTree); err != nil {
		b.event(t.ID, "board", "stop-error", err.Error())
		publishV3("board", "", nil)
	}
}

func (b *boardStore) settle(t *BTask, r orchTaskResult) error {
	if t.Result == "" {
		t.Result = bclip(r.Result, 20000)
	}
	if len(t.Attempts) > 0 {
		t.Attempts[len(t.Attempts)-1].CostUSD = r.CostUSD
	}
	t.Status = t.FinishAs
	if t.Status == "" || t.Status == "done" && (t.RequireReview || r.Status != "completed") {
		t.Status = "review"
	}
	if t.Stopping {
		t.Status = "cancelled"
	}
	t.LeaseTill, t.Stopping, t.StopTree, t.FinishAs = 0, false, false, ""
	if err := b.put(t); err != nil {
		return err
	}
	kind := t.Status
	if kind == "done" {
		kind = "completed"
	}
	b.event(t.ID, t.Claimer, kind, t.Result)
	return nil
}

func (b *boardStore) reconcile(t *BTask) bool {
	if t.Status != "claimed" || b.launching[t.ThreadID] {
		return false
	}
	if t.ThreadID == "" {
		return t.Claimer == "starting" && t.LeaseTill == 0 && b.launchFailed(t, "Legacy launch has no thread ID. Check the agent before retrying.") == nil
	}
	th, err := orchMgr.store.Thread(t.ThreadID)
	if err != nil {
		// The launching map protects live reservations. A missing thread after restart has no launcher.
		return errors.Is(err, errOrchNotFound) && b.launchFailed(t, "No thread found after restart. Check the agent before retrying.") == nil
	}
	if t.LeaseTill != 0 {
		t.LeaseTill = 0
		if b.put(t) != nil {
			return false
		}
		b.event(t.ID, "board", "recovered", t.ThreadID)
	}
	if activeStatus(th.Status) {
		return false
	}
	if t.StopTree {
		kids, err := orchMgr.store.Subtree(th.ID)
		changed := t.StopReadError != (err != nil)
		if changed {
			t.StopReadError = err != nil
			if b.put(t) != nil {
				return false
			}
			if err != nil {
				b.event(t.ID, "board", "stop-error", "Cannot check child threads. The board will retry before it confirms cancellation.")
			} else {
				b.event(t.ID, "board", "stop-check", "Child thread status is available again.")
			}
		}
		if err != nil {
			return changed
		}
		for _, k := range kids {
			if activeStatus(k.Status) {
				return changed
			}
		}
	}
	res := orchMgr.taskResults([]OThread{*th})
	return len(res) > 0 && b.settle(t, res[0]) == nil
}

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
	changed := false
	var reviewed []BTask
	var ready []string
	for i := range b.derive(ts) {
		t := &ts[i]
		if b.reconcile(t) {
			changed = true
			if t.Status == "review" {
				reviewed = append(reviewed, *t)
			}
		}
		if t.Status == "open" && !t.Blocked && t.Agent != "" {
			ready = append(ready, t.ID)
		}
	}
	b.mu.Unlock()
	for _, t := range reviewed {
		orchMgr.notify(notifyEvent{Kind: "task", Title: "Task to review: " + t.Title, Body: clipString(firstLine(t.Result), 300), URL: "/tasks?open=" + t.ID})
	}
	if paused, err := b.paused(); err != nil || paused {
		return changed
	}
	for _, id := range ready {
		if b.start(id, "board") == nil {
			changed = true
		}
	}
	return changed
}

func (b *boardStore) ownsThread(id string) bool {
	ts, err := b.all()
	if err != nil {
		return true
	}
	for _, task := range ts {
		if task.ThreadID == id {
			return true
		}
		for _, a := range task.Attempts {
			if a.ThreadID == id {
				return true
			}
		}
	}
	return false
}
