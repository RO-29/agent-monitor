package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestOpencodeHTTPPromptAndPermissionFallback(t *testing.T) {
	var mu sync.Mutex
	var promptText string
	var permPath string
	var permBody map[string]any
	useFallback := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"ses_1"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_1/prompt_async":
			var body struct {
				Parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if len(body.Parts) > 0 {
				promptText = body.Parts[0].Text
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_1/permissions/perm_1":
			mu.Lock()
			fb := useFallback
			mu.Unlock()
			if fb {
				http.NotFound(w, r)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			permPath, permBody = r.URL.Path, body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/permission/perm_1/reply":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			permPath, permBody = r.URL.Path, body
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl := newOpencodeHTTPClient(srv.URL, nil)
	if sessions, ok := cl.Probe(context.Background()); !ok || len(sessions) != 1 || sessions[0].ID != "ses_1" {
		t.Fatalf("Probe = (%+v, %v), want ses_1", sessions, ok)
	}
	if err := cl.SendPrompt(context.Background(), "ses_1", "run unit tests"); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	mu.Lock()
	gotPrompt := promptText
	mu.Unlock()
	if gotPrompt != "run unit tests" {
		t.Fatalf("promptText = %q, want %q", gotPrompt, "run unit tests")
	}

	// Primary permission endpoint.
	if err := cl.ReplyPermission(context.Background(), "ses_1", "perm_1", "once", ""); err != nil {
		t.Fatalf("ReplyPermission primary: %v", err)
	}
	mu.Lock()
	p1, b1 := permPath, permBody
	useFallback = true
	mu.Unlock()
	if p1 != "/session/ses_1/permissions/perm_1" || b1["response"] != "once" {
		t.Fatalf("primary perm = (%q, %v)", p1, b1)
	}

	// Newer fallback endpoint when primary returns 404.
	if err := cl.ReplyPermission(context.Background(), "ses_1", "perm_1", "always", "ok"); err != nil {
		t.Fatalf("ReplyPermission fallback: %v", err)
	}
	mu.Lock()
	p2, b2 := permPath, permBody
	mu.Unlock()
	if p2 != "/permission/perm_1/reply" || b2["reply"] != "always" {
		t.Fatalf("fallback perm = (%q, %v)", p2, b2)
	}
}

func TestOpencodeHTTPStreamEventsAndGlobalFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/event":
			http.NotFound(w, r)
		case "/global/event":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"directory\":\"/tmp/app\",\"payload\":{\"type\":\"permission.asked\",\"properties\":{\"sessionID\":\"ses_ev\",\"id\":\"perm_9\",\"permission\":\"bash\"}}}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"directory\":\"/tmp/app\",\"payload\":{\"type\":\"session.status\",\"properties\":{\"sessionID\":\"ses_ev\",\"status\":{\"type\":\"idle\"}}}}\n\n")
			if fl != nil {
				fl.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl := newOpencodeHTTPClient(srv.URL, nil)
	var events []opencodeSSEEvent
	err := cl.StreamEvents(context.Background(), func(ev opencodeSSEEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	if len(events) != 2 || events[0].Type != "permission.asked" || events[1].Type != "session.status" {
		t.Fatalf("events = %+v", events)
	}

	s := NewStore()
	s.Upsert(UpsertInput{Tool: ToolOpencode, SessionID: "ses_ev", State: StateRunning, HasState: true})
	mgr := newOpencodeHTTPManager()
	mgr.SetStore(s)
	mgr.HandleEvent(nil, events[0])
	if got := s.Get(sid(ToolOpencode, "ses_ev")); got == nil || got.State != StateAwaitingPermission {
		t.Fatalf("state after permission.asked = %+v", got)
	}
	mgr.HandleEvent(nil, events[1])
	if got := s.Get(sid(ToolOpencode, "ses_ev")); got == nil || got.State != StateAwaitingInput {
		t.Fatalf("state after idle = %+v", got)
	}
}

func TestOpencodeHTTPDiscoveryAndDeliverRouting(t *testing.T) {
	var mu sync.Mutex
	received := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"ses_live"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/session/ses_live/prompt_async":
			var body struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if len(body.Parts) > 0 {
				received = body.Parts[0].Text
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/event" || r.URL.Path == "/global/event":
			w.Header().Set("Content-Type", "text/event-stream")
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	prevList, prevPorts, prevMgr, prevStore := opencodeListProcsFn, opencodeListenPortsFn, opencodeHTTP, store
	s := NewStore()
	s.Upsert(UpsertInput{Tool: ToolOpencode, SessionID: "ses_live", Cwd: "/tmp/repo", HasCwd: true, State: StateRunning, HasState: true})
	store = s
	mgr := newOpencodeHTTPManager()
	mgr.SetStore(s)
	opencodeHTTP = mgr
	opencodeListProcsFn = func() []opencodeHTTPProc {
		return []opencodeHTTPProc{{Pid: 7777, Cmd: fmt.Sprintf("opencode serve --port %d", port), PortHint: port}}
	}
	opencodeListenPortsFn = func(pid int) []int {
		if pid == 7777 {
			return []int{port}
		}
		return nil
	}
	t.Cleanup(func() {
		mgr.mu.Lock()
		for _, srvEntry := range mgr.servers {
			if srvEntry.Cancel != nil {
				srvEntry.Cancel()
			}
		}
		mgr.mu.Unlock()
		srv.CloseClientConnections()
		opencodeListProcsFn, opencodeListenPortsFn, opencodeHTTP, store = prevList, prevPorts, prevMgr, prevStore
	})

	mgr.Scan()
	storeID := sid(ToolOpencode, "ses_live")
	if !mgr.Active(storeID) {
		t.Fatal("expected opencodeHTTP to discover active HTTP-backed session")
	}

	via, ok := deliverWatchedPrompt(storeID, "ship it", true)
	if !ok || via != "opencode-http" {
		t.Fatalf("deliverWatchedPrompt = (%q, %v), want (opencode-http, true)", via, ok)
	}
	mu.Lock()
	got := received
	mu.Unlock()
	if got != "ship it" {
		t.Fatalf("received prompt = %q, want %q", got, "ship it")
	}

	// Default TUI OpenCode session with no listening port cleanly falls back to tmux.
	if via, ok := deliverWatchedPrompt(sid(ToolOpencode, "ses_tui_only"), "hello", true); ok || via != "" {
		t.Fatalf("expected fallback for non-HTTP opencode session, got (%q, %v)", via, ok)
	}

	// Verify parser helpers for CLI port hints and lsof output.
	if p, ok := parseOpencodeProcLine("1234 opencode --port=4096"); !ok || p.PortHint != 4096 {
		t.Fatalf("parseOpencodeProcLine = (%+v, %v)", p, ok)
	}
	ports := parseListenPorts("n127.0.0.1:4096\nn[::1]:4097\nn192.168.1.5:8080\n")
	if len(ports) != 2 || ports[0] != 4096 || ports[1] != 4097 {
		t.Fatalf("parseListenPorts = %v", ports)
	}
}

func TestOpencodeHTTPSSECleanEOFReconnectsAndCleansUp(t *testing.T) {
	var mu sync.Mutex
	conns := 0
	allowConn2 := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/session":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"ses_reconn"}]`))
		case "/event":
			mu.Lock()
			conns++
			n := conns
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if n == 1 {
				_, _ = fmt.Fprint(w, "data: {\"type\":\"permission.asked\",\"properties\":{\"sessionID\":\"ses_reconn\",\"id\":\"perm_1\",\"permission\":\"bash\"}}\n\n")
				if fl != nil {
					fl.Flush()
				}
				return
			}
			select {
			case <-allowConn2:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprint(w, "data: {\"type\":\"session.status\",\"properties\":{\"sessionID\":\"ses_reconn\",\"status\":{\"type\":\"idle\"}}}\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	s := NewStore()
	s.Upsert(UpsertInput{Tool: ToolOpencode, SessionID: "ses_reconn", State: StateRunning, HasState: true})
	mgr := newOpencodeHTTPManager()
	mgr.SetStore(s)
	entry := mgr.AttachServer(srv.URL, 9999, []opencodeHTTPSessionInfo{{ID: "ses_reconn"}})
	storeID := sid(ToolOpencode, "ses_reconn")

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}

	waitFor("connection #1 permission.asked event", func() bool {
		got := s.Get(storeID)
		return got != nil && got.State == StateAwaitingPermission
	})
	close(allowConn2)
	waitFor("connection #2 reconnect and idle event after clean EOF", func() bool {
		mu.Lock()
		n := conns
		mu.Unlock()
		got := s.Get(storeID)
		return n >= 2 && got != nil && got.State == StateAwaitingInput
	})

	// Cancelling the server entry removes it from mgr.servers and mgr.bySession.
	entry.Cancel()
	srv.CloseClientConnections()
	waitFor("cleanup of server entry on cancel", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return mgr.servers[srv.URL] == nil && mgr.bySession["ses_reconn"] == nil
	})

	// An unreachable server exits followServer and clears mgr.servers so discovery can re-attach.
	srvGone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srvGone.Close)
	mgr.AttachServer(srvGone.URL, 9998, []opencodeHTTPSessionInfo{{ID: "ses_gone"}})
	waitFor("cleanup of unreachable server entry", func() bool {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return mgr.servers[srvGone.URL] == nil && mgr.bySession["ses_gone"] == nil
	})
}
