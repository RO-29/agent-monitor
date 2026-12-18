package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockGrokDaemon struct {
	mu                sync.Mutex
	sessions          []CursorDaemonSession
	interactions      map[string][]CursorDaemonPendingInteraction
	sessionSubs       []chan CursorDaemonWatchSessionsEvent
	interactionSubs   map[string][]chan CursorDaemonInteractionsEvent
	watchedSessions   map[string]int
	recorded          []map[string]any
	nextRespondStatus string
}

func newMockGrokDaemon() *mockGrokDaemon {
	return &mockGrokDaemon{
		interactions:      map[string][]CursorDaemonPendingInteraction{},
		interactionSubs:   map[string][]chan CursorDaemonInteractionsEvent{},
		watchedSessions:   map[string]int{},
		nextRespondStatus: CursorDaemonInteractionStatusAccepted,
	}
}

func (m *mockGrokDaemon) setSessions(list []CursorDaemonSession) {
	m.mu.Lock()
	m.sessions = append([]CursorDaemonSession(nil), list...)
	m.mu.Unlock()
}

func (m *mockGrokDaemon) pushSessionUpdate(s CursorDaemonSession) {
	m.mu.Lock()
	found := false
	for i := range m.sessions {
		if m.sessions[i].SessionID == s.SessionID {
			m.sessions[i] = s
			found = true
			break
		}
	}
	if !found {
		m.sessions = append(m.sessions, s)
	}
	subs := append([]chan CursorDaemonWatchSessionsEvent(nil), m.sessionSubs...)
	m.mu.Unlock()

	cp := s
	ev := CursorDaemonWatchSessionsEvent{Updated: &CursorDaemonSessionUpdated{Session: &cp}}
	for _, ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (m *mockGrokDaemon) setInteractions(sessionID string, list []CursorDaemonPendingInteraction) {
	m.mu.Lock()
	cp := append([]CursorDaemonPendingInteraction(nil), list...)
	m.interactions[sessionID] = cp
	subs := append([]chan CursorDaemonInteractionsEvent(nil), m.interactionSubs[sessionID]...)
	m.mu.Unlock()

	ev := CursorDaemonInteractionsEvent{State: &CursorDaemonInteractionsList{Interactions: cp}}
	for _, ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (m *mockGrokDaemon) setNextRespondStatus(st string) {
	m.mu.Lock()
	m.nextRespondStatus = st
	m.mu.Unlock()
}

func (m *mockGrokDaemon) recordedResponses() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]map[string]any, len(m.recorded))
	copy(out, m.recorded)
	return out
}

func (m *mockGrokDaemon) watchedCount(sessionID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.watchedSessions[sessionID]
}

func (m *mockGrokDaemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/agent.v1.AgentHostService/WatchSessions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = cursorDaemonReadReqFrame(r.Body)
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)

		ch := make(chan CursorDaemonWatchSessionsEvent, 16)
		m.mu.Lock()
		snap := append([]CursorDaemonSession(nil), m.sessions...)
		m.sessionSubs = append(m.sessionSubs, ch)
		m.mu.Unlock()

		b, _ := json.Marshal(CursorDaemonWatchSessionsEvent{
			Snapshot: &CursorDaemonSessionsSnapshot{Sessions: snap},
		})
		_ = cursorDaemonWriteFrame(w, 0x00, b)

		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				eb, _ := json.Marshal(ev)
				if err := cursorDaemonWriteFrame(w, 0x00, eb); err != nil {
					return
				}
			}
		}
	})

	mux.HandleFunc("/agent.v1.AgentHostService/WatchSessionInteractions", func(w http.ResponseWriter, r *http.Request) {
		rawReq, _ := cursorDaemonReadReqFrame(r.Body)
		var req CursorDaemonWatchInteractionsRequest
		_ = json.Unmarshal(rawReq, &req)

		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)

		ch := make(chan CursorDaemonInteractionsEvent, 16)
		m.mu.Lock()
		m.watchedSessions[req.SessionID]++
		snap := append([]CursorDaemonPendingInteraction(nil), m.interactions[req.SessionID]...)
		m.interactionSubs[req.SessionID] = append(m.interactionSubs[req.SessionID], ch)
		m.mu.Unlock()

		b, _ := json.Marshal(CursorDaemonInteractionsEvent{
			Snapshot: &CursorDaemonInteractionsList{Interactions: snap},
		})
		_ = cursorDaemonWriteFrame(w, 0x00, b)

		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				eb, _ := json.Marshal(ev)
				if err := cursorDaemonWriteFrame(w, 0x00, eb); err != nil {
					return
				}
			}
		}
	})

	mux.HandleFunc("/agent.v1.AgentHostService/RespondToInteraction", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.recorded = append(m.recorded, body)
		status := m.nextRespondStatus
		m.nextRespondStatus = CursorDaemonInteractionStatusAccepted
		sid, _ := body["sessionId"].(string)
		iid, _ := body["interactionId"].(string)
		if status == CursorDaemonInteractionStatusAccepted && sid != "" && iid != "" {
			var kept []CursorDaemonPendingInteraction
			for _, it := range m.interactions[sid] {
				if it.InteractionID != iid {
					kept = append(kept, it)
				}
			}
			m.interactions[sid] = kept
			subs := append([]chan CursorDaemonInteractionsEvent(nil), m.interactionSubs[sid]...)
			m.mu.Unlock()
			ev := CursorDaemonInteractionsEvent{State: &CursorDaemonInteractionsList{Interactions: kept}}
			for _, ch := range subs {
				select {
				case ch <- ev:
				default:
				}
			}
		} else {
			m.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status})
	})

	return mux
}

func setupCursorHostInteractionTestEnv(t *testing.T) (*mockGrokDaemon, string, *http.ServeMux, <-chan ONotification) {
	t.Helper()
	prevReg := cursorHostInteractions
	prevStore := store
	prevApp := approvalStore
	prevNotify := notifier
	prevSup := setCursorDaemonSupForTest(NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{}))

	reg := newCursorHostInteractionRegistry()
	cursorHostInteractions = reg
	store = NewStore()
	approvalStore = newApprovalStore(t.TempDir())
	n := newTestNotifier(t, &NotifySettings{BatchSec: intPtr(0)})
	notifier = n
	liveCh, cancelSub := n.subscribe()

	t.Cleanup(func() {
		cancelSub()
		reg.StopAll()
		cursorHostInteractions = prevReg
		store = prevStore
		approvalStore = prevApp
		notifier = prevNotify
		prevSup()
	})

	dir := cursorDaemonShortTempDir(t, "am-grok-int-")
	sock := filepath.Join(dir, "daemon.sock")
	mock := newMockGrokDaemon()
	cursorDaemonStartH2CServer(t, sock, mock.handler())

	mux := http.NewServeMux()
	registerWave5Routes(mux)
	approvalStore.routes(mux)
	mux.HandleFunc("GET /api/needs-you", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": needsYou()})
	})
	return mock, sock, mux, liveCh
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestCursorHostWatchSessionsLifecycleAndNotifications(t *testing.T) {
	mock, sock, mux, liveCh := setupCursorHostInteractionTestEnv(t)

	canAllow := true
	smartReason := "Command needs confirmation"
	mock.setSessions([]CursorDaemonSession{
		{SessionID: "s-idle", Status: CursorDaemonSessionStatusIdle},
		{SessionID: "s-live", Status: CursorDaemonSessionStatusAwaitingInput},
	})
	mock.setInteractions("s-live", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-sh",
			TurnID:        "turn-1",
			ExecApproval: &CursorDaemonApprovalRequest{
				ToolCallID:              "tc-1",
				OfferedAllowlistEntries: []string{"git status"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{
						Command:                 "git status",
						WorkingDirectory:        "/tmp/repo",
						CanAllowlist:            &canAllow,
						SmartModeApprovalReason: &smartReason,
					},
				},
			},
		},
	})

	cursorHostInteractions.EnsureSocket(sock)

	// Wait for WatchSessions -> WatchSessionInteractions to surface in /api/needs-you.
	var found *Approval
	waitForCondition(t, 3*time.Second, "s-live shell interaction in /api/needs-you", func() bool {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/needs-you", nil))
		var resp struct {
			Items []NeedsYouItem `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		for _, it := range resp.Items {
			if it.Key == "cursor-daemon:s-live:i-sh" && it.Approval != nil {
				found = it.Approval
				return true
			}
		}
		return false
	})

	// Idle session must never have opened an interaction stream.
	if got := mock.watchedCount("s-idle"); got != 0 {
		t.Fatalf("WatchSessionInteractions opened %d times for idle session, want 0", got)
	}
	if found.ToolName != "Bash" || found.Summary != "git status" || found.Cwd != "/tmp/repo" || found.Risk != "low" || !found.AlwaysOK {
		t.Fatalf("unexpected shell approval: %+v", found)
	}
	if len(found.Notes) == 0 || !strings.Contains(found.Notes[0], "Auto-review: Command needs confirmation") {
		t.Fatalf("expected Auto-review note, got %+v", found.Notes)
	}

	// Verify /api/approvals includes the cursor-daemon approval once, and risk/count helpers see it.
	apRec := httptest.NewRecorder()
	mux.ServeHTTP(apRec, httptest.NewRequest(http.MethodGet, "/api/approvals", nil))
	var apResp struct {
		Pending []*Approval `json:"pending"`
	}
	if err := json.Unmarshal(apRec.Body.Bytes(), &apResp); err != nil {
		t.Fatalf("decode /api/approvals: %v", err)
	}
	matches := 0
	for _, a := range apResp.Pending {
		if a.ID == "cursor-daemon:s-live:i-sh" {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("expected 1 match in /api/approvals, got %d", matches)
	}
	if risk, sess := approvalRiskOf("cursor-daemon:s-live:i-sh"); risk != "low" || sess != "cursor:s-live" {
		t.Fatalf("approvalRiskOf = (%q, %q), want (low, cursor:s-live)", risk, sess)
	}
	if cnt := pendingApprovalsBySession()["cursor:s-live"]; cnt != 1 {
		t.Fatalf("pendingApprovalsBySession = %d, want 1", cnt)
	}

	// Confirm notification emit fired for the newly added interaction.
	gotEmit := false
	deadline := time.After(2 * time.Second)
	for !gotEmit {
		select {
		case ev := <-liveCh:
			if !ev.Resolved && ev.ApprovalID == "cursor-daemon:s-live:i-sh" {
				gotEmit = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for notifier.Emit on cursor-daemon:s-live:i-sh")
		}
	}

	// Decide via /api/approvals/{id}/decide with always:true.
	decReq := withCaller(httptest.NewRequest(http.MethodPost, "/api/approvals/cursor-daemon:s-live:i-sh/decide",
		strings.NewReader(`{"behavior":"allow","always":true,"surface":"mac"}`)), caller{level: LevelAdmin})
	decRec := httptest.NewRecorder()
	mux.ServeHTTP(decRec, decReq)
	if decRec.Code != http.StatusOK {
		t.Fatalf("POST decide status=%d body=%s", decRec.Code, decRec.Body.String())
	}

	recs := mock.recordedResponses()
	if len(recs) != 1 {
		t.Fatalf("expected 1 RespondToInteraction RPC, got %d", len(recs))
	}
	execRes, _ := recs[0]["execApproval"].(map[string]any)
	if execRes == nil || execRes["approved"] != true || execRes["answeredByThePerson"] != true {
		t.Fatalf("unexpected execApproval payload: %+v", execRes)
	}
	rawEntries, _ := execRes["allowlistEntries"].([]any)
	if len(rawEntries) != 1 || rawEntries[0] != "git status" {
		t.Fatalf("unexpected allowlistEntries: %+v", rawEntries)
	}

	// Confirm notification resolved.
	gotResolve := false
	deadline = time.After(2 * time.Second)
	for !gotResolve {
		select {
		case ev := <-liveCh:
			if ev.Resolved {
				gotResolve = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for notifier.Resolve after decision")
		}
	}

	// Transition s-live to IDLE and verify per-session watcher stops cleanly.
	mock.pushSessionUpdate(CursorDaemonSession{SessionID: "s-live", Status: CursorDaemonSessionStatusIdle})
	waitForCondition(t, 3*time.Second, "per-session watcher stop on IDLE", func() bool {
		return cursorHostInteractions.WatchedSessionCount() == 0
	})
}

func TestCursorHostAllOperationTypesAndInteractions(t *testing.T) {
	mock, sock, mux, _ := setupCursorHostInteractionTestEnv(t)

	before := "old line\n"
	after := "new line\n"
	readReason := "Reads file outside workspace"
	destructive := true
	canAllow := true
	smartMCP := "Deletes remote repository"

	mock.setSessions([]CursorDaemonSession{
		{SessionID: "s-all", Status: CursorDaemonSessionStatusAwaitingInput},
	})
	mock.setInteractions("s-all", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-edit",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"write:/tmp/a.go"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpWrite,
					Write: &CursorDaemonApprovalWriteDetails{
						Path:        "/tmp/a.go",
						IsNewFile:   false,
						Before:      &before,
						After:       &after,
						DiffString:  "-old line\n+new line",
						BlockReason: "AGENT_HOST_APPROVAL_BLOCK_REASON_PROTECTED_CONFIG",
					},
				},
			},
		},
		{
			InteractionID: "i-write-new",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"write:/tmp/new.go"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpWrite,
					Write: &CursorDaemonApprovalWriteDetails{
						Path:      "/tmp/new.go",
						IsNewFile: true,
						After:     &after,
					},
				},
			},
		},
		{
			InteractionID: "i-read",
			ExecApproval: &CursorDaemonApprovalRequest{
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpRead,
					Read: &CursorDaemonApprovalReadDetails{
						Path:   "/etc/hosts",
						Reason: &readReason,
					},
				},
			},
		},
		{
			InteractionID: "i-del",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"delete:/tmp/x"},
				Operation: &CursorDaemonApprovalOperation{
					Type:   CursorDaemonApprovalOpDelete,
					Delete: &CursorDaemonApprovalDeleteDetails{Path: "/tmp/x"},
				},
			},
		},
		{
			InteractionID: "i-mcp",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"mcp:github:delete_repo"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpMcp,
					Mcp: &CursorDaemonApprovalMcpDetails{
						ProviderIdentifier:      "github",
						ToolName:                "delete_repo",
						Args:                    map[string]any{"repo": "demo"},
						CanAllowlist:            &canAllow,
						DestructiveHint:         &destructive,
						SmartModeApprovalReason: &smartMCP,
					},
				},
			},
		},
		{
			InteractionID: "i-ask-ok",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 11,
				AskQuestionInteractionQuery: &CursorDaemonAskQuestionQuery{
					Args: &CursorDaemonAskQuestionArgs{
						Title: "Pick target",
						Questions: []CursorDaemonAskQuestionItem{
							{
								ID:     "q1",
								Prompt: "Which environment?",
								Options: []CursorDaemonAskQuestionOption{
									{ID: "opt-stg", Label: "Staging"},
									{ID: "opt-prd", Label: "Prod"},
								},
							},
						},
					},
				},
			},
		},
		{
			InteractionID: "i-ask-reject",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 12,
				AskQuestionInteractionQuery: &CursorDaemonAskQuestionQuery{
					Args: &CursorDaemonAskQuestionArgs{
						Title: "Decline me",
						Questions: []CursorDaemonAskQuestionItem{
							{ID: "q2", Prompt: "Continue?"},
						},
					},
				},
			},
		},
		{
			InteractionID: "i-plan",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 13,
				CreatePlanRequestQuery: &CursorDaemonCreatePlanQuery{
					Args: &CursorDaemonCreatePlanArgs{
						Name:     "Migration plan",
						Overview: "Update schema",
						Plan:     "# Plan\n1. Migrate",
					},
				},
			},
		},
		{
			InteractionID: "i-mode",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 14,
				SwitchModeRequestQuery: &CursorDaemonSwitchModeQuery{
					Args: &CursorDaemonSwitchModeArgs{TargetModeID: "agent", Explanation: "Ready to edit"},
				},
			},
		},
		{
			InteractionID: "i-auth",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 15,
				McpAuthRequestQuery: &CursorDaemonMcpAuthQuery{
					Args: &CursorDaemonMcpAuthArgs{ServerIdentifier: "linear", PluginID: "Linear plugin"},
				},
			},
		},
		{
			InteractionID: "i-elicit-acc",
			McpElicitation: &CursorDaemonMcpElicitationRequest{
				ServerName: "linear",
				ToolName:   "create_issue",
				Elicitation: &CursorDaemonMcpElicitationPayload{
					RequestID: "el-1",
					Message:   "Confirm project key",
				},
			},
		},
		{
			InteractionID: "i-elicit-dec",
			McpElicitation: &CursorDaemonMcpElicitationRequest{
				ServerName: "linear",
				ToolName:   "delete_issue",
				Elicitation: &CursorDaemonMcpElicitationPayload{
					RequestID: "el-2",
					Message:   "Confirm deletion",
				},
			},
		},
	})

	cursorHostInteractions.EnsureSocket(sock)

	byID := map[string]*Approval{}
	waitForCondition(t, 3*time.Second, "all 12 interactions in /api/approvals", func() bool {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/approvals", nil))
		var resp struct {
			Pending []*Approval `json:"pending"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		byID = map[string]*Approval{}
		for _, a := range resp.Pending {
			byID[a.ID] = a
		}
		return len(byID) == 12
	})

	if a := byID["cursor-daemon:s-all:i-edit"]; a.ToolName != "Edit" || a.Risk != "high" || a.AlwaysOK || a.Input["old_string"] != before || a.Input["new_string"] != after {
		t.Fatalf("unexpected edit approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-write-new"]; a.ToolName != "Write" || a.Input["content"] != after || !a.AlwaysOK {
		t.Fatalf("unexpected write-new approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-read"]; a.ToolName != "Read" || a.Input["file_path"] != "/etc/hosts" || len(a.Notes) == 0 {
		t.Fatalf("unexpected read approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-del"]; a.ToolName != "Delete" || a.Risk != "high" || a.AlwaysOK {
		t.Fatalf("unexpected delete approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-mcp"]; a.ToolName != "mcp__github__delete_repo" || a.Risk != "high" || a.AlwaysOK || a.RiskReason != "destructive MCP tool" {
		t.Fatalf("unexpected mcp approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-plan"]; a.Kind != "plan" || a.Plan != "# Plan\n1. Migrate" {
		t.Fatalf("unexpected plan approval: %+v", a)
	}
	if a := byID["cursor-daemon:s-all:i-elicit-acc"]; a.ToolName != "McpElicitation" || a.Summary != "Confirm project key" {
		t.Fatalf("unexpected mcpElicitation approval: %+v", a)
	}

	postDecide := func(id, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := withCaller(httptest.NewRequest(http.MethodPost, "/api/approvals/"+id+"/decide", strings.NewReader(body)), caller{level: LevelAdmin})
		mux.ServeHTTP(rec, req)
		return rec
	}

	// AskQuestion answer by option label -> maps to option ID "opt-stg".
	if rec := postDecide("cursor-daemon:s-all:i-ask-ok", `{"behavior":"allow","answers":{"q1":"Staging"}}`); rec.Code != http.StatusOK {
		t.Fatalf("ask allow status=%d body=%s", rec.Code, rec.Body.String())
	}
	// AskQuestion rejection -> AskQuestionRejected.
	if rec := postDecide("cursor-daemon:s-all:i-ask-reject", `{"behavior":"deny","message":"Not now"}`); rec.Code != http.StatusOK {
		t.Fatalf("ask deny status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Plan approve, SwitchMode deny, McpAuth approve, McpElicitation accept & decline.
	if rec := postDecide("cursor-daemon:s-all:i-plan", `{"behavior":"allow","updatedInput":{"planUri":"file:///tmp/plan.md"}}`); rec.Code != http.StatusOK {
		t.Fatalf("plan allow status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postDecide("cursor-daemon:s-all:i-mode", `{"behavior":"deny","message":"stay in plan"}`); rec.Code != http.StatusOK {
		t.Fatalf("mode deny status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postDecide("cursor-daemon:s-all:i-auth", `{"behavior":"allow"}`); rec.Code != http.StatusOK {
		t.Fatalf("auth allow status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postDecide("cursor-daemon:s-all:i-elicit-acc", `{"behavior":"allow","updatedInput":{"project":"ENG"}}`); rec.Code != http.StatusOK {
		t.Fatalf("elicit accept status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postDecide("cursor-daemon:s-all:i-elicit-dec", `{"behavior":"deny"}`); rec.Code != http.StatusOK {
		t.Fatalf("elicit decline status=%d body=%s", rec.Code, rec.Body.String())
	}

	recs := mock.recordedResponses()
	if len(recs) != 7 {
		t.Fatalf("expected 7 RespondToInteraction calls, got %d", len(recs))
	}

	// Verify exact proto3 JSON shapes on the wire.
	ask0 := recs[0]["interactionResponse"].(map[string]any)["askQuestionInteractionResponse"].(map[string]any)["result"].(map[string]any)["success"].(map[string]any)["answers"].([]any)[0].(map[string]any)
	if ask0["questionId"] != "q1" || !reflect.DeepEqual(ask0["selectedOptionIds"], []any{"opt-stg"}) {
		t.Fatalf("unexpected ask answer wire payload: %+v", ask0)
	}
	askRej := recs[1]["interactionResponse"].(map[string]any)["askQuestionInteractionResponse"].(map[string]any)["result"].(map[string]any)["rejected"].(map[string]any)
	if askRej["reason"] != "Not now" {
		t.Fatalf("unexpected ask reject wire payload: %+v", askRej)
	}
	planRes := recs[2]["interactionResponse"].(map[string]any)["createPlanRequestResponse"].(map[string]any)["result"].(map[string]any)
	if planRes["planUri"] != "file:///tmp/plan.md" || planRes["success"] == nil {
		t.Fatalf("unexpected plan wire payload: %+v", planRes)
	}
	modeRes := recs[3]["interactionResponse"].(map[string]any)["switchModeRequestResponse"].(map[string]any)["rejected"].(map[string]any)
	if modeRes["reason"] != "stay in plan" {
		t.Fatalf("unexpected switchMode wire payload: %+v", modeRes)
	}
	authRes := recs[4]["interactionResponse"].(map[string]any)["mcpAuthRequestResponse"].(map[string]any)
	if authRes["approved"] == nil {
		t.Fatalf("unexpected mcpAuth wire payload: %+v", authRes)
	}
	elAcc := recs[5]["mcpElicitation"].(map[string]any)
	if elAcc["action"] != CursorDaemonMcpElicitationAccept || elAcc["content"].(map[string]any)["project"] != "ENG" {
		t.Fatalf("unexpected mcpElicitation accept payload: %+v", elAcc)
	}
	elDec := recs[6]["mcpElicitation"].(map[string]any)
	if elDec["action"] != CursorDaemonMcpElicitationDecline {
		t.Fatalf("unexpected mcpElicitation decline payload: %+v", elDec)
	}
}

func TestCursorHostAlreadyResolvedAndRemoteClear(t *testing.T) {
	mock, sock, mux, liveCh := setupCursorHostInteractionTestEnv(t)

	mock.setSessions([]CursorDaemonSession{
		{SessionID: "s-res", Status: CursorDaemonSessionStatusAwaitingInput},
	})
	mock.setInteractions("s-res", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-remote",
			ExecApproval: &CursorDaemonApprovalRequest{
				Operation: &CursorDaemonApprovalOperation{
					Type:  CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{Command: "echo hi"},
				},
			},
		},
		{
			InteractionID: "i-race",
			ExecApproval: &CursorDaemonApprovalRequest{
				Operation: &CursorDaemonApprovalOperation{
					Type:  CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{Command: "pwd"},
				},
			},
		},
	})

	cursorHostInteractions.EnsureSocket(sock)

	waitForCondition(t, 3*time.Second, "2 interactions pending", func() bool {
		return len(cursorHostInteractions.All()) == 2
	})

	// Simulate i-remote resolved inside Grok Build (stream delta removes it).
	mock.setInteractions("s-res", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-race",
			ExecApproval: &CursorDaemonApprovalRequest{
				Operation: &CursorDaemonApprovalOperation{
					Type:  CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{Command: "pwd"},
				},
			},
		},
	})

	waitForCondition(t, 3*time.Second, "i-remote cleared from cache", func() bool {
		_, ok := cursorHostInteractions.Find("s-res", "i-remote")
		return !ok
	})

	// Confirm notifier.Resolve fired for remote clear.
	gotResolve := false
	deadline := time.After(2 * time.Second)
	for !gotResolve {
		select {
		case ev := <-liveCh:
			if ev.Resolved {
				gotResolve = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for notifier.Resolve on remote clear")
		}
	}

	// Simulate ALREADY_RESOLVED from daemon when deciding i-race.
	mock.setNextRespondStatus(CursorDaemonInteractionStatusAlreadyResolved)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, withCaller(httptest.NewRequest(http.MethodPost, "/api/approvals/cursor-daemon:s-res:i-race/decide",
		strings.NewReader(`{"behavior":"allow"}`)), caller{level: LevelAdmin}))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"elsewhere":true`) {
		t.Fatalf("ALREADY_RESOLVED status=%d body=%s, want 409 elsewhere", rec.Code, rec.Body.String())
	}
	if _, ok := cursorHostInteractions.Find("s-res", "i-race"); ok {
		t.Fatal("i-race must be evicted after ALREADY_RESOLVED")
	}
}

func TestCursorHostSecurityGuards(t *testing.T) {
	mock, sock, mux, _ := setupCursorHostInteractionTestEnv(t)

	canAllow := true
	mock.setSessions([]CursorDaemonSession{
		{SessionID: "s-sec", Status: CursorDaemonSessionStatusAwaitingInput},
	})
	mock.setInteractions("s-sec", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-low",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"git status"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{
						Command:      "git status",
						CanAllowlist: &canAllow,
					},
				},
			},
		},
		{
			InteractionID: "i-high",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"rm -rf /tmp/x"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{
						Command:      "rm -rf /tmp/x",
						CanAllowlist: &canAllow,
					},
				},
			},
		},
		{
			InteractionID: "i-write",
			ExecApproval: &CursorDaemonApprovalRequest{
				Operation: &CursorDaemonApprovalOperation{
					Type:  CursorDaemonApprovalOpWrite,
					Write: &CursorDaemonApprovalWriteDetails{Path: "/tmp/file.go"},
				},
			},
		},
		{
			InteractionID: "i-bypass",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 21,
				SwitchModeRequestQuery: &CursorDaemonSwitchModeQuery{
					Args: &CursorDaemonSwitchModeArgs{TargetModeID: "bypass_permissions"},
				},
			},
		},
	})

	cursorHostInteractions.EnsureSocket(sock)

	waitForCondition(t, 3*time.Second, "4 security interactions pending", func() bool {
		return len(cursorHostInteractions.All()) == 4
	})

	adminReq := func(method, target, body string) *http.Request {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		return withCaller(r, caller{level: LevelAdmin})
	}
	limitedReq := func(method, target, body string) *http.Request {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		return withCaller(r, caller{level: LevelControl})
	}

	// 1. Limited caller cannot use always on /decide or allowlist on /api/cursor-daemon/respond.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, limitedReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-low/decide",
		`{"behavior":"allow","always":true}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("limited always status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, limitedReq(http.MethodPost, "/api/cursor-daemon/respond",
		`{"sessionId":"s-sec","interactionId":"i-low","kind":"exec_approval","approved":true,"allowlist":["git status"]}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("limited respond allowlist status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// 2. Limited caller cannot switch to a no-approvals mode.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, limitedReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-bypass/decide",
		`{"behavior":"allow"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("limited bypass switchMode status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// 3. Session allow window (forMinutes) is never permitted for cursor-daemon interactions.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-low/decide",
		`{"behavior":"allow","forMinutes":10}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forMinutes status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 4. High-risk always is blocked even when daemon offered allowlist entries.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-high/decide",
		`{"behavior":"allow","always":true}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("high-risk always status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 5. Unknown allowlist entry on /api/cursor-daemon/respond is rejected.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/cursor-daemon/respond",
		`{"sessionId":"s-sec","interactionId":"i-low","kind":"exec_approval","approved":true,"allowlist":["sudo *"]}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown allowlist status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 6. Read-only thread blocks approving mutating write, but allows denying it and approving read-only shell.
	approvalStore.drivenReadOnly = func(a *Approval) bool { return true }
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-write/decide",
		`{"behavior":"allow"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only allow write status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/cursor-daemon/respond",
		`{"sessionId":"s-sec","interactionId":"i-write","kind":"exec_approval","approved":true}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only respond allow write status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// Zero RPCs should have reached the daemon from all blocked requests above.
	if got := len(mock.recordedResponses()); got != 0 {
		t.Fatalf("blocked requests sent %d RPCs to daemon, want 0", got)
	}

	// Denying write on a read-only thread succeeds.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-write/decide",
		`{"behavior":"deny","message":"read-only"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("read-only deny write status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// Verify plainDeny biometric helper allows AskQuestion reject & McpElicitation decline, blocks accept.
	reqAskDeny := httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/respond",
		bytes.NewReader([]byte(`{"sessionId":"s","interactionId":"i","response":{"id":1,"askQuestionInteractionResponse":{"result":{"rejected":{"reason":"no"}}}}}`)))
	if !plainDeny(reqAskDeny) {
		t.Fatal("plainDeny should allow AskQuestion rejection")
	}
	reqElDec := httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/respond",
		bytes.NewReader([]byte(`{"sessionId":"s","interactionId":"i","mcpElicitationResponse":{"action":"ACTION_DECLINE"}}`)))
	if !plainDeny(reqElDec) {
		t.Fatal("plainDeny should allow McpElicitation decline")
	}
	reqElAcc := httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/respond",
		bytes.NewReader([]byte(`{"sessionId":"s","interactionId":"i","mcpElicitationResponse":{"action":"ACTION_ACCEPT"}}`)))
	if plainDeny(reqElAcc) {
		t.Fatal("plainDeny must block McpElicitation accept")
	}

	// 7. Contradictory prompt deny + affirmative option must never bypass plainDeny or approve.
	reqPromptConflict := httptest.NewRequest(http.MethodPost, "/api/session/prompt/cursor:s-sec",
		bytes.NewReader([]byte(`{"answer":"no","option":"allow","key":"cursor-daemon:s-sec:i-low"}`)))
	if plainDeny(reqPromptConflict) {
		t.Fatal("plainDeny must block prompt answer=no with non-empty option")
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-low/decide",
		`{"behavior":"deny","optionId":"allow"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("contradictory deny+allow status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 8. Read-only thread blocks even seemingly benign shell commands (never trusts commandReadOnly).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-low/decide",
		`{"behavior":"allow"}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only shell allow status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// 9. Untracked interaction on /api/cursor-daemon/respond must return 409 and send zero RPCs.
	approvalStore.drivenReadOnly = nil
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/cursor-daemon/respond",
		`{"sessionId":"s-sec","interactionId":"i-never-seen","kind":"exec_approval","approved":true}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("untracked respond status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}

	// 10. Multiple raw response variants rejected in /respond and blocked by plainDeny.
	multiBody := `{"sessionId":"s-sec","interactionId":"i-low","execApprovalResult":{"approved":true},"mcpElicitationResponse":{"action":"ACTION_DECLINE"}}`
	if plainDeny(httptest.NewRequest(http.MethodPost, "/api/cursor-daemon/respond", bytes.NewReader([]byte(multiBody)))) {
		t.Fatal("plainDeny must block multiple raw response variants")
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, adminReq(http.MethodPost, "/api/cursor-daemon/respond", multiBody))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("multi-variant respond status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 11. Biometric risk escalation: switchMode to bypass_permissions is high risk; always=true escalates to high.
	if risk, _ := approvalRiskOf("cursor-daemon:s-sec:i-bypass"); risk != "high" {
		t.Fatalf("bypass switchMode risk=%q, want high", risk)
	}
	_, alwaysRisk, _ := bioPolicy(httptest.NewRequest(http.MethodPost, "/api/approvals/cursor-daemon:s-sec:i-low/decide",
		bytes.NewReader([]byte(`{"behavior":"allow","always":true}`))), LevelControl)
	if alwaysRisk != "high" {
		t.Fatalf("always=true bioPolicy risk=%q, want high", alwaysRisk)
	}
}

func TestCursorHostCodexReviewEdgeCases(t *testing.T) {
	mock, sock, mux, _ := setupCursorHostInteractionTestEnv(t)

	canAllow := true
	mock.setSessions([]CursorDaemonSession{
		{SessionID: "s-edge", Status: CursorDaemonSessionStatusAwaitingInput},
	})
	mock.setInteractions("s-edge", []CursorDaemonPendingInteraction{
		{
			InteractionID: "i-compound",
			ExecApproval: &CursorDaemonApprovalRequest{
				OfferedAllowlistEntries: []string{"echo ok && echo done"},
				Operation: &CursorDaemonApprovalOperation{
					Type: CursorDaemonApprovalOpShell,
					Shell: &CursorDaemonApprovalShellDetails{
						Command:      "echo ok && echo done",
						CanAllowlist: &canAllow,
					},
				},
			},
		},
		{
			InteractionID: "i-comma-ask",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID: 31,
				AskQuestionInteractionQuery: &CursorDaemonAskQuestionQuery{
					Args: &CursorDaemonAskQuestionArgs{
						Title: "Pick region",
						Questions: []CursorDaemonAskQuestionItem{
							{
								ID:            "q1",
								Prompt:        "Region?",
								AllowMultiple: true,
								Options: []CursorDaemonAskQuestionOption{
									{ID: "opt-us-east", Label: "US, East"},
									{ID: "opt-au", Label: "AU"},
								},
							},
							{
								ID:     "q2",
								Prompt: "Reason?",
							},
						},
					},
				},
			},
		},
		{
			InteractionID: "i-elicit-lim",
			McpElicitation: &CursorDaemonMcpElicitationRequest{
				ServerName: "linear",
				ToolName:   "create_issue",
				Elicitation: &CursorDaemonMcpElicitationPayload{
					RequestID: "req-9",
					Message:   "Need team",
				},
			},
		},
		{
			InteractionID: "i-web-search",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID:                    32,
				WebSearchRequestQuery: json.RawMessage(`{"args":{"searchTerm":"golang h2c","toolCallId":"tc-ws"}}`),
			},
		},
		{
			InteractionID: "i-web-fetch",
			InteractionQuery: &CursorDaemonInteractionQuery{
				ID:                   33,
				WebFetchRequestQuery: json.RawMessage(`{"args":{"url":"https://example.com","toolCallId":"tc-wf"}}`),
			},
		},
	})

	cursorHostInteractions.EnsureSocket(sock)

	waitForCondition(t, 3*time.Second, "5 edge-case interactions pending", func() bool {
		return len(cursorHostInteractions.All()) == 5
	})

	// Compound shell command must never advertise AlwaysOK.
	if a, ok := cursorDaemonApprovalByID("cursor-daemon:s-edge:i-compound"); !ok || a.AlwaysOK {
		t.Fatalf("compound shell must have AlwaysOK=false, got ok=%v alwaysOK=%v", ok, a != nil && a.AlwaysOK)
	}

	adminPost := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, withCaller(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), caller{level: LevelAdmin}))
		return rec
	}
	limitedPost := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, withCaller(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), caller{level: LevelControl}))
		return rec
	}

	// Limited caller cannot submit MCP elicitation content.
	if rec := limitedPost("/api/cursor-daemon/respond",
		`{"sessionId":"s-edge","interactionId":"i-elicit-lim","mcpElicitationResponse":{"action":"ACTION_ACCEPT","content":{"team":"ENG"}}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("limited mcpElicitation content status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}

	// Empty ask_question answers must return 400 (never silently convert to rejection).
	if rec := adminPost("/api/cursor-daemon/respond",
		`{"sessionId":"s-edge","interactionId":"i-comma-ask","kind":"ask_question","approved":true,"answers":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty ask_question answers status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Incomplete multi-question answer (missing q2) must return 400.
	if rec := adminPost("/api/approvals/cursor-daemon:s-edge:i-comma-ask/decide",
		`{"behavior":"allow","answers":{"q1":"US, East"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("incomplete ask answers status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Complete answer with comma-containing label must match opt-us-east whole instead of splitting.
	if rec := adminPost("/api/approvals/cursor-daemon:s-edge:i-comma-ask/decide",
		`{"behavior":"allow","answers":{"q1":"US, East","q2":"latency"}}`); rec.Code != http.StatusOK {
		t.Fatalf("comma label ask status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}

	// WebSearch approve & WebFetch reject round-trip.
	if rec := adminPost("/api/approvals/cursor-daemon:s-edge:i-web-search/decide", `{"behavior":"allow"}`); rec.Code != http.StatusOK {
		t.Fatalf("webSearch allow status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := adminPost("/api/approvals/cursor-daemon:s-edge:i-web-fetch/decide", `{"behavior":"deny","message":"blocked url"}`); rec.Code != http.StatusOK {
		t.Fatalf("webFetch deny status=%d body=%s", rec.Code, rec.Body.String())
	}

	recs := mock.recordedResponses()
	if len(recs) != 3 {
		t.Fatalf("expected 3 RPC responses, got %d", len(recs))
	}
	ansList := recs[0]["interactionResponse"].(map[string]any)["askQuestionInteractionResponse"].(map[string]any)["result"].(map[string]any)["success"].(map[string]any)["answers"].([]any)
	q1Ans := ansList[0].(map[string]any)
	if !reflect.DeepEqual(q1Ans["selectedOptionIds"], []any{"opt-us-east"}) {
		t.Fatalf("comma label should match opt-us-east whole, got %+v", q1Ans)
	}
	wsRes := recs[1]["interactionResponse"].(map[string]any)["webSearchRequestResponse"].(map[string]any)
	if wsRes["approved"] == nil {
		t.Fatalf("unexpected webSearch wire payload: %+v", wsRes)
	}
	wfRes := recs[2]["interactionResponse"].(map[string]any)["webFetchRequestResponse"].(map[string]any)["rejected"].(map[string]any)
	if wfRes["reason"] != "blocked url" {
		t.Fatalf("unexpected webFetch wire payload: %+v", wfRes)
	}

	// Verify ALREADY_RESOLVED on /api/cursor-daemon/respond returns 409 and evicts.
	mock.setNextRespondStatus(CursorDaemonInteractionStatusAlreadyResolved)
	if rec := adminPost("/api/cursor-daemon/respond",
		`{"sessionId":"s-edge","interactionId":"i-elicit-lim","mcpElicitationResponse":{"action":"ACTION_DECLINE"}}`); rec.Code != http.StatusConflict {
		t.Fatalf("ALREADY_RESOLVED /respond status=%d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if _, ok := cursorHostInteractions.Find("s-edge", "i-elicit-lim"); ok {
		t.Fatal("i-elicit-lim should be evicted after ALREADY_RESOLVED on /respond")
	}
}
