package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// CURSOR_DESKTOP=1 go test -run TestCursorDesktopReal -v reads the real Cursor desktop database.
func TestCursorDesktopReal(t *testing.T) {
	if os.Getenv("CURSOR_DESKTOP") == "" {
		t.Skip("set CURSOR_DESKTOP=1")
	}
	st := NewStore()
	t0 := time.Now()
	newest, err := scanCursorDesktop(st, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("scan: %d sessions, newest %d, %v", len(st.All()), newest, time.Since(t0))
	for _, id := range []string{"d1063518-28fd-4dd9-9369-77f3d5284cdd", "957bfc26-81cf-493b-bc31-51d2016ed7a5", "6cf80e51-293c-4c0b-afc9-2171fe17c6ef"} {
		t0 := time.Now()
		items, runs, err := cursorDesktopItems("cursor:"+id, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		t.Logf("%s: %d items, %d runs, %v", id[:8], len(items), len(runs), time.Since(t0))
		for _, it := range items[:min(6, len(items))] {
			t.Logf("   %-9s %-9s %.60q out=%d", it.Kind, it.Status, firstOf(it.Command, it.Text), len(it.Output))
		}
		if s := st.Get("cursor:" + id); s != nil {
			t.Logf("   session: %q cwd=%s state=%s", s.Title, s.Cwd, s.State)
		}
	}
}

func TestCursorStateOrder(t *testing.T) {
	if got := cursorStateOrder("~CiA" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="); len(got) != 1 {
		t.Fatalf("order %v", got)
	}
	if cursorStateOrder("") != nil || cursorStateOrder("~not base64!") != nil {
		t.Fatal("bad state must give no ids")
	}
}

func TestCursorGlassLayoutBUniqueIDsAndToolParsing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}

	cid := "ce26d355-a918-48cd-9fa7-3e50cd948b0d"
	turn := "ea8f91b9-be2e-4925-824f-dee8fe6849d6"
	heads := []cursorBubbleHead{
		{BubbleID: turn + "/u:0", Type: 1, CreatedAt: "2026-12-13T10:00:00Z"},
		{BubbleID: turn + "/s:1", Type: 2, CreatedAt: "2026-12-13T10:00:01Z"},
		{BubbleID: turn + "/t:0_read", Type: 2, CreatedAt: "2026-12-13T10:00:02Z"},
		{BubbleID: turn + "/t:1_edit", Type: 2, CreatedAt: "2026-12-13T10:00:03Z"},
		{BubbleID: turn + "/t:2_shell", Type: 2, CreatedAt: "2026-12-13T10:00:04Z"},
		{BubbleID: turn + "/t:3_empty_edit", Type: 2, CreatedAt: "2026-12-13T10:00:05Z"},
		{BubbleID: turn + "/t:4_mcp", Type: 2, CreatedAt: "2026-12-13T10:00:06Z"},
		{BubbleID: turn + "/s:9", Type: 2, CreatedAt: "2026-12-13T10:00:07Z"},
	}
	insert := func(bid string, body any) {
		b, _ := json.Marshal(body)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "bubbleId:"+cid+":"+bid, b); err != nil {
			t.Fatal(err)
		}
	}
	insert(heads[0].BubbleID, map[string]any{"type": 1, "text": "check status"})
	insert(heads[1].BubbleID, map[string]any{"type": 2, "thinking": map[string]any{"text": "**Checking**\n\nInspecting `main.swift`."}})
	insert(heads[2].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "read_file_v2", "status": "completed",
		"rawArgs": `{"path":"/repo/main.swift"}`,
	}})
	insert(heads[3].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "edit_file_v2", "status": "completed",
		"params": `{"relativeWorkspacePath":"/repo/main.swift","noCodeblock":true}`,
	}})
	insert(heads[4].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "run_terminal_command_v2", "status": "completed", "rawArgs": "",
		"params": `{"command":"git status -s","cwd":"/repo"}`,
		"result": `{"output":"M main.swift\n"}`,
	}})
	insert(heads[5].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "edit_file_v2", "status": "completed", "params": `{}`,
	}})
	insert(heads[6].BubbleID, map[string]any{"type": 2, "toolFormerData": map[string]any{
		"name": "mcp-code-review-graph-list_flows_tool", "status": "completed",
		"rawArgs": `{"args":{"repo_root":"/repo"}}`,
	}})
	insert(heads[7].BubbleID, map[string]any{"type": 2, "text": "All checked."})

	items, runs := cursorBubbleItems(db, "cursor:"+cid, cid, heads, 1700000000000)
	if len(runs) != 1 || len(items) != 8 {
		t.Fatalf("got %d runs, %d items; want 1 run, 8 items", len(runs), len(items))
	}
	seen := map[string]bool{}
	for _, it := range items {
		if seen[it.ID] {
			t.Fatalf("duplicate item ID %q", it.ID)
		}
		seen[it.ID] = true
	}
	if items[2].Command != "Read" || items[2].Text != "/repo/main.swift" {
		t.Fatalf("read_file_v2 mapped poorly: %+v", items[2])
	}
	if items[3].Kind != "fileChange" || len(items[3].Files) != 1 || items[3].Files[0].Path != "/repo/main.swift" {
		t.Fatalf("edit_file_v2 missing file: %+v", items[3])
	}
	if items[4].Kind != "command" || items[4].Command != "git status -s" || items[4].Cwd != "/repo" || items[4].Output != "M main.swift\n" {
		t.Fatalf("run_terminal_command_v2 parsed poorly: %+v", items[4])
	}
	if items[5].Kind == "fileChange" {
		t.Fatalf("empty edit_file_v2 must not emit fileChange with 0 files: %+v", items[5])
	}
	if items[6].Kind != "mcp" || items[6].Command != "mcp__code-review-graph__list_flows_tool" {
		t.Fatalf("mcp tool mapped poorly: %+v", items[6])
	}
}

func makeTempCursorDesktopDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "state.vscdb")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER, isArchived INTEGER, isSubagent INTEGER, recency INTEGER, checkpointAt INTEGER, value TEXT, subagentTypeName TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath, db
}

func TestStoreUpsertPreservesCursorDBOverJSONL(t *testing.T) {
	st := NewStore()
	cid := "desk-chat-1"
	jsonlPath := "/Users/test/.cursor/projects/proj/agent-transcripts/" + cid + "/" + cid + ".jsonl"

	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true,
		TranscriptPath: cursorDeskPrefix + cid, HasTranscript: true,
	})
	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true,
		TranscriptPath: jsonlPath, HasTranscript: true,
	})
	if got := st.Get(sid(ToolCursor, cid)).TranscriptPath; got != cursorDeskPrefix+cid {
		t.Fatalf("TranscriptPath overwritten to %q, want %q", got, cursorDeskPrefix+cid)
	}

	// Cursor lifecycle hook uses cursordb: when composerData:<id> exists, but keeps .jsonl for CLI or missing rows.
	_, db := makeTempCursorDesktopDB(t)
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "composerData:new-glass", `{"createdAt":1700000000000}`); err != nil {
		t.Fatal(err)
	}
	newJSONL := "/Users/test/.cursor/projects/proj/agent-transcripts/new-glass/new-glass.jsonl"
	cursorLifecycle(st, "SessionStart", hookPayload{SessionID: "new-glass", Cwd: "/w", TranscriptPath: newJSONL, CursorVersion: "3.32.10"})
	if got := st.Get("cursor:new-glass").TranscriptPath; got != cursorDeskPrefix+"new-glass" {
		t.Fatalf("new glass chat TranscriptPath = %q, want %q", got, cursorDeskPrefix+"new-glass")
	}

	cliJSONL := "/Users/test/.cursor/projects/proj/agent-transcripts/cli-1/cli-1.jsonl"
	cursorLifecycle(st, "SessionStart", hookPayload{SessionID: "cli-1", Cwd: "/w", TranscriptPath: cliJSONL, CursorVersion: "2026.12.01-abcdef1"})
	if got := st.Get("cursor:cli-1").TranscriptPath; got != cliJSONL {
		t.Fatalf("CLI chat TranscriptPath = %q, want %q", got, cliJSONL)
	}

	subJSONL := "/Users/test/.cursor/projects/proj/agent-transcripts/sub-1/sub-1.jsonl"
	cursorLifecycle(st, "SessionStart", hookPayload{SessionID: "sub-1", Cwd: "/w", TranscriptPath: subJSONL, CursorVersion: "3.32.10"})
	if got := st.Get("cursor:sub-1").TranscriptPath; got != subJSONL {
		t.Fatalf("subagent without composerData TranscriptPath = %q, want %q", got, subJSONL)
	}
}

func TestCursorDesktopLiveBubblesInvalidateCacheAndStamp(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	cid := "live-glass-1"
	turn := "11111111-2222-3333-4444-555555555555"

	comp := `{"createdAt":1700000000000,"lastUpdatedAt":1700000001000,"status":"generating"}`
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "composerData:"+cid, comp); err != nil {
		t.Fatal(err)
	}
	putKV := func(k string, v any) {
		b, _ := json.Marshal(v)
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, k, string(b)); err != nil {
			t.Fatal(err)
		}
	}

	heads1 := []cursorBubbleHead{
		{BubbleID: turn + "/u:0", Type: 1, CreatedAt: "2026-12-13T10:00:00Z"},
	}
	putKV("composerConvHeaders:"+cid+":000000", heads1)
	putKV("bubbleId:"+cid+":"+turn+"/u:0", map[string]any{"type": 1, "text": "hello"})

	stamp1 := cursorDesktopItemsStamp(cid)
	items1, runs1, err := cursorDesktopItems("cursor:"+cid, cid)
	if err != nil {
		t.Fatal(err)
	}
	if len(items1) != 1 || len(runs1) != 1 || stamp1 == "" {
		t.Fatalf("initial parse: %d items, %d runs, stamp=%q", len(items1), len(runs1), stamp1)
	}

	// Write a new assistant bubble without changing composerData.lastUpdatedAt or status.
	heads2 := append(heads1, cursorBubbleHead{BubbleID: turn + "/a:1", Type: 2, CreatedAt: "2026-12-13T10:00:02Z"})
	putKV("composerConvHeaders:"+cid+":000000", heads2)
	putKV("bubbleId:"+cid+":"+turn+"/a:1", map[string]any{"type": 2, "text": "working on it"})

	stamp2 := cursorDesktopItemsStamp(cid)
	if stamp2 == stamp1 {
		t.Fatalf("stamp did not change after live bubble write: %q", stamp2)
	}
	items2, _, err := cursorDesktopItems("cursor:"+cid, cid)
	if err != nil {
		t.Fatal(err)
	}
	if len(items2) != 2 || items2[1].Text != "working on it" {
		t.Fatalf("expected 2 items after live write, got %d (%+v)", len(items2), items2)
	}

	// Mutate the bubble text in place without changing header count or composerData.
	putKV("bubbleId:"+cid+":"+turn+"/a:1", map[string]any{"type": 2, "text": "working on it, finished!"})
	stamp3 := cursorDesktopItemsStamp(cid)
	if stamp3 == stamp2 {
		t.Fatalf("stamp did not change after in-place bubble update: %q", stamp3)
	}
	items3, _, err := cursorDesktopItems("cursor:"+cid, cid)
	if err != nil {
		t.Fatal(err)
	}
	if len(items3) != 2 || !strings.Contains(items3[1].Text, "finished") {
		t.Fatalf("expected updated text, got %+v", items3)
	}

	// Verify serveWatchedItems sets Reset=false when cursor matches and Reset=true when cursor moves.
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true,
		TranscriptPath: cursorDeskPrefix + cid, HasTranscript: true,
	})

	callItems := func(after int64) WatchedItems {
		target := "/api/session/cursor:" + cid + "/items"
		if after >= 0 {
			target += "?after=" + strconv.FormatInt(after, 10)
		}
		rec := httptest.NewRecorder()
		serveWatchedItems(rec, httptest.NewRequest("GET", target, nil), "cursor:"+cid)
		if rec.Code != 200 {
			t.Fatalf("serveWatchedItems(%d): status %d %s", after, rec.Code, rec.Body.String())
		}
		var out WatchedItems
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	first := callItems(-1)
	if first.Reset || len(first.Items) != 2 {
		t.Fatalf("initial serveWatchedItems: reset=%v items=%d", first.Reset, len(first.Items))
	}
	same := callItems(first.Cursor)
	if same.Reset || len(same.Items) != 0 || len(same.Runs) != 0 {
		t.Fatalf("unchanged poll must return empty delta with reset=false: %+v", same)
	}
	changed := callItems(first.Cursor + 1)
	if !changed.Reset || len(changed.Items) != 2 || len(changed.Runs) != 1 {
		t.Fatalf("changed Cursor poll must set reset=true with full snapshot: %+v", changed)
	}

	// threadParts must surface cursordb: items stamp for 1-second WS pushes.
	parts := threadParts("cursor:" + cid)
	wantStamp := cursorDesktopItemsStamp(cid)
	if parts["items"] != wantStamp {
		t.Fatalf("threadParts items = %q, want %q", parts["items"], wantStamp)
	}

	// threadParts must also detect store.db-wal writes inside a Cursor CLI chat dir.
	cliDir := filepath.Join(t.TempDir(), "cli-chat")
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "store.db"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: "cli-dir-1", State: StateRunning, HasState: true,
		TranscriptPath: cliDir, HasTranscript: true,
	})
	cliSig1 := threadParts("cursor:cli-dir-1")["items"]
	if err := os.WriteFile(filepath.Join(cliDir, "store.db-wal"), []byte("wal-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	cliSig2 := threadParts("cursor:cli-dir-1")["items"]
	if cliSig1 == "" || cliSig2 == cliSig1 {
		t.Fatalf("threadParts missed store.db-wal write: %q -> %q", cliSig1, cliSig2)
	}
}

func TestScanCursorDesktopUsesCheckpointRecencyAndNullUpdated(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	now := time.Now().UnixMilli()
	since := now - 5_000
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		('frozen-upd', '', ?, ?, 0, 0, ?, ?, '{"name":"Frozen"}'),
		('null-upd', '', ?, NULL, 0, 0, NULL, NULL, '{"name":"BrandNew"}')`,
		now-20_000, now-10_000, now-10_000, now-1_000,
		now-500,
	); err != nil {
		t.Fatal(err)
	}
	st := NewStore()
	newest, err := scanCursorDesktop(st, since)
	if err != nil {
		t.Fatal(err)
	}
	if newest < now-1_000 {
		t.Fatalf("newest = %d, want >= %d", newest, now-1_000)
	}
	if st.Get("cursor:frozen-upd") == nil {
		t.Fatal("chat with newer checkpointAt was skipped")
	}
	if s := st.Get("cursor:null-upd"); s == nil || s.LastActivityAt != now-500 {
		t.Fatalf("chat with NULL lastUpdatedAt not scanned properly: %+v", s)
	}
}

func TestCursorToolItemTaskV2(t *testing.T) {
	it := cursorToolItem(cursorPart{ToolName: "task_v2", Args: json.RawMessage(`{"query":"inspect"}`)})
	if it.Command != "Task" {
		t.Fatalf("task_v2 Command = %q, want Task", it.Command)
	}
}

func TestCursorWaitingDetectsGlassPendingBubble(t *testing.T) {
	_, db := makeTempCursorDesktopDB(t)
	now := time.Now().UnixMilli()
	activeID := "glass-wait-1"
	cancelledID := "glass-cancel-1"

	// Cursor Glass keeps composerData.status="aborted", lastUpdatedAt frozen, and hasBlockingPendingActions=false mid-turn.
	if _, err := db.Exec(`INSERT INTO composerHeaders(composerId, workspaceId, createdAt, lastUpdatedAt, isArchived, isSubagent, recency, checkpointAt, value) VALUES
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Menu bar bug fixes","hasBlockingPendingActions":false}'),
		(?, '', ?, ?, 0, 0, ?, ?, '{"name":"Cancelled chat","hasBlockingPendingActions":false}')`,
		activeID, now-600_000, now-300_000, now-300_000, now-1_000,
		cancelledID, now-600_000, now-300_000, now-300_000, now-2_000,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES
		(?, '{"status":"aborted","lastUpdatedAt":1}'),
		(?, '{"status":"aborted","lastUpdatedAt":1}'),
		(?, '[{"bubbleId":"turn/t:1","type":2}]'),
		(?, '[{"bubbleId":"turn/t:2","type":2}]'),
		(?, ?),
		(?, ?)`,
		"composerData:"+activeID,
		"composerData:"+cancelledID,
		"composerConvHeaders:"+activeID+":000000",
		"composerConvHeaders:"+cancelledID+":000000",
		"bubbleId:"+activeID+":turn/t:1",
		`{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-1\nline2","rawArgs":"{\"command\":\"python3 probe.py\"}","additionalData":{"status":"pending","blockReason":"Not in allowlist: python3","reviewData":{"status":"Requested"}}}}`,
		"bubbleId:"+cancelledID+":turn/t:2",
		`{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"loading","toolCallId":"tc-2","rawArgs":"{\"command\":\"echo nope\"}","additionalData":{"status":"cancelled"}}}`,
	); err != nil {
		t.Fatal(err)
	}

	got := cursorWaiting(true)
	if len(got) != 1 || got[0].ID != activeID {
		t.Fatalf("cursorWaiting = %+v, want only %s", got, activeID)
	}
	if got[0].BubbleKey == "" || !strings.Contains(got[0].Message, "python3 probe.py") {
		t.Fatalf("unexpected cursorWait metadata: %+v", got[0])
	}

	items := needsYouCursor(map[string]bool{})
	if len(items) != 1 || items[0].SessionID != "cursor:"+activeID || items[0].PromptKey != "cursor-wait:"+activeID+":"+got[0].BubbleKey {
		t.Fatalf("needsYouCursor = %+v", items)
	}
	if dedup := needsYouCursor(map[string]bool{"cursor:" + activeID: true}); len(dedup) != 0 {
		t.Fatalf("expected held session to deduplicate, got %+v", dedup)
	}

	// Completing the bubble clears the waiting prompt.
	if _, err := db.Exec(`UPDATE cursorDiskKV SET value=? WHERE key=?`,
		`{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"completed","toolCallId":"tc-1\nline2","additionalData":{"status":"success"}}}`,
		"bubbleId:"+activeID+":turn/t:1",
	); err != nil {
		t.Fatal(err)
	}
	if cleared := cursorWaiting(true); len(cleared) != 0 {
		t.Fatalf("expected empty waiting list after completion, got %+v", cleared)
	}
}
