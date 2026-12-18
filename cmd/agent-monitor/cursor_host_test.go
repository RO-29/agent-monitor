package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func createTestCursorHostSessionDB(t *testing.T, dir, sessionID string, blobs map[string]string, promptKeys []string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "session.sqlite")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT PRIMARY KEY, value BLOB);
		CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT PRIMARY KEY, value BLOB);`); err != nil {
		t.Fatal(err)
	}

	rootHex := strings.Repeat("aa", 32)
	prefixHex := strings.Repeat("11", 32)
	blobs[prefixHex] = `{"role":"system","content":"system instructions"}`
	hdrJSON, _ := json.Marshal(map[string]any{"promptPrefix": []string{prefixHex}})
	rootVal := make([]byte, 4+len(hdrJSON))
	binary.LittleEndian.PutUint32(rootVal[:4], uint32(len(hdrJSON)))
	copy(rootVal[4:], hdrJSON)
	if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`, "agentKv:blob:"+rootHex, rootVal); err != nil {
		t.Fatal(err)
	}

	manJSON, _ := json.Marshal(map[string]any{
		"manifestVersion":     2,
		"sessionId":           sessionID,
		"createdAtMs":         time.Now().UnixMilli() - 5000,
		"latestRootBlobIdHex": rootHex,
	})
	if _, err := db.Exec(`INSERT OR REPLACE INTO ItemTable(key, value) VALUES ('agentHost:sessionManifest', ?)`, string(manJSON)); err != nil {
		t.Fatal(err)
	}

	for hx, val := range blobs {
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`, "agentKv:blob:"+strings.ToLower(hx), []byte(val)); err != nil {
			t.Fatal(err)
		}
	}
	for i, hx := range promptKeys {
		raw, err := hex.DecodeString(hx)
		if err != nil {
			t.Fatal(err)
		}
		k := "agentHost:prompt:" + strings.ReplaceAll(strings.TrimSpace(string([]byte{
			byte('0' + (i/1000)%10), byte('0' + (i/100)%10), byte('0' + (i/10)%10), byte('0' + i%10),
		})), " ", "")
		if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES (?, ?)`, k, raw); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func TestCursorHostProbeAndLiveRediscovery(t *testing.T) {
	root := cursorDaemonShortTempDir(t, "amch-")
	t.Setenv("CURSOR_AGENT_HOST_DIR", root)

	oldStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = oldStore })

	parentID := "grok-parent-1"
	childID := "grok-child-1"
	awaitID := "grok-await-1"
	archID := "grok-arch-1"

	// Create session dirs on disk for parent + child + awaiting.
	for _, id := range []string{parentID, childID, awaitID} {
		sdir := filepath.Join(root, "sessions", id)
		uHex := strings.Repeat("22", 32)
		createTestCursorHostSessionDB(t, sdir, id, map[string]string{
			uHex: `{"role":"user","content":[{"type":"text","text":"<user_query>hello</user_query>"}]}`,
		}, []string{uHex})
		metaBytes, _ := json.Marshal(map[string]any{
			"sessionId":      id,
			"title":          "Task " + id,
			"createdAtMs":    time.Now().UnixMilli() - 4000,
			"updatedAtMs":    time.Now().UnixMilli() - 1000,
			"workspacePaths": []string{"/tmp/proj"},
		})
		if err := os.WriteFile(filepath.Join(sdir, "meta.json"), metaBytes, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var daemonLive bool
	sockPath := filepath.Join(root, "daemon.sock")
	startMockHost := func() {
		daemonLive = true
		cursorDaemonStartH2CServer(t, sockPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent.v1.AgentHostService/GetDaemonInfo":
				var req struct {
					ExpectedAPISchemaRevision string `json:"expectedApiSchemaRevision"`
					AllowNewerSchema          bool   `json:"allowNewerSchema"`
					DesiredLocalLoopEnabled   bool   `json:"desiredLocalLoopEnabled"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.ExpectedAPISchemaRevision != "1" || !req.AllowNewerSchema {
					cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeFailedPrecondition, "schema revision required")
					return
				}
				if req.DesiredLocalLoopEnabled {
					cursorDaemonWriteConnectErr(w, http.StatusPreconditionFailed, CursorDaemonCodeFailedPrecondition, "local loop not supported")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"apiSchemaRevision":   "2",
					"apiVersion":          "3.35.4",
					"protocolName":        "molten-glass",
					"socketProtocol":      "h2c",
					"localLoopEnabled":    false,
					"supportsResume":      true,
					"supportsInteraction": true,
				})
			case "/agent.v1.AgentHostService/ListSessions":
				var req CursorDaemonListSessionsRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.AllWorkspaces == nil || !*req.AllWorkspaces || req.IncludeChildren == nil || !*req.IncludeChildren {
					cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeInvalidArgument, "missing flags")
					return
				}
				nowRFC := time.Now().UTC().Format(time.RFC3339Nano)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sessions": []map[string]any{
						{
							"sessionId": parentID,
							"title":     "Live Grok Build Chat",
							"status":    CursorDaemonSessionStatusRunning,
							"createdAt": nowRFC,
							"updatedAt": nowRFC,
							"modelId":   "grok-4.7",
							"workspace": map[string]any{"workspacePaths": []string{"/Users/dev/work"}},
						},
						{
							"sessionId": childID,
							"title":     "Explore subagent",
							"status":    CursorDaemonSessionStatusRunning,
							"createdAt": nowRFC,
							"updatedAt": nowRFC,
							"workspace": map[string]any{"workspacePaths": []string{"/Users/dev/work"}},
							"parent": map[string]any{
								"parentSessionId":  parentID,
								"parentToolCallId": "call-sub-1",
								"rootSessionId":    parentID,
							},
						},
						{
							"sessionId": awaitID,
							"title":     "Waiting input",
							"status":    CursorDaemonSessionStatusAwaitingInput,
							"createdAt": nowRFC,
							"updatedAt": nowRFC,
							"workspace": map[string]any{"workspacePaths": []string{"/Users/dev/work"}},
						},
						{
							"sessionId": archID,
							"title":     "Archived chat",
							"status":    CursorDaemonSessionStatusIdle,
							"createdAt": nowRFC,
							"updatedAt": nowRFC,
							"marks":     map[string]any{"isArchived": true},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	// Start with no socket (simulating post-boot before Grok Build opens), then launch socket.
	seen := map[string]string{}
	scanCursorHostOnce(st, seen)
	if s := st.Get(sid(ToolCursor, parentID)); s == nil || s.State == StateRunning {
		t.Fatalf("expected non-running fallback before daemon launch, got %+v", s)
	}

	startMockHost()
	if !daemonLive {
		t.Fatal("mock host did not start")
	}
	scanCursorHostOnce(st, seen)

	ps := st.Get(sid(ToolCursor, parentID))
	if ps == nil || ps.State != StateRunning || ps.TranscriptPath != cursorHostPrefix+parentID || ps.Entrypoint != "grok-build" {
		t.Fatalf("parent session not live after Grok Build started: %+v", ps)
	}
	if !isDesktopSession(ps) || !isCursorDesktopSession(ps) || cursorCLIChat(ps) {
		t.Fatalf("Grok Build session must be desktop-only, not CLI resumeable: %+v", ps)
	}
	as := st.Get(sid(ToolCursor, awaitID))
	if as == nil || as.State != StateAwaitingPermission {
		t.Fatalf("awaiting session state = %+v, want awaiting-permission", as)
	}
	if st.Get(sid(ToolCursor, archID)) != nil {
		t.Fatal("archived session should not be upserted")
	}
	if gotParent, _, ok := cursorHostSessionParent(childID); !ok || gotParent != parentID {
		t.Fatalf("child parent = (%q, %v), want %q", gotParent, ok, parentID)
	}
	if gotRoot := cursorRootParent(childID); gotRoot != parentID {
		t.Fatalf("cursorRootParent(%s) = %q, want %q", childID, gotRoot, parentID)
	}

	// Remove socket (simulating app quit / crash); running session must reconcile off running.
	_ = os.Remove(sockPath)
	scanCursorHostOnce(st, seen)
	psAfter := st.Get(sid(ToolCursor, parentID))
	if psAfter == nil || psAfter.State == StateRunning {
		t.Fatalf("expected running session to reconcile when socket vanished, got %+v", psAfter)
	}

	// Re-create socket (app relaunched): session becomes live again.
	startMockHost()
	scanCursorHostOnce(st, seen)
	psRe := st.Get(sid(ToolCursor, parentID))
	if psRe == nil || psRe.State != StateRunning {
		t.Fatalf("expected session to become live again after socket relaunch, got %+v", psRe)
	}
}

func TestCursorHostSQLiteTranscriptAndStamp(t *testing.T) {
	root := cursorDaemonShortTempDir(t, "amchdb-")
	t.Setenv("CURSOR_AGENT_HOST_DIR", root)

	cursorHostCache.mu.Lock()
	clear(cursorHostCache.m)
	cursorHostCache.mu.Unlock()

	sessionID := "grok-items-1"
	sdir := filepath.Join(root, "sessions", sessionID)
	bUser := strings.Repeat("31", 32)
	bAsst := strings.Repeat("32", 32)
	bTool := strings.Repeat("33", 32)
	bNew := strings.Repeat("34", 32)

	dbPath := createTestCursorHostSessionDB(t, sdir, sessionID, map[string]string{
		bUser: `{"role":"user","content":[{"type":"text","text":"<user_query>check bugs</user_query>"}]}`,
		bAsst: `{"role":"assistant","content":[{"type":"reasoning","text":"thinking step"},{"type":"tool-call","toolCallId":"tc-1","toolName":"Read","args":{"path":"main.go"}}]}`,
		bTool: `{"role":"tool","content":[{"type":"tool-result","toolCallId":"tc-1","result":"package main"}]}`,
	}, []string{bUser, bAsst, bTool})

	items, runs, err := cursorHostItems("cursor:"+sessionID, sessionID)
	if err != nil {
		t.Fatalf("cursorHostItems: %v", err)
	}
	if len(runs) != 1 || len(items) != 3 {
		t.Fatalf("got %d runs, %d items; want 1 run, 3 items", len(runs), len(items))
	}
	if items[0].Kind != "user" || items[0].Text != "check bugs" {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if items[1].Kind != "reasoning" || items[2].Kind != "other" || items[2].Status != "completed" {
		t.Fatalf("items[1..2] = %+v, %+v", items[1], items[2])
	}

	parts1 := threadPartsForTestHost(t, sessionID)
	stamp1 := cursorHostItemsStamp(sessionID)
	if parts1["items"] == "" || parts1["items"] != stamp1 {
		t.Fatalf("threadParts items = %q, stamp1 = %q", parts1["items"], stamp1)
	}

	// Append an assistant response blob via SQLite (WAL) and verify stamp + items update.
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawNew, _ := hex.DecodeString(bNew)
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)`, "agentKv:blob:"+bNew, []byte(`{"role":"assistant","content":[{"type":"text","text":"All 3 bugs fixed."}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)`, "agentHost:prompt:0003", rawNew); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	stamp2 := cursorHostItemsStamp(sessionID)
	if stamp2 == stamp1 {
		t.Fatalf("cursorHostItemsStamp did not change after SQLite append: %q", stamp2)
	}
	items2, _, err := cursorHostItems("cursor:"+sessionID, sessionID)
	if err != nil {
		t.Fatalf("cursorHostItems after append: %v", err)
	}
	if len(items2) != 4 || items2[3].Kind != "agent" || items2[3].Text != "All 3 bugs fixed." {
		t.Fatalf("items2 = %+v", items2)
	}

	// Safe JS integer cursor (<= 2^53 - 1).
	if cur := cursorChatCursor(items2, runs); cur > (1<<53)-1 || cur < 0 {
		t.Fatalf("cursorChatCursor exceeded 53-bit JS safe int: %d", cur)
	}

	// Glob metacharacters and symlink escapes must be rejected.
	for _, bad := range []string{"*", "a*", "[abc]", "../etc", "a/b", "~"} {
		if isSafeHostSessionID(bad) {
			t.Fatalf("isSafeHostSessionID(%q) = true, want false", bad)
		}
	}
	if got := cursorHostSessionDir("*"); got != "" {
		t.Fatalf("cursorHostSessionDir(*) = %q, want empty", got)
	}
	escapeDir := filepath.Join(root, "escape-target")
	_ = createTestCursorHostSessionDB(t, escapeDir, "escape-target", map[string]string{bUser: `{"role":"user","content":"hi"}`}, []string{bUser})
	_ = os.Symlink(escapeDir, filepath.Join(root, "sessions", "sym-escape"))
	if got := cursorHostSessionDir("sym-escape"); got != "" {
		t.Fatalf("cursorHostSessionDir symlink escape = %q, want empty", got)
	}

	// Missing/corrupt SQLite tables must return error without caching empty items.
	badID := "grok-corrupt-1"
	badDir := filepath.Join(root, "sessions", badID)
	_ = os.MkdirAll(badDir, 0o755)
	_ = os.WriteFile(filepath.Join(badDir, "session.sqlite"), []byte("not a sqlite db"), 0o644)
	if _, _, err := cursorHostItems("cursor:"+badID, badID); err == nil {
		t.Fatal("expected error reading corrupt session.sqlite")
	}
	cursorHostCache.mu.Lock()
	_, cached := cursorHostCache.m[badDir+"\x00cursor:"+badID]
	cursorHostCache.mu.Unlock()
	if cached {
		t.Fatal("corrupt SQLite error must not populate cursorHostCache")
	}

	// Awaiting-permission session keeps unanswered tool calls open ("started").
	awaitID := "grok-await-tool"
	awaitDir := filepath.Join(root, "sessions", awaitID)
	bToolCall := strings.Repeat("41", 32)
	createTestCursorHostSessionDB(t, awaitDir, awaitID, map[string]string{
		bUser:     `{"role":"user","content":[{"type":"text","text":"<user_query>run ls</user_query>"}]}`,
		bToolCall: `{"role":"assistant","content":[{"type":"tool-call","toolCallId":"tc-pend","toolName":"Shell","args":{"command":"ls"}}]}`,
	}, []string{bUser, bToolCall})
	oldStore := store
	stAwait := NewStore()
	stAwait.Upsert(UpsertInput{Tool: ToolCursor, SessionID: awaitID, State: StateAwaitingPermission, HasState: true, TranscriptPath: cursorHostPrefix + awaitID, HasTranscript: true})
	store = stAwait
	t.Cleanup(func() { store = oldStore })
	awaitItems, awaitRuns, err := cursorHostItems("cursor:"+awaitID, awaitID)
	if err != nil {
		t.Fatalf("cursorHostItems awaiting: %v", err)
	}
	if len(awaitRuns) != 1 || awaitRuns[0].Status != "running" {
		t.Fatalf("awaitRuns = %+v, want running", awaitRuns)
	}
	if len(awaitItems) < 2 || awaitItems[1].Status != "started" {
		t.Fatalf("awaiting tool call status = %+v, want started", awaitItems)
	}
}

func threadPartsForTestHost(t *testing.T, sessionID string) map[string]string {
	t.Helper()
	oldStore := store
	st := NewStore()
	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: sessionID,
		State: StateRunning, HasState: true,
		TranscriptPath: cursorHostPrefix + sessionID, HasTranscript: true,
	})
	store = st
	t.Cleanup(func() { store = oldStore })
	return threadParts(sid(ToolCursor, sessionID))
}
