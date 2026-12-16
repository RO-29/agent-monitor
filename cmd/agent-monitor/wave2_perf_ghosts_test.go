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
		"type":           2,
		"toolFormerData": map[string]any{"name": "run_terminal_command_v2", "status": "completed", "toolCallId": "tc_1"},
	})
	putWave2KV(t, db, "bubbleId:"+rootFallback+":0001/t:tc_10", map[string]any{
		"type":           2,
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

func TestWave3GhostSubagentStaleOrDisposedApprovalDropped(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}

	nowTime := time.Now()
	nowMs := nowTime.UnixMilli()
	fmtTS := func(at time.Time) string { return at.Format("2006-01-02 15:04:05.000") }
	rootID := "root-active-1"

	insertHeader := func(id string, isSub int, updatedMs, checkpointMs int64, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, nowMs-8*3600_000, updatedMs, isSub, updatedMs, checkpointMs, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	insertHeader(rootID, 0, nowMs-2_000, nowMs-1_000, map[string]any{"name": "Active Parent"})
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})
	if _, err := db.Exec(`INSERT INTO ItemTable(key, value) VALUES(?, ?)`,
		"glass.agentConversationPanes."+rootID, `{"version":1,"tabAgentIds":["`+rootID+`"],"activeTabId":"`+rootID+`"}`); err != nil {
		t.Fatal(err)
	}

	// Place ghost task_v2 bubbles >65 headers back so parent checks exercise cursorParentTaskBubbleByToolCallID.
	parentHeads := []cursorBubbleHead{
		{BubbleID: "turn0/t:0_tool_parent_stale", Type: 2},
		{BubbleID: "turn0/t:0_tool_parent_disp", Type: 2},
		{BubbleID: "turn0/t:0_tool_parent_fresh", Type: 2},
	}
	for i := range 70 {
		parentHeads = append(parentHeads, cursorBubbleHead{BubbleID: "filler-" + strconv.Itoa(i), Type: 2})
	}
	parentHeads = append(parentHeads, cursorBubbleHead{BubbleID: "turn9/t:0_tool_parent_live", Type: 2})
	putWave2KV(t, db, "composerConvHeaders:"+rootID+":000000", parentHeads)

	putTaskBubble := func(tcID, childID, status, adStatus, termReason string) {
		ad := map[string]any{
			"status":             adStatus,
			"subagentComposerId": childID,
			"backgrounded":       true,
		}
		if termReason != "" {
			ad["terminationReason"] = termReason
			ad["backgroundCompletionStatus"] = adStatus
		}
		putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:"+tcID, map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"tool":           48,
				"name":           "task_v2",
				"status":         status,
				"toolCallId":     tcID,
				"additionalData": ad,
			},
		})
	}

	// Ghost A: exact e42d29b2 shape (terminal parent task_v2, !inGlassTab, 3.6h-old unanswered requesting shell approval).
	ghostStale := "ghost-stale-open"
	staleAt := nowTime.Add(-3*time.Hour - 40*time.Minute)
	insertHeader(ghostStale, 1, staleAt.UnixMilli(), nowMs-90*60_000, map[string]any{
		"name":                      "Stale Direct Resume Subagent",
		"hasBlockingPendingActions": true,
		"subagentInfo": map[string]any{
			"parentComposerId":         rootID,
			"rootParentConversationId": rootID,
			"toolCallId":               "0_tool_parent_stale",
			"toolCallIdHistory":        []string{"0_tool_parent_stale"},
		},
	})
	putWave2KV(t, db, "composerData:"+ghostStale, map[string]any{"status": "aborted", "unfinishedRunAt": staleAt.UnixMilli()})
	putWave2KV(t, db, "composerConvHeaders:"+ghostStale+":000000", []cursorBubbleHead{{BubbleID: "turn5/t:0_tool_stale_open", Type: 2}})
	staleBubble := makeWave2PendingShellBubble("0_tool_stale_open", "echo stale", staleAt)
	staleBubble["toolFormerData"].(map[string]any)["additionalData"].(map[string]any)["reviewData"] = map[string]any{
		"status": "Requested", "selectedOption": "rejectAndTellWhatToDoDifferently",
	}
	putWave2KV(t, db, "bubbleId:"+ghostStale+":turn5/t:0_tool_stale_open", staleBubble)
	putTaskBubble("0_tool_parent_stale", ghostStale, "completed", "success", "completed")

	// Ghost B: terminal parent task_v2, !inGlassTab, recent 5m approval whose retried stream was disposed.
	ghostDisp := "ghost-disposed-recent"
	dispReqAt := nowTime.Add(-5 * time.Minute)
	insertHeader(ghostDisp, 1, dispReqAt.UnixMilli(), dispReqAt.UnixMilli(), map[string]any{
		"name": "Disposed Stream Subagent",
		"subagentInfo": map[string]any{
			"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_parent_disp",
		},
	})
	putWave2KV(t, db, "composerData:"+ghostDisp, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+ghostDisp+":000000", []cursorBubbleHead{{BubbleID: "turn1/t:0_tool_disp_recent", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+ghostDisp+":turn1/t:0_tool_disp_recent", makeWave2PendingShellBubble("0_tool_disp_recent", "echo disposed", dispReqAt))
	putTaskBubble("0_tool_parent_disp", ghostDisp, "completed", "success", "completed")

	// Ghost C & D: Background shell approval gate and shell nal.tool_call.success resolutions.
	ghostBG := "ghost-bg-resolved"
	insertHeader(ghostBG, 0, nowMs-4*60_000, nowMs-4*60_000, map[string]any{"name": "BG Resolved Chat"})
	putWave2KV(t, db, "composerData:"+ghostBG, map[string]any{"status": "running"})
	putWave2KV(t, db, "composerConvHeaders:"+ghostBG+":000000", []cursorBubbleHead{
		{BubbleID: "t1/t:0_tool_bg_done", Type: 2},
		{BubbleID: "t2/t:0_tool_nal_done", Type: 2},
	})
	putWave2KV(t, db, "bubbleId:"+ghostBG+":t1/t:0_tool_bg_done", makeWave2PendingShellBubble("0_tool_bg_done", "echo bg", nowTime.Add(-4*time.Minute)))
	putWave2KV(t, db, "bubbleId:"+ghostBG+":t2/t:0_tool_nal_done", makeWave2PendingShellBubble("0_tool_nal_done", "echo nal", nowTime.Add(-4*time.Minute)))

	// Live control 1: running subagent (status=aborted, parent task_v2 loading/running) with 2h-old approval and disposed stream.
	liveRunning := "live-running-old"
	liveOldAt := nowTime.Add(-2 * time.Hour)
	insertHeader(liveRunning, 1, liveOldAt.UnixMilli(), liveOldAt.UnixMilli(), map[string]any{
		"name": "Live Running Subagent",
		"subagentInfo": map[string]any{
			"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_parent_live",
		},
	})
	putWave2KV(t, db, "composerData:"+liveRunning, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+liveRunning+":000000", []cursorBubbleHead{{BubbleID: "t1/t:0_tool_live_old", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+liveRunning+":t1/t:0_tool_live_old", makeWave2PendingShellBubble("0_tool_live_old", "echo live-old", liveOldAt))
	putWave2KV(t, db, "bubbleId:"+rootID+":turn9/t:0_tool_parent_live", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"tool": 48, "name": "task_v2", "status": "loading", "toolCallId": "0_tool_parent_live",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": liveRunning, "backgrounded": true},
		},
	})

	// Live control 2: terminal parent task_v2, !inGlassTab, fresh 1m-old open approval with active stream.
	liveFresh := "live-fresh-direct"
	freshAt := nowTime.Add(-1 * time.Minute)
	insertHeader(liveFresh, 1, freshAt.UnixMilli(), freshAt.UnixMilli(), map[string]any{
		"name": "Fresh Direct Subagent",
		"subagentInfo": map[string]any{
			"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": "0_tool_parent_fresh",
		},
	})
	putWave2KV(t, db, "composerData:"+liveFresh, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+liveFresh+":000000", []cursorBubbleHead{{BubbleID: "t1/t:0_tool_fresh_open", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+liveFresh+":t1/t:0_tool_fresh_open", makeWave2PendingShellBubble("0_tool_fresh_open", "echo fresh", freshAt))
	putTaskBubble("0_tool_parent_fresh", liveFresh, "completed", "success", "completed")

	ahLog := makeWave2AgentHostLog(t, logsRoot)
	var logLines strings.Builder
	logLines.WriteString(fmtTS(nowTime.Add(-8*time.Hour)) + " [info] [cursor-agent-host] subagent inherit cleared child=" + ghostStale + "\n")
	logLines.WriteString(fmtTS(staleAt.Add(time.Second)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","action":"resumeAction","toolCallId":"0_tool_stale_open"}` + "\n")
	logLines.WriteString(fmtTS(liveOldAt.Add(-time.Minute)) + ` [info] Selected Agent Host turn runtime {"conversationId":"` + liveRunning + `","generationUUID":"req-live-old"}` + "\n")
	logLines.WriteString(fmtTS(liveOldAt.Add(time.Second)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","toolCallId":"0_tool_live_old"}` + "\n")
	logLines.WriteString(fmtTS(liveOldAt.Add(40*time.Minute)) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"loop":"local_loop","reqId":"req-live-old"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-10*time.Minute)) + ` [info] Selected Agent Host turn runtime {"conversationId":"` + ghostDisp + `","generationUUID":"req-disp-orig"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-6*time.Minute)) + ` [info] [managed_local_agent_retries] Retrying attempt 1 {"attempt":1,"requestId":"req-disp-retry","originalRequestId":"req-disp-orig"}` + "\n")
	logLines.WriteString(fmtTS(dispReqAt.Add(time.Second)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","action":"resumeAction","toolCallId":"0_tool_disp_recent"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-2*time.Minute)) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"loop":"local_loop","reqId":"req-disp-retry"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-4*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","toolCallId":"0_tool_bg_done"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-3*time.Minute)) + ` [info] Background shell: approval gate allowed command {"loop":"local_loop","toolCallId":"0_tool_bg_done"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-4*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","toolCallId":"0_tool_nal_done"}` + "\n")
	logLines.WriteString(fmtTS(nowTime.Add(-3*time.Minute)) + ` [info] nal.tool_call.success {"loop":"local_loop","harnessToolName":"Shell","toolName":"shell","toolCallId":"0_tool_nal_done"}` + "\n")
	logLines.WriteString(fmtTS(freshAt.Add(time.Second)) + ` [info] Shell permissions: requesting shell approval {"loop":"local_loop","toolCallId":"0_tool_fresh_open"}` + "\n")
	if err := os.WriteFile(ahLog, []byte(logLines.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	waits := cursorWaiting(true)
	gotTC := map[string]bool{}
	for _, w := range waits {
		gotTC[w.ToolCallID] = true
	}
	for _, dropped := range []string{"0_tool_stale_open", "0_tool_disp_recent", "0_tool_bg_done", "0_tool_nal_done"} {
		if gotTC[dropped] {
			t.Fatalf("ghost/resolved toolCallId %s should be filtered out, got waits: %+v", dropped, waits)
		}
	}
	for _, kept := range []string{"0_tool_live_old", "0_tool_fresh_open"} {
		if !gotTC[kept] {
			t.Fatalf("live toolCallId %s missing from waits: %+v", kept, waits)
		}
	}
}

func TestWave3AgentHostSnapshotHeapBoundsAndReuse(t *testing.T) {
	resetWave2CursorTestState(t)
	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))

	active1 := makeWave2AgentHostLog(t, logsRoot)
	logDir := filepath.Dir(active1)
	active2 := filepath.Join(logDir, "Cursor Agent Host.workspaceId-test.active2.log")
	archived := filepath.Join(logDir, "Cursor Agent Host.workspaceId-test.archived.log")

	nowTime := time.Now()
	fmtTS := func(at time.Time) string { return at.Format("2006-01-02 15:04:05.000") }

	// Archived file (>24h mtime) must not be discovered or tailed.
	archivedLine := fmtTS(nowTime.Add(-1*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_archived_file"}` + "\n"
	if err := os.WriteFile(archived, []byte(archivedLine), 0o644); err != nil {
		t.Fatal(err)
	}
	oldMtime := nowTime.Add(-25 * time.Hour)
	if err := os.Chtimes(archived, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	// Active files hold both a >24h entry (must be dropped) and a recent entry (must be retained).
	active1Content := fmtTS(nowTime.Add(-25*time.Hour)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_old_entry"}` + "\n" +
		fmtTS(nowTime.Add(-2*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_recent_1"}` + "\n"
	if err := os.WriteFile(active1, []byte(active1Content), 0o644); err != nil {
		t.Fatal(err)
	}
	active2Content := fmtTS(nowTime.Add(-2*time.Minute)) + " [info] [cursor-agent-host] subagent inherit cleared child=sub-active-2\n"
	if err := os.WriteFile(active2, []byte(active2Content), 0o644); err != nil {
		t.Fatal(err)
	}

	snap1 := cursorAgentHostSnapshot()
	if snap1.approvalRequested["0_tool_archived_file"] != 0 {
		t.Fatal("archived >24h log file should not be tailed")
	}
	if snap1.approvalRequested["0_tool_old_entry"] != 0 {
		t.Fatal("log entry older than 24h should not be retained")
	}
	if !snap1.hasOpenApproval("0_tool_recent_1", time.Now()) {
		t.Fatal("recent entry 0_tool_recent_1 missing from snapshot")
	}
	if snap1.subagentCleared["sub-active-2"] == 0 {
		t.Fatal("recent sub-active-2 clear missing from snapshot")
	}
	cursorAgentHostTailer.Lock()
	_, trackedArchived := cursorAgentHostTailer.files[archived]
	_, trackedActive2 := cursorAgentHostTailer.files[active2]
	cursorAgentHostTailer.Unlock()
	if trackedArchived || !trackedActive2 {
		t.Fatalf("unexpected files map state: archived=%v active2=%v", trackedArchived, trackedActive2)
	}

	// Unchanged tick and irrelevant log append must reuse the exact same *cursorAgentHostState pointer.
	if snap2 := cursorAgentHostSnapshot(); snap2 != snap1 {
		t.Fatal("unchanged tick allocated a new snapshot instead of reusing pointer")
	}
	appendTo := func(path, s string) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}
	appendTo(active1, fmtTS(nowTime.Add(-1*time.Minute))+` [info] Running step {"loop":"local_loop"}`+"\n")
	active1Info, err := os.Stat(active1)
	if err != nil {
		t.Fatal(err)
	}
	if snap3 := cursorAgentHostSnapshot(); snap3 != snap1 {
		t.Fatal("irrelevant log append allocated a new snapshot instead of reusing pointer")
	}
	cursorAgentHostTailer.Lock()
	gotOff := cursorAgentHostTailer.files[active1].offset
	cursorAgentHostTailer.Unlock()
	if gotOff != active1Info.Size() {
		t.Fatalf("tailer offset after irrelevant append = %d, want %d", gotOff, active1Info.Size())
	}

	// Aging active2 past 24h must prune its entry from cursorAgentHostTailer.files on the next scan.
	if err := os.Chtimes(active2, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
	_ = cursorAgentHostSnapshot()
	cursorAgentHostTailer.Lock()
	_, stillTrackedActive2 := cursorAgentHostTailer.files[active2]
	cursorAgentHostTailer.approvalRequested["0_tool_injected_stale"] = nowTime.Add(-25 * time.Hour).UnixMilli()
	cursorAgentHostTailer.Unlock()
	if stillTrackedActive2 {
		t.Fatal("stale >24h file state was not pruned from cursorAgentHostTailer.files")
	}
	snapPruned := cursorAgentHostSnapshot()
	if snapPruned == snap1 || snapPruned.approvalRequested["0_tool_injected_stale"] != 0 {
		t.Fatal("injected >24h entry was not pruned on idle scan")
	}
	cursorAgentHostTailer.Lock()
	_, stillInTailer := cursorAgentHostTailer.approvalRequested["0_tool_injected_stale"]
	cursorAgentHostTailer.Unlock()
	if stillInTailer {
		t.Fatal("injected >24h entry remained in tailer map after prune")
	}

	// Map cap keeps only the 2,048 newest entries.
	bigMap := make(map[string]int64, 2100)
	baseMs := nowTime.Add(-1 * time.Hour).UnixMilli()
	for i := range 2100 {
		bigMap["tc-"+strconv.Itoa(i)] = baseMs + int64(i)
	}
	if !pruneAgentHostMap(bigMap, nowTime.Add(-24*time.Hour).UnixMilli(), agentHostMaxMapEntries) {
		t.Fatal("expected pruneAgentHostMap to evict excess entries")
	}
	if len(bigMap) != agentHostMaxMapEntries {
		t.Fatalf("pruned map len = %d, want %d", len(bigMap), agentHostMaxMapEntries)
	}
	if _, ok := bigMap["tc-0"]; ok {
		t.Fatal("oldest entry tc-0 should have been evicted")
	}
	if _, ok := bigMap["tc-2099"]; !ok {
		t.Fatal("newest entry tc-2099 should have been retained")
	}

	// Oversized line without newline must discard instead of bloating fs.partial, then recover on next newline.
	appendTo(active1, strings.Repeat("x", 96<<10))
	_ = cursorAgentHostSnapshot()
	cursorAgentHostTailer.Lock()
	fs1 := cursorAgentHostTailer.files[active1]
	pLen1, drop1 := len(fs1.partial), fs1.dropLine
	cursorAgentHostTailer.Unlock()
	if pLen1 != 0 || !drop1 {
		t.Fatalf("oversized partial line not discarded: partialLen=%d dropLine=%v", pLen1, drop1)
	}

	appendTo(active1, strings.Repeat("y", 40<<10))
	_ = cursorAgentHostSnapshot()
	cursorAgentHostTailer.Lock()
	fs2 := cursorAgentHostTailer.files[active1]
	pLen2, drop2 := len(fs2.partial), fs2.dropLine
	cursorAgentHostTailer.Unlock()
	if pLen2 != 0 || !drop2 {
		t.Fatalf("continuation of discarded line bloated partial: partialLen=%d dropLine=%v", pLen2, drop2)
	}

	appendTo(active1, "tail\n"+fmtTS(nowTime)+` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_after_giant"}`+"\n")
	snapAfter := cursorAgentHostSnapshot()
	cursorAgentHostTailer.Lock()
	fs3 := cursorAgentHostTailer.files[active1]
	pLen3, drop3 := len(fs3.partial), fs3.dropLine
	cursorAgentHostTailer.Unlock()
	if pLen3 != 0 || drop3 {
		t.Fatalf("expected dropLine reset after newline: partialLen=%d dropLine=%v", pLen3, drop3)
	}
	if !snapAfter.hasOpenApproval("0_tool_after_giant", time.Now()) {
		t.Fatal("expected valid event after discarded oversized line to be parsed")
	}
}

func makeWave3RendererLog(t *testing.T, logsRoot string) string {
	t.Helper()
	dir := filepath.Join(logsRoot, "20261216T010000", "window1_wb1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "renderer.log")
}

func clearWave3WakelockCache() {
	wakelockCache.Lock()
	wakelockCache.root = ""
	wakelockCache.stamp = ""
	wakelockCache.at = time.Time{}
	wakelockCache.held = nil
	wakelockCache.resumedAt = nil
	wakelockCache.approvalReleasedAt = nil
	wakelockCache.Unlock()
}

func TestWave3OpenApprovalWakelockTTLAndImmediateDrops(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	clearWave3WakelockCache()
	t.Cleanup(clearWave3WakelockCache)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	nowMs := now.UnixMilli()
	fmtTS := func(at time.Time) string { return at.Format("2006-01-02 15:04:05.000") }

	rlog := makeWave3RendererLog(t, logsRoot)
	var wlLines strings.Builder
	for i, cid := range []string{"sub-wl-20m", "sub-wl-over2h", "sub-wl-cleared", "sub-wl-disposed", "sub-wl-resolved"} {
		wlLines.WriteString(fmtTS(now.Add(-2*time.Minute)) + ` [info] [ComposerWakelockManager] Acquired wakelock id=` + strconv.Itoa(700+i) + ` reason="agent-loop" composerId=` + cid + "\n")
	}
	if err := os.WriteFile(rlog, []byte(wlLines.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	clearWave3WakelockCache()

	ahLog := makeWave2AgentHostLog(t, logsRoot)
	var ahLines strings.Builder
	ahLines.WriteString(fmtTS(now.Add(-20*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_wl_20m"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-2*time.Hour-5*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_wl_over2h"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-10*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_wl_cleared"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-5*time.Minute)) + " [info] [cursor-agent-host] subagent inherit cleared child=sub-wl-cleared\n")
	ahLines.WriteString(fmtTS(now.Add(-12*time.Minute)) + ` [info] Selected Agent Host turn runtime {"conversationId":"sub-wl-disposed","generationUUID":"req-wl-disp"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-10*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_wl_disposed"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-5*time.Minute)) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-wl-disp"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-10*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_wl_resolved"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-5*time.Minute)) + ` [info] Shell stream: approval gate allowed command {"toolCallId":"0_tool_wl_resolved"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-20*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_nowl_20m"}` + "\n")
	ahLines.WriteString(fmtTS(now.Add(-35*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_nowl_35m"}` + "\n")
	if err := os.WriteFile(ahLog, []byte(ahLines.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	snap := cursorAgentHostSnapshot()
	if !snap.hasOpenApprovalFor("sub-wl-20m", "0_tool_wl_20m", now) {
		t.Fatal("expected >15m approval with active wakelock to stay open")
	}
	if !snap.hasOpenApprovalFor("sub-wl-20m", "0_tool_wl_20m", now.Add(25*time.Minute)) {
		t.Fatal("expected 45m-old approval with active wakelock to stay open under 2h ceiling")
	}
	if snap.hasOpenApprovalFor("sub-wl-over2h", "0_tool_wl_over2h", now) {
		t.Fatal("expected >2h approval with active wakelock to drop at safety ceiling")
	}
	if snap.hasOpenApprovalFor("sub-wl-cleared", "0_tool_wl_cleared", now) {
		t.Fatal("expected explicit subagentCleared > req to drop approval immediately")
	}
	if snap.hasOpenApprovalFor("sub-wl-disposed", "0_tool_wl_disposed", now) {
		t.Fatal("expected explicit convDisposed >= req to drop approval immediately")
	}
	if snap.hasOpenApprovalFor("sub-wl-resolved", "0_tool_wl_resolved", now) {
		t.Fatal("expected explicit approvalResolved >= req to drop approval immediately")
	}
	if !snap.hasOpenApprovalFor("sub-nowl-20m", "0_tool_nowl_20m", now) {
		t.Fatal("expected 20m approval without wakelock to stay open under 30m TTL")
	}
	if snap.hasOpenApprovalFor("sub-nowl-35m", "0_tool_nowl_35m", now) {
		t.Fatal("expected 35m approval without wakelock to drop past 30m TTL")
	}

	// End-to-end check on terminal-parent subagents: 20m with wakelock stays open; 35m without wakelock and disposed drop.
	rootID := "root-wl-e2e"
	insertHeader := func(id string, isSub int, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, nowMs-3600_000, nowMs-5_000, isSub, nowMs-5_000, nowMs-5_000, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	insertHeader(rootID, 0, map[string]any{"name": "WL Root"})
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})

	addSub := func(subID, parentTC, shellTC string, createdAt time.Time) {
		insertHeader(subID, 1, map[string]any{
			"name":         subID,
			"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": parentTC},
		})
		putWave2KV(t, db, "composerData:"+subID, map[string]any{"status": "aborted"})
		putWave2KV(t, db, "composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "t1/t:" + shellTC, Type: 2}})
		putWave2KV(t, db, "bubbleId:"+subID+":t1/t:"+shellTC, makeWave2PendingShellBubble(shellTC, "echo "+subID, createdAt))
		putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:"+parentTC, map[string]any{
			"type": 2,
			"toolFormerData": map[string]any{
				"name": "task_v2", "status": "completed", "toolCallId": parentTC,
				"additionalData": map[string]any{"status": "success", "terminationReason": "completed", "subagentComposerId": subID},
			},
		})
	}
	putWave2KV(t, db, "composerConvHeaders:"+rootID+":000000", []cursorBubbleHead{
		{BubbleID: "turn0/t:0_tool_p_wl", Type: 2},
		{BubbleID: "turn0/t:0_tool_p_nowl35", Type: 2},
		{BubbleID: "turn0/t:0_tool_p_disp", Type: 2},
	})
	addSub("sub-wl-20m", "0_tool_p_wl", "0_tool_wl_20m", now.Add(-20*time.Minute))
	addSub("sub-nowl-35m", "0_tool_p_nowl35", "0_tool_nowl_35m", now.Add(-35*time.Minute))
	addSub("sub-wl-disposed", "0_tool_p_disp", "0_tool_wl_disposed", now.Add(-10*time.Minute))

	waits := cursorWaiting(true)
	got := map[string]bool{}
	for _, w := range waits {
		got[w.SubagentID] = true
	}
	if !got["sub-wl-20m"] {
		t.Fatalf("expected >15m terminal-parent subagent with active wakelock to stay in waits: %+v", waits)
	}
	if got["sub-nowl-35m"] || got["sub-wl-disposed"] {
		t.Fatalf("expected stale >30m and disposed subagents to be dropped: %+v", waits)
	}
}

func TestWave3ParentToolCallIDHistoryFallback(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	t.Cleanup(cursorSetLogsDirForTest(t.TempDir()))

	now := time.Now()
	nowMs := now.UnixMilli()
	rootID := "root-hist-fallback"
	ghostSub := "sub-hist-ghost"
	liveSub := "sub-hist-live"

	insertHeader := func(id string, isSub int, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, nowMs-3600_000, nowMs-5_000, isSub, nowMs-5_000, nowMs-5_000, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	insertHeader(rootID, 0, map[string]any{"name": "History Root"})
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})

	// Omit subagentInfo.toolCallId and populate only toolCallIdHistory, placing task_v2 >65 headers back.
	insertHeader(ghostSub, 1, map[string]any{
		"name": "History Ghost",
		"subagentInfo": map[string]any{
			"parentComposerId":         rootID,
			"rootParentConversationId": rootID,
			"toolCallIdHistory":        []string{"0_tool_hist_older", "0_tool_hist_term", "  "},
		},
	})
	insertHeader(liveSub, 1, map[string]any{
		"name": "History Live",
		"subagentInfo": map[string]any{
			"parentComposerId":         rootID,
			"rootParentConversationId": rootID,
			"toolCallIdHistory":        []string{"0_tool_hist_live"},
		},
	})

	parentHeads := []cursorBubbleHead{
		{BubbleID: "turn0/t:0_tool_hist_term", Type: 2},
		{BubbleID: "turn0/t:0_tool_hist_live", Type: 2},
	}
	for i := range 70 {
		parentHeads = append(parentHeads, cursorBubbleHead{BubbleID: "hist-filler-" + strconv.Itoa(i), Type: 2})
	}
	putWave2KV(t, db, "composerConvHeaders:"+rootID+":000000", parentHeads)
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_hist_term", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "completed", "toolCallId": "0_tool_hist_term",
			"additionalData": map[string]any{"status": "success", "terminationReason": "completed", "subagentComposerId": ghostSub},
		},
	})
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_hist_live", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "loading", "toolCallId": "0_tool_hist_live",
			"additionalData": map[string]any{"status": "running", "subagentComposerId": liveSub},
		},
	})

	for _, s := range []struct{ id, tc string }{{ghostSub, "0_tool_h_g_shell"}, {liveSub, "0_tool_h_l_shell"}} {
		putWave2KV(t, db, "composerData:"+s.id, map[string]any{"status": "aborted"})
		putWave2KV(t, db, "composerConvHeaders:"+s.id+":000000", []cursorBubbleHead{{BubbleID: "t1/t:" + s.tc, Type: 2}})
		putWave2KV(t, db, "bubbleId:"+s.id+":t1/t:"+s.tc, makeWave2PendingShellBubble(s.tc, "echo "+s.id, now.Add(-1*time.Minute)))
	}

	waits := cursorWaiting(true)
	got := map[string]bool{}
	for _, w := range waits {
		got[w.SubagentID] = true
	}
	if got[ghostSub] {
		t.Fatalf("ghost subagent using toolCallIdHistory fallback should be filtered out, got: %+v", waits)
	}
	if !got[liveSub] {
		t.Fatalf("live subagent using toolCallIdHistory fallback should be kept, got: %+v", waits)
	}
}

func TestWave3CachedWaitExpiresWithoutFreshOrSQLiteRescan(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	clearWave3WakelockCache()
	t.Cleanup(clearWave3WakelockCache)

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))

	t0 := time.Now().Truncate(time.Millisecond)
	var clockMu sync.Mutex
	curNow := t0
	setNow := func(at time.Time) {
		clockMu.Lock()
		curNow = at
		clockMu.Unlock()
	}
	t.Cleanup(cursorSetWaitNowForTest(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}))

	var openMu sync.Mutex
	openCount := 0
	t.Cleanup(cursorSetOpenDesktopForTest(func() (*sql.DB, error) {
		openMu.Lock()
		openCount++
		openMu.Unlock()
		return openCursorDesktop()
	}))
	getOpens := func() int {
		openMu.Lock()
		defer openMu.Unlock()
		return openCount
	}

	rootID := "root-exp-cache"
	subID := "sub-exp-cache"
	reqAt := t0.Add(-1 * time.Minute)
	wantExp := reqAt.Add(agentHostOpenApprovalNoWakelockTTL).UnixMilli()
	nowMs := t0.UnixMilli()

	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 0, ?, ?, '{"name":"Expiry Root"}')`,
		rootID, nowMs-120_000, nowMs-5_000, nowMs-5_000, nowMs-5_000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, 1, ?, ?, ?)`,
		subID, nowMs-120_000, nowMs-5_000, nowMs-5_000, nowMs-5_000,
		`{"name":"Expiry Sub","subagentInfo":{"parentComposerId":"`+rootID+`","rootParentConversationId":"`+rootID+`","toolCallId":"0_tool_p_exp"}}`); err != nil {
		t.Fatal(err)
	}
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})
	putWave2KV(t, db, "composerConvHeaders:"+rootID+":000000", []cursorBubbleHead{{BubbleID: "turn0/t:0_tool_p_exp", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:0_tool_p_exp", map[string]any{
		"type": 2,
		"toolFormerData": map[string]any{
			"name": "task_v2", "status": "completed", "toolCallId": "0_tool_p_exp",
			"additionalData": map[string]any{"status": "success", "terminationReason": "completed", "subagentComposerId": subID},
		},
	})
	putWave2KV(t, db, "composerData:"+subID, map[string]any{"status": "aborted"})
	putWave2KV(t, db, "composerConvHeaders:"+subID+":000000", []cursorBubbleHead{{BubbleID: "t1/t:0_tool_exp_shell", Type: 2}})
	putWave2KV(t, db, "bubbleId:"+subID+":t1/t:0_tool_exp_shell", makeWave2PendingShellBubble("0_tool_exp_shell", "echo expire", reqAt))

	ahLog := makeWave2AgentHostLog(t, logsRoot)
	reqLine := reqAt.Format("2006-01-02 15:04:05.000") + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_exp_shell"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(reqLine), 0o644); err != nil {
		t.Fatal(err)
	}

	// Path 1: cursorWaiting(false) via cursorWaitingRefresh cache check (refresher paused).
	waits := cursorWaiting(false)
	if len(waits) != 1 || waits[0].SubagentID != subID {
		t.Fatalf("initial cached waits = %+v, want [%s]", waits, subID)
	}
	if getOpens() != 1 {
		t.Fatalf("initial openCount = %d, want 1", getOpens())
	}
	snap := cursorWaitSnap.Load()
	if snap == nil || snap.expiresAt != wantExp {
		t.Fatalf("snapshot expiresAt = %+v, want %d", snap, wantExp)
	}

	setNow(reqAt.Add(agentHostOpenApprovalNoWakelockTTL - time.Second))
	if waits = cursorWaiting(false); len(waits) != 1 {
		t.Fatalf("wait should remain open 1s before expiresAt, got %+v", waits)
	}
	if getOpens() != 1 {
		t.Fatalf("pre-expiry openCount = %d, want 1", getOpens())
	}

	// Advance clock to exact expiry deadline without changing any files or passing fresh=true.
	setNow(reqAt.Add(agentHostOpenApprovalNoWakelockTTL))
	if waits = cursorWaiting(false); len(waits) != 0 {
		t.Fatalf("expected cached wait to expire at TTL via cursorWaiting(false), got %+v", waits)
	}
	if getOpens() != 1 {
		t.Fatalf("expiry re-filter reopened SQLite: openCount = %d, want 1", getOpens())
	}
	if snap = cursorWaitSnap.Load(); snap == nil || len(snap.list) != 0 || snap.expiresAt != 0 {
		t.Fatalf("snapshot after expiry = %+v, want empty list and expiresAt=0", snap)
	}

	// Path 2: cursorWaiting(false) fast snapshot path with refresher running and unpaused.
	setNow(t0)
	clearCursorWaitCache()
	if waits = cursorWaiting(false); len(waits) != 1 {
		t.Fatalf("re-populated waits = %+v, want 1", waits)
	}
	opensBeforeFast := getOpens()
	prevRunning := cursorWaitRefresherRunning.Swap(true)
	t.Cleanup(func() { cursorWaitRefresherRunning.Store(prevRunning) })
	cursorWaitRefresherPaused.Store(false)
	defer cursorWaitRefresherPaused.Store(true)

	setNow(reqAt.Add(agentHostOpenApprovalNoWakelockTTL + time.Second))
	if waits = cursorWaiting(false); len(waits) != 0 {
		t.Fatalf("refresher fast-path cursorWaiting(false) did not expire cached wait: %+v", waits)
	}
	if getOpens() != opensBeforeFast {
		t.Fatalf("fast-path expiry reopened SQLite: openCount = %d, want %d", getOpens(), opensBeforeFast)
	}
	if snap = cursorWaitSnap.Load(); snap == nil || len(snap.list) != 0 || snap.expiresAt != 0 {
		t.Fatalf("fast-path snapshot after expiry = %+v, want empty list and expiresAt=0", snap)
	}
}

func TestWave3AgentHostSnapshotImmutability(t *testing.T) {
	resetWave2CursorTestState(t)
	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	ahLog := makeWave2AgentHostLog(t, logsRoot)

	base := time.Now().Add(-5 * time.Minute)
	fmtTS := func(d time.Duration) string { return base.Add(d).Format("2006-01-02 15:04:05.000") }

	initial := fmtTS(1*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_imm_1"}` + "\n" +
		fmtTS(2*time.Second) + " [info] [cursor-agent-host] subagent inherit cleared child=sub-imm-1\n" +
		fmtTS(3*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-imm-1","generationUUID":"req-imm-1"}` + "\n" +
		fmtTS(4*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-imm-1"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	snap1 := cursorAgentHostSnapshot()
	req1 := copyInt64Map(snap1.approvalRequested)
	res1 := copyInt64Map(snap1.approvalResolved)
	clr1 := copyInt64Map(snap1.subagentCleared)
	dsp1 := copyInt64Map(snap1.convDisposed)

	f, err := os.OpenFile(ahLog, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(
		fmtTS(10*time.Second) + ` [info] Shell stream: approval gate allowed command {"toolCallId":"0_tool_imm_1"}` + "\n" +
			fmtTS(11*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_imm_2"}` + "\n" +
			fmtTS(12*time.Second) + " [info] [cursor-agent-host] subagent inherit cleared child=sub-imm-2\n" +
			fmtTS(13*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-imm-2","generationUUID":"req-imm-2"}` + "\n" +
			fmtTS(14*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-imm-2"}` + "\n",
	)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	snap2 := cursorAgentHostSnapshot()
	if snap2 == snap1 {
		t.Fatal("expected a new snapshot pointer after new log events")
	}
	if snap2.approvalResolved["0_tool_imm_1"] == 0 || snap2.approvalRequested["0_tool_imm_2"] == 0 || snap2.subagentCleared["sub-imm-2"] == 0 || snap2.convDisposed["conv-imm-2"] == 0 {
		t.Fatalf("snap2 missing newly appended events: %+v", snap2)
	}

	assertEqual := func(name string, got, want map[string]int64) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("snap1.%s mutated length: got %v, want %v", name, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("snap1.%s[%q] mutated: got %d, want %d", name, k, got[k], v)
			}
		}
	}
	assertEqual("approvalRequested", snap1.approvalRequested, req1)
	assertEqual("approvalResolved", snap1.approvalResolved, res1)
	assertEqual("subagentCleared", snap1.subagentCleared, clr1)
	assertEqual("convDisposed", snap1.convDisposed, dsp1)
}

func TestWave3SupersededRequestDisposalDoesNotSuppressNewerApproval(t *testing.T) {
	resetWave2CursorTestState(t)
	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))
	ahLog := makeWave2AgentHostLog(t, logsRoot)

	base := time.Now().Add(-3 * time.Minute)
	fmtTS := func(d time.Duration) string { return base.Add(d).Format("2006-01-02 15:04:05.000") }

	// Subcase 1: delayed disposal of req-1 after retry req-2 must not suppress req-2's live approval.
	// Subcase 2: delayed disposal of turn-1 after newer turn-2 must not suppress turn-2's live approval.
	content := fmtTS(1*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-retry","generationUUID":"req-1"}` + "\n" +
		fmtTS(5*time.Second) + ` [info] [managed_local_agent_retries] Retrying attempt 1 {"attempt":1,"requestId":"req-2","originalRequestId":"req-1"}` + "\n" +
		fmtTS(10*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_req2"}` + "\n" +
		fmtTS(15*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-1"}` + "\n" +
		fmtTS(1*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-turn","generationUUID":"gen-1"}` + "\n" +
		fmtTS(6*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-turn","generationUUID":"gen-2"}` + "\n" +
		fmtTS(10*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_gen2"}` + "\n" +
		fmtTS(16*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"gen-1"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	snap := cursorAgentHostSnapshot()
	if !snap.hasOpenApprovalFor("conv-retry", "0_tool_req2", now) {
		t.Fatalf("superseded req-1 disposal wrongly suppressed req-2 approval: disposed=%v", snap.convDisposed)
	}
	if !snap.hasOpenApprovalFor("conv-turn", "0_tool_gen2", now) {
		t.Fatalf("superseded gen-1 disposal wrongly suppressed gen-2 approval: disposed=%v", snap.convDisposed)
	}

	// Disposing the active req-2 itself must suppress 0_tool_req2 immediately.
	f, err := os.OpenFile(ahLog, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(fmtTS(20*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-2"}` + "\n")
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	snap2 := cursorAgentHostSnapshot()
	if snap2.hasOpenApprovalFor("conv-retry", "0_tool_req2", now) {
		t.Fatal("active req-2 disposal should immediately close 0_tool_req2")
	}
	if !snap2.hasOpenApprovalFor("conv-turn", "0_tool_gen2", now) {
		t.Fatal("disposing conv-retry must not affect conv-turn")
	}
}

func TestWave3MultiFileBacklogOrderingAndSeekTruncatedToolDone(t *testing.T) {
	resetWave2CursorTestState(t)
	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))

	olderLog := makeWave2AgentHostLog(t, logsRoot)
	newerLog := filepath.Join(filepath.Dir(olderLog), "Cursor Agent Host.workspaceId-test.newer.log")

	prevCap := cursorAgentHostMaxDeltaRead.Swap(256)
	t.Cleanup(func() { cursorAgentHostMaxDeltaRead.Store(prevCap) })

	base := time.Now().Add(-3 * time.Minute)
	fmtTS := func(d time.Duration) string { return base.Add(d).Format("2006-01-02 15:04:05.000") }

	var olderSB strings.Builder
	for i := range 10 {
		olderSB.WriteString(fmtTS(1*time.Second) + " [info] older filler line " + strconv.Itoa(i) + " " + strings.Repeat("a", 50) + "\n")
	}
	olderSB.WriteString(fmtTS(5*time.Second) + ` [info] Selected Agent Host turn runtime {"conversationId":"conv-multi","generationUUID":"req-multi"}` + "\n")
	if err := os.WriteFile(olderLog, []byte(olderSB.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	newerContent := fmtTS(10*time.Second) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_multi"}` + "\n" +
		fmtTS(15*time.Second) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-multi"}` + "\n" +
		fmtTS(16*time.Second) + ` [info] nal.tool_call.success {"loop":"local_loop","harnessToolName":"Shell","toolName":"shell","toolCallId":"0_tool_before_seek"}` + "\n"
	if err := os.WriteFile(newerLog, []byte(newerContent), 0o644); err != nil {
		t.Fatal(err)
	}
	olderMtime := time.Now().Add(-2 * time.Minute)
	newerMtime := time.Now().Add(-1 * time.Minute)
	if err := os.Chtimes(olderLog, olderMtime, olderMtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newerLog, newerMtime, newerMtime); err != nil {
		t.Fatal(err)
	}

	// Scan 1 reads only the first chunk of olderLog and must NOT advance into newerLog yet.
	_ = cursorAgentHostSnapshot()
	cursorAgentHostTailer.Lock()
	olderFS := cursorAgentHostTailer.files[olderLog]
	newerFS := cursorAgentHostTailer.files[newerLog]
	firstBacklog := cursorAgentHostTailer.hasBacklog
	cursorAgentHostTailer.Unlock()
	if !firstBacklog || olderFS == nil || olderFS.offset != 256 {
		t.Fatalf("expected olderLog partial drain on scan 1: backlog=%v olderFS=%+v", firstBacklog, olderFS)
	}
	if newerFS != nil && newerFS.offset > 0 {
		t.Fatalf("newerLog was read before olderLog finished draining: offset=%d", newerFS.offset)
	}

	var snap *cursorAgentHostState
	for range 30 {
		snap = cursorAgentHostSnapshot()
		cursorAgentHostTailer.Lock()
		stillBacklog := cursorAgentHostTailer.hasBacklog
		cursorAgentHostTailer.Unlock()
		if !stillBacklog {
			break
		}
	}
	if !snap.isConvDisposedAfter("conv-multi", base.Add(10*time.Second).UnixMilli()) {
		t.Fatalf("expected req-multi disposal in newerLog to map via turn start in olderLog: disposed=%v", snap.convDisposed)
	}
	if snap.hasOpenApprovalFor("conv-multi", "0_tool_multi", time.Now()) {
		t.Fatal("expected 0_tool_multi to close after cross-file disposal")
	}
	if !snap.isToolCallResolved("0_tool_before_seek", base.UnixMilli()) {
		t.Fatal("expected nal.tool_call.success without prior approvalRequested to resolve via isToolCallResolved")
	}

	// Verify nal.tool_call.success also parses when approvalRequested is completely empty (e.g. after 4 MiB seek).
	emptyReqRoot := t.TempDir()
	restoreEmpty := cursorSetLogsDirForTest(emptyReqRoot)
	defer restoreEmpty()
	clearCursorAgentHostLogCache()
	onlyDoneLog := makeWave2AgentHostLog(t, emptyReqRoot)
	onlyDoneLine := fmtTS(20*time.Second) + ` [info] nal.tool_call.success {"loop":"local_loop","harnessToolName":"Shell","toolName":"shell","toolCallId":"0_tool_only_done"}` + "\n"
	if err := os.WriteFile(onlyDoneLog, []byte(onlyDoneLine), 0o644); err != nil {
		t.Fatal(err)
	}
	snapOnlyDone := cursorAgentHostSnapshot()
	if len(snapOnlyDone.approvalRequested) != 0 {
		t.Fatalf("expected empty approvalRequested map, got %v", snapOnlyDone.approvalRequested)
	}
	if !snapOnlyDone.isToolCallResolved("0_tool_only_done", base.UnixMilli()) {
		t.Fatal("expected nal.tool_call.success to resolve even when approvalRequested is empty")
	}
}

func TestWave3ApprovalMapCapPreservesOpenAndCRLFBoundary(t *testing.T) {
	now := time.Now()
	baseMs := now.Add(-10 * time.Minute).UnixMilli()
	cutoffMs := now.Add(-24 * time.Hour).UnixMilli()

	// Resolved entries must be evicted before older open unanswered approvals when enforcing the 2,048 cap.
	req := make(map[string]int64, 2070)
	res := make(map[string]int64, 2070)
	for i := range 10 {
		req["open-"+strconv.Itoa(i)] = baseMs + int64(i)
	}
	for i := range 2060 {
		k := "res-" + strconv.Itoa(i)
		req[k] = baseMs + 100 + int64(i)
		res[k] = baseMs + 200 + int64(i)
	}
	if !pruneAgentHostRequestedMap(req, res, cutoffMs, agentHostMaxMapEntries) {
		t.Fatal("expected pruneAgentHostRequestedMap to report eviction")
	}
	if len(req) != agentHostMaxMapEntries {
		t.Fatalf("pruned req len = %d, want %d", len(req), agentHostMaxMapEntries)
	}
	for i := range 10 {
		if _, ok := req["open-"+strconv.Itoa(i)]; !ok {
			t.Fatalf("open approval open-%d was evicted despite resolved entries available", i)
		}
	}
	if _, ok := req["res-0"]; ok {
		t.Fatal("oldest resolved entry res-0 should have been evicted first")
	}

	// approvalResolved cap must evict entries without a matching request first so known resolved requests stay resolved.
	req2 := map[string]int64{"known-done": baseMs}
	res2 := make(map[string]int64, 2070)
	res2["known-done"] = baseMs + 50
	for i := range 2060 {
		res2["nal-only-"+strconv.Itoa(i)] = baseMs + 100 + int64(i)
	}
	if !pruneAgentHostResolvedMap(res2, req2, cutoffMs, agentHostMaxMapEntries) {
		t.Fatal("expected pruneAgentHostResolvedMap to report eviction")
	}
	if len(res2) != agentHostMaxMapEntries {
		t.Fatalf("pruned res2 len = %d, want %d", len(res2), agentHostMaxMapEntries)
	}
	if res2["known-done"] == 0 {
		t.Fatal("resolved entry matching an existing request was evicted")
	}

	// 65,536-byte CRLF line split right before \n must parse identically to an unsplit line.
	prefix := now.Format("2006-01-02 15:04:05.000") + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_crlf_exact","pad":"`
	suffix := `"}`
	padLen := agentHostMaxPartialBytes - len(prefix) - len(suffix)
	exactPayload := prefix + strings.Repeat("p", padLen) + suffix
	if len(exactPayload) != agentHostMaxPartialBytes {
		t.Fatalf("exactPayload len = %d, want %d", len(exactPayload), agentHostMaxPartialBytes)
	}
	exactCRLF := []byte(exactPayload + "\r\n")

	fsSplit := &cursorAgentHostFileState{}
	reqSplit, resSplit, clrSplit, dspSplit := map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]int64{}
	rtcSplit, clrReqSplit := map[string]agentHostStrEntry{}, map[string]agentHostStrEntry{}
	consumeAgentHostBytes(fsSplit, exactCRLF[:len(exactCRLF)-1], cutoffMs, reqSplit, resSplit, clrSplit, dspSplit, rtcSplit, clrReqSplit)
	if fsSplit.dropLine {
		t.Fatal("65,536-byte CRLF line split before \\n wrongly set dropLine")
	}
	consumeAgentHostBytes(fsSplit, exactCRLF[len(exactCRLF)-1:], cutoffMs, reqSplit, resSplit, clrSplit, dspSplit, rtcSplit, clrReqSplit)
	if reqSplit["0_tool_crlf_exact"] == 0 {
		t.Fatal("65,536-byte CRLF line split before \\n failed to parse")
	}

	// 65,537-byte CRLF line split before \n must still be dropped.
	overPayload := prefix + strings.Repeat("p", padLen+1) + suffix
	overCRLF := []byte(overPayload + "\r\n")
	fsOver := &cursorAgentHostFileState{}
	reqOver := map[string]int64{}
	consumeAgentHostBytes(fsOver, overCRLF[:len(overCRLF)-1], cutoffMs, reqOver, map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]agentHostStrEntry{}, map[string]agentHostStrEntry{})
	if !fsOver.dropLine {
		t.Fatal("65,537-byte CRLF line split before \\n should trigger dropLine")
	}
	consumeAgentHostBytes(fsOver, overCRLF[len(overCRLF)-1:], cutoffMs, reqOver, map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]agentHostStrEntry{}, map[string]agentHostStrEntry{})
	if reqOver["0_tool_crlf_exact"] != 0 {
		t.Fatal("65,537-byte CRLF line should not have been parsed")
	}
}

func TestWave3SubagentHasNewerRunFiltersDisposedAndStaleGhosts(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	resetWave2CursorTestState(t)
	clearWave3WakelockCache()
	clearCursorSubStateCache()
	t.Cleanup(clearWave3WakelockCache)
	t.Cleanup(clearCursorSubStateCache)

	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	logsRoot := t.TempDir()
	t.Cleanup(cursorSetLogsDirForTest(logsRoot))

	now := time.Now()
	nowMs := now.UnixMilli()
	fmtTS := func(at time.Time) string { return at.Format("2006-01-02 15:04:05.000") }
	rootID := "root-newer-run"
	doneAt := now.Add(-4 * time.Hour)
	doneState := cursorSubTaskState{active: false, createdAt: doneAt}

	subDisposed := "sub-nr-disposed"
	subStale := "sub-nr-stale"
	subRecent := "sub-nr-recent"
	subWakelock := "sub-nr-wakelock"
	subOpenAppr := "sub-nr-open-appr"
	allSubs := []string{subDisposed, subStale, subRecent, subWakelock, subOpenAppr}
	t.Cleanup(func() {
		cursorSubs.mu.Lock()
		for _, id := range allSubs {
			delete(cursorSubs.byChild, id)
		}
		cursorSubs.mu.Unlock()
	})

	insertHeader := func(id string, isSub int, val map[string]any) {
		b, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES(?, 'ws-1', ?, ?, 0, ?, ?, ?, ?)`,
			id, doneAt.UnixMilli(), nowMs-5_000, isSub, nowMs-5_000, nowMs-5_000, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	insertHeader(rootID, 0, map[string]any{"name": "NewerRun Root"})
	putWave2KV(t, db, "composerData:"+rootID, map[string]any{"status": "running"})

	var parentHeads []cursorBubbleHead
	addSub := func(id string, unfAt time.Time, shellTC string) {
		parentTC := "0_tool_p_" + id
		insertHeader(id, 1, map[string]any{
			"name":         id,
			"subagentInfo": map[string]any{"parentComposerId": rootID, "rootParentConversationId": rootID, "toolCallId": parentTC},
		})
		putWave2KV(t, db, "composerData:"+id, map[string]any{"status": "aborted", "unfinishedRunAt": unfAt.UnixMilli()})
		parentHeads = append(parentHeads, cursorBubbleHead{BubbleID: "turn0/t:" + parentTC, Type: 2, CreatedAt: doneAt.UTC().Format(time.RFC3339Nano)})
		putWave2KV(t, db, "bubbleId:"+rootID+":turn0/t:"+parentTC, map[string]any{
			"type":      2,
			"createdAt": doneAt.UTC().Format(time.RFC3339Nano),
			"toolFormerData": map[string]any{
				"name": "task_v2", "status": "completed", "toolCallId": parentTC,
				"additionalData": map[string]any{"status": "success", "terminationReason": "completed", "subagentComposerId": id},
			},
		})
		if shellTC != "" {
			putWave2KV(t, db, "composerConvHeaders:"+id+":000000", []cursorBubbleHead{{BubbleID: "t1/t:" + shellTC, Type: 2}})
			putWave2KV(t, db, "bubbleId:"+id+":t1/t:"+shellTC, makeWave2PendingShellBubble(shellTC, "echo "+id, now.Add(-5*time.Minute)))
		}
		cursorRecordSub(cursorSub{ID: id, Parent: rootID, Name: id, Started: doneAt.UnixMilli()})
		store.Upsert(UpsertInput{
			Tool: ToolCursor, SessionID: id, Title: id,
			State: StateRunning, HasState: true, LastActivityAtOverride: unfAt.UnixMilli(),
		})
		store.SetState(ToolCursor, id, StateAwaitingPermission, "waiting")
	}

	addSub(subDisposed, now.Add(-5*time.Minute), "")
	addSub(subStale, now.Add(-45*time.Minute), "")
	addSub(subRecent, now.Add(-5*time.Minute), "")
	addSub(subWakelock, now.Add(-45*time.Minute), "")
	addSub(subOpenAppr, now.Add(-45*time.Minute), "0_tool_nr_open")
	putWave2KV(t, db, "composerConvHeaders:"+rootID+":000000", parentHeads)

	rlog := makeWave3RendererLog(t, logsRoot)
	wlLine := fmtTS(now.Add(-2*time.Minute)) + ` [info] [ComposerWakelockManager] Acquired wakelock id=901 reason="agent-loop" composerId=` + subWakelock + "\n"
	if err := os.WriteFile(rlog, []byte(wlLine), 0o644); err != nil {
		t.Fatal(err)
	}
	clearWave3WakelockCache()

	ahLog := makeWave2AgentHostLog(t, logsRoot)
	ahContent := fmtTS(now.Add(-6*time.Minute)) + ` [info] Selected Agent Host turn runtime {"conversationId":"` + subDisposed + `","generationUUID":"req-nr-disp"}` + "\n" +
		fmtTS(now.Add(-2*time.Minute)) + ` [info] [local-loop client stall detector] Stream stall detector disposed {"reqId":"req-nr-disp"}` + "\n" +
		fmtTS(now.Add(-5*time.Minute)) + ` [info] Shell permissions: requesting shell approval {"toolCallId":"0_tool_nr_open"}` + "\n"
	if err := os.WriteFile(ahLog, []byte(ahContent), 0o644); err != nil {
		t.Fatal(err)
	}

	wakelocks := cursorActiveWakelocks()
	if cursorSubagentHasNewerRun(subDisposed, doneState, sessionFor(sid(ToolCursor, subDisposed)), wakelocks) {
		t.Fatal("disposed aborted ghost subagent must not report an active run")
	}
	if cursorSubagentHasNewerRun(subStale, doneState, sessionFor(sid(ToolCursor, subStale)), wakelocks) {
		t.Fatal("stale >30m aborted ghost subagent without wakelock or open approval must not report an active run")
	}
	if !cursorSubagentHasNewerRun(subRecent, doneState, sessionFor(sid(ToolCursor, subRecent)), wakelocks) {
		t.Fatal("recent <30m non-disposed aborted subagent should report an active run")
	}
	if !cursorSubagentHasNewerRun(subWakelock, doneState, sessionFor(sid(ToolCursor, subWakelock)), wakelocks) {
		t.Fatal("aborted subagent with active wakelock should report an active run")
	}
	if !cursorSubagentHasNewerRun(subWakelock, doneState, sessionFor(sid(ToolCursor, subWakelock)), nil) {
		t.Fatal("aborted subagent with active wakelock and nil wakelocks map should report an active run")
	}
	if !cursorSubagentHasNewerRun(subOpenAppr, doneState, sessionFor(sid(ToolCursor, subOpenAppr)), wakelocks) {
		t.Fatal("stale >30m aborted subagent with fresh open approval should report an active run")
	}

	kids := cursorChildren(watchedRef{ID: sid(ToolCursor, rootID), Tool: ToolCursor, RawID: rootID})
	statusByID := map[string]string{}
	for _, ch := range kids.Children {
		statusByID[ch.SessionID] = ch.Status
	}
	if statusByID[sid(ToolCursor, subDisposed)] != "completed" {
		t.Fatalf("disposed ghost child status = %q, want completed", statusByID[sid(ToolCursor, subDisposed)])
	}
	if statusByID[sid(ToolCursor, subStale)] != "completed" {
		t.Fatalf("stale ghost child status = %q, want completed", statusByID[sid(ToolCursor, subStale)])
	}
	if statusByID[sid(ToolCursor, subWakelock)] != "running" {
		t.Fatalf("wakelock child status = %q, want running", statusByID[sid(ToolCursor, subWakelock)])
	}
	if statusByID[sid(ToolCursor, subRecent)] != "running" || statusByID[sid(ToolCursor, subOpenAppr)] != "running" {
		t.Fatalf("recent/open-approval child statuses = recent:%q openAppr:%q, want running", statusByID[sid(ToolCursor, subRecent)], statusByID[sid(ToolCursor, subOpenAppr)])
	}
}
