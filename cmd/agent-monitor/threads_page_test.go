package main

import (
	"net/url"
	"strconv"
	"testing"
)

const pageNow = int64(2_000_000_000_000)

func pageFixture() map[string]any {
	day := int64(86_400_000)
	mk := func(id string, ageDays int64) ThreadV3 {
		return ThreadV3{Thread: Thread{ID: id, LastAt: pageNow - ageDays*day, State: StateCompleted}}
	}
	pinned, need, run := mk("pinned", 90), mk("need", 80), mk("run", 70)
	pinned.Mark = &threadMark{Pinned: true}
	need.Phase = phaseNeedsYou
	run.State = StateRunning
	open := mk("drv-open", 60)
	open.Kind, open.Group = "driven", "working"
	shut := mk("drv-shut", 60)
	shut.Kind, shut.Group = "driven", "settled"
	th := []ThreadV3{mk("new", 1), mk("mid", 31), mk("old", 40), mk("older", 50), pinned, need, run, open, shut}
	return map[string]any{"threads": th, "threadOf": map[string]string{"s-new": "new", "s-old": "old"},
		"stacks": []Stack{{ID: "k1", Parent: "new"}, {ID: "k2", Parent: "old"}}}
}

func pageIDs(res map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, t := range res["threads"].([]ThreadV3) {
		out[t.ID] = true
	}
	return out
}

func TestPageThreadsDays(t *testing.T) {
	res := pageThreads(pageFixture(), url.Values{"days": {"30"}}, pageNow)
	got := pageIDs(res)
	for _, id := range []string{"new", "pinned", "need", "run", "drv-open"} {
		if !got[id] {
			t.Fatalf("%s missing from %v", id, got)
		}
	}
	for _, id := range []string{"mid", "old", "older", "drv-shut"} {
		if got[id] {
			t.Fatalf("%s should be left out", id)
		}
	}
	if res["older"].(int) != 4 || res["cutoff"].(int64) != pageNow-30*86_400_000 {
		t.Fatalf("older %v cutoff %v", res["older"], res["cutoff"])
	}
	if of := res["threadOf"].(map[string]string); len(of) != 1 || of["s-new"] != "new" {
		t.Fatalf("threadOf %v", of)
	}
	if st := res["stacks"].([]Stack); len(st) != 1 || st[0].ID != "k1" {
		t.Fatalf("stacks %v", st)
	}
}

func TestPageThreadsBefore(t *testing.T) {
	cut := pageNow - 30*86_400_000
	q := url.Values{"before": {strconv.FormatInt(cut, 10)}, "limit": {"2"}}
	res := pageThreads(pageFixture(), q, pageNow)
	th := res["threads"].([]ThreadV3)
	if len(th) != 2 || th[0].ID != "mid" || th[1].ID != "old" {
		t.Fatalf("page 1 %v", pageIDs(res))
	}
	if res["older"].(int) != 6 {
		t.Fatalf("older %v", res["older"])
	}
	if st := res["stacks"].([]Stack); len(st) != 1 || st[0].ID != "k2" {
		t.Fatalf("stacks %v", st)
	}
	q.Set("before", strconv.FormatInt(th[1].LastAt, 10))
	q.Set("limit", "500")
	res = pageThreads(pageFixture(), q, pageNow)
	if len(res["threads"].([]ThreadV3)) != 6 || res["older"].(int) != 0 {
		t.Fatalf("page 2 %v older %v", pageIDs(res), res["older"])
	}
}

func TestPageThreadsUnchanged(t *testing.T) {
	out := pageThreads(pageFixture(), url.Values{}, pageNow)
	if _, ok := out["older"]; ok || len(out["threads"].([]ThreadV3)) != 9 {
		t.Fatalf("plain request changed: %v", out)
	}
}
