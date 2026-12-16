package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestChainRefFastPathAndCache(t *testing.T) {
	t.Cleanup(func() {
		chainRefCache.mu.Lock()
		clear(chainRefCache.m)
		chainRefCache.mu.Unlock()
	})
	refRegex := func(s *Session) string {
		hay := s.FirstMessage
		if hay == "" {
			hay = s.Title
		}
		if m := reHandoff.FindStringSubmatch(hay); m != nil {
			return strings.ToLower(m[1])
		}
		return ""
	}
	longPrefix := strings.Repeat("x", 80) + " "
	cases := []*Session{
		{ID: "c1", FirstMessage: "Continue from handoff_session_plan/RESUME_PROMPT.md please"},
		{ID: "c2", FirstMessage: "Source of truth: E2E_QA_PROMPT.MD"},
		{ID: "c3", FirstMessage: "Read my-brief-v2.Md before editing"},
		{ID: "c4", FirstMessage: "plain prompt without any markdown path"},
		{ID: "c5", FirstMessage: "Read README.md and notes.txt"},
		{ID: "c6", FirstMessage: ".md"},
		{ID: "c7", Title: "Follow auth_handoff_01.md"},
		{ID: "c8", FirstMessage: longPrefix + "follow WAVE2_PLAN.md next"},
		{ID: "", FirstMessage: "anonymous RESUME_01.md"},
	}
	for _, s := range cases {
		want := refRegex(s)
		if got := chainRef(s); got != want {
			t.Errorf("chainRef(%q) = %q, want %q", s.ID, got, want)
		}
		// Second call hits the cache and must return the same value.
		if got := chainRef(s); got != want {
			t.Errorf("cached chainRef(%q) = %q, want %q", s.ID, got, want)
		}
	}

	// Changing FirstMessage past the 64-byte head at the same length must invalidate the cache.
	s := &Session{ID: "c-mut", FirstMessage: longPrefix + "follow PLAN_A.md now"}
	if got := chainRef(s); got != "plan_a.md" {
		t.Fatalf("first ref = %q, want plan_a.md", got)
	}
	s.FirstMessage = longPrefix + "follow PLAN_B.md now"
	if got := chainRef(s); got != "plan_b.md" {
		t.Fatalf("after tail edit = %q, want plan_b.md", got)
	}

	// Changing Title when FirstMessage is empty must invalidate the cache.
	s2 := &Session{ID: "c-title", Title: "no handoff yet"}
	if got := chainRef(s2); got != "" {
		t.Fatalf("initial title ref = %q, want empty", got)
	}
	s2.Title = "Use BRIEF_V3.md"
	if got := chainRef(s2); got != "brief_v3.md" {
		t.Fatalf("updated title ref = %q, want brief_v3.md", got)
	}
}

func TestThreadOnScreenFastPathAndRefreshThrottle(t *testing.T) {
	prevStore := store
	store = NewStore()
	resetCache := func() {
		searchCache.mu.Lock()
		searchCache.storePtr = nil
		searchCache.threadOf = nil
		searchCache.members = nil
		searchCache.linkageSeq = 0
		searchCache.builds = 0
		searchCache.mu.Unlock()
	}
	viewing.Lock()
	clear(viewing.by)
	viewing.Unlock()
	resetCache()
	t.Cleanup(func() {
		store = prevStore
		viewing.Lock()
		clear(viewing.by)
		viewing.Unlock()
		resetCache()
		chainRefCache.mu.Lock()
		clear(chainRefCache.m)
		chainRefCache.mu.Unlock()
	})

	now := time.Now()
	ms := now.UnixMilli()
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "root", Cwd: "/work/a", HasCwd: true, FirstMessage: "Read WAVE2_PLAN.md", HasFirst: true, StartedAtOverride: ms - 20_000, LastActivityAtOverride: ms - 10_000})
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "child", Cwd: "/work/a", HasCwd: true, FirstMessage: "Continue WAVE2_PLAN.md", HasFirst: true, StartedAtOverride: ms - 5_000, LastActivityAtOverride: ms})

	cacheBuilds := func() uint64 {
		searchCache.mu.Lock()
		defer searchCache.mu.Unlock()
		return searchCache.builds
	}

	// Empty viewing map returns false without building searchCache.
	if threadOnScreen("claude:child", now) {
		t.Fatal("empty viewing should return false")
	}
	if cacheBuilds() != 0 {
		t.Fatalf("empty viewing must not rebuild searchCache: builds=%d", cacheBuilds())
	}

	// Direct session match returns true without building searchCache.
	setViewing("tab-1", []string{"claude:child"}, now)
	if !threadOnScreen("claude:child", now) {
		t.Fatal("direct session match should return true")
	}
	if cacheBuilds() != 0 {
		t.Fatalf("direct viewing match must not rebuild searchCache: builds=%d", cacheBuilds())
	}

	// Viewing the thread root matches a child session via cachedThreadOf.
	setViewing("tab-1", []string{"claude:root"}, now)
	if !threadOnScreen("claude:child", now) {
		t.Fatal("viewing thread root should match child session")
	}
	if cacheBuilds() != 1 {
		t.Fatalf("thread root lookup builds = %d, want 1", cacheBuilds())
	}

	// Heartbeat, Touch, and state updates bump store.Seq without moving LinkageSeq or rebuilding searchCache.
	linkBefore := store.LinkageSeq()
	seqBefore := store.Seq()
	store.Touch("claude:child")
	store.SetState(ToolClaude, "child", StateIdle, "paused")
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "child", LastActivityAtOverride: ms + 1_000, EventKind: "PreToolUse", EventText: "Read"})
	if store.Seq() <= seqBefore {
		t.Fatal("expected heartbeat/state updates to advance store.Seq")
	}
	if store.LinkageSeq() != linkBefore {
		t.Fatalf("heartbeat/state updates moved LinkageSeq: %d -> %d", linkBefore, store.LinkageSeq())
	}
	if !threadOnScreen("claude:child", now) {
		t.Fatal("child should still match root after heartbeat")
	}
	_ = cachedThreadOf()
	if cacheBuilds() != 1 {
		t.Fatalf("searchCache rebuilt on heartbeat/state updates: builds=%d, want 1", cacheBuilds())
	}

	// Changing FirstMessage invalidates searchCache immediately with zero staleness window.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "child", FirstMessage: "Unrelated work", HasFirst: true})
	if threadOnScreen("claude:child", now) {
		t.Fatal("child should detach immediately after FirstMessage change")
	}
	if cacheBuilds() != 2 {
		t.Fatalf("FirstMessage change did not rebuild immediately: builds=%d, want 2", cacheBuilds())
	}

	// Adding a session and changing Title (via Upsert and SetTitle) each rebuild immediately.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "title-only", Cwd: "/work/a", HasCwd: true, Title: "no handoff", HasTitle: true, StartedAtOverride: ms - 1_000, LastActivityAtOverride: ms})
	if threadOnScreen("claude:title-only", now) {
		t.Fatal("title-only session should not match root yet")
	}
	if cacheBuilds() != 3 {
		t.Fatalf("session add did not rebuild immediately: builds=%d, want 3", cacheBuilds())
	}
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "title-only", Title: "Follow WAVE2_PLAN.md", HasTitle: true})
	if !threadOnScreen("claude:title-only", now) {
		t.Fatal("Title update via Upsert should link session immediately")
	}
	if cacheBuilds() != 4 {
		t.Fatalf("Title Upsert did not rebuild immediately: builds=%d, want 4", cacheBuilds())
	}
	if _, err := store.SetTitle("claude:title-only", "Plain title"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	if threadOnScreen("claude:title-only", now) {
		t.Fatal("SetTitle should detach session immediately")
	}
	if cacheBuilds() != 5 {
		t.Fatalf("SetTitle did not rebuild immediately: builds=%d, want 5", cacheBuilds())
	}

	// Changing Cwd detaches immediately.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "child", FirstMessage: "Continue WAVE2_PLAN.md", HasFirst: true})
	if !threadOnScreen("claude:child", now) {
		t.Fatal("child should re-link after restoring FirstMessage")
	}
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "child", Cwd: "/work/b", HasCwd: true})
	if threadOnScreen("claude:child", now) {
		t.Fatal("Cwd change should detach child immediately")
	}

	// Removing a session invalidates searchCache immediately.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "extra", Cwd: "/work/b", HasCwd: true, StartedAtOverride: ms, LastActivityAtOverride: ms})
	if got := cachedThreadOf(); got["claude:extra"] != "claude:extra" {
		t.Fatalf("new session missing after add: %v", got)
	}
	store.Remove(ToolClaude, "extra")
	if got := cachedThreadOf(); got["claude:extra"] != "" {
		t.Fatalf("removed session still in searchCache: %v", got)
	}
	if m := threadMembers("claude:root"); len(m) != 1 || m[0] != "claude:root" {
		t.Fatalf("threadMembers = %v, want [claude:root]", m)
	}
}

func TestEvictIdleTraces15MinTTLAndLiveSessions(t *testing.T) {
	if traceIdleTTL != 15*time.Minute {
		t.Fatalf("traceIdleTTL = %v, want 15m", traceIdleTTL)
	}
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()
	t.Cleanup(func() {
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "11111111-2222-3333-4444-555555555555.jsonl")
	writeLines(t, path,
		`{"type":"user","timestamp":"2026-11-10T10:00:00Z","sessionId":"11111111-2222-3333-4444-555555555555","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","timestamp":"2026-11-10T10:00:01Z","sessionId":"11111111-2222-3333-4444-555555555555","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"hi"}]}}`,
	)
	sess := &Session{ID: "claude:wave2-ttl", Tool: ToolClaude, SessionID: "wave2-ttl", Cwd: dir, TranscriptPath: path}
	t.Cleanup(func() { dropTrace(sess.ID) })

	hasParser := func() bool {
		claudeParsers.mu.Lock()
		defer claudeParsers.mu.Unlock()
		return claudeParsers.m[sess.ID] != nil
	}

	if buildTrace(sess) == nil {
		t.Fatal("buildTrace returned nil")
	}
	now := time.Now()
	// Within 15m TTL: both trace and parser stay.
	evictIdleTraces(now.Add(10 * time.Minute))
	if peekTrace(sess.ID) == nil || !hasParser() {
		t.Fatal("trace or parser evicted before 15m TTL")
	}
	// Past 15m with no active store session or live pane: both evict.
	evictIdleTraces(now.Add(16 * time.Minute))
	if peekTrace(sess.ID) != nil || hasParser() {
		t.Fatal("idle trace or parser not evicted after 15m TTL")
	}

	// Recent store LastActivityAt keeps parser alive past its own lastUse TTL.
	if buildTrace(sess) == nil {
		t.Fatal("second buildTrace returned nil")
	}
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "wave2-ttl", Cwd: dir, HasCwd: true, LastActivityAtOverride: now.Add(10 * time.Minute).UnixMilli()})
	evictIdleTraces(now.Add(16 * time.Minute))
	if !hasParser() {
		t.Fatal("parser with recent LastActivityAt was evicted")
	}
	evictIdleTraces(now.Add(26 * time.Minute))
	if hasParser() {
		t.Fatal("parser stayed after LastActivityAt aged past 15m")
	}

	// Live pane keeps parser alive even past 15m inactivity, and evicts once forgotten.
	if buildTrace(sess) == nil {
		t.Fatal("third buildTrace returned nil")
	}
	paneRegistry.Register(&PaneRegistration{AgentID: sess.ID, Tool: ToolClaude, SessionID: "wave2-ttl", PaneID: "%42", Pid: os.Getpid(), Source: "hook"})
	evictIdleTraces(now.Add(30 * time.Minute))
	if !hasParser() {
		t.Fatal("parser with live pane was evicted")
	}
	paneRegistry.Forget(sess.ID)
	evictIdleTraces(now.Add(30 * time.Minute))
	if hasParser() {
		t.Fatal("parser stayed after live pane was removed")
	}

	// Active host in hostRegistry keeps parser alive past 15m inactivity, and evicts once removed.
	if buildTrace(sess) == nil {
		t.Fatal("fourth buildTrace returned nil")
	}
	hostRegistry = NewHostRegistry(filepath.Join(t.TempDir(), "hosts.json"))
	hostRegistry.mu.Lock()
	hostRegistry.hosts["h1"] = &HostInfo{HostID: "h1", Pid: os.Getpid(), SessionID: "wave2-ttl", LastSeenAt: now.UnixMilli()}
	hostRegistry.mu.Unlock()
	evictIdleTraces(now.Add(30 * time.Minute))
	if !hasParser() {
		t.Fatal("parser with active host was evicted")
	}
	hostRegistry.Remove("h1")
	evictIdleTraces(now.Add(30 * time.Minute))
	if hasParser() {
		t.Fatal("parser stayed after host was removed")
	}
}

func TestRefreshSummarySkipsFreshTraceSummaries(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	db, err := OpenSessionDB()
	if err != nil {
		t.Fatal(err)
	}
	initTraceTables(db)
	t.Cleanup(func() {
		initTraceTables(nil)
		_ = db.Close()
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "22222222-3333-4444-5555-666666666666.jsonl")
	writeLines(t, path,
		`{"type":"user","timestamp":"2026-11-10T10:00:00Z","sessionId":"22222222-3333-4444-5555-666666666666","message":{"role":"user","content":"check summary cache"}}`,
		`{"type":"assistant","timestamp":"2026-11-10T10:00:01Z","sessionId":"22222222-3333-4444-5555-666666666666","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"done"}]}}`,
	)
	sess := &Session{ID: "claude:wave2-sum", Tool: ToolClaude, SessionID: "wave2-sum", Cwd: dir, TranscriptPath: path}
	t.Cleanup(func() {
		traceCache.mu.Lock()
		delete(traceCache.m, sess.ID)
		traceCache.mu.Unlock()
		claudeParsers.mu.Lock()
		delete(claudeParsers.m, sess.ID)
		claudeParsers.mu.Unlock()
		derivedCache.Lock()
		delete(derivedCache.m, sess.ID)
		derivedCache.Unlock()
		summaryCache.mu.Lock()
		delete(summaryCache.m, sess.ID)
		summaryCache.mu.Unlock()
	})

	// Initial refresh computes summary and stores (size, mtime) in trace_summaries.
	refreshSummary(sess)
	dropTrace(sess.ID)

	// Simulate restart: drop in-memory summaryCache entry while trace_summaries row remains in SQLite.
	summaryCache.mu.Lock()
	delete(summaryCache.m, sess.ID)
	summaryCache.mu.Unlock()

	refreshSummary(sess)
	claudeParsers.mu.Lock()
	reparsed := claudeParsers.m[sess.ID] != nil
	claudeParsers.mu.Unlock()
	if reparsed || peekTrace(sess.ID) != nil {
		t.Fatal("refreshSummary re-parsed transcript despite matching trace_summaries (size, mtime)")
	}
	if sum := cachedSummary(sess); sum == nil || sum.Spans == 0 {
		t.Fatalf("expected hydrated summary from trace_summaries, got %+v", sum)
	}
}

func TestIndexCursorAppendOnlyAndShrinkFallback(t *testing.T) {
	prev := store
	store = NewStore()
	t.Cleanup(func() { store = prev })

	dir := filepath.Join(t.TempDir(), "agent-transcripts", "cur1")
	path := filepath.Join(dir, "cur1.jsonl")
	turn1 := `{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nfind the alpha badger\n</user_query>"}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Checking alpha now."}]}}` + "\n"
	writeOCFile(t, path, turn1)

	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur1", Cwd: "/work/demo", HasCwd: true, LastActivityAtOverride: 1000, TranscriptPath: path, HasTranscript: true})
	ix, _ := newTestIndex(t)
	ix.indexCursor()

	docIDs := func() []int64 {
		rows, err := ix.w.Query(`SELECT id FROM docs WHERE session='cursor:cur1' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}

	firstIDs := docIDs()
	if len(firstIDs) != 2 {
		t.Fatalf("initial docs = %d, want 2", len(firstIDs))
	}
	if off := countRows(t, ix, `SELECT offset FROM files WHERE path='cursor#cursor:cur1'`); off != 2 {
		t.Fatalf("initial offset = %d, want 2", off)
	}

	// Activity timestamp bump with no new items must not purge or duplicate docs.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur1", LastActivityAtOverride: 1500})
	ix.indexCursor()
	if got := docIDs(); len(got) != 2 || got[0] != firstIDs[0] || got[1] != firstIDs[1] {
		t.Fatalf("same-count update changed doc IDs: got %v, want %v", got, firstIDs)
	}

	// Appending new items must keep original doc row IDs (no purgeSession) and index only the tail.
	turn2 := `{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\ninspect the gamma ferret\n</user_query>"}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Found gamma details."}]}}` + "\n"
	writeOCFile(t, path, turn1+turn2)
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur1", LastActivityAtOverride: 2000})
	ix.indexCursor()

	afterAppend := docIDs()
	if len(afterAppend) != 4 {
		t.Fatalf("docs after append = %d, want 4", len(afterAppend))
	}
	if afterAppend[0] != firstIDs[0] || afterAppend[1] != firstIDs[1] {
		t.Fatalf("append purged prior docs: original IDs %v, now %v", firstIDs, afterAppend)
	}
	if off := countRows(t, ix, `SELECT offset FROM files WHERE path='cursor#cursor:cur1'`); off != 4 {
		t.Fatalf("offset after append = %d, want 4", off)
	}
	if turn := countRows(t, ix, `SELECT turn FROM files WHERE path='cursor#cursor:cur1'`); turn != 2 {
		t.Fatalf("turn after append = %d, want 2", turn)
	}
	if res, err := ix.search(parseSearchQuery("agent:cursor gamma", nil), "", "", 10, 0, time.Now()); err != nil || len(res.Hits) != 2 {
		t.Fatalf("gamma hits = %+v err %v", res, err)
	}

	// Shrinking item count must fall back to purgeSession and clean re-index.
	shrunk := `{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nreset to omega otter\n</user_query>"}]}}` + "\n"
	writeOCFile(t, path, shrunk)
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur1", LastActivityAtOverride: 3000})
	ix.indexCursor()

	if n := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE session='cursor:cur1'`); n != 1 {
		t.Fatalf("docs after shrink = %d, want 1", n)
	}
	if res, _ := ix.search(parseSearchQuery("agent:cursor alpha", nil), "", "", 10, 0, time.Now()); len(res.Hits) != 0 {
		t.Fatalf("stale alpha hit survived shrink: %+v", res.Hits)
	}
	if res, _ := ix.search(parseSearchQuery("agent:cursor omega", nil), "", "", 10, 0, time.Now()); len(res.Hits) != 1 {
		t.Fatalf("omega hits after shrink = %+v", res.Hits)
	}
}

func TestSearchPassCachesListTranscripts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevList := store, listTranscriptsFn
	store = NewStore()
	calls := 0
	listTranscriptsFn = func() []searchFile {
		calls++
		return nil
	}
	t.Cleanup(func() {
		store = prevStore
		listTranscriptsFn = prevList
	})

	ix, dir := newTestIndex(t)
	ix.pass()
	if calls != 1 {
		t.Fatalf("first pass listTranscripts calls = %d, want 1", calls)
	}

	// Second pass within 3m skips full directory glob while indexing active store sessions.
	activePath := filepath.Join(dir, "33333333-4444-5555-6666-777777777777.jsonl")
	writeLines(t, activePath,
		`{"type":"user","cwd":"/tmp/demo","timestamp":"2026-11-10T10:00:00Z","message":{"role":"user","content":"track the cobalt kiwi"}}`,
	)
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "33333333-4444-5555-6666-777777777777",
		Cwd: "/tmp/demo", HasCwd: true, State: StateRunning, HasState: true,
		TranscriptPath: activePath, HasTranscript: true,
		LastActivityAtOverride: time.Now().UnixMilli(),
	})
	ix.pass()
	if calls != 1 {
		t.Fatalf("cached pass re-ran listTranscripts: calls = %d, want 1", calls)
	}
	if res, err := ix.search(parseSearchQuery("cobalt kiwi", nil), "", "", 10, 0, time.Now()); err != nil || len(res.Hits) != 1 {
		t.Fatalf("active session not indexed on cached pass: %+v err %v", res, err)
	}

	// Past the 3m TTL, pass runs the full directory scan again.
	ix.mu.Lock()
	ix.fullScanAt = time.Now().Add(-transcriptFullScanTTL - time.Second)
	ix.mu.Unlock()
	ix.pass()
	if calls != 2 {
		t.Fatalf("expired cache did not re-run listTranscripts: calls = %d, want 2", calls)
	}
}

func TestSummaryFreshInvalidatesWhenTraceConsumesChildGrowth(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	_, sess := writeClaudeFixture(t)
	now := time.Now()
	sess.LastActivityAt = now.UnixMilli()
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: sess.SessionID, Cwd: sess.Cwd, HasCwd: true, TranscriptPath: sess.TranscriptPath, HasTranscript: true, LastActivityAtOverride: sess.LastActivityAt})
	t.Cleanup(func() {
		traceCache.mu.Lock()
		delete(traceCache.m, sess.ID)
		traceCache.mu.Unlock()
		claudeParsers.mu.Lock()
		delete(claudeParsers.m, sess.ID)
		claudeParsers.mu.Unlock()
		derivedCache.Lock()
		delete(derivedCache.m, sess.ID)
		derivedCache.Unlock()
		summaryCache.mu.Lock()
		delete(summaryCache.m, sess.ID)
		summaryCache.mu.Unlock()
	})

	refreshSummary(sess)
	st, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	sum1, fresh := summaryFresh(sess, st)
	if !fresh || sum1 == nil {
		t.Fatalf("expected fresh summary after initial refresh, got fresh=%v sum=%+v", fresh, sum1)
	}
	rev1 := claudeParserRev(sess.ID)
	if rev1 == 0 {
		t.Fatal("expected non-zero claudeParserRev after refreshSummary")
	}

	// Append a child tool call while keeping the main transcript file unchanged.
	agentPath := filepath.Join(filepath.Dir(sess.TranscriptPath), sess.SessionID, "subagents", "agent-abc.jsonl")
	f, err := os.OpenFile(agentPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	extraLine := `{"type":"assistant","timestamp":"2026-08-20T10:00:40Z","isSidechain":true,"agentId":"abc","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"echo child2"}}]}}` + "\n"
	if _, err := f.WriteString(extraLine); err != nil {
		f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// GET /api/trace (buildTrace) advances the parser and consumes claudeChildrenChanged.
	if buildTrace(sess) == nil {
		t.Fatal("buildTrace returned nil after child append")
	}
	if claudeChildrenChanged(sess) {
		t.Fatal("expected buildTrace to consume claudeChildrenChanged")
	}
	rev2 := claudeParserRev(sess.ID)
	if rev2 <= rev1 {
		t.Fatalf("claudeParserRev did not advance after child growth: rev1=%d rev2=%d", rev1, rev2)
	}

	// Main file size/mtime did not change, yet summaryFresh must detect the newer parser rev.
	stAfter, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh := summaryFresh(sess, stAfter); fresh {
		t.Fatal("summaryFresh stayed true after /api/trace consumed child transcript bytes")
	}

	refreshSummary(sess)
	sum2, fresh := summaryFresh(sess, stAfter)
	if !fresh || sum2 == nil {
		t.Fatalf("expected fresh summary after refresh, got fresh=%v sum=%+v", fresh, sum2)
	}
	if sum2.Spans <= sum1.Spans {
		t.Fatalf("summary spans did not increase after child append: before=%d after=%d", sum1.Spans, sum2.Spans)
	}
}

func TestClaudeParsersLRUCapWithLiveSessions(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = NewHostRegistry(filepath.Join(t.TempDir(), "hosts.json"))
	paneRegistry = NewPaneRegistry()
	traceCache.mu.Lock()
	prevTraces := traceCache.m
	traceCache.m = map[string]*traceCacheEntry{}
	traceCache.mu.Unlock()
	claudeParsers.mu.Lock()
	prevParsers := claudeParsers.m
	claudeParsers.m = map[string]*claudeParserEntry{}
	claudeParsers.mu.Unlock()
	t.Cleanup(func() {
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
		traceCache.mu.Lock()
		traceCache.m = prevTraces
		traceCache.mu.Unlock()
		claudeParsers.mu.Lock()
		claudeParsers.m = prevParsers
		claudeParsers.mu.Unlock()
	})

	dir := t.TempDir()
	now := time.Now()
	total := maxClaudeParsers + 8
	ids := make([]string, 0, total)

	for i := 0; i < total; i++ {
		rawID := fmt.Sprintf("live-cap-%02d", i)
		id := sid(ToolClaude, rawID)
		ids = append(ids, id)
		path := filepath.Join(dir, rawID+".jsonl")
		writeLines(t, path,
			fmt.Sprintf(`{"type":"user","timestamp":"2026-11-10T10:00:00Z","sessionId":%q,"message":{"role":"user","content":"hello %d"}}`, rawID, i),
			fmt.Sprintf(`{"type":"assistant","timestamp":"2026-11-10T10:00:01Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"reply %d"}]}}`, rawID, i),
		)
		store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, Cwd: dir, HasCwd: true, TranscriptPath: path, HasTranscript: true, LastActivityAtOverride: now.UnixMilli()})
		paneRegistry.Register(&PaneRegistration{AgentID: id, Tool: ToolClaude, SessionID: rawID, PaneID: fmt.Sprintf("%%%d", 100+i), Pid: os.Getpid(), Source: "hook"})
		hostRegistry.mu.Lock()
		hostRegistry.hosts[fmt.Sprintf("h-%02d", i)] = &HostInfo{HostID: fmt.Sprintf("h-%02d", i), Pid: os.Getpid(), SessionID: rawID, LastSeenAt: now.UnixMilli()}
		hostRegistry.mu.Unlock()

		sess := store.Get(id)
		if tr := traceFor(sess, false); tr == nil {
			t.Fatalf("traceFor(%s) returned nil", id)
		}
		// Assign deterministic ascending past timestamps so LRU order does not rely on clock granularity.
		claudeParsers.mu.Lock()
		if pe := claudeParsers.m[id]; pe != nil {
			pe.lastUse = now.Add(-time.Duration(total-i) * time.Second)
		}
		claudeParsers.mu.Unlock()
		dropSnapshot(id)
	}

	claudeParsers.mu.Lock()
	gotLen := len(claudeParsers.m)
	claudeParsers.mu.Unlock()
	if gotLen > maxClaudeParsers {
		t.Fatalf("len(claudeParsers.m) = %d, want <= %d", gotLen, maxClaudeParsers)
	}

	// Eviction pass also holds the LRU cap even though every session is live.
	evictIdleTraces(now)
	claudeParsers.mu.Lock()
	gotAfterEvict := len(claudeParsers.m)
	oldestPresent := claudeParsers.m[ids[0]] != nil
	newestPresent := claudeParsers.m[ids[total-1]] != nil
	claudeParsers.mu.Unlock()
	if gotAfterEvict != maxClaudeParsers {
		t.Fatalf("len(claudeParsers.m) after evict = %d, want %d", gotAfterEvict, maxClaudeParsers)
	}
	if oldestPresent {
		t.Fatalf("oldest parser %s should have been evicted by LRU cap", ids[0])
	}
	if !newestPresent {
		t.Fatalf("newest parser %s should remain after LRU cap", ids[total-1])
	}
}

func TestIndexCursorDetectsPrefixMutationAndMidInsert(t *testing.T) {
	prevStore, prevReader := store, cursorReadItemsFn
	store = NewStore()
	var current []*OItem
	cursorReadItemsFn = func(id, path string) ([]*OItem, []*ORun, error) {
		out := make([]*OItem, len(current))
		for i, it := range current {
			cp := *it
			out[i] = &cp
		}
		return out, nil, nil
	}
	t.Cleanup(func() {
		store = prevStore
		cursorReadItemsFn = prevReader
	})

	ix, _ := newTestIndex(t)
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur2", Cwd: "/work/demo", HasCwd: true, LastActivityAtOverride: 1000, TranscriptPath: "cursordb:cur2", HasTranscript: true})

	docIDs := func() []int64 {
		rows, err := ix.w.Query(`SELECT id FROM docs WHERE session='cursor:cur2' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}

	// Appending finalized items preserves existing doc row IDs.
	current = []*OItem{
		{ID: "i1", Kind: "user", Status: "completed", Text: "run build for cobalt falcon", StartedAt: 100},
		{ID: "i2", Kind: "command", Status: "started", Command: "go test ./...", StartedAt: 110},
	}
	ix.indexCursor()
	ids1 := docIDs()
	if len(ids1) != 2 {
		t.Fatalf("initial docs = %d, want 2", len(ids1))
	}

	current = append(current, &OItem{ID: "i3", Kind: "agent", Status: "completed", Text: "waiting for amber heron", StartedAt: 120})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur2", LastActivityAtOverride: 2000})
	ix.indexCursor()
	ids2 := docIDs()
	if len(ids2) != 3 || ids2[0] != ids1[0] || ids2[1] != ids1[1] {
		t.Fatalf("append did not preserve prior doc IDs: before=%v after=%v", ids1, ids2)
	}

	// Mutating an earlier item's Status and Output in place triggers a clean re-index.
	exitZero := 0
	current[1].Status = "completed"
	current[1].ExitCode = &exitZero
	current[1].Output = "build passed: emerald yak"
	current[1].EndedAt = 115
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur2", LastActivityAtOverride: 3000})
	ix.indexCursor()

	if n := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE session='cursor:cur2'`); n != 4 {
		t.Fatalf("docs after in-place output update = %d, want 4", n)
	}
	if n := countRows(t, ix, `SELECT COUNT(*) FROM spans WHERE session='cursor:cur2'`); n != 1 {
		t.Fatalf("spans after in-place output update = %d, want 1", n)
	}
	if res, err := ix.search(parseSearchQuery("agent:cursor emerald yak", nil), "", "", 10, 0, time.Now()); err != nil || len(res.Hits) != 1 {
		t.Fatalf("updated output not indexed: hits=%+v err=%v", res, err)
	}

	// Same-length in-place Output mutation also invalidates the prefix hash.
	current[1].Output = "build passed: crimson elk"
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur2", LastActivityAtOverride: 3500})
	ix.indexCursor()
	if res, _ := ix.search(parseSearchQuery("agent:cursor emerald yak", nil), "", "", 10, 0, time.Now()); len(res.Hits) != 0 {
		t.Fatalf("stale output survived same-length edit: %+v", res.Hits)
	}
	if res, err := ix.search(parseSearchQuery("agent:cursor crimson elk", nil), "", "", 10, 0, time.Now()); err != nil || len(res.Hits) != 1 {
		t.Fatalf("same-length output edit not indexed: hits=%+v err=%v", res, err)
	}

	// Inserting a mid-list item shifts indices and triggers a clean re-index with zero duplicates.
	current = []*OItem{
		current[0],
		{ID: "i1b", Kind: "agent", Status: "completed", Text: "inserted silver otter note", StartedAt: 105},
		current[1],
		current[2],
	}
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "cur2", LastActivityAtOverride: 4000})
	ix.indexCursor()

	if n := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE session='cursor:cur2'`); n != 5 {
		t.Fatalf("docs after mid-list insert = %d, want 5", n)
	}
	if n := countRows(t, ix, `SELECT COUNT(*) FROM spans WHERE session='cursor:cur2'`); n != 1 {
		t.Fatalf("spans after mid-list insert = %d, want 1", n)
	}
	if res, err := ix.search(parseSearchQuery("agent:cursor silver otter", nil), "", "", 10, 0, time.Now()); err != nil || len(res.Hits) != 1 {
		t.Fatalf("mid-list inserted item not indexed: hits=%+v err=%v", res, err)
	}
}

// ── Wave 3 tests ──────────────────────────────────────────────────────────

func appendTestLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func codexBashLine(id, ts, cmd string) string {
	return fmt.Sprintf(`{"timestamp":%q,"message":{"content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":%q}}]}}`, ts, id, cmd)
}

func cleanSessionTraceState(id string) {
	traceCache.mu.Lock()
	delete(traceCache.m, id)
	traceCache.mu.Unlock()
	claudeParsers.mu.Lock()
	delete(claudeParsers.m, id)
	claudeParsers.mu.Unlock()
	derivedCache.Lock()
	delete(derivedCache.m, id)
	derivedCache.Unlock()
	summaryCache.mu.Lock()
	delete(summaryCache.m, id)
	summaryCache.mu.Unlock()
	summaryQueue.mu.Lock()
	delete(summaryQueue.pending, id)
	delete(summaryQueue.requeue, id)
	delete(summaryQueue.requeueImmediate, id)
	delete(summaryQueue.requeueSess, id)
	delete(summaryQueue.last, id)
	delete(summaryQueue.trailing, id)
	summaryQueue.mu.Unlock()
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal(msg)
}

func findThreadV3(res map[string]any, id string) (ThreadV3, bool) {
	rows, _ := res["threads"].([]ThreadV3)
	for _, r := range rows {
		if r.ID == id {
			return r, true
		}
	}
	return ThreadV3{}, false
}

func TestSummaryRunningThrottleArmsTrailingTimer(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore := store
	store = NewStore()
	summaryQueue.mu.Lock()
	prevSummaryStore := summaryStore
	summaryStore = store
	summaryQueue.mu.Unlock()
	ensureSummaryWorker()

	dir := t.TempDir()
	rawID := "w3-run-throttle"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:00Z","sessionId":%q,"message":{"role":"user","content":"turn 1"}}`, rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:01Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"reply 1"}]}}`, rawID),
	)
	nowMs := time.Now().UnixMilli()
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: rawID, Cwd: dir, HasCwd: true,
		State: StateRunning, HasState: true,
		TranscriptPath: path, HasTranscript: true,
		LastActivityAtOverride: nowMs,
	})
	t.Cleanup(func() {
		waitUntil(t, 3*time.Second, func() bool {
			summaryQueue.mu.Lock()
			defer summaryQueue.mu.Unlock()
			return !summaryQueue.pending[id] && !summaryQueue.trailing[id] && !summaryQueue.requeue[id]
		}, "summary queue did not drain")
		cleanSessionTraceState(id)
		summaryQueue.mu.Lock()
		summaryStore = prevSummaryStore
		summaryQueue.mu.Unlock()
		store = prevStore
	})

	sess := store.Get(id)
	refreshSummary(sess)
	summaryCache.mu.Lock()
	spans1 := summaryCache.m[id].sum.Spans
	summaryCache.mu.Unlock()

	// Append turn 2 while running and within the 15s throttle; trailing timer must arm and fire.
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:10Z","sessionId":%q,"message":{"role":"user","content":"turn 2"}}`, rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:11Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"reply 2"}]}}`, rawID))
	summaryQueue.mu.Lock()
	summaryQueue.last[id] = time.Now().Add(-summaryRunningMinInterval + 100*time.Millisecond)
	summaryQueue.mu.Unlock()

	_ = cachedSummary(sess)
	summaryQueue.mu.Lock()
	armed := summaryQueue.trailing[id]
	summaryQueue.mu.Unlock()
	if !armed {
		t.Fatal("running throttle did not arm trailing timer")
	}

	waitUntil(t, 3*time.Second, func() bool {
		summaryCache.mu.Lock()
		ok := summaryCache.m[id] != nil && summaryCache.m[id].sum.Spans > spans1
		summaryCache.mu.Unlock()
		if !ok {
			return false
		}
		summaryQueue.mu.Lock()
		defer summaryQueue.mu.Unlock()
		return !summaryQueue.pending[id] && !summaryQueue.trailing[id]
	}, "trailing timer did not refresh running summary")

	summaryCache.mu.Lock()
	spans2 := summaryCache.m[id].sum.Spans
	summaryCache.mu.Unlock()

	// Between 15s and 30s, running enqueues immediately while idle throttles with 30s interval.
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:20Z","sessionId":%q,"message":{"role":"user","content":"turn 3"}}`, rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:21Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"reply 3"}]}}`, rawID))
	summaryQueue.mu.Lock()
	summaryQueue.last[id] = time.Now().Add(-20 * time.Second)
	summaryQueue.mu.Unlock()

	_ = cachedSummary(sess)
	summaryQueue.mu.Lock()
	armedAfter15s := summaryQueue.trailing[id]
	summaryQueue.mu.Unlock()
	if armedAfter15s {
		t.Fatal("running session past 15s should enqueue immediately instead of arming trailing")
	}
	waitUntil(t, 3*time.Second, func() bool {
		summaryCache.mu.Lock()
		ok := summaryCache.m[id] != nil && summaryCache.m[id].sum.Spans > spans2
		summaryCache.mu.Unlock()
		if !ok {
			return false
		}
		summaryQueue.mu.Lock()
		defer summaryQueue.mu.Unlock()
		return !summaryQueue.pending[id] && !summaryQueue.trailing[id]
	}, "running session past 15s did not refresh immediately")

	// Idle session inside 30s interval must throttle and arm trailing timer.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, State: StateIdle, HasState: true, LastActivityAtOverride: nowMs})
	idleSess := store.Get(id)
	refreshSummary(idleSess)
	summaryCache.mu.Lock()
	summaryCache.m[id].computedState = StateIdle
	spans3 := summaryCache.m[id].sum.Spans
	summaryCache.mu.Unlock()

	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:30Z","sessionId":%q,"message":{"role":"user","content":"turn 4"}}`, rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:31Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"reply 4"}]}}`, rawID))
	summaryQueue.mu.Lock()
	summaryQueue.last[id] = time.Now().Add(-summaryMinInterval + 100*time.Millisecond)
	summaryQueue.mu.Unlock()

	_ = cachedSummary(idleSess)
	summaryQueue.mu.Lock()
	idleArmed := summaryQueue.trailing[id]
	summaryQueue.mu.Unlock()
	if !idleArmed {
		t.Fatal("idle session within 30s throttle did not arm trailing timer")
	}
	waitUntil(t, 3*time.Second, func() bool {
		summaryCache.mu.Lock()
		defer summaryCache.mu.Unlock()
		return summaryCache.m[id] != nil && summaryCache.m[id].sum.Spans > spans3
	}, "idle trailing timer did not refresh summary")
}

func TestSummaryCompletionRequeueWhilePending(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore := store
	store = NewStore()
	summaryQueue.mu.Lock()
	prevSummaryStore := summaryStore
	prevHook := summaryRefreshHook
	summaryStore = store
	summaryQueue.mu.Unlock()
	ensureSummaryWorker()

	dir := t.TempDir()
	rawID := "w3-requeue-idle"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:00Z","sessionId":%q,"message":{"role":"user","content":"start"}}`, rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:01Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"turn 1 done"}]}}`, rawID),
	)
	nowMs := time.Now().UnixMilli()
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: rawID, Cwd: dir, HasCwd: true,
		State: StateRunning, HasState: true,
		TranscriptPath: path, HasTranscript: true,
		LastActivityAtOverride: nowMs,
	})
	t.Cleanup(func() {
		summaryQueue.mu.Lock()
		summaryRefreshHook = prevHook
		summaryQueue.mu.Unlock()
		waitUntil(t, 3*time.Second, func() bool {
			summaryQueue.mu.Lock()
			defer summaryQueue.mu.Unlock()
			return !summaryQueue.pending[id] && !summaryQueue.trailing[id] && !summaryQueue.requeue[id]
		}, "requeue worker did not drain")
		cleanSessionTraceState(id)
		summaryQueue.mu.Lock()
		summaryStore = prevSummaryStore
		summaryQueue.mu.Unlock()
		store = prevStore
	})

	refreshSummary(store.Get(id))

	// Append turn 2 and pause the worker inside refreshSummary while pending[id]==true.
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:10Z","sessionId":%q,"message":{"role":"user","content":"middle"}}`, rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:11Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"turn 2 done"}]}}`, rawID))

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	summaryQueue.mu.Lock()
	summaryQueue.last[id] = time.Time{}
	summaryRefreshHook = func(gotID string) {
		if gotID != id {
			return
		}
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	summaryQueue.mu.Unlock()

	_ = cachedSummary(store.Get(id))
	<-entered

	// While pending[id]==true, write final bytes and transition Running -> Idle.
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T10:00:20Z","sessionId":%q,"message":{"role":"user","content":"finish"}}`, rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T10:00:21Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"final completion marker"}]}}`, rawID))
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, State: StateIdle, HasState: true, LastActivityAtOverride: nowMs + 1000})
	_ = cachedSummary(store.Get(id))

	summaryQueue.mu.Lock()
	gotRequeue := summaryQueue.requeue[id]
	gotRequeueImm := summaryQueue.requeueImmediate[id]
	summaryQueue.mu.Unlock()
	if !gotRequeue || !gotRequeueImm {
		close(release)
		t.Fatalf("expected requeue=true requeueImmediate=true while pending, got req=%v imm=%v", gotRequeue, gotRequeueImm)
	}

	close(release)

	waitUntil(t, 3*time.Second, func() bool {
		summaryCache.mu.Lock()
		defer summaryCache.mu.Unlock()
		e := summaryCache.m[id]
		return e != nil && e.computedState == StateIdle && e.sum != nil && e.sum.LastOutcome == "final completion marker"
	}, "completion requeue did not capture final bytes immediately")
}

func TestRefreshSummaryInvalidatesThreadsCache(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevOrch, prevPane := store, orchMgr, paneRegistry
	store = NewStore()
	orchMgr = nil
	paneRegistry = NewPaneRegistry()
	childCache.Lock()
	childCache.links = nil
	childCache.Unlock()
	thCache.Lock()
	clear(thCache.m)
	thCache.Unlock()
	thCacheBuilds.Store(0)

	dir := t.TempDir()
	rawID := "w3-sum-inv"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	now := time.Now().UTC()
	ts := func(off time.Duration) string { return now.Add(off).Format(time.RFC3339Nano) }
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":%q,"message":{"role":"user","content":"initial task"}}`, ts(-2*time.Minute), rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"first outcome"}]}}`, ts(-110*time.Second), rawID),
		fmt.Sprintf(`{"type":"cost-state","sessionId":%q,"totalCostUSD":1.0}`, rawID),
	)
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: rawID, Cwd: dir, HasCwd: true,
		State: StateIdle, HasState: true,
		TranscriptPath: path, HasTranscript: true,
		StartedAtOverride: now.Add(-2 * time.Minute).UnixMilli(), LastActivityAtOverride: now.UnixMilli(),
	})
	t.Cleanup(func() {
		cleanSessionTraceState(id)
		thCache.Lock()
		clear(thCache.m)
		thCache.Unlock()
		childCache.Lock()
		childCache.links = nil
		childCache.Unlock()
		store, orchMgr, paneRegistry = prevStore, prevOrch, prevPane
	})

	sess := store.Get(id)
	refreshSummary(sess)

	res1 := cachedThreadsResponse(true, false)
	row1, ok := findThreadV3(res1, id)
	if !ok {
		t.Fatalf("thread %s missing in initial cachedThreadsResponse", id)
	}
	if row1.CostUSD != 1.0 || row1.Errors != 0 || row1.ErrorsOpen != 0 || row1.LastOutcome != "first outcome" {
		t.Fatalf("unexpected initial row: cost=%v errs=%d open=%d outcome=%q", row1.CostUSD, row1.Errors, row1.ErrorsOpen, row1.LastOutcome)
	}
	builds1 := thCacheBuilds.Load()
	ver1 := thCacheVer.Load()
	_ = cachedThreadsResponse(true, false)
	if thCacheBuilds.Load() != builds1 {
		t.Fatalf("expected cache hit on second call: builds=%d want %d", thCacheBuilds.Load(), builds1)
	}

	// Grow transcript without touching store (ThreadsSeq unchanged); refreshSummary must invalidate cache.
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":%q,"message":{"role":"user","content":"follow-up task"}}`, ts(-65*time.Second), rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"e1","name":"Bash","input":{"command":"go test ./..."}}]}}`, ts(-60*time.Second), rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"e1","is_error":true,"content":"FAIL"}]}}`, ts(-55*time.Second), rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"pr-link","sessionId":%q,"prNumber":42,"prUrl":"https://example.test/pr/42","timestamp":%q}`, rawID, ts(-50*time.Second)))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"second outcome"}]}}`, ts(-45*time.Second), rawID))
	appendTestLine(t, path, fmt.Sprintf(`{"type":"cost-state","sessionId":%q,"totalCostUSD":2.5}`, rawID))

	refreshSummary(sess)
	if thCacheVer.Load() <= ver1 {
		t.Fatalf("refreshSummary did not bump thCacheVer: before=%d after=%d", ver1, thCacheVer.Load())
	}
	res2 := cachedThreadsResponse(true, false)
	if thCacheBuilds.Load() != builds1+1 {
		t.Fatalf("expected cache rebuild after refreshSummary: builds=%d want %d", thCacheBuilds.Load(), builds1+1)
	}
	row2, ok := findThreadV3(res2, id)
	if !ok {
		t.Fatalf("thread %s missing after refreshSummary", id)
	}
	actSum, actErrSum := 0, 0
	for _, n := range row2.Activity {
		actSum += n
	}
	for _, n := range row2.ActivityErr {
		actErrSum += n
	}
	if row2.CostUSD != 2.5 || row2.Errors != 1 || row2.ErrorsOpen != 1 || row2.LastOutcome != "second outcome" || row2.OutcomeLine == "" || len(row2.Shipped) == 0 || len(row2.Activity) != activityLen || actSum == 0 || actErrSum == 0 {
		t.Fatalf("stale v3/threads row after refreshSummary: cost=%v errs=%d open=%d outcome=%q line=%q shipped=%+v act=%v actErr=%v",
			row2.CostUSD, row2.Errors, row2.ErrorsOpen, row2.LastOutcome, row2.OutcomeLine, row2.Shipped, row2.Activity, row2.ActivityErr)
	}

	// Direct deriveTrace change must also invalidate cachedThreadsResponse.
	ver2 := thCacheVer.Load()
	builds2 := thCacheBuilds.Load()
	customTr := &SessionTrace{
		SessionID: id,
		Tool:      ToolClaude,
		io:        spanIOMap{},
		Segments:  []Segment{{Index: 0, FromTs: now.Add(-2 * time.Minute).UnixMilli(), ToTs: now.UnixMilli()}},
		Spans: []Span{
			{ID: "sp1", Kind: "tool", Name: "Bash", Fam: "bash", Ts: now.Add(-30 * time.Second).UnixMilli(), Dur: 1000, Err: true},
			{ID: "sp2", Kind: "tool", Name: "Read", Fam: "read", Ts: now.Add(-20 * time.Second).UnixMilli(), Dur: 500, Err: true},
		},
		Outputs: []Output{{Kind: "pr", Label: "PR #99", Ref: "https://example.test/pr/99", Ts: now.Add(-10 * time.Second).UnixMilli()}},
	}
	deriveTrace(id, customTr)
	if thCacheVer.Load() <= ver2 {
		t.Fatalf("deriveTrace did not bump thCacheVer: before=%d after=%d", ver2, thCacheVer.Load())
	}
	res3 := cachedThreadsResponse(true, false)
	if thCacheBuilds.Load() != builds2+1 {
		t.Fatalf("expected cache rebuild after deriveTrace: builds=%d want %d", thCacheBuilds.Load(), builds2+1)
	}
	row3, _ := findThreadV3(res3, id)
	if row3.ErrorsOpen != 2 || len(row3.Shipped) == 0 || row3.Shipped[0].Ref != "https://example.test/pr/99" {
		t.Fatalf("stale derived fields after deriveTrace: open=%d shipped=%+v", row3.ErrorsOpen, row3.Shipped)
	}
}

func TestQuietParentWithLiveChildrenUpdatesSummary(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()
	t.Cleanup(func() {
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
	})

	_, sess := writeClaudeFixture(t)
	t.Cleanup(func() { cleanSessionTraceState(sess.ID) })

	// Load incremental parser while active, then make parent quiet >15m, unhosted, and unviewed.
	now := time.Now()
	sess.State = StateRunning
	sess.LastActivityAt = now.UnixMilli()
	st, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if buildClaudeTraceIncremental(sess, st) == nil {
		t.Fatal("buildClaudeTraceIncremental returned nil")
	}
	oldAct := now.Add(-30 * time.Minute).UnixMilli()
	sess.State = StateCompleted
	sess.LastActivityAt = oldAct
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: sess.SessionID, Cwd: sess.Cwd, HasCwd: true,
		State: StateCompleted, HasState: true,
		TranscriptPath: sess.TranscriptPath, HasTranscript: true,
		LastActivityAtOverride: oldAct,
	})

	refreshSummary(sess)
	claudeParsers.mu.Lock()
	kept1 := claudeParsers.m[sess.ID] != nil
	claudeParsers.mu.Unlock()
	if !kept1 {
		t.Fatal("refreshSummary dropped parser for quiet parent with live subagents")
	}
	summaryCache.mu.Lock()
	spans1 := summaryCache.m[sess.ID].sum.Spans
	summaryCache.mu.Unlock()

	// Append a new child tool call while main transcript stays untouched.
	agentPath := filepath.Join(filepath.Dir(sess.TranscriptPath), sess.SessionID, "subagents", "agent-abc.jsonl")
	appendTestLine(t, agentPath, `{"type":"assistant","timestamp":"2026-08-20T10:00:45Z","isSidechain":true,"agentId":"abc","message":{"role":"assistant","content":[{"type":"tool_use","id":"c-late","name":"Bash","input":{"command":"echo late"}}]}}`)

	if !claudeChildrenChanged(sess) {
		t.Fatal("expected claudeChildrenChanged to detect late subagent write on quiet parent")
	}
	refreshSummary(sess)
	summaryCache.mu.Lock()
	spans2 := summaryCache.m[sess.ID].sum.Spans
	summaryCache.mu.Unlock()
	if spans2 <= spans1 {
		t.Fatalf("summary did not update for quiet parent child write: before=%d after=%d", spans1, spans2)
	}
	claudeParsers.mu.Lock()
	kept2 := claudeParsers.m[sess.ID] != nil
	claudeParsers.mu.Unlock()
	if !kept2 {
		t.Fatal("parser disappeared after updating quiet parent with live subagent")
	}
}

func TestRefreshSummaryDoesNotEvictConcurrentBuildTraceView(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()
	summaryQueue.mu.Lock()
	prevHook := summaryRefreshHook
	summaryQueue.mu.Unlock()

	dir := t.TempDir()
	rawID := "w3-conc-view"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T08:00:00Z","sessionId":%q,"message":{"role":"user","content":"cold session"}}`, rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T08:00:01Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"cold reply"}]}}`, rawID),
	)
	oldAct := time.Now().Add(-30 * time.Minute).UnixMilli()
	sess := &Session{ID: id, Tool: ToolClaude, SessionID: rawID, Cwd: dir, State: StateCompleted, TranscriptPath: path, LastActivityAt: oldAct}
	t.Cleanup(func() {
		summaryQueue.mu.Lock()
		summaryRefreshHook = prevHook
		summaryQueue.mu.Unlock()
		cleanSessionTraceState(id)
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	summaryQueue.mu.Lock()
	summaryRefreshHook = func(gotID string) {
		if gotID == id {
			close(entered)
			<-release
		}
	}
	summaryQueue.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshSummary(sess)
	}()
	<-entered

	// Concurrent buildTrace(view=true) arrives before refreshSummary runs dropTrace.
	if tr := buildTrace(sess); tr == nil {
		close(release)
		t.Fatal("buildTrace returned nil")
	}
	close(release)
	<-done

	if peekTrace(id) == nil || !traceViewed(id) {
		t.Fatal("refreshSummary evicted concurrent buildTrace(view=true) snapshot")
	}
	claudeParsers.mu.Lock()
	pe := claudeParsers.m[id]
	claudeParsers.mu.Unlock()
	if pe == nil {
		t.Fatal("refreshSummary evicted concurrent buildTrace(view=true) parser")
	}

	// When dropTrace cannot delete a parser (busy TryLock), summaryEntry keeps the actual parserRev.
	summaryQueue.mu.Lock()
	summaryRefreshHook = nil
	summaryQueue.mu.Unlock()
	traceCache.mu.Lock()
	delete(traceCache.m, id)
	traceCache.mu.Unlock()
	summaryCache.mu.Lock()
	delete(summaryCache.m, id)
	summaryCache.mu.Unlock()

	wantRev := pe.rev.Load()
	pe.mu.Lock()
	refreshSummary(sess)
	pe.mu.Unlock()

	summaryCache.mu.Lock()
	gotRev := summaryCache.m[id].parserRev
	summaryCache.mu.Unlock()
	if gotRev != wantRev || gotRev == 0 {
		t.Fatalf("summaryEntry.parserRev = %d, want %d when parser was kept", gotRev, wantRev)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh := summaryFresh(sess, st); !fresh {
		t.Fatal("expected summaryFresh=true when parserRev matches kept parser")
	}
}

func TestScanCodexCallsErrorRetriesWithoutDuplicates(t *testing.T) {
	prevFn := scanCodexLinesFn
	t.Cleanup(func() {
		scanCodexLinesFn = prevFn
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-scan-err")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "w3-scan-err.jsonl")
	line1 := codexBashLine("u1", "2026-12-16T10:00:00Z", `codex exec "first"`)
	line2 := codexBashLine("u2", "2026-12-16T10:00:05Z", `codex exec "second"`)
	writeLines(t, path, line1, line2)
	cutOff := int64(len(line1) + 1)

	calls := 0
	scanCodexLinesFn = func(f *os.File, from, to int64, fn func([]byte)) (int64, error) {
		calls++
		if calls == 1 {
			off, err := scanCodexLines(f, from, cutOff, fn)
			if err != nil {
				return off, err
			}
			return off, errors.New("injected read error")
		}
		return scanCodexLines(f, from, to, fn)
	}

	sess := &Session{ID: "claude:w3-scan-err", Tool: ToolClaude, SessionID: "w3-scan-err", TranscriptPath: path, State: StateRunning, LastActivityAt: time.Now().UnixMilli()}
	got1 := codexCallsOf(sess)
	if len(got1) != 1 || got1[0].cmd != `codex exec "first"` {
		t.Fatalf("first scan = %+v, want 1 call", got1)
	}
	codexCalls.Lock()
	sc := codexCalls.m[sess.ID]
	cur := sc.files[path]
	scannedAfterErr := sc.scanned
	codexCalls.Unlock()
	if cur.off != cutOff || cur.size != -1 || cur.mtime != 0 || scannedAfterErr {
		t.Fatalf("cursor after error = %+v scanned=%v, want off=%d size=-1 mtime=0 scanned=false", cur, scannedAfterErr, cutOff)
	}

	got2 := codexCallsOf(sess)
	if len(got2) != 2 || got2[0].cmd != `codex exec "first"` || got2[1].cmd != `codex exec "second"` {
		t.Fatalf("retry scan = %+v, want 2 deduplicated calls", got2)
	}
	codexCalls.Lock()
	scannedAfterOK := codexCalls.m[sess.ID].scanned
	codexCalls.Unlock()
	if !scannedAfterOK {
		t.Fatal("expected sc.scanned=true after clean retry")
	}
}

func TestCodexCallsSettledFailedInitialStatDoesNotFreeze(t *testing.T) {
	prevFn := scanCodexLinesFn
	t.Cleanup(func() {
		scanCodexLinesFn = prevFn
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-settled-stat")
		delete(codexCalls.m, "claude:w3-settled-open")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	oldAct := time.Now().Add(-10 * time.Minute).UnixMilli()

	// Missing file (os.Stat fails) must not freeze sc.scanned on a settled session.
	missingPath := filepath.Join(dir, "w3-settled-stat.jsonl")
	s1 := &Session{ID: "claude:w3-settled-stat", Tool: ToolClaude, SessionID: "w3-settled-stat", TranscriptPath: missingPath, State: StateCompleted, LastActivityAt: oldAct}
	if got := codexCallsOf(s1); len(got) != 0 {
		t.Fatalf("missing file returned %+v, want empty", got)
	}
	codexCalls.Lock()
	frozen := codexCalls.m[s1.ID].scanned
	codexCalls.Unlock()
	if frozen {
		t.Fatal("sc.scanned froze to true after failed os.Stat")
	}
	writeLines(t, missingPath, codexBashLine("s1", "2026-12-16T10:00:00Z", `codex exec "after-stat"`))
	if got := codexCallsOf(s1); len(got) != 1 || got[0].cmd != `codex exec "after-stat"` {
		t.Fatalf("settled session did not retry after stat error: %+v", got)
	}

	// Failed scanCodexCalls on a settled session must also leave sc.scanned=false and retry.
	errPath := filepath.Join(dir, "w3-settled-open.jsonl")
	writeLines(t, errPath, codexBashLine("s2", "2026-12-16T10:00:00Z", `codex exec "after-open"`))
	failOnce := true
	scanCodexLinesFn = func(f *os.File, from, to int64, fn func([]byte)) (int64, error) {
		if failOnce {
			failOnce = false
			return from, errors.New("transient read failure")
		}
		return scanCodexLines(f, from, to, fn)
	}
	s2 := &Session{ID: "claude:w3-settled-open", Tool: ToolClaude, SessionID: "w3-settled-open", TranscriptPath: errPath, State: StateCompleted, LastActivityAt: oldAct}
	if got := codexCallsOf(s2); len(got) != 0 {
		t.Fatalf("errored settled scan = %+v, want empty", got)
	}
	codexCalls.Lock()
	frozen2 := codexCalls.m[s2.ID].scanned
	codexCalls.Unlock()
	if frozen2 {
		t.Fatal("sc.scanned froze to true after scanCodexCalls error")
	}
	if got := codexCallsOf(s2); len(got) != 1 || got[0].cmd != `codex exec "after-open"` {
		t.Fatalf("settled session did not retry after scan error: %+v", got)
	}
}

func TestCodexCallsLateSubagentDiscoveredAfterParentSettles(t *testing.T) {
	t.Cleanup(func() {
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-late-sub")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	rawID := "w3-late-sub"
	mainPath := filepath.Join(dir, rawID+".jsonl")
	writeLines(t, mainPath, codexBashLine("m1", "2026-12-16T10:00:00Z", `codex exec "main-call"`))

	oldAct := time.Now().Add(-10 * time.Minute).UnixMilli()
	sess := &Session{ID: "claude:" + rawID, Tool: ToolClaude, SessionID: rawID, TranscriptPath: mainPath, State: StateCompleted, LastActivityAt: oldAct}
	got1 := codexCallsOf(sess)
	if len(got1) != 1 {
		t.Fatalf("initial calls = %+v, want 1", got1)
	}

	// Create a late subagent transcript after the parent settled.
	subDir := filepath.Join(dir, rawID, "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(subDir, "agent-late.jsonl")
	writeLines(t, subPath, codexBashLine("sub1", "2026-12-16T10:15:00Z", `codex exec "sub-call-1"`))

	// Within the periodic subagent check window, settled shortcut avoids file opens.
	opensBefore := codexScanOpens.Load()
	if got := codexCallsOf(sess); len(got) != 1 {
		t.Fatalf("within window calls = %+v, want cached 1", got)
	}
	if codexScanOpens.Load() != opensBefore {
		t.Fatalf("settled shortcut opened file within window: before=%d after=%d", opensBefore, codexScanOpens.Load())
	}

	// Once periodic check interval elapses, late subagent file is discovered and scanned.
	codexCalls.Lock()
	codexCalls.m[sess.ID].subDirScanAt = time.Now().UnixMilli() - codexSettledSubCheckMs - 1
	codexCalls.Unlock()
	got2 := codexCallsOf(sess)
	if len(got2) != 2 || got2[1].cmd != `codex exec "sub-call-1"` {
		t.Fatalf("after subagent check calls = %+v, want 2", got2)
	}

	// Appending to the existing subagent file is also discovered on the next periodic check.
	appendTestLine(t, subPath, codexBashLine("sub2", "2026-12-16T10:20:00Z", `codex exec "sub-call-2"`))
	codexCalls.Lock()
	codexCalls.m[sess.ID].subDirScanAt = time.Now().UnixMilli() - codexSettledSubCheckMs - 1
	codexCalls.Unlock()
	got3 := codexCallsOf(sess)
	if len(got3) != 3 || got3[2].cmd != `codex exec "sub-call-2"` {
		t.Fatalf("after subagent append calls = %+v, want 3", got3)
	}
}

func TestCodexCallsInodeReplacementAndPartialLineTruncation(t *testing.T) {
	t.Cleanup(func() {
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-ino-trunc")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "w3-ino-trunc.jsonl")
	sess := &Session{ID: "claude:w3-ino-trunc", Tool: ToolClaude, SessionID: "w3-ino-trunc", TranscriptPath: path, State: StateRunning, LastActivityAt: time.Now().UnixMilli()}

	// Equal-size atomic replacement (new inode, identical byte length) must rescan from 0.
	l1 := codexBashLine("a1", "2026-12-16T10:00:00Z", `codex exec "alpha"`)
	l2 := codexBashLine("b1", "2026-12-16T10:00:00Z", `codex exec "bravo"`)
	if len(l1) != len(l2) {
		t.Fatalf("expected equal length lines: %d vs %d", len(l1), len(l2))
	}
	writeLines(t, path, l1)
	if got := codexCallsOf(sess); len(got) != 1 || got[0].cmd != `codex exec "alpha"` {
		t.Fatalf("initial = %+v", got)
	}
	tmp1 := filepath.Join(dir, "tmp1.jsonl")
	writeLines(t, tmp1, l2)
	if err := os.Rename(tmp1, path); err != nil {
		t.Fatal(err)
	}
	if got := codexCallsOf(sess); len(got) != 1 || got[0].cmd != `codex exec "bravo"` {
		t.Fatalf("equal-size inode replacement = %+v, want [bravo]", got)
	}

	// Larger atomic replacement (new inode, larger size) must rescan and drop old calls.
	tmp2 := filepath.Join(dir, "tmp2.jsonl")
	writeLines(t, tmp2, codexBashLine("c1", "2026-12-16T10:00:01Z", `codex exec "charlie-much-longer-command"`))
	if err := os.Rename(tmp2, path); err != nil {
		t.Fatal(err)
	}
	if got := codexCallsOf(sess); len(got) != 1 || got[0].cmd != `codex exec "charlie-much-longer-command"` {
		t.Fatalf("larger inode replacement = %+v, want only charlie", got)
	}

	// Partial-line truncation back to cur.off and to cur.off < size < cur.size must rescan cleanly.
	baseLine := codexBashLine("d1", "2026-12-16T10:00:02Z", `codex exec "delta"`) + "\n"
	partial := `{"partial":"` + strings.Repeat("p", 300)
	tmp3 := filepath.Join(dir, "tmp3.jsonl")
	if err := os.WriteFile(tmp3, []byte(baseLine+partial), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp3, path); err != nil {
		t.Fatal(err)
	}
	if got := codexCallsOf(sess); len(got) != 1 || got[0].cmd != `codex exec "delta"` {
		t.Fatalf("with partial tail = %+v", got)
	}
	if err := os.Truncate(path, int64(len(baseLine))); err != nil {
		t.Fatal(err)
	}
	if got := codexCallsOf(sess); len(got) != 1 || got[0].cmd != `codex exec "delta"` {
		t.Fatalf("after truncate to cur.off = %+v", got)
	}
	codexCalls.Lock()
	curAfterTrunc := codexCalls.m[sess.ID].files[path]
	codexCalls.Unlock()
	if curAfterTrunc.size != int64(len(baseLine)) {
		t.Fatalf("cursor size after truncate to cur.off = %d, want %d", curAfterTrunc.size, len(baseLine))
	}

	// Write partial tail again, then replace tail in place with a shorter complete line (cur.off < size < cur.size).
	if err := os.WriteFile(path, []byte(baseLine+partial), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = codexCallsOf(sess)
	shortLine := codexBashLine("e1", "2026-12-16T10:00:03Z", `codex exec "echo"`) + "\n"
	if len(shortLine) >= len(partial) {
		t.Fatalf("expected shortLine (%d) < partial (%d)", len(shortLine), len(partial))
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(baseLine + shortLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if got := codexCallsOf(sess); len(got) != 2 || got[0].cmd != `codex exec "delta"` || got[1].cmd != `codex exec "echo"` {
		t.Fatalf("after partial truncation rewrite = %+v, want [delta, echo]", got)
	}
}

func TestScanCodexCallsEscapedNameAndSiblingNonStringCommand(t *testing.T) {
	t.Cleanup(func() {
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-escaped-sibling")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "w3-escaped-sibling.jsonl")
	escapedName := `{"timestamp":"2026-12-16T10:00:00Z","message":{"content":[{"type":"tool_use","id":"u-esc","name":"\u0042ash","input":{"command":"codex exec \"escaped\""}}]}}`
	siblingBadCmd := `{"timestamp":"2026-12-16T10:00:01Z","message":{"content":[{"type":"tool_use","id":"u-other","name":"CustomTool","input":{"command":["not","a","string"]}},{"type":"tool_use","id":"u-ok","name":"Bash","input":{"command":"codex exec \"sibling-ok\""}}]}}`
	writeLines(t, path, escapedName, siblingBadCmd)

	sess := &Session{ID: "claude:w3-escaped-sibling", Tool: ToolClaude, SessionID: "w3-escaped-sibling", TranscriptPath: path, State: StateRunning, LastActivityAt: time.Now().UnixMilli()}
	got := codexCallsOf(sess)
	if len(got) != 2 || got[0].cmd != `codex exec "escaped"` || got[1].cmd != `codex exec "sibling-ok"` {
		t.Fatalf("codexCallsOf = %+v, want [escaped, sibling-ok]", got)
	}
}

func TestCodexCallsConcurrentSliceIsolation(t *testing.T) {
	t.Cleanup(func() {
		codexCalls.Lock()
		delete(codexCalls.m, "claude:w3-conc-slice")
		codexCalls.Unlock()
	})

	dir := t.TempDir()
	path := filepath.Join(dir, "w3-conc-slice.jsonl")
	writeLines(t, path, codexBashLine("r0", "2026-12-16T10:00:00Z", `codex exec "call-0"`))
	sess := &Session{ID: "claude:w3-conc-slice", Tool: ToolClaude, SessionID: "w3-conc-slice", TranscriptPath: path, State: StateRunning, LastActivityAt: time.Now().UnixMilli()}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 15; i++ {
			appendTestLine(t, path, codexBashLine(fmt.Sprintf("r%d", i), fmt.Sprintf("2026-12-16T10:00:%02dZ", i), fmt.Sprintf(`codex exec "call-%d"`, i)))
			time.Sleep(time.Millisecond)
		}
	}()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				got := codexCallsOf(sess)
				for j := range got {
					got[j].cmd = "mutated-by-caller"
				}
			}
		}()
	}
	wg.Wait()

	final := codexCallsOf(sess)
	if len(final) != 16 {
		t.Fatalf("final call count = %d, want 16", len(final))
	}
	for _, c := range final {
		if c.cmd == "mutated-by-caller" {
			t.Fatalf("caller mutation leaked into codexCalls cache: %+v", final)
		}
	}
}

func TestCachedThreadsResponseSingleflightAndFilterParity(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevOrch, prevPane := store, orchMgr, paneRegistry
	store = NewStore()
	orchMgr = nil
	paneRegistry = NewPaneRegistry()
	thCache.Lock()
	prevFn, prevWait := threadsResponseFn, thFlightWaitHook
	clear(thCache.m)
	thCache.Unlock()
	thCacheBuilds.Store(0)

	nowMs := time.Now().UnixMilli()
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "sf-p1", Cwd: "/work/sf", HasCwd: true, State: StateRunning, HasState: true, StartedAtOverride: nowMs - 60_000, LastActivityAtOverride: nowMs})
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "sf-c1", Cwd: "/work/sf", HasCwd: true, State: StateCompleted, HasState: true, StartedAtOverride: nowMs - 30_000, LastActivityAtOverride: nowMs - 10_000})
	childCache.Lock()
	childCache.at = nowMs
	childCache.links = []ChildLink{{Parent: "claude:sf-p1", Child: "codex:sf-c1", Kind: "delegated", Ts: nowMs - 30_000}}
	childCache.Unlock()

	t.Cleanup(func() {
		thCache.Lock()
		threadsResponseFn = prevFn
		thFlightWaitHook = prevWait
		clear(thCache.m)
		thCache.Unlock()
		childCache.Lock()
		childCache.links = nil
		childCache.Unlock()
		store, orchMgr, paneRegistry = prevStore, prevOrch, prevPane
	})

	for _, driven := range []bool{false, true} {
		thCache.Lock()
		clear(thCache.m)
		entered := make(chan struct{})
		release := make(chan struct{})
		var waitersReady sync.WaitGroup
		waitersReady.Add(3)
		threadsResponseFn = func(all, drv bool) map[string]any {
			close(entered)
			<-release
			return threadsResponse(all, drv)
		}
		thFlightWaitHook = func() { waitersReady.Done() }
		thCache.Unlock()
		thCacheBuilds.Store(0)

		results := make([]map[string]any, 4)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[0] = cachedThreadsResponse(true, driven)
		}()
		<-entered

		combos := []bool{false, true, false}
		for i, all := range combos {
			idx := i + 1
			a := all
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[idx] = cachedThreadsResponse(a, driven)
			}()
		}
		waitersReady.Wait()
		close(release)
		wg.Wait()

		if got := thCacheBuilds.Load(); got != 1 {
			t.Fatalf("driven=%v singleflight builds = %d, want 1", driven, got)
		}
		allRows := results[0]["threads"].([]ThreadV3)
		topRows := results[1]["threads"].([]ThreadV3)
		if len(allRows) != 2 || len(topRows) != 1 || topRows[0].ID != "claude:sf-p1" {
			t.Fatalf("driven=%v unexpected rows: all=%d top=%d", driven, len(allRows), len(topRows))
		}
		wantTop := threadsResponse(false, driven)
		if !reflect.DeepEqual(results[1], wantTop) {
			t.Fatalf("driven=%v filterTopThreadsResponse mismatch\ngot:  %+v\nwant: %+v", driven, results[1], wantTop)
		}
	}
}

func TestCachedThreadsResponseMidFlightMutationRebuilds(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevOrch, prevPane := store, orchMgr, paneRegistry
	store = NewStore()
	orchMgr = nil
	paneRegistry = NewPaneRegistry()
	thCache.Lock()
	prevFn, prevWait := threadsResponseFn, thFlightWaitHook
	clear(thCache.m)
	thCache.Unlock()
	thCacheBuilds.Store(0)

	nowMs := time.Now().UnixMilli()
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "mf-1", Cwd: "/work/mf", HasCwd: true, State: StateIdle, HasState: true, StartedAtOverride: nowMs - 10_000, LastActivityAtOverride: nowMs})

	t.Cleanup(func() {
		thCache.Lock()
		threadsResponseFn = prevFn
		thFlightWaitHook = prevWait
		clear(thCache.m)
		thCache.Unlock()
		store, orchMgr, paneRegistry = prevStore, prevOrch, prevPane
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var waiterReady sync.WaitGroup
	waiterReady.Add(1)
	var buildCalls atomic.Int32

	thCache.Lock()
	threadsResponseFn = func(all, driven bool) map[string]any {
		if buildCalls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return threadsResponse(all, driven)
	}
	thFlightWaitHook = func() { waiterReady.Done() }
	thCache.Unlock()

	var res1, res2 map[string]any
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		res1 = cachedThreadsResponse(true, false)
	}()
	<-entered

	// Mutate store mid-flight before caller 2 enters.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "mf-2", Cwd: "/work/mf", HasCwd: true, State: StateRunning, HasState: true, StartedAtOverride: nowMs, LastActivityAtOverride: nowMs})

	wg.Add(1)
	go func() {
		defer wg.Done()
		res2 = cachedThreadsResponse(true, false)
	}()
	waiterReady.Wait()
	close(release)
	wg.Wait()

	if got := thCacheBuilds.Load(); got != 2 {
		t.Fatalf("mid-flight mutation builds = %d, want 2", got)
	}
	if _, ok := findThreadV3(res2, "claude:mf-2"); !ok {
		t.Fatalf("post-mutation caller did not see claude:mf-2: %+v", res2["threads"])
	}
	_ = res1
}

func TestOrchStoreWriteInvalidatesThreadsCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_MONITOR_HOME", dir)
	prevStore, prevOrch, prevPane := store, orchMgr, paneRegistry
	store = NewStore()
	paneRegistry = NewPaneRegistry()

	ostore, err := openOrchStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	appr := newApprovalStore(dir)
	mgr := newOrchManager(ostore, appr)
	orchMgr = mgr
	thCache.Lock()
	clear(thCache.m)
	thCache.Unlock()
	thCacheBuilds.Store(0)

	t.Cleanup(func() {
		mgr.Shutdown()
		_ = ostore.Close()
		if appr.db != nil {
			_ = appr.db.Close()
		}
		thCache.Lock()
		clear(thCache.m)
		thCache.Unlock()
		store, orchMgr, paneRegistry = prevStore, prevOrch, prevPane
	})

	_ = cachedThreadsResponse(true, false)
	builds1 := thCacheBuilds.Load()
	ver1 := thCacheVer.Load()
	_ = cachedThreadsResponse(true, false)
	if thCacheBuilds.Load() != builds1 {
		t.Fatalf("expected cache hit before orch write: builds=%d want %d", thCacheBuilds.Load(), builds1)
	}

	nowMs := time.Now().UnixMilli()
	if err := ostore.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{
			ID: "thr_w3_inv", Kind: "driven", Agent: "codex", Title: "Driven cache invalidation",
			Cwd: dir, Status: "running", CreatedAt: nowMs, UpdatedAt: nowMs,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if thCacheVer.Load() <= ver1 {
		t.Fatalf("OrchStore.write did not bump thCacheVer: before=%d after=%d", ver1, thCacheVer.Load())
	}

	res := cachedThreadsResponse(true, false)
	if thCacheBuilds.Load() != builds1+1 {
		t.Fatalf("expected cache rebuild after OrchStore.write: builds=%d want %d", thCacheBuilds.Load(), builds1+1)
	}
	row, ok := findThreadV3(res, "thr_w3_inv")
	if !ok || row.Status != "running" {
		t.Fatalf("driven thread missing or stale after write: ok=%v row=%+v", ok, row)
	}

	// Status transition to error must also show immediately.
	if err := ostore.write(func(tx *orchTx) error {
		th, err := tx.thread("thr_w3_inv")
		if err != nil {
			return err
		}
		th.Status = "error"
		th.Error = "failed step"
		th.UpdatedAt = nowMs + 1000
		return tx.putThread(th)
	}); err != nil {
		t.Fatal(err)
	}
	res2 := cachedThreadsResponse(true, false)
	row2, ok := findThreadV3(res2, "thr_w3_inv")
	if !ok || row2.Status != "error" || row2.Errors == 0 {
		t.Fatalf("driven thread error transition stale: ok=%v row=%+v", ok, row2)
	}
}

func TestConcurrentNowWorkSpansAndBuildTraceKeepsViewedSnapshot(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()

	dir := t.TempDir()
	rawID := "w3-now-view"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	now := time.Now().UTC()
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":%q,"message":{"role":"user","content":"recent work"}}`, now.Add(-2*time.Minute).Format(time.RFC3339Nano), rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":%q,"sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"nw1","name":"Bash","input":{"command":"ls"}}]}}`, now.Add(-110*time.Second).Format(time.RFC3339Nano), rawID),
		fmt.Sprintf(`{"type":"user","timestamp":%q,"sessionId":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"nw1","is_error":false,"content":"ok"}]}}`, now.Add(-105*time.Second).Format(time.RFC3339Nano), rawID),
	)
	sess := &Session{ID: id, Tool: ToolClaude, SessionID: rawID, Cwd: dir, State: StateRunning, TranscriptPath: path, LastActivityAt: now.UnixMilli()}
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, Cwd: dir, HasCwd: true, State: StateRunning, HasState: true, TranscriptPath: path, HasTranscript: true, LastActivityAtOverride: now.UnixMilli()})
	t.Cleanup(func() {
		cleanSessionTraceState(id)
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
	})

	// Prime summary so cachedSummary inside nowWorkSpans does not queue background work, then race traceFor directly.
	refreshSummary(sess)
	derivedCache.Lock()
	delete(derivedCache.m, id)
	derivedCache.Unlock()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				derivedCache.Lock()
				delete(derivedCache.m, id)
				derivedCache.Unlock()
				_ = nowWorkSpans(sess)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if buildTrace(sess) == nil {
					t.Errorf("buildTrace returned nil")
				}
			}
		}()
	}
	wg.Wait()

	if peekTrace(id) == nil || !traceViewed(id) {
		t.Fatal("concurrent nowWorkSpans evicted buildTrace(view=true) snapshot")
	}
}

func TestStoreThreadsChangedAndSeqMatrix(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	marks.Lock()
	prevMarks, prevLoaded := marks.m, marks.loaded
	marks.m = map[string]threadMark{}
	marks.loaded = true
	marks.Unlock()
	t.Cleanup(func() {
		marks.Lock()
		marks.m, marks.loaded = prevMarks, prevLoaded
		marks.Unlock()
	})

	s := NewStore()
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.Local).UnixMilli()
	rawID := "m1"
	id := sid(ToolClaude, rawID)

	s.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: rawID,
		Cwd: "/w/a", HasCwd: true, Pid: 100, HasPid: true,
		State: StateIdle, HasState: true,
		Message: "hi", HasMessage: true,
		FirstMessage: "first", HasFirst: true,
		Title: "t1", HasTitle: true,
		Model: "claude-sonnet-4", HasModel: true,
		TranscriptPath: "/tmp/a.jsonl", HasTranscript: true,
		StartedAtOverride: base, LastActivityAtOverride: base,
	})
	seq := s.ThreadsSeq()
	if seq == 0 {
		t.Fatal("initial upsert did not bump ThreadsSeq")
	}

	// No-op heartbeats and non-visible fields keep ThreadsSeq stable.
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 10_000})
	s.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: rawID,
		Branch: "feat", HasBranch: true, Mode: "plan", HasMode: true,
		FilesTouchedSet: 3, HasFiles: true, BgTasksSet: 1, HasBgTasks: true,
		CLIQueued: 2, HasCLIQueued: true, SubagentDelta: 1,
		ToolUsageDelta: map[string]int{"Read": 1},
		EventKind:      "PreToolUse", EventText: "Read",
		LastActivityAtOverride: base + 20_000,
	})
	if got := s.ThreadsSeq(); got != seq {
		t.Fatalf("no-op heartbeat/non-visible fields bumped ThreadsSeq: %d -> %d", seq, got)
	}

	// Cumulative 60s LastActivityAt drift via repeated 30s steps bumps every 60s.
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 30_000})
	if s.ThreadsSeq() != seq {
		t.Fatalf("+30s step bumped early: %d -> %d", seq, s.ThreadsSeq())
	}
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 60_000})
	if s.ThreadsSeq() != seq+1 {
		t.Fatalf("cumulative +60s drift did not bump ThreadsSeq: got %d want %d", s.ThreadsSeq(), seq+1)
	}
	seq = s.ThreadsSeq()
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 90_000})
	if s.ThreadsSeq() != seq {
		t.Fatalf("+30s after new anchor bumped early: %d -> %d", seq, s.ThreadsSeq())
	}
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 120_000})
	if s.ThreadsSeq() != seq+1 {
		t.Fatalf("second cumulative +60s drift did not bump ThreadsSeq: got %d want %d", s.ThreadsSeq(), seq+1)
	}
	seq = s.ThreadsSeq()

	// Crossing Done SettledAt wakes thread immediately even under 60s.
	yes := true
	applyMarks(markReq{IDs: []string{id}, Settled: &yes}, base+125_000)
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 124_000})
	if s.ThreadsSeq() != seq {
		t.Fatalf("activity <= SettledAt bumped early: %d -> %d", seq, s.ThreadsSeq())
	}
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, LastActivityAtOverride: base + 126_000})
	if s.ThreadsSeq() != seq+1 {
		t.Fatalf("crossing SettledAt did not bump ThreadsSeq: got %d want %d", s.ThreadsSeq(), seq+1)
	}
	seq = s.ThreadsSeq()

	// Crossing local midnight bumps ThreadsSeq even under 60s.
	beforeMid := time.Date(2026, 12, 16, 23, 59, 45, 0, time.Local).UnixMilli()
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "mid", Cwd: "/w/m", HasCwd: true, State: StateIdle, HasState: true, StartedAtOverride: beforeMid, LastActivityAtOverride: beforeMid})
	seq = s.ThreadsSeq()
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "mid", LastActivityAtOverride: beforeMid + 10_000})
	if s.ThreadsSeq() != seq {
		t.Fatalf("same-day +10s before midnight bumped early")
	}
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "mid", LastActivityAtOverride: beforeMid + 20_000})
	if s.ThreadsSeq() != seq+1 {
		t.Fatalf("local midnight crossing did not bump ThreadsSeq: got %d want %d", s.ThreadsSeq(), seq+1)
	}

	// Visible field matrix: every visible field change bumps ThreadsSeq with unchanged LastActivityAt.
	anchor := base + 126_000
	cases := []struct {
		name string
		in   UpsertInput
	}{
		{"Cwd", UpsertInput{Tool: ToolClaude, SessionID: rawID, Cwd: "/w/b", HasCwd: true, LastActivityAtOverride: anchor}},
		{"FirstMessage", UpsertInput{Tool: ToolClaude, SessionID: rawID, FirstMessage: "first2", HasFirst: true, LastActivityAtOverride: anchor}},
		{"Title", UpsertInput{Tool: ToolClaude, SessionID: rawID, Title: "t2", HasTitle: true, LastActivityAtOverride: anchor}},
		{"TranscriptPath", UpsertInput{Tool: ToolClaude, SessionID: rawID, TranscriptPath: "/tmp/b.jsonl", HasTranscript: true, LastActivityAtOverride: anchor}},
		{"StartedAt", UpsertInput{Tool: ToolClaude, SessionID: rawID, StartedAtOverride: base + 1000, LastActivityAtOverride: anchor}},
		{"Pid", UpsertInput{Tool: ToolClaude, SessionID: rawID, Pid: 200, HasPid: true, LastActivityAtOverride: anchor}},
		{"StateRunning", UpsertInput{Tool: ToolClaude, SessionID: rawID, State: StateRunning, HasState: true, LastActivityAtOverride: anchor}},
		{"RunningEventText", UpsertInput{Tool: ToolClaude, SessionID: rawID, EventKind: "PreToolUse", EventText: "Edit file.go", LastActivityAtOverride: anchor}},
		{"StatePermission", UpsertInput{Tool: ToolClaude, SessionID: rawID, State: StateAwaitingPermission, HasState: true, PermissionMessage: "allow rm?", HasPerm: true, LastActivityAtOverride: anchor}},
		{"PermissionMessage", UpsertInput{Tool: ToolClaude, SessionID: rawID, State: StateAwaitingPermission, HasState: true, PermissionMessage: "allow git push?", HasPerm: true, LastActivityAtOverride: anchor}},
		{"LastMessage", UpsertInput{Tool: ToolClaude, SessionID: rawID, Message: "updated msg", HasMessage: true, LastActivityAtOverride: anchor}},
		{"Model", UpsertInput{Tool: ToolClaude, SessionID: rawID, Model: "claude-opus-5", HasModel: true, LastActivityAtOverride: anchor}},
		{"MessageCount", UpsertInput{Tool: ToolClaude, SessionID: rawID, IncrementMsg: true, LastActivityAtOverride: anchor}},
		{"Tokens", UpsertInput{Tool: ToolClaude, SessionID: rawID, Tokens: &TokenUsage{Input: 42, Output: 7}, LastActivityAtOverride: anchor}},
	}
	for _, tc := range cases {
		before := s.ThreadsSeq()
		s.Upsert(tc.in)
		if s.ThreadsSeq() != before+1 {
			t.Errorf("visible field %s did not bump ThreadsSeq: %d -> %d", tc.name, before, s.ThreadsSeq())
		}
	}

	// Remove bumps ThreadsSeq and clears lastThreadsAct entry.
	beforeRemove := s.ThreadsSeq()
	s.Remove(ToolClaude, rawID)
	if s.ThreadsSeq() != beforeRemove+1 {
		t.Fatalf("Remove did not bump ThreadsSeq: %d -> %d", beforeRemove, s.ThreadsSeq())
	}
	s.mu.Lock()
	_, stillTracked := s.lastThreadsAct[id]
	s.mu.Unlock()
	if stillTracked {
		t.Fatalf("Remove leaked lastThreadsAct[%s]", id)
	}
}

func TestCapClaudeParsersRunningPriorityAndDecayRefresh(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()
	traceCache.mu.Lock()
	prevTraces := traceCache.m
	traceCache.m = map[string]*traceCacheEntry{}
	traceCache.mu.Unlock()
	claudeParsers.mu.Lock()
	prevParsers := claudeParsers.m
	claudeParsers.m = map[string]*claudeParserEntry{}
	claudeParsers.mu.Unlock()
	t.Cleanup(func() {
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
		traceCache.mu.Lock()
		traceCache.m = prevTraces
		traceCache.mu.Unlock()
		claudeParsers.mu.Lock()
		claudeParsers.m = prevParsers
		claudeParsers.mu.Unlock()
	})

	now := time.Now()
	nowMs := now.UnixMilli()
	addEntry := func(rawID string, state State, lastUse time.Time) string {
		id := sid(ToolClaude, rawID)
		store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: rawID, Cwd: "/w", HasCwd: true, State: state, HasState: true, LastActivityAtOverride: nowMs})
		claudeParsers.mu.Lock()
		claudeParsers.m[id] = &claudeParserEntry{lastUse: lastUse, running: state == StateRunning}
		claudeParsers.mu.Unlock()
		return id
	}

	r0 := addEntry("r0", StateRunning, now.Add(-10*time.Minute))
	d0 := addEntry("d0", StateRunning, now.Add(-9*time.Minute))
	idleIDs := make([]string, 0, maxClaudeParsers+1)
	for i := 0; i < maxClaudeParsers+1; i++ {
		idleIDs = append(idleIDs, addEntry(fmt.Sprintf("i%02d", i), StateIdle, now.Add(-8*time.Minute+time.Duration(i)*10*time.Second)))
	}

	// Running entries survive over newer non-running entries in capClaudeParsersLocked.
	claudeParsers.mu.Lock()
	dropped := capClaudeParsersLocked("")
	hasR0 := claudeParsers.m[r0] != nil
	hasD0 := claudeParsers.m[d0] != nil
	hasOldestIdle := claudeParsers.m[idleIDs[0]] != nil
	gotLen := len(claudeParsers.m)
	claudeParsers.mu.Unlock()
	if dropped != 3 || gotLen != maxClaudeParsers || !hasR0 || !hasD0 || hasOldestIdle {
		t.Fatalf("running priority failed: dropped=%d len=%d r0=%v d0=%v oldestIdle=%v", dropped, gotLen, hasR0, hasD0, hasOldestIdle)
	}

	// Decay d0 in store to StateIdle while claudeParserEntry.running stays stale true; evictIdleTraces must refresh and evict d0.
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "d0", State: StateIdle, HasState: true, LastActivityAtOverride: nowMs})
	iNew := addEntry("iNew", StateIdle, now.Add(-1*time.Minute))

	evictIdleTraces(now)
	claudeParsers.mu.Lock()
	hasR0After := claudeParsers.m[r0] != nil
	hasD0After := claudeParsers.m[d0] != nil
	hasNewAfter := claudeParsers.m[iNew] != nil
	lenAfter := len(claudeParsers.m)
	claudeParsers.mu.Unlock()
	if lenAfter != maxClaudeParsers || !hasR0After || hasD0After || !hasNewAfter {
		t.Fatalf("decay refresh failed: len=%d r0=%v d0=%v iNew=%v", lenAfter, hasR0After, hasD0After, hasNewAfter)
	}
}

func TestChildrenLiveRetentionInKeepClaudeParserAndDropTrace(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	prevStore, prevHost, prevPane := store, hostRegistry, paneRegistry
	store = NewStore()
	hostRegistry = nil
	paneRegistry = NewPaneRegistry()
	t.Cleanup(func() {
		store, hostRegistry, paneRegistry = prevStore, prevHost, prevPane
	})

	_, sess := writeClaudeFixture(t)
	t.Cleanup(func() { cleanSessionTraceState(sess.ID) })

	now := time.Now()
	st, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if buildClaudeTraceIncremental(sess, st) == nil {
		t.Fatal("buildClaudeTraceIncremental returned nil")
	}
	// Make parent cold >15m, unhosted, and unviewed while subagent transcript is fresh.
	sess.State = StateCompleted
	sess.LastActivityAt = now.Add(-30 * time.Minute).UnixMilli()

	if !keepClaudeParser(sess, now) {
		t.Fatal("keepClaudeParser returned false for cold parent with live subagents")
	}
	if dropped := dropTrace(sess.ID); dropped {
		t.Fatal("dropTrace deleted parser with live subagents")
	}
	claudeParsers.mu.Lock()
	pe := claudeParsers.m[sess.ID]
	claudeParsers.mu.Unlock()
	if pe == nil {
		t.Fatal("parser missing after dropTrace despite live subagents")
	}

	// Past childStaleAfter, keepClaudeParser returns false and dropTrace deletes the parser.
	if keepClaudeParser(sess, now.Add(childStaleAfter+time.Minute)) {
		t.Fatal("keepClaudeParser returned true after children went stale")
	}
	pe.mu.Lock()
	staleMod := now.Add(-childStaleAfter - time.Minute)
	for _, p := range pe.p.order {
		pe.p.files[p].mod = staleMod
	}
	pe.mu.Unlock()
	if dropped := dropTrace(sess.ID); !dropped {
		t.Fatal("dropTrace did not delete parser after children went stale")
	}
	claudeParsers.mu.Lock()
	gone := claudeParsers.m[sess.ID] == nil
	claudeParsers.mu.Unlock()
	if !gone {
		t.Fatal("parser still present after dropTrace with stale children")
	}
}

func TestTraceOneShotDoesNotPolluteCaches(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	dir := t.TempDir()
	rawID := "w3-oneshot"
	id := sid(ToolClaude, rawID)
	path := filepath.Join(dir, rawID+".jsonl")
	writeLines(t, path,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-12-16T09:00:00Z","sessionId":%q,"message":{"role":"user","content":"one shot prompt"}}`, rawID),
		fmt.Sprintf(`{"type":"assistant","timestamp":"2026-12-16T09:00:01Z","sessionId":%q,"message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"one shot reply"}]}}`, rawID),
	)
	sess := &Session{ID: id, Tool: ToolClaude, SessionID: rawID, Cwd: dir, State: StateCompleted, TranscriptPath: path}
	t.Cleanup(func() { cleanSessionTraceState(id) })

	tr := traceOneShot(sess, nil)
	if tr == nil || len(tr.Spans) == 0 {
		t.Fatalf("traceOneShot returned %+v, want non-empty trace", tr)
	}
	if peekTrace(id) != nil {
		t.Fatal("traceOneShot inserted trace into traceCache")
	}
	claudeParsers.mu.Lock()
	_, inParsers := claudeParsers.m[id]
	claudeParsers.mu.Unlock()
	if inParsers {
		t.Fatal("traceOneShot inserted parser into claudeParsers")
	}
}
