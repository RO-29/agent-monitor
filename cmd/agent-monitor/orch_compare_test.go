package main

import (
	"reflect"
	"testing"
)

func intp(n int) *int { return &n }

func TestCompareRunOfAggregates(t *testing.T) {
	th := &OThread{ID: "t1", Agent: "claude", Model: "opus", Status: "idle", Worktree: &OWorktree{Path: "/w", Branch: "am/x"}}
	runs := []ORun{{StartedAt: 1000, EndedAt: 4000}, {StartedAt: 5000}}
	items := []OItem{
		{Command: "go test ./...", ExitCode: intp(1)},
		{Command: "ls", ExitCode: intp(0)},
		{Command: "go test ./...", ExitCode: intp(0)},
	}
	files := []orchDiffFile{{Path: "a.go", Status: "M", Add: 3, Del: 1}, {Path: "b.go", Status: "A", Add: 10}}
	got := compareRunOf(th, runs, items, 1.25, files, 6000)
	if got.DurationMs != 4000 || got.Tests != "pass" || got.Cost != 1.25 || !got.Worktree || got.Branch != "am/x" {
		t.Fatalf("bad run: %+v", got)
	}
	if want := (orchCompareStat{Files: 2, Add: 13, Del: 1}); got.Stat != want {
		t.Fatalf("stat %+v want %+v", got.Stat, want)
	}
	if len(got.Files) != 2 || got.Files[1].Path != "b.go" {
		t.Fatalf("files %+v", got.Files)
	}
}

func TestCompareTestStatusUnknownAndFail(t *testing.T) {
	if s := testStatusOf([]OItem{{Command: "ls", ExitCode: intp(0)}, {Command: "go test", ExitCode: nil}}); s != "" {
		t.Fatalf("want unknown, got %q", s)
	}
	if s := testStatusOf([]OItem{{Command: "npm test", ExitCode: intp(2)}}); s != "fail" {
		t.Fatalf("want fail, got %q", s)
	}
}

func TestCompareGroupStoreKeepsOrder(t *testing.T) {
	s := newTestOrchStore(t)
	if err := s.addCompareGroup("g1", []string{"b", "a", "c"}); err != nil {
		t.Fatal(err)
	}
	ids, err := s.compareGroup("g1")
	if err != nil || !reflect.DeepEqual(ids, []string{"b", "a", "c"}) {
		t.Fatalf("ids %v err %v", ids, err)
	}
	if ids, _ := s.compareGroup("none"); len(ids) != 0 {
		t.Fatalf("unknown group returned %v", ids)
	}
}

func TestStartCompareRejectsRunCount(t *testing.T) {
	m := &OrchManager{}
	for _, n := range []int{0, 1, 5} {
		if _, _, err := m.StartCompare(orchCompareIn{Cwd: "/x", Prompt: "p", Runs: make([]orchCompareRunIn, n)}); err == nil {
			t.Fatalf("%d runs accepted", n)
		}
	}
}
