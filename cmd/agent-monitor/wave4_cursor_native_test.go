package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func wave4ShortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func deadTestPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		return 999999
	}
	return cmd.Process.Pid
}

type mockBridgeSendCall struct {
	ThreadID string
	Text     string
	Force    bool
}

func startMockDesktopBridge(t *testing.T, sockPath, token string, threads []cursorBridgeThread, sendHandler func(req mockBridgeSendCall) (int, map[string]any)) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			var req struct {
				Type     string `json:"type"`
				ThreadID string `json:"threadId"`
				Text     string `json:"text"`
				Force    bool   `json:"force"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Type {
			case "listThreads":
				_ = json.NewEncoder(w).Encode(map[string]any{"threads": threads})
			case "sendMessage":
				code, resp := sendHandler(mockBridgeSendCall{ThreadID: req.ThreadID, Text: req.Text, Force: req.Force})
				if code == 0 {
					code = http.StatusOK
				}
				w.WriteHeader(code)
				_ = json.NewEncoder(w).Encode(resp)
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
}

func writeBridgeDescriptor(t *testing.T, dir, name string, desc map[string]any) string {
	t.Helper()
	b, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWave4DesktopBridgeClientAndDiscovery(t *testing.T) {
	bridgeDir := wave4ShortTempDir(t, "am-bdir-")
	sockDir := wave4ShortTempDir(t, "am-bsk-")
	t.Setenv("CURSOR_DESKTOP_BRIDGE_DIR", bridgeDir)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())

	const tok = "test-token-0123456789abcdef"
	liveSock := filepath.Join(sockDir, "live.sock")
	staleSock := filepath.Join(sockDir, "stale.sock")

	var mu sync.Mutex
	var calls []mockBridgeSendCall
	startMockDesktopBridge(t, liveSock, tok, []cursorBridgeThread{
		{ID: "thr-1", Title: "Refactor auth", Source: "local", Status: "idle", LastUpdatedAt: 1700000001000, WindowID: 2},
		{ID: "thr-2", Title: "Build fixes", Source: "local", Status: "running", LastUpdatedAt: 1700000002000, WindowID: 3},
	}, func(req mockBridgeSendCall) (int, map[string]any) {
		mu.Lock()
		calls = append(calls, req)
		mu.Unlock()
		switch req.ThreadID {
		case "thr-1":
			status := "submitted"
			if !req.Force && req.Text == "queued msg" {
				status = "queued"
			}
			return http.StatusOK, map[string]any{
				"status":      status,
				"threadId":    req.ThreadID,
				"windowId":    2,
				"threadTitle": "Refactor auth",
			}
		case "thr-blocked":
			return http.StatusOK, map[string]any{
				"status": "not-sendable",
				"reason": "composer is archived",
			}
		default:
			return http.StatusOK, map[string]any{"status": "unknown-thread"}
		}
	})
	startMockDesktopBridge(t, staleSock, tok, nil, func(mockBridgeSendCall) (int, map[string]any) {
		return http.StatusOK, map[string]any{"status": "unknown-thread"}
	})

	// Live Grok Build descriptor plus stale dead-PID and invalid descriptors.
	writeBridgeDescriptor(t, bridgeDir, "live.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           tok,
		"appName":         "Grok Build",
		"appVersion":      "3.34.23",
		"createdAt":       200,
	})
	writeBridgeDescriptor(t, bridgeDir, "dead-pid.json", map[string]any{
		"protocolVersion": 1,
		"pid":             deadTestPID(t),
		"socketPath":      staleSock,
		"token":           tok,
		"appName":         "Cursor",
		"createdAt":       300,
	})
	writeBridgeDescriptor(t, bridgeDir, "bad-proto.json", map[string]any{
		"protocolVersion": 2,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           tok,
		"appName":         "Cursor",
		"createdAt":       400,
	})
	writeBridgeDescriptor(t, bridgeDir, "empty-token.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           "",
		"appName":         "Cursor",
		"createdAt":       500,
	})

	descs := cursorDesktopBridgeDescriptors()
	if len(descs) != 1 || descs[0].AppName != "Grok Build" || !cursorOfficialBridge() {
		t.Fatalf("expected 1 live Grok Build descriptor, got %+v", descs)
	}

	ctx := context.Background()
	threads, err := cursorDesktopBridgeListThreads(ctx)
	if err != nil || len(threads) != 2 || threads[0].ID != "thr-1" || threads[1].WindowID != 3 {
		t.Fatalf("listThreads mismatch: err=%v threads=%+v", err, threads)
	}

	// Send with force=false (idle/queue) and force=true (steer) through cursorSendWithMode.
	if st, code, err := cursorSendWithMode("thr-1", "normal msg", ""); err != nil || code != http.StatusOK || st != "sent" {
		t.Fatalf("idle send failed: st=%q code=%d err=%v", st, code, err)
	}
	if st, code, err := cursorSendWithMode("thr-1", "queued msg", "queue"); err != nil || code != http.StatusOK || st != "queued" {
		t.Fatalf("queue send failed: st=%q code=%d err=%v", st, code, err)
	}
	if st, code, err := cursorSendWithMode("thr-1", "steer msg", "steer"); err != nil || code != http.StatusOK || st != "sent" {
		t.Fatalf("steer send failed: st=%q code=%d err=%v", st, code, err)
	}
	mu.Lock()
	gotCalls := append([]mockBridgeSendCall(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 3 || gotCalls[0].Force || gotCalls[1].Force || !gotCalls[2].Force {
		t.Fatalf("unexpected force flags: %+v", gotCalls)
	}

	// Direct handling of not-sendable and unknown-thread.
	if res, err := cursorDesktopBridgeSend(ctx, "thr-blocked", "hi", false); err != nil || res.Status != "not-sendable" || res.Reason != "composer is archived" {
		t.Fatalf("not-sendable mismatch: res=%+v err=%v", res, err)
	}
	if res, err := cursorDesktopBridgeSend(ctx, "thr-missing", "hi", false); err != nil || res.Status != "unknown-thread" {
		t.Fatalf("unknown-thread mismatch: res=%+v err=%v", res, err)
	}

	// Fallback to stop-hook hold when bridge returns unknown-thread.
	oldAway := cursorAway
	cursorAway = func(string) bool { return true }
	t.Cleanup(func() { cursorAway = oldAway })
	done := make(chan map[string]any, 1)
	go func() {
		rec := httptest.NewRecorder()
		handleCursorStop(rec, httptest.NewRequest("POST", "/api/approvals/hook/cursor-stop", strings.NewReader(`{"conversation_id":"thr-fallback","status":"completed"}`)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		done <- out
	}()
	for i := 0; i < 100 && !cursorChatState("thr-fallback")["listening"].(bool); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if st, code, err := cursorSendWithMode("thr-fallback", "via hold", ""); err != nil || code != http.StatusOK || st != "sent" {
		t.Fatalf("fallback to stop-hook hold failed: st=%q code=%d err=%v", st, code, err)
	}
	select {
	case out := <-done:
		if out["followup_message"] != "via hold" {
			t.Fatalf("stop-hook hold followup mismatch: %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stop-hook hold fallback")
	}

	// Wrong bearer token must fail with 401.
	badDir := wave4ShortTempDir(t, "am-bauth-")
	t.Setenv("CURSOR_DESKTOP_BRIDGE_DIR", badDir)
	writeBridgeDescriptor(t, badDir, "wrong-token.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           "wrong-token-value",
		"appName":         "Cursor",
	})
	if _, err := cursorDesktopBridgeListThreads(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 unauthorized error, got %v", err)
	}
}

func TestWave4AgentHostDaemonSocketAndConnectRPC(t *testing.T) {
	home := wave4ShortTempDir(t, "am-ah-")
	t.Setenv("HOME", home)

	// Stale dead-PID socket in .grok/agent-host-daemon should be skipped in favor of live .molten-glass socket.
	staleDir := filepath.Join(home, ".grok", "agent-host-daemon")
	liveDir := filepath.Join(home, ".molten-glass")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleLn, err := net.Listen("unix", filepath.Join(staleDir, "daemon.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = staleLn.Close() })
	staleMeta, _ := json.Marshal(map[string]any{"pid": deadTestPID(t)})
	_ = os.WriteFile(filepath.Join(staleDir, "daemon.json"), staleMeta, 0o600)

	liveSock := filepath.Join(liveDir, "daemon.sock")
	liveLn, err := net.Listen("unix", liveSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Connect-Protocol-Version") != "1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/agent.v1.AgentHostService/GetDaemonInfo":
				_ = json.NewEncoder(w).Encode(map[string]any{"version": "3.34.23", "pid": os.Getpid()})
			case "/agent.v1.AgentHostService/ListSessions":
				_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{map[string]any{"sessionId": "ah-1"}}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	}
	go func() { _ = srv.Serve(liveLn) }()
	t.Cleanup(func() { _ = srv.Close(); _ = liveLn.Close() })
	liveMeta, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "socket": liveSock})
	_ = os.WriteFile(filepath.Join(liveDir, "daemon.json"), liveMeta, 0o600)

	info, ok := cursorAgentHostDaemonSocket()
	if !ok || info.SocketPath != liveSock || info.PID != os.Getpid() {
		t.Fatalf("unexpected agent-host-daemon probe: ok=%v info=%+v", ok, info)
	}
	dinfo, err := cursorAgentHostGetDaemonInfo(context.Background(), "")
	if err != nil || dinfo["version"] != "3.34.23" {
		t.Fatalf("GetDaemonInfo mismatch: err=%v out=%+v", err, dinfo)
	}
	ls, err := cursorAgentHostListSessions(context.Background(), "")
	if err != nil {
		t.Fatalf("ListSessions failed: %v", err)
	}
	if sess, _ := ls["sessions"].([]any); len(sess) != 1 {
		t.Fatalf("ListSessions mismatch: %+v", ls)
	}
}

func TestWave4CursorAgentMatchesFiltersHelperSubcommands(t *testing.T) {
	cases := map[string]bool{
		"cursor-agent": true,
		"/usr/local/bin/cursor-agent --resume abc123":            true,
		"/usr/local/bin/cursor-agent --model dev":                true,
		"/usr/local/bin/cursor-agent -p cloud fix the tests":     true,
		"/usr/local/bin/cursor-agent persist":                    false,
		"/usr/local/bin/cursor-agent persist --dir /tmp/state":   false,
		"/usr/local/bin/cursor-agent cloud":                      false,
		"/usr/local/bin/cursor-agent cloud ls":                   false,
		"/usr/local/bin/cursor-agent automations run nightly":    false,
		"/usr/local/bin/cursor-agent env list":                   false,
		"/usr/local/bin/cursor-agent plugin install foo":         false,
		"/usr/local/bin/cursor-agent team status":                false,
		"/usr/local/bin/cursor-agent bedrock check":              false,
		"/usr/local/bin/cursor-agent worker --port 9000":         false,
		"/usr/local/bin/cursor-agent sandbox exec ls":            false,
		"/usr/local/bin/cursor-agent repo sync":                  false,
		"/usr/local/bin/cursor-agent local-worker start":         false,
		"/usr/local/bin/cursor-agent dev":                        false,
		"/Applications/Grok Build.app/Contents/bin/cursor-agent": false,
	}
	for cmd, want := range cases {
		if got := cursorAgentMatches(cmd); got != want {
			t.Errorf("cursorAgentMatches(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestWave4CursorZeroFocusHooksAndSubagentFollowup(t *testing.T) {
	prevStore := store
	t.Cleanup(func() {
		store = prevStore
		cursorContextCache.Lock()
		delete(cursorContextCache.m, "w4-hook-1")
		cursorContextCache.Unlock()
		cursorLiveActivity.Lock()
		delete(cursorLiveActivity.m, "w4-hook-1")
		cursorLiveActivity.Unlock()
	})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	store = NewStore()
	e := newApprovalEnv(t)

	postEvent := func(body map[string]any) map[string]any {
		t.Helper()
		code, out := e.post("/api/approvals/hook/cursor-event", body)
		if code != http.StatusOK {
			t.Fatalf("cursor-event status=%d body=%s", code, out)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("bad json %q: %v", out, err)
		}
		return m
	}

	// Seed session as running.
	postEvent(map[string]any{"hook_event_name": "sessionStart", "conversation_id": "w4-hook-1", "cwd": "/repo"})

	// preCompact records exact context usage stats without altering session state.
	if resp := postEvent(map[string]any{
		"hook_event_name":       "preCompact",
		"conversation_id":       "w4-hook-1",
		"context_usage_percent": 82.5,
		"context_tokens":        165000,
		"context_window_size":   200000,
		"model":                 "claude-4-sonnet",
	}); len(resp) != 0 {
		t.Fatalf("preCompact must return {}, got %+v", resp)
	}
	cm := cursorDesktopComposerMeta("w4-hook-1")
	if !cm.HasContext || cm.ContextPct != 82.5 || cm.ContextUsed != 165000 || cm.ContextWindow != 200000 || cm.Model != "claude-4-sonnet" {
		t.Fatalf("preCompact composer meta mismatch: %+v", cm)
	}
	if sl, ok := lookupStatuslineSession("w4-hook-1"); !ok || sl.ContextUsedPct == nil || *sl.ContextUsedPct != 82.5 {
		t.Fatalf("preCompact statusline cache mismatch: ok=%v sl=%+v", ok, sl)
	}

	// postToolUse, postToolUseFailure, and afterFileEdit update live activity immediately.
	postEvent(map[string]any{
		"hook_event_name": "postToolUse",
		"conversation_id": "w4-hook-1",
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"path": "/repo/main.go"},
	})
	postEvent(map[string]any{
		"hook_event_name": "postToolUseFailure",
		"conversation_id": "w4-hook-1",
		"tool_name":       "Shell",
		"error":           "exit status 1",
	})
	postEvent(map[string]any{
		"hook_event_name": "afterFileEdit",
		"conversation_id": "w4-hook-1",
		"file_path":       "/repo/handler.go",
	})
	if act, ok := lookupCursorLiveActivity("w4-hook-1"); !ok || act.Event != "afterFileEdit" || act.FilePath != "/repo/handler.go" {
		t.Fatalf("afterFileEdit activity mismatch: ok=%v act=%+v", ok, act)
	}

	// afterAgentResponse captures assistant text and token counts.
	postEvent(map[string]any{
		"hook_event_name":   "afterAgentResponse",
		"conversation_id":   "w4-hook-1",
		"text":              "Applied fix and verified edge cases.",
		"model":             "claude-4-sonnet",
		"input_tokens":      1200,
		"output_tokens":     350,
		"cache_read_tokens": 500,
	})
	sess := store.Get(sid(ToolCursor, "w4-hook-1"))
	if sess == nil || sess.LastMessage != "Applied fix and verified edge cases." || sess.Tokens.Input != 1200 || sess.Tokens.Output != 350 {
		t.Fatalf("afterAgentResponse session mismatch: %+v", sess)
	}

	// subagentStop returns followup_message when queued for that subagent composerId, else {}.
	cursorTake("sub-comp-1")
	cursorQueue("sub-comp-1", "check the retry path too")
	subResp := postEvent(map[string]any{
		"hook_event_name": "subagentStop",
		"conversation_id": "w4-hook-1",
		"subagent_id":     "sub-comp-1",
		"parent_agent_id": "w4-hook-1",
		"status":          "completed",
	})
	if subResp["followup_message"] != "check the retry path too" {
		t.Fatalf("subagentStop followup mismatch: %+v", subResp)
	}
	subEmpty := postEvent(map[string]any{
		"hook_event_name": "subagentStop",
		"conversation_id": "w4-hook-1",
		"subagent_id":     "sub-comp-1",
		"parent_agent_id": "w4-hook-1",
		"status":          "completed",
	})
	if len(subEmpty) != 0 {
		t.Fatalf("subagentStop with empty queue expected {}, got %+v", subEmpty)
	}

	// Verify hook script and extension.js contracts.
	if b, err := os.ReadFile("../../bin/cursor-hook.sh"); err == nil {
		src := string(b)
		for _, want := range []string{"postToolUse", "postToolUseFailure", "afterFileEdit", "afterAgentResponse", "preCompact", "subagentStop", "followup_message"} {
			if !strings.Contains(src, want) {
				t.Fatalf("cursor-hook.sh lacks %q", want)
			}
		}
	}
	if b, err := os.ReadFile("../../cursor-ext/extension.js"); err == nil {
		src := string(b)
		for _, dead := range []string{"composer.sendChat", "composer.submitComposer", "workbench.action.chat.submit", "composer.submitChat"} {
			if strings.Contains(src, dead) {
				t.Fatalf("extension.js still contains dead command %q", dead)
			}
		}
		for _, want := range []string{
			"composer.approvePendingShellToolDecision",
			"composer.accept_diff",
			"composer.accept_diff_file",
			"composer.diff_summary",
			"composer.createComposer",
			"composer.newAgentChat",
			"getCommands(true)",
		} {
			if !strings.Contains(src, want) {
				t.Fatalf("extension.js lacks %q", want)
			}
		}
	}
}

func startAsyncMockACP(t *testing.T, r *io.PipeReader, conn *codexConn, onPrompt func(id int64, text string), onOther func(id int64, method string, params map[string]any)) {
	t.Helper()
	reply := func(id int64, res any) {
		raw, _ := json.Marshal(res)
		conn.pmu.Lock()
		ch := conn.pending[id]
		delete(conn.pending, id)
		conn.pmu.Unlock()
		if ch != nil {
			ch <- rpcMsg{Result: raw}
		}
	}
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			switch req.Method {
			case "session/prompt":
				text := ""
				if arr, ok := req.Params["prompt"].([]any); ok {
					for _, blk := range arr {
						if m, ok := blk.(map[string]any); ok {
							if s, _ := m["text"].(string); s != "" {
								text += s
							}
						}
					}
				}
				go onPrompt(req.ID, text)
			default:
				if onOther != nil {
					go onOther(req.ID, req.Method, req.Params)
				} else if req.ID > 0 {
					reply(req.ID, map[string]any{})
				}
			}
		}
	}()
}

func TestWave4ACPClientQueueVsSteerAndRPCs(t *testing.T) {
	t.Cleanup(clearCursorACPModelCache)
	clearCursorACPModelCache()

	newLiveCursorDriver := func(t *testing.T) (*orchEnv, *acpDriver, *codexConn, *io.PipeReader) {
		t.Helper()
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		thID := orchID("ot_")
		th := &OThread{
			ID: thID, Kind: "driven", Agent: "cursor", Title: "acp-wave4",
			Cwd: e.cwd, PermissionMode: "manual", Status: "idle", NativeID: "ses_w4",
			CreatedAt: now, UpdatedAt: now,
		}
		if err := e.store.write(func(tx *orchTx) error { return tx.putThread(th) }); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
		d := newACPDriver(orchBase{m: e.m, id: thID}, th)
		d.conn = conn
		d.sessionID = "ses_w4"
		d.canListSessions = true
		e.m.mu.Lock()
		e.m.drivers[thID] = d
		e.m.mu.Unlock()
		t.Cleanup(func() {
			close(conn.done)
			_ = w.Close()
			_ = r.Close()
		})
		return e, d, conn, r
	}

	replyConn := func(conn *codexConn, id int64, res any) {
		raw, _ := json.Marshal(res)
		conn.pmu.Lock()
		ch := conn.pending[id]
		delete(conn.pending, id)
		conn.pmu.Unlock()
		if ch != nil {
			ch <- rpcMsg{Result: raw}
		}
	}

	// 1) Test cursor/list_available_models, session/list, and parameterized cursorModels integration.
	t.Run("list_available_models and session/list", func(t *testing.T) {
		_, d, conn, r := newLiveCursorDriver(t)
		startAsyncMockACP(t, r, conn, func(id int64, _ string) {
			replyConn(conn, id, map[string]any{"stopReason": "end_turn"})
		}, func(id int64, method string, params map[string]any) {
			switch method {
			case "cursor/list_available_models":
				replyConn(conn, id, map[string]any{
					"models": []any{
						map[string]any{
							"value": "claude-4.5-sonnet",
							"name":  "Claude 4.5 Sonnet",
							"configOptions": []any{
								map[string]any{
									"id":           "effort",
									"name":         "Effort",
									"category":     "thought_level",
									"currentValue": "medium",
									"options": []any{
										map[string]any{"value": "low", "name": "Low"},
										map[string]any{"value": "medium", "name": "Medium"},
										map[string]any{"value": "high", "name": "High"},
									},
								},
								map[string]any{
									"id":           "context",
									"name":         "Context",
									"currentValue": "200k",
									"options": []any{
										map[string]any{"value": "200k", "name": "200K"},
										map[string]any{"value": "1m", "name": "1M"},
									},
								},
								map[string]any{
									"id":           "fast",
									"name":         "Fast",
									"currentValue": "false",
									"options": []any{
										map[string]any{"value": "false", "name": "Off"},
										map[string]any{"value": "true", "name": "On"},
									},
								},
							},
						},
					},
				})
			case "session/list":
				replyConn(conn, id, map[string]any{
					"sessions": []any{
						map[string]any{"sessionId": "ses_1", "cwd": params["cwd"], "title": "Fix bug", "updatedAt": "2026-12-16T00:00:00Z"},
					},
				})
			}
		})

		models, err := d.acpListAvailableModels(context.Background())
		if err != nil || len(models) != 1 || models[0].Value != "claude-4.5-sonnet" {
			t.Fatalf("acpListAvailableModels mismatch: err=%v models=%+v", err, models)
		}
		rows := cursorModels("/nonexistent/cursor-agent", filepath.Join(t.TempDir(), "missing.json"))
		if len(rows) != 1 {
			t.Fatalf("cursorModels expected 1 cached ACP model, got %+v", rows)
		}
		row := rows[0].(map[string]any)
		if eff, _ := row["efforts"].([]string); len(eff) != 3 {
			t.Fatalf("missing efforts parameter: %+v", row)
		}
		if ctxVals, _ := row["context"].([]string); len(ctxVals) != 2 {
			t.Fatalf("missing context parameter: %+v", row)
		}
		if fastVals, _ := row["fast"].([]string); len(fastVals) != 2 {
			t.Fatalf("missing fast parameter: %+v", row)
		}

		// Clearing ACP cache falls back cleanly to CLI cursor-agent models.
		clearCursorACPModelCache()
		cliDir := t.TempDir()
		cliBin := filepath.Join(cliDir, "cursor-agent")
		_ = os.WriteFile(cliBin, []byte("#!/bin/sh\necho 'cli-m1 - CLI Model One'\n"), 0o755)
		fb := cursorModels(cliBin, filepath.Join(cliDir, "missing.json"))
		if len(fb) != 1 || fb[0].(map[string]any)["id"] != "cli-m1" {
			t.Fatalf("CLI fallback mismatch: %+v", fb)
		}

		sessions, err := d.acpListSessions(context.Background(), "/work/proj")
		if err != nil || len(sessions) != 1 || sessions[0].SessionID != "ses_1" || sessions[0].Cwd != "/work/proj" {
			t.Fatalf("acpListSessions mismatch: err=%v sessions=%+v", err, sessions)
		}
	})

	// 2) Non-steer send while turn 1 runs queues client-side and auto-dispatches after turn 1 completes.
	t.Run("client-side queue dispatches after turn 1 completes", func(t *testing.T) {
		e, d, conn, r := newLiveCursorDriver(t)
		type promptEvt struct {
			id   int64
			text string
		}
		gotPrompt := make(chan promptEvt, 4)
		releaseTurn1 := make(chan struct{})
		startAsyncMockACP(t, r, conn, func(id int64, text string) {
			gotPrompt <- promptEvt{id: id, text: text}
			if text == "turn-1" {
				<-releaseTurn1
			}
			replyConn(conn, id, map[string]any{"stopReason": "end_turn"})
		}, nil)

		if mode, err := d.send("turn-1", nil); err != nil || mode != "turn" {
			t.Fatalf("turn-1 send: mode=%q err=%v", mode, err)
		}
		select {
		case p1 := <-gotPrompt:
			if p1.text != "turn-1" {
				t.Fatalf("first prompt = %q, want turn-1", p1.text)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn-1 session/prompt")
		}

		if mode, err := d.send("turn-2-queued", nil); err != nil || mode != "queued" {
			t.Fatalf("mid-turn non-steer send: mode=%q err=%v", mode, err)
		}
		if d.queuedCount() != 1 {
			t.Fatalf("queuedCount = %d, want 1", d.queuedCount())
		}
		select {
		case unexpected := <-gotPrompt:
			t.Fatalf("non-steer send dispatched immediately while turn 1 active: %+v", unexpected)
		case <-time.After(80 * time.Millisecond):
		}

		close(releaseTurn1)
		select {
		case p2 := <-gotPrompt:
			if p2.text != "turn-2-queued" {
				t.Fatalf("second prompt = %q, want turn-2-queued", p2.text)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("queued turn-2 did not auto-dispatch after turn-1 completed")
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			runs := e.runs(d.id)
			if len(runs) == 2 && runs[0].Status == "completed" && runs[1].Status == "completed" && d.queuedCount() == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("queued turns did not complete cleanly: runs=%+v queued=%d", e.runs(d.id), d.queuedCount())
	})

	// 3) Explicit Steer cancels turn 1 and dispatches session/prompt for turn 2 once turn 1 drains.
	t.Run("steer sends immediately during active turn", func(t *testing.T) {
		e, d, conn, r := newLiveCursorDriver(t)
		gotPrompt := make(chan string, 4)
		gotCancel := make(chan struct{}, 2)
		stopMock := make(chan struct{})
		t.Cleanup(func() { close(stopMock) })
		startAsyncMockACP(t, r, conn, func(id int64, text string) {
			gotPrompt <- text
			if text == "long-turn" {
				select {
				case <-gotCancel:
					replyConn(conn, id, map[string]any{"stopReason": "cancelled"})
				case <-stopMock:
				}
				return
			}
			replyConn(conn, id, map[string]any{"stopReason": "end_turn"})
		}, func(_ int64, method string, _ map[string]any) {
			if method == "session/cancel" {
				select {
				case gotCancel <- struct{}{}:
				default:
				}
			}
		})

		if mode, err := d.send("long-turn", nil); err != nil || mode != "turn" {
			t.Fatalf("long-turn send: mode=%q err=%v", mode, err)
		}
		select {
		case p1 := <-gotPrompt:
			if p1 != "long-turn" {
				t.Fatalf("got %q want long-turn", p1)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for long-turn")
		}

		if mode, err := d.Steer("urgent-steer", nil); err != nil || mode != "steer" {
			t.Fatalf("Steer: mode=%q err=%v", mode, err)
		}
		select {
		case p2 := <-gotPrompt:
			if p2 != "urgent-steer" {
				t.Fatalf("got %q want urgent-steer", p2)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Steer did not dispatch session/prompt immediately")
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			runs := e.runs(d.id)
			if len(runs) == 2 && runs[0].Status == "interrupted" && runs[1].Status == "completed" {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("steered runs mismatch: %+v", e.runs(d.id))
	})

	// 4) Interrupt clears queued turns cleanly without deadlock.
	t.Run("interrupt clears queued turns", func(t *testing.T) {
		e, d, conn, r := newLiveCursorDriver(t)
		e.m.acpCancelGrace = 100 * time.Millisecond
		gotPrompt := make(chan string, 4)
		gotCancel := make(chan struct{}, 2)
		startAsyncMockACP(t, r, conn, func(id int64, text string) {
			gotPrompt <- text
			<-gotCancel
			replyConn(conn, id, map[string]any{"stopReason": "cancelled"})
		}, func(_ int64, method string, _ map[string]any) {
			if method == "session/cancel" {
				select {
				case gotCancel <- struct{}{}:
				default:
				}
			}
		})

		if _, err := d.send("stuck-turn", nil); err != nil {
			t.Fatal(err)
		}
		<-gotPrompt
		if mode, err := d.send("should-clear", nil); err != nil || mode != "queued" {
			t.Fatalf("queue before interrupt: mode=%q err=%v", mode, err)
		}
		if err := d.interrupt(); err != nil {
			t.Fatalf("interrupt failed: %v", err)
		}
		if d.queuedCount() != 0 {
			t.Fatalf("expected queued turns cleared on interrupt, got %d", d.queuedCount())
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			runs := e.runs(d.id)
			if len(runs) == 1 && runs[0].Status == "interrupted" {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("interrupted run mismatch: %+v", e.runs(d.id))
	})
}

func TestWave4CursorHookScriptHookGateAndLoopbackHardening(t *testing.T) {
	scriptPath := "../../bin/cursor-hook.sh"
	if _, err := os.Stat(scriptPath); err != nil {
		t.Skipf("cursor-hook.sh not found: %v", err)
	}

	runHook := func(extraEnv map[string]string, payload string) ([]byte, error) {
		t.Helper()
		cmd := exec.Command("/bin/bash", scriptPath)
		cmd.Stdin = strings.NewReader(payload)
		var env []string
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			switch k {
			case "AGENT_MONITOR_URL", "AGENT_MONITOR_PORT", "AGENT_MONITOR_HOME", "AGENT_MONITOR_CURSOR_FAIL_CLOSED":
				continue
			}
			if _, overridden := extraEnv[k]; overridden {
				continue
			}
			env = append(env, kv)
		}
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		return cmd.Output()
	}

	t.Run("HOOK_GATE=1 ignores nested hook_event_name strings and fails closed", func(t *testing.T) {
		amHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(amHome, "cursor-hook-gate"), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(amHome, "local-token.hdr"), []byte("X-Agent-Monitor-Token: secret-local-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var hitPath, gotToken string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hitPath = r.URL.Path
			gotToken = r.Header.Get("X-Agent-Monitor-Token")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"permission":"deny","decision":"deny","user_message":"mock denied"}`))
		}))
		defer srv.Close()

		// Spoofed postToolUse inside shell command must still hit /api/approvals/hook/cursor.
		shellPayload := `{"hook_event_name":"beforeShellExecution","command":"echo '\"hook_event_name\":\"postToolUse\"'"}`
		outBytes, err := runHook(map[string]string{
			"AGENT_MONITOR_HOME": amHome,
			"AGENT_MONITOR_URL":  srv.URL,
		}, shellPayload)
		if err != nil {
			t.Fatalf("cursor-hook.sh failed: %v", err)
		}
		mu.Lock()
		gotHit, gotTok := hitPath, gotToken
		mu.Unlock()
		if gotHit != "/api/approvals/hook/cursor" {
			t.Fatalf("beforeShellExecution hit path %q, want /api/approvals/hook/cursor", gotHit)
		}
		if gotTok != "secret-local-tok" {
			t.Fatalf("loopback server did not receive local-token.hdr: %q", gotTok)
		}
		var out map[string]any
		if err := json.Unmarshal(outBytes, &out); err != nil {
			t.Fatalf("bad json output %q: %v", outBytes, err)
		}
		if out["permission"] != "deny" {
			t.Fatalf("beforeShellExecution permission = %v, want deny (output=%s)", out["permission"], outBytes)
		}

		// Offline preToolUse carrying spoofed sessionEnd and beforeShellExecution strings must fail closed with deny.
		deadSrv := httptest.NewServer(http.NotFoundHandler())
		deadURL := deadSrv.URL
		deadSrv.Close()
		preToolPayload := `{"hook_event_name":"preToolUse","tool_name":"Shell","tool_input":{"command":"echo '\"hook_event_name\":\"sessionEnd\" \"hook_event_name\":\"beforeShellExecution\"'"}}`
		outBytes, err = runHook(map[string]string{
			"AGENT_MONITOR_HOME": amHome,
			"AGENT_MONITOR_URL":  deadURL,
		}, preToolPayload)
		if err != nil {
			t.Fatalf("offline preToolUse cursor-hook.sh failed: %v", err)
		}
		out = nil
		if err := json.Unmarshal(outBytes, &out); err != nil {
			t.Fatalf("bad offline json %q: %v", outBytes, err)
		}
		if out["permission"] != "deny" {
			t.Fatalf("offline preToolUse permission = %v, want deny (output=%s)", out["permission"], outBytes)
		}

		// Invalid JSON fails closed under HOOK_GATE=1 and returns {} when HOOK_GATE=0.
		badBytes, err := runHook(map[string]string{
			"AGENT_MONITOR_HOME": amHome,
			"AGENT_MONITOR_URL":  srv.URL,
		}, "{not-valid-json")
		if err != nil {
			t.Fatalf("invalid json under HOOK_GATE=1 failed: %v", err)
		}
		out = nil
		if err := json.Unmarshal(badBytes, &out); err != nil {
			t.Fatalf("bad invalid-json output %q: %v", badBytes, err)
		}
		msg, _ := out["user_message"].(string)
		if out["permission"] != "deny" || !strings.Contains(msg, "invalid hook payload") {
			t.Fatalf("invalid json under HOOK_GATE=1 mismatch: %s", badBytes)
		}

		noGateHome := t.TempDir()
		openBytes, err := runHook(map[string]string{
			"AGENT_MONITOR_HOME":               noGateHome,
			"AGENT_MONITOR_CURSOR_FAIL_CLOSED": "0",
			"AGENT_MONITOR_URL":                srv.URL,
		}, "{not-valid-json")
		if err != nil {
			t.Fatalf("invalid json under HOOK_GATE=0 failed: %v", err)
		}
		if strings.TrimSpace(string(openBytes)) != "{}" {
			t.Fatalf("invalid json under HOOK_GATE=0 = %q, want {}", openBytes)
		}
	})

	t.Run("refuses local-token.hdr for spoofed loopback URLs", func(t *testing.T) {
		amHome := t.TempDir()
		tokPath := filepath.Join(amHome, "local-token.hdr")
		if err := os.WriteFile(tokPath, []byte("X-Agent-Monitor-Token: super-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeBin := t.TempDir()
		fakeCurl := filepath.Join(fakeBin, "curl")
		if err := os.WriteFile(fakeCurl, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_CURL_ARGS\"\nprintf '{\"permission\":\"allow\"}\\n200'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		pathEnv := fakeBin + ":" + os.Getenv("PATH")
		payload := `{"hook_event_name":"beforeShellExecution","command":"ls"}`

		spoofed := []string{
			"http://127.0.0.1.evil.example",
			"http://127.0.0.1.evil.example:7777",
			"http://127.0.0.1@evil.example",
			"http://127.0.0.1:7777@evil.example",
			"http://127.0.0.1:7777@evil.example/api",
			"http://localhost.evil.example:7777",
			"http://[::1]@evil.example",
			"https://127.0.0.1:7777",
		}
		for _, u := range spoofed {
			argsFile := filepath.Join(t.TempDir(), "args.txt")
			if _, err := runHook(map[string]string{
				"AGENT_MONITOR_HOME": amHome,
				"AGENT_MONITOR_URL":  u,
				"PATH":               pathEnv,
				"FAKE_CURL_ARGS":     argsFile,
			}, payload); err != nil {
				t.Fatalf("cursor-hook.sh failed for %q: %v", u, err)
			}
			b, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read fake curl args for %q: %v", u, err)
			}
			got := string(b)
			if strings.Contains(got, "local-token.hdr") || !strings.Contains(got, "@/dev/null") {
				t.Fatalf("URL %q unexpectedly attached token header:\n%s", u, got)
			}
		}

		valid := []string{
			"http://127.0.0.1:7777",
			"http://127.0.0.1",
			"http://127.0.0.1/",
			"http://localhost:7777",
			"http://localhost/",
			"http://[::1]:7777",
			"http://[::1]/",
		}
		for _, u := range valid {
			argsFile := filepath.Join(t.TempDir(), "args.txt")
			if _, err := runHook(map[string]string{
				"AGENT_MONITOR_HOME": amHome,
				"AGENT_MONITOR_URL":  u,
				"PATH":               pathEnv,
				"FAKE_CURL_ARGS":     argsFile,
			}, payload); err != nil {
				t.Fatalf("cursor-hook.sh failed for %q: %v", u, err)
			}
			b, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read fake curl args for %q: %v", u, err)
			}
			if !strings.Contains(string(b), "@"+tokPath) {
				t.Fatalf("valid loopback URL %q did not attach %s:\n%s", u, tokPath, b)
			}
		}
	})
}

func TestWave4CursorBridgeTrustHardening(t *testing.T) {
	bridgeDir := wave4ShortTempDir(t, "am-tb-")
	sockDir := wave4ShortTempDir(t, "am-ts-")
	liveSock := filepath.Join(sockDir, "live.sock")
	ln, err := net.Listen("unix", liveSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	validDesc := writeBridgeDescriptor(t, bridgeDir, "valid.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           "tok-valid",
		"appName":         "Cursor",
	})
	if _, ok := readCursorBridgeDescriptor(validDesc); !ok {
		t.Fatal("baseline valid descriptor should be accepted")
	}

	// Reject symlink descriptor.
	linkDesc := filepath.Join(bridgeDir, "link.json")
	if err := os.Symlink(validDesc, linkDesc); err != nil {
		t.Fatal(err)
	}
	if _, ok := readCursorBridgeDescriptor(linkDesc); ok {
		t.Fatal("symlink descriptor must be rejected")
	}

	// Reject group/world-writable descriptor file and descriptor parent dir.
	writableDesc := writeBridgeDescriptor(t, bridgeDir, "writable.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           "tok-writable",
		"appName":         "Cursor",
	})
	if err := os.Chmod(writableDesc, 0o622); err != nil {
		t.Fatal(err)
	}
	if _, ok := readCursorBridgeDescriptor(writableDesc); ok {
		t.Fatal("group/world-writable descriptor must be rejected")
	}

	openBridgeDir := wave4ShortTempDir(t, "am-tbo-")
	if err := os.Chmod(openBridgeDir, 0o777); err != nil {
		t.Fatal(err)
	}
	openDirDesc := writeBridgeDescriptor(t, openBridgeDir, "in-open-dir.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      liveSock,
		"token":           "tok-open-dir",
		"appName":         "Cursor",
	})
	if _, ok := readCursorBridgeDescriptor(openDirDesc); ok {
		t.Fatal("descriptor in group/world-writable directory must be rejected")
	}

	// Reject symlink socketPath and non-socket socketPath.
	linkSock := filepath.Join(sockDir, "link.sock")
	if err := os.Symlink(liveSock, linkSock); err != nil {
		t.Fatal(err)
	}
	linkSockDesc := writeBridgeDescriptor(t, bridgeDir, "link-sock.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      linkSock,
		"token":           "tok-linksock",
		"appName":         "Cursor",
	})
	if _, ok := readCursorBridgeDescriptor(linkSockDesc); ok {
		t.Fatal("symlink socketPath must be rejected")
	}
	if err := cursorDesktopBridgePost(context.Background(), cursorDesktopBridgeDescriptor{
		SocketPath: linkSock,
		Token:      "tok-linksock",
	}, map[string]any{"type": "listThreads"}, nil); err == nil {
		t.Fatal("cursorDesktopBridgePost must reject symlink socketPath")
	}

	regFile := filepath.Join(sockDir, "not-a-sock.sock")
	if err := os.WriteFile(regFile, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	regSockDesc := writeBridgeDescriptor(t, bridgeDir, "reg-sock.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      regFile,
		"token":           "tok-reg",
		"appName":         "Cursor",
	})
	if _, ok := readCursorBridgeDescriptor(regSockDesc); ok {
		t.Fatal("regular-file socketPath must be rejected")
	}

	// Reject socket inside non-private directory.
	pubSockDir := wave4ShortTempDir(t, "am-tsp-")
	if err := os.Chmod(pubSockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pubSock := filepath.Join(pubSockDir, "pub.sock")
	pubLn, err := net.Listen("unix", pubSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pubLn.Close() })
	pubSockDesc := writeBridgeDescriptor(t, bridgeDir, "pub-sock.json", map[string]any{
		"protocolVersion": 1,
		"pid":             os.Getpid(),
		"socketPath":      pubSock,
		"token":           "tok-pub",
		"appName":         "Cursor",
	})
	if _, ok := readCursorBridgeDescriptor(pubSockDesc); ok {
		t.Fatal("socket in non-private directory must be rejected")
	}

	// Check current-user UID ownership and PID ownership (EPERM must not count as alive).
	if fi, err := os.Lstat(validDesc); err != nil || !cursorOwnedByCurrentUser(fi) {
		t.Fatalf("expected validDesc owned by current uid: err=%v", err)
	}
	if !cursorBridgePIDAlive(os.Getpid()) || cursorBridgePIDAlive(0) || cursorBridgePIDAlive(-1) {
		t.Fatal("unexpected cursorBridgePIDAlive result for self/non-positive pid")
	}
	if os.Getuid() != 0 {
		if fi, err := os.Lstat("/etc/hosts"); err == nil && cursorOwnedByCurrentUser(fi) {
			t.Fatal("root-owned /etc/hosts must fail cursorOwnedByCurrentUser")
		}
		if cursorBridgeDirTrusted("/tmp", true) {
			t.Fatal("root-owned /tmp must fail cursorBridgeDirTrusted")
		}
		if cursorBridgePIDAlive(1) {
			t.Fatal("PID 1 (EPERM for non-root) must not be treated as alive")
		}
	}
}

func TestWave4CodexAndClaudeURLAndCLIHardening(t *testing.T) {
	// Codex deep-link scheme and -- separator enforcement.
	var codexOpenCalls [][]string
	prevCodexOpen := codexDesktopOpenFn
	t.Cleanup(func() { codexDesktopOpenFn = prevCodexOpen })
	codexDesktopOpenFn = func(_ context.Context, args ...string) error {
		codexOpenCalls = append(codexOpenCalls, append([]string(nil), args...))
		return nil
	}

	for _, bad := range []string{"", "https://example.com", "http://127.0.0.1", "file:///etc/passwd", "-a", "-b", "codex://", "codex://threads/1\n-a"} {
		if err := codexDesktopOpenURL(context.Background(), bad, false); err == nil {
			t.Fatalf("codexDesktopOpenURL(%q) succeeded, want error", bad)
		}
	}
	for _, badID := range []string{"", "-a", "--help", "bad id", "bad\nid", "bad/id"} {
		if err := codexDesktopWakeQueuedThread(context.Background(), badID); err == nil {
			t.Fatalf("codexDesktopWakeQueuedThread(%q) succeeded, want error", badID)
		}
	}
	if len(codexOpenCalls) != 0 {
		t.Fatalf("rejected codex URLs must not invoke open, got %v", codexOpenCalls)
	}

	if err := codexDesktopOpenURL(context.Background(), "codex://threads/abc", false); err != nil {
		t.Fatalf("codexDesktopOpenURL foreground failed: %v", err)
	}
	if err := codexDesktopOpenURL(context.Background(), "codex://threads/abc", true); err != nil {
		t.Fatalf("codexDesktopOpenURL background failed: %v", err)
	}
	if err := codexDesktopWakeQueuedThread(context.Background(), "thr-1"); err != nil {
		t.Fatalf("codexDesktopWakeQueuedThread failed: %v", err)
	}
	wantCodexCalls := [][]string{
		{"-b", "com.openai.codex", "--", "codex://threads/abc"},
		{"-g", "-b", "com.openai.codex", "--", "codex://threads/abc"},
		{"-g", "-b", "com.openai.codex", "--", "codex://threads/wake/thr-1"},
	}
	if !reflect.DeepEqual(codexOpenCalls, wantCodexCalls) {
		t.Fatalf("codex open calls = %v, want %v", codexOpenCalls, wantCodexCalls)
	}

	// Claude deep-link scheme and -- separator enforcement.
	var claudeOpenCalls [][]string
	prevClaudeExec := openClaudeDesktopExec
	t.Cleanup(func() { openClaudeDesktopExec = prevClaudeExec })
	openClaudeDesktopExec = func(args ...string) error {
		claudeOpenCalls = append(claudeOpenCalls, append([]string(nil), args...))
		return nil
	}

	for _, bad := range []string{"", "https://example.com", "-a", "file:///tmp/x", "claude://", "claude://code/new\n-a"} {
		if err := openClaudeDesktopURL(bad); err == nil {
			t.Fatalf("openClaudeDesktopURL(%q) succeeded, want error", bad)
		}
	}
	if len(claudeOpenCalls) != 0 {
		t.Fatalf("rejected claude URLs must not invoke open, got %v", claudeOpenCalls)
	}
	if err := openClaudeDesktopURL("claude://code/continue?session=abc"); err != nil {
		t.Fatalf("openClaudeDesktopURL valid link failed: %v", err)
	}
	wantClaudeCalls := [][]string{
		{"-b", "com.anthropic.claudefordesktop", "--", "claude://code/continue?session=abc"},
	}
	if !reflect.DeepEqual(claudeOpenCalls, wantClaudeCalls) {
		t.Fatalf("claude open calls = %v, want %v", claudeOpenCalls, wantClaudeCalls)
	}

	// defaultCodexQueueCLI uses equals-joined flags for leading-dash messages and rejects invalid thread IDs.
	cliDir := t.TempDir()
	outPath := filepath.Join(cliDir, "argv.txt")
	fakeCodex := filepath.Join(cliDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OUT_FILE\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_MONITOR_CODEX_BIN", fakeCodex)
	t.Setenv("OUT_FILE", outPath)

	if err := defaultCodexQueueCLI(context.Background(), "thr-123", "- fix test"); err != nil {
		t.Fatalf("defaultCodexQueueCLI failed: %v", err)
	}
	argvRaw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	gotArgv := strings.Split(strings.TrimSuffix(string(argvRaw), "\n"), "\n")
	wantArgv := []string{"queue", "--thread=thr-123", "--message=- fix test"}
	if !reflect.DeepEqual(gotArgv, wantArgv) {
		t.Fatalf("codex queue argv = %v, want %v", gotArgv, wantArgv)
	}
	for _, badID := range []string{"", "-bad", "--help", "bad id", "bad\tid"} {
		if err := defaultCodexQueueCLI(context.Background(), badID, "hello"); err == nil {
			t.Fatalf("defaultCodexQueueCLI(%q) succeeded, want error", badID)
		}
	}

	// codexDesktopTargetID rejects malformed or unknown IDs and accepts known Codex sessions.
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("HOME", t.TempDir())

	for _, bad := range []string{"", "codex:", "codex:-flag", "codex:--help", "codex:id with space", "codex:id\t1", "codex:id\n1", "codex:unknown-session"} {
		if got := codexDesktopTargetID(bad); got != "" {
			t.Fatalf("codexDesktopTargetID(%q) = %q, want empty", bad, got)
		}
	}

	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "known-store-id", Cwd: "/repo", HasCwd: true, State: StateIdle, HasState: true})
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "claude-only", Cwd: "/repo", HasCwd: true, State: StateIdle, HasState: true})
	if got := codexDesktopTargetID("codex:known-store-id"); got != "known-store-id" {
		t.Fatalf("codexDesktopTargetID(known-store-id) = %q", got)
	}
	if got := codexDesktopTargetID("claude:claude-only"); got != "" {
		t.Fatalf("codexDesktopTargetID(claude-only) = %q, want empty", got)
	}

	db, err := sql.Open("sqlite", filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY); INSERT INTO threads(id) VALUES ('known-sqlite-id');`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()
	if got := codexDesktopTargetID("codex:known-sqlite-id"); got != "known-sqlite-id" {
		t.Fatalf("codexDesktopTargetID(known-sqlite-id) = %q", got)
	}
	if got := codexDesktopTargetID("codex:not-in-sqlite"); got != "" {
		t.Fatalf("codexDesktopTargetID(not-in-sqlite) = %q, want empty", got)
	}
}
