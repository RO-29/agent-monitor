package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestPeerViewedIDsAndThreadWait(t *testing.T) {
	now := time.Now()
	t.Cleanup(func() {
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	setViewing("tab-a", []string{"@mini:claude:p1", "claude:local", "@bad", "@mini:ot_9"}, now)
	got := peerViewedIDs(now)
	if len(got) != 1 || !slices.Equal(got["mini"], []string{"claude:p1", "ot_9"}) {
		t.Fatalf("peerViewedIDs = %v", got)
	}
	if ids := viewedIDs(now); !slices.Equal(ids, []string{"claude:local"}) {
		t.Fatalf("viewedIDs kept peer ids: %v", ids)
	}

	srv := httptest.NewServer(http.HandlerFunc(serveThreadWait))
	defer srv.Close()
	done := make(chan string, 1)
	go func() {
		resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"client":"x","ids":["claude:w1"]}`))
		if err != nil {
			done <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		done <- string(b)
	}()
	for threadWaiterCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	wakeThreadWaiters(threadChange{ID: "claude:other", Parts: []string{"items"}})
	wakeThreadWaiters(threadChange{ID: "claude:w1", Parts: []string{"queue"}})
	if b := <-done; !strings.Contains(b, `"id":"claude:w1"`) || strings.Contains(b, "claude:other") {
		t.Fatalf("thread-wait answered %s", b)
	}
}

func TestThreadPushWakesImmediatelyOnUpsertAndFileWrite(t *testing.T) {
	oldStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() {
		store = oldStore
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})

	dir := t.TempDir()
	select {
	case <-threadPushWakeCh:
	default:
	}
	tp := filepath.Join(dir, "live.jsonl")
	if err := os.WriteFile(tp, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "tp-live-1",
		State: StateRunning, HasState: true,
		TranscriptPath: tp, HasTranscript: true,
		LastActivityAtOverride: time.Now().UnixMilli(),
	})

	if got := transcriptOfSession("claude:tp-live-1"); got != tp {
		t.Fatalf("transcriptOfSession = %q, want %q", got, tp)
	}

	gotEvents := make(chan V3Event, 8)
	unsub := v3Bus.subscribe(func(e V3Event) {
		gotEvents <- e
	})
	defer unsub()

	setViewing("tab-fast", []string{"claude:tp-live-1"}, time.Now())
	select {
	case <-threadPushWakeCh:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("expected setViewing to wake threadPushWakeCh")
	}
	last, running := checkThreadPush(map[string]map[string]string{})
	if !running {
		t.Fatal("expected running=true for active viewed thread")
	}
	select {
	case ev := <-gotEvents:
		if ev["kind"] != "thread" || ev["id"] != "claude:tp-live-1" {
			t.Fatalf("unexpected initial baseline event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected initial baseline thread push event on first view")
	}

	// Simulate an assistant write followed by Upsert + immediate checkThreadPush.
	if err := os.WriteFile(tp, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"+`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"streamed"}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "tp-live-1",
		State: StateRunning, HasState: true,
		Message: "streamed", HasMessage: true,
	})
	select {
	case <-threadPushWakeCh:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("expected store.Upsert to wake threadPushWakeCh while viewing")
	}
	checkThreadPush(last)

	select {
	case ev := <-gotEvents:
		if ev["kind"] != "thread" || ev["id"] != "claude:tp-live-1" {
			t.Fatalf("unexpected v3 event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected immediate thread push event on transcript change")
	}
}

func TestThreadPushMultiMemberRootTracksChildUpdates(t *testing.T) {
	oldStore := store
	st := NewStore()
	store = st
	reset := func() {
		searchCache.mu.Lock()
		searchCache.storePtr = nil
		searchCache.threadOf = nil
		searchCache.members = nil
		searchCache.linkageSeq = 0
		searchCache.mu.Unlock()
	}
	reset()
	t.Cleanup(func() {
		store = oldStore
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
		reset()
		chainRefCache.mu.Lock()
		clear(chainRefCache.m)
		chainRefCache.mu.Unlock()
	})

	dir := t.TempDir()
	tpRoot := filepath.Join(dir, "root.jsonl")
	tpChild := filepath.Join(dir, "child.jsonl")
	if err := os.WriteFile(tpRoot, []byte(`{"type":"user","message":{"role":"user","content":"root"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tpChild, []byte(`{"type":"user","message":{"role":"user","content":"child"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UnixMilli()
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "mm-root",
		Cwd: dir, HasCwd: true,
		FirstMessage: "Start HANDOFF_MM.md", HasFirst: true,
		TranscriptPath: tpRoot, HasTranscript: true,
		State: StateCompleted, HasState: true,
		StartedAtOverride: nowMs - 20_000, LastActivityAtOverride: nowMs - 10_000,
	})
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "mm-child",
		Cwd: dir, HasCwd: true,
		FirstMessage: "Continue HANDOFF_MM.md", HasFirst: true,
		TranscriptPath: tpChild, HasTranscript: true,
		State: StateRunning, HasState: true,
		StartedAtOverride: nowMs - 5_000, LastActivityAtOverride: nowMs,
	})

	gotEvents := make(chan V3Event, 8)
	unsub := v3Bus.subscribe(func(e V3Event) { gotEvents <- e })
	defer unsub()

	setViewing("tab-mm", []string{"claude:mm-root"}, time.Now())
	last, running := checkThreadPush(map[string]map[string]string{})
	if !running {
		t.Fatal("expected running=true for active child in viewed root thread")
	}
	select {
	case <-gotEvents:
	case <-time.After(time.Second):
		t.Fatal("expected initial baseline event")
	}

	if err := os.WriteFile(tpChild, []byte(`{"type":"user","message":{"role":"user","content":"child"}}`+"\n"+`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"next"}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkThreadPush(last)
	select {
	case ev := <-gotEvents:
		if ev["kind"] != "thread" || ev["id"] != "claude:mm-root" {
			t.Fatalf("unexpected child-update event on root: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected root thread push when child transcript changes")
	}
}

func TestThreadPushEmitsQueueOnActivityChange(t *testing.T) {
	_, f := setupCLITest(t)
	oldStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() {
		store = oldStore
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	dir := t.TempDir()
	tp := filepath.Join(dir, "act.jsonl")
	if err := os.WriteFile(tp, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "tp-act-1",
		State: StateRunning, HasState: true,
		TranscriptPath: tp, HasTranscript: true,
		LastActivityAtOverride: time.Now().UnixMilli(),
	})
	scr1 := "  Running deploy · 10s\n  ⎿  $ deploy.sh (10s · 2 lines)\n\n✢ Thinking… (10s)\n" + cliRule + "\n❯ \n" + cliRule + "\n  Opus 5.5\n"
	scr2 := "  Running deploy · 15s\n  ⎿  $ deploy.sh (15s · 9 lines)\n\n✢ Thinking… (15s)\n" + cliRule + "\n❯ \n" + cliRule + "\n  Opus 5.5\n"
	f.tgt = "%9"
	f.screens = []string{scr1}

	gotEvents := make(chan V3Event, 8)
	unsub := v3Bus.subscribe(func(e V3Event) { gotEvents <- e })
	defer unsub()

	setViewing("tab-act", []string{"claude:tp-act-1"}, time.Now())
	last, _ := checkThreadPush(map[string]map[string]string{})
	select {
	case <-gotEvents:
	case <-time.After(time.Second):
		t.Fatal("expected initial baseline event")
	}

	// Only activity and live tool output change; statusLine and queue items stay identical.
	f.screens = []string{scr2}
	checkThreadPush(last)
	select {
	case ev := <-gotEvents:
		parts, _ := ev["parts"].([]string)
		if ev["id"] != "claude:tp-act-1" || !slices.Contains(parts, "queue") {
			t.Fatalf("expected queue push on activity change, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected thread push when activity/activityDetail changed")
	}

	// Non-Claude reachable session (errCLINotSupported) still pushes queue on activity change.
	st.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: "tp-codex-1",
		State: StateRunning, HasState: true,
		TranscriptPath: tp, HasTranscript: true,
		LastActivityAtOverride: time.Now().UnixMilli(),
	})
	f.screens = []string{"• Running go test ./...\n  └ ok a\n\n• Working (8s • esc to interrupt)\n› \n"}
	setViewing("tab-act", []string{"codex:tp-codex-1"}, time.Now())
	last, _ = checkThreadPush(map[string]map[string]string{})
	select {
	case <-gotEvents:
	case <-time.After(time.Second):
		t.Fatal("expected initial codex baseline event")
	}
	f.screens = []string{"• Running go test ./...\n  └ ok b\n\n• Working (12s • esc to interrupt)\n› \n"}
	checkThreadPush(last)
	select {
	case ev := <-gotEvents:
		parts, _ := ev["parts"].([]string)
		if ev["id"] != "codex:tp-codex-1" || !slices.Contains(parts, "queue") {
			t.Fatalf("expected codex queue push on activity change, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected codex thread push when activity/activityDetail changed")
	}
}
