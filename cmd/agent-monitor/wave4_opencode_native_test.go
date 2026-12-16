package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeOpencodeRecordedPrompt struct {
	SessionID string                `json:"sessionID"`
	Directory string                `json:"directory"`
	HeaderDir string                `json:"headerDir"`
	Request   opencodePromptRequest `json:"request"`
}

type fakeOpencodePermReply struct {
	Path      string         `json:"path"`
	Directory string         `json:"directory"`
	Body      map[string]any `json:"body"`
}

type fakeOpencodeQuestionReply struct {
	RequestID string     `json:"requestID"`
	Rejected  bool       `json:"rejected"`
	Answers   [][]string `json:"answers,omitempty"`
}

type fakeOpencodeServer struct {
	t *testing.T

	srv      *httptest.Server
	username string
	password string

	mu              sync.Mutex
	sessions        map[string]opencodeHTTPSessionInfo
	children        map[string][]opencodeHTTPSessionInfo
	nextSessionN    int
	prompts         []fakeOpencodeRecordedPrompt
	promptCh        chan fakeOpencodeRecordedPrompt
	aborts          []string
	abortCh         chan string
	permReplies     []fakeOpencodePermReply
	permReplyCh     chan fakeOpencodePermReply
	questionReplies []fakeOpencodeQuestionReply
	questionReplyCh chan fakeOpencodeQuestionReply
	tuiCalls        []string
	tuiBodies       map[string]map[string]any
	lastCommand     opencodeCommandRequest
	lastRevert      opencodeRevertRequest
	lastSummarize   opencodeSummarizeRequest
	lastShell       opencodeShellRequest
	unreverted      []string
	diffs           []opencodeFileDiff
	todos           []opencodeTodoItem

	legacyPermOnly        bool
	sseGlobal404          bool
	sseFailOnce           bool
	sseStatus             int
	sseConns              int
	subs                  map[chan string]struct{}
	subReady              chan struct{}
	sessionStatuses       map[string]opencodeSessionStatus
	messages              map[string][]opencodeHTTPMessage
	listMessagesCalls     int
	pendingPerms          []opencodeHTTPPermission
	pendingQuests         []opencodeHTTPQuestion
	listPermFailCount     int
	listPermCalls         int
	listQuestFailCount    int
	listQuestCalls        int
	permReplyFailCount    int
	permReplyAttempts     int
	questionReplyFailCnt  int
	questionReplyAttempts int
	createSessionHook     func(r *http.Request)
	getSessionHook        func(r *http.Request)
	promptAsyncHook       func(r *http.Request, req opencodePromptRequest)
}

func newFakeOpencodeServer(t *testing.T, username, password string) *fakeOpencodeServer {
	t.Helper()
	f := &fakeOpencodeServer{
		t:               t,
		username:        username,
		password:        password,
		sessions:        map[string]opencodeHTTPSessionInfo{},
		children:        map[string][]opencodeHTTPSessionInfo{},
		messages:        map[string][]opencodeHTTPMessage{},
		promptCh:        make(chan fakeOpencodeRecordedPrompt, 16),
		abortCh:         make(chan string, 16),
		permReplyCh:     make(chan fakeOpencodePermReply, 16),
		questionReplyCh: make(chan fakeOpencodeQuestionReply, 16),
		tuiBodies:       map[string]map[string]any{},
		subs:            map[chan string]struct{}{},
		subReady:        make(chan struct{}, 16),
		diffs: []opencodeFileDiff{
			{File: "main.go", Before: "old\n", After: "new\nline\n", Additions: 2, Deletions: 1},
		},
		todos: []opencodeTodoItem{
			{ID: "t1", Content: "write tests", Status: "in_progress", Priority: "high"},
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.close)
	return f
}

func (f *fakeOpencodeServer) close() {
	f.mu.Lock()
	for ch := range f.subs {
		close(ch)
		delete(f.subs, ch)
	}
	f.mu.Unlock()
	f.srv.Close()
}

func (f *fakeOpencodeServer) URL() string { return f.srv.URL }

func (f *fakeOpencodeServer) push(dir, typ string, props map[string]any) {
	frame, _ := json.Marshal(map[string]any{
		"directory": dir,
		"payload": map[string]any{
			"type":       typ,
			"properties": props,
		},
	})
	f.mu.Lock()
	for ch := range f.subs {
		select {
		case ch <- string(frame):
		default:
		}
	}
	f.mu.Unlock()
}

func (f *fakeOpencodeServer) dropAllSSE() {
	f.mu.Lock()
	for ch := range f.subs {
		close(ch)
		delete(f.subs, ch)
	}
	f.mu.Unlock()
}

func (f *fakeOpencodeServer) waitSSE(t *testing.T) {
	t.Helper()
	select {
	case <-f.subReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSE subscriber")
	}
}

func (f *fakeOpencodeServer) handle(w http.ResponseWriter, r *http.Request) {
	if f.password != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != f.username || p != f.password {
			w.Header().Set("WWW-Authenticate", `Basic realm="opencode"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	path := r.URL.Path
	dir := r.URL.Query().Get("directory")
	hdrDir := r.Header.Get("x-opencode-directory")

	if path == "/global/event" || path == "/event" {
		f.handleSSE(w, r, path)
		return
	}

	switch {
	case r.Method == http.MethodGet && path == "/session":
		f.mu.Lock()
		list := make([]opencodeHTTPSessionInfo, 0, len(f.sessions))
		for _, s := range f.sessions {
			list = append(list, s)
		}
		f.mu.Unlock()
		writeJSON(w, list)
		return

	case r.Method == http.MethodPost && path == "/session":
		// Drain body first so net/http starts backgroundRead and propagates client cancel to r.Context().
		rawBody, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		hook := f.createSessionHook
		f.mu.Unlock()
		if hook != nil {
			hook(r)
			if r.Context().Err() != nil {
				return
			}
		}
		var body struct {
			ParentID string `json:"parentID"`
			Title    string `json:"title"`
		}
		_ = json.Unmarshal(rawBody, &body)
		f.mu.Lock()
		f.nextSessionN++
		id := fmt.Sprintf("ses_oc_%d", f.nextSessionN)
		info := opencodeHTTPSessionInfo{
			ID:        id,
			ParentID:  body.ParentID,
			Directory: dir,
			Title:     body.Title,
			Time:      opencodeSessionTime{Created: time.Now().UnixMilli(), Updated: time.Now().UnixMilli()},
		}
		f.sessions[id] = info
		if body.ParentID != "" {
			f.children[body.ParentID] = append(f.children[body.ParentID], info)
		}
		f.mu.Unlock()
		writeJSON(w, info)
		return

	case r.Method == http.MethodGet && path == "/session/status":
		f.mu.Lock()
		st := f.sessionStatuses
		f.mu.Unlock()
		if st == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, st)
		return

	case r.Method == http.MethodGet && path == "/permission":
		f.mu.Lock()
		f.listPermCalls++
		fail := false
		if f.listPermFailCount > 0 {
			f.listPermFailCount--
			fail = true
		}
		list := append([]opencodeHTTPPermission{}, f.pendingPerms...)
		f.mu.Unlock()
		if fail {
			http.Error(w, "temporary permission list failure", http.StatusInternalServerError)
			return
		}
		writeJSON(w, list)
		return

	case r.Method == http.MethodGet && path == "/question":
		f.mu.Lock()
		f.listQuestCalls++
		fail := false
		if f.listQuestFailCount > 0 {
			f.listQuestFailCount--
			fail = true
		}
		list := append([]opencodeHTTPQuestion{}, f.pendingQuests...)
		f.mu.Unlock()
		if fail {
			http.Error(w, "temporary question list failure", http.StatusInternalServerError)
			return
		}
		writeJSON(w, list)
		return

	case r.Method == http.MethodGet && path == "/provider":
		writeJSON(w, opencodeProviderList{
			All: []opencodeProviderInfo{
				{
					ID:   "anthropic",
					Name: "Anthropic",
					Models: map[string]opencodeProviderModel{
						"claude-sonnet-4-5": {ID: "claude-sonnet-4-5", Name: "Claude Sonnet 4.5", Reasoning: true},
					},
				},
			},
			Default:   map[string]string{"anthropic": "claude-sonnet-4-5"},
			Connected: []string{"anthropic"},
		})
		return

	case r.Method == http.MethodGet && path == "/agent":
		writeJSON(w, []opencodeAgentInfo{
			{Name: "build", Mode: "primary", Native: true},
			{Name: "plan", Mode: "primary", Native: true},
		})
		return

	case r.Method == http.MethodGet && path == "/command":
		writeJSON(w, []opencodeCommandInfo{
			{Name: "init", Description: "Initialize project"},
		})
		return
	}

	if strings.HasPrefix(path, "/session/") {
		rest := strings.TrimPrefix(path, "/session/")
		parts := strings.Split(rest, "/")
		sid := parts[0]

		if len(parts) == 1 && r.Method == http.MethodGet {
			f.mu.Lock()
			hook := f.getSessionHook
			f.mu.Unlock()
			if hook != nil {
				hook(r)
				if r.Context().Err() != nil {
					return
				}
			}
			f.mu.Lock()
			s, ok := f.sessions[sid]
			f.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, s)
			return
		}
		if len(parts) == 2 {
			action := parts[1]
			switch {
			case r.Method == http.MethodGet && action == "children":
				f.mu.Lock()
				kids := append([]opencodeHTTPSessionInfo{}, f.children[sid]...)
				f.mu.Unlock()
				writeJSON(w, kids)
				return

			case r.Method == http.MethodGet && action == "message":
				f.mu.Lock()
				f.listMessagesCalls++
				msgs := append([]opencodeHTTPMessage{}, f.messages[sid]...)
				f.mu.Unlock()
				writeJSON(w, msgs)
				return

			case r.Method == http.MethodPost && action == "prompt_async":
				rawBody, _ := io.ReadAll(r.Body)
				var req opencodePromptRequest
				_ = json.Unmarshal(rawBody, &req)
				f.mu.Lock()
				hook := f.promptAsyncHook
				f.mu.Unlock()
				if hook != nil {
					hook(r, req)
					if r.Context().Err() != nil {
						return
					}
				}
				rec := fakeOpencodeRecordedPrompt{
					SessionID: sid,
					Directory: dir,
					HeaderDir: hdrDir,
					Request:   req,
				}
				f.mu.Lock()
				f.prompts = append(f.prompts, rec)
				f.mu.Unlock()
				select {
				case f.promptCh <- rec:
				default:
				}
				w.WriteHeader(http.StatusNoContent)
				return

			case r.Method == http.MethodPost && action == "command":
				var req opencodeCommandRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				f.mu.Lock()
				f.lastCommand = req
				f.mu.Unlock()
				writeJSON(w, map[string]any{"info": map[string]any{"id": "msg_cmd"}, "parts": []any{}})
				return

			case r.Method == http.MethodPost && action == "abort":
				f.mu.Lock()
				f.aborts = append(f.aborts, sid)
				f.mu.Unlock()
				select {
				case f.abortCh <- sid:
				default:
				}
				writeJSON(w, true)
				return

			case r.Method == http.MethodPost && action == "fork":
				var body struct {
					MessageID string `json:"messageID"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				forked := opencodeHTTPSessionInfo{
					ID:        sid + "_fork",
					ParentID:  sid,
					Directory: dir,
					Title:     "Forked " + body.MessageID,
				}
				f.mu.Lock()
				f.sessions[forked.ID] = forked
				f.mu.Unlock()
				writeJSON(w, forked)
				return

			case r.Method == http.MethodGet && action == "diff":
				f.mu.Lock()
				diffs := append([]opencodeFileDiff{}, f.diffs...)
				f.mu.Unlock()
				writeJSON(w, diffs)
				return

			case r.Method == http.MethodPost && action == "revert":
				var req opencodeRevertRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				f.mu.Lock()
				f.lastRevert = req
				s := f.sessions[sid]
				s.ID = sid
				s.Revert = &opencodeSessionRevert{MessageID: req.MessageID, PartID: req.PartID}
				f.sessions[sid] = s
				f.mu.Unlock()
				writeJSON(w, s)
				return

			case r.Method == http.MethodPost && action == "unrevert":
				f.mu.Lock()
				f.unreverted = append(f.unreverted, sid)
				s := f.sessions[sid]
				s.ID = sid
				s.Revert = nil
				f.sessions[sid] = s
				f.mu.Unlock()
				writeJSON(w, s)
				return

			case r.Method == http.MethodPost && action == "summarize":
				var req opencodeSummarizeRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				f.mu.Lock()
				f.lastSummarize = req
				f.mu.Unlock()
				writeJSON(w, true)
				return

			case r.Method == http.MethodPost && action == "shell":
				var req opencodeShellRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				f.mu.Lock()
				f.lastShell = req
				f.mu.Unlock()
				writeJSON(w, map[string]any{"id": "msg_shell", "role": "assistant"})
				return

			case r.Method == http.MethodGet && action == "todo":
				f.mu.Lock()
				todos := append([]opencodeTodoItem{}, f.todos...)
				f.mu.Unlock()
				writeJSON(w, todos)
				return
			}
		}
		if len(parts) == 3 && parts[1] == "permissions" && r.Method == http.MethodPost {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec := fakeOpencodePermReply{Path: path, Directory: dir, Body: body}
			f.mu.Lock()
			f.permReplies = append(f.permReplies, rec)
			f.mu.Unlock()
			select {
			case f.permReplyCh <- rec:
			default:
			}
			writeJSON(w, true)
			return
		}
	}

	if strings.HasPrefix(path, "/permission/") && strings.HasSuffix(path, "/reply") && r.Method == http.MethodPost {
		f.mu.Lock()
		legacyOnly := f.legacyPermOnly
		fail := false
		if !legacyOnly {
			f.permReplyAttempts++
			if f.permReplyFailCount > 0 {
				f.permReplyFailCount--
				fail = true
			}
		}
		f.mu.Unlock()
		if legacyOnly {
			http.NotFound(w, r)
			return
		}
		if fail {
			http.Error(w, "temporary permission failure", http.StatusInternalServerError)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := fakeOpencodePermReply{Path: path, Directory: dir, Body: body}
		f.mu.Lock()
		f.permReplies = append(f.permReplies, rec)
		f.mu.Unlock()
		select {
		case f.permReplyCh <- rec:
		default:
		}
		writeJSON(w, true)
		return
	}

	if strings.HasPrefix(path, "/question/") && r.Method == http.MethodPost {
		rest := strings.TrimPrefix(path, "/question/")
		parts := strings.Split(rest, "/")
		if len(parts) == 2 {
			reqID, action := parts[0], parts[1]
			if action == "reply" || action == "reject" {
				f.mu.Lock()
				f.questionReplyAttempts++
				fail := false
				if f.questionReplyFailCnt > 0 {
					f.questionReplyFailCnt--
					fail = true
				}
				f.mu.Unlock()
				if fail {
					http.Error(w, "temporary question failure", http.StatusInternalServerError)
					return
				}
			}
			if action == "reply" {
				var body struct {
					Answers [][]string `json:"answers"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				rec := fakeOpencodeQuestionReply{RequestID: reqID, Answers: body.Answers}
				f.mu.Lock()
				f.questionReplies = append(f.questionReplies, rec)
				f.mu.Unlock()
				select {
				case f.questionReplyCh <- rec:
				default:
				}
				writeJSON(w, true)
				return
			}
			if action == "reject" {
				rec := fakeOpencodeQuestionReply{RequestID: reqID, Rejected: true}
				f.mu.Lock()
				f.questionReplies = append(f.questionReplies, rec)
				f.mu.Unlock()
				select {
				case f.questionReplyCh <- rec:
				default:
				}
				writeJSON(w, true)
				return
			}
		}
	}

	if strings.HasPrefix(path, "/tui/") && r.Method == http.MethodPost {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.tuiCalls = append(f.tuiCalls, path)
		f.tuiBodies[path] = body
		f.mu.Unlock()
		writeJSON(w, true)
		return
	}

	http.NotFound(w, r)
}

func (f *fakeOpencodeServer) handleSSE(w http.ResponseWriter, r *http.Request, path string) {
	f.mu.Lock()
	if f.sseStatus != 0 {
		st := f.sseStatus
		f.mu.Unlock()
		http.Error(w, http.StatusText(st), st)
		return
	}
	if path == "/global/event" && f.sseGlobal404 {
		f.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	f.sseConns++
	connNum := f.sseConns
	failFirst := f.sseFailOnce && connNum == 1
	ch := make(chan string, 64)
	if !failFirst {
		f.subs[ch] = struct{}{}
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	if path == "/global/event" {
		_, _ = fmt.Fprint(w, "data: {\"directory\":\"global\",\"payload\":{\"type\":\"server.connected\",\"properties\":{}}}\n\n")
	} else {
		_, _ = fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"properties\":{}}\n\n")
	}
	if fl != nil {
		fl.Flush()
	}
	if failFirst {
		return
	}

	select {
	case f.subReady <- struct{}{}:
	default:
	}

	defer func() {
		f.mu.Lock()
		delete(f.subs, ch)
		f.mu.Unlock()
	}()
	for {
		select {
		case <-r.Context().Done():
			return
		case frame, ok := <-ch:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
			if fl != nil {
				fl.Flush()
			}
		}
	}
}

func newTestOpencodeDriver(t *testing.T, e *orchEnv, srv *fakeOpencodeServer, nativeID string) (*OThread, *opencodeHTTPDriver) {
	t.Helper()
	th := &OThread{
		ID:        orchID("ot_"),
		Kind:      "driven",
		Agent:     "opencode",
		Cwd:       e.cwd,
		Status:    "idle",
		NativeID:  nativeID,
		CreatedAt: time.Now().UnixMilli(),
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := e.m.insertThread(th); err != nil {
		t.Fatalf("insertThread: %v", err)
	}
	drv := newOpencodeHTTPDriver(orchBase{m: e.m, id: th.ID}, th)
	drv.SetServerForTest(srv.URL(), srv.username, srv.password)
	e.m.mu.Lock()
	e.m.drivers[th.ID] = drv
	e.m.mu.Unlock()
	return th, drv
}

func waitPendingApproval(t *testing.T, s *ApprovalStore, kind string) *Approval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, pa := range s.pending {
			if kind == "" || pa.a.Kind == kind {
				snap := copyApproval(pa.a)
				s.mu.Unlock()
				return snap
			}
		}
		s.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending approval kind=%q", kind)
	return nil
}

func waitThreadStatus(t *testing.T, s *OrchStore, id, want string) *OThreadDetail {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d, err := s.ThreadDetail(id)
		if err == nil && d.Thread != nil && d.Thread.Status == want {
			return d
		}
		time.Sleep(20 * time.Millisecond)
	}
	d, _ := s.ThreadDetail(id)
	got := ""
	if d != nil && d.Thread != nil {
		got = d.Thread.Status
	}
	t.Fatalf("thread %s status = %q, want %q", id, got, want)
	return nil
}

func TestWave4OpencodeDriverStartResumeStreamSteerAbort(t *testing.T) {
	e := newOrchEnv(t)
	e.m.acpCancelGrace = 300 * time.Millisecond
	srv := newFakeOpencodeServer(t, "opencode", "ephemeral-secret-pass")

	th, drv := newTestOpencodeDriver(t, e, srv, "")
	if err := drv.SetModel("anthropic/claude-sonnet-4-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := drv.SetMode("plan"); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := drv.SetEffort("high"); err != nil {
		t.Fatalf("SetEffort: %v", err)
	}

	kind, err := drv.send("implement feature", nil)
	if err != nil || kind != "turn" {
		t.Fatalf("send = (%q, %v), want (turn, nil)", kind, err)
	}
	var firstPrompt fakeOpencodeRecordedPrompt
	select {
	case firstPrompt = <-srv.promptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first prompt_async")
	}
	if firstPrompt.Directory != e.cwd || firstPrompt.HeaderDir != e.cwd {
		t.Fatalf("directory scoping = (query=%q, header=%q), want %q", firstPrompt.Directory, firstPrompt.HeaderDir, e.cwd)
	}
	if firstPrompt.Request.Model == nil || firstPrompt.Request.Model.ProviderID != "anthropic" || firstPrompt.Request.Model.ModelID != "claude-sonnet-4-5" {
		t.Fatalf("model = %+v, want anthropic/claude-sonnet-4-5", firstPrompt.Request.Model)
	}
	if firstPrompt.Request.Agent != "plan" || firstPrompt.Request.Variant != "high" {
		t.Fatalf("agent/variant = (%q, %q), want (plan, high)", firstPrompt.Request.Agent, firstPrompt.Request.Variant)
	}
	sid := firstPrompt.SessionID

	// Mid-turn steering while active must use prompt_async and return "steer".
	steerKind, err := drv.send("focus on tests too", nil)
	if err != nil || steerKind != "steer" {
		t.Fatalf("mid-turn send = (%q, %v), want (steer, nil)", steerKind, err)
	}
	var steerPrompt fakeOpencodeRecordedPrompt
	select {
	case steerPrompt = <-srv.promptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for steer prompt_async")
	}
	if len(steerPrompt.Request.Parts) == 0 || steerPrompt.Request.Parts[0].Text != "focus on tests too" {
		t.Fatalf("steer parts = %+v", steerPrompt.Request.Parts)
	}
	if steerPrompt.Request.Variant != "high" || steerPrompt.Request.Agent != "plan" {
		t.Fatalf("steer agent/variant = (%q, %q)", steerPrompt.Request.Agent, steerPrompt.Request.Variant)
	}

	// Stream reasoning, text deltas, tool lifecycle, diff, and child subagent events.
	srv.push(e.cwd, "message.updated", map[string]any{
		"info": map[string]any{
			"id": "msg_a1", "sessionID": sid, "role": "assistant",
			"cost":   0.042,
			"tokens": map[string]any{"input": 100, "output": 40, "reasoning": 10, "cache": map[string]any{"read": 20, "write": 5}},
		},
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part":  map[string]any{"id": "prt_r1", "sessionID": sid, "messageID": "msg_a1", "type": "reasoning", "text": "Plan"},
		"delta": "Plan",
	})
	srv.push(e.cwd, "message.part.delta", map[string]any{
		"sessionID": sid, "messageID": "msg_a1", "partID": "prt_r1", "field": "reasoning", "delta": " first.",
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part":  map[string]any{"id": "prt_t1", "sessionID": sid, "messageID": "msg_a1", "type": "text", "text": "Hello"},
		"delta": "Hello",
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part":  map[string]any{"id": "prt_t1", "sessionID": sid, "messageID": "msg_a1", "type": "text", "text": "Hello world", "time": map[string]any{"end": 1234}},
		"delta": " world",
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part": map[string]any{
			"id": "prt_tool1", "sessionID": sid, "messageID": "msg_a1", "type": "tool", "tool": "bash", "callID": "call_1",
			"state": map[string]any{"status": "running", "input": map[string]any{"command": "go test ./..."}},
		},
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part": map[string]any{
			"id": "prt_tool1", "sessionID": sid, "messageID": "msg_a1", "type": "tool", "tool": "bash", "callID": "call_1",
			"state": map[string]any{"status": "completed", "input": map[string]any{"command": "go test ./..."}, "output": "PASS", "metadata": map[string]any{"exit": 0}},
		},
	})
	srv.push(e.cwd, "session.created", map[string]any{
		"info": map[string]any{"id": "ses_sub_1", "parentID": sid, "directory": e.cwd, "title": "Research helper"},
	})
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": "ses_sub_1"})
	srv.push(e.cwd, "session.diff", map[string]any{
		"sessionID": sid,
		"diff":      []map[string]any{{"file": "app.go", "before": "a", "after": "b\nc", "additions": 2, "deletions": 1}},
	})
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})

	detail := waitThreadStatus(t, e.store, th.ID, "idle")
	if detail.Thread.NativeID != sid {
		t.Fatalf("NativeID = %q, want %q", detail.Thread.NativeID, sid)
	}
	if len(detail.Runs) != 1 || detail.Runs[0].Status != "completed" || detail.Runs[0].Usage == nil {
		t.Fatalf("runs = %+v", detail.Runs)
	}
	if detail.Runs[0].Usage.InTokens != 125 || detail.Runs[0].Usage.OutTokens != 50 || detail.Runs[0].Usage.CachedIn != 20 {
		t.Fatalf("usage = %+v, want in=125 out=50 cached=20", detail.Runs[0].Usage)
	}

	var gotAgent, gotReason, gotCmd, gotDiff, gotSub bool
	for _, it := range detail.Items {
		switch it.Kind {
		case "agent":
			if it.Text == "Hello world" && it.Status == "completed" {
				gotAgent = true
			}
		case "reasoning":
			if it.Text == "Plan first." && it.Status == "completed" {
				gotReason = true
			}
		case "command":
			if it.Command == "go test ./..." && it.Output == "PASS" && it.Status == "completed" {
				gotCmd = true
			}
		case "fileChange":
			if len(it.Files) == 1 && it.Files[0].Path == "app.go" && it.Files[0].Add == 2 {
				gotDiff = true
			}
		case "task":
			if it.ChildID == "ses_sub_1" && it.Status == "completed" {
				gotSub = true
			}
		}
	}
	if !gotAgent || !gotReason || !gotCmd || !gotDiff || !gotSub {
		t.Fatalf("missing streamed items: agent=%v reason=%v cmd=%v diff=%v sub=%v items=%+v", gotAgent, gotReason, gotCmd, gotDiff, gotSub, detail.Items)
	}

	// Start a second turn and abort via Interrupt().
	if _, err := drv.send("long running work", nil); err != nil {
		t.Fatalf("second send: %v", err)
	}
	select {
	case <-srv.promptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second prompt_async")
	}
	if err := drv.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case abortedSID := <-srv.abortCh:
		if abortedSID != sid {
			t.Fatalf("aborted session = %q, want %q", abortedSID, sid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for POST /session/{id}/abort")
	}
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	afterAbort := waitThreadStatus(t, e.store, th.ID, "idle")
	if len(afterAbort.Runs) != 2 || afterAbort.Runs[1].Status != "interrupted" {
		t.Fatalf("second run status = %+v, want interrupted", afterAbort.Runs)
	}

	// Resume existing session on a new driver instance without creating a new session.
	srv.mu.Lock()
	srv.sessions["ses_resume_99"] = opencodeHTTPSessionInfo{ID: "ses_resume_99", Directory: e.cwd, Title: "Existing"}
	beforeCount := len(srv.sessions)
	srv.mu.Unlock()

	th2, drv2 := newTestOpencodeDriver(t, e, srv, "ses_resume_99")
	if _, err := drv2.send("continue", nil); err != nil {
		t.Fatalf("resume send: %v", err)
	}
	select {
	case p := <-srv.promptCh:
		if p.SessionID != "ses_resume_99" {
			t.Fatalf("resumed sessionID = %q, want ses_resume_99", p.SessionID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resumed prompt_async")
	}
	srv.mu.Lock()
	afterCount := len(srv.sessions)
	srv.mu.Unlock()
	if afterCount != beforeCount {
		t.Fatalf("resume created extra session: before=%d after=%d", beforeCount, afterCount)
	}
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": "ses_resume_99"})
	waitThreadStatus(t, e.store, th2.ID, "idle")
}

func TestWave4OpencodeDriverPermissions(t *testing.T) {
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "perm-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("run commands", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	prompt := <-srv.promptCh
	sid := prompt.SessionID

	cases := []struct {
		permID   string
		cmd      string
		always   string
		decision approvalDecision
		wantRep  string
		wantMsg  string
	}{
		{"perm_1", "ls -la", "ls *", approvalDecision{Behavior: "allow"}, "once", ""},
		{"perm_2", "git status", "git *", approvalDecision{Behavior: "allow", Always: true}, "always", ""},
		{"perm_3", "cat README.md", "cat *", approvalDecision{Behavior: "deny", Message: "not allowed"}, "reject", "not allowed"},
	}

	for _, tc := range cases {
		srv.push(e.cwd, "permission.asked", map[string]any{
			"id":         tc.permID,
			"sessionID":  sid,
			"permission": "bash",
			"patterns":   []string{tc.cmd},
			"always":     []string{tc.always},
			"metadata":   map[string]any{"command": tc.cmd},
		})
		ap := waitPendingApproval(t, e.appr, "permission")
		if _, code, err := e.appr.decide(ap.ID, tc.decision); err != nil {
			t.Fatalf("decide %s (%d): %v", tc.permID, code, err)
		}
		select {
		case rec := <-srv.permReplyCh:
			wantPath := "/permission/" + tc.permID + "/reply"
			if rec.Path != wantPath || rec.Body["reply"] != tc.wantRep {
				t.Fatalf("perm %s got (%q, %v), want (%q, %q)", tc.permID, rec.Path, rec.Body, wantPath, tc.wantRep)
			}
			if tc.wantMsg != "" && rec.Body["message"] != tc.wantMsg {
				t.Fatalf("perm %s message = %v, want %q", tc.permID, rec.Body["message"], tc.wantMsg)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for permission reply %s", tc.permID)
		}
	}

	// Verify legacy /session/{id}/permissions/{id} fallback when /permission/{id}/reply returns 404.
	srv.mu.Lock()
	srv.legacyPermOnly = true
	srv.mu.Unlock()
	cl := newOpencodeHTTPClient(srv.URL(), nil).WithBasicAuth(srv.username, srv.password).WithDirectory(e.cwd)
	if err := cl.ReplyPermission(context.Background(), sid, "perm_legacy", "once", ""); err != nil {
		t.Fatalf("ReplyPermission legacy fallback: %v", err)
	}
	rec := <-srv.permReplyCh
	wantLegacy := "/session/" + sid + "/permissions/perm_legacy"
	if rec.Path != wantLegacy || rec.Body["response"] != "once" {
		t.Fatalf("legacy fallback got (%q, %v), want (%q, once)", rec.Path, rec.Body, wantLegacy)
	}

	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	waitThreadStatus(t, e.store, th.ID, "idle")
}

func TestWave4OpencodeDriverQuestions(t *testing.T) {
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "q-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("ask preferences", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	sid := (<-srv.promptCh).SessionID

	// Multi-question prompt answered with single + multi-select choices.
	srv.push(e.cwd, "question.asked", map[string]any{
		"id":        "q_1",
		"sessionID": sid,
		"questions": []map[string]any{
			{
				"question": "Pick language",
				"header":   "Language",
				"options":  []map[string]any{{"label": "Go", "description": "Fast"}, {"label": "Rust", "description": "Safe"}},
			},
			{
				"question": "Select checks",
				"header":   "Checks",
				"multiple": true,
				"options":  []map[string]any{{"label": "Unit"}, {"label": "Integration"}},
			},
		},
	})
	ap := waitPendingApproval(t, e.appr, "question")
	if len(ap.Questions) != 2 {
		t.Fatalf("questions count = %d, want 2", len(ap.Questions))
	}
	if _, code, err := e.appr.decide(ap.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Pick language": "Go", "Select checks": "Unit, Integration"},
	}); err != nil {
		t.Fatalf("decide question (%d): %v", code, err)
	}
	qRec := <-srv.questionReplyCh
	wantAns := [][]string{{"Go"}, {"Unit", "Integration"}}
	if qRec.RequestID != "q_1" || qRec.Rejected || !reflect.DeepEqual(qRec.Answers, wantAns) {
		t.Fatalf("question reply = %+v, want answers=%v", qRec, wantAns)
	}

	// Second question rejected by user -> POST /question/{id}/reject.
	srv.push(e.cwd, "question.asked", map[string]any{
		"id":        "q_2",
		"sessionID": sid,
		"questions": []map[string]any{{"question": "Proceed?", "header": "Confirm"}},
	})
	ap2 := waitPendingApproval(t, e.appr, "question")
	if _, code, err := e.appr.decide(ap2.ID, approvalDecision{Behavior: "deny"}); err != nil {
		t.Fatalf("reject question (%d): %v", code, err)
	}
	qRec2 := <-srv.questionReplyCh
	if qRec2.RequestID != "q_2" || !qRec2.Rejected {
		t.Fatalf("question reject = %+v, want rejected=true", qRec2)
	}

	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	waitThreadStatus(t, e.store, th.ID, "idle")
}

func TestWave4OpencodeClientRoutesAndTUI(t *testing.T) {
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "routes-secret")
	ctx := context.Background()

	// Unauthenticated client must fail with 401.
	noAuth := newOpencodeHTTPClient(srv.URL(), nil)
	if _, err := noAuth.ListSessions(ctx); err == nil {
		t.Fatal("expected 401 error without Basic Auth")
	}

	_, drv := newTestOpencodeDriver(t, e, srv, "")
	if err := drv.SetModel("anthropic/claude-sonnet-4-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if err := drv.SetMode("build"); err != nil {
		t.Fatalf("SetMode: %v", err)
	}

	// Fork, Diff, Revert, Unrevert, Summarize, Shell, Todo, SessionChildren, SendCommand.
	forked, err := drv.Fork(ctx, "msg_10")
	if err != nil || forked == nil || !strings.HasSuffix(forked.ID, "_fork") {
		t.Fatalf("Fork = (%+v, %v)", forked, err)
	}
	diffs, err := drv.Diff(ctx, "msg_10")
	if err != nil || len(diffs) != 1 || diffs[0].File != "main.go" {
		t.Fatalf("Diff = (%+v, %v)", diffs, err)
	}
	rev, err := drv.Revert(ctx, "msg_10", "prt_2")
	if err != nil || rev == nil || rev.Revert == nil || rev.Revert.MessageID != "msg_10" {
		t.Fatalf("Revert = (%+v, %v)", rev, err)
	}
	unrev, err := drv.Unrevert(ctx)
	if err != nil || unrev == nil || unrev.Revert != nil {
		t.Fatalf("Unrevert = (%+v, %v)", unrev, err)
	}
	if err := drv.Summarize(ctx, "", "", true); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if _, err := drv.Shell(ctx, "echo hello"); err != nil {
		t.Fatalf("Shell: %v", err)
	}
	todos, err := drv.Todo(ctx)
	if err != nil || len(todos) != 1 || todos[0].ID != "t1" {
		t.Fatalf("Todo = (%+v, %v)", todos, err)
	}
	if _, err := drv.SendCommand(ctx, "init", "--force"); err != nil {
		t.Fatalf("SendCommand: %v", err)
	}

	// Seed a child session and query SessionChildren.
	cl := newOpencodeHTTPClient(srv.URL(), nil).WithBasicAuth(srv.username, srv.password).WithDirectory(e.cwd)
	drv.mu.Lock()
	parentSID := drv.sessionID
	drv.mu.Unlock()
	if _, err := cl.CreateSession(ctx, parentSID, "Child task"); err != nil {
		t.Fatalf("CreateSession child: %v", err)
	}
	kids, err := drv.SessionChildren(ctx)
	if err != nil || len(kids) != 1 || kids[0].ParentID != parentSID {
		t.Fatalf("SessionChildren = (%+v, %v)", kids, err)
	}

	srv.mu.Lock()
	gotSum, gotShell, gotCmd := srv.lastSummarize, srv.lastShell, srv.lastCommand
	srv.mu.Unlock()
	if gotSum.ProviderID != "anthropic" || gotSum.ModelID != "claude-sonnet-4-5" || !gotSum.Auto {
		t.Fatalf("Summarize payload = %+v", gotSum)
	}
	if gotShell.Command != "echo hello" || gotShell.Agent != "build" {
		t.Fatalf("Shell payload = %+v", gotShell)
	}
	if gotCmd.Command != "init" || gotCmd.Arguments != "--force" {
		t.Fatalf("SendCommand payload = %+v", gotCmd)
	}

	// Discovery routes: providers, agents, commands.
	provs, err := cl.ListProviders(ctx)
	if err != nil || len(provs.Connected) != 1 || provs.Connected[0] != "anthropic" {
		t.Fatalf("ListProviders = (%+v, %v)", provs, err)
	}
	agents, err := cl.ListAgents(ctx)
	if err != nil || len(agents) != 2 {
		t.Fatalf("ListAgents = (%+v, %v)", agents, err)
	}
	cmds, err := cl.ListCommands(ctx)
	if err != nil || len(cmds) != 1 || cmds[0].Name != "init" {
		t.Fatalf("ListCommands = (%+v, %v)", cmds, err)
	}

	// TUI remote control endpoints including /tui/submit-prompt and /tui/select-session.
	if err := cl.TUISelectSession(ctx, parentSID); err != nil {
		t.Fatalf("TUISelectSession: %v", err)
	}
	if err := cl.TUIAppendPrompt(ctx, "hello tui"); err != nil {
		t.Fatalf("TUIAppendPrompt: %v", err)
	}
	if err := cl.TUISubmitPrompt(ctx); err != nil {
		t.Fatalf("TUISubmitPrompt: %v", err)
	}
	if err := cl.TUIClearPrompt(ctx); err != nil {
		t.Fatalf("TUIClearPrompt: %v", err)
	}
	if err := cl.TUIExecuteCommand(ctx, "session_compact"); err != nil {
		t.Fatalf("TUIExecuteCommand: %v", err)
	}
	if err := cl.TUIShowToast(ctx, opencodeToastRequest{Title: "Done", Message: "Saved", Variant: "success"}); err != nil {
		t.Fatalf("TUIShowToast: %v", err)
	}

	srv.mu.Lock()
	tuiCalls := append([]string{}, srv.tuiCalls...)
	selBody := srv.tuiBodies["/tui/select-session"]
	srv.mu.Unlock()
	wantTUI := []string{"/tui/select-session", "/tui/append-prompt", "/tui/submit-prompt", "/tui/clear-prompt", "/tui/execute-command", "/tui/show-toast"}
	if !reflect.DeepEqual(tuiCalls, wantTUI) {
		t.Fatalf("tuiCalls = %v, want %v", tuiCalls, wantTUI)
	}
	if selBody["sessionID"] != parentSID {
		t.Fatalf("select-session body = %v, want %q", selBody, parentSID)
	}

	// StreamGlobalEvents reconnects after transient EOF and falls back to /event on 404.
	srv2 := newFakeOpencodeServer(t, "opencode", "sse-secret")
	srv2.mu.Lock()
	srv2.sseGlobal404 = true
	srv2.sseFailOnce = true
	srv2.mu.Unlock()
	cl2 := newOpencodeHTTPClient(srv2.URL(), nil).WithBasicAuth("opencode", "sse-secret").WithDirectory(e.cwd)
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	gotEv := make(chan opencodeSSEEvent, 4)
	go func() {
		_ = cl2.StreamGlobalEvents(sseCtx, func(ev opencodeSSEEvent) {
			if ev.Type == "session.idle" {
				gotEv <- ev
			}
		})
	}()
	srv2.waitSSE(t)
	srv2.push(e.cwd, "session.idle", map[string]any{"sessionID": "ses_reconn_2"})
	select {
	case ev := <-gotEv:
		if ocEventSessionID(ev) != "ses_reconn_2" {
			t.Fatalf("SSE event session = %q", ocEventSessionID(ev))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconnected SSE event")
	}
	sseCancel()
}

func TestWave4OpencodeWatchedDiscoveryAndSubagents(t *testing.T) {
	// Test on-disk parentID subagent linking from storage/session/.
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "session", "proj_alpha")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentJSON := `{"id":"ses_parent_w4","directory":"/tmp/proj","title":"Parent work","time":{"created":1000,"updated":2000}}`
	childJSON := `{"id":"ses_child_w4","parentID":"ses_parent_w4","directory":"/tmp/proj","title":"Subagent work","time":{"created":1500,"updated":2500}}`
	if err := os.WriteFile(filepath.Join(projDir, "ses_parent_w4.json"), []byte(parentJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "ses_child_w4.json"), []byte(childJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	links := scanOpencodeSessionLinks(filepath.Join(tmp, "session"))
	if len(links["ses_parent_w4"]) != 1 || links["ses_parent_w4"][0].ID != "ses_child_w4" {
		t.Fatalf("scanOpencodeSessionLinks = %+v", links)
	}
	children := opencodeSessionChildren("opencode:ses_parent_w4", filepath.Join(tmp, "session"))
	if len(children) != 1 || children[0].SessionID != "opencode:ses_child_w4" || children[0].LinkBasis != "parentID" {
		t.Fatalf("opencodeSessionChildren = %+v", children)
	}

	// Test watched HTTP helpers wired through opencodeHTTP.
	srv := newFakeOpencodeServer(t, "", "")
	st := NewStore()
	origMgr := opencodeHTTP
	mgr := newOpencodeHTTPManager()
	mgr.SetStore(st)
	opencodeHTTP = mgr
	t.Cleanup(func() {
		mgr.DetachServer(srv.URL())
		opencodeHTTP = origMgr
	})

	entry := mgr.AttachServer(srv.URL(), 12345, []opencodeHTTPSessionInfo{
		{ID: "ses_watched_1", Directory: tmp, Title: "Watched session"},
	})
	if !opencodeWatchedActive("opencode:ses_watched_1") {
		t.Fatal("expected opencodeWatchedActive true")
	}
	mgr.HandleEvent(entry, opencodeSSEEvent{
		Type: "permission.asked",
		Properties: map[string]any{
			"id": "wperm_1", "sessionID": "ses_watched_1", "permission": "bash", "patterns": []any{"ls"},
		},
	})
	if len(opencodeWatchedPendingPermissions("opencode:ses_watched_1")) != 1 {
		t.Fatal("expected 1 pending watched permission")
	}
	if err := opencodeWatchedReplyPermission("opencode:ses_watched_1", "wperm_1", "once", ""); err != nil {
		t.Fatalf("opencodeWatchedReplyPermission: %v", err)
	}
	if len(opencodeWatchedPendingPermissions("opencode:ses_watched_1")) != 0 {
		t.Fatal("expected permission removed after reply")
	}
	mgr.HandleEvent(entry, opencodeSSEEvent{
		Type: "question.asked",
		Properties: map[string]any{
			"id": "wq_1", "sessionID": "ses_watched_1",
			"questions": []any{map[string]any{"question": "Ready?"}},
		},
	})
	if len(opencodeWatchedPendingQuestions("opencode:ses_watched_1")) != 1 {
		t.Fatal("expected 1 pending watched question")
	}
	if err := opencodeWatchedReplyQuestion("opencode:ses_watched_1", "wq_1", [][]string{{"Yes"}}); err != nil {
		t.Fatalf("opencodeWatchedReplyQuestion: %v", err)
	}
	if err := opencodeWatchedRejectQuestion("opencode:ses_watched_1", "wq_2"); err != nil {
		t.Fatalf("opencodeWatchedRejectQuestion: %v", err)
	}
	if err := opencodeWatchedAbort("opencode:ses_watched_1"); err != nil {
		t.Fatalf("opencodeWatchedAbort: %v", err)
	}
	if err := opencodeWatchedTUISubmit("opencode:ses_watched_1", "status"); err != nil {
		t.Fatalf("opencodeWatchedTUISubmit: %v", err)
	}
}

func TestWave4ThreadPushOpencodePartWatching(t *testing.T) {
	tmp := t.TempDir()
	storage := filepath.Join(tmp, "storage")
	sesDir := filepath.Join(storage, "session", "proj1")
	msgDir := filepath.Join(storage, "message", "ses_tp_1")
	partDir := filepath.Join(storage, "part", "msg_1")
	for _, dir := range []string{sesDir, msgDir, partDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sesFile := filepath.Join(sesDir, "ses_tp_1.json")
	msgFile := filepath.Join(msgDir, "msg_1.json")
	partFile := filepath.Join(partDir, "prt_1.json")
	if err := os.WriteFile(sesFile, []byte(`{"id":"ses_tp_1","title":"Initial"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(msgFile, []byte(`{"id":"msg_1","sessionID":"ses_tp_1","role":"assistant"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partFile, []byte(`{"id":"prt_1","type":"text","text":"hel"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	origStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = origStore })

	st.Upsert(UpsertInput{
		Tool: ToolOpencode, SessionID: "ses_tp_1",
		TranscriptPath: msgDir, HasTranscript: true,
		State: StateRunning, HasState: true,
	})

	sig1 := threadParts("opencode:ses_tp_1")["items"]
	if sig1 == "" {
		t.Fatal("expected non-empty items signature for OpenCode session")
	}

	// Modify ONLY part/msg_1/prt_1.json (without touching message/ses_tp_1).
	t1 := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(partFile, []byte(`{"id":"prt_1","type":"text","text":"hello world streaming"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(partFile, t1, t1)

	sig2 := threadParts("opencode:ses_tp_1")["items"]
	if sig2 == sig1 {
		t.Fatalf("threadParts did not detect part/ file update: sig1=%q sig2=%q", sig1, sig2)
	}

	// Add a brand-new part file under part/msg_1/ without touching message/ses_tp_1.
	partFile2 := filepath.Join(partDir, "prt_2.json")
	if err := os.WriteFile(partFile2, []byte(`{"id":"prt_2","type":"tool","tool":"bash"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sig3 := threadParts("opencode:ses_tp_1")["items"]
	if sig3 == sig2 {
		t.Fatalf("threadParts did not detect new part/ file: sig2=%q sig3=%q", sig2, sig3)
	}

	// Update session metadata file under session/proj1/ses_tp_1.json.
	t2 := t1.Add(2 * time.Second)
	if err := os.WriteFile(sesFile, []byte(`{"id":"ses_tp_1","title":"Updated title"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sesFile, t2, t2)
	sig4 := threadParts("opencode:ses_tp_1")["items"]
	if sig4 == sig3 {
		t.Fatalf("threadParts did not detect session/ file update: sig3=%q sig4=%q", sig3, sig4)
	}
}

func waitPendingApprovalExcept(t *testing.T, s *ApprovalStore, kind, excludeID string) *Approval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, pa := range s.pending {
			if (kind == "" || pa.a.Kind == kind) && pa.a.ID != excludeID {
				snap := copyApproval(pa.a)
				s.mu.Unlock()
				return snap
			}
		}
		s.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending approval kind=%q excluding=%q", kind, excludeID)
	return nil
}

func waitOpencodePromptSent(t *testing.T, drv *opencodeHTTPDriver) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drv.mu.Lock()
		sent := drv.promptSent
		drv.mu.Unlock()
		if sent {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for opencode driver promptSent")
}

func TestWave4OpencodeInterruptColdStartAndSteerRace(t *testing.T) {
	// Case 1: Interrupt() during cold start cancels runCtx and never fires PromptAsync.
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "cold-start-secret")
	entered := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	stopHook := make(chan struct{})
	t.Cleanup(func() { close(stopHook) })
	srv.createSessionHook = func(r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-stopHook:
		}
	}

	th, drv := newTestOpencodeDriver(t, e, srv, "")
	kind, err := drv.send("cold start prompt", nil)
	if err != nil || kind != "turn" {
		t.Fatalf("cold start send = (%q, %v), want (turn, nil)", kind, err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CreateSession during cold start")
	}
	if err := drv.Interrupt(); err != nil {
		t.Fatalf("Interrupt during cold start: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("expected Interrupt to cancel in-flight CreateSession via runCtx")
	}
	detail := waitThreadStatus(t, e.store, th.ID, "idle")
	if len(detail.Runs) != 1 || detail.Runs[0].Status != "interrupted" {
		t.Fatalf("cold start runs = %+v, want 1 interrupted run", detail.Runs)
	}
	srv.mu.Lock()
	promptCount := len(srv.prompts)
	srv.mu.Unlock()
	if promptCount != 0 {
		t.Fatalf("PromptAsync dispatched %d times after cold-start Interrupt, want 0", promptCount)
	}

	// Case 2: Mid-turn steer whose active run finishes during ensureServer starts a new turn.
	e2 := newOrchEnv(t)
	srv2 := newFakeOpencodeServer(t, "opencode", "steer-race-secret")
	th2, drv2 := newTestOpencodeDriver(t, e2, srv2, "")

	kind1, err := drv2.send("first turn", nil)
	if err != nil || kind1 != "turn" {
		t.Fatalf("first send = (%q, %v), want (turn, nil)", kind1, err)
	}
	firstPrompt := <-srv2.promptCh
	sid := firstPrompt.SessionID
	waitOpencodePromptSent(t, drv2)

	inEnsure := make(chan struct{}, 1)
	releaseEnsure := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseEnsure) }) }
	t.Cleanup(release)
	srv2.mu.Lock()
	srv2.getSessionHook = func(r *http.Request) {
		select {
		case inEnsure <- struct{}{}:
		default:
		}
		<-releaseEnsure
	}
	srv2.mu.Unlock()

	drv2.mu.Lock()
	drv2.client = nil
	drv2.mu.Unlock()

	type sendRes struct {
		kind string
		err  error
	}
	resCh := make(chan sendRes, 1)
	go func() {
		k, err := drv2.send("second turn after idle", nil)
		resCh <- sendRes{kind: k, err: err}
	}()

	select {
	case <-inEnsure:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for steer send to enter ensureServer")
	}
	srv2.mu.Lock()
	srv2.getSessionHook = nil
	srv2.mu.Unlock()

	// Finish run 1 while the second send is waiting in ensureServer.
	srv2.push(e2.cwd, "session.idle", map[string]any{"sessionID": sid})
	waitThreadStatus(t, e2.store, th2.ID, "idle")
	release()

	res := <-resCh
	if res.err != nil || res.kind != "turn" {
		t.Fatalf("send after run finished during ensureServer = (%q, %v), want (turn, nil)", res.kind, res.err)
	}
	secondPrompt := <-srv2.promptCh
	if len(secondPrompt.Request.Parts) == 0 || secondPrompt.Request.Parts[0].Text != "second turn after idle" {
		t.Fatalf("second prompt parts = %+v", secondPrompt.Request.Parts)
	}
	srv2.push(e2.cwd, "session.idle", map[string]any{"sessionID": sid})
	finalDetail := waitThreadStatus(t, e2.store, th2.ID, "idle")
	if len(finalDetail.Runs) != 2 {
		t.Fatalf("runs count = %d, want 2 (runs=%+v)", len(finalDetail.Runs), finalDetail.Runs)
	}
	run1Users, run2Users := 0, 0
	for _, it := range finalDetail.Items {
		if it.Kind != "user" {
			continue
		}
		if it.RunID == finalDetail.Runs[0].ID {
			run1Users++
		} else if it.RunID == finalDetail.Runs[1].ID {
			run2Users++
		}
	}
	if run1Users != 1 || run2Users != 1 {
		t.Fatalf("user items per run = (run1=%d, run2=%d), want (1, 1)", run1Users, run2Users)
	}
}

func TestWave4OpencodeDescendantPermissionsAndQuestions(t *testing.T) {
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "descendant-secret")
	// Use legacy permission path so HTTP wire path proves the owning descendant sessionID.
	srv.legacyPermOnly = true
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("delegate to descendants", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	mainSID := (<-srv.promptCh).SessionID

	srv.push(e.cwd, "session.created", map[string]any{
		"info": map[string]any{"id": "ses_child_1", "parentID": mainSID, "directory": e.cwd, "title": "Child"},
	})
	srv.push(e.cwd, "session.created", map[string]any{
		"info": map[string]any{"id": "ses_grand_1", "parentID": "ses_child_1", "directory": e.cwd, "title": "Grandchild"},
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drv.mu.Lock()
		ok := drv.subagents["ses_child_1"] != nil && drv.subagents["ses_grand_1"] != nil
		drv.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drv.mu.Lock()
	if drv.subagents["ses_child_1"] == nil || drv.subagents["ses_grand_1"] == nil {
		drv.mu.Unlock()
		t.Fatal("expected both child and grandchild sessions to be tracked")
	}
	drv.mu.Unlock()

	// Child permission registers with child SessionID and replies to child session path.
	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_child", "sessionID": "ses_child_1",
		"permission": "bash", "patterns": []string{"echo child"},
	})
	apChild := waitPendingApproval(t, e.appr, "permission")
	if apChild.SessionID != "opencode:ses_child_1" {
		t.Fatalf("child approval SessionID = %q, want opencode:ses_child_1", apChild.SessionID)
	}
	if _, code, err := e.appr.decide(apChild.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide child perm (%d): %v", code, err)
	}
	recChild := <-srv.permReplyCh
	if recChild.Path != "/session/ses_child_1/permissions/perm_child" || recChild.Body["response"] != "once" {
		t.Fatalf("child perm reply = (%q, %v)", recChild.Path, recChild.Body)
	}

	// Grandchild permission registers with grandchild SessionID and replies to grandchild session path.
	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_grand", "sessionID": "ses_grand_1",
		"permission": "bash", "patterns": []string{"echo grand"}, "always": []string{"echo *"},
	})
	apGrand := waitPendingApproval(t, e.appr, "permission")
	if apGrand.SessionID != "opencode:ses_grand_1" {
		t.Fatalf("grandchild approval SessionID = %q, want opencode:ses_grand_1", apGrand.SessionID)
	}
	if _, code, err := e.appr.decide(apGrand.ID, approvalDecision{Behavior: "allow", Always: true}); err != nil {
		t.Fatalf("decide grandchild perm (%d): %v", code, err)
	}
	recGrand := <-srv.permReplyCh
	if recGrand.Path != "/session/ses_grand_1/permissions/perm_grand" || recGrand.Body["response"] != "always" {
		t.Fatalf("grandchild perm reply = (%q, %v)", recGrand.Path, recGrand.Body)
	}

	// Child and grandchild questions register with their owning descendant SessionID.
	srv.push(e.cwd, "question.asked", map[string]any{
		"id": "q_child", "sessionID": "ses_child_1",
		"questions": []map[string]any{{"question": "Child choice?", "header": "Child"}},
	})
	aqChild := waitPendingApproval(t, e.appr, "question")
	if aqChild.SessionID != "opencode:ses_child_1" {
		t.Fatalf("child question SessionID = %q, want opencode:ses_child_1", aqChild.SessionID)
	}
	if _, code, err := e.appr.decide(aqChild.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Child choice?": "Yes"},
	}); err != nil {
		t.Fatalf("decide child question (%d): %v", code, err)
	}
	qChild := <-srv.questionReplyCh
	if qChild.RequestID != "q_child" || qChild.Rejected || !reflect.DeepEqual(qChild.Answers, [][]string{{"Yes"}}) {
		t.Fatalf("child question reply = %+v", qChild)
	}

	srv.push(e.cwd, "question.asked", map[string]any{
		"id": "q_grand", "sessionID": "ses_grand_1",
		"questions": []map[string]any{{"question": "Grand choice?", "header": "Grand"}},
	})
	aqGrand := waitPendingApproval(t, e.appr, "question")
	if aqGrand.SessionID != "opencode:ses_grand_1" {
		t.Fatalf("grandchild question SessionID = %q, want opencode:ses_grand_1", aqGrand.SessionID)
	}
	if _, code, err := e.appr.decide(aqGrand.ID, approvalDecision{Behavior: "deny"}); err != nil {
		t.Fatalf("reject grandchild question (%d): %v", code, err)
	}
	qGrand := <-srv.questionReplyCh
	if qGrand.RequestID != "q_grand" || !qGrand.Rejected {
		t.Fatalf("grandchild question reject = %+v", qGrand)
	}

	// Unrelated sessions must still be ignored.
	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_unrelated", "sessionID": "ses_unrelated_99",
		"permission": "bash", "patterns": []string{"whoami"},
	})
	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_main_sentinel", "sessionID": mainSID,
		"permission": "bash", "patterns": []string{"pwd"},
	})
	apMain := waitPendingApproval(t, e.appr, "permission")
	if apMain.SessionID != "opencode:"+mainSID {
		t.Fatalf("sentinel approval SessionID = %q, want opencode:%s", apMain.SessionID, mainSID)
	}
	drv.mu.Lock()
	_, gotUnrelated := drv.pendingPerms["perm_unrelated"]
	drv.mu.Unlock()
	if gotUnrelated {
		t.Fatal("unrelated session permission must not register")
	}
	if _, code, err := e.appr.decide(apMain.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide sentinel (%d): %v", code, err)
	}
	<-srv.permReplyCh

	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": mainSID})
	waitThreadStatus(t, e.store, th.ID, "idle")
}

func TestWave4OpencodeApprovalReplyRetryAndReconcile(t *testing.T) {
	origBackoffs := opencodeReplyBackoffs
	opencodeReplyBackoffs = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	t.Cleanup(func() { opencodeReplyBackoffs = origBackoffs })

	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "retry-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("test retries", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	sid := (<-srv.promptCh).SessionID

	// Transient 500 on first two attempts retries and succeeds on attempt 3.
	srv.mu.Lock()
	srv.permReplyFailCount = 2
	srv.permReplyAttempts = 0
	srv.mu.Unlock()

	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_transient", "sessionID": sid,
		"permission": "bash", "patterns": []string{"ls"},
	})
	apTransient := waitPendingApproval(t, e.appr, "permission")
	if _, code, err := e.appr.decide(apTransient.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide transient perm (%d): %v", code, err)
	}
	select {
	case rec := <-srv.permReplyCh:
		if rec.Path != "/permission/perm_transient/reply" || rec.Body["reply"] != "once" {
			t.Fatalf("transient perm reply = (%q, %v)", rec.Path, rec.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retried permission reply")
	}
	srv.mu.Lock()
	attempts := srv.permReplyAttempts
	srv.mu.Unlock()
	if attempts != 3 {
		t.Fatalf("transient permission reply attempts = %d, want 3", attempts)
	}

	// Persistent 500 emits an error item, reconciles via GET /permission, and re-opens approval.
	srv.mu.Lock()
	srv.permReplyFailCount = 3
	srv.permReplyAttempts = 0
	srv.pendingPerms = []opencodeHTTPPermission{
		{ID: "perm_persist", SessionID: sid, Permission: "bash", Patterns: []string{"rm -f tmp"}},
	}
	srv.mu.Unlock()

	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_persist", "sessionID": sid,
		"permission": "bash", "patterns": []string{"rm -f tmp"},
	})
	apFirst := waitPendingApproval(t, e.appr, "permission")
	if _, code, err := e.appr.decide(apFirst.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide persistent perm first attempt (%d): %v", code, err)
	}
	apReopened := waitPendingApprovalExcept(t, e.appr, "permission", apFirst.ID)
	if apReopened.SessionID != "opencode:"+sid {
		t.Fatalf("reopened perm SessionID = %q, want opencode:%s", apReopened.SessionID, sid)
	}

	det, err := e.store.ThreadDetail(th.ID)
	if err != nil {
		t.Fatalf("ThreadDetail: %v", err)
	}
	foundPermErr := false
	for _, it := range det.Items {
		if it.Kind == "error" && strings.Contains(it.Text, "perm_persist") {
			foundPermErr = true
			break
		}
	}
	if !foundPermErr {
		t.Fatalf("expected error item for failed perm_persist reply, items=%+v", det.Items)
	}

	if _, code, err := e.appr.decide(apReopened.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide reopened perm (%d): %v", code, err)
	}
	select {
	case rec := <-srv.permReplyCh:
		if rec.Path != "/permission/perm_persist/reply" {
			t.Fatalf("reopened perm reply path = %q", rec.Path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reopened permission reply")
	}

	// Persistent 500 on question reply reconciles via GET /question and re-opens the question.
	srv.mu.Lock()
	srv.questionReplyFailCnt = 3
	srv.questionReplyAttempts = 0
	srv.pendingQuests = []opencodeHTTPQuestion{
		{ID: "q_persist", SessionID: sid, Questions: []opencodeQuestionInfo{{Question: "Retry?", Header: "Retry"}}},
	}
	srv.mu.Unlock()

	srv.push(e.cwd, "question.asked", map[string]any{
		"id": "q_persist", "sessionID": sid,
		"questions": []map[string]any{{"question": "Retry?", "header": "Retry"}},
	})
	aqFirst := waitPendingApproval(t, e.appr, "question")
	if _, code, err := e.appr.decide(aqFirst.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Retry?": "Yes"},
	}); err != nil {
		t.Fatalf("decide persistent question first attempt (%d): %v", code, err)
	}
	aqReopened := waitPendingApprovalExcept(t, e.appr, "question", aqFirst.ID)
	if _, code, err := e.appr.decide(aqReopened.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Retry?": "Yes"},
	}); err != nil {
		t.Fatalf("decide reopened question (%d): %v", code, err)
	}
	select {
	case qRec := <-srv.questionReplyCh:
		if qRec.RequestID != "q_persist" || !reflect.DeepEqual(qRec.Answers, [][]string{{"Yes"}}) {
			t.Fatalf("reopened question reply = %+v", qRec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reopened question reply")
	}

	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	waitThreadStatus(t, e.store, th.ID, "idle")
}

func TestWave4OpencodeSSEInitialFailureAndReconnectReconcile(t *testing.T) {
	// Initial SSE 401 and 403 must return an error from startSSE and prevent PromptAsync.
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("initial_sse_%d", status), func(t *testing.T) {
			e := newOrchEnv(t)
			srv := newFakeOpencodeServer(t, "opencode", "sse-auth-secret")
			srv.sseStatus = status
			th, drv := newTestOpencodeDriver(t, e, srv, "")

			cl := newOpencodeHTTPClient(srv.URL(), nil).WithBasicAuth(srv.username, srv.password).WithDirectory(e.cwd)
			err := drv.startSSE(context.Background(), cl)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d", status)) {
				t.Fatalf("startSSE error = %v, want status %d error", err, status)
			}

			if _, err := drv.send("must not run blind", nil); err != nil {
				t.Fatalf("send: %v", err)
			}
			det := waitThreadStatus(t, e.store, th.ID, "error")
			if len(det.Runs) != 1 || det.Runs[0].Status != "failed" {
				t.Fatalf("runs = %+v, want 1 failed run", det.Runs)
			}
			srv.mu.Lock()
			prompts := len(srv.prompts)
			srv.mu.Unlock()
			if prompts != 0 {
				t.Fatalf("PromptAsync called %d times despite SSE %d failure, want 0", prompts, status)
			}
		})
	}

	// Disconnect + reconnect reconciles missed permission.asked, descendants, and session.idle.
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "sse-reconn-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("reconnect reconcile", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	srv.waitSSE(t)
	sid := (<-srv.promptCh).SessionID
	waitOpencodePromptSent(t, drv)

	// Simulate missed permission and descendant sessions created during disconnect while busy.
	srv.mu.Lock()
	srv.sessions["ses_reconn_child"] = opencodeHTTPSessionInfo{ID: "ses_reconn_child", ParentID: sid, Directory: e.cwd, Title: "Reconn child"}
	srv.sessions["ses_reconn_grand"] = opencodeHTTPSessionInfo{ID: "ses_reconn_grand", ParentID: "ses_reconn_child", Directory: e.cwd, Title: "Reconn grand"}
	srv.pendingPerms = []opencodeHTTPPermission{
		{ID: "perm_missed", SessionID: sid, Permission: "bash", Patterns: []string{"git diff"}},
	}
	srv.sessionStatuses = map[string]opencodeSessionStatus{
		sid: {Type: "busy"},
	}
	srv.mu.Unlock()

	srv.dropAllSSE()
	srv.waitSSE(t)

	ap := waitPendingApproval(t, e.appr, "permission")
	if ap.SessionID != "opencode:"+sid || ap.ToolName != "bash" {
		t.Fatalf("reconciled approval = (%q, %q), want (opencode:%s, bash)", ap.SessionID, ap.ToolName, sid)
	}
	if _, code, err := e.appr.decide(ap.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide reconciled perm (%d): %v", code, err)
	}
	select {
	case rec := <-srv.permReplyCh:
		if rec.Path != "/permission/perm_missed/reply" {
			t.Fatalf("reconciled perm reply path = %q", rec.Path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconciled permission reply")
	}

	drv.mu.Lock()
	grandTracked := drv.subagents["ses_reconn_grand"] != nil
	drv.mu.Unlock()
	if !grandTracked {
		t.Fatal("expected reconnect reconciliation to discover grandchild session")
	}

	// Simulate missed session.idle during disconnect; reconnect must settle the turn.
	srv.mu.Lock()
	srv.pendingPerms = nil
	srv.sessionStatuses = map[string]opencodeSessionStatus{
		sid: {Type: "idle"},
	}
	srv.mu.Unlock()

	srv.dropAllSSE()
	srv.waitSSE(t)

	settled := waitThreadStatus(t, e.store, th.ID, "idle")
	if len(settled.Runs) != 1 || settled.Runs[0].Status != "completed" {
		t.Fatalf("reconciled turn runs = %+v, want 1 completed run", settled.Runs)
	}
}

func TestWave4OpencodeReadOnlyAndModeNormalization(t *testing.T) {
	cases := []struct {
		mode     string
		readOnly bool
		want     string
		ok       bool
	}{
		{"", false, "build", true},
		{"build", false, "build", true},
		{" BUILD ", false, "build", true},
		{"manual", false, "build", true},
		{"acceptEdits", false, "build", true},
		{"acceptedits", false, "build", true},
		{"default", false, "build", true},
		{"plan", false, "plan", true},
		{" PLAN ", false, "plan", true},
		{"bogus", false, "", false},
		{"auto", false, "", false},
		{"", true, "plan", true},
		{"plan", true, "plan", true},
		{" PLAN ", true, "plan", true},
		{"build", true, "", false},
		{"manual", true, "", false},
		{"acceptEdits", true, "", false},
		{"default", true, "", false},
		{"bogus", true, "", false},
	}
	for _, tc := range cases {
		got, err := normalizeOpencodeMode(tc.mode, tc.readOnly)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Fatalf("normalizeOpencodeMode(%q, %v) = (%q, %v), want (%q, nil)", tc.mode, tc.readOnly, got, err, tc.want)
			}
		} else if err == nil {
			t.Fatalf("normalizeOpencodeMode(%q, %v) = %q, want error", tc.mode, tc.readOnly, got)
		}
	}

	// Pre-Wave 4 threads storing manual/acceptEdits normalize cleanly in newOpencodeHTTPDriver.
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "ro-mode-secret")

	for _, legacyMode := range []string{"manual", "acceptEdits", "default"} {
		legacyTh := &OThread{
			ID:             orchID("ot_"),
			Kind:           "driven",
			Agent:          "opencode",
			Cwd:            e.cwd,
			PermissionMode: legacyMode,
			Status:         "idle",
			CreatedAt:      time.Now().UnixMilli(),
			UpdatedAt:      time.Now().UnixMilli(),
		}
		if err := e.m.insertThread(legacyTh); err != nil {
			t.Fatalf("insertThread(%s): %v", legacyMode, err)
		}
		drv := newOpencodeHTTPDriver(orchBase{m: e.m, id: legacyTh.ID}, legacyTh)
		if drv.agent != "build" {
			t.Fatalf("legacy %q driver agent = %q, want build", legacyMode, drv.agent)
		}
		req := drv.buildPromptRequest([]opencodePromptPart{{Type: "text", Text: "hi"}})
		if req.Agent != "build" {
			t.Fatalf("legacy %q prompt agent = %q, want build", legacyMode, req.Agent)
		}
		if err := drv.SetMode("bogus"); err == nil {
			t.Fatalf("SetMode(bogus) on %s thread expected error", legacyMode)
		}
		if err := drv.SetMode("acceptEdits"); err != nil {
			t.Fatalf("SetMode(acceptEdits): %v", err)
		}
		updated, err := e.store.Thread(legacyTh.ID)
		if err != nil || updated.PermissionMode != "build" {
			t.Fatalf("persisted PermissionMode = (%q, %v), want build", updated.PermissionMode, err)
		}
	}

	// Read-only thread normalizes legacy mode to plan, rejects writable SetMode, and forces Agent=plan.
	roTh := &OThread{
		ID:             orchID("ot_"),
		Kind:           "driven",
		Agent:          "opencode",
		Cwd:            e.cwd,
		Workspace:      "read-only",
		PermissionMode: "manual",
		Status:         "idle",
		CreatedAt:      time.Now().UnixMilli(),
		UpdatedAt:      time.Now().UnixMilli(),
	}
	if err := e.m.insertThread(roTh); err != nil {
		t.Fatalf("insertThread read-only: %v", err)
	}
	roDrv := newOpencodeHTTPDriver(orchBase{m: e.m, id: roTh.ID}, roTh)
	roDrv.SetServerForTest(srv.URL(), srv.username, srv.password)
	if roDrv.agent != "plan" {
		t.Fatalf("read-only driver agent = %q, want plan", roDrv.agent)
	}
	if err := roDrv.SetMode("build"); err == nil {
		t.Fatal("read-only SetMode(build) expected error")
	}
	if err := roDrv.SetMode("manual"); err == nil {
		t.Fatal("read-only SetMode(manual) expected error")
	}
	if err := roDrv.SetMode("bogus"); err == nil {
		t.Fatal("read-only SetMode(bogus) expected error")
	}
	if err := roDrv.SetMode("plan"); err != nil {
		t.Fatalf("read-only SetMode(plan): %v", err)
	}

	// Force d.agent to build in memory and verify buildPromptRequest and wire request still send plan.
	roDrv.mu.Lock()
	roDrv.agent = "build"
	roDrv.mu.Unlock()
	if req := roDrv.buildPromptRequest([]opencodePromptPart{{Type: "text", Text: "check"}}); req.Agent != "plan" {
		t.Fatalf("read-only buildPromptRequest agent = %q, want plan", req.Agent)
	}
	if _, err := roDrv.send("inspect safely", nil); err != nil {
		t.Fatalf("read-only send: %v", err)
	}
	var gotPrompt fakeOpencodeRecordedPrompt
	select {
	case gotPrompt = <-srv.promptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for read-only prompt_async")
	}
	if gotPrompt.Request.Agent != "plan" {
		t.Fatalf("read-only wire prompt agent = %q, want plan", gotPrompt.Request.Agent)
	}
	waitOpencodePromptSent(t, roDrv)
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": gotPrompt.SessionID})
	waitThreadStatus(t, e.store, roTh.ID, "idle")
}

func TestWave4OpencodeApprovalTransientListErrorKeepsPending(t *testing.T) {
	origReply := opencodeReplyBackoffs
	origRecMin := opencodeReconcileMinBackoff
	origRecMax := opencodeReconcileMaxBackoff
	opencodeReplyBackoffs = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	opencodeReconcileMinBackoff = 15 * time.Millisecond
	opencodeReconcileMaxBackoff = 40 * time.Millisecond
	t.Cleanup(func() {
		opencodeReplyBackoffs = origReply
		opencodeReconcileMinBackoff = origRecMin
		opencodeReconcileMaxBackoff = origRecMax
	})

	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "list-err-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("run with flaky list endpoints", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	sid := (<-srv.promptCh).SessionID
	waitOpencodePromptSent(t, drv)

	// Verify permissionStillPending / questionStillPending return known=false on HTTP 500.
	cl := newOpencodeHTTPClient(srv.URL(), nil).WithBasicAuth(srv.username, srv.password).WithDirectory(e.cwd)
	srv.mu.Lock()
	srv.listPermFailCount = 1
	srv.listQuestFailCount = 1
	srv.mu.Unlock()
	if still, known := drv.permissionStillPending(context.Background(), cl, "perm_x"); still || known {
		t.Fatalf("permissionStillPending on 500 = (%v, %v), want (false, false)", still, known)
	}
	if still, known := drv.questionStillPending(context.Background(), cl, "q_x"); still || known {
		t.Fatalf("questionStillPending on 500 = (%v, %v), want (false, false)", still, known)
	}

	// Case 1: Permission reply fails + GET /permission returns 500 twice, then confirms still pending.
	srv.mu.Lock()
	srv.permReplyFailCount = 3
	srv.listPermFailCount = 2
	srv.listPermCalls = 0
	srv.pendingPerms = []opencodeHTTPPermission{
		{ID: "perm_flaky", SessionID: sid, Permission: "bash", Patterns: []string{"echo hi"}},
	}
	srv.mu.Unlock()

	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_flaky", "sessionID": sid,
		"permission": "bash", "patterns": []string{"echo hi"},
	})
	apFirst := waitPendingApproval(t, e.appr, "permission")
	if _, code, err := e.appr.decide(apFirst.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide perm_flaky first (%d): %v", code, err)
	}
	apReopened := waitPendingApprovalExcept(t, e.appr, "permission", apFirst.ID)

	// Wait for reconciliation retries to run and confirm the permission stays tracked.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		calls := srv.listPermCalls
		srv.mu.Unlock()
		if calls >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drv.mu.Lock()
	_, permStillTracked := drv.pendingPerms["perm_flaky"]
	drv.mu.Unlock()
	if !permStillTracked {
		t.Fatal("pendingPerms dropped perm_flaky after transient ListPermissions 500")
	}
	if _, code, err := e.appr.decide(apReopened.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide perm_flaky reopened (%d): %v", code, err)
	}
	select {
	case rec := <-srv.permReplyCh:
		if rec.Path != "/permission/perm_flaky/reply" {
			t.Fatalf("perm_flaky reply path = %q", rec.Path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reopened perm_flaky reply")
	}

	// Case 2: Permission reply fails + GET /permission returns 500 twice, then confirms resolved ([]).
	srv.mu.Lock()
	srv.permReplyFailCount = 3
	srv.listPermFailCount = 2
	srv.listPermCalls = 0
	srv.pendingPerms = nil
	srv.mu.Unlock()

	srv.push(e.cwd, "permission.asked", map[string]any{
		"id": "perm_resolved_later", "sessionID": sid,
		"permission": "bash", "patterns": []string{"pwd"},
	})
	apResFirst := waitPendingApproval(t, e.appr, "permission")
	if _, code, err := e.appr.decide(apResFirst.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("decide perm_resolved_later (%d): %v", code, err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drv.mu.Lock()
		_, still := drv.pendingPerms["perm_resolved_later"]
		drv.mu.Unlock()
		if !still {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drv.mu.Lock()
	_, stillAfterConfirm := drv.pendingPerms["perm_resolved_later"]
	drv.mu.Unlock()
	if stillAfterConfirm {
		t.Fatal("expected perm_resolved_later to close once ListPermissions confirmed resolution")
	}
	srv.mu.Lock()
	resListCalls := srv.listPermCalls
	srv.mu.Unlock()
	if resListCalls < 3 {
		t.Fatalf("ListPermissions calls for resolved-later perm = %d, want >= 3", resListCalls)
	}

	// Case 3: Question reply fails + GET /question returns 500 twice, then confirms still pending.
	srv.mu.Lock()
	srv.questionReplyFailCnt = 3
	srv.listQuestFailCount = 2
	srv.listQuestCalls = 0
	srv.pendingQuests = []opencodeHTTPQuestion{
		{ID: "q_flaky", SessionID: sid, Questions: []opencodeQuestionInfo{{Question: "Continue?", Header: "Confirm"}}},
	}
	srv.mu.Unlock()

	srv.push(e.cwd, "question.asked", map[string]any{
		"id": "q_flaky", "sessionID": sid,
		"questions": []map[string]any{{"question": "Continue?", "header": "Confirm"}},
	})
	aqFirst := waitPendingApproval(t, e.appr, "question")
	if _, code, err := e.appr.decide(aqFirst.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Continue?": "Yes"},
	}); err != nil {
		t.Fatalf("decide q_flaky first (%d): %v", code, err)
	}
	aqReopened := waitPendingApprovalExcept(t, e.appr, "question", aqFirst.ID)

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		calls := srv.listQuestCalls
		srv.mu.Unlock()
		if calls >= 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	drv.mu.Lock()
	_, qStillTracked := drv.pendingQuests["q_flaky"]
	drv.mu.Unlock()
	if !qStillTracked {
		t.Fatal("pendingQuests dropped q_flaky after transient ListQuestions 500")
	}
	if _, code, err := e.appr.decide(aqReopened.ID, approvalDecision{
		Behavior: "allow",
		Answers:  map[string]string{"Continue?": "Yes"},
	}); err != nil {
		t.Fatalf("decide q_flaky reopened (%d): %v", code, err)
	}
	select {
	case qRec := <-srv.questionReplyCh:
		if qRec.RequestID != "q_flaky" || !reflect.DeepEqual(qRec.Answers, [][]string{{"Yes"}}) {
			t.Fatalf("q_flaky reply = %+v", qRec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reopened q_flaky reply")
	}

	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	waitThreadStatus(t, e.store, th.ID, "idle")
}

func TestWave4OpencodeSSEReconnectReplaysMessagesAndErrors(t *testing.T) {
	// Subcase A: SSE disconnect misses assistant text, reasoning, tool output, patch, and final usage.
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "replay-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	if _, err := drv.send("replay missed turn", nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	srv.waitSSE(t)
	sid := (<-srv.promptCh).SessionID
	waitOpencodePromptSent(t, drv)

	// Stream partial state before SSE disconnects so reconnect replay must deduplicate.
	srv.push(e.cwd, "message.updated", map[string]any{
		"info": map[string]any{
			"id": "msg_a1", "sessionID": sid, "role": "assistant",
			"tokens": map[string]any{"input": 50, "output": 10},
		},
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part":  map[string]any{"id": "prt_seen", "sessionID": sid, "messageID": "msg_a1", "type": "text", "text": "Already seen", "time": map[string]any{"end": 100}},
		"delta": "Already seen",
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part":  map[string]any{"id": "prt_partial", "sessionID": sid, "messageID": "msg_a1", "type": "text", "text": "Hello"},
		"delta": "Hello",
	})
	srv.push(e.cwd, "message.part.updated", map[string]any{
		"part": map[string]any{
			"id": "prt_tool_run", "sessionID": sid, "messageID": "msg_a1", "type": "tool", "tool": "bash", "callID": "call_r1",
			"state": map[string]any{"status": "running", "input": map[string]any{"command": "go test ./..."}},
		},
	})

	// Wait until pre-disconnect parts are tracked by the driver.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drv.mu.Lock()
		ok := drv.parts["prt_seen"] != nil && drv.parts["prt_partial"] != nil && drv.parts["tool:call_r1"] != nil
		drv.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	srv.mu.Lock()
	srv.messages[sid] = []opencodeHTTPMessage{
		{
			Info:  opencodeMessageInfo{ID: "msg_u1", SessionID: sid, Role: "user"},
			Parts: []opencodeMessagePart{{ID: "prt_u1", MessageID: "msg_u1", Type: "text", Text: "replay missed turn"}},
		},
		{
			Info: opencodeMessageInfo{
				ID:        "msg_a1",
				SessionID: sid,
				Role:      "assistant",
				Cost:      0.08,
				Tokens: &opencodeMessageTokens{
					Input:     150,
					Output:    60,
					Reasoning: 10,
					Cache:     opencodeTokenCache{Read: 30, Write: 5},
				},
			},
			Parts: []opencodeMessagePart{
				{ID: "prt_seen", MessageID: "msg_a1", Type: "text", Text: "Already seen", Time: opencodePartTime{End: 100}},
				{ID: "prt_partial", MessageID: "msg_a1", Type: "text", Text: "Hello world", Time: opencodePartTime{End: 200}},
				{ID: "prt_reason", MessageID: "msg_a1", Type: "reasoning", Text: "Missed thought", Time: opencodePartTime{End: 250}},
				{ID: "prt_missed", MessageID: "msg_a1", Type: "text", Text: "Missed answer", Time: opencodePartTime{End: 300}},
				{
					ID: "prt_tool_run", MessageID: "msg_a1", Type: "tool", Tool: "bash", CallID: "call_r1",
					State: &opencodeToolState{
						Status:   "completed",
						Input:    map[string]any{"command": "go test ./..."},
						Output:   "PASS",
						Metadata: map[string]any{"exit": float64(0)},
					},
				},
				{
					ID: "prt_tool_new", MessageID: "msg_a1", Type: "tool", Tool: "read", CallID: "call_r2",
					State: &opencodeToolState{
						Status: "completed",
						Input:  map[string]any{"filePath": "main.go"},
						Output: "package main",
					},
				},
				{ID: "prt_patch_1", MessageID: "msg_a1", Type: "patch", Files: []string{"a.go"}},
			},
		},
	}
	srv.sessionStatuses = map[string]opencodeSessionStatus{
		sid: {Type: "idle"},
	}
	srv.mu.Unlock()

	srv.dropAllSSE()
	srv.waitSSE(t)

	settled := waitThreadStatus(t, e.store, th.ID, "idle")
	srv.mu.Lock()
	msgCalls := srv.listMessagesCalls
	srv.mu.Unlock()
	if msgCalls < 1 {
		t.Fatalf("GET /session/{id}/message calls = %d, want >= 1", msgCalls)
	}
	if len(settled.Runs) != 1 || settled.Runs[0].Status != "completed" || settled.Runs[0].Usage == nil {
		t.Fatalf("runs = %+v, want 1 completed run with usage", settled.Runs)
	}
	u := settled.Runs[0].Usage
	if u.InTokens != 185 || u.OutTokens != 70 || u.CachedIn != 30 || u.CostUSD != 0.08 {
		t.Fatalf("usage = %+v, want in=185 out=70 cached=30 cost=0.08", u)
	}

	seenCount, partialCount, missedCount, reasonCount, cmdCount, toolCount, patchCount := 0, 0, 0, 0, 0, 0, 0
	for _, it := range settled.Items {
		switch it.Kind {
		case "agent":
			switch it.Text {
			case "Already seen":
				seenCount++
			case "Hello world":
				partialCount++
			case "Missed answer":
				missedCount++
			}
		case "reasoning":
			if it.Text == "Missed thought" && it.Status == "completed" {
				reasonCount++
			}
		case "command":
			if it.Command == "go test ./..." && it.Output == "PASS" && it.Status == "completed" && it.ExitCode != nil && *it.ExitCode == 0 {
				cmdCount++
			}
		case "tool":
			if it.Output == "package main" && it.Status == "completed" {
				toolCount++
			}
		case "fileChange":
			if len(it.Files) == 1 && it.Files[0].Path == "a.go" {
				patchCount++
			}
		}
	}
	if seenCount != 1 || partialCount != 1 || missedCount != 1 || reasonCount != 1 || cmdCount != 1 || toolCount != 1 || patchCount != 1 {
		t.Fatalf("replayed item counts = (seen=%d partial=%d missed=%d reason=%d cmd=%d tool=%d patch=%d), want all 1; items=%+v",
			seenCount, partialCount, missedCount, reasonCount, cmdCount, toolCount, patchCount, settled.Items)
	}

	// Subcase B: Last assistant message has an error -> reconnect settles run as failed instead of completed.
	e2 := newOrchEnv(t)
	srv2 := newFakeOpencodeServer(t, "opencode", "replay-err-secret")
	th2, drv2 := newTestOpencodeDriver(t, e2, srv2, "")

	if _, err := drv2.send("trigger missed error", nil); err != nil {
		t.Fatalf("send err turn: %v", err)
	}
	srv2.waitSSE(t)
	sid2 := (<-srv2.promptCh).SessionID
	waitOpencodePromptSent(t, drv2)

	srv2.mu.Lock()
	srv2.messages[sid2] = []opencodeHTTPMessage{
		{Info: opencodeMessageInfo{ID: "msg_u_err", SessionID: sid2, Role: "user"}},
		{
			Info: opencodeMessageInfo{
				ID:        "msg_a_err",
				SessionID: sid2,
				Role:      "assistant",
				Error:     map[string]any{"name": "APIError", "data": map[string]any{"message": "provider rate limit exceeded"}},
				Tokens:    &opencodeMessageTokens{Input: 20, Output: 5},
			},
			Parts: []opencodeMessagePart{
				{ID: "prt_err_txt", MessageID: "msg_a_err", Type: "text", Text: "Partial before error", Time: opencodePartTime{End: 50}},
			},
		},
	}
	srv2.sessionStatuses = map[string]opencodeSessionStatus{
		sid2: {Type: "idle"},
	}
	srv2.mu.Unlock()

	srv2.dropAllSSE()
	srv2.waitSSE(t)

	errSettled := waitThreadStatus(t, e2.store, th2.ID, "idle")
	if len(errSettled.Runs) != 1 || errSettled.Runs[0].Status != "failed" {
		t.Fatalf("error reconnect runs = %+v, want 1 failed run", errSettled.Runs)
	}
	foundErrItem := false
	for _, it := range errSettled.Items {
		if it.Kind == "error" && strings.Contains(it.Text, "provider rate limit exceeded") {
			foundErrItem = true
			break
		}
	}
	if !foundErrItem {
		t.Fatalf("expected error item with assistant message error, items=%+v", errSettled.Items)
	}
}

func TestWave4OpencodeSteerVsFinishRunRace(t *testing.T) {
	// Subcase A: session.idle / finishRun("completed") arrives while mid-turn steer is inside PromptAsync.
	e := newOrchEnv(t)
	srv := newFakeOpencodeServer(t, "opencode", "steer-defer-secret")
	th, drv := newTestOpencodeDriver(t, e, srv, "")

	kind, err := drv.send("turn 1 prompt", nil)
	if err != nil || kind != "turn" {
		t.Fatalf("first send = (%q, %v), want (turn, nil)", kind, err)
	}
	sid := (<-srv.promptCh).SessionID
	waitOpencodePromptSent(t, drv)

	inPrompt := make(chan struct{}, 1)
	releasePrompt := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePrompt) }) }
	t.Cleanup(release)

	srv.mu.Lock()
	srv.promptAsyncHook = func(r *http.Request, req opencodePromptRequest) {
		select {
		case inPrompt <- struct{}{}:
		default:
		}
		select {
		case <-releasePrompt:
		case <-r.Context().Done():
		}
	}
	srv.mu.Unlock()

	type sendRes struct {
		kind string
		err  error
	}
	resCh := make(chan sendRes, 1)
	go func() {
		k, err := drv.send("mid-turn steer prompt", nil)
		resCh <- sendRes{kind: k, err: err}
	}()

	select {
	case <-inPrompt:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for steer to enter PromptAsync")
	}

	// Push session.idle while PromptAsync is in flight; idle completion must defer rather than canceling steer.
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		drv.mu.Lock()
		deferred := drv.deferredIdle
		drv.mu.Unlock()
		if deferred {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	drv.mu.Lock()
	stillRunning := drv.runID != "" && drv.deferredIdle
	drv.mu.Unlock()
	if !stillRunning {
		t.Fatal("expected finishRun to defer idle completion while steer is in flight")
	}

	srv.mu.Lock()
	srv.promptAsyncHook = nil
	srv.mu.Unlock()
	release()

	res := <-resCh
	if res.err != nil || res.kind != "steer" {
		t.Fatalf("racing steer send = (%q, %v), want (steer, nil)", res.kind, res.err)
	}
	<-srv.promptCh

	// Now complete the steered turn cleanly.
	srv.push(e.cwd, "session.idle", map[string]any{"sessionID": sid})
	det := waitThreadStatus(t, e.store, th.ID, "idle")
	if len(det.Runs) != 1 || det.Runs[0].Status != "completed" {
		t.Fatalf("deferred steer runs = %+v, want 1 completed run", det.Runs)
	}
	userCount := 0
	for _, it := range det.Items {
		if it.Kind == "user" && it.RunID == det.Runs[0].ID {
			userCount++
		}
	}
	if userCount != 2 {
		t.Fatalf("user items on steered run = %d, want 2", userCount)
	}

	// Subcase B: Run fails and cancels runCtx while steer is in PromptAsync -> no user item on dead run, retries as fresh turn.
	e2 := newOrchEnv(t)
	srv2 := newFakeOpencodeServer(t, "opencode", "steer-retry-turn-secret")
	th2, drv2 := newTestOpencodeDriver(t, e2, srv2, "")

	if _, err := drv2.send("initial turn", nil); err != nil {
		t.Fatalf("initial send: %v", err)
	}
	sid2 := (<-srv2.promptCh).SessionID
	waitOpencodePromptSent(t, drv2)

	inPrompt2 := make(chan struct{}, 1)
	var firstAttempt sync.Once
	srv2.mu.Lock()
	srv2.promptAsyncHook = func(r *http.Request, req opencodePromptRequest) {
		firstAttempt.Do(func() {
			select {
			case inPrompt2 <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		})
	}
	srv2.mu.Unlock()

	resCh2 := make(chan sendRes, 1)
	go func() {
		k, err := drv2.send("follow up after failure", nil)
		resCh2 <- sendRes{kind: k, err: err}
	}()

	select {
	case <-inPrompt2:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second steer to enter PromptAsync")
	}

	// End run 1 with session.error so runCtx cancels before PromptAsync finishes.
	srv2.push(e2.cwd, "session.error", map[string]any{"sessionID": sid2, "error": "turn 1 failed"})

	res2 := <-resCh2
	if res2.err != nil || res2.kind != "turn" {
		t.Fatalf("steer after canceled runCtx = (%q, %v), want (turn, nil)", res2.kind, res2.err)
	}
	retryPrompt := <-srv2.promptCh
	if len(retryPrompt.Request.Parts) == 0 || retryPrompt.Request.Parts[0].Text != "follow up after failure" {
		t.Fatalf("retry prompt parts = %+v", retryPrompt.Request.Parts)
	}
	waitOpencodePromptSent(t, drv2)

	srv2.push(e2.cwd, "session.idle", map[string]any{"sessionID": sid2})
	det2 := waitThreadStatus(t, e2.store, th2.ID, "idle")
	if len(det2.Runs) != 2 || det2.Runs[0].Status != "failed" || det2.Runs[1].Status != "completed" {
		t.Fatalf("retry turn runs = %+v, want [failed, completed]", det2.Runs)
	}
	r1Users, r2Users := 0, 0
	for _, it := range det2.Items {
		if it.Kind != "user" {
			continue
		}
		if it.RunID == det2.Runs[0].ID {
			r1Users++
		} else if it.RunID == det2.Runs[1].ID {
			r2Users++
		}
	}
	if r1Users != 1 || r2Users != 1 {
		t.Fatalf("user items per run = (run1=%d, run2=%d), want (1, 1)", r1Users, r2Users)
	}
}
