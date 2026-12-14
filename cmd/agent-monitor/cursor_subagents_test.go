package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCursorSubagentParent(t *testing.T) {
	val := `{"name":"Neon US prod Firestore audit","subagentInfo":{"subagentType":3,"parentComposerId":"p-123"}}`
	n, p := cursorSubagentParent(val)
	if n != "Neon US prod Firestore audit" || p != "p-123" {
		t.Fatalf("got %q %q", n, p)
	}
	if _, p := cursorSubagentParent(`{"name":"top"}`); p != "" {
		t.Fatalf("parent %q", p)
	}
	if n, p := cursorSubagentParent(`not json`); n != "" || p != "" {
		t.Fatal("bad json")
	}
}

func TestCursorSubagentPendingApprovalAppearsOnParentAndTargetsParent(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	now := time.Now().UnixMilli()
	parID, subID, doneID, archParID, archSubID := "par-subwait-1", "sub-subwait-1", "sub-done-1", "par-arch-1", "sub-arch-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// Live parent chat with running task_v2 and blocked subagent (lastUpdatedAt NULL, matching Cursor Glass).
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Agent monitor code","hasBlockingPendingActions":true}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Install updated iOS app via build Mac","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-subwait-1","rootParentConversationId":"par-subwait-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Finished worker","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-subwait-1","rootParentConversationId":"par-subwait-1"}}'),
		(?, '', ?, ?, 1, 0, ?, ?, '{"name":"Archived parent"}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Archived sub","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-arch-1","rootParentConversationId":"par-arch-1"}}')`,
		parID, now-60_000, now-5_000, now-5_000, now-5_000,
		subID, now-30_000, now-30_000,
		doneID, now-40_000, now-40_000,
		archParID, now-60_000, now-5_000, now-5_000, now-5_000,
		archSubID, now-20_000, now-20_000,
	); err != nil {
		t.Fatal(err)
	}
	putKV("composerData:"+parID, map[string]any{"status": "completed"})
	putKV("composerData:"+subID, map[string]any{"status": "aborted"})
	putKV("composerData:"+doneID, map[string]any{"status": "completed"})
	putKV("composerConvHeaders:"+parID+":000000", []cursorBubbleHead{{BubbleID: "t-task", Type: 2}})
	putKV("bubbleId:"+parID+":t-task", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "task_v2",
			"status":         "loading",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": subID},
		},
	})
	pendingSSH := map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"rawArgs":        "",
			"params":         `{"command":"ssh dev@example.test echo ok"}`,
			"additionalData": map[string]any{"status": "pending", "blockReason": "Not in allowlist: ssh"},
		},
	}
	putKV("composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "b-ssh", Type: 2}})
	putKV("bubbleId:"+subID+":b-ssh", pendingSSH)
	putKV("composerConvHeaders:"+archSubID+":000000", []cursorBubbleHead{{BubbleID: "b-arch", Type: 2}})
	putKV("bubbleId:"+archSubID+":b-arch", pendingSSH)

	clearCursorWaitCache()
	clearCursorSubStateCache()
	t.Cleanup(func() {
		clearCursorWaitCache()
		clearCursorSubStateCache()
		cancelCursorAfter(parID)
		cancelCursorAfter(subID)
		cursorDismissed.Lock()
		delete(cursorDismissed.m, parID)
		delete(cursorDismissed.at, parID)
		delete(cursorDismissed.fps, parID)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+parID+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "sub-ans-bridge")
		deskAX.Unlock()
	})

	waits := cursorWaiting(true)
	if len(waits) != 1 {
		t.Fatalf("cursorWaiting len = %d, want 1: %+v", len(waits), waits)
	}
	if waits[0].ID != parID || waits[0].SubagentID != subID || waits[0].Name != "Agent monitor code" {
		t.Fatalf("unexpected cursorWait target: %+v", waits[0])
	}
	if !strings.Contains(waits[0].Message, "[Install updated iOS app via build Mac]") || !strings.Contains(waits[0].Message, "ssh dev@example.test") {
		t.Fatalf("unexpected cursorWait message: %q", waits[0].Message)
	}

	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 || items[0].SessionID != "cursor:"+parID || items[0].Key != "cw:"+parID+":"+subID {
		t.Fatalf("unexpected needsYouCursor items: %+v", items)
	}
	// Subagent hold deduplicates the prompt; parent hold must not hide a subagent prompt.
	if got := needsYouCursor(map[string]bool{"cursor:" + subID: true}); len(got) != 0 {
		t.Fatalf("subagent hold did not deduplicate prompt: %+v", got)
	}
	if got := needsYouCursor(map[string]bool{"cursor:" + parID: true}); len(got) != 1 {
		t.Fatalf("parent hold hid subagent prompt: %+v", got)
	}

	// Answering the prompt via desk AX must target the parent chat window, not the subagent id.
	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	var gotOp deskAXOp
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"sub-ans-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil && len(resp.Ops) > 0 {
			gotOp = resp.Ops[0]
			rb, _ := json.Marshal(map[string]any{"id": gotOp.ID, "ok": true})
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX bridge did not become ready")
	}

	code, err := cursorAnswerWait("cursor:"+parID, "yes", items[0].PromptKey)
	if err != nil || code != http.StatusOK {
		t.Fatalf("cursorAnswerWait failed: code=%d err=%v", code, err)
	}
	<-pollDone
	if gotOp.Op != "accept" || gotOp.ComposerID != parID || gotOp.Title != "Agent monitor code" {
		t.Fatalf("deskAX op targeted wrong chat: %+v", gotOp)
	}
}

func TestCursorMultipleSubagentWaitsDismissIndependentlyAndAfterDecisionTargetsParent(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	now := time.Now().UnixMilli()
	parID, subA, subB := "par-multi-1", "sub-multi-a", "sub-multi-b"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent multi"}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Worker A","subagentInfo":{"parentComposerId":"par-multi-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Worker B","subagentInfo":{"parentComposerId":"par-multi-1"}}')`,
		parID, now-60_000, now-2_000, now-2_000, now-2_000,
		subA, now-20_000, now-20_000,
		subB, now-10_000, now-10_000,
	); err != nil {
		t.Fatal(err)
	}
	putKV("composerConvHeaders:"+subA+":000000", []cursorBubbleHead{{BubbleID: "ba", Type: 2}})
	putKV("bubbleId:"+subA+":ba", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "params": `{"command":"ssh host-a"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	putKV("composerConvHeaders:"+subB+":000000", []cursorBubbleHead{{BubbleID: "bb", Type: 2}})
	putKV("bubbleId:"+subB+":bb", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "run_terminal_command_v2", "status": "loading", "params": `{"command":"ssh host-b"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})

	oldInterval, oldMax := cursorAfterPollInterval, cursorAfterPollMax
	cursorAfterPollInterval = 15 * time.Millisecond
	cursorAfterPollMax = 12
	cursorDesktopRulesCache.Lock()
	cursorDesktopRulesCache.at = time.Time{}
	cursorDesktopRulesCache.Unlock()
	clearCursorWaitCache()
	t.Cleanup(func() {
		cancelCursorAfter(parID)
		cancelCursorAfter(subA)
		cancelCursorAfter(subB)
		cursorAfterWG.Wait()
		cursorAfterPollInterval = oldInterval
		cursorAfterPollMax = oldMax
		clearCursorWaitCache()
		cursorDesktopRulesCache.Lock()
		cursorDesktopRulesCache.at = time.Time{}
		cursorDesktopRulesCache.Unlock()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, parID)
		delete(cursorDismissed.at, parID)
		delete(cursorDismissed.fps, parID)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+parID+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "parent-isolation-bridge")
		delete(deskAX.clients, "multi-after-bridge")
		deskAX.Unlock()
	})

	items := needsYouCursor(map[string]bool{})
	if len(items) != 2 {
		t.Fatalf("expected 2 subagent prompts, got %d: %+v", len(items), items)
	}
	var itemA, itemB NeedsYouItem
	for _, it := range items {
		if it.Key == "cw:"+parID+":"+subA {
			itemA = it
		} else if it.Key == "cw:"+parID+":"+subB {
			itemB = it
		}
	}
	if itemA.PromptKey == "" || itemB.PromptKey == "" {
		t.Fatalf("missing expected keys: %+v", items)
	}

	// Answering one of two live sibling prompts must require target matching and send hints over proto>=2.
	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	waitWatcherGone := func(raw string) bool {
		end := time.Now().Add(2 * time.Second)
		for time.Now().Before(end) {
			cursorAfterMu.Lock()
			active := cursorAfterMu.gen[raw] != 0
			cursorAfterMu.Unlock()
			if !active {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}

	var multiOp deskAXOp
	multiCtx, cancelMulti := context.WithCancel(context.Background())
	multiDone := make(chan struct{})
	go func() {
		defer close(multiDone)
		body := bytes.NewBufferString(`{"appId":"multi-proto2-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body).WithContext(multiCtx))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil && len(resp.Ops) > 0 {
			multiOp = resp.Ops[0]
			rb, _ := json.Marshal(map[string]any{"id": multiOp.ID, "ok": true})
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
		}
	}()
	t.Cleanup(func() {
		cancelMulti()
		<-multiDone
		deskAX.Lock()
		delete(deskAX.clients, "multi-proto2-bridge")
		deskAX.Unlock()
	})
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if code, err := cursorAnswerWait("cursor:"+parID, "yes", itemA.PromptKey); err != nil || code != http.StatusOK {
		t.Fatalf("multi-prompt answer A failed: code=%d err=%v", code, err)
	}
	<-multiDone
	if !multiOp.RequireMatch || multiOp.ComposerID != parID || len(multiOp.Match) == 0 || !strings.Contains(strings.Join(multiOp.Match, " "), "ssh host-a") {
		t.Fatalf("multi-prompt op missing target match hints: %+v", multiOp)
	}
	deskAX.Lock()
	delete(deskAX.clients, "multi-proto2-bridge")
	deskAX.Unlock()

	rem := needsYouCursor(map[string]bool{})
	if len(rem) != 1 || rem[0].Key != itemB.Key {
		t.Fatalf("after answering A, got %+v", rem)
	}

	// Allowing a parent hook must NEVER auto-approve an unrelated child prompt under that parent.
	deskAX.Lock()
	deskAX.clients["parent-isolation-bridge"] = &deskAXClient{axTrusted: true, cursorRunning: true, proto: 2, seen: time.Now(), wake: make(chan struct{}, 1)}
	deskAX.Unlock()
	cursorAfterDecision(hookCursor, &Approval{SessionID: "cursor:" + parID}, approvalDecision{Behavior: "allow"})
	if !waitWatcherGone(parID) {
		cancelCursorAfter(parID)
		t.Fatal("parent cursorAfterDecision watcher did not exit in time")
	}
	deskAX.Lock()
	parentOps := len(deskAX.clients["parent-isolation-bridge"].ops)
	delete(deskAX.clients, "parent-isolation-bridge")
	deskAX.Unlock()
	if parentOps != 0 {
		t.Fatalf("parent hook cursorAfterDecision queued %d op(s) for unrelated subagent B", parentOps)
	}

	// cursorAfterDecision for subagent B must send deskAX accept to the parent chat window with RequireMatch (A still in DB).
	var gotOp deskAXOp
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		body := bytes.NewBufferString(`{"appId":"multi-after-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body).WithContext(pollCtx))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil && len(resp.Ops) > 0 {
			gotOp = resp.Ops[0]
			rb, _ := json.Marshal(map[string]any{"id": gotOp.ID, "ok": true})
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
		}
	}()
	t.Cleanup(func() {
		cancelPoll()
		cancelCursorAfter(parID)
		cancelCursorAfter(subA)
		cancelCursorAfter(subB)
		<-pollDone
		cursorAfterWG.Wait()
	})
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	cursorAfterDecision(hookCursor, &Approval{SessionID: "cursor:" + subB}, approvalDecision{Behavior: "allow"})
	select {
	case <-pollDone:
	case <-time.After(3 * time.Second):
		t.Fatal("cursorAfterDecision did not trigger desk AX for subagent")
	}
	if gotOp.Op != "accept" || gotOp.ComposerID != parID || gotOp.Title != "Parent multi" || !gotOp.RequireMatch {
		t.Fatalf("cursorAfterDecision targeted wrong chat or missed RequireMatch: %+v", gotOp)
	}
	if !waitWatcherGone(subB) {
		t.Fatal("subagent B cursorAfterDecision watcher did not exit in time")
	}
	if remAfter := needsYouCursor(map[string]bool{}); len(remAfter) != 0 {
		t.Fatalf("expected subagent B dismissed after cursorAfterDecision, got %+v", remAfter)
	}
}

func TestCursorChatStateAndSendWithRunningSubagent(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	oldAway := cursorAway
	cursorAway = func(string) bool { return false }
	t.Cleanup(func() { cursorAway = oldAway })

	now := time.Now()
	parID, subID, staleParID, staleSubID := "par-run-sub", "sub-live-1", "par-stale-sub", "sub-stale-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent with worker"}'),
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Old parent"}')`,
		parID, now.UnixMilli()-60_000, now.UnixMilli()-5_000, now.UnixMilli()-5_000, now.UnixMilli()-5_000,
		staleParID, now.UnixMilli()-60_000, now.UnixMilli()-5_000, now.UnixMilli()-5_000, now.UnixMilli()-5_000,
	); err != nil {
		t.Fatal(err)
	}
	putKV("composerConvHeaders:"+parID+":000000", []cursorBubbleHead{{BubbleID: "b-task", Type: 2, CreatedAt: now.UTC().Format(time.RFC3339Nano)}})
	putKV("bubbleId:"+parID+":b-task", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "task_v2",
			"status":         "loading",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": subID},
		},
	})
	putKV("composerConvHeaders:"+staleParID+":000000", []cursorBubbleHead{{BubbleID: "b-old", Type: 2, CreatedAt: now.Add(-24 * time.Hour).UTC().Format(time.RFC3339Nano)}})
	putKV("bubbleId:"+staleParID+":b-old", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "task_v2",
			"status":         "loading",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": staleSubID},
		},
	})

	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: parID, State: StateIdle, HasState: true, TranscriptPath: cursorDeskPrefix + parID, HasTranscript: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subID, State: StateIdle, HasState: true, TranscriptPath: cursorDeskPrefix + subID, HasTranscript: true})
	cursorRecordSub(cursorSub{ID: subID, Parent: parID, Name: "Build worker", Type: "general-purpose", Started: now.UnixMilli()})

	deskAX.Lock()
	prevClients := deskAX.clients
	deskAX.clients = map[string]*deskAXClient{}
	deskAX.Unlock()

	clearCursorWaitCache()
	clearCursorSubStateCache()
	t.Cleanup(func() {
		clearCursorWaitCache()
		clearCursorSubStateCache()
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, subID)
		cursorSubs.mu.Unlock()
		cursorMsgs.Lock()
		delete(cursorMsgs.q, parID)
		cursorMsgs.Unlock()
		deskAX.Lock()
		deskAX.clients = prevClients
		deskAX.Unlock()
	})

	// Parent idle + deskAX off + running subagent must report running-queue and canSend=true.
	st := cursorChatState(parID)
	if st["subagentRunning"] != true || st["canSend"] != true || st["deliveryMode"] != "running-queue" {
		t.Fatalf("expected active subagent queue state, got %+v", st)
	}
	res, code, err := cursorSend(parID, "check build status")
	if err != nil || code != http.StatusOK || res != "queued" {
		t.Fatalf("cursorSend with running subagent: res=%q code=%d err=%v", res, code, err)
	}
	if got := stopCall(t, `{"conversation_id":"`+parID+`","status":"completed"}`)["followup_message"]; got != "check build status" {
		t.Fatalf("queued subagent follow-up not delivered on stop: %v", got)
	}
	kids := cursorChildren(watchedRef{ID: "cursor:" + parID, Tool: ToolCursor, RawID: parID})
	if kids.Count != 1 || kids.Children[0].Status != "running" {
		t.Fatalf("expected running child status from parent task_v2, got %+v", kids)
	}

	// Delivering a queued follow-up keeps the parent running, so running-queue still wins while parent runs.
	deskAX.Lock()
	deskAX.clients["state-bridge"] = &deskAXClient{axTrusted: true, cursorRunning: true, seen: time.Now()}
	deskAX.Unlock()
	if stRun := cursorChatState(parID); stRun["deliveryMode"] != "running-queue" || stRun["canSend"] != true {
		t.Fatalf("running parent should keep running-queue delivery, got %+v", stRun)
	}
	// Once the parent finishes its own turn (idle), desk-ax wins over running-queue while subagent stays active.
	_ = stopCall(t, `{"conversation_id":"`+parID+`","status":"completed"}`)
	stDesk := cursorChatState(parID)
	if stDesk["deskAx"] != true || stDesk["deliveryMode"] != "desk-ax" || stDesk["subagentRunning"] != true || stDesk["canSend"] != true {
		t.Fatalf("expected desk-ax delivery when idle parent has desk AX ready, got %+v", stDesk)
	}
	deskAX.Lock()
	delete(deskAX.clients, "state-bridge")
	deskAX.Unlock()

	// Stale loading task_v2 older than 12h must not keep a chat active.
	stOld := cursorChatState(staleParID)
	if stOld["subagentRunning"] != false || stOld["deliveryMode"] != "idle" || stOld["canSend"] != false {
		t.Fatalf("stale task_v2 should be idle, got %+v", stOld)
	}

	// Completing the task_v2 bubble transitions chat back to idle and child back to completed.
	putKV("bubbleId:"+parID+":b-task", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":           "task_v2",
			"status":         "completed",
			"additionalData": map[string]any{"status": "completed", "subagentComposerId": subID},
		},
	})
	clearCursorSubStateCache()
	stDone := cursorChatState(parID)
	if stDone["subagentRunning"] != false || stDone["deliveryMode"] != "idle" || stDone["canSend"] != false {
		t.Fatalf("expected idle after subagent completed, got %+v", stDone)
	}
	kidsDone := cursorChildren(watchedRef{ID: "cursor:" + parID, Tool: ToolCursor, RawID: parID})
	if kidsDone.Count != 1 || kidsDone.Children[0].Status != "completed" {
		t.Fatalf("expected completed child after task_v2 completed, got %+v", kidsDone)
	}
}

func TestCursorSubagentEdgeCasesFromReview(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	now := time.Now().UnixMilli()
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// 1) Multi-hop ancestry (root -> mid -> leaf) without rootParentConversationId and empty cursorSubs, plus cycle.
	rootID, midID, leafID := "par-hop-root", "sub-hop-mid", "sub-hop-leaf"
	cycA, cycB := "sub-cyc-a", "sub-cyc-b"
	// 2) Sibling legacy prompts with identical timestamp + sibling bubble wait under same parent.
	legPar, legA, legB, bubC := "par-leg-1", "sub-leg-a", "sub-leg-b", "sub-bub-c"
	// 3) Older waiting parent crowded by 90 newer finished subagents.
	oldPar := "par-crowd-old"

	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Hop Root"}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Hop Mid","subagentInfo":{"parentComposerId":"par-hop-root"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Hop Leaf","subagentInfo":{"parentComposerId":"sub-hop-mid"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Cyc A","subagentInfo":{"parentComposerId":"sub-cyc-b"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Cyc B","subagentInfo":{"parentComposerId":"sub-cyc-a"}}'),
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Legacy Parent","hasBlockingPendingActions":true}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Leg A","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-leg-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Leg B","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-leg-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Bub C","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-leg-1"}}'),
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Crowded Parent","hasBlockingPendingActions":true}')`,
		rootID, now-90_000, now-80_000, now-80_000, now-80_000,
		midID, now-70_000, now-70_000,
		leafID, now-60_000, now-60_000,
		cycA, now-50_000, now-50_000,
		cycB, now-50_000, now-50_000,
		legPar, now-40_000, now-30_000, now-30_000, now-30_000,
		legA, now-25_000, now-25_000,
		legB, now-25_000, now-25_000,
		bubC, now-20_000, now-20_000,
		oldPar, now-300_000, now-300_000, now-300_000, now-300_000,
	); err != nil {
		t.Fatal(err)
	}
	for i := range 90 {
		id := "sub-churn-" + string(rune('a'+(i%26))) + "-" + time.Duration(i).String()
		ts := now - int64(1000+i)
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Done churn","subagentInfo":{"parentComposerId":"par-hop-root"}}')`, id, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	pendingTool := func(cmd string) map[string]any {
		return map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name": "run_terminal_command_v2", "status": "loading", "params": `{"command":"` + cmd + `"}`,
				"additionalData": map[string]any{"status": "pending"},
			},
		}
	}
	putKV("composerConvHeaders:"+leafID+":000000", []cursorBubbleHead{{BubbleID: "b-leaf", Type: 2}})
	putKV("bubbleId:"+leafID+":b-leaf", pendingTool("echo leaf"))
	putKV("composerConvHeaders:"+cycA+":000000", []cursorBubbleHead{{BubbleID: "b-cyc", Type: 2}})
	putKV("bubbleId:"+cycA+":b-cyc", pendingTool("echo cyc"))
	putKV("composerData:"+legPar, map[string]any{"status": "running"})
	putKV("composerData:"+legA, map[string]any{"status": "running"})
	putKV("composerData:"+legB, map[string]any{"status": "running"})
	putKV("composerConvHeaders:"+bubC+":000000", []cursorBubbleHead{{BubbleID: "b-bubc", Type: 2}})
	putKV("bubbleId:"+bubC+":b-bubc", pendingTool("echo bubc"))
	putKV("composerConvHeaders:"+oldPar+":000000", []cursorBubbleHead{{BubbleID: "b-oldpar", Type: 2}})
	putKV("bubbleId:"+oldPar+":b-oldpar", pendingTool("echo oldpar"))

	clearCursorWaitCache()
	clearCursorSubStateCache()
	t.Cleanup(func() {
		clearCursorWaitCache()
		clearCursorSubStateCache()
		cursorDismissed.Lock()
		for _, k := range []string{rootID, legPar, oldPar, "cap-test"} {
			delete(cursorDismissed.m, k)
			delete(cursorDismissed.at, k)
			delete(cursorDismissed.fps, k)
		}
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+legPar+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "old-proto-bridge")
		delete(deskAX.clients, "cursor-stopped-bridge")
		deskAX.Unlock()
	})

	waits := cursorWaiting(true)
	foundRootLeaf, foundOldPar, foundCyc := false, false, false
	legKeys := map[string]string{}
	for _, w := range waits {
		switch {
		case w.ID == rootID && w.SubagentID == leafID:
			foundRootLeaf = true
		case w.ID == oldPar && w.SubagentID == "":
			foundOldPar = true
		case w.SubagentID == cycA || w.SubagentID == cycB || w.ID == cycA || w.ID == cycB:
			foundCyc = true
		case w.ID == legPar:
			legKeys[firstOf(w.SubagentID, "parent")] = cursorWaitFP(w)
		}
	}
	if !foundRootLeaf {
		t.Fatalf("multi-hop leaf did not resolve to root on cold start: %+v", waits)
	}
	if !foundOldPar {
		t.Fatalf("older waiting parent crowded out by 90 finished subagents: %+v", waits)
	}
	if foundCyc {
		t.Fatalf("cyclic subagent ancestry should fail closed: %+v", waits)
	}
	// Sibling legacy prompts legA and legB must both survive alongside bubble wait bubC and have distinct fingerprints.
	if legKeys[legA] == "" || legKeys[legB] == "" || legKeys[bubC] == "" {
		t.Fatalf("expected legA, legB, and bubC under legPar, got %+v", legKeys)
	}
	if legKeys[legA] == legKeys[legB] {
		t.Fatalf("identical-timestamp sibling legacy prompts collided on fp %q", legKeys[legA])
	}
	if legKeys["parent"] != "" {
		t.Fatalf("parent header echo should remain suppressed when child bubble wait exists: %+v", legKeys)
	}

	// Stale fingerprint must NEVER fall back to a legacy wait (must return 409).
	deskAX.Lock()
	deskAX.clients["old-proto-bridge"] = &deskAXClient{axTrusted: true, cursorRunning: true, proto: 1, seen: time.Now(), wake: make(chan struct{}, 1)}
	deskAX.Unlock()
	if code, err := cursorAnswerWait("cursor:"+legPar, "yes", "cursor-wait:"+legPar+":stale-fp"); code != http.StatusConflict || err == nil {
		t.Fatalf("stale fingerprint should return 409, got code=%d err=%v", code, err)
	}
	// Multi-prompt answer against an older proto=1 bridge must fail closed instead of clicking blindly.
	if code, err := cursorAnswerWait("cursor:"+legPar, "yes", "cursor-wait:"+legPar+":"+legKeys[bubC]); code != http.StatusBadGateway || err == nil {
		t.Fatalf("multi-prompt answer on proto=1 bridge should fail closed, got code=%d err=%v", code, err)
	}
	// Dismissing siblings only hides cards locally; native cards remain open, so multi-prompt guard must stay enforced.
	if code, err := cursorAnswerWait("cursor:"+legPar, "dismiss", "cursor-wait:"+legPar+":"+legKeys[legA]); code != http.StatusOK || err != nil {
		t.Fatalf("dismiss legA failed: code=%d err=%v", code, err)
	}
	if code, err := cursorAnswerWait("cursor:"+legPar, "dismiss", "cursor-wait:"+legPar+":"+legKeys[legB]); code != http.StatusOK || err != nil {
		t.Fatalf("dismiss legB failed: code=%d err=%v", code, err)
	}
	cursorExt.Lock()
	cursorExt.wins["blind-ext-win"] = &cursorExtWin{seen: time.Now(), wake: make(chan struct{}, 1)}
	cursorExt.Unlock()
	t.Cleanup(func() {
		cursorExt.Lock()
		delete(cursorExt.wins, "blind-ext-win")
		cursorExt.Unlock()
	})
	if code, err := cursorAnswerWait("cursor:"+legPar, "yes", "cursor-wait:"+legPar+":"+legKeys[bubC]); code != http.StatusBadGateway || err == nil {
		t.Fatalf("dismissing siblings must not bypass multi-prompt guard, got code=%d err=%v", code, err)
	}
	cursorExt.Lock()
	delete(cursorExt.wins, "blind-ext-win")
	cursorExt.Unlock()

	// Cached running state must expire on read; age-based completion keeps live task_v2 active; explicit stop ends it.
	cursorSubStateCache.Lock()
	cursorSubStateCache.stamp = cursorDesktopFileStamp()
	cursorSubStateCache.m["par-exp"] = map[string]cursorSubTaskState{
		"sub-exp-old":  {active: true, createdAt: time.Now().Add(-13 * time.Hour)},
		"sub-exp-live": {active: true, createdAt: time.Now().Add(-5 * time.Minute)},
	}
	cursorSubStateCache.Unlock()
	cursorRecordSub(cursorSub{ID: "sub-exp-live", Parent: "par-exp", Name: "Long worker", Started: now - 600_000})
	t.Cleanup(func() {
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, "sub-exp-live")
		cursorSubs.mu.Unlock()
	})
	gotStates := cursorTaskSubagentStates("par-exp")
	if gotStates["sub-exp-old"] || !gotStates["sub-exp-live"] {
		t.Fatalf("cache read did not re-evaluate TTL expiry: %+v", gotStates)
	}
	// Cold-start ClassifyAge completion ("cursor-desktop") must NOT override a live task_v2 subagent.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "sub-exp-live", State: StateCompleted, HasState: true, EventKind: "cursor-desktop", TranscriptPath: cursorDeskPrefix + "sub-exp-live", HasTranscript: true})
	if !cursorHasRunningSubagents("par-exp") {
		t.Fatal("age-based cursor-desktop completion should not override a live task_v2 subagent")
	}
	if kids := cursorChildren(watchedRef{ID: "cursor:par-exp", Tool: ToolCursor, RawID: "par-exp"}); kids.Count != 1 || kids.Children[0].Status != "running" {
		t.Fatalf("age-based completion should keep live task_v2 child running, got %+v", kids)
	}
	// Explicit observed stop/completion DOES override a stale task_v2 bubble, even after age-based completion.
	store.SetState(ToolCursor, "sub-exp-live", StateCompleted, "")
	if cursorHasRunningSubagents("par-exp") {
		t.Fatal("explicitly completed subagent session should not keep parent active")
	}
	if kids := cursorChildren(watchedRef{ID: "cursor:par-exp", Tool: ToolCursor, RawID: "par-exp"}); kids.Count != 1 || kids.Children[0].Status != "completed" {
		t.Fatalf("explicitly completed child should show completed, got %+v", kids)
	}
	// A stale cursor-desktop scan setting awaiting-permission after observed completion must NOT revive it.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "sub-exp-live", State: StateAwaitingPermission, HasState: true, EventKind: "cursor-desktop", TranscriptPath: cursorDeskPrefix + "sub-exp-live", HasTranscript: true})
	if cursorHasRunningSubagents("par-exp") {
		t.Fatal("stale cursor-desktop awaiting-permission after observed completion should not keep parent active")
	}
	// Stop hook (SetState Idle) on an already age-decayed idle session must still record an observed stop.
	store.SetState(ToolCursor, "sub-exp-live", StateRunning, "")
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "sub-exp-live", State: StateIdle, HasState: true, EventKind: "cursor-desktop", TranscriptPath: cursorDeskPrefix + "sub-exp-live", HasTranscript: true})
	if !cursorHasRunningSubagents("par-exp") {
		t.Fatal("age-decayed idle session without Stop should keep live task_v2 active")
	}
	store.SetState(ToolCursor, "sub-exp-live", StateIdle, "")
	if cursorHasRunningSubagents("par-exp") {
		t.Fatal("observed Stop after idle decay should end stale task_v2 subagent")
	}
	// Stale child pending bubble under wait fallback must also obey dbStates=false and explicit stop.
	cursorSubStateCache.Lock()
	cursorSubStateCache.m[rootID] = map[string]cursorSubTaskState{
		leafID: {active: false},
	}
	cursorSubStateCache.Unlock()
	if cursorHasRunningSubagents(rootID) {
		t.Fatal("wait fallback must not report running when task_v2 marks subagent inactive")
	}
	cursorSubStateCache.Lock()
	delete(cursorSubStateCache.m, rootID)
	cursorSubStateCache.Unlock()
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: leafID, State: StateIdle, HasState: true, TranscriptPath: cursorDeskPrefix + leafID, HasTranscript: true})
	store.SetState(ToolCursor, leafID, StateCompleted, "")
	if cursorHasRunningSubagents(rootID) {
		t.Fatal("wait fallback must not report running after explicit subagent completion")
	}
	// Restore sub-exp-live active to verify desk bridge cursorRunning=false clears running state.
	store.SetState(ToolCursor, "sub-exp-live", StateRunning, "")
	deskAX.Lock()
	delete(deskAX.clients, "old-proto-bridge")
	deskAX.clients["cursor-stopped-bridge"] = &deskAXClient{axTrusted: true, cursorRunning: false, proto: 2, seen: time.Now(), wake: make(chan struct{}, 1)}
	deskAX.Unlock()
	if cursorHasRunningSubagents("par-exp") {
		t.Fatal("cursorHasRunningSubagents should be false when desk bridge reports Cursor not running")
	}

	// Per-chat dismissal fingerprint map must stay bounded.
	for i := range 80 {
		cursorDismissWait("cap-test", "cursor-wait:cap-test:fp-"+time.Duration(i).String())
	}
	cursorDismissed.Lock()
	nFPS := len(cursorDismissed.fps["cap-test"])
	cursorDismissed.Unlock()
	if nFPS > 64 {
		t.Fatalf("per-chat dismissed fingerprints unbounded: got %d, want <= 64", nFPS)
	}
}

func TestNeedsYouNeverEmitsTerminalPromptForCursorDesktop(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	prevStore, prevAppr, prevPerm := store, approvalStore, permStore
	t.Cleanup(func() {
		store, approvalStore, permStore = prevStore, prevAppr, prevPerm
		clearCursorWaitCache()
	})
	store, approvalStore, permStore = NewStore(), nil, nil

	now := time.Now().UnixMilli()
	parID := "par-notp-1"
	subDBID := "sub-notp-db-1"
	subJSONLID := "sub-notp-jsonl-1"
	subHookOnlyID := "sub-notp-hook-1"
	cliID := "cli-term-ok-1"

	// Create a real agent-transcripts jsonl file for subJSONLID so scanCursorDesktopSeen overwrites cursordb:.
	subDir := filepath.Join(os.Getenv("HOME"), ".cursor", "projects", "proj-notp", "agent-transcripts", subJSONLID)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subJSONLPath := filepath.Join(subDir, subJSONLID+".jsonl")
	if err := os.WriteFile(subJSONLPath, []byte(`{"role":"assistant","message":{"content":[{"type":"text","text":"working"}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent Glass chat","hasBlockingPendingActions":true}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Subagent DB path","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-notp-1","rootParentConversationId":"par-notp-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Install updated iOS app via build Mac","hasBlockingPendingActions":true,"subagentInfo":{"parentComposerId":"par-notp-1","rootParentConversationId":"par-notp-1"}}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Hook-only subagent","hasBlockingPendingActions":false,"subagentInfo":{"parentComposerId":"par-notp-1","rootParentConversationId":"par-notp-1"}}')`,
		parID, now-120_000, now-60_000, now-60_000, now-60_000,
		subDBID, now-90_000, now-90_000,
		subJSONLID, now-80_000, now-80_000,
		subHookOnlyID, now-70_000, now-70_000,
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cursorSubs.mu.Lock()
		delete(cursorSubs.byChild, subDBID)
		delete(cursorSubs.byChild, subJSONLID)
		delete(cursorSubs.byChild, subHookOnlyID)
		cursorSubs.mu.Unlock()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, parID)
		delete(cursorDismissed.at, parID)
		delete(cursorDismissed.fps, parID)
		cursorDismissed.Unlock()
	})
	for _, id := range []string{subDBID, subJSONLID} {
		putKV("composerConvHeaders:"+id+":000000", []cursorBubbleHead{{BubbleID: "b-1", Type: 2}})
		putKV("bubbleId:"+id+":b-1", map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name":           "run_terminal_command_v2",
				"status":         "loading",
				"toolCallId":     "tc-" + id,
				"rawArgs":        `{"command":"ssh rohit@100.78.154.17 echo hi"}`,
				"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "requested"}},
			},
		})
	}
	clearCursorWaitCache()
	if _, err := scanCursorDesktop(store, 0); err != nil {
		t.Fatal(err)
	}
	if got := store.Get(sid(ToolCursor, subJSONLID)).TranscriptPath; got != subJSONLPath {
		t.Fatalf("expected scanCursorDesktop to set .jsonl path, got %q", got)
	}
	// Remove subHookOnlyID from in-memory cursorSubs to also prove composerHeaders lookup blocks tp:.
	cursorSubs.mu.Lock()
	delete(cursorSubs.byChild, subHookOnlyID)
	cursorSubs.mu.Unlock()
	// Mark parent, both waiting subagents, and a hook-only subagent awaiting-permission.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: parID, State: StateAwaitingPermission, HasState: true, TranscriptPath: cursorDeskPrefix + parID, HasTranscript: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subDBID, State: StateAwaitingPermission, HasState: true, TranscriptPath: cursorDeskPrefix + subDBID, HasTranscript: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subJSONLID, State: StateAwaitingPermission, HasState: true, TranscriptPath: subJSONLPath, HasTranscript: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: subHookOnlyID, State: StateAwaitingPermission, HasState: true, TranscriptPath: filepath.Join(os.Getenv("HOME"), ".cursor", "projects", "proj-notp", "agent-transcripts", subHookOnlyID, subHookOnlyID+".jsonl"), HasTranscript: true})
	// A genuine non-desktop Cursor CLI session (not in state.vscdb, not a subagent) still emits tp:.
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: cliID, State: StateAwaitingPermission, HasState: true, PermissionMessage: "Allow CLI tool?", HasPerm: true, TranscriptPath: "/tmp/cli-term-ok-1.jsonl", HasTranscript: true})

	items := needsYou()
	cwCount := 0
	cliTP := false
	for _, it := range items {
		if strings.HasPrefix(it.Key, "cw:") {
			cwCount++
		}
		if strings.HasPrefix(it.Key, "tp:") {
			if it.Key == "tp:cursor:"+cliID {
				cliTP = true
				continue
			}
			t.Fatalf("unexpected terminal prompt card for Cursor Desktop session: %+v", it)
		}
	}
	if cwCount != 2 {
		t.Fatalf("expected 2 cw: cards for blocked subagents, got %d (%+v)", cwCount, items)
	}
	if !cliTP {
		t.Fatalf("expected Cursor CLI session to retain tp: card, got %+v", items)
	}

	// Dismissing both cw: cards must NEVER resurrect fake tp: cards for the parent or subagents.
	for _, it := range items {
		if strings.HasPrefix(it.Key, "cw:") {
			cursorDismissWait(parID, it.PromptKey)
		}
	}
	for _, it := range needsYou() {
		if strings.HasPrefix(it.Key, "tp:") && it.Key != "tp:cursor:"+cliID {
			t.Fatalf("dismissed cw: card resurrected terminal prompt card: %+v", it)
		}
	}
}
