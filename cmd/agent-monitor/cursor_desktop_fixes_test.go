package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCursorPendingBubbleDeepTurnAndMidTurnText(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	cid := "deep-turn-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// Build a single turn with >30 bubbles and mid-turn assistant commentary after pending command #1.
	heads := []cursorBubbleHead{{BubbleID: "u1", Type: 1}}
	putKV("bubbleId:"+cid+":u1", map[string]any{"type": 1, "text": "run audit"})

	heads = append(heads, cursorBubbleHead{BubbleID: "cmd1", Type: 2})
	putKV("bubbleId:"+cid+":cmd1", map[string]any{
		"type":      2,
		"createdAt": "2026-12-15T01:00:01.000Z",
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-deep-1",
			"rawArgs":        `{"command":"echo first-deep-cmd"}`,
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "Requested"}},
		},
	})

	// Mid-turn assistant text between tool calls must NOT cut off earlier pending tools.
	heads = append(heads, cursorBubbleHead{BubbleID: "mid-text", Type: 2})
	putKV("bubbleId:"+cid+":mid-text", map[string]any{
		"type": 2,
		"text": "Also checking one more command in parallel.",
	})

	// Insert 30 completed tool bubbles to push cmd1 well past the old 24-bubble tail window.
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("done-%02d", i)
		heads = append(heads, cursorBubbleHead{BubbleID: id, Type: 2})
		putKV("bubbleId:"+cid+":"+id, map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name":   "read_file",
				"status": "completed",
			},
		})
	}

	heads = append(heads, cursorBubbleHead{BubbleID: "cmd2", Type: 2})
	putKV("bubbleId:"+cid+":cmd2", map[string]any{
		"type":      2,
		"createdAt": "2026-12-15T01:00:09.000Z",
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command",
			"status":         "loading",
			"toolCallId":     "tc-deep-2",
			"rawArgs":        `{"command":"echo second-deep-cmd"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	putKV("composerConvHeaders:"+cid+":000000", heads)

	infos := cursorPendingBubbleInfo(db, cid)
	if len(infos) != 2 {
		t.Fatalf("expected 2 pending commands across >30 bubbles and mid-turn text, got %d: %+v", len(infos), infos)
	}
	if infos[0].toolCallID != "tc-deep-1" || infos[1].toolCallID != "tc-deep-2" {
		t.Fatalf("expected oldest-first FIFO order [tc-deep-1, tc-deep-2], got [%s, %s]", infos[0].toolCallID, infos[1].toolCallID)
	}
	if !strings.Contains(infos[1].msg, "Run command:\necho second-deep-cmd") {
		t.Fatalf("legacy run_terminal_command summary mismatch: %q", infos[1].msg)
	}

	// Appending a final assistant reply with no tool after it must still terminate the turn scan.
	heads = append(heads, cursorBubbleHead{BubbleID: "final-text", Type: 2})
	putKV("bubbleId:"+cid+":final-text", map[string]any{"type": 2, "text": "All finished."})
	putKV("composerConvHeaders:"+cid+":000000", heads)
	if after := cursorPendingBubbleInfo(db, cid); len(after) != 0 {
		t.Fatalf("final assistant reply must clear pending scan, got %+v", after)
	}
}

func TestCursorPendingBubbleReviewDataNoneAndMissingAdStatus(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	cid := "review-shapes-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	heads := []cursorBubbleHead{
		{BubbleID: "u1", Type: 1},
		{BubbleID: "sh-none", Type: 2},
		{BubbleID: "edit-no-adst", Type: 2},
		{BubbleID: "mcp-alias", Type: 2},
		{BubbleID: "sh-done", Type: 2},
		{BubbleID: "sh-selected-run", Type: 2},
		{BubbleID: "task-none", Type: 2},
	}
	putKV("composerConvHeaders:"+cid+":000000", heads)
	putKV("bubbleId:"+cid+":u1", map[string]any{"type": 1, "text": "apply fixes"})

	// Live Cursor Glass shape: ad.status=pending while reviewData.status="None" and default selectedOption.
	putKV("bubbleId:"+cid+":sh-none", map[string]any{
		"type":      2,
		"createdAt": "2026-12-15T02:00:01.000Z",
		"toolFormerData": map[string]any{
			"name":       "run_terminal_command_v2",
			"status":     "loading",
			"toolCallId": "tc-sh-none",
			"rawArgs":    `{"command":"gcloud compute instances list"}`,
			"additionalData": map[string]any{
				"status":      "pending",
				"blockReason": "Not in allowlist: gcloud",
				"reviewData": map[string]any{
					"status":         "None",
					"selectedOption": "rejectAndTellWhatToDoDifferently",
				},
			},
		},
	})

	// Live outOfWorkspace edit shape: additionalData.status omitted, blockReason + reasonForAcceptReject set.
	putKV("bubbleId:"+cid+":edit-no-adst", map[string]any{
		"type":      2,
		"createdAt": "2026-12-15T02:00:02.000Z",
		"toolFormerData": map[string]any{
			"name":       "edit_file",
			"status":     "loading",
			"toolCallId": "tc-edit-oow",
			"rawArgs":    `{"relativeWorkspacePath":"/etc/hosts"}`,
			"additionalData": map[string]any{
				"blockReason":           "outOfWorkspace",
				"reasonForAcceptReject": map[string]any{"type": "outOfWorkspace"},
				"reviewData":            map[string]any{"status": "None"},
			},
		},
	})

	// CallMcpTool alias waiting with ad.status=pending.
	putKV("bubbleId:"+cid+":mcp-alias", map[string]any{
		"type":      2,
		"createdAt": "2026-12-15T02:00:03.000Z",
		"toolFormerData": map[string]any{
			"name":           "call_mcp_tool",
			"status":         "loading",
			"toolCallId":     "tc-mcp-1",
			"rawArgs":        `{"server":"linear","toolName":"create_issue"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})

	// Already approved or accepted bubbles must NOT be reported pending.
	putKV("bubbleId:"+cid+":sh-done", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":       "run_terminal_command_v2",
			"status":     "loading",
			"toolCallId": "tc-sh-done",
			"rawArgs":    `{"command":"echo already-done"}`,
			"additionalData": map[string]any{
				"status":     "pending",
				"reviewData": map[string]any{"status": "Done"},
			},
		},
	})
	putKV("bubbleId:"+cid+":sh-selected-run", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":       "edit_file_v2",
			"status":     "loading",
			"toolCallId": "tc-edit-accepted",
			"rawArgs":    `{"relativeWorkspacePath":"/tmp/x"}`,
			"additionalData": map[string]any{
				"blockReason": "outOfWorkspace",
				"reviewData":  map[string]any{"status": "None", "selectedOption": "accept"},
			},
		},
	})
	// Non-approval tools (task) with reviewData.status=None must remain non-pending.
	putKV("bubbleId:"+cid+":task-none", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":       "task_v2",
			"status":     "loading",
			"toolCallId": "tc-task-none",
			"additionalData": map[string]any{
				"status":     "pending",
				"reviewData": map[string]any{"status": "None"},
			},
		},
	})

	infos := cursorPendingBubbleInfo(db, cid)
	if len(infos) != 3 {
		t.Fatalf("expected 3 pending bubbles, got %d: %+v", len(infos), infos)
	}
	wantIDs := []string{"tc-sh-none", "tc-edit-oow", "tc-mcp-1"}
	for i, w := range wantIDs {
		if infos[i].toolCallID != w {
			t.Fatalf("infos[%d].toolCallID = %q, want %q", i, infos[i].toolCallID, w)
		}
	}
	if !strings.Contains(infos[1].msg, "Edit /etc/hosts") {
		t.Fatalf("edit_file message mismatch: %q", infos[1].msg)
	}
	if !strings.Contains(infos[2].msg, "MCP linear/create_issue") {
		t.Fatalf("call_mcp_tool message mismatch: %q", infos[2].msg)
	}
}

func TestCursorWaitingIncludesStaleSubagentOfActiveParent(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	now := time.Now().UnixMilli()
	parID, subID := "par-active-1", "sub-old-spawn-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// Subagent was spawned 24h ago (past the 12h window) with NULL lastUpdatedAt, but parent is active now.
	oldSpawn := now - int64((24 * time.Hour).Milliseconds())
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Parent chat","hasBlockingPendingActions":false}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"Long worker","hasBlockingPendingActions":false,"subagentInfo":{"parentComposerId":"par-active-1","rootParentConversationId":"par-active-1"}}')`,
		parID, oldSpawn, now-1_000, now-1_000, now-1_000,
		subID, oldSpawn, oldSpawn,
	); err != nil {
		t.Fatal(err)
	}
	putKV("composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	putKV("bubbleId:"+subID+":b1", map[string]any{
		"type":      2,
		"createdAt": time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-sub-stale",
			"rawArgs":        `{"command":"kubectl get pods"}`,
			"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "None"}},
		},
	})
	clearCursorWaitCache()
	t.Cleanup(clearCursorWaitCache)

	waits := cursorWaiting(true)
	if len(waits) != 1 || waits[0].ID != parID || waits[0].SubagentID != subID {
		t.Fatalf("expected long-running subagent wait on active parent, got %+v", waits)
	}
	if waits[0].Updated <= oldSpawn {
		t.Fatalf("expected bubble createdAt timestamp > oldSpawn, got %d <= %d", waits[0].Updated, oldSpawn)
	}
}

func TestCursorWaitingAndNeedsYouDeterministicFIFOOrder(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	prevStore := store
	prevAppr := approvalStore
	store = NewStore()
	approvalStore = newApprovalStore(t.TempDir())
	t.Cleanup(func() {
		store = prevStore
		approvalStore = prevAppr
		clearCursorWaitCache()
	})

	now := time.Now().UnixMilli()
	parID, subID := "par-order-1", "sub-order-1"
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Order chat"}'),
		(?, '', ?, NULL, 0, 1, ?, NULL, '{"name":"SubWorker","subagentInfo":{"parentComposerId":"par-order-1","rootParentConversationId":"par-order-1"}}')`,
		parID, now-60_000, now-1_000, now-1_000, now-1_000,
		subID, now-50_000, now-50_000,
	); err != nil {
		t.Fatal(err)
	}

	// Two parent commands share identical composer lastUpdatedAt and no bubble createdAt: seq must keep FIFO order.
	putKV("composerConvHeaders:"+parID+":000000", []cursorBubbleHead{
		{BubbleID: "p1", Type: 2},
		{BubbleID: "p2", Type: 2},
	})
	putKV("bubbleId:"+parID+":p1", map[string]any{
		"type":      2,
		"createdAt": time.UnixMilli(now - 30_000).UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-ord-1",
			"rawArgs":        `{"command":"echo cmd-1"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	putKV("bubbleId:"+parID+":p2", map[string]any{
		"type":      2,
		"createdAt": time.UnixMilli(now - 10_000).UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-ord-3",
			"rawArgs":        `{"command":"echo cmd-3"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})

	// Subagent command happened between p1 and p2 even though subagent row createdAt is earlier (-50s).
	putKV("composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "s1", Type: 2}})
	putKV("bubbleId:"+subID+":s1", map[string]any{
		"type":      2,
		"createdAt": time.UnixMilli(now - 20_000).UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":           "run_terminal_command_v2",
			"status":         "loading",
			"toolCallId":     "tc-ord-2",
			"rawArgs":        `{"command":"echo cmd-2"}`,
			"additionalData": map[string]any{"status": "pending"},
		},
	})
	clearCursorWaitCache()

	items := needsYou()
	var got []NeedsYouItem
	for _, it := range items {
		if it.SessionID == "cursor:"+parID {
			got = append(got, it)
		}
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 items for %s, got %d: %+v", parID, len(got), got)
	}
	wants := []string{"cmd-1", "cmd-2", "cmd-3"}
	for i, w := range wants {
		if !strings.Contains(got[i].Message, w) {
			t.Fatalf("item[%d] out of FIFO order: got %q, want substring %q", i, got[i].Message, w)
		}
		if got[i].QueueIndex != i+1 || got[i].QueueTotal != 3 {
			t.Fatalf("item[%d] queue = %d/%d, want %d/3", i, got[i].QueueIndex, got[i].QueueTotal, i+1)
		}
	}
	if got[1].Subagent != "SubWorker" {
		t.Fatalf("item[1].Subagent = %q, want SubWorker", got[1].Subagent)
	}
}

func TestApprovalStoreListDeterministicTieBreak(t *testing.T) {
	s := newApprovalStore(t.TempDir())
	ts := time.Now().UnixMilli()
	s.mu.Lock()
	for _, id := range []string{"ap_z", "ap_a", "ap_m"} {
		s.addPendingLocked(&pendingApproval{
			a: &Approval{ID: id, SessionID: "cursor:s1", CreatedAt: ts, State: "pending"},
		})
	}
	s.mu.Unlock()

	for run := 0; run < 20; run++ {
		got := s.list()["pending"].([]*Approval)
		if len(got) != 3 || got[0].ID != "ap_z" || got[1].ID != "ap_a" || got[2].ID != "ap_m" {
			t.Fatalf("run %d: expected insertion order [ap_z, ap_a, ap_m], got [%s, %s, %s]", run, got[0].ID, got[1].ID, got[2].ID)
		}
	}
}

func TestBuildApprovalPopulatesToolUseID(t *testing.T) {
	p := hookPayload{
		SessionID: "c-1",
		ToolName:  "Bash",
		ToolInput: map[string]any{"command": "echo hi"},
		raw:       map[string]any{"tool_call_id": "call-xyz-99"},
	}
	a := buildApproval(hookCursor, p)
	if a.ToolUseID != "call-xyz-99" {
		t.Fatalf("buildApproval ToolUseID = %q, want call-xyz-99", a.ToolUseID)
	}
}

func TestCursorCommandHintsDisambiguateSharedPrefix(t *testing.T) {
	cmd1 := "set -euo pipefail\nexport PATH=/usr/local/bin:$PATH\ngcloud compute ssh box-1 --zone=us-central1-a --project=highlevel-staging --command='ls /var/one'"
	cmd2 := "set -euo pipefail\nexport PATH=/usr/local/bin:$PATH\ngcloud compute ssh box-1 --zone=us-central1-a --project=highlevel-staging --command='ls /var/two'"

	h1 := cursorCommandHints(cmd1)
	h2 := cursorCommandHints(cmd2)
	if len(h1) < 2 || len(h2) < 2 {
		t.Fatalf("expected multi-line hints beyond preamble, got %v vs %v", h1, h2)
	}
	joined1 := strings.Join(h1, "\n")
	joined2 := strings.Join(h2, "\n")
	if !strings.Contains(joined1, "gcloud compute ssh") || !strings.Contains(joined2, "gcloud compute ssh") {
		t.Fatalf("expected non-boilerplate command line in hints: %v / %v", h1, h2)
	}

	// Single very long line (>120 chars) sharing an identical 120-char prefix must emit distinct tail hints.
	prefix := strings.Repeat("a", 115) + " "
	long1 := prefix + "unique-target-alpha"
	long2 := prefix + "unique-target-beta"
	lh1 := cursorCommandHints(long1)
	lh2 := cursorCommandHints(long2)
	if !strings.Contains(strings.Join(lh1, " "), "unique-target-alpha") || !strings.Contains(strings.Join(lh2, " "), "unique-target-beta") {
		t.Fatalf("expected long-line tail hints to disambiguate, got %v vs %v", lh1, lh2)
	}
}

func TestCursorAnswerWaitTransientWindowRetryAndNoFalseDismiss(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	oldDelay := cursorAnswerRetryDelay
	cursorAnswerRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { cursorAnswerRetryDelay = oldDelay })

	now := time.Now().UnixMilli()
	cid := "retry-win-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"Retry window chat"}')`,
		cid, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?), (?, ?)`,
		"composerConvHeaders:"+cid+":000000", `[{"bubbleId":"b1","type":2}]`,
		"bubbleId:"+cid+":b1", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-ret-1","rawArgs":"{\"command\":\"echo retry-me\"}","additionalData":{"status":"pending","reviewData":{"status":"Requested"}}}}`,
	); err != nil {
		t.Fatal(err)
	}
	clearCursorWaitCache()
	t.Cleanup(func() {
		clearCursorWaitCache()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, cid)
		delete(cursorDismissed.at, cid)
		delete(cursorDismissed.fps, cid)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+cid+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "retry-bridge")
		deskAX.Unlock()
	})

	runMockBridge := func(results []map[string]any) (*int, chan struct{}) {
		deskAX.Lock()
		delete(deskAX.clients, "retry-bridge")
		deskAX.Unlock()
		mux := http.NewServeMux()
		registerCursorDeskAXRoutes(mux)
		calls := 0
		var mu sync.Mutex
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < len(results); i++ {
				body := bytes.NewBufferString(`{"appId":"retry-bridge","axTrusted":true,"cursorRunning":true,"wait":5}`)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
				var resp struct {
					Ops []deskAXOp `json:"ops"`
				}
				if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
					for _, op := range resp.Ops {
						mu.Lock()
						idx := calls
						calls++
						mu.Unlock()
						res := map[string]any{"id": op.ID, "ok": false, "error": "unexpected"}
						if idx < len(results) {
							for k, v := range results[idx] {
								res[k] = v
							}
						}
						rb, _ := json.Marshal(res)
						mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
					}
				}
			}
		}()
		for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if !deskAXReady(time.Now()) {
			t.Fatal("desk AX client did not register")
		}
		return &calls, done
	}

	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 {
		t.Fatalf("expected 1 wait item, got %+v", items)
	}
	key := items[0].PromptKey

	// Case 1: non-transient ambiguity must NOT retry and must NOT dismiss the prompt.
	calls, done := runMockBridge([]map[string]any{
		{"ok": false, "error": "multiple Cursor prompts are open in this chat and could not be matched uniquely"},
	})
	code, err := cursorAnswerWait("cursor:"+cid, "yes", key)
	<-done
	if code != http.StatusBadGateway || err == nil || *calls != 1 {
		t.Fatalf("ambiguity expected 502 with 1 call, got code=%d err=%v calls=%d", code, err, *calls)
	}
	if still := needsYouCursor(map[string]bool{}); len(still) != 1 {
		t.Fatalf("failed answer must keep prompt visible, got %+v", still)
	}

	// Case 2: two consecutive "no active window" errors return 502 after 2 calls without dismissing.
	callsFail, doneFail := runMockBridge([]map[string]any{
		{"ok": false, "error": "no active window"},
		{"ok": false, "error": "no active window"},
	})
	codeFail, errFail := cursorAnswerWait("cursor:"+cid, "yes", key)
	<-doneFail
	if codeFail != http.StatusBadGateway || errFail == nil || *callsFail != 2 {
		t.Fatalf("double transient error expected 502 after 2 calls, got code=%d err=%v calls=%d", codeFail, errFail, *callsFail)
	}
	if still := needsYouCursor(map[string]bool{}); len(still) != 1 {
		t.Fatalf("double transient failure must keep prompt visible, got %+v", still)
	}

	// Case 3: transient "could not find an open Cursor window" retries once and succeeds on attempt 2.
	calls2, done2 := runMockBridge([]map[string]any{
		{"ok": false, "error": "could not find an open Cursor window"},
		{"ok": true},
	})
	code2, err2 := cursorAnswerWait("cursor:"+cid, "yes", key)
	<-done2
	if code2 != http.StatusOK || err2 != nil || *calls2 != 2 {
		t.Fatalf("transient window error expected 200 after 2 calls, got code=%d err=%v calls=%d", code2, err2, *calls2)
	}
}

func TestPromptNotifierTracksCursorWaitAcrossKeyShapeChange(t *testing.T) {
	got := captureTurnNotices(t)
	promptNotifyTick(nil)

	p1Single := NeedsYouItem{
		Kind: "prompt", Key: "cw:c1", SessionID: "cursor:c1", Title: "Chat",
		Message: "Run command:\necho one", PromptKey: "cursor-wait:c1:fp1",
	}
	promptNotifyTick([]NeedsYouItem{p1Single})
	if len(*got) != 1 {
		t.Fatalf("expected 1 notice for fp1, got %+v", *got)
	}

	// Adding sibling fp2 changes fp1.Key from cw:c1 to cw:c1:fp1; fp1 must NOT re-notify or resolve.
	p1Multi := p1Single
	p1Multi.Key = "cw:c1:fp1"
	p2Multi := NeedsYouItem{
		Kind: "prompt", Key: "cw:c1:fp2", SessionID: "cursor:c1", Title: "Chat",
		Message: "Run command:\necho two", PromptKey: "cursor-wait:c1:fp2",
	}
	promptNotifyTick([]NeedsYouItem{p1Multi, p2Multi})
	if len(*got) != 2 || (*got)[1].Kind != "needs-you" || !strings.Contains((*got)[1].Body, "echo two") {
		t.Fatalf("expected exactly 1 new notice for fp2 without churning fp1, got %+v", *got)
	}
}

func TestCursorAnswerWaitTransientRetryValidatesFingerprintAndMulti(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(os.Getenv("HOME"), ".agent-monitor"))
	oldDelay := cursorAnswerRetryDelay
	cursorAnswerRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() { cursorAnswerRetryDelay = oldDelay })

	now := time.Now().UnixMilli()
	cid := "retry-race-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES (?, '', ?, ?, 0, 0, ?, ?, '{"name":"Retry race chat"}')`,
		cid, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	setBubbles := func(heads []cursorBubbleHead, bubbles map[string]any) {
		hb, _ := json.Marshal(heads)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`, "composerConvHeaders:"+cid+":000000", string(hb)); err != nil {
			t.Fatal(err)
		}
		for bid, val := range bubbles {
			vb, _ := json.Marshal(val)
			if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`, "bubbleId:"+cid+":"+bid, string(vb)); err != nil {
				t.Fatal(err)
			}
		}
		clearCursorWaitCache()
	}
	pendingBubble := func(tcID, cmd string) map[string]any {
		return map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name":           "run_terminal_command_v2",
				"status":         "loading",
				"toolCallId":     tcID,
				"rawArgs":        fmt.Sprintf(`{"command":%q}`, cmd),
				"additionalData": map[string]any{"status": "pending", "reviewData": map[string]any{"status": "Requested"}},
			},
		}
	}
	doneBubble := func(tcID, cmd string) map[string]any {
		return map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name":       "run_terminal_command_v2",
				"status":     "completed",
				"toolCallId": tcID,
				"rawArgs":    fmt.Sprintf(`{"command":%q}`, cmd),
			},
		}
	}
	t.Cleanup(func() {
		clearCursorWaitCache()
		cursorDismissed.Lock()
		delete(cursorDismissed.m, cid)
		delete(cursorDismissed.at, cid)
		delete(cursorDismissed.fps, cid)
		cursorDismissed.Unlock()
		promptAnswerMu.Lock()
		for k := range promptAnswered {
			if strings.HasPrefix(k, "cursor:"+cid+"\x00") {
				delete(promptAnswered, k)
			}
		}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
		deskAX.Lock()
		delete(deskAX.clients, "race-bridge")
		deskAX.Unlock()
		cursorExt.Lock()
		delete(cursorExt.wins, "race-ext-win")
		cursorExt.Unlock()
	})

	// Case A: prompt A closes and prompt B opens before AX returns a transient error; ext fallback must NOT fire.
	setBubbles([]cursorBubbleHead{{BubbleID: "b1", Type: 2}}, map[string]any{"b1": pendingBubble("tc-a", "echo cmd-a")})
	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 {
		t.Fatalf("expected 1 item for prompt A, got %+v", items)
	}
	keyA := items[0].PromptKey

	cursorExt.Lock()
	extWin := &cursorExtWin{seen: time.Now(), wake: make(chan struct{}, 1)}
	cursorExt.wins["race-ext-win"] = extWin
	cursorExt.Unlock()

	mux := http.NewServeMux()
	registerCursorDeskAXRoutes(mux)
	var seenOps []deskAXOp
	var mu sync.Mutex
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		body := bytes.NewBufferString(`{"appId":"race-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
		var resp struct {
			Ops []deskAXOp `json:"ops"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
			for _, op := range resp.Ops {
				mu.Lock()
				seenOps = append(seenOps, op)
				mu.Unlock()
				// Prompt A completes and prompt B opens before AX returns its transient error.
				setBubbles(
					[]cursorBubbleHead{{BubbleID: "b1", Type: 2}, {BubbleID: "b2", Type: 2}},
					map[string]any{"b1": doneBubble("tc-a", "echo cmd-a"), "b2": pendingBubble("tc-b", "echo cmd-b")},
				)
				rb, _ := json.Marshal(map[string]any{"id": op.ID, "ok": false, "error": "could not find an open Cursor window"})
				mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
			}
		}
	}()
	for i := 0; i < 100 && !deskAXReady(time.Now()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !deskAXReady(time.Now()) {
		t.Fatal("desk AX client did not register")
	}
	codeA, errA := cursorAnswerWait("cursor:"+cid, "always", keyA)
	<-doneA
	if codeA != http.StatusConflict || errA == nil {
		t.Fatalf("closed prompt A expected 409 Conflict, got code=%d err=%v", codeA, errA)
	}
	cursorExt.Lock()
	extOps := len(extWin.ops)
	delete(cursorExt.wins, "race-ext-win")
	cursorExt.Unlock()
	if extOps != 0 {
		t.Fatalf("transient AX retry must not fall back to composer-only ext bridge, got %d ops", extOps)
	}
	if len(seenOps) != 1 {
		t.Fatalf("expected 1 AX attempt before 409, got %d", len(seenOps))
	}

	// Case B: sibling prompt B appears before AX retry; attempt 2 must recompute RequireMatch=true.
	setBubbles([]cursorBubbleHead{{BubbleID: "b3", Type: 2}}, map[string]any{"b3": pendingBubble("tc-c", "echo cmd-c")})
	itemsB := needsYouCursor(map[string]bool{})
	if len(itemsB) != 1 {
		t.Fatalf("expected 1 item for prompt C, got %+v", itemsB)
	}
	keyC := itemsB[0].PromptKey
	seenOps = nil
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		for step := 0; step < 2; step++ {
			body := bytes.NewBufferString(`{"appId":"race-bridge","axTrusted":true,"cursorRunning":true,"proto":2,"wait":5}`)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/desk/bridge/poll", body))
			var resp struct {
				Ops []deskAXOp `json:"ops"`
			}
			if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
				for _, op := range resp.Ops {
					mu.Lock()
					seenOps = append(seenOps, op)
					mu.Unlock()
					if step == 0 {
						setBubbles(
							[]cursorBubbleHead{{BubbleID: "b3", Type: 2}, {BubbleID: "b4", Type: 2}},
							map[string]any{"b3": pendingBubble("tc-c", "echo cmd-c"), "b4": pendingBubble("tc-d", "echo cmd-d")},
						)
						rb, _ := json.Marshal(map[string]any{"id": op.ID, "ok": false, "error": "no active window"})
						mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
					} else {
						rb, _ := json.Marshal(map[string]any{"id": op.ID, "ok": true})
						mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/desk/bridge/result", bytes.NewReader(rb)))
					}
				}
			}
		}
	}()
	codeB, errB := cursorAnswerWait("cursor:"+cid, "yes", keyC)
	<-doneB
	if codeB != http.StatusOK || errB != nil {
		t.Fatalf("retry with new sibling expected 200, got code=%d err=%v", codeB, errB)
	}
	if len(seenOps) != 2 || seenOps[0].RequireMatch || !seenOps[1].RequireMatch {
		t.Fatalf("expected RequireMatch false -> true across retry, got %+v", seenOps)
	}
}

func TestCursorPromptNotificationLifecycleAndRestore(t *testing.T) {
	zero := 0
	cfg := &NotifySettings{BatchSec: &zero}
	dir := t.TempDir()
	n, err := openNotifier(dir, func() NotifySettings { return *cfg })
	if err != nil {
		t.Fatal(err)
	}
	oldEmit, oldResolve := turnNotifyEmit, turnNotifyResolve
	turnNotifyEmit = n.Emit
	turnNotifyResolve = n.Resolve
	t.Cleanup(func() {
		turnNotifyEmit, turnNotifyResolve = oldEmit, oldResolve
		turnWatch.mu.Lock()
		turnWatch.prompts, turnWatch.primed = nil, false
		turnWatch.mu.Unlock()
		n.db.Close()
	})
	turnWatch.mu.Lock()
	turnWatch.prompts, turnWatch.primed = nil, false
	turnWatch.mu.Unlock()
	promptNotifyTick(nil)

	p1 := NeedsYouItem{
		Kind: "prompt", Key: "cw:c1", SessionID: "cursor:c1", Title: "Chat",
		Message: "Run command:\necho one", PromptKey: "cursor-wait:c1:fp1",
	}
	promptNotifyTick([]NeedsYouItem{p1})
	list, _, _ := n.List(0, 10)
	if len(list) != 1 || list[0].Resolved || list[0].SessionID != "cursor:c1" || list[0].PromptKey != "cursor-wait:c1:fp1" {
		t.Fatalf("single cursor-wait notice mismatch: %+v", list)
	}

	// Sibling fp2 changes fp1.Key; fp1 stays open without re-emitting and fp2 emits once.
	p1Multi := p1
	p1Multi.Key = "cw:c1:fp1"
	p2 := NeedsYouItem{
		Kind: "prompt", Key: "cw:c1:fp2", SessionID: "cursor:c1", Title: "Chat",
		Message: "Run command:\necho two", PromptKey: "cursor-wait:c1:fp2",
	}
	promptNotifyTick([]NeedsYouItem{p1Multi, p2})
	list, _, _ = n.List(0, 10)
	if len(list) != 2 {
		t.Fatalf("expected 2 notices after sibling joined, got %+v", list)
	}

	// Closing fp1 must fully resolve fp1's notification while leaving fp2 open.
	p2Single := p2
	p2Single.Key = "cw:c1"
	promptNotifyTick([]NeedsYouItem{p2Single})
	list, _, _ = n.List(0, 10)
	byPK := map[string]ONotification{}
	for _, it := range list {
		byPK[it.PromptKey] = it
	}
	if !byPK["cursor-wait:c1:fp1"].Resolved {
		t.Fatalf("closed cursor-wait fp1 must resolve, got %+v", byPK["cursor-wait:c1:fp1"])
	}
	if byPK["cursor-wait:c1:fp2"].Resolved {
		t.Fatalf("still-open cursor-wait fp2 must remain unresolved, got %+v", byPK["cursor-wait:c1:fp2"])
	}

	// Restart reconciliation keeps still-open fp2 unresolved and closes it once absent.
	n.db.Close()
	n2, err := openNotifier(dir, func() NotifySettings { return *cfg })
	if err != nil {
		t.Fatal(err)
	}
	n = n2
	n2.settleRestored(openPromptRestoreKeys([]NeedsYouItem{p2Single}))
	list, _, _ = n2.List(0, 10)
	for _, it := range list {
		if it.PromptKey == "cursor-wait:c1:fp2" && it.Resolved {
			t.Fatalf("restored still-open cursor-wait fp2 was prematurely resolved: %+v", it)
		}
	}
	n2.db.Close()
	n3, err := openNotifier(dir, func() NotifySettings { return *cfg })
	if err != nil {
		t.Fatal(err)
	}
	n = n3
	n3.settleRestored(openPromptRestoreKeys(nil))
	list, _, _ = n3.List(0, 10)
	for _, it := range list {
		if it.PromptKey == "cursor-wait:c1:fp2" && !it.Resolved {
			t.Fatalf("ended restored cursor-wait fp2 failed to resolve: %+v", it)
		}
	}
}
