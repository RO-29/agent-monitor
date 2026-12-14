package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWatchedItemsScheduledTaskOpensItsOwnTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake.jsonl")
	jsonl(t, path,
		cUser(1, "Fix the logger"),
		cAsst(2, "m1", "end_turn", map[string]any{"type": "text", "text": "The long answer."}),
		map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": tsAt(2)},
		map[string]any{"type": "system", "subtype": "scheduled_task_fire", "content": "Running scheduled task", "timestamp": tsAt(3)},
		claudeRec("user", 3, map[string]any{"role": "user", "content": "Ticket watch (silent unless something changed).\nMore detail."},
			map[string]any{"isMeta": true, "promptSource": "system", "wakeupSource": "schedule_wakeup"}),
		cAsst(4, "m2", "end_turn", map[string]any{"type": "text", "text": "No change on the ticket."}),
	)
	res, err := watchedItemsFor(claudeRef(path), -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Runs) != 2 {
		t.Fatalf("want 2 runs, got %d (%s)", len(res.Runs), kinds(res.Items))
	}
	if res.Runs[0].Index >= res.Runs[1].Index {
		t.Fatalf("wakeup run must have a higher turn index: %d vs %d", res.Runs[0].Index, res.Runs[1].Index)
	}
	byRun := map[string][]*OItem{}
	for _, it := range res.Items {
		byRun[it.RunID] = append(byRun[it.RunID], it)
	}
	first, second := byRun[res.Runs[0].ID], byRun[res.Runs[1].ID]
	if len(first) == 0 || first[len(first)-1].Text != "The long answer." {
		t.Fatalf("first run: %s", kinds(first))
	}
	if second[0].Kind != "user" || second[0].By != "schedule" || second[0].Text != "Scheduled task: Ticket watch (silent unless something changed)." {
		t.Fatalf("wake item: %+v", second[0])
	}
	if !strings.Contains(second[len(second)-1].Text, "No change") {
		t.Fatalf("second run: %s", kinds(second))
	}
}

func TestWatchedItemsManyWakeupsKeepTailAndIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "many-wake.jsonl")
	recs := []any{
		cUser(1, "Start monitor"),
		cAsst(2, "m0", "end_turn", map[string]any{"type": "text", "text": "Monitoring started."}),
	}
	nWake := watchedTailMax + 30
	for i := range nWake {
		sec := 10 + i*10
		recs = append(recs,
			claudeRec("user", sec, map[string]any{"role": "user", "content": fmt.Sprintf("Scheduled check %d\nbody", i+1)},
				map[string]any{"isMeta": true, "promptSource": "system", "wakeupSource": "schedule_wakeup"}),
			cAsst(sec+1, fmt.Sprintf("mw%d", i+1), "end_turn", map[string]any{"type": "text", "text": fmt.Sprintf("Check %d ok.", i+1)}),
		)
	}
	jsonl(t, path, recs...)
	ref := claudeRef(path)
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Runs) != watchedPageTurns || !res.More || res.Earlier == nil {
		t.Fatalf("want %d paged runs with more=true, got %d more=%v earlier=%v", watchedPageTurns, len(res.Runs), res.More, res.Earlier)
	}
	for i := 1; i < len(res.Runs); i++ {
		if res.Runs[i].Index <= res.Runs[i-1].Index {
			t.Fatalf("run indexes must strictly increase: run[%d]=%d run[%d]=%d", i-1, res.Runs[i-1].Index, i, res.Runs[i].Index)
		}
	}
	s := watchedSessionFor(ref)
	s.mu.Lock()
	tailBefore := s.tail
	indexStarts := len(s.ix.starts)
	s.mu.Unlock()
	if indexStarts != 1+nWake {
		t.Fatalf("want %d indexed starts, got %d", 1+nWake, indexStarts)
	}
	// An incremental poll with no new bytes must reuse s.tail instead of rebuilding it.
	inc, err := watchedItemsFor(ref, res.Cursor, -1)
	if err != nil || inc.Reset || len(inc.Items) != 0 || len(inc.Runs) != 0 {
		t.Fatalf("idle incremental poll: %+v %v", inc, err)
	}
	s.mu.Lock()
	tailAfterIdle := s.tail
	s.mu.Unlock()
	if tailAfterIdle != tailBefore {
		t.Fatal("idle incremental poll rebuilt s.tail")
	}
	// Appending one scheduled turn must advance s.tail in place and assign the next turn index.
	appendJSONL(t, path,
		claudeRec("user", 5000, map[string]any{"role": "user", "content": "Scheduled check final"},
			map[string]any{"isMeta": true, "promptSource": "system", "wakeupSource": "schedule_wakeup"}),
		cAsst(5001, "mfinal", "end_turn", map[string]any{"type": "text", "text": "Final ok."}),
	)
	inc2, err := watchedItemsFor(ref, res.Cursor, -1)
	if err != nil || inc2.Reset || len(inc2.Runs) != 1 {
		t.Fatalf("appended wakeup poll: %+v %v", inc2, err)
	}
	if inc2.Runs[0].Index <= res.Runs[len(res.Runs)-1].Index {
		t.Fatalf("appended run index %d did not advance past %d", inc2.Runs[0].Index, res.Runs[len(res.Runs)-1].Index)
	}
	s.mu.Lock()
	tailAfterAppend := s.tail
	s.mu.Unlock()
	if tailAfterAppend != tailBefore {
		t.Fatal("appended wakeup rebuilt s.tail")
	}
	// Paging backwards must serve older scheduled turns.
	older, err := watchedItemsFor(ref, -1, *res.Earlier)
	if err != nil || len(older.Runs) != watchedPageTurns {
		t.Fatalf("before page: runs=%d err=%v", len(older.Runs), err)
	}
	// Idle eviction past watchedIdleTTL drops s.tail while preserving s.ix until watchedIndexTTL.
	if evictIdleWatched(time.Now().Add(watchedIdleTTL+time.Minute)) == 0 {
		t.Fatal("expected tail eviction past watchedIdleTTL")
	}
	s.mu.Lock()
	if s.tail != nil || s.ix == nil || len(s.ix.starts) != 2+nWake {
		t.Fatalf("want tail=nil and preserved ix, got tail=%v starts=%d", s.tail, len(s.ix.starts))
	}
	s.mu.Unlock()
	if evictIdleWatched(time.Now().Add(watchedIndexTTL+time.Minute)) == 0 {
		t.Fatal("expected full eviction past watchedIndexTTL")
	}
}

func TestSubagentStatsIncremental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-sub1.jsonl")
	jsonl(t, path,
		cUser(10, "Investigate logs"),
		map[string]any{
			"type":      "assistant",
			"timestamp": tsAt(12),
			"message": map[string]any{
				"id": "m1", "role": "assistant", "model": "claude-sonnet-4-6",
				"content": []any{map[string]any{"type": "tool_use", "id": "tu1", "name": "Agent", "input": map[string]any{"description": "child", "prompt": "check child"}}},
				"usage":   map[string]any{"input_tokens": 100, "output_tokens": 20, "cache_read_input_tokens": 500},
			},
		},
		cResult(13, "tu1", "done", false),
	)
	st1 := subagentStatsFor(path)
	if st1 == nil || st1.tok.Input != 100 || st1.tok.Output != 20 || st1.tok.CacheRead != 500 || st1.model != "claude-sonnet-4-6" || len(st1.calls) != 1 {
		t.Fatalf("initial subagent stats: %+v", st1)
	}
	if st1.firstTs != parseTimestamp(tsAt(10)) || st1.lastTs != parseTimestamp(tsAt(13)) {
		t.Fatalf("timestamps: first=%d last=%d", st1.firstTs, st1.lastTs)
	}
	appendJSONL(t, path,
		map[string]any{
			"type":      "assistant",
			"timestamp": tsAt(20),
			"message": map[string]any{
				"id": "m2", "role": "assistant", "model": "claude-sonnet-4-6",
				"content": []any{map[string]any{"type": "text", "text": "All clear."}},
				"usage":   map[string]any{"input_tokens": 50, "output_tokens": 30},
			},
		},
	)
	st2 := subagentStatsFor(path)
	if st2 == nil || st2.tok.Input != 150 || st2.tok.Output != 50 || st2.tok.CacheRead != 500 || st2.lastTs != parseTimestamp(tsAt(20)) || len(st2.calls) != 1 {
		t.Fatalf("updated subagent stats: %+v", st2)
	}
}
