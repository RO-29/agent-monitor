package main

import (
	"slices"
	"testing"
	"time"
)

func TestViewedIDsSkipsDrivenAndExpired(t *testing.T) {
	now := time.Now()
	t.Cleanup(func() {
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	setViewing("tab-a", []string{"claude:aaa", "ot_123", "claude:aaa"}, now)
	setViewing("tab-b", []string{"codex:bbb"}, now.Add(-time.Minute))
	got := viewedIDs(now)
	if !slices.Equal(got, []string{"claude:aaa"}) {
		t.Fatalf("viewedIDs = %v", got)
	}
	viewing.Lock()
	_, kept := viewing.by["tab-b"]
	viewing.Unlock()
	if kept {
		t.Fatal("an expired report was kept")
	}
}
