package main

import (
	"testing"
	"time"
)

func TestBudgetSpent(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	th := map[string]*OThread{
		"a": {ID: "a", Agent: "claude", Cwd: "/w/app"},
		"b": {ID: "b", Agent: "claude", Cwd: "/w/other"},
	}
	ms := func(d int) int64 { return now.AddDate(0, 0, d).UnixMilli() }
	runs := []ORun{
		{ThreadID: "a", StartedAt: ms(0), Usage: &OUsage{CostUSD: 2}},
		{ThreadID: "a", StartedAt: ms(-1), Usage: &OUsage{CostUSD: 3}},
		{ThreadID: "b", StartedAt: ms(0), Usage: &OUsage{CostUSD: 4}},
		{ThreadID: "a", StartedAt: ms(-40), Usage: &OUsage{CostUSD: 9}},
	}
	cases := []struct {
		b    Budget
		want float64
	}{
		{Budget{Scope: "day", By: "all"}, 6},
		{Budget{Scope: "day", By: "project", Match: "/w/app"}, 2},
		{Budget{Scope: "month", By: "agent", Match: "Claude"}, 9},
		{Budget{Scope: "day", By: "machine", Match: "box"}, 6},
		{Budget{Scope: "day", By: "machine", Match: "other"}, 0},
	}
	for i, c := range cases {
		if got := budgetSpent(c.b, th, runs, SpendSettings{}, "box", now); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

func TestBudgetAlertDedupe(t *testing.T) {
	s := newBudgetStore(t.TempDir())
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	var sent []string
	send := func(title, _ string) { sent = append(sent, title) }
	st := func(f float64) []budgetStatus {
		return []budgetStatus{{Budget: Budget{ID: "x", Scope: "day", By: "all", LimitUSD: 10, AlertAt: 0.8}, Spent: f * 10, Limit: 10, Fraction: f}}
	}
	s.check(st(0.5), now, send)
	s.check(st(0.85), now, send)
	s.check(st(0.9), now, send)
	s.check(st(1.2), now, send)
	s.check(st(1.5), now, send)
	if len(sent) != 2 {
		t.Fatalf("want 2 alerts, got %d", len(sent))
	}
	s2 := newBudgetStore(s.dir)
	s2.check(st(1.5), now, send)
	if len(sent) != 2 {
		t.Fatalf("restart re-alerted")
	}
	s2.check(st(0.9), now.AddDate(0, 0, 1), send)
	if len(sent) != 3 {
		t.Fatalf("new period should alert again")
	}
}

func TestBudgetValidate(t *testing.T) {
	b := Budget{Scope: "week", By: "project", LimitUSD: 5}
	if validateBudget(&b) == nil {
		t.Fatal("project without match must fail")
	}
	b = Budget{Scope: "week", By: "all", Match: "x", LimitUSD: 5}
	if err := validateBudget(&b); err != nil || b.Match != "" || b.AlertAt != 0.8 {
		t.Fatalf("got %+v %v", b, err)
	}
}
