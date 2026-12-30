package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runtimeBoard(t *testing.T, dir string) *boardStore {
	t.Helper()
	b, err := openBoard(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.db.Close() })
	return b
}

func runtimeTask(t *testing.T, b *boardStore, cwd string, after ...string) *BTask {
	t.Helper()
	task, err := b.create(boardCreateIn{Title: "work", Cwd: cwd, After: after})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestBoardReservationRace(t *testing.T) {
	b := runtimeBoard(t, t.TempDir())
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		task := runtimeTask(t, b, t.TempDir())
		go func() { _, err := b.reserve(task.ID); errs <- err }()
	}
	n := 0
	for i := 0; i < 4; i++ {
		if <-errs == nil {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("reserved %d launches", n)
	}
}

func TestBoardPauseDependenciesAndWorktree(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	b := runtimeBoard(t, dir)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	a := runtimeTask(t, b, root)
	x := runtimeTask(t, b, sub)
	y := runtimeTask(t, b, t.TempDir(), a.ID)
	z := runtimeTask(t, b, t.TempDir(), y.ID)
	for _, dep := range []string{y.ID, z.ID} {
		after := []string{dep}
		if _, err := b.edit(a.ID, "you", boardEdit{After: &after}); err == nil || !strings.Contains(err.Error(), dep) {
			t.Fatalf("cycle through %s: %v", dep, err)
		}
	}
	if err := b.pause(true); err != nil {
		t.Fatal(err)
	}
	b.db.Close()
	b = runtimeBoard(t, dir)
	if _, err := b.reserve(a.ID); err == nil {
		t.Fatal("pause lost on restart")
	}
	if err := b.pause(false); err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserve(y.ID); err == nil {
		t.Fatal("blocked start")
	}
	if _, err := b.reserve(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserve(x.ID); err == nil {
		t.Fatal("second writer in same worktree")
	}
}

func TestBoardRestartAndStop(t *testing.T) {
	previous := orchMgr
	orchMgr = &OrchManager{store: newTestOrchStore(t)}
	defer func() { orchMgr = previous }()
	dir := t.TempDir()
	b := runtimeBoard(t, dir)
	a := runtimeTask(t, b, t.TempDir())
	x := runtimeTask(t, b, t.TempDir())
	first, err := b.reserve(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := b.reserve(x.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, x.ID} {
		if task, err := b.act(id, "cancel", "you", "", 0); err != nil || !task.Stopping {
			t.Fatalf("cancel: %v %v", task, err)
		}
		if _, err := b.act(id, "reopen", "you", "", 0); err == nil {
			t.Fatal("reopened during launch")
		}
	}
	th := &OThread{ID: first.ThreadID, Kind: "driven", Agent: "codex", Status: "running"}
	putTestThread(t, orchMgr.store, th)
	b.db.Close()
	b = runtimeBoard(t, dir)
	b.now = func() int64 { return second.LeaseTill - 60_000 }
	b.tick()
	got, err := b.get(a.ID)
	if err != nil || !got.Stopping || got.ThreadID != th.ID || got.Status != "claimed" {
		t.Fatalf("lost running thread: %+v %v", got, err)
	}
	got, err = b.get(x.ID)
	if err != nil || got.Status != "cancelled" {
		t.Fatalf("lost cancellation before thread creation: %+v %v", got, err)
	}
	th.Status = "idle"
	putTestThread(t, orchMgr.store, th)
	b.tick()
	got, err = b.get(a.ID)
	if err != nil || got.Stopping || got.Status != "cancelled" {
		t.Fatalf("stop not confirmed: %+v %v", got, err)
	}
}

func TestBoardReviewUsesCurrentAttempt(t *testing.T) {
	b := runtimeBoard(t, t.TempDir())
	a, err := b.create(boardCreateIn{Title: "verify", RequireReview: true, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dep := runtimeTask(t, b, t.TempDir(), a.ID)
	if _, err := b.act(a.ID, "claim", "agent", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.act(a.ID, "fail", "agent", "old", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.act(a.ID, "reopen", "you", "", 0); err != nil {
		t.Fatal(err)
	}
	task, err := b.reserve(a.ID)
	if err != nil || task.Result != "" {
		t.Fatalf("stale result %v %v", task, err)
	}
	if err := b.settle(task, orchTaskResult{Result: "current", Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if len(task.Attempts) != 2 || task.Attempts[0].Result != "old" || task.Result != "current" || task.Status != "review" {
		t.Fatal(task)
	}
	if _, err := b.act(a.ID, "complete", task.Claimer, "", 0); err == nil {
		t.Fatal("agent accepted own result")
	}
	if _, err := b.reserve(dep.ID); err == nil {
		t.Fatal("started before review")
	}
	if _, err := b.act(a.ID, "complete", "you", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := b.reserve(dep.ID); err != nil {
		t.Fatal(err)
	}
}

func TestBoardDetailAndManualCompletion(t *testing.T) {
	b := runtimeBoard(t, t.TempDir())
	now := int64(1000)
	b.now = func() int64 { return now }
	task := runtimeTask(t, b, t.TempDir())
	dep := runtimeTask(t, b, t.TempDir(), task.ID)
	if _, err := b.act(task.ID, "claim", "you", "", 500); err != nil {
		t.Fatal(err)
	}
	now += 501
	if got, err := b.detail(task.ID); err != nil || got.Status != "open" || got.Claimer != "" {
		t.Fatalf("expired detail: %+v %v", got, err)
	}
	if got, err := b.detail(dep.ID); err != nil || !got.Blocked {
		t.Fatalf("missing dependency: %+v %v", got, err)
	}
	if _, err := b.act(task.ID, "claim", "you", "", 0); err != nil {
		t.Fatal(err)
	}
	if got, err := b.act(task.ID, "complete", "you", "", 0); err != nil || got.Status != "done" {
		t.Fatalf("manual completion: %+v %v", got, err)
	}
	if got, err := b.detail(dep.ID); err != nil || got.Blocked {
		t.Fatalf("stale dependency: %+v %v", got, err)
	}
}

func TestBoardInterruptedReservation(t *testing.T) {
	previous := orchMgr
	orchMgr = &OrchManager{store: newTestOrchStore(t)}
	defer func() { orchMgr = previous }()
	dir := t.TempDir()
	b := runtimeBoard(t, dir)
	task := runtimeTask(t, b, t.TempDir())
	r, err := b.reserve(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.tick() {
		t.Fatal("interrupted live launch")
	}
	b.db.Close()
	b = runtimeBoard(t, dir)
	b.now = func() int64 { return r.LeaseTill - 60_000 }
	b.tick()
	if got, err := b.get(task.ID); err != nil || got.Status != "failed" || got.LeaseTill != 0 {
		t.Fatalf("orphaned reservation: %+v %v", got, err)
	}
}

func TestBoardStopWaitsForReadableChild(t *testing.T) {
	previous := orchMgr
	orchMgr = &OrchManager{store: newTestOrchStore(t)}
	defer func() { orchMgr = previous }()
	b := runtimeBoard(t, t.TempDir())
	task := runtimeTask(t, b, t.TempDir())
	r, err := b.reserve(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.act(task.ID, "cancel-tree", "you", "", 0); err != nil {
		t.Fatal(err)
	}
	delete(b.launching, r.ThreadID)
	putTestThread(t, orchMgr.store, &OThread{ID: r.ThreadID, Kind: "driven", Agent: "codex", Status: "idle"})
	child := &OThread{ID: "child", ParentID: r.ThreadID, Kind: "driven", Agent: "codex", Status: "running"}
	putTestThread(t, orchMgr.store, child)
	if _, err := orchMgr.store.db.Exec("UPDATE threads SET json='{}' WHERE id=?", child.ID); err != nil {
		t.Fatal(err)
	}
	b.tick()
	b.tick()
	got, err := b.get(task.ID)
	if err != nil || !got.Stopping || !got.StopReadError {
		t.Fatalf("unreadable child: %+v %v", got, err)
	}
	count := 0
	for _, e := range b.events(task.ID) {
		if e.Kind == "stop-error" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d stop errors", count)
	}
	putTestThread(t, orchMgr.store, child)
	b.tick()
	if got, err := b.get(task.ID); err != nil || !got.Stopping || got.StopReadError {
		t.Fatalf("running child: %+v %v", got, err)
	}
	child.Status = "idle"
	putTestThread(t, orchMgr.store, child)
	b.tick()
	if got, err := b.get(task.ID); err != nil || got.Status != "cancelled" || got.Stopping {
		t.Fatalf("idle child: %+v %v", got, err)
	}
}
