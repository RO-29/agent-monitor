package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
		dropTrace(sess.ID)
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
		dropTrace(sess.ID)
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
