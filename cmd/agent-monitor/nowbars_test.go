package main

import (
	"reflect"
	"testing"
	"time"
)

// The Now bars from the derived record must equal the bars from the full trace.
func TestNowBarsFromDerivedMatchTrace(t *testing.T) {
	now := time.Now().UnixMilli()
	tr := synthTrace("claude:nowbars", now-2*3600_000, 400)
	tr.Spans[7].Err = true
	tr.Spans[8].Dur = 50 * 60_000
	from := now - nowWindowMs
	want := workBars(tr, "claude", from, now)
	d := deriveTrace("claude:nowbars", tr)
	t.Cleanup(func() { derivedCache.Lock(); delete(derivedCache.m, "claude:nowbars"); derivedCache.Unlock() })
	got := workBarsOf(d.work, "claude", from, now)
	if len(want) == 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("bars differ:\n got %v\nwant %v", got, want)
	}
}
