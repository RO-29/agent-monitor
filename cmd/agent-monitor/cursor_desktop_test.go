package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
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
