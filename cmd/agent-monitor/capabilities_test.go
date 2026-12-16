package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCursorComposerMeta(t *testing.T) {
	raw := []byte(`{
		"contextUsagePercent": 70.7375,
		"contextTokensUsed": 141475,
		"contextTokenLimit": 200000,
		"unifiedMode": "agent",
		"forceMode": "edit",
		"modelConfig": {"modelName": "composer-1.5"}
	}`)
	m := parseCursorComposerMeta(raw)
	if m.Model != "composer-1.5" || m.Mode != "agent" || m.ContextUsed != 141475 || m.ContextWindow != 200000 || !m.HasContext || m.ContextPct < 70.7 || m.ContextPct > 70.8 {
		t.Fatalf("parsed meta mismatch: %+v", m)
	}

	// Fallback computes percent from tokens when contextUsagePercent is absent.
	m2 := parseCursorComposerMeta([]byte(`{"contextTokensUsed":50000,"contextTokenLimit":200000,"forceMode":"chat"}`))
	if !m2.HasContext || m2.ContextPct != 25 || m2.Mode != "chat" {
		t.Fatalf("fallback meta mismatch: %+v", m2)
	}

	// Safe empty fallback on malformed or empty input.
	if m3 := parseCursorComposerMeta([]byte("not json")); m3.HasContext || m3.Model != "" || m3.Mode != "" {
		t.Fatalf("malformed json should return zero meta: %+v", m3)
	}
}

func TestStatuslineSessionCacheWithoutRateLimits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".am"))
	statuslineSessions.mu.Lock()
	clear(statuslineSessions.m)
	statuslineSessions.mu.Unlock()

	var out bytes.Buffer
	payload := `{"session_id":"sess-no-rl","model":{"id":"claude-sonnet-4-6","display_name":"Sonnet"},"context_window":{"used_percentage":54.5},"rate_limits":{}}`
	if code := runStatuslineCollect(nil, bytes.NewBufferString(payload), &out, time.Unix(1790000000, 0)); code != 0 {
		t.Fatalf("runStatuslineCollect code = %d", code)
	}
	rec, ok := lookupStatuslineSession("sess-no-rl")
	if !ok || rec.Model != "claude-sonnet-4-6" || rec.ContextUsedPct == nil || *rec.ContextUsedPct != 54.5 {
		t.Fatalf("session cache mismatch: ok=%v rec=%+v", ok, rec)
	}
	// Verify disk fallback works when memory cache is empty.
	statuslineSessions.mu.Lock()
	delete(statuslineSessions.m, "sess-no-rl")
	statuslineSessions.mu.Unlock()
	rec2, ok2 := lookupStatuslineSession("sess-no-rl")
	if !ok2 || rec2.Model != "claude-sonnet-4-6" || rec2.ContextUsedPct == nil || *rec2.ContextUsedPct != 54.5 {
		t.Fatalf("disk session cache mismatch: ok=%v rec=%+v", ok2, rec2)
	}
}

func TestThreadCapabilitiesEndpoint(t *testing.T) {
	e := newOrchEnv(t)
	repo := gitTestRepo(t)
	prevMgr, prevStore, prevUsage := orchMgr, store, usageLimitsSvc
	orchMgr = e.m
	store = NewStore()
	fivePct, weekPct := 38.0, 14.5
	usageLimitsSvc = &usageLimits{
		cached: &usageLimitsResp{
			Agents: []agentUsage{
				{
					Agent:   "claude",
					Profile: "work",
					Windows: []usageWindow{
						{Key: "5h", UsedPercent: &fivePct},
						{Key: "weekly", UsedPercent: &weekPct},
					},
				},
			},
		},
	}
	t.Cleanup(func() {
		orchMgr, store, usageLimitsSvc = prevMgr, prevStore, prevUsage
		statuslineSessions.mu.Lock()
		clear(statuslineSessions.m)
		statuslineSessions.mu.Unlock()
	})

	now := time.Now().UnixMilli()
	claudeID := orchID("ot_")
	codexID := orchID("ot_")
	closedID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		for _, th := range []*OThread{
			{ID: claudeID, Kind: "driven", Agent: "claude", Title: "c1", Cwd: repo, Model: "claude-opus-4-6", PermissionMode: "acceptEdits", Profile: "work", Status: "idle", CreatedAt: now, UpdatedAt: now},
			{ID: codexID, Kind: "driven", Agent: "codex", Title: "x1", Cwd: e.cwd, Model: "gpt-5.4", ApprovalPolicy: "on-request", Sandbox: "workspace-write", Status: "running", CreatedAt: now, UpdatedAt: now},
			{ID: closedID, Kind: "driven", Agent: "claude", Title: "done", Cwd: e.cwd, Status: "closed", CreatedAt: now, UpdatedAt: now},
		} {
			if err := tx.putThread(th); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	setStoredThreadEffort(claudeID, "high")

	// Seed a watched Claude CLI session with statusline reading (no rate limits).
	statuslineSessions.mu.Lock()
	clear(statuslineSessions.m)
	statuslineSessions.mu.Unlock()
	var slBuf bytes.Buffer
	runStatuslineCollect(nil, bytes.NewBufferString(`{"session_id":"w-cli-1","model":"claude-sonnet-4-6","context_window":{"used_percentage":61.2}}`), &slBuf, time.Now())
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "w-cli-1", Cwd: repo, HasCwd: true, State: StateIdle, HasState: true})

	// Seed a Cursor Desktop composerData row in a temp state.vscdb.
	_, db := makeTempCursorDesktopDB(t)
	compID := "cursor-cap-1"
	compVal := `{"contextUsagePercent":44.5,"contextTokensUsed":89000,"contextTokenLimit":200000,"unifiedMode":"agent","modelConfig":{"modelName":"composer-1.5"}}`
	if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, "composerData:"+compID, compVal); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: compID, Cwd: repo, HasCwd: true, State: StateIdle, HasState: true})

	// Register /api/thread/, /api/session/, session owner, capabilities, and wave5 on one mux to catch ServeMux conflicts.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/thread/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"route": "thread-detail", "path": r.URL.Path})
	})
	mux.HandleFunc("/api/session/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/session/")
		if watchedSessionRoute(w, r, path) {
			return
		}
		http.NotFound(w, r)
	})
	registerSessionOwnerRoutes(mux)
	registerCapabilityRoutes(mux)
	registerWave5Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	getCap := func(id string) (int, ThreadCapabilities) {
		resp, err := http.Get(srv.URL + "/api/thread/" + id + "/capabilities")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var cap ThreadCapabilities
		_ = json.NewDecoder(resp.Body).Decode(&cap)
		return resp.StatusCode, cap
	}

	// 1. Driven Claude thread.
	code, cap := getCap(claudeID)
	if code != http.StatusOK || cap.Kind != "driven" || cap.Agent != "claude" || !cap.CanSend || cap.CanStop || !cap.CanQueue || !cap.CanSteer || !cap.CanFork {
		t.Fatalf("driven claude cap: code=%d %+v", code, cap)
	}
	if !cap.Controls.Model.Editable || cap.Controls.Model.Current != "claude-opus-4-6" || cap.Controls.Mode.Current != "acceptEdits" || cap.Controls.Effort.Current != "high" {
		t.Fatalf("driven claude controls: %+v", cap.Controls)
	}
	if cap.Usage.Profile != "work" || cap.Usage.FiveHourPct == nil || *cap.Usage.FiveHourPct != 38.0 || cap.Usage.SevenDayPct == nil || *cap.Usage.SevenDayPct != 14.5 {
		t.Fatalf("driven claude usage: %+v", cap.Usage)
	}
	if cap.Degraded != nil {
		t.Fatalf("expected nil degraded for idle claude thread: %+v", cap.Degraded)
	}

	// 2. Driven Codex thread.
	code, cap = getCap(codexID)
	if code != http.StatusOK || cap.Kind != "driven" || cap.Agent != "codex" || !cap.CanStop || !cap.CanQueue || !cap.CanSteer || !cap.Controls.Effort.Editable {
		t.Fatalf("driven codex cap: code=%d %+v", code, cap)
	}

	// 3. Closed driven thread.
	code, cap = getCap(closedID)
	if code != http.StatusOK || cap.CanSend || cap.Controls.Model.Editable || cap.Controls.Mode.Editable || cap.Controls.Effort.Editable {
		t.Fatalf("closed thread cap: code=%d %+v", code, cap)
	}

	// 4. Watched CLI session with statusline context cache.
	code, cap = getCap("claude:w-cli-1")
	if code != http.StatusOK || cap.Kind != "watched-cli" || cap.Context.Source != "statusline" || cap.Context.Percent != 61.2 || cap.Controls.Model.Current != "claude-sonnet-4-6" || cap.Controls.Model.Editable {
		t.Fatalf("watched cli cap: code=%d %+v", code, cap)
	}

	// 5. Cursor Desktop session reading state.vscdb composerData.
	code, cap = getCap("cursor:" + compID)
	if code != http.StatusOK || cap.Kind != "cursor-desktop" || cap.Context.Source != "cursor-db" || cap.Context.Used != 89000 || cap.Context.Window != 200000 || cap.Context.Percent != 44.5 {
		t.Fatalf("cursor desktop cap: code=%d %+v", code, cap)
	}
	if cap.Controls.Model.Current != "composer-1.5" || cap.Controls.Mode.Current != "agent" || cap.Degraded == nil {
		t.Fatalf("cursor desktop controls/degraded: controls=%+v degraded=%+v", cap.Controls, cap.Degraded)
	}
	canonicalActions := map[string]bool{
		"enable-ax":     true,
		"open-app":      true,
		"continue-acp":  true,
		"open-settings": true,
	}
	if !canonicalActions[cap.Degraded.Action] {
		t.Fatalf("cursor desktop degraded action %q is not canonical", cap.Degraded.Action)
	}

	// 6. Missing thread returns 404.
	if code, _ = getCap("ot_does_not_exist"); code != http.StatusNotFound {
		t.Fatalf("missing thread status = %d want 404", code)
	}

	// 7. Existing GET /api/thread/{id} route still resolves without breaking.
	resp, err := http.Get(srv.URL + "/api/thread/claude:w-cli-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var detail map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&detail)
	if resp.StatusCode != http.StatusOK || detail["route"] != "thread-detail" {
		t.Fatalf("GET /api/thread/{id} broken: code=%d body=%+v", resp.StatusCode, detail)
	}

	// 8. GET /api/session/{id}/capabilities works via watchedSessionRoute alongside GET /api/session/owner/{id}.
	sResp, err := http.Get(srv.URL + "/api/session/claude:w-cli-1/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	defer sResp.Body.Close()
	var sCap ThreadCapabilities
	_ = json.NewDecoder(sResp.Body).Decode(&sCap)
	if sResp.StatusCode != http.StatusOK || sCap.Kind != "watched-cli" {
		t.Fatalf("GET /api/session/{id}/capabilities: code=%d cap=%+v", sResp.StatusCode, sCap)
	}
	_ = os.RemoveAll(filepath.Join(e.dir, "statusline"))
}

func TestCapabilitiesCanonicalDegradedAndClaudeLocal(t *testing.T) {
	canonical := map[string]bool{
		"enable-ax":     true,
		"open-app":      true,
		"continue-acp":  true,
		"open-settings": true,
	}

	cursorStates := []struct {
		name string
		st   map[string]any
		want string
	}{
		{"desk offline", map[string]any{"deskConnected": false}, "open-settings"},
		{"ax not trusted", map[string]any{"deskConnected": true, "deskAxTrusted": false}, "enable-ax"},
		{"cursor not running", map[string]any{"deskConnected": true, "deskAxTrusted": true, "cursorRunning": false}, "continue-acp"},
		{"cursor unsendable", map[string]any{"deskConnected": true, "deskAxTrusted": true, "cursorRunning": true}, "continue-acp"},
	}
	for _, tc := range cursorStates {
		d := cursorDesktopDegraded(tc.st)
		if d == nil || d.Action != tc.want || !canonical[d.Action] {
			t.Fatalf("cursor %s: got %+v want action %q", tc.name, d, tc.want)
		}
	}

	claudeStates := []struct {
		name string
		st   map[string]any
		want string
	}{
		{"desk offline", map[string]any{"deskConnected": false}, "open-settings"},
		{"ax not trusted", map[string]any{"deskConnected": true, "axTrusted": false}, "enable-ax"},
		{"claude desktop not running", map[string]any{"deskConnected": true, "axTrusted": true, "appRunning": false}, "open-app"},
	}
	for _, tc := range claudeStates {
		d := claudeDesktopDegraded(tc.st)
		if d == nil || d.Action != tc.want || !canonical[d.Action] {
			t.Fatalf("claude desktop %s: got %+v want action %q", tc.name, d, tc.want)
		}
	}

	// Verify claude:local_ and claude-desk: detection plus driven thread-error canonical action.
	e := newOrchEnv(t)
	prevMgr, prevStore := orchMgr, store
	orchMgr = e.m
	store = NewStore()
	t.Cleanup(func() { orchMgr, store = prevMgr, prevStore })

	now := time.Now().UnixMilli()
	errID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		return tx.putThread(&OThread{
			ID: errID, Kind: "driven", Agent: "claude", Title: "err", Cwd: e.cwd,
			Status: "error", Error: "upstream failed", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	errCap, ok := computeThreadCapabilities(errID)
	if !ok || errCap.Degraded == nil || !canonical[errCap.Degraded.Action] {
		t.Fatalf("driven error cap must emit canonical degraded.action: ok=%v cap=%+v", ok, errCap)
	}

	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "local_desk_123", Cwd: e.cwd, HasCwd: true, State: StateIdle, HasState: true})
	for _, id := range []string{"claude:local_desk_123", "claude-desk:local_desk_123"} {
		cap, ok := computeThreadCapabilities(id)
		if !ok || cap.Kind != "claude-desktop" || cap.Agent != "claude" {
			t.Fatalf("id %q: got ok=%v kind=%q agent=%q want claude-desktop", id, ok, cap.Kind, cap.Agent)
		}
		if cap.Degraded != nil && !canonical[cap.Degraded.Action] {
			t.Fatalf("id %q: non-canonical degraded action %q", id, cap.Degraded.Action)
		}
	}
}
