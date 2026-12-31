package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWave4OpencodeDriverRegistration(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "opencode", Title: "oc", Cwd: e.cwd,
		Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(th); err != nil {
		t.Fatal(err)
	}
	d, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatalf("driver(opencode): %v", err)
	}
	if _, ok := d.(*opencodeHTTPDriver); !ok {
		t.Fatalf("opencode driver type = %T, want *opencodeHTTPDriver", d)
	}
	found := false
	for _, a := range e.m.Agents() {
		if a.ID == "opencode" {
			found = true
			if a.Kind != "acp" {
				t.Fatalf("Agents() opencode Kind = %q, want acp for API compatibility", a.Kind)
			}
		}
	}
	if !found {
		t.Fatal("opencode missing from Agents()")
	}
}

func TestWave4CursorACPLaunchArgs(t *testing.T) {
	extraA := t.TempDir()
	extraB := t.TempDir()
	th := &OThread{ID: "ot_cur", Agent: "cursor", Cwd: t.TempDir()}
	in := orchCreate{
		Agent:            "cursor",
		Sandbox:          "enabled",
		CursorWorktree:   "true",
		WorktreeBase:     "main",
		AddDirs:          []string{extraA, extraB},
		CursorAutoReview: true,
	}
	if err := cursorThreadOptions(th, in); err != nil {
		t.Fatalf("cursorThreadOptions: %v", err)
	}
	args := cursorACPArgs(acpAgent{ID: "cursor", Command: "cursor-agent", Args: []string{"acp"}}, th)
	want := []string{
		"acp",
		"--add-dir", filepath.Clean(extraA),
		"--add-dir", filepath.Clean(extraB),
		"--sandbox", "enabled",
		"--auto-review",
		"--worktree-base", "main",
		"-w",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("cursorACPArgs unnamed -w = %v, want %v", args, want)
	}

	th.CursorWorktree = "feat-1"
	th.Sandbox = "disabled"
	argsNamed := cursorACPArgs(acpAgent{ID: "cursor", Command: "cursor-agent", Args: []string{"acp"}}, th)
	if len(argsNamed) < 2 || argsNamed[len(argsNamed)-2] != "-w" || argsNamed[len(argsNamed)-1] != "feat-1" {
		t.Fatalf("cursorACPArgs named -w = %v", argsNamed)
	}

	roots := workspaceRoots(th)
	if !slices.Contains(roots, filepath.Clean(extraA)) || !slices.Contains(roots, filepath.Clean(extraB)) {
		t.Fatalf("workspaceRoots missing addDirs: %v", roots)
	}

	if err := cursorThreadOptions(&OThread{}, orchCreate{Sandbox: "invalid"}); err == nil {
		t.Fatal("expected error for invalid cursor sandbox")
	}
}

func TestWave4CapabilitiesMatrix(t *testing.T) {
	e := newOrchEnv(t)
	prevMgr, prevStore := orchMgr, store
	orchMgr = e.m
	store = NewStore()
	clearCursorACPModelCache()
	t.Cleanup(func() {
		orchMgr, store = prevMgr, prevStore
		clearCursorACPModelCache()
	})

	cacheCursorACPModels([]acpAvailableModel{
		{
			Value: "claude-opus-4-8",
			Name:  "Claude Opus 4.8",
			ConfigOptions: []acpModelConfigOption{
				{
					ID:           "effort",
					Category:     "thought_level",
					CurrentValue: "high",
					Options: []acpModelConfigValue{
						{Value: "low"}, {Value: "medium"}, {Value: "high"}, {Value: "max"},
					},
				},
			},
		},
	})

	now := time.Now().UnixMilli()
	claudeID := orchID("ot_")
	codexID := orchID("ot_")
	piID := orchID("ot_")
	ocID := orchID("ot_")
	curID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		for _, th := range []*OThread{
			{ID: claudeID, Kind: "driven", Agent: "claude", Cwd: e.cwd, NativeID: "11111111-1111-1111-1111-111111111111", Status: "idle", CreatedAt: now, UpdatedAt: now},
			{ID: codexID, Kind: "driven", Agent: "codex", Cwd: e.cwd, NativeID: "22222222-2222-2222-2222-222222222222", Status: "idle", CreatedAt: now, UpdatedAt: now},
			{ID: piID, Kind: "driven", Agent: "pi", Cwd: e.cwd, NativeID: "pi-s1", Model: "p1/m1", Status: "idle", CreatedAt: now, UpdatedAt: now},
			{ID: ocID, Kind: "driven", Agent: "opencode", Cwd: e.cwd, NativeID: "ses_oc1", Model: "anthropic/claude-sonnet-4-6", Status: "idle", CreatedAt: now, UpdatedAt: now},
			{ID: curID, Kind: "driven", Agent: "cursor", Cwd: e.cwd, Model: "claude-opus-4-8", Status: "idle", CreatedAt: now, UpdatedAt: now},
		} {
			if err := tx.putThread(th); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Populate Pi driver stats so drivenCapabilities reads piDriver.ContextCap().
	d, err := e.m.driver(piID)
	if err != nil {
		t.Fatal(err)
	}
	pd := d.(*piDriver)
	used := 42000
	pct := 21.0
	pd.mu.Lock()
	pd.thinkingLevel = "high"
	pd.stats = &piSessionStats{
		SessionID:    "pi-s1",
		ContextUsage: &piContextUsage{Tokens: &used, ContextWindow: 200000, Percent: &pct},
	}
	pd.mu.Unlock()

	capClaude, ok := computeThreadCapabilities(claudeID)
	if !ok || !capClaude.Controls.Effort.Editable || !capClaude.CanRevert || !capClaude.CanFork {
		t.Fatalf("driven claude caps: %+v", capClaude)
	}
	capCodex, ok := computeThreadCapabilities(codexID)
	if !ok || !capCodex.CanQueue || !capCodex.CanSteer || !capCodex.CanRevert || !capCodex.CanReview || !capCodex.CanFork {
		t.Fatalf("driven codex caps: %+v", capCodex)
	}
	capPi, ok := computeThreadCapabilities(piID)
	if !ok || !capPi.CanSteer || !capPi.CanQueue || !capPi.CanCompact || !capPi.Controls.Model.Editable || !capPi.Controls.Effort.Editable || capPi.Controls.Effort.Current != "high" {
		t.Fatalf("driven pi caps: %+v", capPi)
	}
	if capPi.Context.Source != "pi-rpc" || capPi.Context.Used != 42000 || capPi.Context.Window != 200000 || capPi.Context.Percent != 21.0 {
		t.Fatalf("driven pi ContextCap not wired: %+v", capPi.Context)
	}
	capOC, ok := computeThreadCapabilities(ocID)
	if !ok || !capOC.CanSteer || !capOC.CanQueue || !capOC.CanRevert || !capOC.CanCompact || !capOC.Controls.Model.Editable || !capOC.Controls.Mode.Editable || !capOC.Controls.Effort.Editable {
		t.Fatalf("driven opencode caps: %+v", capOC)
	}
	capCur, ok := computeThreadCapabilities(curID)
	if !ok || !capCur.CanQueue || !capCur.CanSteer || !capCur.Controls.Model.Editable || !capCur.Controls.Effort.Editable || !slices.Contains(capCur.Controls.Effort.Options, "max") {
		t.Fatalf("driven cursor caps: %+v", capCur)
	}

	// Watched OpenCode live HTTP capabilities.
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/event", "/global/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			writeJSON(w, []any{})
		}
	}))
	defer func() {
		opencodeHTTP.DetachServer(ocSrv.URL)
		opencodeHTTP.SetStore(prevStore)
		ocSrv.CloseClientConnections()
		ocSrv.Close()
	}()
	opencodeHTTP.SetStore(store)
	opencodeHTTP.AttachServer(ocSrv.URL, 0, []opencodeHTTPSessionInfo{{ID: "ses_watch_1", Directory: e.cwd, Title: "Live OC"}})
	store.Upsert(UpsertInput{Tool: ToolOpencode, SessionID: "ses_watch_1", Cwd: e.cwd, HasCwd: true, State: StateRunning, HasState: true})

	capOCW, ok := computeThreadCapabilities("opencode:ses_watch_1")
	if !ok || !capOCW.CanSend || !capOCW.CanStop || capOCW.CanResume || !capOCW.CanQueue || !capOCW.CanSteer || capOCW.Degraded != nil {
		t.Fatalf("watched active opencode caps: %+v", capOCW)
	}

	// Watched Codex with Codex Desktop bundle present.
	appDir := filepath.Join(t.TempDir(), "Codex.app")
	if err := os.MkdirAll(filepath.Join(appDir, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.openai.codex</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(appDir, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_DESKTOP_APP", appDir)
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "33333333-3333-3333-3333-333333333333", Cwd: e.cwd, HasCwd: true, State: StateIdle, HasState: true})
	capCodexW, ok := computeThreadCapabilities("codex:33333333-3333-3333-3333-333333333333")
	if !ok || !capCodexW.CanSend || !capCodexW.CanQueue || capCodexW.Degraded != nil {
		t.Fatalf("watched codex desktop caps: %+v", capCodexW)
	}

	// Watched Claude Desktop with known cliSessionId advertises native CLI resume when idle.
	t.Setenv("HOME", e.dir)
	cdDir := filepath.Join(e.dir, "Library", "Application Support", "Claude", "claude-code-sessions", "org1", "space1")
	if err := os.MkdirAll(cdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cdJSON := `{"sessionId":"local_cd_resume","cliSessionId":"44444444-4444-4444-4444-444444444444","cwd":"` + e.cwd + `","title":"Desktop chat"}`
	if err := os.WriteFile(filepath.Join(cdDir, "local_cd_resume.json"), []byte(cdJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	capCD, ok := computeThreadCapabilities("claude-desk:local_cd_resume")
	if !ok || capCD.Kind != "claude-desktop" || !capCD.CanResume || !capCD.CanSend || capCD.Degraded != nil {
		t.Fatalf("watched claude-desktop cliSessionId resume cap: %+v", capCD)
	}

	// Watched Cursor Desktop with zero-focus bridge descriptor live.
	_, db := makeTempCursorDesktopDB(t)
	compID := "cursor-bridge-cap-1"
	if _, err := db.Exec(`INSERT OR REPLACE INTO cursorDiskKV(key, value) VALUES(?, ?)`, "composerData:"+compID, `{"unifiedMode":"agent","modelConfig":{"modelName":"composer-1.5"}}`); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: compID, Cwd: e.cwd, HasCwd: true, State: StateIdle, HasState: true})

	bridgeDir := t.TempDir()
	sockPath := filepath.Join(shortTempDir(t), "bridge.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	desc, _ := json.Marshal(cursorDesktopBridgeDescriptor{
		ProtocolVersion: 1,
		PID:             os.Getpid(),
		SocketPath:      sockPath,
		Token:           "tok-1",
		AppName:         "Cursor",
		CreatedAt:       now,
	})
	if err := os.WriteFile(filepath.Join(bridgeDir, "1.json"), desc, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURSOR_DESKTOP_BRIDGE_DIR", bridgeDir)

	capCurDesk, ok := computeThreadCapabilities("cursor:" + compID)
	if !ok || capCurDesk.Kind != "cursor-desktop" || !capCurDesk.CanSend || !capCurDesk.CanSteer || !capCurDesk.CanQueue || !capCurDesk.CanResume || capCurDesk.Degraded != nil {
		t.Fatalf("watched cursor-desktop zero-focus bridge cap: %+v", capCurDesk)
	}
}

func TestWave4HookHandlerClaudeExtraHooks(t *testing.T) {
	prevStore := store
	store = NewStore()
	resetClaudeHookMeta()
	t.Cleanup(func() {
		store = prevStore
		resetClaudeHookMeta()
	})

	h := hookHandler(ToolClaude)
	post := func(payload string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/events/claude", bytes.NewBufferString(payload))
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("hookHandler status = %d body = %s", rec.Code, rec.Body.String())
		}
	}

	post(`{"session_id":"s-extra-1","hook_event_name":"PreCompact","trigger":"auto","cwd":"/tmp/old"}`)
	if m := claudeHookMetaFor("claude:s-extra-1"); m == nil || !m.Compacting || m.LastCompactTrigger != "auto" {
		t.Fatalf("PreCompact meta = %+v", m)
	}
	post(`{"session_id":"s-extra-1","hook_event_name":"PostCompact","trigger":"auto","compact_summary":"trimmed 20k tokens","cwd":"/tmp/old"}`)
	if m := claudeHookMetaFor("claude:s-extra-1"); m == nil || m.Compacting || m.LastCompactSummary != "trimmed 20k tokens" {
		t.Fatalf("PostCompact meta = %+v", m)
	}
	post(`{"session_id":"s-extra-1","hook_event_name":"CwdChanged","old_cwd":"/tmp/old","new_cwd":"/tmp/new"}`)
	if s := store.Get("claude:s-extra-1"); s == nil || s.Cwd != "/tmp/new" {
		t.Fatalf("CwdChanged session = %+v", s)
	}
	post(`{"session_id":"s-extra-1","hook_event_name":"TaskCreated","task_id":"t-1","task_subject":"wire wave4","cwd":"/tmp/new"}`)
	post(`{"session_id":"s-extra-1","hook_event_name":"TaskCompleted","task_id":"t-1","task_subject":"wire wave4","cwd":"/tmp/new"}`)
	m := claudeHookMetaFor("claude:s-extra-1")
	if m == nil || m.Tasks["t-1"].Status != "completed" || m.LastNewCwd != "/tmp/new" {
		t.Fatalf("Task/CwdChanged meta = %+v", m)
	}
}

func TestWave4OpencodeWatchedApprovalsAndCancel(t *testing.T) {
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	var mu sync.Mutex
	var calls []string
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/event" || r.URL.Path == "/global/event" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		writeJSON(w, map[string]any{"ok": true})
	}))
	defer func() {
		opencodeHTTP.DetachServer(ocSrv.URL)
		opencodeHTTP.SetStore(prevStore)
		ocSrv.CloseClientConnections()
		ocSrv.Close()
	}()

	opencodeHTTP.SetStore(store)
	srv := opencodeHTTP.AttachServer(ocSrv.URL, 0, []opencodeHTTPSessionInfo{{ID: "ses_act_1", Directory: t.TempDir(), Title: "Act OC"}})

	opencodeHTTP.HandleEvent(srv, opencodeSSEEvent{
		Type: "permission.asked",
		Properties: map[string]any{
			"id": "perm_1", "sessionID": "ses_act_1", "permission": "bash", "title": "Run tests",
		},
	})
	opencodeHTTP.HandleEvent(srv, opencodeSSEEvent{
		Type: "question.asked",
		Properties: map[string]any{
			"id": "q_1", "sessionID": "ses_act_1",
			"questions": []any{map[string]any{"question": "Proceed?", "options": []any{map[string]any{"label": "Yes"}}}},
		},
	})

	items := needsYou()
	var sawPerm, sawQ bool
	for _, it := range items {
		if it.Key == "oc-perm:ses_act_1:perm_1" && it.Answerable {
			sawPerm = true
		}
		if it.Key == "oc-q:ses_act_1:q_1" && it.Answerable && it.Question != nil {
			sawQ = true
		}
	}
	if !sawPerm || !sawQ {
		t.Fatalf("expected OpenCode permission and question in needsYou: %+v", items)
	}

	mux := http.NewServeMux()
	registerPromptAnswerRoute(mux)
	mux.HandleFunc("/api/session/cancel/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/session/cancel/")
		if err := opencodeWatchedAbort(id); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "via": "opencode-http"})
	})

	reqPerm := httptest.NewRequest(http.MethodPost, "/api/session/prompt/opencode:ses_act_1", bytes.NewBufferString(`{"answer":"yes","key":"oc-perm:ses_act_1:perm_1"}`))
	recPerm := httptest.NewRecorder()
	mux.ServeHTTP(recPerm, reqPerm)
	if recPerm.Code != http.StatusOK || !strings.Contains(recPerm.Body.String(), `"opencode-http"`) {
		t.Fatalf("perm reply failed: %d %s", recPerm.Code, recPerm.Body.String())
	}

	reqQ := httptest.NewRequest(http.MethodPost, "/api/session/prompt/opencode:ses_act_1", bytes.NewBufferString(`{"answer":"Yes","key":"oc-q:ses_act_1:q_1"}`))
	recQ := httptest.NewRecorder()
	mux.ServeHTTP(recQ, reqQ)
	if recQ.Code != http.StatusOK {
		t.Fatalf("question reply failed: %d %s", recQ.Code, recQ.Body.String())
	}

	reqCancel := httptest.NewRequest(http.MethodPost, "/api/session/cancel/opencode:ses_act_1", nil)
	recCancel := httptest.NewRecorder()
	mux.ServeHTTP(recCancel, reqCancel)
	if recCancel.Code != http.StatusOK {
		t.Fatalf("cancel failed: %d %s", recCancel.Code, recCancel.Body.String())
	}

	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if !slices.Contains(gotCalls, "POST /permission/perm_1/reply") ||
		!slices.Contains(gotCalls, "POST /question/q_1/reply") ||
		!slices.Contains(gotCalls, "POST /session/ses_act_1/abort") {
		t.Fatalf("expected OpenCode HTTP calls missing: %v", gotCalls)
	}
}

func TestWave4NativeForkQueueSteerResumeAndComposer(t *testing.T) {
	e := newOrchEnv(t)
	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Native Claude fork preserves parent mapping and sets child forkSession=true.
	now := time.Now().UnixMilli()
	claudeParent := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "root claude", Cwd: e.cwd,
		NativeID: "55555555-5555-5555-5555-555555555555", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(claudeParent); err != nil {
		t.Fatal(err)
	}
	childClaude, _, _, err := e.m.Fork(claudeParent.ID, orchForkIn{Strategy: "native", Name: "branch-a"})
	if err != nil {
		t.Fatalf("claude native fork: %v", err)
	}
	if childClaude.NativeID != claudeParent.NativeID || e.m.DrivenID(claudeParent.NativeID) != claudeParent.ID {
		t.Fatalf("claude fork native mapping wrong: child=%q driven=%q", childClaude.NativeID, e.m.DrivenID(claudeParent.NativeID))
	}
	cdRaw, err := e.m.driver(childClaude.ID)
	if err != nil {
		t.Fatal(err)
	}
	cd := cdRaw.(*claudeDriver)
	cd.mu.Lock()
	forkFlag := cd.forkSession
	cd.mu.Unlock()
	if !forkFlag {
		t.Fatal("expected child claudeDriver.forkSession == true")
	}

	// 2. OpenCode native fork, revert, compact, settings, and composer commands/agents.
	var mu sync.Mutex
	var ocPaths []string
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ocPaths = append(ocPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/event", "/global/event":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		case "/session/ses_root":
			writeJSON(w, opencodeHTTPSessionInfo{ID: "ses_root", Directory: e.cwd, Title: "root oc"})
		case "/session/ses_root/fork":
			writeJSON(w, opencodeHTTPSessionInfo{ID: "ses_forked", Directory: e.cwd, Title: "Forked"})
		case "/session/ses_root/revert":
			writeJSON(w, opencodeHTTPSessionInfo{ID: "ses_root", Directory: e.cwd})
		case "/session/ses_root/summarize":
			writeJSON(w, map[string]any{"ok": true})
		case "/command":
			writeJSON(w, []opencodeCommandInfo{{Name: "review", Description: "Review diff", Source: "command"}})
		case "/agent":
			writeJSON(w, []opencodeAgentInfo{{Name: "planner", Description: "Plan agent"}})
		default:
			writeJSON(w, map[string]any{"ok": true})
		}
	}))
	defer func() {
		e.m.Shutdown()
		ocSrv.CloseClientConnections()
		ocSrv.Close()
	}()

	ocParent := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "opencode", Title: "root oc", Cwd: e.cwd,
		NativeID: "ses_root", Model: "anthropic/claude-sonnet-4-6", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(ocParent); err != nil {
		t.Fatal(err)
	}
	ocdRaw, err := e.m.driver(ocParent.ID)
	if err != nil {
		t.Fatal(err)
	}
	ocd := ocdRaw.(*opencodeHTTPDriver)
	ocd.SetServerForTest(ocSrv.URL, "opencode", "pw")

	childOC, _, _, err := e.m.Fork(ocParent.ID, orchForkIn{Strategy: "native", MessageID: "msg_1"})
	if err != nil || childOC.NativeID != "ses_forked" {
		t.Fatalf("opencode native fork: child=%+v err=%v", childOC, err)
	}
	if err := e.m.setAcpSetting(ocParent.ID, "mode", "plan"); err != nil {
		t.Fatalf("opencode setMode: %v", err)
	}
	if err := e.m.setThreadEffort(ocParent.ID, "high"); err != nil {
		t.Fatalf("opencode setEffort: %v", err)
	}
	if _, err := e.m.Revert(t.Context(), ocParent.ID, orchRevertIn{MessageID: "msg_1"}); err != nil {
		t.Fatalf("opencode revert: %v", err)
	}
	if _, err := e.m.Compact(t.Context(), ocParent.ID, ""); err != nil {
		t.Fatalf("opencode compact: %v", err)
	}
	mu.Lock()
	gotOC := append([]string(nil), ocPaths...)
	mu.Unlock()
	if !slices.Contains(gotOC, "POST /session/ses_root/fork") ||
		!slices.Contains(gotOC, "POST /session/ses_root/revert") ||
		!slices.Contains(gotOC, "POST /session/ses_root/summarize") {
		t.Fatalf("opencode HTTP paths missing: %v", gotOC)
	}

	resp, err := http.Get(srv.URL + "/api/orch/skills?agent=opencode&threadId=" + ocParent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ocSkills []orchSkill
	if err := json.NewDecoder(resp.Body).Decode(&ocSkills); err != nil {
		t.Fatal(err)
	}
	var sawCmd, sawAgent bool
	for _, s := range ocSkills {
		if s.Name == "review" && s.Insert == "/review" {
			sawCmd = true
		}
		if s.Name == "planner" && s.Insert == "@planner" {
			sawAgent = true
		}
	}
	if !sawCmd || !sawAgent {
		t.Fatalf("opencode composer skills missing command/agent: %+v", ocSkills)
	}

	// 3. Native terminalFlags for opencode and pi, plus nativeResume resolution.
	ocFlags, err := terminalFlags(terminalStart{Agent: "opencode", Resume: "ses_123", PermissionMode: "plan"})
	if err != nil || !slices.Equal(ocFlags, []string{"--agent", "plan", "--session", "ses_123"}) {
		t.Fatalf("opencode terminalFlags = %v err=%v", ocFlags, err)
	}
	piFlags, err := terminalFlags(terminalStart{Agent: "pi", Resume: "s1"})
	if err != nil || !slices.Equal(piFlags, []string{"--session", "s1"}) {
		t.Fatalf("pi terminalFlags = %v err=%v", piFlags, err)
	}

	e.m.watched = func(id string) (*orchWatched, error) {
		switch id {
		case "opencode:ses_1":
			return &orchWatched{Agent: "opencode", NativeID: "ses_1", SessionID: id, Cwd: e.cwd}, nil
		case "pi:pi_1":
			return &orchWatched{Agent: "pi", NativeID: "pi_1", SessionID: id, Cwd: e.cwd}, nil
		case "claude-desk:local_1":
			return &orchWatched{Agent: "claude", NativeID: "local_1", CLISessionID: "66666666-6666-6666-6666-666666666666", SessionID: "claude:local_1", Cwd: e.cwd, Desktop: true}, nil
		default:
			return nil, errOrchNotFound
		}
	}
	for _, tc := range []struct {
		id         string
		wantNative string
	}{
		{"opencode:ses_1", "ses_1"},
		{"pi:pi_1", "pi_1"},
		{"claude-desk:local_1", "66666666-6666-6666-6666-666666666666"},
	} {
		res, err := e.m.resolveContinue(orchContinue{SessionID: tc.id})
		if err != nil || !res.nativeResume || res.resumeNativeID != tc.wantNative {
			t.Fatalf("resolveContinue(%s) = %+v err=%v", tc.id, res, err)
		}
	}
}
