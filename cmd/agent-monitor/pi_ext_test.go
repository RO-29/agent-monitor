package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func setupPiExtTest(t *testing.T) (*http.ServeMux, *ApprovalStore) {
	t.Helper()
	prevStore, prevAppr, prevHub := store, approvalStore, piExt
	prevReg := paneRegistry
	store = NewStore()
	paneRegistry = NewPaneRegistry()
	appr := newApprovalStore(t.TempDir())
	appr.focused = func(string) bool { return false }
	appr.settings.HoldSeconds = 2
	approvalStore = appr
	piExt = newPiExtHub()
	t.Cleanup(func() {
		store, approvalStore, piExt, paneRegistry = prevStore, prevAppr, prevHub, prevReg
	})
	mux := http.NewServeMux()
	registerPiExtRoutes(mux)
	return mux, appr
}

func TestPiExtLocalOnlyEnforcement(t *testing.T) {
	mux, _ := setupPiExtTest(t)
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{"POST", "/api/pi/ext/register", `{"sessionId":"s1"}`},
		{"POST", "/api/pi/ext/check", `{"sessionId":"s1","toolName":"read"}`},
		{"GET", "/api/pi/ext/poll?sessionId=s1&timeout=1", ""},
		{"POST", "/api/pi/ext/unregister", `{"sessionId":"s1"}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "100.64.0.5:42100"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s remote ip: status = %d, want 403", tc.method, tc.path, rec.Code)
		}

		req2 := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req2.RemoteAddr = "127.0.0.1:42100"
		req2.Header.Set("X-Forwarded-For", "198.51.100.1")
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("%s %s forwarded header: status = %d, want 403", tc.method, tc.path, rec2.Code)
		}
	}
}

func TestPiExtRegisterDeliverPollPlaceAndUnregister(t *testing.T) {
	mux, _ := setupPiExtTest(t)

	regBody := `{"sessionId":"sess-pi-1","cwd":"/tmp/proj","pid":4242}`
	req := httptest.NewRequest("POST", "/api/pi/ext/register", strings.NewReader(regBody))
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("register status = %d: %s", rec.Code, rec.Body.String())
	}
	storeID := sid(ToolPi, "sess-pi-1")
	if !piExt.Active(storeID) {
		t.Fatal("expected pi extension session to be active")
	}

	// placeNow must report the extension when no tmux pane is registered.
	if kind, label, _ := placeNow(storeID, store.Get(storeID)); kind != "extension" || !strings.Contains(label, "Pi") {
		t.Fatalf("placeNow = (%q, %q), want extension", kind, label)
	}

	// deliverWatchedPrompt routes Pi prompts to the extension queue first.
	via, ok := deliverWatchedPrompt(storeID, "check git status", true)
	if !ok || via != "pi-ext" {
		t.Fatalf("deliverWatchedPrompt = (%q, %v), want (pi-ext, true)", via, ok)
	}

	pollReq := httptest.NewRequest("GET", "/api/pi/ext/poll?sessionId=sess-pi-1&timeout=1", nil)
	pollReq.RemoteAddr = "127.0.0.1:50001"
	pollRec := httptest.NewRecorder()
	mux.ServeHTTP(pollRec, pollReq)
	if pollRec.Code != http.StatusOK {
		t.Fatalf("poll status = %d", pollRec.Code)
	}
	var pollResp struct {
		Messages []piExtMsg `json:"messages"`
	}
	if err := json.Unmarshal(pollRec.Body.Bytes(), &pollResp); err != nil {
		t.Fatal(err)
	}
	if len(pollResp.Messages) != 1 || pollResp.Messages[0].Text != "check git status" {
		t.Fatalf("poll messages = %+v", pollResp.Messages)
	}

	unregReq := httptest.NewRequest("POST", "/api/pi/ext/unregister", strings.NewReader(`{"sessionId":"sess-pi-1"}`))
	unregReq.RemoteAddr = "127.0.0.1:50002"
	unregRec := httptest.NewRecorder()
	mux.ServeHTTP(unregRec, unregReq)
	if unregRec.Code != http.StatusOK {
		t.Fatalf("unregister status = %d", unregRec.Code)
	}
	if via, ok := deliverWatchedPrompt(storeID, "after shutdown", true); ok || via != "" {
		t.Fatalf("expected fallback after unregister, got (%q, %v)", via, ok)
	}
}

func TestPiExtCheckRulesHoldAndFailClosed(t *testing.T) {
	mux, appr := setupPiExtTest(t)

	postCheck := func(payload map[string]any) piExtCheckResp {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest("POST", "/api/pi/ext/check", bytes.NewReader(b))
		req.RemoteAddr = "127.0.0.1:50100"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("check status = %d: %s", rec.Code, rec.Body.String())
		}
		var out piExtCheckResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if r := postCheck(map[string]any{"sessionId": "s1", "toolName": "read", "input": map[string]any{"path": "README.md"}}); r.Decision != "run" {
		t.Fatalf("read decision = %+v, want run", r)
	}

	// Explicit deny rule blocks immediately.
	if _, err := appr.upsertRule(Rule{Action: "deny", Agent: "pi", Tool: "Bash", Pattern: "curl *"}); err != nil {
		t.Fatal(err)
	}
	if r := postCheck(map[string]any{"sessionId": "s1", "toolName": "bash", "input": map[string]any{"command": "curl https://example.com"}}); r.Decision != "deny" {
		t.Fatalf("deny rule decision = %+v, want deny", r)
	}

	// High-risk bash holds and unblocks when decided remotely.
	held := postCheck(map[string]any{"sessionId": "s1", "toolName": "bash", "input": map[string]any{"command": "rm -rf /tmp/demo"}})
	if held.Decision != "held" || held.ID == "" {
		t.Fatalf("expected held decision, got %+v", held)
	}
	done := make(chan piExtCheckResp, 1)
	go func() {
		req := httptest.NewRequest("GET", "/api/pi/ext/check?id="+held.ID+"&timeout=5", nil)
		req.RemoteAddr = "127.0.0.1:50101"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out piExtCheckResp
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		done <- out
	}()
	time.Sleep(40 * time.Millisecond)
	if _, _, err := appr.decide(held.ID, approvalDecision{Behavior: "allow", Surface: "tester"}); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.Decision != "run" {
		t.Fatalf("decided allow = %+v, want run", got)
	}

	// Held approval with no answer times out and fails closed.
	appr.settings.HoldSeconds = 1
	held2 := postCheck(map[string]any{"sessionId": "s1", "toolName": "bash", "input": map[string]any{"command": "rm -rf /tmp/demo2"}})
	if held2.Decision != "held" || held2.ID == "" {
		t.Fatalf("expected held2, got %+v", held2)
	}
	req := httptest.NewRequest("GET", "/api/pi/ext/check?id="+held2.ID+"&timeout=1", nil)
	req.RemoteAddr = "127.0.0.1:50102"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var timedOut piExtCheckResp
	_ = json.Unmarshal(rec.Body.Bytes(), &timedOut)
	if timedOut.Decision != "deny" {
		t.Fatalf("timeout must fail closed, got %+v", timedOut)
	}
}

func TestPiExtensionSourceContract(t *testing.T) {
	src := piExtensionSource("/opt/am/agent-monitor")
	for _, want := range []string{
		`pi.on("session_start"`,
		`pi.on("session_shutdown"`,
		`pi.on("tool_call"`,
		`pi.registerMcpServer`,
		`pi.sendUserMessage(m.text, { deliverAs: "steer" })`,
		`block: true`,
		`no answer from agent-monitor`,
		`AGENT_MONITOR_HOME`,
		`AGENT_MONITOR_LOCAL_TOKEN`,
		`"local-token"`,
		`"X-AM-Local"`,
		`resp.status === 401 || resp.status === 403`,
		`agent-monitor local authentication rejected; check local token`,
		`fetchDaemon(urlPath, { method: "GET" }, 35000, pollAbort)`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("piExtensionSource missing %q", want)
		}
	}
}

func TestPiExtStrictLocalAuth(t *testing.T) {
	mux, _ := setupPiExtTest(t)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	t.Setenv("AGENT_MONITOR_LOCAL_STRICT", "1")
	localTok.RLock()
	prevTok := localTok.v
	localTok.RUnlock()
	prevPass := authPassword
	authPassword = ""
	accessLog.Lock()
	if accessLog.f != nil {
		accessLog.f.Close()
		accessLog.f = nil
	}
	accessLog.Unlock()
	t.Cleanup(func() {
		localTok.Lock()
		localTok.v = prevTok
		localTok.Unlock()
		authPassword = prevPass
		accessLog.Lock()
		if accessLog.f != nil {
			accessLog.f.Close()
			accessLog.f = nil
		}
		accessLog.Unlock()
	})
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	h := authMiddleware(mux)

	doPost := func(path, body, tok string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:50200"
		req.Host = "localhost:7777"
		if tok != "" {
			req.Header.Set(localTokenHeader, tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	firstTok := readLocalToken()
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/pi/ext/register", `{"sessionId":"strict-s1","cwd":"/tmp/proj"}`},
		{"/api/pi/ext/check", `{"sessionId":"strict-s1","toolName":"read","input":{"path":"a.txt"}}`},
		{"/api/pi/ext/unregister", `{"sessionId":"strict-s1"}`},
	} {
		if code := doPost(tc.path, tc.body, ""); code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Fatalf("%s without token: status = %d, want 401 or 403", tc.path, code)
		}
		if code := doPost(tc.path, tc.body, "wrong-token"); code != http.StatusUnauthorized && code != http.StatusForbidden {
			t.Fatalf("%s wrong token: status = %d, want 401 or 403", tc.path, code)
		}
		if code := doPost(tc.path, tc.body, firstTok); code != http.StatusOK {
			t.Fatalf("%s valid token: status = %d, want 200", tc.path, code)
		}
	}

	// Token rotation rejects the stale token and admits the refreshed one.
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	if code := doPost("/api/pi/ext/check", `{"sessionId":"strict-s1","toolName":"read"}`, firstTok); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("stale token after rotation: status = %d, want 401 or 403", code)
	}
	if code := doPost("/api/pi/ext/check", `{"sessionId":"strict-s1","toolName":"read"}`, readLocalToken()); code != http.StatusOK {
		t.Fatalf("refreshed token after rotation: status = %d, want 200", code)
	}
}
