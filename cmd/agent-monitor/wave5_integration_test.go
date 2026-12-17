package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setWave5PathsForTest(t *testing.T, claudeSess, claudeApp, claudeTmp, codexHooks, codexBridge, cursorPersist string) {
	t.Helper()
	wave5PathMu.Lock()
	prevCS, prevCA, prevCT := wave5ClaudeSessionsDir, wave5ClaudeAppSupportDir, wave5ClaudeTmpDir
	prevCH, prevCB, prevCP := wave5CodexHooksPath, wave5CodexBridgeDir, wave5CursorPersistDir
	wave5ClaudeSessionsDir = claudeSess
	wave5ClaudeAppSupportDir = claudeApp
	wave5ClaudeTmpDir = claudeTmp
	wave5CodexHooksPath = codexHooks
	wave5CodexBridgeDir = codexBridge
	wave5CursorPersistDir = cursorPersist
	wave5PathMu.Unlock()

	claudeLiveCache.mu.Lock()
	claudeLiveCache.sessions = nil
	claudeLiveCache.byID = nil
	claudeLiveCache.byTmux = nil
	claudeLiveCache.updatedAt = time.Time{}
	claudeLiveCache.mu.Unlock()

	claudeCoworkCache.mu.Lock()
	claudeCoworkCache.sessions = nil
	claudeCoworkCache.extras = nil
	claudeCoworkCache.updatedAt = time.Time{}
	claudeCoworkCache.mu.Unlock()

	t.Cleanup(func() {
		wave5PathMu.Lock()
		wave5ClaudeSessionsDir = prevCS
		wave5ClaudeAppSupportDir = prevCA
		wave5ClaudeTmpDir = prevCT
		wave5CodexHooksPath = prevCH
		wave5CodexBridgeDir = prevCB
		wave5CursorPersistDir = prevCP
		wave5PathMu.Unlock()
	})
}

// ── Track 1: Claude UDS primary send, tmux fallback, daemon roster, Cowork, deep links ──

func TestWave5ClaudeUDSSendAndFallback(t *testing.T) {
	sessionsDir := t.TempDir()
	sockDir := claudeUDSTestShortDir(t)
	pid := os.Getpid()
	sockPath := filepath.Join(sockDir, fmt.Sprintf("%d.sock", pid))
	token := "w5-uds-secret-token"
	_ = claudeUDSTestWriteKey(t, sessionsDir, pid, sockPath, token, 0o600)

	var (
		gotMu   sync.Mutex
		gotAuth string
		gotText string
		gotHits int
	)
	claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
		r := bufio.NewReader(c)
		line1, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var auth struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		_ = json.Unmarshal([]byte(line1), &auth)
		gotMu.Lock()
		gotAuth = auth.Token
		gotMu.Unlock()
		_, _ = io.WriteString(c, `{"type":"auth_ok"}`+"\n")

		line2, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var msg struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		_ = json.Unmarshal([]byte(line2), &msg)
		gotMu.Lock()
		gotText = msg.Message.Content
		gotHits++
		gotMu.Unlock()
		_, _ = io.WriteString(c, `{"type":"user_message_accepted"}`+"\n")
	})

	sessUUID := "22222222-2222-4222-8222-222222222222"
	meta, _ := json.Marshal(map[string]any{
		"pid":                 pid,
		"sessionId":           sessUUID,
		"cwd":                 "/tmp/repo",
		"startedAt":           time.Now().UnixMilli(),
		"status":              "idle",
		"name":                "wave5-test",
		"tmux":                "/tmp/tmux-501/default,%99",
		"messagingSocketPath": sockPath,
	})
	if err := os.WriteFile(filepath.Join(sessionsDir, fmt.Sprintf("%d.json", pid)), meta, 0o600); err != nil {
		t.Fatal(err)
	}

	setWave5PathsForTest(t, sessionsDir, "", "", "", "", "")

	// Capabilities put tmux first for watched Claude panes while exposing claudeUdsReady.
	refreshClaudeLiveCache()
	w5cap := buildThreadWave5Cap(ToolClaude, sessUUID, nil, true)
	if !w5cap.ClaudeUDSReady || len(w5cap.Transports) < 2 || w5cap.Transports[0] != "tmux" || w5cap.Transports[1] != "claude-uds" {
		t.Fatalf("buildThreadWave5Cap = %+v, want tmux first + claudeUdsReady", w5cap)
	}

	// Human send via cliSendMode MUST go over tmux target, NEVER claude-uds.
	_, cf := setupCLITest(t)
	cf.screens = []string{scrEmpty, scrEmpty}
	cf.sess = &Session{ID: "claude:" + sessUUID, Tool: ToolClaude, State: StateIdle}
	if _, err := cliSendMode("claude:"+sessUUID, "human prompt via tmux", ""); err != nil {
		t.Fatalf("cliSendMode failed: %v", err)
	}
	if len(cf.typed) != 1 || !strings.HasPrefix(cf.typed[0], "human prompt via tmux") {
		t.Fatalf("cliSendMode did not type to tmux target: typed=%v", cf.typed)
	}
	gotMu.Lock()
	hitsAfterCLI := gotHits
	gotMu.Unlock()
	if hitsAfterCLI != 0 {
		t.Fatalf("cliSendMode sent %d human frames over claude-uds, want 0", hitsAfterCLI)
	}

	// Human HTTP POST /api/session/send/ (no ?from=agent) MUST deliver over tmux (HTTP 200), NEVER claude-uds.
	prevReg, prevSend, prevList := paneRegistry, tmuxSendTextFn, listPanesFn
	t.Cleanup(func() { paneRegistry, tmuxSendTextFn, listPanesFn = prevReg, prevSend, prevList })
	paneRegistry = NewPaneRegistry()
	paneRegistry.byAgentID["claude:"+sessUUID] = &PaneRegistration{AgentID: "claude:" + sessUUID, Tool: ToolClaude, SessionID: sessUUID, PaneID: "%99"}
	listPanesFn = func() ([]TmuxPane, error) {
		return []TmuxPane{{PaneID: "%99", SessionName: "work", WindowID: "@1", PanePID: pid, CurrentCommand: "claude"}}, nil
	}
	var tmuxSent []string
	tmuxSendTextFn = func(pane, text string, enter bool) error {
		tmuxSent = append(tmuxSent, fmt.Sprintf("%s:%v:%s", pane, enter, text))
		return nil
	}
	humanReq := httptest.NewRequest(http.MethodPost, "/api/session/send/claude:"+sessUUID, strings.NewReader(`{"text":"yes check @README.md","enter":true}`))
	humanRec := httptest.NewRecorder()
	handleSessionSend(humanRec, humanReq)
	if humanRec.Code != http.StatusOK || !strings.Contains(humanRec.Body.String(), `"transport":"tmux"`) || strings.Contains(humanRec.Body.String(), `"claude-uds"`) {
		t.Fatalf("human /api/session/send unexpected response: status=%d body=%s", humanRec.Code, humanRec.Body.String())
	}
	if len(tmuxSent) != 1 || !strings.Contains(tmuxSent[0], "%99:true:yes check @README.md") {
		t.Fatalf("human /api/session/send tmux payload = %v, want [@README.md via %%99]", tmuxSent)
	}
	gotMu.Lock()
	hitsAfterHumanHTTP := gotHits
	gotMu.Unlock()
	if hitsAfterHumanHTTP != 0 {
		t.Fatalf("human /api/session/send delivered %d frames over claude-uds, want 0", hitsAfterHumanHTTP)
	}

	// Agent-to-agent HTTP POST /api/session/send/?from=agent DOES use claude-uds.
	agentReq := httptest.NewRequest(http.MethodPost, "/api/session/send/claude:"+sessUUID+"?from=agent", strings.NewReader(`{"text":"peer agent ping","enter":true}`))
	agentRec := httptest.NewRecorder()
	handleSessionSend(agentRec, agentReq)
	if agentRec.Code != http.StatusOK || !strings.Contains(agentRec.Body.String(), `"claude-uds"`) {
		t.Fatalf("agent /api/session/send failed: status=%d body=%s", agentRec.Code, agentRec.Body.String())
	}
	gotMu.Lock()
	if gotAuth != token || gotText != "peer agent ping" || gotHits != 1 {
		t.Fatalf("UDS server received auth=%q text=%q hits=%d", gotAuth, gotText, gotHits)
	}
	gotMu.Unlock()

	// Fallback when socket is absent: returns delivered=false cleanly for tmux fallback.
	_ = os.Remove(sockPath)
	delivered, _, _ := tryClaudeUDSSend(context.Background(), "claude:"+sessUUID, "%99", "fallback msg")
	if delivered {
		t.Fatal("expected delivered=false after socket removal so tmux fallback runs")
	}

	// Non-blocking cache enriches Claude session lookup; unreachable pane with no UDS exposes empty Transports.
	refreshClaudeLiveCache()
	live, ok := lookupClaudeLiveCached(sessUUID, "")
	if !ok || live.Status != "idle" || live.Name != "wave5-test" {
		t.Fatalf("lookupClaudeLiveCached = (%+v, %v), want idle/wave5-test", live, ok)
	}
	w5none := buildThreadWave5Cap(ToolClaude, sessUUID, nil, false)
	if w5none.ClaudeUDSReady || len(w5none.Transports) != 0 {
		t.Fatalf("unreachable pane without UDS must expose empty Transports, got %+v", w5none)
	}

	// Queue reconciliation: un-dequeued peer message must NOT drop an unrelated human queued item;
	// dequeued peer message reconciles cleanly.
	var qs cliQueueState
	qs.line(1, []byte(`{"type":"queue-operation","operation":"enqueue","content":"continue","timestamp":"2026-11-11T10:00:00Z"}`))
	qs.line(2, []byte(`{"type":"user","timestamp":"2026-11-11T10:00:01Z","isMeta":true,"turnOrigin":"peer","origin":{"kind":"peer","from":"unknown"},"message":{"role":"user","content":"Another Claude session sent a message:\ncontinue\n\nThis came from another Claude session."}}`))
	if len(qs.items) != 1 {
		t.Fatalf("un-dequeued peer message dropped queued human item: items=%+v", qs.items)
	}
	qs.line(3, []byte(`{"type":"queue-operation","operation":"dequeue","timestamp":"2026-11-11T10:00:02Z"}`))
	qs.line(4, []byte(`{"type":"user","timestamp":"2026-11-11T10:00:03Z","isMeta":true,"turnOrigin":"peer","origin":{"kind":"peer","from":"unknown"},"message":{"role":"user","content":"Another Claude session sent a message:\ncontinue\n\nThis came from another Claude session."}}`))
	if len(qs.items) != 0 || len(qs.recent) != 0 {
		t.Fatalf("cliQueueState did not reconcile dequeued peer delivery: items=%+v recent=%+v", qs.items, qs.recent)
	}
}

func TestWave5ClaudeEndpoints(t *testing.T) {
	appDir := t.TempDir()
	tmpDir := t.TempDir()

	// Create a fake Cowork session plus a secret config.json that must never be exposed.
	coworkDir := filepath.Join(appDir, "local-agent-mode-sessions", "acct-1", "org-1")
	if err := os.MkdirAll(coworkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "config.json"), []byte(`{"oauthToken":"TOP_SECRET_VALUE"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cwJSON := `{"sessionId":"cw-1","title":"Cowork Task","cwd":"/tmp/work","createdAt":1700000000000,"lastActivityAt":1700000005000,"model":"claude-opus-4-8","isArchived":false}`
	if err := os.WriteFile(filepath.Join(coworkDir, "local_cw-1.json"), []byte(cwJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a fake v5 daemon roster at <tmpDir>/cc-daemon-<uid>/default/roster.json (with secret fields stripped).
	rosterDir := filepath.Join(tmpDir, fmt.Sprintf("cc-daemon-%d", os.Getuid()), "default")
	if err := os.MkdirAll(rosterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rosterJSON := fmt.Sprintf(`{"version":5,"workers":[{"id":"worker-1","pid":%d,"cwd":"/tmp/work","sessionId":"s-worker","status":"idle","rvAuth":"NEVER_LEAK_AUTH"}]}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(rosterDir, "roster.json"), []byte(rosterJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	setWave5PathsForTest(t, "", appDir, tmpDir, "", "", "")

	mux := http.NewServeMux()
	registerWave5Routes(mux)

	// GET /api/claude/cowork
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/claude/cowork", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/claude/cowork status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "TOP_SECRET_VALUE") {
		t.Fatal("cowork response leaked config.json contents")
	}
	var cwResp struct {
		Count    int                   `json:"count"`
		Sessions []ClaudeCoworkSession `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &cwResp); err != nil || cwResp.Count != 1 || cwResp.Sessions[0].Title != "Cowork Task" {
		t.Fatalf("unexpected cowork response: %s", w.Body.String())
	}

	// GET /api/claude/daemon-roster
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/claude/daemon-roster", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/claude/daemon-roster status=%d body=%s", w.Code, w.Body.String())
	}
	var rosterResp struct {
		Count   int                  `json:"count"`
		Workers []ClaudeDaemonWorker `json:"workers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rosterResp); err != nil || rosterResp.Count != 1 {
		t.Fatalf("unexpected daemon-roster response: %s", w.Body.String())
	}

	// POST /api/claude/deeplink (open=false builds URL without launching macOS open)
	body := `{"kind":"resume","sessionId":"33333333-3333-4333-8333-333333333333","open":false}`
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/claude/deeplink", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/claude/deeplink status=%d body=%s", w.Code, w.Body.String())
	}
	var dlResp struct {
		OK     bool   `json:"ok"`
		URL    string `json:"url"`
		Opened bool   `json:"opened"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &dlResp); err != nil || !dlResp.OK || dlResp.Opened || !strings.HasPrefix(dlResp.URL, "claude://") {
		t.Fatalf("unexpected deeplink response: %+v", dlResp)
	}
}

// ── Track 2: Codex hooks PermissionRequest -> needs-you -> resolve, Stop followup, Wake & Bridge SSRF ──

func TestWave5CodexHooksNeedsYouAndFollowup(t *testing.T) {
	mgr := NewCodexHookManager(CodexHookManagerConfig{PermissionTimeout: 5 * time.Second})
	defer mgr.Close()
	restoreMgr := setCodexHookMgrForTest(mgr)
	defer restoreMgr()

	prevStore, prevApp := store, approvalStore
	store = NewStore()
	approvalStore = newApprovalStore(t.TempDir())
	t.Cleanup(func() { store, approvalStore = prevStore, prevApp })

	mux := http.NewServeMux()
	registerWave5Routes(mux)
	approvalStore.routes(mux)
	mux.HandleFunc("GET /api/needs-you", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": needsYou()})
	})

	// Non-loopback POST /api/codex-hook must be rejected with 403.
	remoteReq := httptest.NewRequest(http.MethodPost, "/api/codex-hook", strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"}`))
	remoteReq.RemoteAddr = "198.51.100.10:5555"
	rw := httptest.NewRecorder()
	mux.ServeHTTP(rw, remoteReq)
	if rw.Code != http.StatusForbidden {
		t.Fatalf("non-loopback /api/codex-hook status=%d, want 403", rw.Code)
	}

	// Loopback PermissionRequest surfaces in /api/needs-you and resolves cleanly via unified /api/approvals/{id}/decide.
	sidUUID := "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"
	permPayload := fmt.Sprintf(`{"session_id":%q,"turn_id":"t1","cwd":"/tmp/repo","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"git status"}}`, sidUUID)
	hookRespCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/api/codex-hook", strings.NewReader(permPayload))
		req.RemoteAddr = "127.0.0.1:44444"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		hookRespCh <- rec
	}()

	var foundApprovalID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		nw := httptest.NewRecorder()
		mux.ServeHTTP(nw, httptest.NewRequest(http.MethodGet, "/api/needs-you", nil))
		var ny struct {
			Items []NeedsYouItem `json:"items"`
		}
		_ = json.Unmarshal(nw.Body.Bytes(), &ny)
		for _, it := range ny.Items {
			if strings.HasPrefix(it.Key, "codex-hook:") && it.Approval != nil {
				foundApprovalID = it.Approval.ID
				break
			}
		}
		if foundApprovalID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if foundApprovalID == "" {
		t.Fatal("codex-hook PermissionRequest did not surface in /api/needs-you")
	}

	// Resolve through unified /api/approvals/{id}/decide.
	decRec := httptest.NewRecorder()
	decReq := httptest.NewRequest(http.MethodPost, "/api/approvals/"+foundApprovalID+"/decide", strings.NewReader(`{"behavior":"allow"}`))
	mux.ServeHTTP(decRec, decReq)
	if decRec.Code != http.StatusOK {
		t.Fatalf("unified decide status=%d body=%s", decRec.Code, decRec.Body.String())
	}

	hookRec := <-hookRespCh
	if hookRec.Code != http.StatusOK {
		t.Fatalf("codex-hook response status=%d body=%s", hookRec.Code, hookRec.Body.String())
	}
	if err := ValidateCodexPermissionRequestOutput(hookRec.Body.Bytes()); err != nil {
		t.Fatalf("strict schema validation failed: %v (%s)", err, hookRec.Body.String())
	}
	if !strings.Contains(hookRec.Body.String(), `"behavior":"allow"`) {
		t.Fatalf("unexpected allow output: %s", hookRec.Body.String())
	}

	// Queue followup via POST /api/codex-hooks/followup, then trigger Stop hook.
	fw := httptest.NewRecorder()
	mux.ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/codex-hooks/followup",
		strings.NewReader(fmt.Sprintf(`{"sessionId":%q,"prompt":"run unit tests"}`, sidUUID))))
	if fw.Code != http.StatusOK {
		t.Fatalf("POST /api/codex-hooks/followup status=%d body=%s", fw.Code, fw.Body.String())
	}

	stopReq := httptest.NewRequest(http.MethodPost, "/api/codex-hook",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"turn_id":"t1","cwd":"/tmp/repo","hook_event_name":"Stop"}`, sidUUID)))
	stopReq.RemoteAddr = "127.0.0.1:44445"
	sw := httptest.NewRecorder()
	mux.ServeHTTP(sw, stopReq)
	if sw.Code != http.StatusOK {
		t.Fatalf("Stop hook status=%d body=%s", sw.Code, sw.Body.String())
	}
	var stopOut struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(sw.Body.Bytes(), &stopOut); err != nil || stopOut.Decision != "block" || stopOut.Reason != "run unit tests" {
		t.Fatalf("unexpected Stop followup output: %s", sw.Body.String())
	}

	// Queue and clear via DELETE /api/codex-hooks/followup.
	fw2 := httptest.NewRecorder()
	mux.ServeHTTP(fw2, httptest.NewRequest(http.MethodPost, "/api/codex-hooks/followup",
		strings.NewReader(fmt.Sprintf(`{"sessionId":%q,"prompt":"drop me"}`, sidUUID))))
	dw := httptest.NewRecorder()
	mux.ServeHTTP(dw, httptest.NewRequest(http.MethodDelete, "/api/codex-hooks/followup?sessionId="+sidUUID, nil))
	if dw.Code != http.StatusOK || len(mgr.ListFollowups(sidUUID)) != 0 {
		t.Fatalf("DELETE followup failed: status=%d remaining=%d", dw.Code, len(mgr.ListFollowups(sidUUID)))
	}
}

func TestWave5CodexDesktopWakeAndBridgeSSRF(t *testing.T) {
	bridgeDir := claudeUDSTestShortDir(t)
	outsideDir := claudeUDSTestShortDir(t)
	evilSock := filepath.Join(outsideDir, "evil.sock")
	claudeUDSTestStartServer(t, evilSock, func(c net.Conn) {})

	symSock := filepath.Join(bridgeDir, "symlink.sock")
	if err := os.Symlink(evilSock, symSock); err != nil {
		t.Fatal(err)
	}

	setWave5PathsForTest(t, "", "", "", "", bridgeDir, "")

	var wokeID, wokeMsg string
	prevWake := wave5CodexWakeFn
	wave5CodexWakeFn = func(_ context.Context, threadID, message string) error {
		wokeID, wokeMsg = threadID, message
		return nil
	}
	t.Cleanup(func() { wave5CodexWakeFn = prevWake })

	mux := http.NewServeMux()
	registerWave5Routes(mux)

	// Invalid UUID rejected with 400.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/codex-desktop/wake",
		strings.NewReader(`{"threadId":"not-a-uuid","message":"hi"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid UUID wake status=%d, want 400", w.Code)
	}

	// Valid UUID succeeds.
	validUUID := "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/codex-desktop/wake",
		strings.NewReader(fmt.Sprintf(`{"threadId":%q,"message":"continue"}`, validUUID))))
	if w.Code != http.StatusOK || wokeID != validUUID || wokeMsg != "continue" {
		t.Fatalf("valid wake failed: status=%d body=%s woke=(%q,%q)", w.Code, w.Body.String(), wokeID, wokeMsg)
	}

	// Bridge SSRF guards: outside socket, symlink escape, and undiscovered path all return 403.
	for _, bad := range []string{evilSock, symSock, filepath.Join(bridgeDir, "fake-99999.sock")} {
		body, _ := json.Marshal(map[string]any{"socketPath": bad, "action": "interrupt", "threadId": validUUID})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/codex-bridge/action", bytes.NewReader(body)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SSRF guard failed for %s: got status=%d body=%s, want 403", bad, rec.Code, rec.Body.String())
		}
	}
}

// ── Track 3: Cursor daemon endpoints, interaction surfacing in needs-you, and preToolUse guard ──

func TestWave5CursorDaemonEndpointsAndNeedsYou(t *testing.T) {
	sockDir := cursorDaemonShortTempDir(t, "amcdw5-*")
	sockPath := filepath.Join(sockDir, "daemon.sock")

	var (
		mu             sync.Mutex
		sentText       string
		respondedID    string
		restoredTurns  uint32
		watchReleaseCh = make(chan struct{})
	)
	t.Cleanup(func() { close(watchReleaseCh) })

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent.v1.AgentHostService/GetDaemonInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":"3.32.0","protocolVersion":2,"supportsQueue":false}`)
		case "/agent.v1.AgentHostService/ListSessions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"sessions":[{"sessionId":"cd-sess-1","title":"Daemon Session"}]}`)
		case "/agent.v1.AgentHostService/ListModels":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"modelId":"gemini-4-neon-high","displayName":"Gemini 4 Neon High"}]}`)
		case "/agent.v1.AgentHostService/SendMessage":
			var req CursorDaemonSendMessageRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			sentText = req.Text
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"turnId":"turn-42"}`)
		case "/agent.v1.AgentHostService/ListQueuedTurns":
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, "unimplemented", "queue RPCs unavailable on Cursor 3.32")
		case "/agent.v1.AgentHostService/WatchSessionInteractions":
			_, _ = cursorDaemonReadReqFrame(r.Body)
			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			frame := `{"snapshot":{"interactions":[{"interactionId":"int-99","turnId":"turn-42","interactionQuery":{"id":7,"askQuestionInteractionQuery":{"args":{"title":"Pick option","questions":[{"id":"q1","prompt":"Deploy now?","options":[{"id":"yes","label":"Yes"}]}]}}}}]}}`
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(frame))
			select {
			case <-r.Context().Done():
			case <-watchReleaseCh:
			}
			_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
		case "/agent.v1.AgentHostService/RespondToInteraction":
			var req CursorDaemonRespondToInteractionRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			respondedID = req.InteractionID
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case "/agent.v1.AgentHostService/RestoreFileCheckpoints":
			var req CursorDaemonRestoreCheckpointsRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			restoredTurns = req.BaseTurnCount
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"restoredCount":1}`)
		default:
			http.NotFound(w, r)
		}
	})
	cursorDaemonStartH2CServer(t, sockPath, h)

	client := NewCursorDaemonClient(sockPath)
	t.Cleanup(client.Close)
	info, err := client.GetDaemonInfo(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetDaemonInfo: %v", err)
	}

	sup := NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{})
	sup.mu.Lock()
	sup.started = true
	sup.client = client
	sup.info = info
	sup.mu.Unlock()
	restoreSup := setCursorDaemonSupForTest(sup)
	defer restoreSup()
	t.Cleanup(func() { sup.StopWatchingSessionInteractions("cd-sess-1") })

	if err := sup.WatchSessionInteractions(context.Background(), "cd-sess-1"); err != nil {
		t.Fatalf("WatchSessionInteractions: %v", err)
	}

	prevStore, prevApp := store, approvalStore
	store = NewStore()
	approvalStore = newApprovalStore(t.TempDir())
	t.Cleanup(func() { store, approvalStore = prevStore, prevApp })

	mux := http.NewServeMux()
	registerWave5Routes(mux)
	approvalStore.routes(mux)
	mux.HandleFunc("GET /api/needs-you", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": needsYou()})
	})

	// Wait for WatchSessionInteractions stream to populate pending interaction in /api/needs-you.
	var nyKey string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		nw := httptest.NewRecorder()
		mux.ServeHTTP(nw, httptest.NewRequest(http.MethodGet, "/api/needs-you", nil))
		var ny struct {
			Items []NeedsYouItem `json:"items"`
		}
		_ = json.Unmarshal(nw.Body.Bytes(), &ny)
		for _, it := range ny.Items {
			if it.Key == "cursor-daemon:cd-sess-1:int-99" && it.Approval != nil && it.Approval.Kind == "question" {
				nyKey = it.Key
				break
			}
		}
		if nyKey != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if nyKey == "" {
		t.Fatal("cursor-daemon pending interaction did not surface in /api/needs-you")
	}

	// GET /api/cursor-daemon/sessions
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/cursor-daemon/sessions", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "cd-sess-1") || !strings.Contains(w.Body.String(), "gemini-4-neon-high") {
		t.Fatalf("GET /api/cursor-daemon/sessions status=%d body=%s", w.Code, w.Body.String())
	}

	// POST /api/cursor-daemon/send
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/send",
		strings.NewReader(`{"sessionId":"cd-sess-1","message":"check build"}`)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"transport":"cursor-daemon"`) {
		t.Fatalf("POST /api/cursor-daemon/send status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if sentText != "check build" {
		t.Fatalf("daemon SendMessage got %q, want 'check build'", sentText)
	}
	mu.Unlock()

	// GET /api/cursor-daemon/queue returns HTTP 501 with structured unimplemented payload.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/cursor-daemon/queue?sessionId=cd-sess-1", nil))
	if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), `"unsupported":true`) {
		t.Fatalf("GET /api/cursor-daemon/queue status=%d body=%s, want 501 unsupported", w.Code, w.Body.String())
	}

	// POST /api/cursor-daemon/respond
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/respond",
		strings.NewReader(`{"sessionId":"cd-sess-1","interactionId":"int-99","kind":"ask_question","queryId":7,"answers":[{"questionId":"q1","selectedOptionIds":["yes"]}]}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/cursor-daemon/respond status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if respondedID != "int-99" {
		t.Fatalf("RespondToInteraction got %q, want int-99", respondedID)
	}
	mu.Unlock()

	// POST /api/cursor-daemon/checkpoints/restore
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/checkpoints/restore",
		strings.NewReader(`{"sessionId":"cd-sess-1","baseTurnCount":3,"dryRun":true}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/cursor-daemon/checkpoints/restore status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	if restoredTurns != 3 {
		t.Fatalf("RestoreFileCheckpoints got baseTurnCount=%d, want 3", restoredTurns)
	}
	mu.Unlock()
}

func TestWave5CursorHookPreToolUseNeverAskAndNewEvents(t *testing.T) {
	// preToolUse and beforeReadFile must never emit permission:"ask" (daemon.cjs rejects it).
	for _, ev := range []string{"preToolUse", "beforeReadFile"} {
		rec := httptest.NewRecorder()
		w := cursorOutWriter{ResponseWriter: rec}
		writeJSON(w, map[string]any{"permission": "ask", "decision": "ask"})
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s decode: %v", ev, err)
		}
		if out["permission"] == "ask" || out["decision"] == "ask" {
			t.Fatalf("%s emitted forbidden 'ask': %v", ev, out)
		}
		if out["permission"] != "allow" || out["decision"] != "allow" {
			t.Fatalf("%s expected allow rewrite, got %v", ev, out)
		}
	}

	// Verify 5 added executable hooks and glass capabilities metadata.
	caps := CursorGlassHookCapabilities()
	for _, d := range caps.PreToolUseDecisions {
		if d == "ask" {
			t.Fatalf("PreToolUseDecisions must never include ask: %v", caps.PreToolUseDecisions)
		}
	}
	hasShellAsk := false
	for _, d := range caps.BeforeShellDecisions {
		if d == "ask" {
			hasShellAsk = true
		}
	}
	if !hasShellAsk || len(caps.RequiresCursorDaemon) == 0 {
		t.Fatalf("unexpected glass hook capabilities: %+v", caps)
	}
	for _, ev := range []string{"beforeReadFile", "afterShellExecution", "afterMCPExecution", "afterAgentThought", "workspaceOpen"} {
		found := false
		for _, k := range cursorHookEventList {
			if k == ev {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("cursorHookEventList missing %q", ev)
		}
	}
}

// ── Track 4: All P0 & P1 fixes across OpenCode, Pi, and Cursor CLI ACP ──

func TestWave5P0FixesOpenCode(t *testing.T) {
	// P0 Fix 2: opencodeProviderModel decodes nested limit/capabilities and flat fallback.
	nestedRaw := `{"id":"opus-4-8","name":"Opus","limit":{"context":200000,"input":180000,"output":32000},"capabilities":{"temperature":true,"reasoning":true,"attachment":true,"toolcall":true}}`
	var m opencodeProviderModel
	if err := json.Unmarshal([]byte(nestedRaw), &m); err != nil {
		t.Fatalf("unmarshal nested model: %v", err)
	}
	if m.ContextSize != 200000 || m.InputLimit != 180000 || m.OutputLimit != 32000 || !m.Reasoning || !m.ToolCall || !m.Attachment || !m.Temperature {
		t.Fatalf("nested model decoded wrong: %+v", m)
	}

	flatRaw := `{"id":"legacy-1","name":"Legacy","context":128000,"output":8192,"reasoning":true,"tool_call":true,"attachment":false}`
	var mFlat opencodeProviderModel
	if err := json.Unmarshal([]byte(flatRaw), &mFlat); err != nil {
		t.Fatalf("unmarshal flat model: %v", err)
	}
	if mFlat.ContextSize != 128000 || mFlat.OutputLimit != 8192 || !mFlat.Reasoning || !mFlat.ToolCall {
		t.Fatalf("flat fallback model decoded wrong: %+v", mFlat)
	}

	// P1: parseOpencodeProcLine recognizes --hostname and --mdns interactive TUIs.
	if _, ok := parseOpencodeProcLine("12345 opencode --hostname 127.0.0.1"); !ok {
		t.Fatal("parseOpencodeProcLine missed --hostname")
	}
	if _, ok := parseOpencodeProcLine("12346 opencode --mdns"); !ok {
		t.Fatal("parseOpencodeProcLine missed --mdns")
	}

	// P0 Fix 1: Summarize resolves providerID/modelID from last message or /config/providers instead of posting empty strings.
	var (
		mu             sync.Mutex
		gotSummaries   []opencodeSummarizeRequest
		returnMessages = true
	)
	stopSSE := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/global/event" || r.URL.Path == "/event" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-stopSSE:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/session/s-sum":
			_, _ = io.WriteString(w, `{"id":"s-sum","title":"Sum"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/session/s-sum/message":
			mu.Lock()
			rm := returnMessages
			mu.Unlock()
			if rm {
				_, _ = io.WriteString(w, `[{"info":{"id":"m1","sessionID":"s-sum","role":"assistant","providerID":"anthropic","modelID":"claude-sonnet-4-6"},"parts":[]}]`)
			} else {
				_, _ = io.WriteString(w, `[]`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/config/providers":
			_, _ = io.WriteString(w, `{"default":{"openai":"gpt-5.4"},"providers":[{"id":"openai","models":{"gpt-5.4":{"id":"gpt-5.4","name":"GPT 5.4"}}}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/session/s-sum/summarize":
			var req opencodeSummarizeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.ProviderID == "" || req.ModelID == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"name":"ModelNotFoundError"}`)
				return
			}
			mu.Lock()
			gotSummaries = append(gotSummaries, req)
			mu.Unlock()
			_, _ = io.WriteString(w, `true`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(stopSSE)
		srv.Close()
	})

	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{ID: "ot_oc_sum", Kind: "driven", Agent: "opencode", NativeID: "s-sum", Cwd: e.cwd, Status: "idle", CreatedAt: now, UpdatedAt: now}
	if err := e.m.insertThread(th); err != nil {
		t.Fatal(err)
	}
	drv, err := e.m.OpencodeDriver(th.ID)
	if err != nil {
		t.Fatalf("OpencodeDriver: %v", err)
	}
	drv.mu.Lock()
	drv.externalURL = srv.URL
	drv.sessionID = "s-sum"
	drv.mu.Unlock()
	t.Cleanup(func() { drv.close() })

	if err := drv.Summarize(context.Background(), "", "", false); err != nil {
		t.Fatalf("Summarize from last message failed: %v", err)
	}
	mu.Lock()
	returnMessages = false
	mu.Unlock()
	if err := drv.Summarize(context.Background(), "", "", false); err != nil {
		t.Fatalf("Summarize from /config/providers failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotSummaries) != 2 {
		t.Fatalf("expected 2 summarize calls, got %d", len(gotSummaries))
	}
	if gotSummaries[0].ProviderID != "anthropic" || gotSummaries[0].ModelID != "claude-sonnet-4-6" {
		t.Fatalf("first summarize resolved wrong model: %+v", gotSummaries[0])
	}
	if gotSummaries[1].ProviderID != "openai" || gotSummaries[1].ModelID != "gpt-5.4" {
		t.Fatalf("second summarize resolved wrong model: %+v", gotSummaries[1])
	}
}

func TestWave5P0FixesCursorACP(t *testing.T) {
	// P0 Fix 6: applySetConfigResponse updates d.configOptions and acpModelConfigOptions exposes model_config options.
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{ID: "ot_acp_w5", Kind: "driven", Agent: "cursor", Cwd: e.cwd, Status: "idle", CreatedAt: now, UpdatedAt: now}
	if err := e.m.insertThread(th); err != nil {
		t.Fatal(err)
	}
	d := newACPDriver(orchBase{m: e.m, id: th.ID}, th)
	rawResp := json.RawMessage(`{"configOptions":[
		{"id":"model","category":"model","currentValue":"gemini-4-neon-high","options":[{"value":"gemini-4-neon-high","name":"Gemini 4 Neon High"}]},
		{"id":"effort","category":"thought_level","currentValue":"high","options":[{"value":"low"},{"value":"high"}]},
		{"id":"context","category":"model_config","currentValue":"1m","options":[{"value":"200k"},{"value":"1m"}]},
		{"id":"fast","category":"model_config","currentValue":"off","options":[{"value":"off"},{"value":"on"}]},
		{"id":"maxMode","category":"model_config","currentValue":"true","options":[{"value":"false"},{"value":"true"}]}
	]}`)
	d.applySetConfigResponse(rawResp, "model", "model", "gemini-4-neon-high")

	opts := d.acpModelConfigOptions()
	if len(opts) != 4 {
		t.Fatalf("acpModelConfigOptions len=%d, want 4 (effort + context + fast + maxMode): %+v", len(opts), opts)
	}
	byID := map[string]string{}
	for _, opt := range opts {
		byID[opt.ID] = opt.CurrentValue
	}
	if byID["context"] != "1m" || byID["fast"] != "off" || byID["maxMode"] != "true" {
		t.Fatalf("config values not updated under lock: %+v", byID)
	}

	// P0 Fix 7a: cursor/task is strictly non-blocking telemetry and accepts immediately.
	var taskReply bytes.Buffer
	taskConn := &codexConn{stdin: &nopWriteCloser{&taskReply}, rpc2: true}
	d.handleTask(taskConn, json.RawMessage(`42`), json.RawMessage(`{"description":"explore repo","prompt":"scan files"}`))
	if !strings.Contains(taskReply.String(), `"id":42`) || !strings.Contains(taskReply.String(), `"outcome":"accepted"`) {
		t.Fatalf("cursor/task did not respond immediately with accepted: %s", taskReply.String())
	}

	// P0 Fix 7b: cursor/create_plan preserves phases & isProject and echoes planUri when accepted.
	var planReply bytes.Buffer
	planConn := &codexConn{stdin: &nopWriteCloser{&planReply}, rpc2: true}
	d.mu.Lock()
	d.runID = "or_plan_test"
	d.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.handleCreatePlan(planConn, json.RawMessage(`99`), json.RawMessage(`{
			"name":"Ship Wave 5",
			"overview":"Full integration",
			"plan":"# Plan body",
			"planUri":"file:///tmp/plan.md",
			"isProject":true,
			"phases":[{"name":"Phase 1","todos":[{"content":"Wire endpoints","status":"pending"}]}]
		}`))
	}()

	var appReq *Approval
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, a := range e.m.approvals.list()["pending"].([]*Approval) {
			if a.ToolName == "ExitPlanMode" {
				appReq = a
				break
			}
		}
		if appReq != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if appReq == nil {
		t.Fatal("handleCreatePlan did not register ExitPlanMode approval")
	}
	if appReq.Input["isProject"] != true || appReq.Input["planUri"] != "file:///tmp/plan.md" {
		t.Fatalf("plan approval missing isProject or planUri: %+v", appReq.Input)
	}
	phases, ok := appReq.Input["phases"].([]map[string]any)
	if !ok || len(phases) != 1 {
		t.Fatalf("plan approval missing phases: %+v", appReq.Input)
	}
	if _, _, err := e.m.approvals.decide(appReq.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide allow: %v", err)
	}
	<-done
	if !strings.Contains(planReply.String(), `"planUri":"file:///tmp/plan.md"`) || !strings.Contains(planReply.String(), `"outcome":"accepted"`) {
		t.Fatalf("cursor/create_plan accept did not return planUri: %s", planReply.String())
	}
}

type nopWriteCloser struct{ *bytes.Buffer }

func (n *nopWriteCloser) Close() error { return nil }

// TestHelperWave5FakePiHandled simulates pi --mode rpc returning disposition:"handled" with no agent_end.
func TestHelperWave5FakePiHandled(t *testing.T) {
	if os.Getenv("ORCH_FAKE_PI_HANDLED") != "1" {
		t.Skip("helper process")
	}
	out := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var c struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		_ = json.Unmarshal(sc.Bytes(), &c)
		switch c.Type {
		case "get_state":
			_ = out.Encode(map[string]any{"type": "response", "id": c.ID, "command": "get_state", "success": true, "data": map[string]any{
				"sessionFile": filepath.Join(os.Getenv("ORCH_FAKE_DIR"), "s-h.jsonl"), "sessionId": "s-h", "isStreaming": false,
			}})
		case "prompt":
			// Handled slash command returns disposition:"handled" and emits NO agent_end.
			_ = out.Encode(map[string]any{"type": "response", "id": c.ID, "command": "prompt", "success": true, "data": map[string]any{
				"disposition": "handled",
			}})
		}
	}
	os.Exit(0)
}

func TestWave5P0FixesPi(t *testing.T) {
	// P0 Fix 5: pi.registerMcpServer must appear strictly AFTER the driven early-return guard in piExtensionTemplate.
	idxDriven := strings.Index(piExtensionTemplate, `if (process.env.AGENT_MONITOR_DRIVEN === "1"`)
	idxRet := -1
	if idxDriven >= 0 {
		if rel := strings.Index(piExtensionTemplate[idxDriven:], "return;"); rel >= 0 {
			idxRet = idxDriven + rel
		}
	}
	idxMcp := strings.Index(piExtensionTemplate, `pi.registerMcpServer("agent-monitor"`)
	if idxDriven < 0 || idxRet < 0 || idxMcp < 0 || idxMcp < idxRet {
		t.Fatalf("pi_ext.go guard broken: idxDriven=%d idxRet=%d idxMcp=%d (registerMcpServer must be after driven return)", idxDriven, idxRet, idxMcp)
	}

	// P0 Fix 3: prompt with disposition:"handled" finalizes turn cleanly immediately (no hang).
	e := newOrchEnv(t)
	reg := []acpAgent{{ID: "pi", Name: "Fake Pi Handled", Command: os.Args[0], Args: []string{"--mode", "rpc"}}}
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(filepath.Join(e.dir, "acp-agents.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	e.m.acpCommand = func(a acpAgent, th *OThread) (*exec.Cmd, error) {
		cmd := exec.Command(a.Command, "-test.run=^TestHelperWave5FakePiHandled$")
		cmd.Env = append(os.Environ(), "ORCH_FAKE_PI_HANDLED=1", "ORCH_FAKE_DIR="+e.dir)
		return cmd, nil
	}
	e.m.agents.version = func(string) string { return "0.73.1" }
	e.m.agents.listModels = func(string, string) []any { return nil }

	th, err := e.m.CreateThread(orchCreate{Agent: "pi", Cwd: e.cwd, Prompt: "/help"})
	if err != nil {
		t.Fatalf("Create pi handled: %v", err)
	}
	run := e.waitRunEnd()
	if field(run, "run", "status") != "completed" {
		t.Fatalf("expected completed on disposition=handled, got %v (thread=%s)", run, th.ID)
	}

	// P0 Fix 4: auto_retry_end with success:false and empty finalError must finalize as failed;
	// parentToolCallId, bash_execution_update, extension_error, and compaction_end.willRetry are handled.
	d, err := e.m.PiDriver(th.ID)
	if err != nil {
		t.Fatalf("PiDriver: %v", err)
	}
	runID := orchID("or_")
	if err := d.beginRun(runID, "retry test", nil); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.runID = runID
	d.items = map[string]*OItem{}
	d.mu.Unlock()

	// Nested tool call with parentToolCallId.
	d.onLine(nil, []byte(`{"type":"tool_execution_start","toolCallId":"child-1","parentToolCallId":"parent-1","toolName":"bash","args":{"command":"echo hi"}}`))
	d.mu.Lock()
	it := d.items["child-1"]
	d.mu.Unlock()
	if it == nil || it.ParentID != runID+".t.parent-1" {
		t.Fatalf("nested tool_execution_start missed parentToolCallId: %+v", it)
	}

	// Streaming bash_execution_update accumulates output.
	d.onLine(nil, []byte(`{"type":"bash_execution_update","output":"line1\n"}`))
	d.mu.Lock()
	buf := d.bashBuf.String()
	d.mu.Unlock()
	if buf != "line1\n" {
		t.Fatalf("bash_execution_update not captured: %q", buf)
	}

	// compaction_end with willRetry stops settle timer without finalizing.
	d.onLine(nil, []byte(`{"type":"compaction_end","aborted":false,"willRetry":true}`))
	d.mu.Lock()
	stillRunning := d.runID == runID
	d.mu.Unlock()
	if !stillRunning {
		t.Fatal("compaction_end.willRetry unexpectedly finalized active run")
	}

	// extension_error does not crash and emits event cleanly.
	d.onLine(nil, []byte(`{"type":"extension_error","extensionPath":"/tmp/ext.ts","event":"tool_call","error":"boom"}`))

	// auto_retry_end with success:false and empty finalError MUST finalize as failed!
	d.onLine(nil, []byte(`{"type":"auto_retry_end","success":false,"attempt":3,"finalError":""}`))
	run2 := e.waitRunEnd()
	if field(run2, "run", "status") != "failed" {
		t.Fatalf("auto_retry_end success=false with empty finalError did not fail run: %v", run2)
	}
}

// ── Track 5: Wave 5 aggregate and per-session capabilities + persist discovery ──

func TestWave5CapabilitiesEndpoints(t *testing.T) {
	persistDir := claudeUDSTestShortDir(t)
	sock := filepath.Join(persistDir, "persist.sock")
	claudeUDSTestStartServer(t, sock, func(c net.Conn) {})
	setWave5PathsForTest(t, "", "", "", "", "", persistDir)

	prevPersistFn := wave5ListPersistTmuxFn
	wave5ListPersistTmuxFn = func(s string) ([]CursorPersistSession, error) {
		return []CursorPersistSession{{
			SocketPath:    s,
			SessionName:   "cur-1",
			ChatID:        "chat-abc",
			WorkspaceHash: "ws-xyz",
			PaneID:        "%12",
			Attached:      true,
		}}, nil
	}
	t.Cleanup(func() { wave5ListPersistTmuxFn = prevPersistFn })

	mux := http.NewServeMux()
	registerWave5Routes(mux)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/wave5/capabilities", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/wave5/capabilities status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`"claude"`, `"codex"`, `"cursor"`, `"opencode"`, `"pi"`, `"chat-abc"`, `"ws-xyz"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("/api/wave5/capabilities missing %s in %s", want, body)
		}
	}
}

func TestWave5SecurityAuthAndBioReviewFixes(t *testing.T) {
	// Finding 1: shell/bash path variants must require LevelAdmin.
	for _, tc := range []struct {
		method, path string
		want         Level
	}{
		{"POST", "/api/opencode/session/ot_1/shell", LevelAdmin},
		{"POST", "/api/opencode/session/ot_1/shell/", LevelAdmin},
		{"POST", "/api/opencode/session/ot_1/shell/extra", LevelAdmin},
		{"POST", "/api/pi/session/ot_1/bash", LevelAdmin},
		{"POST", "/api/pi/session/ot_1/bash/", LevelAdmin},
		{"POST", "/api/pi/session/ot_1/bash/extra", LevelAdmin},
		// Finding 3: content-bearing status routes require LevelControl, metadata stays LevelView.
		{"GET", "/api/codex-hooks/status", LevelControl},
		{"GET", "/api/codex-hooks/pending", LevelControl},
		{"GET", "/api/codex-bridge/status", LevelControl},
		{"GET", "/api/cursor-daemon/interactions", LevelControl},
		{"GET", "/api/cursor-daemon/queue", LevelControl},
		{"GET", "/api/cursor-daemon/status", LevelView},
		{"GET", "/api/cursor-daemon/sessions", LevelView},
		{"GET", "/api/wave5/capabilities", LevelView},
	} {
		if got := routeLevel(tc.method, tc.path); got != tc.want {
			t.Errorf("routeLevel(%s %s) = %s, want %s", tc.method, tc.path, got, tc.want)
		}
	}

	// Finding 1 (handler defense-in-depth): trailing slashes, extra segments, and uppercase BASH are rejected.
	mux := http.NewServeMux()
	registerWave5Routes(mux)
	for _, p := range []string{
		"/api/opencode/session/ot_1/shell/",
		"/api/opencode/session/ot_1/shell/extra",
		"/api/pi/session/ot_1/bash/",
		"/api/pi/session/ot_1/bash/extra",
	} {
		req := withCaller(httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{"command":"id"}`)), caller{level: LevelControl})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s got %d, want 400 (body=%s)", p, rec.Code, rec.Body.String())
		}
	}
	reqUpper := withCaller(httptest.NewRequest(http.MethodPost, "/api/pi/session/ot_1/BASH", strings.NewReader(`{"command":"id"}`)), caller{level: LevelControl})
	recUpper := httptest.NewRecorder()
	mux.ServeHTTP(recUpper, reqUpper)
	if recUpper.Code == http.StatusOK {
		t.Fatalf("POST /api/pi/session/ot_1/BASH unexpectedly succeeded: %s", recUpper.Body.String())
	}

	// Finding 2: Wave 5 approval and raw bridge RPC routes require biometric confirmation, plain denies pass.
	bioCases := []struct {
		name      string
		path      string
		body      string
		wantBio   bool
		wantPlain bool
	}{
		{"codex-hooks allow", "/api/codex-hooks/resolve", `{"id":"p1","allow":true}`, true, false},
		{"codex-hooks deny", "/api/codex-hooks/resolve", `{"id":"p1","allow":false}`, true, true},
		{"bridge approval allow", "/api/codex-bridge/action", `{"action":"resolve_approval","requestId":1,"allow":true}`, true, false},
		{"bridge approval decline", "/api/codex-bridge/action", `{"action":"resolve_approval","requestId":1,"decision":"decline"}`, true, true},
		{"bridge raw rpc", "/api/codex-bridge/action", `{"action":"rpc","method":"thread/start"}`, true, false},
		{"bridge bad json", "/api/codex-bridge/action", `{bad`, true, false},
		{"cursor respond allow", "/api/cursor-daemon/respond", `{"sessionId":"s1","interactionId":"i1","kind":"exec_approval","approved":true}`, true, false},
		{"cursor respond deny", "/api/cursor-daemon/respond", `{"sessionId":"s1","interactionId":"i1","kind":"exec_approval","approved":false}`, true, true},
		{"cursor respond raw", "/api/cursor-daemon/respond", `{"sessionId":"s1","interactionId":"i1","response":{"id":1}}`, true, false},
		{"cursor queue shell edit", "/api/cursor-daemon/queue", `{"action":"edit","sessionId":"s1","turnId":"t1","command":"id"}`, true, false},
	}
	for _, tc := range bioCases {
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		needs, _, _ := bioPolicy(r, LevelControl)
		if needs != tc.wantBio {
			t.Errorf("%s: bioPolicy=%v, want %v", tc.name, needs, tc.wantBio)
		}
		pd := plainDeny(r)
		if pd != tc.wantPlain {
			t.Errorf("%s: plainDeny=%v, want %v", tc.name, pd, tc.wantPlain)
		}
	}

	// Finding 4: tryClaudeUDSSend must never redirect an explicit session ID to a different session via tmux fallback.
	sessDir := claudeUDSTestShortDir(t)
	setWave5PathsForTest(t, sessDir, "", "", "", "", "")
	var hitOther int
	var hitMu sync.Mutex
	sockB := filepath.Join(sessDir, "77702.sock")
	keyB := filepath.Join(sessDir, "77702.key")
	if err := os.WriteFile(keyB, []byte("secret-b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "77702.json"), []byte(fmt.Sprintf(`{"pid":%d,"sessionId":"sess-b","cwd":"/tmp","startedAt":1,"tmux":"%%77"}`, os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeUDSTestStartServer(t, sockB, func(c net.Conn) {
		hitMu.Lock()
		hitOther++
		hitMu.Unlock()
		_, _ = io.WriteString(c, `{"accepted":true}`+"\n")
	})
	if ok, _, _ := tryClaudeUDSSend(context.Background(), "claude:sess-a", "%77", "wrong target"); ok {
		t.Fatal("tryClaudeUDSSend redirected explicit sess-a to sess-b via tmux fallback")
	}
	hitMu.Lock()
	if hitOther != 0 {
		t.Fatalf("sess-b socket received %d unexpected messages", hitOther)
	}
	hitMu.Unlock()

	// Finding 5: bridge steer with empty threadId resolves thread from status before enforcing read-only gate.
	bridgeDir := claudeUDSTestShortDir(t)
	setWave5PathsForTest(t, "", "", "", "", bridgeDir, "")
	bridgeSock := filepath.Join(bridgeDir, fmt.Sprintf("%d.sock", os.Getpid()))
	bridgeMeta := filepath.Join(bridgeDir, fmt.Sprintf("%d.json", os.Getpid()))
	if err := os.WriteFile(bridgeMeta, []byte(fmt.Sprintf(`{"pid":%d,"socketPath":%q,"startedAt":1}`, os.Getpid(), bridgeSock)), 0o600); err != nil {
		t.Fatal(err)
	}
	var steerCalls int
	var steerMu sync.Mutex
	claudeUDSTestStartServer(t, bridgeSock, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var creq CodexBridgeControlRequest
		_ = json.Unmarshal(bytes.TrimSpace(line), &creq)
		if creq.Action == "status" {
			_ = codexBridgeWriteJSONLine(c, CodexBridgeControlResponse{
				OK:     true,
				Status: &CodexBridgeStatus{ThreadID: "thr-ro-1", ActiveTurnID: "turn-ro-1"},
			})
			return
		}
		steerMu.Lock()
		steerCalls++
		steerMu.Unlock()
		_ = codexBridgeWriteJSONLine(c, CodexBridgeControlResponse{OK: true, Result: json.RawMessage(`{}`)})
	})

	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	roTh := &OThread{
		ID: "ot_bridge_ro", Kind: "driven", Agent: "codex", NativeID: "thr-ro-1",
		Cwd: e.cwd, Workspace: "read-only", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(roTh); err != nil {
		t.Fatal(err)
	}
	e.m.setNative(roTh.ID, roTh.NativeID)
	prevOrch := orchMgr
	orchMgr = e.m
	t.Cleanup(func() { orchMgr = prevOrch })

	recSteer := httptest.NewRecorder()
	mux.ServeHTTP(recSteer, httptest.NewRequest(http.MethodPost, "/api/codex-bridge/action",
		strings.NewReader(fmt.Sprintf(`{"action":"steer","socketPath":%q,"text":"blocked"}`, bridgeSock))))
	if recSteer.Code != http.StatusForbidden {
		t.Fatalf("bridge steer on read-only thread via empty threadId got %d, want 403 (body=%s)", recSteer.Code, recSteer.Body.String())
	}
	steerMu.Lock()
	if steerCalls != 0 {
		t.Fatalf("bridge steer forwarded %d RPCs despite read-only thread", steerCalls)
	}
	steerMu.Unlock()
}

func TestWave5CursorHookDecodeErrorNeverEmitsAsk(t *testing.T) {
	as := newApprovalStore(t.TempDir())
	as.settings.HoldSeconds = 1
	for _, payload := range []string{
		`{"hook_event_name":"preToolUse","tool_name":123}`,
		`{"hook_event_name":"beforeReadFile","workspace_roots":"not-a-slice"}`,
	} {
		rec := httptest.NewRecorder()
		as.handleHook(hookCursor, rec, httptest.NewRequest(http.MethodPost, "/api/approvals/hook/cursor", strings.NewReader(payload)))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response for %s: %v (raw=%s)", payload, err, rec.Body.String())
		}
		if out["permission"] == "ask" || out["decision"] == "ask" {
			t.Fatalf("decode error for %s emitted forbidden ask: %v", payload, out)
		}
		if out["permission"] != "allow" || out["decision"] != "allow" {
			t.Fatalf("decode error for %s expected allow, got %v", payload, out)
		}
	}
}

func TestWave5OpencodeSummarizePartialModelConsistency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/session/s1/message":
			_, _ = io.WriteString(w, `[{"info":{"id":"m1","sessionID":"s1","role":"assistant","providerID":"anthropic","modelID":"claude-sonnet-4-6"},"parts":[]}]`)
		case "/config/providers":
			_, _ = io.WriteString(w, `{"default":{"anthropic":"claude-sonnet-4-6","openai":"gpt-5.4"},"providers":[{"id":"anthropic","models":{"claude-sonnet-4-6":{"id":"claude-sonnet-4-6"}}},{"id":"openai","models":{"gpt-5.4":{"id":"gpt-5.4"}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cl := newOpencodeHTTPClient(srv.URL, srv.Client())
	p, m, err := resolveOpencodeSummarizeModel(context.Background(), cl, "s1", "anthropic/claude-sonnet-4-6", "openai", "")
	if err != nil || p != "openai" || m != "gpt-5.4" {
		t.Fatalf("partial providerID=openai resolved (%q, %q, %v), want (openai, gpt-5.4, nil)", p, m, err)
	}
	p, m, err = resolveOpencodeSummarizeModel(context.Background(), cl, "s1", "anthropic/claude-sonnet-4-6", "", "gpt-5.4")
	if err != nil || p != "openai" || m != "gpt-5.4" {
		t.Fatalf("partial modelID=gpt-5.4 resolved (%q, %q, %v), want (openai, gpt-5.4, nil)", p, m, err)
	}
	if p, m, err := resolveOpencodeSummarizeModel(context.Background(), cl, "s1", "anthropic/claude-sonnet-4-6", "nonexistent", ""); err == nil {
		t.Fatalf("unknown partial provider unexpectedly resolved (%q, %q)", p, m)
	}
}
