package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type wave2LockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *wave2LockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *wave2LockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *wave2LockedBuffer) Reset() {
	b.mu.Lock()
	b.buf.Reset()
	b.mu.Unlock()
}

func putWave2KV(t *testing.T, db *sql.DB, key string, val any) {
	t.Helper()
	b, err := json.Marshal(val)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, key, b); err != nil {
		t.Fatal(err)
	}
}

func makeWave2PendingShellBubble(toolCallID, cmd string, createdAt time.Time) map[string]any {
	rawArgs, _ := json.Marshal(map[string]any{"command": cmd})
	return map[string]any{
		"type":      2,
		"createdAt": createdAt.UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":       "run_terminal_command_v2",
			"status":     "loading",
			"toolCallId": toolCallID,
			"rawArgs":    string(rawArgs),
			"additionalData": map[string]any{
				"status":      "pending",
				"startedAtMs": 0,
				"reviewData":  map[string]any{"status": "requested"},
			},
		},
	}
}

func makeWave2AgentHostLog(t *testing.T, logsRoot string) string {
	t.Helper()
	dir := filepath.Join(logsRoot, "20261216T010000", "window1_wb1", "exthost", "anysphere.cursor-agent-host")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "Cursor Agent Host.workspaceId-test.20261216T010000_abcd1234.log")
}

func resetWave2CursorTestState(t *testing.T) {
	t.Helper()
	prevPaused := cursorWaitRefresherPaused.Swap(true)
	cursorWaitRefreshMu.Lock()
	cursorWaitRefreshMu.Unlock()
	restoreLogs := cursorSetLogsDirForTest("")
	prevDeskClients := map[string]*deskAXClient{}
	deskAX.Lock()
	for k, v := range deskAX.clients {
		prevDeskClients[k] = v
	}
	clear(deskAX.clients)
	deskAX.Unlock()
	prevExtWins := map[string]*cursorExtWin{}
	cursorExt.Lock()
	for k, v := range cursorExt.wins {
		prevExtWins[k] = v
	}
	clear(cursorExt.wins)
	cursorExt.Unlock()
	clearCursorWaitCache()
	t.Cleanup(func() {
		restoreLogs()
		deskAX.Lock()
		clear(deskAX.clients)
		for k, v := range prevDeskClients {
			deskAX.clients[k] = v
		}
		deskAX.Unlock()
		cursorExt.Lock()
		clear(cursorExt.wins)
		for k, v := range prevExtWins {
			cursorExt.wins[k] = v
		}
		cursorExt.Unlock()
		clearCursorWaitCache()
		cursorWaitRefresherPaused.Store(prevPaused)
	})
}

func TestWave2ParentTaskBubbleLivenessFiltersGhosts(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	created := nowTime.Add(-30 * time.Second)
	rootID := "e4087f56"

	insertHeader := func(id string, isSub int, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, now-120_000, now-2_000, isSub, now-2_000, now-2_000, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	insertHeader(rootID, 0, map[string]any{"name": "Audit Root"})
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})

	// Ghost 1: parent task_v2 bubble status=completed + terminationReason=completed.
	ghost1 := "27c321e0"
	insertHeader(ghost1, 1, map[string]any{
		"name":         "Ghost 27c321e0",
		"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_ghost1"},
	})
	putWave2KV(t, db, "composerData:"+ghost1, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+ghost1+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_g1_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+ghost1+":turn1/t:0_tool_g1_shell", makeWave2PendingShellBubble("0_tool_g1_shell", "echo ghost1", created))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_ghost1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":       "task_v2",
			"status":     "completed",
			"toolCallId": "0_tool_ghost1",
			"additionalData": map[string]any{
				"status":                     "success",
				"terminationReason":          "completed",
				"backgroundCompletionStatus": "success",
				"subagentComposerId":         ghost1,
			},
		},
	})

	// Ghost 2: parent task_v2 bubble still status=loading, but additionalData.terminationReason=cancelled.
	ghost2 := "e42d29b2"
	insertHeader(ghost2, 1, map[string]any{
		"name":         "Ghost e42d29b2",
		"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_ghost2"},
	})
	putWave2KV(t, db, "composerData:"+ghost2, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+ghost2+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_g2_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+ghost2+":turn1/t:0_tool_g2_shell", makeWave2PendingShellBubble("0_tool_g2_shell", "echo ghost2", created))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_ghost2", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name":       "task_v2",
			"status":     "loading",
			"toolCallId": "0_tool_ghost2",
			"additionalData": map[string]any{
				"terminationReason":  "cancelled",
				"subagentComposerId": ghost2,
			},
		},
	})

	// Exception 1: terminal parent task_v2, but child is listed in glass.agentConversationPanes.<root>.tabAgentIds.
	tabChild := "tab-open-1"
	insertHeader(tabChild, 1, map[string]any{
		"name":         "Tab Child",
		"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_tab1"},
	})
	putWave2KV(t, db, "composerData:"+tabChild, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+tabChild+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_tab_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+tabChild+":turn1/t:0_tool_tab_shell", makeWave2PendingShellBubble("0_tool_tab_shell", "echo tab-open", created))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_tab1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "completed", "toolCallId": "0_tool_tab1",
			"additionalData": map[string]any{"status": "success", "subagentComposerId": tabChild},
		},
	})
	if _, err := db.Exec(`INSERT INTO ItemTable(key, value) VALUES(?, ?)`,
		"glass.agentConversationPanes."+rootID, `{"version":1,"tabAgentIds":["`+rootID+`","`+tabChild+`"]}`); err != nil {
		t.Fatal(err)
	}

	// Exception 2: terminal parent task_v2, but Agent Host log has an open requesting shell approval for its toolCallId.
	logChild := "log-open-1"
	insertHeader(logChild, 1, map[string]any{
		"name":         "Log Open Child",
		"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_log1"},
	})
	putWave2KV(t, db, "composerData:"+logChild, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+logChild+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_log_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+logChild+":turn1/t:0_tool_log_shell", makeWave2PendingShellBubble("0_tool_log_shell", "echo log-open", created))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_log1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "completed", "toolCallId": "0_tool_log1",
			"additionalData": map[string]any{"status": "success", "subagentComposerId": logChild},
		},
	})
	ahLog := makeWave2AgentHostLog(t, logsRoot)
	reqLine := nowTime.Add(-10*time.Second).Format("2006-01-02 15:04:05.000") +
		` [info] Shell permissions: requesting shell approval {"loop":"local_loop","toolCallId":"0_tool_log_shell"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(reqLine), 0o644); err != nil {
		t.Fatal(err)
	}

	// Live 1: child composerData.status=aborted, parent task_v2 bubble is loading/running.
	live1 := "162f1906"
	insertHeader(live1, 1, map[string]any{
		"name":         "Live 162f1906",
		"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_live1"},
	})
	putWave2KV(t, db, "composerData:"+live1, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+live1+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_l1_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+live1+":turn1/t:0_tool_l1_shell", makeWave2PendingShellBubble("0_tool_l1_shell", "echo live1", created))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_live1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "0_tool_live1",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": live1},
		},
	})

	// Live 2 (nested): 95c45fbc has direct parent e42d29b2 (under root e4087f56), direct parent bubble is loading/running.
	nestedLive := "95c45fbc"
	insertHeader(nestedLive, 1, map[string]any{
		"name":         "Nested 95c45fbc",
		"subagentInfo": map[string]any{"parentComposerId": ghost2, "rootParentConversationId": rootID, "toolCallId": "0_tool_d04db7c2"},
	})
	putWave2KV(t, db, "composerData:"+nestedLive, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+nestedLive+":0", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_nested_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+nestedLive+":turn1/t:0_tool_nested_shell", makeWave2PendingShellBubble("0_tool_nested_shell", "echo nested", created))
	putWave2KV(t, db, "bubbleId:"+ghost2+":turn0/t:0_tool_d04db7c2", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "0_tool_d04db7c2",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": nestedLive},
		},
	})

	waits := cursorWaiting(true)
	gotSubs := map[string]cursorWait{}
	for _, w := range waits {
		gotSubs[w.SubagentID] = w
	}
	for _, dropped := range []string{ghost1, ghost2} {
		if _, ok := gotSubs[dropped]; ok {
			t.Fatalf("ghost subagent %s should be filtered out, got waits: %+v", dropped, waits)
		}
	}
	for _, kept := range []string{tabChild, logChild, live1, nestedLive} {
		w, ok := gotSubs[kept]
		if !ok {
			t.Fatalf("live/excepted subagent %s missing from waits: %+v", kept, waits)
		}
		if w.ID != rootID {
			t.Fatalf("subagent %s root ID = %q, want %q", kept, w.ID, rootID)
		}
	}
	if n := cursorCountNativeForParent(waits, rootID); n != 4 {
		t.Fatalf("cursorCountNativeForParent = %d, want 4 live prompts", n)
	}
}

func TestWave2AgentHostLogIncrementalTailing(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	ahLog := makeWave2AgentHostLog(t, logsRoot)

	base := time.Now().Add(-2 * time.Minute)
	nowMs := time.Now().UnixMilli()
	chatID := "chat-ah-1"
	subID := "sub-clear-1"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Main Chat"}')`,
		chatID, nowMs-180_000, nowMs-1_000, nowMs-1_000, nowMs-1_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 1, ?, ?, ?)`,
		subID, nowMs-180_000, nowMs-1_000, nowMs-1_000, nowMs-1_000,
		`{"name":"Worker Sub","subagentInfo":{"parentComposerId":"`+chatID+`","toolCallId":"0_tool_sub_task"}}`); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerConvHeaders:"+chatID+":0", []cursorBubbleHead{
		{BubbleID: "t1/t:0_tool_tc1", Type: 2},
		{BubbleID: "t2/t:0_tool_tc2", Type: 2},
	})
	putWave2KV(t, db, "bubbleId:"+chatID+":t1/t:0_tool_tc1", makeWave2PendingShellBubble("0_tool_tc1", "echo one", base))
	putWave2KV(t, db, "bubbleId:"+chatID+":t2/t:0_tool_tc2", makeWave2PendingShellBubble("0_tool_tc2", "echo two", base))
	putWave2KV(t, db, "composerConvHeaders:"+subID+":0", []cursorBubbleHead{{BubbleID: "t3/t:0_tool_sub_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+subID+":t3/t:0_tool_sub_shell", makeWave2PendingShellBubble("0_tool_sub_shell", "echo sub", base))

	fmtTS := func(d time.Duration) string { return base.Add(d).Format("2006-01-02 15:04:05.000") }
	appendLog := func(s string) {
		f, err := os.OpenFile(ahLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}

	// Step 1: requesting shell approval keeps tc1 open.
	appendLog(fmtTS(5*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_tc1"}` + "\n")
	snap := cursorAgentHostSnapshot()
	if !snap.hasOpenApproval("0_tool_tc1", time.Now()) {
		t.Fatal("expected 0_tool_tc1 to have an open approval")
	}
	if waits := cursorWaiting(false); len(waits) != 3 {
		t.Fatalf("expected 3 pending waits before resolution, got %d: %+v", len(waits), waits)
	}

	// Step 2: split line across two appends to verify partial-line buffering and incremental offset.
	allowLine := fmtTS(10*time.Second) + ` [info] Shell stream: approval gate allowed command {"toolCallId":"0_tool_tc1"}` + "\n"
	appendLog(allowLine[:35])
	if snap = cursorAgentHostSnapshot(); snap.isToolCallResolved("0_tool_tc1", base.UnixMilli()) {
		t.Fatal("partial line should not resolve 0_tool_tc1 yet")
	}
	appendLog(allowLine[35:])
	// Also test blocked/denied approval gate clears tc2.
	appendLog(fmtTS(12*time.Second) + ` [info] Shell stream: approval gate blocked command {"toolCallId":"0_tool_tc2","blockReasonType":"userRejected"}` + "\n")

	waits := cursorWaiting(false)
	if len(waits) != 1 || waits[0].SubagentID != subID {
		t.Fatalf("after tc1 allowed + tc2 blocked, expected only subagent wait, got %+v", waits)
	}

	// Step 3: subagent inherit cleared after bubble creation drops sub-clear-1.
	appendLog(fmtTS(20*time.Second) + ` [info] [cursor-agent-host] subagent inherit cleared child=` + subID + "\n")
	if waits = cursorWaiting(false); len(waits) != 0 {
		t.Fatalf("after subagent inherit cleared, expected 0 waits, got %+v", waits)
	}

	// Step 4: a later open requesting shell approval for that subagent's bubble overrides earlier clear.
	appendLog(fmtTS(25*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_sub_shell"}` + "\n")
	if waits = cursorWaiting(false); len(waits) != 1 || waits[0].SubagentID != subID {
		t.Fatalf("later requesting shell approval should re-expose subagent wait, got %+v", waits)
	}

	// Step 5: truncate log to a smaller file resolving 0_tool_sub_shell; tailer must reset offset to 0.
	truncContent := fmtTS(30*time.Second) + ` [info] Shell stream: approval gate allowed command {"toolCallId":"0_tool_sub_shell"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(truncContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if waits = cursorWaiting(false); len(waits) != 0 {
		t.Fatalf("after log truncation with resolution, expected 0 waits, got %+v", waits)
	}
	cursorAgentHostTailer.Lock()
	fs := cursorAgentHostTailer.files[ahLog]
	gotOff := int64(-1)
	if fs != nil {
		gotOff = fs.offset
	}
	cursorAgentHostTailer.Unlock()
	if gotOff != int64(len(truncContent)) {
		t.Fatalf("tailer offset after truncation = %d, want %d", gotOff, len(truncContent))
	}
}

func TestWave2CursorDismissedPersistsAcrossRestart(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("AGENT_MONITOR_HOME", stateHome)
	resetDismissMem := func() {
		cursorDismissed.Lock()
		clear(cursorDismissed.m)
		clear(cursorDismissed.at)
		clear(cursorDismissed.fps)
		cursorDismissed.loadedDir = ""
		cursorDismissed.Unlock()
	}
	resetDismissMem()
	t.Cleanup(resetDismissMem)

	raw := "chat-persist-1"
	fp := "sub:sub-ghost-9:aabbcc112233"
	promptKey := "cursor-wait:" + raw + ":" + fp
	cursorDismissWait(raw, promptKey)

	diskPath := cursorDismissedPath()
	b, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("expected persisted file at %s: %v", diskPath, err)
	}
	var saved map[string]int64
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatalf("invalid json in %s: %v", diskPath, err)
	}
	if saved[promptKey] == 0 {
		t.Fatalf("persisted map missing %q: %+v", promptKey, saved)
	}

	// Simulate daemon restart by wiping in-memory maps and loadedDir.
	resetDismissMem()
	if !cursorIsDismissed(raw, fp) {
		t.Fatal("dismissed prompt must survive simulated daemon restart")
	}

	// Verify 7-day retention (3-day-old survives, 8-day-old pruned from memory and disk).
	threeDaysAgo := time.Now().Add(-3 * 24 * time.Hour).UnixMilli()
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	keepKey := "cursor-wait:chat-3d:fp-3d"
	dropKey := "cursor-wait:chat-8d:fp-8d"
	if err := writeFileAtomic(diskPath, map[string]int64{keepKey: threeDaysAgo, dropKey: eightDaysAgo}); err != nil {
		t.Fatal(err)
	}
	resetDismissMem()
	if !cursorIsDismissed("chat-3d", "fp-3d") {
		t.Fatal("3-day-old dismissal must remain active under 7-day TTL")
	}
	if cursorIsDismissed("chat-8d", "fp-8d") {
		t.Fatal("8-day-old dismissal must be pruned after 7-day TTL")
	}
	b, err = os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	saved = nil
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved[dropKey]; ok {
		t.Fatalf("expired 8-day key should be pruned from disk: %+v", saved)
	}
	if _, ok := saved[keepKey]; !ok {
		t.Fatalf("3-day key should stay on disk: %+v", saved)
	}
}

func TestWave2PendingCacheSkipsIdleHeaderScanAndDetectsInPlaceUpdate(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	rlogDir := filepath.Join(logsRoot, "20261216T010000", "window1")
	if err := os.MkdirAll(rlogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rlogPath := filepath.Join(rlogDir, "renderer.log")
	if err := os.WriteFile(rlogPath, []byte("2026-12-16 01:00:00.000 [info] boot\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	headerCalls := map[string]int{}
	prevFn := cursorGetConvHeaderPagesFn()
	t.Cleanup(cursorSetConvHeaderPagesFnForTest(func(d *sql.DB, composerID string) []cursorHeaderPage {
		mu.Lock()
		headerCalls[composerID]++
		mu.Unlock()
		return prevFn(d, composerID)
	}))

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	idleID := "chat-idle-cache"
	activeID := "chat-active-cache"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Idle Chat"}')`,
		idleID, now-90_000, now-5_000, now-5_000, now-5_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Active Chat","hasBlockingPendingActions":true}')`,
		activeID, now-90_000, now-4_000, now-4_000, now-4_000); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerConvHeaders:"+idleID+":0", []cursorBubbleHead{{BubbleID: "b-done", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+idleID+":b-done", map[string]any{"type": 2, "text": "All finished."})
	putWave2KV(t, db, "composerConvHeaders:"+activeID+":0", []cursorBubbleHead{{BubbleID: "b-live", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+activeID+":b-live", makeWave2PendingShellBubble("0_tool_live_cache", "echo wait", nowTime.Add(-10*time.Second)))

	// Initial scan populates cursorPendingCache for both composers.
	waits := cursorWaiting(false)
	if len(waits) != 1 || waits[0].ID != activeID {
		t.Fatalf("initial waits = %+v, want only %s", waits, activeID)
	}
	mu.Lock()
	if headerCalls[idleID] != 1 || headerCalls[activeID] != 1 {
		mu.Unlock()
		t.Fatalf("initial header calls = %+v, want 1 each", headerCalls)
	}
	mu.Unlock()

	// Appending to renderer.log must NOT wipe cursorPendingCache or rescan headers.
	f, err := os.OpenFile(rlogPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(nowTime.Format("2006-01-02 15:04:05.000") + " [info] unrelated renderer noise\n")
	_ = f.Close()

	waits = cursorWaiting(false)
	if len(waits) != 1 || waits[0].ID != activeID {
		t.Fatalf("after renderer.log append, waits = %+v, want only %s", waits, activeID)
	}
	mu.Lock()
	if headerCalls[idleID] != 1 || headerCalls[activeID] != 1 {
		mu.Unlock()
		t.Fatalf("renderer.log append triggered header scans: %+v", headerCalls)
	}
	mu.Unlock()

	// In-place bubble status transition changes DB WAL without touching composerHeaders or convHeaders.
	putWave2KV(t, db, "bubbleId:"+activeID+":b-live", map[string]any{
		"type":      2,
		"createdAt": nowTime.Add(-10 * time.Second).UTC().Format(time.RFC3339Nano),
		"toolFormerData": map[string]any{
			"name":       "run_terminal_command_v2",
			"status":     "loading",
			"toolCallId": "0_tool_live_cache",
			"additionalData": map[string]any{
				"status":      "running",
				"startedAtMs": now,
			},
		},
	})
	// Advance db mtime slightly in case filesystem timestamp granularity matches prior write.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb-wal"), future, future)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb"), future, future)

	waits = cursorWaiting(false)
	if len(waits) != 0 {
		t.Fatalf("in-place running transition should clear wait, got %+v", waits)
	}
	mu.Lock()
	idleCalls, activeCalls := headerCalls[idleID], headerCalls[activeID]
	mu.Unlock()
	if idleCalls != 1 {
		t.Fatalf("unchanged idle composer called cursorConvHeaderPages %d times, want 1", idleCalls)
	}
	if activeCalls != 1 {
		t.Fatalf("active pending composer called cursorConvHeaderPages %d times on in-place check, want 1", activeCalls)
	}

	// Verify oldest-entry eviction trims oldest 128 without clearing recent entries.
	cursorPendingCache.Lock()
	clear(cursorPendingCache.m)
	for i := range 520 {
		cursorPendingCache.m["k-"+strconv.Itoa(i)] = cursorPendingCacheEntry{lastUsed: int64(i + 1)}
	}
	evictOldestCursorPendingLocked(128)
	gotLen := len(cursorPendingCache.m)
	_, hasOld := cursorPendingCache.m["k-0"]
	_, hasOldEdge := cursorPendingCache.m["k-127"]
	_, hasKept := cursorPendingCache.m["k-128"]
	_, hasNewest := cursorPendingCache.m["k-519"]
	clear(cursorPendingCache.m)
	cursorPendingCache.Unlock()
	if gotLen != 392 || hasOld || hasOldEdge || !hasKept || !hasNewest {
		t.Fatalf("eviction mismatch: len=%d hasOld=%v hasOldEdge=%v hasKept=%v hasNewest=%v",
			gotLen, hasOld, hasOldEdge, hasKept, hasNewest)
	}
}

func TestWave2CommandHintsDisambiguateParallelSSH(t *testing.T) {
	cmdA := "ssh -o ConnectTimeout=8 -o StrictHostKeyChecking=no -o BatchMode=yes alice@198.51.100.10 'cd /srv/example-repo && ./scripts/deploy-alpha.sh'"
	cmdB := "ssh -o ConnectTimeout=8 -o StrictHostKeyChecking=no -o BatchMode=yes alice@198.51.100.10 'cd /srv/example-repo && ./scripts/deploy-beta.sh'"

	hintsA := cursorCommandHints(cmdA)
	hintsB := cursorCommandHints(cmdB)
	if !slices.Contains(hintsA, cmdA) || !slices.Contains(hintsA, "./scripts/deploy-alpha.sh") {
		t.Fatalf("hintsA missing full command or distinctive segment: %+v", hintsA)
	}
	if !slices.Contains(hintsB, cmdB) || !slices.Contains(hintsB, "./scripts/deploy-beta.sh") {
		t.Fatalf("hintsB missing full command or distinctive segment: %+v", hintsB)
	}
	for _, h := range hintsA {
		if !strings.Contains(cmdA, h) {
			t.Fatalf("hint %q is not a verbatim substring of cmdA", h)
		}
		if strings.Contains(cmdB, h) {
			t.Fatalf("hint %q from cmdA must not match cmdB", h)
		}
	}
	for _, h := range hintsB {
		if !strings.Contains(cmdB, h) {
			t.Fatalf("hint %q is not a verbatim substring of cmdB", h)
		}
		if strings.Contains(cmdA, h) {
			t.Fatalf("hint %q from cmdB must not match cmdA", h)
		}
	}
	for _, forbidden := range []string{"alice@198.51.100.10", "198.51.100.10", "/srv/example-repo"} {
		if slices.Contains(hintsA, forbidden) || slices.Contains(hintsB, forbidden) {
			t.Fatalf("loose shared token %q must not appear in hints: A=%+v B=%+v", forbidden, hintsA, hintsB)
		}
	}

	// Short parallel commands sharing a hostname must keep full command identity without loose host tokens.
	hostCheck := "ssh build-host ./check"
	hostDel := "scp build-host ./delete"
	checkHints := cursorCommandHints(hostCheck)
	delHints := cursorCommandHints(hostDel)
	if !slices.Contains(checkHints, hostCheck) || slices.Contains(checkHints, "build-host") || slices.Contains(checkHints, "./check") {
		t.Fatalf("unexpected hints for %q: %+v", hostCheck, checkHints)
	}
	for _, h := range checkHints {
		if strings.Contains(hostDel, h) {
			t.Fatalf("hint %q from %q must not match %q", h, hostCheck, hostDel)
		}
	}
	if !slices.Contains(delHints, hostDel) || slices.Contains(delHints, "build-host") {
		t.Fatalf("unexpected hints for %q: %+v", hostDel, delHints)
	}

	pipeA := "ssh -o ConnectTimeout=8 alice@198.51.100.10 'cd /srv/example-repo && go test ./cmd/agent-monitor -run TestWave2Alpha | tail -n 20'"
	pipeB := "ssh -o ConnectTimeout=8 alice@198.51.100.10 'cd /srv/example-repo && go test ./cmd/agent-monitor -run TestWave2Beta | tail -n 20'"
	pHintsA := cursorCommandHints(pipeA)
	pHintsB := cursorCommandHints(pipeB)
	if !slices.Contains(pHintsA, "go test ./cmd/agent-monitor -run TestWave2Alpha") {
		t.Fatalf("pipeA missing full test segment: %+v", pHintsA)
	}
	if !slices.Contains(pHintsB, "go test ./cmd/agent-monitor -run TestWave2Beta") {
		t.Fatalf("pipeB missing full test segment: %+v", pHintsB)
	}
	for _, h := range pHintsA {
		if !strings.Contains(pipeA, h) {
			t.Fatalf("pipe hint %q is not a verbatim substring of pipeA", h)
		}
		if strings.Contains(pipeB, h) {
			t.Fatalf("pipeA hint %q must not match pipeB", h)
		}
	}
	for _, h := range pHintsB {
		if !strings.Contains(pipeB, h) {
			t.Fatalf("pipe hint %q is not a verbatim substring of pipeB", h)
		}
		if strings.Contains(pipeA, h) {
			t.Fatalf("pipeB hint %q must not match pipeA", h)
		}
	}
}

func TestWave2NeedsYouSingleCursorScanAndAXFailureLogs(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)

	prevStore, prevAppr, prevPerm := store, approvalStore, permStore
	store, approvalStore, permStore = NewStore(), nil, nil
	t.Cleanup(func() { store, approvalStore, permStore = prevStore, prevAppr, prevPerm })

	now := time.Now().UnixMilli()
	chatID := "chat-single-scan"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Single Scan"}')`,
		chatID, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerConvHeaders:"+chatID+":0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+chatID+":b1", makeWave2PendingShellBubble("0_tool_single", "echo once", time.Now().Add(-5*time.Second)))

	var promptKey string
	t.Run("needsYou_single_scan", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		prevFn := cursorGetConvHeaderPagesFn()
		t.Cleanup(cursorSetConvHeaderPagesFnForTest(func(d *sql.DB, composerID string) []cursorHeaderPage {
			if composerID == chatID {
				mu.Lock()
				calls++
				mu.Unlock()
			}
			return prevFn(d, composerID)
		}))

		items := needsYou()
		if len(items) != 1 || items[0].SessionID != "cursor:"+chatID {
			t.Fatalf("needsYou items = %+v, want 1 item for %s", items, chatID)
		}
		promptKey = items[0].PromptKey
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("needsYou scanned composer headers %d times, want 1", gotCalls)
		}
	})

	t.Run("deskAX_failure_log", func(t *testing.T) {
		var logBuf wave2LockedBuffer
		prevWriter := log.Writer()
		log.SetOutput(&logBuf)
		t.Cleanup(func() { log.SetOutput(prevWriter) })

		err := deskAXRunOp(deskAXOp{
			Op: "accept", ComposerID: "chat-log-1", SubagentID: "sub-log-1",
			TargetTabID: "sub-log-1", RequireMatch: true, Text: "secret-token-should-not-log",
		}, 20*time.Millisecond)
		if err == nil {
			t.Fatal("expected deskAXRunOp error with no bridge connected")
		}
		logged := logBuf.String()
		for _, want := range []string{"desk-ax fail:", "op=accept", "chat=chat-log-1", "subagent=sub-log-1", "targetTab=sub-log-1", "requireMatch=true", "elapsedMs="} {
			if !strings.Contains(logged, want) {
				t.Fatalf("deskAX error log missing %q:\n%s", want, logged)
			}
		}
		if strings.Contains(logged, "secret-token-should-not-log") {
			t.Fatalf("deskAX error log must not print Text body:\n%s", logged)
		}
	})

	t.Run("prompt_answer_502_log", func(t *testing.T) {
		if promptKey == "" {
			t.Fatal("promptKey not populated by needsYou_single_scan")
		}
		var logBuf wave2LockedBuffer
		prevWriter := log.Writer()
		log.SetOutput(&logBuf)
		t.Cleanup(func() { log.SetOutput(prevWriter) })

		mux := http.NewServeMux()
		registerPromptAnswerRoute(mux)
		deskAX.Lock()
		deskAX.clients["fake-bridge"] = &deskAXClient{axTrusted: true, cursorRunning: true, proto: 2, seen: time.Now(), wake: make(chan struct{}, 1)}
		deskAX.Unlock()
		t.Cleanup(func() {
			deskAX.Lock()
			delete(deskAX.clients, "fake-bridge")
			deskAX.Unlock()
		})

		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				select {
				case <-stop:
					return
				default:
				}
				deskAX.Lock()
				c := deskAX.clients["fake-bridge"]
				if c != nil && len(c.ops) > 0 {
					op := c.ops[0]
					c.ops = c.ops[1:]
					ch := deskAX.waiters[op.ID]
					deskAX.Unlock()
					if ch != nil {
						ch <- deskAXResult{ok: false, err: "simulated AX failure"}
					}
					return
				}
				deskAX.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		}()

		body := `{"answer":"yes","key":"` + promptKey + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/session/prompt/cursor:"+chatID, strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		close(stop)
		<-done

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("POST /api/session/prompt status = %d, want 502 (body=%s)", rec.Code, rec.Body.String())
		}
		pLogged := logBuf.String()
		for _, want := range []string{"prompt-answer 502:", "op=yes", "chat=" + chatID, "elapsedMs=", "simulated AX failure"} {
			if !strings.Contains(pLogged, want) {
				t.Fatalf("502 log missing %q:\n%s", want, pLogged)
			}
		}
	})
}

func TestWave2CursorDismissedIsolatedAcrossStateDirSwitches(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	t.Cleanup(func() {
		cursorDismissed.Lock()
		cursorDismissed.m = map[string]string{}
		cursorDismissed.at = map[string]time.Time{}
		cursorDismissed.fps = map[string]map[string]time.Time{}
		cursorDismissed.loadedDir = ""
		cursorDismissed.Unlock()
	})

	t.Setenv("AGENT_MONITOR_HOME", dir1)
	cursorDismissWait("chat-a", "cursor-wait:chat-a:fp-a")
	if !cursorIsDismissed("chat-a", "fp-a") {
		t.Fatal("expected chat-a dismissed in dir1")
	}

	t.Setenv("AGENT_MONITOR_HOME", dir2)
	if cursorIsDismissed("chat-a", "fp-a") {
		t.Fatal("dismissal from dir1 leaked into empty dir2")
	}
	cursorDismissWait("chat-b", "cursor-wait:chat-b:fp-b")
	if !cursorIsDismissed("chat-b", "fp-b") || cursorIsDismissed("chat-a", "fp-a") {
		t.Fatal("dir2 should hold only chat-b dismissal")
	}

	t.Setenv("AGENT_MONITOR_HOME", dir1)
	if !cursorIsDismissed("chat-a", "fp-a") {
		t.Fatal("switching back to dir1 should reload chat-a dismissal")
	}
	if cursorIsDismissed("chat-b", "fp-b") {
		t.Fatal("dismissal from dir2 leaked back into dir1")
	}
}

func TestWave2TransientDBOpenFailureDoesNotPoisonCache(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	t.Cleanup(cursorSetLogsDirForTest(t.TempDir()))

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	chatID := "chat-transient-open"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Transient Test"}')`,
		chatID, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerConvHeaders:"+chatID+":0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+chatID+":b1", makeWave2PendingShellBubble("0_tool_tr1", "echo transient", nowTime.Add(-5*time.Second)))

	// Subcase 1: initial transient error leaves stamp blank so the next call retries without any file change.
	openAttempts := 0
	failOpen := true
	t.Cleanup(cursorSetOpenDesktopForTest(func() (*sql.DB, error) {
		openAttempts++
		if failOpen {
			return nil, errors.New("transient sqlite busy")
		}
		return openCursorDesktop()
	}))

	if waits := cursorWaiting(false); len(waits) != 0 {
		t.Fatalf("expected 0 waits on initial open failure, got %+v", waits)
	}
	if snap := cursorWaitSnap.Load(); snap != nil {
		t.Fatalf("initial open failure must not store a live snapshot: %+v", snap)
	}
	failOpen = false
	waits := cursorWaiting(false)
	if len(waits) != 1 || waits[0].ID != chatID {
		t.Fatalf("expected retry after initial failure to find prompt without file change, got %+v", waits)
	}
	if openAttempts != 2 {
		t.Fatalf("openAttempts = %d, want 2", openAttempts)
	}

	// Subcase 2: transient failure after valid snapshot preserves previous waits and retries on next tick.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb-wal"), future, future)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb"), future, future)
	failOpen = true
	kept := cursorWaiting(false)
	if len(kept) != 1 || kept[0].ID != chatID {
		t.Fatalf("transient open failure poisoned cache with empty waits: %+v", kept)
	}
	cursorWaitCache.Lock()
	cachedStamp, cachedDBStamp := cursorWaitCache.stamp, cursorWaitCache.dbStamp
	cursorWaitCache.Unlock()
	if cachedStamp != "" || cachedDBStamp != "" {
		t.Fatalf("failed refresh must clear stamps to force retry, got stamp=%q dbStamp=%q", cachedStamp, cachedDBStamp)
	}
	if snap := cursorWaitSnap.Load(); snap == nil || len(snap.list) != 1 || snap.stamp != "" {
		t.Fatalf("snapshot after transient failure = %+v, want preserved list with empty stamp", snap)
	}

	failOpen = false
	recovered := cursorWaiting(false)
	if len(recovered) != 1 || recovered[0].ID != chatID {
		t.Fatalf("expected recovery after transient failure, got %+v", recovered)
	}
	if openAttempts != 4 {
		t.Fatalf("openAttempts after recovery = %d, want 4", openAttempts)
	}
}

func TestWave2ClearCacheRefreshesSynchronouslyWithRefresherRunning(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	t.Cleanup(cursorSetLogsDirForTest(t.TempDir()))

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	chatID := "chat-sync-after-clear"
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Fresh Chat"}')`,
		chatID, now-60_000, now-1_000, now-1_000, now-1_000); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerConvHeaders:"+chatID+":0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+chatID+":b1", makeWave2PendingShellBubble("0_tool_sync1", "echo fresh", nowTime.Add(-5*time.Second)))

	prevRunning := cursorWaitRefresherRunning.Swap(true)
	t.Cleanup(func() { cursorWaitRefresherRunning.Store(prevRunning) })

	// Seed a stale snapshot from an earlier test, then clear and verify cursorWaiting(false) refreshes synchronously.
	stale := []cursorWait{{ID: "stale-from-previous-test"}}
	cursorWaitCache.Lock()
	cursorWaitCache.stamp = "stale-stamp"
	cursorWaitCache.dbStamp = "stale-db-stamp"
	cursorWaitCache.list = stale
	cursorWaitCache.Unlock()
	cursorWaitSnap.Store(&cursorWaitSnapshot{at: time.Now(), stamp: "stale-stamp", list: stale})

	clearCursorWaitCache()
	if snap := cursorWaitSnap.Load(); snap != nil {
		t.Fatalf("clearCursorWaitCache must clear cursorWaitSnap, got %+v", snap)
	}
	cursorWaitCache.Lock()
	staleList, staleRaw, staleStamp, staleDB := cursorWaitCache.list, cursorWaitCache.rawDBList, cursorWaitCache.stamp, cursorWaitCache.dbStamp
	cursorWaitCache.Unlock()
	if staleList != nil || staleRaw != nil || staleStamp != "" || staleDB != "" {
		t.Fatalf("clearCursorWaitCache left stale fields: list=%v raw=%v stamp=%q db=%q", staleList, staleRaw, staleStamp, staleDB)
	}

	// Unpause refresher check: both nil snap and empty-stamp snap must refresh synchronously.
	cursorWaitRefresherPaused.Store(false)
	defer cursorWaitRefresherPaused.Store(true)
	got := cursorWaiting(false)
	if len(got) != 1 || got[0].ID != chatID {
		t.Fatalf("cursorWaiting(false) after clearCursorWaitCache = %+v, want [%s]", got, chatID)
	}

	cursorWaitSnap.Store(&cursorWaitSnapshot{at: time.Now(), stamp: "", list: stale})
	got = cursorWaiting(false)
	if len(got) != 1 || got[0].ID != chatID {
		t.Fatalf("cursorWaiting(false) with empty-stamp snap = %+v, want [%s]", got, chatID)
	}
}

func TestWave2ResumedSubagentNewerTaskBubbleWinsAndExactToolCallID(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	t.Cleanup(cursorSetLogsDirForTest(t.TempDir()))

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	created := nowTime.Add(-20 * time.Second)

	insertHeader := func(id string, isSub int, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, now-120_000, now-2_000, isSub, now-2_000, now-2_000, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	// Subcase 1: resumed subagent has an older completed task_v2 matching subagentInfo.toolCallId and a newer live task_v2.
	rootResume := "root-resume-1"
	subResume := "sub-resume-1"
	insertHeader(rootResume, 0, map[string]any{"name": "Resume Root"})
	insertHeader(subResume, 1, map[string]any{
		"name":         "Resumed Worker",
		"subagentInfo": map[string]any{"parentComposerId": rootResume, "rootParentConversationId": rootResume, "toolCallId": "0_tool_old"},
	})
	putWave2KV(t, db, "composerData:"+subResume, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+subResume+":0", []cursorBubbleHead{{BubbleID: "t1/t:0_tool_res_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+subResume+":t1/t:0_tool_res_shell", makeWave2PendingShellBubble("0_tool_res_shell", "echo resumed", created))
	putWave2KV(t, db, "composerConvHeaders:"+rootResume+":0", []cursorBubbleHead{
		{BubbleID: "turn0/t:0_tool_old", Type: 2},
		{BubbleID: "turn1/t:0_tool_new", Type: 2},
	})
	putWave2KV(t, db, "bubbleId:"+rootResume+":turn0/t:0_tool_old", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "completed", "toolCallId": "0_tool_old",
			"additionalData": map[string]any{"status": "success", "terminationReason": "completed", "subagentComposerId": subResume},
		},
	})
	putWave2KV(t, db, "bubbleId:"+rootResume+":turn1/t:0_tool_new", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "0_tool_new",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": subResume},
		},
	})

	// Subcase 2: SQL key fallback must ignore prefix-colliding tc_10 and non-task bubbles with matching key substring.
	rootFallback := "root-fallback-1"
	subFallback := "sub-fallback-1"
	insertHeader(rootFallback, 0, map[string]any{"name": "Fallback Root"})
	insertHeader(subFallback, 1, map[string]any{
		"name":         "Prefix Worker",
		"subagentInfo": map[string]any{"parentComposerId": rootFallback, "rootParentConversationId": rootFallback, "toolCallId": "tc_1"},
	})
	putWave2KV(t, db, "composerData:"+subFallback, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+subFallback+":0", []cursorBubbleHead{{BubbleID: "t1/t:0_tool_fb_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+subFallback+":t1/t:0_tool_fb_shell", makeWave2PendingShellBubble("0_tool_fb_shell", "echo fallback", created))
	putWave2KV(t, db, "bubbleId:"+rootFallback+":0000/t:tc_1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{"name": "run_terminal_command_v2", "status": "completed", "toolCallId": "tc_1"},
	})
	putWave2KV(t, db, "bubbleId:"+rootFallback+":0001/t:tc_10", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{"name": "task_v2", "status": "completed", "toolCallId": "tc_10"},
	})
	putWave2KV(t, db, "bubbleId:"+rootFallback+":0002/t:tc_1", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "tc_1",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": subFallback},
		},
	})

	waits := cursorWaiting(true)
	gotSubs := map[string]bool{}
	for _, w := range waits {
		gotSubs[w.SubagentID] = true
	}
	if !gotSubs[subResume] {
		t.Fatalf("resumed subagent %s was wrongly filtered by older completed task_v2: %+v", subResume, waits)
	}
	if !gotSubs[subFallback] {
		t.Fatalf("fallback subagent %s was wrongly filtered by prefix-colliding tc_10 or non-task bubble: %+v", subFallback, waits)
	}
}

func TestWave2AgentHostLogBacklogDrainsAcrossChunks(t *testing.T) {
	resetWave2CursorTestState(t)
	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	ahLog := makeWave2AgentHostLog(t, logsRoot)

	prevCap := cursorAgentHostMaxDeltaRead.Swap(256)
	t.Cleanup(func() { cursorAgentHostMaxDeltaRead.Store(prevCap) })

	base := time.Now().Add(-30 * time.Second)
	fmtTS := func(d time.Duration) string { return base.Add(d).Format("2006-01-02 15:04:05.000") }

	var sb strings.Builder
	sb.WriteString(fmtTS(1*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_backlog"}` + "\n")
	for i := range 25 {
		sb.WriteString(fmtTS(2*time.Second) + " [info] noisy filler line number " + strconv.Itoa(i) + " " + strings.Repeat("x", 60) + "\n")
	}
	sb.WriteString(fmtTS(5*time.Second) + ` [info] Shell stream: approval gate allowed command {"toolCallId":"0_tool_backlog"}` + "\n")
	content := sb.String()
	if err := os.WriteFile(ahLog, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// First scan reads only one 256-byte chunk and must not cache stamp or EOF size while unread bytes remain.
	snap := cursorAgentHostSnapshot()
	if !snap.hasOpenApproval("0_tool_backlog", time.Now()) {
		t.Fatal("expected first chunk to parse requesting shell approval")
	}
	if snap.isToolCallResolved("0_tool_backlog", base.UnixMilli()) {
		t.Fatal("first 256-byte chunk should not have reached the trailing resolution line yet")
	}
	cursorAgentHostTailer.Lock()
	firstStamp := cursorAgentHostTailer.stamp
	firstHasBacklog := cursorAgentHostTailer.hasBacklog
	firstFS := cursorAgentHostTailer.files[ahLog]
	firstSize, firstOff := int64(-1), int64(0)
	if firstFS != nil {
		firstSize, firstOff = firstFS.size, firstFS.offset
	}
	cursorAgentHostTailer.Unlock()
	if firstStamp != "" || !firstHasBacklog || firstSize == int64(len(content)) || firstOff != 256 {
		t.Fatalf("expected uncached backlog after first chunk: stamp=%q backlog=%v size=%d off=%d total=%d",
			firstStamp, firstHasBacklog, firstSize, firstOff, len(content))
	}

	// Subsequent scans with no file changes must keep draining until EOF and parse the resolution line.
	drained := false
	for range 30 {
		snap = cursorAgentHostSnapshot()
		if snap.isToolCallResolved("0_tool_backlog", base.UnixMilli()) {
			drained = true
			break
		}
	}
	if !drained {
		t.Fatal("subsequent cursorAgentHostSnapshot calls failed to drain backlog to EOF")
	}
	cursorAgentHostTailer.Lock()
	endStamp := cursorAgentHostTailer.stamp
	endHasBacklog := cursorAgentHostTailer.hasBacklog
	endFS := cursorAgentHostTailer.files[ahLog]
	endSize, endOff := int64(-1), int64(0)
	if endFS != nil {
		endSize, endOff = endFS.size, endFS.offset
	}
	cursorAgentHostTailer.Unlock()
	if endStamp == "" || endHasBacklog || endSize != int64(len(content)) || endOff != int64(len(content)) {
		t.Fatalf("expected cached EOF state after draining: stamp=%q backlog=%v size=%d off=%d total=%d",
			endStamp, endHasBacklog, endSize, endOff, len(content))
	}
}

func TestWave2PendingCacheLayoutAAndSecondBubbleAndSQLError(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	t.Cleanup(cursorSetLogsDirForTest(t.TempDir()))

	nowTime := time.Now()
	now := nowTime.UnixMilli()
	layoutAID := "chat-layout-a"
	layoutBID := "chat-layout-b-multi"
	recentIdleID := "chat-layout-b-recent-idle"
	oldIdleID := "chat-layout-b-old-idle"

	insertComp := func(id string, updated int64) {
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Test"}')`,
			id, updated-60_000, updated, updated, updated); err != nil {
			t.Fatal(err)
		}
	}
	insertComp(layoutAID, now-10_000)
	insertComp(layoutBID, now-8_000)
	insertComp(recentIdleID, now-6_000)
	insertComp(oldIdleID, now-int64(2*time.Hour/time.Millisecond))

	putWave2KV(t, db, "composerData:"+layoutAID, map[string]any{"fullConversationHeadersOnly": []cursorBubbleHead{}})
	putWave2KV(t, db, "composerConvHeaders:"+layoutBID+":0", []cursorBubbleHead{{BubbleID: "b1", Type: 2}, {BubbleID: "b2", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+layoutBID+":b1", makeWave2PendingShellBubble("0_tool_b1", "echo b1", nowTime.Add(-15*time.Second)))
	putWave2KV(t, db, "bubbleId:"+layoutBID+":b2", map[string]any{
		"type": 2, "toolFormerData": map[string]any{"name": "run_terminal_command_v2", "status": "loading", "toolCallId": "0_tool_b2", "additionalData": map[string]any{"status": "running", "startedAtMs": now}},
	})
	putWave2KV(t, db, "composerConvHeaders:"+recentIdleID+":0", []cursorBubbleHead{{BubbleID: "r1", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+recentIdleID+":r1", map[string]any{
		"type": 2, "toolFormerData": map[string]any{"name": "run_terminal_command_v2", "status": "loading", "toolCallId": "0_tool_r1", "additionalData": map[string]any{"status": "running", "startedAtMs": now}},
	})
	putWave2KV(t, db, "composerConvHeaders:"+oldIdleID+":0", []cursorBubbleHead{{BubbleID: "o1", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+oldIdleID+":o1", map[string]any{"type": 2, "text": "Old finished reply."})

	var mu sync.Mutex
	headerCalls := map[string]int{}
	prevFn := cursorGetConvHeaderPagesFn()
	t.Cleanup(cursorSetConvHeaderPagesFnForTest(func(d *sql.DB, composerID string) []cursorHeaderPage {
		mu.Lock()
		headerCalls[composerID]++
		mu.Unlock()
		return prevFn(d, composerID)
	}))

	// Initial scan: only layoutB's b1 is pending.
	waits := cursorWaiting(false)
	if len(waits) != 1 || waits[0].ID != layoutBID || waits[0].ToolCallID != "0_tool_b1" {
		t.Fatalf("initial waits = %+v, want only layoutB b1", waits)
	}

	// Mutate Layout A headers and Layout B bubbles in-place without changing composerHeaders or convHeaders.
	putWave2KV(t, db, "composerData:"+layoutAID, map[string]any{"fullConversationHeadersOnly": []cursorBubbleHead{{BubbleID: "a1", Type: 2}}})
	putWave2KV(t, db, "bubbleId:"+layoutAID+":a1", makeWave2PendingShellBubble("0_tool_a1", "echo layoutA", nowTime.Add(-4*time.Second)))
	putWave2KV(t, db, "bubbleId:"+layoutBID+":b2", makeWave2PendingShellBubble("0_tool_b2", "echo b2", nowTime.Add(-3*time.Second)))
	putWave2KV(t, db, "bubbleId:"+recentIdleID+":r1", makeWave2PendingShellBubble("0_tool_r1", "echo r1", nowTime.Add(-2*time.Second)))
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb-wal"), future, future)
	_ = os.Chtimes(filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb"), future, future)

	waits = cursorWaiting(false)
	gotTC := map[string]bool{}
	for _, w := range waits {
		gotTC[w.ToolCallID] = true
	}
	for _, wantTC := range []string{"0_tool_a1", "0_tool_b1", "0_tool_b2", "0_tool_r1"} {
		if !gotTC[wantTC] {
			t.Fatalf("missing expected pending bubble %s after dbStamp change; got waits: %+v", wantTC, waits)
		}
	}
	mu.Lock()
	bCalls, rCalls, oldCalls := headerCalls[layoutBID], headerCalls[recentIdleID], headerCalls[oldIdleID]
	mu.Unlock()
	if bCalls != 1 || rCalls != 1 || oldCalls != 1 {
		t.Fatalf("Layout B header pages rescanned unexpectedly: layoutB=%d recentIdle=%d oldIdle=%d (want 1 each)", bCalls, rCalls, oldCalls)
	}

	// Transient SQL error in cursorFetchBubblesBatched must not overwrite positive cache entries with nil.
	closedDB, err := openCursorDesktop()
	if err != nil {
		t.Fatal(err)
	}
	_ = closedDB.Close()

	cacheKey := cursorDesktopDir() + "\x00" + layoutBID
	cursorPendingCache.Lock()
	cachedEntry := cursorPendingCache.m[cacheKey]
	cursorPendingCache.Unlock()
	if len(cachedEntry.infos) != 2 {
		t.Fatalf("expected 2 cached infos for layoutB before SQL error, got %d", len(cachedEntry.infos))
	}

	gotOnErr := cursorPendingBubbleInfoRaw(closedDB, layoutBID, cachedEntry.meta, "changed-db-stamp-on-err", true)
	if len(gotOnErr) != 2 {
		t.Fatalf("SQL error dropped cached pending infos: got %d, want 2", len(gotOnErr))
	}
	cursorPendingCache.Lock()
	afterErr := cursorPendingCache.m[cacheKey]
	cursorPendingCache.Unlock()
	if len(afterErr.infos) != 2 {
		t.Fatalf("SQL error overwrote cursorPendingCache entry: got %d infos, want 2", len(afterErr.infos))
	}
}
