package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPeerProxyApprovalNamespaces(t *testing.T) {
	setupCustomPeerForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") == "" || r.Header.Get("Cookie") != "" {
			t.Error("incorrect grant or forwarded cookie")
		}
		writeJSON(w, map[string]string{"path": r.URL.Path, "body": string(b)})
	}))
	for _, id := range []string{"codex-hook:cxh_abc", "codex-bridge:11:s:foo", "codex-bridge:11:n:9", "cursor-daemon:abc-123:interaction_2"} {
		for _, decision := range []string{"allow", "deny"} {
			path := "/api/approvals/" + id + "/decide"
			req := httptest.NewRequest("POST", "/api/m/mac2"+path, strings.NewReader(`{"decision":"`+decision+`"}`))
			req.Header.Set("Cookie", "fake=1")
			w := httptest.NewRecorder()
			servePeerProxy(w, req)
			if w.Code != 200 || !strings.Contains(w.Body.String(), path) || !strings.Contains(w.Body.String(), decision) {
				t.Fatalf("approval %s: %d %s", id, w.Code, w.Body.String())
			}
		}
	}
	for _, id := range []string{"other:x", "codex-hook:", "codex-bridge:1:x", "codex-bridge:1:n:foo", "cursor-daemon:a:", "a/../b", "codex-hook:a:b"} {
		if peerRouteAllowed("POST", "approvals/"+id+"/decide") {
			t.Fatal(id)
		}
	}
}

func TestRestoreReadinessIdentity(t *testing.T) {
	it := ResumeJobItem{SessionID: "abc", HostID: "h", Tool: ToolCodex}
	h := &HostInfo{SessionID: "abc", HostID: "h", Tool: ToolCodex, Agent: "codex"}
	screen := screenFixture(t, "codex-idle.txt")
	if resumeReadiness(it, nil, "", false) != "launched" || resumeReadiness(it, h, screen, true) != "ready" {
		t.Fatal("launch and readiness differ")
	}
	if resumeReadiness(it, h, screen, false) != "unverified" || resumeReadiness(it, h, "Select login method", true) != "connected" || resumeReadiness(it, h, screenFixture(t, "codex-0.169-trust.txt"), true) == "ready" {
		t.Fatal("accepted unverified host")
	}
	h.SessionID = "other"
	if resumeReadiness(it, h, screen, true) == "ready" {
		t.Fatal("wrong session")
	}
}

func TestControlGeneration(t *testing.T) {
	c := ThreadCapabilities{ThreadID: "a", CanSend: true, Controller: "host", Instance: "one"}
	describeControls(&c)
	g := c.Generation
	describeControls(&c)
	if g == "" || c.Generation != g || c.Reasons["stop"] == "" {
		t.Fatal(c)
	}
	c.Instance = "two"
	describeControls(&c)
	if c.Generation == g {
		t.Fatal("stale controller")
	}
}

func TestPreviewBeforeContinue(t *testing.T) {
	e := newOrchEnv(t)
	cwd := t.TempDir()
	e.m.watched = func(id string) (*orchWatched, error) {
		return &orchWatched{Agent: "opencode", NativeID: "abc", SessionID: id, Cwd: cwd, Title: "Debug"}, nil
	}
	mux := http.NewServeMux()
	e.m.continueRoute(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := srv.URL + "/api/orch/continue"
	code, out := postJSON(t, url+"/preview", `{"sessionId":"opencode:abc","targetAgent":"codex"}`)
	if code != 200 || !strings.Contains(out["prompt"].(string), "Debug") {
		t.Fatalf("preview %d %v", code, out)
	}
	code, _ = postJSON(t, url, `{"sessionId":"opencode:abc","targetAgent":"codex","expectedPrompt":"old"}`)
	if code != 409 {
		t.Fatalf("stale preview status %d", code)
	}
	th, _, err := e.store.Threads()
	if err != nil || len(th) != 0 {
		t.Fatalf("created threads %v %v", th, err)
	}
}
