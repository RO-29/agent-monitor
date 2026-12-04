package main

import (
	"testing"
	"time"
)

func TestSessionGrant(t *testing.T) {
	now := time.Now()
	setSessionGrant("codex", "s1", 10, now)
	if sessionGrantUntil("codex", "s1", now.UnixMilli()) == 0 {
		t.Fatal("window should be open")
	}
	if sessionGrantUntil("claude", "s1", now.UnixMilli()) != 0 || sessionGrantUntil("codex", "s2", now.UnixMilli()) != 0 {
		t.Fatal("window must not cover another agent or session")
	}
	if sessionGrantUntil("codex", "s1", now.Add(11*time.Minute).UnixMilli()) != 0 {
		t.Fatal("window should end")
	}
	setSessionGrant("codex", "s1", 10, now)
	setSessionGrant("codex", "s1", 0, now)
	if sessionGrantUntil("codex", "s1", now.UnixMilli()) != 0 {
		t.Fatal("0 minutes should close the window")
	}
	for _, c := range []struct {
		a    Approval
		want bool
	}{
		{Approval{Kind: "permission", Risk: "medium"}, true},
		{Approval{Kind: "permission", Risk: "high"}, false},
		{Approval{Kind: "question", Risk: "low"}, false},
		{Approval{Kind: "permission", Risk: "low", noAutoAllow: true}, false},
	} {
		if grantCovers(&c.a) != c.want {
			t.Errorf("grantCovers(%+v) = %v", c.a, !c.want)
		}
	}
}
