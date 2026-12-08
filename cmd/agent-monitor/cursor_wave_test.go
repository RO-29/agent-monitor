package main

import (
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// makeCursorChat writes a store.db with a meta row and the given message blobs.
func makeCursorChat(t *testing.T, dir, meta string, msgs []string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT)`, `CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var root []byte
	for i, m := range msgs {
		id := strings.Repeat(string(rune('a'+i)), 64)
		b, _ := hex.DecodeString(id)
		root = append(append(root, 0x0a, 0x20), b...)
		if _, err := db.Exec(`INSERT INTO blobs VALUES (?, ?)`, id, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	rootID := strings.Repeat("f", 64)
	if _, err := db.Exec(`INSERT INTO blobs VALUES (?, ?)`, rootID, root); err != nil {
		t.Fatal(err)
	}
	meta = strings.Replace(meta, "ROOT", rootID, 1)
	if _, err := db.Exec(`INSERT INTO meta VALUES ('0', ?)`, hex.EncodeToString([]byte(meta))); err != nil {
		t.Fatal(err)
	}
}

var cursorFixtureMsgs = []string{
	`{"role":"user","content":[{"type":"text","text":"<user_query>\nfix it\n</user_query>"}]}`,
	`{"role":"assistant","content":[{"type":"text","text":"Editing."},{"type":"tool-call","toolCallId":"t1","toolName":"StrReplace","args":{"path":"/w/a.go"}},{"type":"tool-call","toolCallId":"t2","toolName":"Delete","args":{"path":"/w/old.go"}},{"type":"tool-call","toolCallId":"t3","toolName":"Read","args":{"path":"/w/b.go"}}]}`,
	`{"role":"assistant","content":[{"type":"text","text":"Done."}]}`,
}

func TestCursorToolKindShared(t *testing.T) {
	for n, want := range map[string]string{"StrReplace": "fileChange", "Delete": "fileChange", "Write": "fileChange", "EditNotebook": "fileChange", "Read": "other", "Shell": "other", "Grep": "other"} {
		if got := cursorToolKind(n); got != want {
			t.Errorf("%s: %s, want %s", n, got, want)
		}
	}
}

func TestCursorStoreDBFilesModelAndDetail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := filepath.Join(home, ".cursor", "chats", "wshash")
	chat := filepath.Join(ws, "chat-wave-1")
	makeCursorChat(t, chat, `{"agentId":"chat-wave-1","latestRootBlobId":"ROOT","name":"Fix it","mode":"agent","createdAt":1700000000000,"lastUsedModel":"composer-2"}`, cursorFixtureMsgs)

	ref := watchedRef{ID: "cursor:chat-wave-1", Tool: ToolCursor, RawID: "chat-wave-1", Path: chat}
	items, _, err := cursorRefItems(ref)
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, it := range items {
		kinds = append(kinds, it.Kind)
	}
	if strings.Join(kinds, ",") != "user,agent,fileChange,fileChange,other,agent" {
		t.Fatalf("kinds %v", kinds)
	}
	if got := editedPaths(items); len(got) != 2 || got[0] != "/w/a.go" || got[1] != "/w/old.go" {
		t.Fatalf("paths %v", got)
	}
	if items[3].Files[0].Kind != "delete" {
		t.Fatalf("delete kind %+v", items[3].Files)
	}

	st := NewStore()
	cursorRecordChat(st, ws, "chat-wave-1", "/w", 0)
	s := st.Get("cursor:chat-wave-1")
	if s == nil || s.Model != "composer-2" || s.Mode != "agent" {
		t.Fatalf("session %+v", s)
	}

	det := buildSessionDetail(s)
	if len(det.Messages) != 3 || det.Messages[0].Role != "user" || det.Messages[1].Role != "assistant" || det.Messages[1].ToolCount != 3 {
		t.Fatalf("detail %+v", det.Messages)
	}
}

func TestCursorSubagentTranscripts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	subs := filepath.Join(home, ".cursor", "projects", "proj", "agent-transcripts", "parent-1", "subagents")
	if err := os.MkdirAll(subs, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Wednesday, Nov 18, 2026, 11:55 AM (UTC+5:30)</timestamp>\n<user_query>\nAudit the parser\n</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"tool_use","name":"StrReplace","input":{"path":"/w/p.go"}},{"type":"text","text":"Done"}]}}
`
	if err := os.WriteFile(filepath.Join(subs, "sub-1.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	st := NewStore()
	prev := store
	store = st
	reset := func() {
		cursorSubs.mu.Lock()
		cursorSubs.byChild = map[string]cursorSub{}
		cursorSubs.mu.Unlock()
	}
	reset()
	t.Cleanup(func() { store = prev; reset() })

	out := cursorChildren(watchedRef{ID: "cursor:parent-1", Tool: ToolCursor, RawID: "parent-1"})
	if out.Count != 1 {
		t.Fatalf("children %+v", out)
	}
	c := out.Children[0]
	if c.SessionID != "cursor:sub-1" || c.Name != "Audit the parser" || c.Prompt != "Audit the parser" || c.Kind != "subagent" || c.StartedAt == 0 {
		t.Fatalf("child %+v", c)
	}
	if links := cursorChildLinks(); len(links) != 1 || links[0].Parent != "cursor:parent-1" || links[0].Child != "cursor:sub-1" {
		t.Fatalf("links %+v", links)
	}
	sess := st.Get("cursor:sub-1")
	if sess == nil || !isCursorTranscript(sess.TranscriptPath) {
		t.Fatalf("subagent session %+v", sess)
	}
	items, _, err := cursorRefItems(watchedRef{ID: sess.ID, Path: sess.TranscriptPath})
	if err != nil || len(items) != 3 || items[1].Kind != "fileChange" {
		t.Fatalf("items %v %v", items, err)
	}
}

// Documents the review claim: a process-only cursor-agent session and its chat stay two identities
// until the chat is written after the process started.
func TestCursorProcessTwinIdentities(t *testing.T) {
	now := time.Now().UnixMilli()
	proc := &Session{Tool: ToolCursorAgent, SessionID: "pid-9", Cwd: "/w", StartedAt: now}
	idle := &Session{Tool: ToolCursor, SessionID: "chat", Cwd: "/w", LastActivityAt: now - 60_000}
	if got := dropCursorProcessTwins([]*Session{proc, idle}); len(got) != 2 {
		t.Fatalf("idle chat older than the process: want both identities, got %d", len(got))
	}
	idle.LastActivityAt = now + 1
	if got := dropCursorProcessTwins([]*Session{proc, idle}); len(got) != 1 || got[0].SessionID != "chat" {
		t.Fatalf("after a chat write the process twin must hide: %+v", got)
	}
	other := &Session{Tool: ToolCursor, SessionID: "other", Cwd: "/w", LastActivityAt: now + 5}
	if got := dropCursorProcessTwins([]*Session{proc, idle, other}); len(got) != 2 {
		t.Fatalf("two chats in one folder: %d", len(got))
	}
}

func TestCursorScanSkipsSubagentChats(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "0123456789abcdef0123456789abcdef")
	makeCursorChat(t, filepath.Join(ws, "main-chat"), `{"agentId":"main-chat","latestRootBlobId":"ROOT","name":"Main","createdAt":1700000000000}`, cursorFixtureMsgs)
	makeCursorChat(t, filepath.Join(ws, "sub-store"), `{"agentId":"sub-store","latestRootBlobId":"ROOT","name":"Sub","createdAt":1700000000000,"blobEncryptionKey":"SECRET","subagentInfo":{"parentAgentId":"main-chat","typeName":"explore"}}`, cursorFixtureMsgs)
	makeCursorChat(t, filepath.Join(ws, "sub-json"), `{"agentId":"sub-json","latestRootBlobId":"ROOT","name":"Sub2","createdAt":1700000000000}`, cursorFixtureMsgs)
	if err := os.WriteFile(filepath.Join(ws, "sub-json", "meta.json"), []byte(`{"isSubagent":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st := NewStore()
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "sub-store", Cwd: "/w", HasCwd: true})
	cursorScan(st, root)
	if st.Get("cursor:main-chat") == nil {
		t.Fatal("normal chat not listed")
	}
	for _, id := range []string{"cursor:sub-store", "cursor:sub-json"} {
		if st.Get(id) != nil {
			t.Fatalf("%s listed", id)
		}
	}
}
