package main

import "testing"

func TestBoardClaimLeaseAndDependencies(t *testing.T) {
	b, err := openBoard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := int64(1_000_000)
	b.now = func() int64 { return now }
	fix, err := b.create(boardCreateIn{Title: "fix bug", Labels: []string{"Kind=Bug", "kind=bug"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fix.Labels) != 1 || fix.Labels[0] != "kind=bug" {
		t.Fatalf("labels: %v", fix.Labels)
	}
	review, err := b.create(boardCreateIn{Title: "review fix", After: []string{fix.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.create(boardCreateIn{Title: "x", After: []string{"tk_none"}}); err == nil {
		t.Fatal("unknown dependency accepted")
	}
	if _, err := b.act(review.ID, "claim", "agent-b", "", 0); err == nil {
		t.Fatal("blocked task was claimed")
	}
	got, err := b.claimNext("agent-a", []string{"kind=bug"}, 60_000)
	if err != nil || got == nil || got.ID != fix.ID {
		t.Fatalf("claimNext: %v %v", got, err)
	}
	if got, _ := b.claimNext("agent-b", []string{"kind=bug"}, 0); got != nil {
		t.Fatalf("second claim got %s", got.ID)
	}
	if _, err := b.act(fix.ID, "complete", "agent-b", "done", 0); err == nil {
		t.Fatal("a non-holder completed the task")
	}
	// The lease ends: the task opens again and another agent takes it.
	now += 61_000
	if got, _ := b.claimNext("agent-b", nil, 0); got == nil || got.ID != fix.ID {
		t.Fatalf("expired claim not reopened: %v", got)
	}
	if _, err := b.act(fix.ID, "complete", "agent-b", "PR #1", 0); err != nil {
		t.Fatal(err)
	}
	ts, _ := b.list()
	for _, x := range ts {
		if x.ID == review.ID && x.Blocked {
			t.Fatal("review still blocked after fix completed")
		}
	}
	ev := b.events(fix.ID)
	kinds := []string{}
	for _, e := range ev {
		kinds = append(kinds, e.Kind)
	}
	want := []string{"created", "claimed", "expired", "claimed", "completed"}
	if len(kinds) != len(want) {
		t.Fatalf("events %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events %v, want %v", kinds, want)
		}
	}
}

func TestBoardAgentTaskNeedsFolder(t *testing.T) {
	b, err := openBoard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.create(boardCreateIn{Title: "auto", Agent: "claude"}); err == nil {
		t.Fatal("agent task with no cwd accepted")
	}
	tk, err := b.create(boardCreateIn{Title: "auto", Agent: "claude", Cwd: "/tmp/x"})
	if err != nil {
		t.Fatal(err)
	}
	// Agent tasks are started by the daemon, never handed out by claimNext.
	if got, _ := b.claimNext("a", nil, 0); got != nil {
		t.Fatalf("claimNext gave agent task %s", tk.ID)
	}
}

func TestBoardEdit(t *testing.T) {
	b, err := openBoard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := b.create(boardCreateIn{Title: "a"})
	c, _ := b.create(boardCreateIn{Title: "c"})
	title, labels, after := "  new title ", []string{"UI"}, []string{a.ID}
	got, err := b.edit(c.ID, "you", boardEdit{Title: &title, Labels: &labels, After: &after})
	if err != nil || got.Title != "new title" || got.Labels[0] != "ui" || got.After[0] != a.ID {
		t.Fatalf("edit = %+v, %v", got, err)
	}
	self := []string{c.ID}
	if _, err := b.edit(c.ID, "you", boardEdit{After: &self}); err == nil {
		t.Fatal("a task could wait for itself")
	}
	empty := " "
	if _, err := b.edit(c.ID, "you", boardEdit{Title: &empty}); err == nil {
		t.Fatal("an empty title was accepted")
	}
}
