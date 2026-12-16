package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func cursorDaemonShortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func cursorDaemonDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		return 999999
	}
	return cmd.Process.Pid
}

func cursorDaemonWriteFrame(w io.Writer, flags byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	return nil
}

func cursorDaemonReadReqFrame(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 0x00 {
		return nil, fmt.Errorf("unexpected req frame flags 0x%02x", hdr[0])
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func cursorDaemonStartH2CServer(t *testing.T, sockPath string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	// Mirror daemon.cjs verbatim: unencrypted HTTP/2 (h2c) only.
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Protocols: &protos,
		Handler:   handler,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
}

func cursorDaemonStartHTTP1Server(t *testing.T, sockPath string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	var protos http.Protocols
	protos.SetHTTP1(true)
	srv := &http.Server{
		Protocols: &protos,
		Handler:   handler,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
}

func cursorDaemonWriteConnectErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    code,
		"message": msg,
	})
}

func TestCursorDaemonUnaryRPCs(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-u-")
	sock := filepath.Join(dir, "daemon.sock")

	var mu sync.Mutex
	seenAuth := map[string]any{}
	seenCreate := map[string]any{}
	seenFork := map[string]any{}
	seenSend := map[string]any{}
	seenInterrupt := map[string]any{}
	seenRestore := map[string]any{}
	seenTitle := map[string]any{}
	seenDelete := map[string]any{}

	cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeInvalidArgument, "expected HTTP/2")
			return
		}
		if r.Method != http.MethodPost || r.Header.Get("Connect-Protocol-Version") != "1" || r.Header.Get("Content-Type") != "application/json" {
			cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeInvalidArgument, "bad headers")
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeInvalidArgument, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/agent.v1.AgentHostService/GetDaemonInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"daemonVersion":       "3.34.23",
				"apiSchemaRevision":   "2026-12-14",
				"localLoopEnabled":    true,
				"listenAddress":       "unix://" + sock,
				"processPid":          4242,
				"runningSessionCount": 2,
				"buildIdentity":       "33714e4",
				"capabilities":        []string{"history_tree.v1", "agent_host_proposed_memory.v1"},
			})
		case "/agent.v1.AgentHostService/UpdateDaemonAuth":
			mu.Lock()
			seenAuth = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accepted":    true,
				"privacyMode": "PRIVACY_MODE_NO_STORAGE",
			})
		case "/agent.v1.AgentHostService/CreateSession":
			mu.Lock()
			seenCreate = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case "/agent.v1.AgentHostService/HasSession":
			_ = json.NewEncoder(w).Encode(map[string]any{"exists": body["sessionId"] == "sess-1"})
		case "/agent.v1.AgentHostService/ForkSession":
			mu.Lock()
			seenFork = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessionId":     "sess-fork-1",
				"seedTurnCount": 3,
				"copied":        map[string]any{"messages": 8, "replayableUpdates": 24},
			})
		case "/agent.v1.AgentHostService/ListSessions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sessions": []any{
					map[string]any{
						"sessionId":     "sess-1",
						"status":        CursorDaemonSessionStatusRunning,
						"lastEventId":   "42",
						"title":         "Audit daemon",
						"runningTurnId": "turn-1",
						"queuedTurnIds": []string{"turn-2"},
						"queueRevision": 5,
					},
				},
			})
		case "/agent.v1.AgentHostService/SetSessionTitle":
			mu.Lock()
			seenTitle = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case "/agent.v1.AgentHostService/DeleteSession":
			mu.Lock()
			seenDelete = body
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		case "/agent.v1.AgentHostService/ListModels":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"defaultModelId": "grok-4",
				"models": []any{
					map[string]any{
						"modelId":           "grok-4",
						"displayName":       "Grok 4",
						"contextTokenLimit": 256000,
						"parameters": []any{
							map[string]any{
								"id":          "effort",
								"displayName": "Effort",
								"options":     []any{map[string]any{"value": "high", "displayName": "High"}},
							},
						},
					},
				},
			})
		case "/agent.v1.AgentHostService/SendMessage":
			mu.Lock()
			seenSend = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"turnId":      "turn-99",
				"deliveredAs": CursorDaemonSendDeliveryNow,
			})
		case "/agent.v1.AgentHostService/InterruptTurn":
			mu.Lock()
			seenInterrupt = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"interrupted": true})
		case "/agent.v1.AgentHostService/RestoreFileCheckpoints":
			mu.Lock()
			seenRestore = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"paths":                 []string{"cmd/main.go"},
				"turnInProgress":        false,
				"importedTurnCount":     2,
				"preDaemonCoveredPaths": []string{"README.md"},
				"importedHeadIntact":    true,
			})
		case "/agent.v1.AgentHostService/ShutdownDaemon":
			_ = json.NewEncoder(w).Encode(map[string]any{"shutdownScheduled": true})
		default:
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "unknown method")
		}
	}))

	client := NewCursorDaemonClient(sock)
	defer client.Close()
	ctx := context.Background()

	info, err := client.GetDaemonInfo(ctx, &CursorDaemonGetInfoRequest{DesiredLocalLoopEnabled: true})
	if err != nil || info.DaemonVersion != "3.34.23" || info.ProcessPID != 4242 || !info.LocalLoopEnabled {
		t.Fatalf("GetDaemonInfo mismatch: err=%v info=%+v", err, info)
	}
	caps := CursorDaemonCapabilitiesFromInfo(info)
	if !caps.HasQueueControls || !caps.HasWatchTurns || !caps.HasMemoryService {
		t.Fatalf("unexpected capabilities from info: %+v", caps)
	}

	exp := CursorDaemonInt64(1800000000000)
	teamID := int32(77)
	authResp, err := client.UpdateDaemonAuth(ctx, &CursorDaemonUpdateAuthRequest{
		AccessToken:      "tok-ephemeral-123",
		IssuedAtMs:       CursorDaemonInt64(1700000000000),
		ExpiresAtMs:      &exp,
		ClientInstanceID: "am-client-1",
		SelectedTeamID:   &teamID,
	})
	if err != nil || !authResp.Accepted || authResp.PrivacyMode != "PRIVACY_MODE_NO_STORAGE" {
		t.Fatalf("UpdateDaemonAuth mismatch: err=%v resp=%+v", err, authResp)
	}
	mu.Lock()
	if seenAuth["issuedAtMs"] != "1700000000000" || seenAuth["expiresAtMs"] != "1800000000000" || seenAuth["clientInstanceId"] != "am-client-1" {
		mu.Unlock()
		t.Fatalf("UpdateDaemonAuth wire fields mismatch: %+v", seenAuth)
	}
	mu.Unlock()

	if _, err := client.CreateSession(ctx, &CursorDaemonCreateSessionRequest{
		SessionID:        "sess-1",
		ClientInstanceID: "am-client-1",
		SessionOptions:   &CursorDaemonSessionOptions{WorkspacePaths: []string{"/repo"}},
	}); err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	mu.Lock()
	if seenCreate["sessionId"] != "sess-1" {
		mu.Unlock()
		t.Fatalf("CreateSession wire payload mismatch: %+v", seenCreate)
	}
	mu.Unlock()

	hasResp, err := client.HasSession(ctx, "sess-1")
	if err != nil || !hasResp.Exists {
		t.Fatalf("HasSession mismatch: err=%v resp=%+v", err, hasResp)
	}

	forkResp, err := client.ForkSession(ctx, &CursorDaemonForkSessionRequest{
		SessionID:     "sess-1",
		ThroughTurnID: "turn-3",
		Title:         "Forked",
	})
	if err != nil || forkResp.SessionID != "sess-fork-1" || forkResp.Copied == nil || forkResp.Copied.Messages != 8 {
		t.Fatalf("ForkSession mismatch: err=%v resp=%+v", err, forkResp)
	}
	mu.Lock()
	if seenFork["throughTurnId"] != "turn-3" {
		mu.Unlock()
		t.Fatalf("ForkSession wire payload mismatch: %+v", seenFork)
	}
	mu.Unlock()

	listResp, err := client.ListSessions(ctx, nil)
	if err != nil || len(listResp.Sessions) != 1 || listResp.Sessions[0].LastEventID != 42 || listResp.Sessions[0].QueueRevision != 5 {
		t.Fatalf("ListSessions mismatch: err=%v resp=%+v", err, listResp)
	}

	newTitle := "Renamed"
	if _, err := client.SetSessionTitle(ctx, "sess-1", &newTitle); err != nil {
		t.Fatalf("SetSessionTitle failed: %v", err)
	}
	mu.Lock()
	if seenTitle["title"] != "Renamed" {
		mu.Unlock()
		t.Fatalf("SetSessionTitle wire payload mismatch: %+v", seenTitle)
	}
	mu.Unlock()

	if _, err := client.DeleteSession(ctx, "sess-1"); err != nil {
		t.Fatalf("DeleteSession failed: %v", err)
	}
	mu.Lock()
	if seenDelete["sessionId"] != "sess-1" {
		mu.Unlock()
		t.Fatalf("DeleteSession wire payload mismatch: %+v", seenDelete)
	}
	mu.Unlock()

	modelsResp, err := client.ListModels(ctx, true)
	if err != nil || modelsResp.DefaultModelID != "grok-4" || len(modelsResp.Models) != 1 || modelsResp.Models[0].ModelID != "grok-4" {
		t.Fatalf("ListModels mismatch: err=%v resp=%+v", err, modelsResp)
	}

	sendResp, err := client.SendMessage(ctx, &CursorDaemonSendMessageRequest{
		SessionID:        "sess-1",
		Text:             "run unit tests",
		ModelID:          "grok-4",
		ClientInstanceID: "am-client-1",
	})
	if err != nil || sendResp.TurnID != "turn-99" || sendResp.DeliveredAs != CursorDaemonSendDeliveryNow {
		t.Fatalf("SendMessage mismatch: err=%v resp=%+v", err, sendResp)
	}
	mu.Lock()
	if seenSend["text"] != "run unit tests" || seenSend["modelId"] != "grok-4" {
		mu.Unlock()
		t.Fatalf("SendMessage wire payload mismatch: %+v", seenSend)
	}
	mu.Unlock()

	intResp, err := client.InterruptTurn(ctx, &CursorDaemonInterruptTurnRequest{
		SessionID:   "sess-1",
		TurnID:      "turn-99",
		Reason:      "user cancelled",
		InitiatedBy: CursorDaemonInterruptUserStop,
	})
	if err != nil || !intResp.Interrupted {
		t.Fatalf("InterruptTurn mismatch: err=%v resp=%+v", err, intResp)
	}
	mu.Lock()
	if seenInterrupt["initiatedBy"] != CursorDaemonInterruptUserStop {
		mu.Unlock()
		t.Fatalf("InterruptTurn wire payload mismatch: %+v", seenInterrupt)
	}
	mu.Unlock()

	restoreResp, err := client.RestoreFileCheckpoints(ctx, &CursorDaemonRestoreCheckpointsRequest{
		SessionID:     "sess-1",
		BaseTurnCount: 2,
		DryRun:        true,
	})
	if err != nil || len(restoreResp.Paths) != 1 || restoreResp.Paths[0] != "cmd/main.go" || restoreResp.ImportedHeadIntact == nil || !*restoreResp.ImportedHeadIntact {
		t.Fatalf("RestoreFileCheckpoints mismatch: err=%v resp=%+v", err, restoreResp)
	}
	mu.Lock()
	if seenRestore["baseTurnCount"] != float64(2) || seenRestore["dryRun"] != true {
		mu.Unlock()
		t.Fatalf("RestoreFileCheckpoints wire payload mismatch: %+v", seenRestore)
	}
	mu.Unlock()

	shutResp, err := client.ShutdownDaemon(ctx, &CursorDaemonShutdownRequest{Reason: "test", StopLimitMs: 1500})
	if err != nil || !shutResp.ShutdownScheduled {
		t.Fatalf("ShutdownDaemon mismatch: err=%v resp=%+v", err, shutResp)
	}
}

func TestCursorDaemonQueueControlsAndCursor332Fallback(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-q-")
	grokSock := filepath.Join(dir, "grok.sock")
	cursorSock := filepath.Join(dir, "cursor332.sock")

	var mu sync.Mutex
	var lastEdit map[string]any
	var lastOrder []string

	cursorDaemonStartH2CServer(t, grokSock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/agent.v1.AgentHostService/ListQueuedTurns":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"queueRevision": 7,
				"turns": []any{
					map[string]any{"turnId": "q1", "action": map[string]any{"userMessageAction": map[string]any{"text": "first"}}},
					map[string]any{"turnId": "q2", "action": map[string]any{"userMessageAction": map[string]any{"text": "second"}}},
				},
			})
		case "/agent.v1.AgentHostService/HoldQueuedTurn":
			_ = json.NewEncoder(w).Encode(map[string]any{"applied": body["held"] == true && body["turnId"] == "q1"})
		case "/agent.v1.AgentHostService/CancelQueuedTurn":
			_ = json.NewEncoder(w).Encode(map[string]any{"cancelled": body["turnId"] == "q2"})
		case "/agent.v1.AgentHostService/ReorderQueuedTurns":
			if rawIDs, ok := body["turnIds"].([]any); ok {
				mu.Lock()
				lastOrder = nil
				for _, v := range rawIDs {
					if s, ok := v.(string); ok {
						lastOrder = append(lastOrder, s)
					}
				}
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{}`))
		case "/agent.v1.AgentHostService/EditQueuedTurn":
			mu.Lock()
			lastEdit = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"edited": true})
		default:
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "not implemented")
		}
	}))

	// Cursor 3.32 (64 methods) lacks ListQueuedTurns, HoldQueuedTurn, and WatchTurns.
	cursorDaemonStartH2CServer(t, cursorSock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent.v1.AgentHostService/ListQueuedTurns",
			"/agent.v1.AgentHostService/HoldQueuedTurn",
			"/agent.v1.AgentHostService/WatchTurns":
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "method not implemented on Cursor 3.32")
		case "/agent.v1.AgentHostService/CancelQueuedTurn":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cancelled": true})
		case "/agent.v1.AgentHostService/ReorderQueuedTurns":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case "/agent.v1.AgentHostService/EditQueuedTurn":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"edited": true})
		default:
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "unknown")
		}
	}))

	ctx := context.Background()
	grokClient := NewCursorDaemonClient(grokSock)
	defer grokClient.Close()

	ql, err := grokClient.ListQueuedTurns(ctx, "sess-q")
	if err != nil || ql.QueueRevision != 7 || len(ql.Turns) != 2 || ql.Turns[0].TurnID != "q1" {
		t.Fatalf("ListQueuedTurns mismatch: err=%v resp=%+v", err, ql)
	}
	holdResp, err := grokClient.HoldQueuedTurn(ctx, &CursorDaemonHoldQueuedTurnRequest{SessionID: "sess-q", TurnID: "q1", Held: true})
	if err != nil || !holdResp.Applied {
		t.Fatalf("HoldQueuedTurn mismatch: err=%v resp=%+v", err, holdResp)
	}
	cancelResp, err := grokClient.CancelQueuedTurn(ctx, &CursorDaemonCancelQueuedTurnRequest{SessionID: "sess-q", TurnID: "q2", Reason: "skip"})
	if err != nil || !cancelResp.Cancelled {
		t.Fatalf("CancelQueuedTurn mismatch: err=%v resp=%+v", err, cancelResp)
	}
	if _, err := grokClient.ReorderQueuedTurns(ctx, "sess-q", []string{"q2", "q1"}); err != nil {
		t.Fatalf("ReorderQueuedTurns failed: %v", err)
	}
	mu.Lock()
	if !reflect.DeepEqual(lastOrder, []string{"q2", "q1"}) {
		mu.Unlock()
		t.Fatalf("ReorderQueuedTurns order = %v", lastOrder)
	}
	mu.Unlock()

	editUser, err := grokClient.EditQueuedTurn(ctx, &CursorDaemonEditQueuedTurnRequest{
		SessionID:   "sess-q",
		TurnID:      "q1",
		UserMessage: &CursorDaemonQueuedUserMessageEdit{Text: "updated prompt"},
	})
	if err != nil || !editUser.Edited {
		t.Fatalf("EditQueuedTurn(userMessage) mismatch: err=%v resp=%+v", err, editUser)
	}
	mu.Lock()
	if um, _ := lastEdit["userMessage"].(map[string]any); um == nil || um["text"] != "updated prompt" {
		mu.Unlock()
		t.Fatalf("EditQueuedTurn(userMessage) wire payload mismatch: %+v", lastEdit)
	}
	mu.Unlock()

	editShell, err := grokClient.EditQueuedTurn(ctx, &CursorDaemonEditQueuedTurnRequest{
		SessionID:    "sess-q",
		TurnID:       "q1",
		ShellCommand: &CursorDaemonQueuedShellCommandEdit{Command: "git status"},
	})
	if err != nil || !editShell.Edited {
		t.Fatalf("EditQueuedTurn(shellCommand) mismatch: err=%v resp=%+v", err, editShell)
	}
	mu.Lock()
	if sc, _ := lastEdit["shellCommand"].(map[string]any); sc == nil || sc["command"] != "git status" {
		mu.Unlock()
		t.Fatalf("EditQueuedTurn(shellCommand) wire payload mismatch: %+v", lastEdit)
	}
	mu.Unlock()

	// Verify graceful unimplemented handling on Cursor 3.32.
	c332 := NewCursorDaemonClient(cursorSock)
	defer c332.Close()

	if _, err := c332.ListQueuedTurns(ctx, "sess-q"); !IsCursorDaemonUnimplemented(err) {
		t.Fatalf("expected unimplemented for Cursor 3.32 ListQueuedTurns, got %v", err)
	}
	if _, err := c332.HoldQueuedTurn(ctx, &CursorDaemonHoldQueuedTurnRequest{SessionID: "sess-q", TurnID: "q1", Held: true}); !IsCursorDaemonUnimplemented(err) {
		t.Fatalf("expected unimplemented for Cursor 3.32 HoldQueuedTurn, got %v", err)
	}
	if err := c332.WatchTurns(ctx, "client-1", nil); !IsCursorDaemonUnimplemented(err) {
		t.Fatalf("expected unimplemented for Cursor 3.32 WatchTurns, got %v", err)
	}
	if resp, err := c332.CancelQueuedTurn(ctx, &CursorDaemonCancelQueuedTurnRequest{SessionID: "sess-q", TurnID: "q1"}); err != nil || !resp.Cancelled {
		t.Fatalf("Cursor 3.32 CancelQueuedTurn failed: err=%v resp=%+v", err, resp)
	}
}

func TestCursorDaemonServerStreaming(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-s-")
	sock := filepath.Join(dir, "daemon.sock")

	idleStarted := make(chan struct{}, 2)

	cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/connect+json" || r.Header.Get("Connect-Protocol-Version") != "1" {
			cursorDaemonWriteConnectErr(w, http.StatusUnsupportedMediaType, CursorDaemonCodeInvalidArgument, "expected application/connect+json")
			return
		}
		reqJSON, err := cursorDaemonReadReqFrame(r.Body)
		if err != nil {
			cursorDaemonWriteConnectErr(w, http.StatusBadRequest, CursorDaemonCodeInvalidArgument, err.Error())
			return
		}
		var req map[string]any
		_ = json.Unmarshal(reqJSON, &req)

		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)

		switch r.URL.Path {
		case "/agent.v1.AgentHostService/WatchSessionInteractions":
			switch req["sessionId"] {
			case "multi":
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[{"interactionId":"int-1","turnId":"t1","interactionQuery":{"id":10,"askQuestionInteractionQuery":{"toolCallId":"tc-1","args":{"title":"Pick one","questions":[{"id":"q1","prompt":"Continue?"}]}}}}]}}`))
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"state":{"interactions":[]}}`))
				_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
			case "end-err":
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[]}}`))
				_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{"error":{"code":"permission_denied","message":"session closed"}}`))
			case "oversize":
				// Declare a frame larger than maxFrameBytes without needing to send all bytes.
				var hdr [5]byte
				hdr[0] = 0x00
				binary.BigEndian.PutUint32(hdr[1:5], 4096)
				_, _ = w.Write(hdr[:])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			case "truncated":
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[]}}`))
			case "hang":
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[]}}`))
				select {
				case idleStarted <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			}
		case "/agent.v1.AgentHostService/WatchTurns":
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"ready":{}}`))
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"turn":{"sessionId":"s1","started":{"turnId":"t1"}}}`))
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"turn":{"sessionId":"s1","settled":{"turnId":"t1","outcome":"AGENT_HOST_TURN_OUTCOME_COMPLETED","settledAtMs":"1700000001234"}}}`))
			_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
		case "/agent.v1.AgentHostService/WatchSessionTurnLifecycle":
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"ready":{}}`))
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"lifecycle":{"turnId":"t1","firstMessage":{"ms":120}}}`))
			_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
		case "/agent.v1.AgentHostService/AttachSession":
			_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"eventId":"7","turnStarted":{"turnId":"t1"}}`))
			_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
		}
	}))

	client := NewCursorDaemonClient(sock, WithCursorDaemonMaxFrameBytes(1024))
	defer client.Close()
	ctx := context.Background()

	t.Run("multi-frame WatchSessionInteractions", func(t *testing.T) {
		var events []CursorDaemonInteractionsEvent
		if err := client.WatchSessionInteractions(ctx, "multi", func(ev CursorDaemonInteractionsEvent) error {
			events = append(events, ev)
			return nil
		}); err != nil {
			t.Fatalf("WatchSessionInteractions failed: %v", err)
		}
		if len(events) != 2 || events[0].Snapshot == nil || len(events[0].Snapshot.Interactions) != 1 || events[0].Snapshot.Interactions[0].Kind() != "askQuestionInteractionQuery" {
			t.Fatalf("unexpected interaction events: %+v", events)
		}
		if events[1].State == nil || len(events[1].State.Interactions) != 0 {
			t.Fatalf("expected empty cleared state in frame 2, got %+v", events[1])
		}
	})

	t.Run("multi-frame WatchTurns, WatchSessionTurnLifecycle, AttachSession", func(t *testing.T) {
		var turns []CursorDaemonWatchTurnsEvent
		if err := client.WatchTurns(ctx, "am-1", func(ev CursorDaemonWatchTurnsEvent) error {
			turns = append(turns, ev)
			return nil
		}); err != nil {
			t.Fatalf("WatchTurns failed: %v", err)
		}
		if len(turns) != 3 || turns[0].Ready == nil || turns[1].Turn.Started.TurnID != "t1" || turns[2].Turn.Settled.Outcome != CursorDaemonTurnOutcomeCompleted || *turns[2].Turn.Settled.SettledAtMs != 1700000001234 {
			t.Fatalf("WatchTurns mismatch: %+v", turns)
		}

		var lc []CursorDaemonTurnLifecycleEvent
		if err := client.WatchSessionTurnLifecycle(ctx, "s1", func(ev CursorDaemonTurnLifecycleEvent) error {
			lc = append(lc, ev)
			return nil
		}); err != nil {
			t.Fatalf("WatchSessionTurnLifecycle failed: %v", err)
		}
		if len(lc) != 2 || lc[0].Ready == nil || lc[1].Lifecycle.TurnID != "t1" {
			t.Fatalf("WatchSessionTurnLifecycle mismatch: %+v", lc)
		}

		var attach []CursorDaemonSessionEvent
		if err := client.AttachSession(ctx, &CursorDaemonAttachSessionRequest{SessionID: "s1"}, func(ev CursorDaemonSessionEvent) error {
			attach = append(attach, ev)
			return nil
		}); err != nil {
			t.Fatalf("AttachSession failed: %v", err)
		}
		if len(attach) != 1 || attach[0].EventID != 7 || attach[0].TurnStarted.TurnID != "t1" {
			t.Fatalf("AttachSession mismatch: %+v", attach)
		}
	})

	t.Run("end-stream error frame flag 0x02", func(t *testing.T) {
		err := client.WatchSessionInteractions(ctx, "end-err", nil)
		var rpcErr *CursorDaemonRPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != CursorDaemonCodePermissionDenied || !strings.Contains(rpcErr.Message, "session closed") {
			t.Fatalf("expected permission_denied CursorDaemonRPCError, got %v", err)
		}
	})

	t.Run("oversized frame rejected before allocation", func(t *testing.T) {
		err := client.WatchSessionInteractions(ctx, "oversize", nil)
		if !errors.Is(err, ErrCursorDaemonFrameTooLarge) {
			t.Fatalf("expected ErrCursorDaemonFrameTooLarge, got %v", err)
		}
	})

	t.Run("truncated stream without end-stream frame", func(t *testing.T) {
		err := client.WatchSessionInteractions(ctx, "truncated", nil)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF, got %v", err)
		}
	})

	t.Run("context cancellation unblocks active stream", func(t *testing.T) {
		streamCtx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- client.WatchSessionInteractions(streamCtx, "hang", nil)
		}()
		select {
		case <-idleStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for stream start")
		}
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("WatchSessionInteractions did not exit after context cancel")
		}
	})

	t.Run("ErrCursorDaemonStopStream ends cleanly", func(t *testing.T) {
		seen := 0
		err := client.WatchTurns(ctx, "am-1", func(CursorDaemonWatchTurnsEvent) error {
			seen++
			return ErrCursorDaemonStopStream
		})
		if err != nil || seen != 1 {
			t.Fatalf("expected clean early stop after 1 frame, got err=%v seen=%d", err, seen)
		}
	})
}

func TestCursorDaemonRespondToAllFourHumanInteractions(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-i-")
	sock := filepath.Join(dir, "daemon.sock")

	var mu sync.Mutex
	var recorded []map[string]any

	cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent.v1.AgentHostService/WatchSessionInteractions":
			_, _ = cursorDaemonReadReqFrame(r.Body)
			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			snap := map[string]any{
				"snapshot": map[string]any{
					"interactions": []any{
						map[string]any{
							"interactionId": "i-ask",
							"turnId":        "t1",
							"interactionQuery": map[string]any{
								"id": 1,
								"askQuestionInteractionQuery": map[string]any{
									"toolCallId": "tc-ask",
									"args": map[string]any{
										"title": "Confirm deploy",
										"questions": []any{
											map[string]any{
												"id":      "q1",
												"prompt":  "Proceed?",
												"options": []any{map[string]any{"id": "yes", "label": "Yes"}},
											},
										},
									},
								},
							},
						},
						map[string]any{
							"interactionId": "i-plan",
							"turnId":        "t1",
							"interactionQuery": map[string]any{
								"id": 2,
								"createPlanRequestQuery": map[string]any{
									"toolCallId": "tc-plan",
									"args": map[string]any{
										"name":     "Migration",
										"overview": "Upgrade daemon client",
										"plan":     "1. Wire Connect-RPC",
									},
								},
							},
						},
						map[string]any{
							"interactionId": "i-mode",
							"turnId":        "t1",
							"interactionQuery": map[string]any{
								"id": 3,
								"switchModeRequestQuery": map[string]any{
									"args": map[string]any{
										"targetModeId": "agent",
										"explanation":  "Need write access",
										"toolCallId":   "tc-mode",
									},
								},
							},
						},
						map[string]any{
							"interactionId": "i-mcp",
							"turnId":        "t1",
							"interactionQuery": map[string]any{
								"id": 4,
								"mcpAuthRequestQuery": map[string]any{
									"args": map[string]any{
										"serverIdentifier": "github-mcp",
										"toolCallId":       "tc-mcp",
									},
								},
							},
						},
					},
				},
			}
			raw, _ := json.Marshal(snap)
			_ = cursorDaemonWriteFrame(w, 0x00, raw)
			_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
		case "/agent.v1.AgentHostService/RespondToInteraction":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			recorded = append(recorded, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": CursorDaemonInteractionStatusAccepted})
		default:
			cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "unknown")
		}
	}))

	client := NewCursorDaemonClient(sock)
	defer client.Close()
	ctx := context.Background()

	var pending []CursorDaemonPendingInteraction
	if err := client.WatchSessionInteractions(ctx, "sess-int", func(ev CursorDaemonInteractionsEvent) error {
		if ev.Snapshot != nil {
			pending = ev.Snapshot.Interactions
		}
		return nil
	}); err != nil {
		t.Fatalf("WatchSessionInteractions failed: %v", err)
	}
	if len(pending) != 4 {
		t.Fatalf("expected 4 human-blocking queries, got %d", len(pending))
	}
	wantKinds := []string{
		"askQuestionInteractionQuery",
		"createPlanRequestQuery",
		"switchModeRequestQuery",
		"mcpAuthRequestQuery",
	}
	for i, want := range wantKinds {
		if got := pending[i].Kind(); got != want {
			t.Fatalf("pending[%d].Kind() = %q, want %q", i, got, want)
		}
	}

	replies := []*CursorDaemonRespondToInteractionRequest{
		NewCursorDaemonAskQuestionReply("sess-int", "i-ask", 1, []CursorDaemonAskQuestionAnswer{
			{QuestionID: "q1", SelectedOptionIDs: []string{"yes"}},
		}),
		NewCursorDaemonCreatePlanReply("sess-int", "i-plan", 2, "file:///tmp/plan.md", ""),
		NewCursorDaemonSwitchModeReply("sess-int", "i-mode", 3, true, ""),
		NewCursorDaemonMcpAuthReply("sess-int", "i-mcp", 4, false, "denied from mobile"),
		NewCursorDaemonExecApprovalReply("sess-int", "i-exec", true, "approved", []string{"git status"}),
	}
	for _, req := range replies {
		resp, err := client.RespondToInteraction(ctx, req)
		if err != nil || resp.Status != CursorDaemonInteractionStatusAccepted {
			t.Fatalf("RespondToInteraction(%s) failed: err=%v resp=%+v", req.InteractionID, err, resp)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 5 {
		t.Fatalf("expected 5 recorded responses, got %d", len(recorded))
	}

	// Verify exact proto3 JSON oneof field names on the wire.
	ir0 := recorded[0]["interactionResponse"].(map[string]any)
	if _, ok := ir0["askQuestionInteractionResponse"]; !ok {
		t.Fatalf("missing askQuestionInteractionResponse in %+v", ir0)
	}
	ir1 := recorded[1]["interactionResponse"].(map[string]any)
	cp := ir1["createPlanRequestResponse"].(map[string]any)["result"].(map[string]any)
	if cp["planUri"] != "file:///tmp/plan.md" || cp["success"] == nil {
		t.Fatalf("unexpected createPlanRequestResponse: %+v", ir1)
	}
	ir2 := recorded[2]["interactionResponse"].(map[string]any)
	sw := ir2["switchModeRequestResponse"].(map[string]any)
	if sw["approved"] == nil {
		t.Fatalf("unexpected switchModeRequestResponse: %+v", ir2)
	}
	ir3 := recorded[3]["interactionResponse"].(map[string]any)
	ma := ir3["mcpAuthRequestResponse"].(map[string]any)["rejected"].(map[string]any)
	if ma["reason"] != "denied from mobile" {
		t.Fatalf("unexpected mcpAuthRequestResponse: %+v", ir3)
	}
	ea := recorded[4]["execApproval"].(map[string]any)
	if ea["approved"] != true {
		t.Fatalf("unexpected execApproval: %+v", recorded[4])
	}
}

func TestCursorDaemonAuthErrorNeverLeaksToken(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-sec-")
	sock := filepath.Join(dir, "daemon.sock")

	const secretTok = "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.SUPER_SECRET_ACCESS_TOKEN_987654321"
	const secretProxy = "Basic U1VQRVJfU0VDUkVUX1BST1hZX0FVVEg="

	cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["clientInstanceId"] == "reject-inline" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accepted":        false,
				"rejectionReason": "token rejected: " + secretTok,
			})
			return
		}
		cursorDaemonWriteConnectErr(w, http.StatusUnauthorized, CursorDaemonCodeUnauthenticated,
			"invalid bearer "+secretTok+" proxy="+secretProxy)
	}))

	client := NewCursorDaemonClient(sock)
	defer client.Close()
	ctx := context.Background()

	_, err := client.UpdateDaemonAuth(ctx, &CursorDaemonUpdateAuthRequest{
		ClientInstanceID: "fail-http",
		AccessToken:      secretTok,
		ProxySettings:    &CursorDaemonProxySettings{ProxyURL: "http://127.0.0.1:8080", ProxyAuthorization: secretProxy},
	})
	if err == nil {
		t.Fatal("expected error on unauthorized UpdateDaemonAuth")
	}
	if strings.Contains(err.Error(), secretTok) || strings.Contains(err.Error(), secretProxy) {
		t.Fatalf("UpdateDaemonAuth error leaked secret: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in scrubbed error, got %q", err.Error())
	}

	resp, err := client.UpdateDaemonAuth(ctx, &CursorDaemonUpdateAuthRequest{
		ClientInstanceID: "reject-inline",
		AccessToken:      secretTok,
	})
	if err != nil {
		t.Fatalf("unexpected error on inline rejection: %v", err)
	}
	if resp.Accepted || strings.Contains(resp.RejectionReason, secretTok) || !strings.Contains(resp.RejectionReason, "[REDACTED]") {
		t.Fatalf("rejectionReason leaked or unredacted: %+v", resp)
	}

	deadClient := NewCursorDaemonClient(filepath.Join(dir, "missing.sock"))
	defer deadClient.Close()
	if _, err := deadClient.UpdateDaemonAuth(ctx, &CursorDaemonUpdateAuthRequest{
		ClientInstanceID: "dead-sock",
		AccessToken:      secretTok,
	}); err == nil || strings.Contains(err.Error(), secretTok) {
		t.Fatalf("transport error leaked token or nil: %v", err)
	}
}

func TestCursorDaemonProtocolModesHTTP1AndAuto(t *testing.T) {
	dir := cursorDaemonShortTempDir(t, "am-cd-p-")
	h1Sock := filepath.Join(dir, "h1.sock")

	cursorDaemonStartHTTP1Server(t, h1Sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"daemonVersion": "3.32.10", "processPid": 111})
	}))

	h1Client := NewCursorDaemonClient(h1Sock, WithCursorDaemonProtocolMode(CursorDaemonProtocolHTTP1))
	defer h1Client.Close()
	if info, err := h1Client.GetDaemonInfo(context.Background(), nil); err != nil || info.DaemonVersion != "3.32.10" {
		t.Fatalf("HTTP/1.1 client failed: err=%v info=%+v", err, info)
	}

	autoClient := NewCursorDaemonClient(h1Sock, WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto))
	defer autoClient.Close()
	if info, err := autoClient.GetDaemonInfo(context.Background(), nil); err != nil || info.DaemonVersion != "3.32.10" {
		t.Fatalf("Auto client HTTP/1.1 fallback failed: err=%v info=%+v", err, info)
	}
}

func TestCursorDaemonSocketDiscoveryAndRuntimeDetection(t *testing.T) {
	home := cursorDaemonShortTempDir(t, "am-cd-d-")

	// 1. Stale dead-PID socket in .grok/agent-host-daemon must be skipped.
	grokDir := filepath.Join(home, ".grok", "agent-host-daemon")
	if err := os.MkdirAll(grokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleSock := filepath.Join(grokDir, "daemon.sock")
	staleLn, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = staleLn.Close() })
	deadMeta, _ := json.Marshal(map[string]any{"pid": cursorDaemonDeadPID(t)})
	_ = os.WriteFile(filepath.Join(grokDir, "daemon.json"), deadMeta, 0o600)

	// 2. Live h2c socket in .molten-glass.
	mgDir := filepath.Join(home, ".molten-glass")
	if err := os.MkdirAll(mgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mgSock := filepath.Join(mgDir, "daemon.sock")
	cursorDaemonStartH2CServer(t, mgSock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"daemonVersion": "3.34.23",
			"processPid":    os.Getpid(),
			"capabilities":  []string{"history_tree.v1", "agent_host_proposed_memory.v1"},
		})
	}))
	liveMeta, _ := json.Marshal(map[string]any{"pid": os.Getpid()})
	_ = os.WriteFile(filepath.Join(mgDir, "daemon.json"), liveMeta, 0o600)

	// 3. Live h2c socket in .cursor-agents/backends/b1/daemon.sock.
	backendDir := filepath.Join(home, ".cursor-agents", "backends", "b1")
	if err := os.MkdirAll(backendDir, 0o700); err != nil {
		t.Fatal(err)
	}
	backendSock := filepath.Join(backendDir, "daemon.sock")
	cursorDaemonStartH2CServer(t, backendSock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"daemonVersion": "3.32.10",
			"processPid":    os.Getpid(),
		})
	}))

	// 4. Live h2c socket in .agent-monitor/cursor-agents/daemon.sock.
	amDir := filepath.Join(home, ".agent-monitor", "cursor-agents")
	if err := os.MkdirAll(amDir, 0o700); err != nil {
		t.Fatal(err)
	}
	amSock := filepath.Join(amDir, "daemon.sock")
	cursorDaemonStartH2CServer(t, amSock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"daemonVersion": "3.34.23", "processPid": os.Getpid()})
	}))

	found := DiscoverCursorDaemonSockets(context.Background(), CursorDaemonDiscoverOptions{
		HomeDir:   home,
		ProbeInfo: true,
	})
	if len(found) != 3 {
		t.Fatalf("expected 3 live sockets (skipping dead-PID grok), got %d: %+v", len(found), found)
	}
	if found[0].SocketPath != mgSock || !found[0].Capabilities.HasQueueControls || !found[0].Capabilities.HasMemoryService {
		t.Fatalf("unexpected molten-glass discovery: %+v", found[0])
	}
	if found[1].SocketPath != backendSock || found[1].Source != "cursor-agents:backend" || found[1].Capabilities.HasQueueControls {
		t.Fatalf("unexpected backend discovery: %+v", found[1])
	}
	if found[2].SocketPath != amSock || found[2].Source != "agent-monitor" {
		t.Fatalf("unexpected agent-monitor discovery: %+v", found[2])
	}

	// Runtime discovery prefers Grok Build (75-method schema) over Cursor (64-method schema).
	appsDir := t.TempDir()
	makeBundle := func(name, version, daemonJS string) string {
		app := filepath.Join(appsDir, name+".app")
		nodeDir := filepath.Join(app, "Contents", "Resources", "app", "resources", "helpers")
		scriptDir := filepath.Join(app, "Contents", "Resources", "app", "extensions", "cursor-agent-host", "dist", "agent-host-daemon", "dist", "bin")
		if err := os.MkdirAll(nodeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(scriptDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(nodeDir, "node"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		_ = os.WriteFile(filepath.Join(scriptDir, "daemon.cjs"), []byte(daemonJS), 0o644)
		_ = os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte("<plist><dict><key>CFBundleShortVersionString</key><string>"+version+"</string></dict></plist>"), 0o644)
		return app
	}

	grokBundle := makeBundle("Grok Build", "3.34.23", `
		define_AGENT_HOST_DAEMON_BUILD_INFO_default={cursorVersion:"3.34.23"};
		AgentHostService={typeName:"agent.v1.AgentHostService",methods:{
			getDaemonInfo:{name:"GetDaemonInfo",I:Req,O:Resp,kind:MethodKind.Unary},
			holdQueuedTurn:{name:"HoldQueuedTurn",I:Req,O:Resp,kind:MethodKind.Unary},
			cancelQueuedTurn:{name:"CancelQueuedTurn",I:Req,O:Resp,kind:MethodKind.Unary},
			reorderQueuedTurns:{name:"ReorderQueuedTurns",I:Req,O:Resp,kind:MethodKind.Unary},
			editQueuedTurn:{name:"EditQueuedTurn",I:Req,O:Resp,kind:MethodKind.Unary},
			listQueuedTurns:{name:"ListQueuedTurns",I:Req,O:Resp,kind:MethodKind.Unary},
			watchTurns:{name:"WatchTurns",I:Req,O:Resp,kind:MethodKind.ServerStreaming},
			watchSessionTurnLifecycle:{name:"WatchSessionTurnLifecycle",I:Req,O:Resp,kind:MethodKind.ServerStreaming}
		}};
		AgentHostMemoryService={typeName:"agent.v1.AgentHostMemoryService",methods:{}};
		"--stop-on-stdin-close --enable-proposal GROK_BUILD_API_KEY CURSOR_API_KEY";
	`)
	cursorBundle := makeBundle("Cursor", "3.32.10", `
		define_AGENT_HOST_DAEMON_BUILD_INFO_default={cursorVersion:"3.32.10"};
		AgentHostService={typeName:"agent.v1.AgentHostService",methods:{
			getDaemonInfo:{name:"GetDaemonInfo",I:Req,O:Resp,kind:MethodKind.Unary},
			cancelQueuedTurn:{name:"CancelQueuedTurn",I:Req,O:Resp,kind:MethodKind.Unary},
			reorderQueuedTurns:{name:"ReorderQueuedTurns",I:Req,O:Resp,kind:MethodKind.Unary},
			editQueuedTurn:{name:"EditQueuedTurn",I:Req,O:Resp,kind:MethodKind.Unary},
			watchSessionTurnLifecycle:{name:"WatchSessionTurnLifecycle",I:Req,O:Resp,kind:MethodKind.ServerStreaming}
		}};
		"CURSOR_API_KEY";
	`)

	rtPref, err := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{AppBundles: []string{grokBundle, cursorBundle}})
	if err != nil {
		t.Fatalf("FindCursorDaemonRuntime(preferred) failed: %v", err)
	}
	if rtPref.AppName != "Grok Build" || rtPref.Version != "3.34.23" || rtPref.Capabilities.MethodCount != 8 ||
		!rtPref.Capabilities.HasQueueControls || !rtPref.Capabilities.HasWatchTurns ||
		!rtPref.Capabilities.HasMemoryService || !rtPref.Capabilities.HasStopOnStdinClose ||
		!rtPref.Capabilities.SupportsGrokBuildAPIKey {
		t.Fatalf("unexpected Grok Build runtime metadata: %+v", rtPref)
	}

	rtCur, err := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{AppBundles: []string{filepath.Join(appsDir, "Missing.app"), cursorBundle}})
	if err != nil {
		t.Fatalf("FindCursorDaemonRuntime(cursor fallback) failed: %v", err)
	}
	if rtCur.AppName != "Cursor" || rtCur.Version != "3.32.10" || rtCur.Capabilities.MethodCount != 5 ||
		rtCur.Capabilities.HasQueueControls || !rtCur.Capabilities.HasBasicQueueControls ||
		rtCur.Capabilities.HasWatchTurns || rtCur.Capabilities.HasMemoryService ||
		rtCur.Capabilities.HasStopOnStdinClose || !rtCur.Capabilities.SupportsCursorAPIKey {
		t.Fatalf("unexpected Cursor runtime metadata: %+v", rtCur)
	}

	if _, err := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{AppBundles: []string{filepath.Join(appsDir, "Nope.app")}}); !errors.Is(err, ErrCursorDaemonNoRuntime) {
		t.Fatalf("expected ErrCursorDaemonNoRuntime, got %v", err)
	}
}

// TestCursorDaemonHelperProcess acts as an isolated mock daemon.cjs child process for supervisor tests.
func TestCursorDaemonHelperProcess(t *testing.T) {
	if os.Getenv("CURSOR_DAEMON_TEST_HELPER") != "1" {
		return
	}
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		os.Exit(2)
	}
	daemonArgs := args[sep+1:]
	var sockPath string
	var hasStopOnStdin bool
	for i := 0; i < len(daemonArgs); i++ {
		switch daemonArgs[i] {
		case "--listen":
			if i+1 < len(daemonArgs) {
				sockPath = strings.TrimPrefix(daemonArgs[i+1], "unix://")
				i++
			}
		case "--stop-on-stdin-close":
			hasStopOnStdin = true
		}
	}
	if sockPath == "" {
		os.Exit(3)
	}
	if recordFile := os.Getenv("CURSOR_DAEMON_TEST_RECORD"); recordFile != "" {
		rec := map[string]any{
			"args":             daemonArgs,
			"allowEnvFallback": os.Getenv(cursorDaemonEnvAllowAPIKeyFallback),
			"hasGrokKey":       os.Getenv(cursorDaemonEnvGrokBuildAPIKey) != "",
			"hasCursorKey":     os.Getenv(cursorDaemonEnvCursorAPIKey) != "",
		}
		b, _ := json.Marshal(rec)
		_ = os.WriteFile(recordFile, b, 0o600)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		os.Exit(4)
	}
	defer ln.Close()

	var mu sync.Mutex
	resolved := map[string]bool{}
	var authPushed bool
	shutdownCh := make(chan struct{})
	var closeOnce sync.Once
	triggerShutdown := func() { closeOnce.Do(func() { close(shutdownCh) }) }

	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Protocols: &protos,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent.v1.AgentHostService/GetDaemonInfo":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"daemonVersion":    "3.34.23",
					"localLoopEnabled": true,
					"listenAddress":    "unix://" + sockPath,
					"processPid":       os.Getpid(),
					"capabilities":     []string{"history_tree.v1", "agent_host_proposed_memory.v1"},
				})
			case "/agent.v1.AgentHostService/UpdateDaemonAuth":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				mu.Lock()
				authPushed = req["accessToken"] != ""
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "privacyMode": "PRIVACY_MODE_NO_STORAGE"})
			case "/agent.v1.AgentHostService/WatchSessionInteractions":
				_, _ = cursorDaemonReadReqFrame(r.Body)
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(http.StatusOK)
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[{"interactionId":"sup-int-1","turnId":"t-sup","interactionQuery":{"id":5,"switchModeRequestQuery":{"args":{"targetModeId":"agent","explanation":"edit code","toolCallId":"tc-sup"}}}}]}}`))
				select {
				case <-r.Context().Done():
				case <-shutdownCh:
					_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
				}
			case "/agent.v1.AgentHostService/RespondToInteraction":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				id, _ := req["interactionId"].(string)
				mu.Lock()
				resolved[id] = true
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"status": CursorDaemonInteractionStatusAccepted})
			case "/agent.v1.AgentHostService/ShutdownDaemon":
				mu.Lock()
				_ = authPushed
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"shutdownScheduled": true})
				go func() {
					time.Sleep(15 * time.Millisecond)
					triggerShutdown()
				}()
			default:
				cursorDaemonWriteConnectErr(w, http.StatusNotFound, CursorDaemonCodeUnimplemented, "unknown")
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()

	if hasStopOnStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			triggerShutdown()
		}()
	}

	<-shutdownCh
	_ = srv.Close()
	os.Exit(0)
}

func TestCursorDaemonSupervisorLifecycleAndWatches(t *testing.T) {
	baseDir := cursorDaemonShortTempDir(t, "am-cd-sup-")
	recordFile := filepath.Join(baseDir, "child-record.json")

	// Ambient API keys must be stripped when using pushed auth mode.
	t.Setenv(cursorDaemonEnvAllowAPIKeyFallback, "1")
	t.Setenv(cursorDaemonEnvGrokBuildAPIKey, "ambient-grok-should-not-leak")
	t.Setenv(cursorDaemonEnvCursorAPIKey, "ambient-cursor-should-not-leak")

	rt := &CursorDaemonRuntime{
		AppName:          "Grok Build",
		Version:          "3.34.23",
		NodePath:         "/fake/node",
		DaemonScriptPath: "/fake/daemon.cjs",
		Capabilities: CursorDaemonCapabilities{
			MethodCount:             75,
			HasQueueControls:        true,
			HasBasicQueueControls:   true,
			HasWatchTurns:           true,
			HasWatchTurnLifecycle:   true,
			HasMemoryService:        true,
			HasStopOnStdinClose:     true,
			HasEnableProposal:       true,
			SupportsGrokBuildAPIKey: true,
			SupportsCursorAPIKey:    true,
		},
	}

	changeCh := make(chan []CursorDaemonPendingInteraction, 4)
	sup := NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{
		Runtime:          rt,
		BaseDir:          baseDir,
		EnableProposals:  []string{"memory"},
		AuthMode:         CursorDaemonAuthPushed,
		StartupTimeout:   5 * time.Second,
		ShutdownTimeout:  3 * time.Second,
		ClientInstanceID: "am-sup-test",
		CommandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
			cmdArgs := append([]string{"-test.run=^TestCursorDaemonHelperProcess$", "--"}, args...)
			cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
			return cmd
		},
		OnInteractionChange: func(_ string, pending []CursorDaemonPendingInteraction) {
			select {
			case changeCh <- pending:
			default:
			}
		},
	})

	// Wrap CommandFactory env injection via t.Setenv for test helper trigger.
	t.Setenv("CURSOR_DAEMON_TEST_HELPER", "1")
	t.Setenv("CURSOR_DAEMON_TEST_RECORD", recordFile)

	info, err := sup.Start(context.Background())
	if err != nil {
		t.Fatalf("supervisor Start failed: %v", err)
	}
	t.Cleanup(func() { _ = sup.Stop(context.Background()) })

	if info.DaemonVersion != "3.34.23" || !info.LocalLoopEnabled {
		t.Fatalf("unexpected supervisor DaemonInfo: %+v", info)
	}

	// Verify exact CLI flags and stripped ambient API key env in pushed-auth mode.
	recRaw, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("read child record: %v", err)
	}
	var rec struct {
		Args             []string `json:"args"`
		AllowEnvFallback string   `json:"allowEnvFallback"`
		HasGrokKey       bool     `json:"hasGrokKey"`
		HasCursorKey     bool     `json:"hasCursorKey"`
	}
	if err := json.Unmarshal(recRaw, &rec); err != nil {
		t.Fatalf("decode child record: %v", err)
	}
	joinedArgs := strings.Join(rec.Args, " ")
	for _, want := range []string{
		"--listen unix://" + filepath.Join(baseDir, "daemon.sock"),
		"--agents-dir " + baseDir,
		"--blobs-dir " + baseDir,
		"--mcp-state-dir " + filepath.Join(baseDir, "mcp"),
		"--local-loop",
		"--trusted-workspaces on",
		"--stop-on-stdin-close",
		"--enable-proposal memory",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("supervisor args missing %q: %v", want, rec.Args)
		}
	}
	if rec.AllowEnvFallback != "" || rec.HasGrokKey || rec.HasCursorKey {
		t.Fatalf("pushed-auth mode must strip ambient API key env vars: %+v", rec)
	}

	// Push auth in memory.
	authResp, err := sup.PushAuth(context.Background(), CursorDaemonAuthInput{
		AccessToken: "ephemeral-mem-token",
		ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli(),
	})
	if err != nil || !authResp.Accepted {
		t.Fatalf("PushAuth failed: err=%v resp=%+v", err, authResp)
	}

	// Start interaction watch and verify pending store populates and resolves cleanly.
	if err := sup.WatchSessionInteractions(context.Background(), "sess-sup-1"); err != nil {
		t.Fatalf("WatchSessionInteractions failed: %v", err)
	}
	select {
	case items := <-changeCh:
		if len(items) != 1 || items[0].InteractionID != "sup-int-1" || items[0].Kind() != "switchModeRequestQuery" {
			t.Fatalf("unexpected watched interaction: %+v", items)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for watched interaction")
	}

	if got := sup.PendingInteractions("sess-sup-1"); len(got) != 1 {
		t.Fatalf("PendingInteractions count = %d, want 1", len(got))
	}
	if all := sup.AllPendingInteractions(); len(all["sess-sup-1"]) != 1 {
		t.Fatalf("AllPendingInteractions mismatch: %+v", all)
	}

	resp, err := sup.RespondToInteraction(context.Background(), NewCursorDaemonSwitchModeReply("sess-sup-1", "sup-int-1", 5, true, ""))
	if err != nil || resp.Status != CursorDaemonInteractionStatusAccepted {
		t.Fatalf("RespondToInteraction failed: err=%v resp=%+v", err, resp)
	}
	if got := sup.PendingInteractions("sess-sup-1"); len(got) != 0 {
		t.Fatalf("expected resolved interaction pruned from local cache, got %+v", got)
	}

	// Clean Stop must tear down watcher and child process cleanly.
	if err := sup.Stop(context.Background()); err != nil {
		t.Fatalf("supervisor Stop failed: %v", err)
	}
	if sup.Client() != nil || sup.DaemonInfo() != nil {
		t.Fatal("expected nil client and info after Stop")
	}
}

func TestCursorDaemonSupervisorAPIKeyEnvAndCursor332Flags(t *testing.T) {
	baseDir := cursorDaemonShortTempDir(t, "am-cd-env-")
	cursorRT := &CursorDaemonRuntime{
		AppName:          "Cursor",
		Version:          "3.32.10",
		NodePath:         "/fake/node",
		DaemonScriptPath: "/fake/cursor-daemon.cjs",
		Capabilities: CursorDaemonCapabilities{
			MethodCount:             64,
			HasBasicQueueControls:   true,
			HasWatchTurnLifecycle:   true,
			HasStopOnStdinClose:     false,
			HasEnableProposal:       false,
			SupportsGrokBuildAPIKey: false,
			SupportsCursorAPIKey:    true,
		},
	}

	sup := NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{
		Runtime:         cursorRT,
		BaseDir:         baseDir,
		EnableProposals: []string{"memory"},
		AuthMode:        CursorDaemonAuthAPIKeyEnv,
		APIKey:          "sk-test-child-only",
	})

	args, err := sup.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs failed: %v", err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--stop-on-stdin-close") || strings.Contains(joined, "--enable-proposal") {
		t.Fatalf("Cursor 3.32 args must omit unsupported flags, got %v", args)
	}

	env := sup.BuildEnv([]string{"PATH=/usr/bin", "CURSOR_API_KEY=old-ambient"})
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap[cursorDaemonEnvAllowAPIKeyFallback] != "1" {
		t.Fatalf("missing %s=1 in child env", cursorDaemonEnvAllowAPIKeyFallback)
	}
	if envMap[cursorDaemonEnvCursorAPIKey] != "sk-test-child-only" {
		t.Fatalf("expected child CURSOR_API_KEY set, got %q", envMap[cursorDaemonEnvCursorAPIKey])
	}
	if _, hasGrok := envMap[cursorDaemonEnvGrokBuildAPIKey]; hasGrok {
		t.Fatal("Cursor 3.32 env should not set GROK_BUILD_API_KEY")
	}
}

func TestCursorDaemonInt64Proto3JSON(t *testing.T) {
	type sample struct {
		A CursorDaemonInt64  `json:"a"`
		B *CursorDaemonInt64 `json:"b,omitempty"`
	}
	bVal := CursorDaemonInt64(9876543210123)
	raw, err := json.Marshal(sample{A: 1700000000000, B: &bVal})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"a":"1700000000000","b":"9876543210123"}` {
		t.Fatalf("proto3 JSON int64 must encode as quoted string, got %s", raw)
	}
	var fromStr, fromNum sample
	if err := json.Unmarshal([]byte(`{"a":"1700000000000","b":"9876543210123"}`), &fromStr); err != nil {
		t.Fatalf("unmarshal string int64 failed: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"a":1700000000000,"b":9876543210123}`), &fromNum); err != nil {
		t.Fatalf("unmarshal numeric int64 failed: %v", err)
	}
	if fromStr.A != 1700000000000 || *fromStr.B != 9876543210123 || fromNum.A != 1700000000000 || *fromNum.B != 9876543210123 {
		t.Fatalf("decoded mismatch: fromStr=%+v fromNum=%+v", fromStr, fromNum)
	}
}

func TestCursorDaemonSupervisorExitResetAndWatcherResilience(t *testing.T) {
	t.Run("daemon crash resets supervisor state and permits restart", func(t *testing.T) {
		baseDir := cursorDaemonShortTempDir(t, "am-cd-crash-")
		rt := &CursorDaemonRuntime{
			AppName:          "Grok Build",
			Version:          "3.34.23",
			NodePath:         "/fake/node",
			DaemonScriptPath: "/fake/daemon.cjs",
			Capabilities:     CursorDaemonCapabilities{HasStopOnStdinClose: true},
		}
		clearedCh := make(chan []CursorDaemonPendingInteraction, 8)
		sup := NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{
			Runtime:         rt,
			BaseDir:         baseDir,
			StartupTimeout:  5 * time.Second,
			ShutdownTimeout: 2 * time.Second,
			CommandFactory: func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				cmdArgs := append([]string{"-test.run=^TestCursorDaemonHelperProcess$", "--"}, args...)
				return exec.CommandContext(ctx, os.Args[0], cmdArgs...)
			},
			OnInteractionChange: func(_ string, pending []CursorDaemonPendingInteraction) {
				select {
				case clearedCh <- pending:
				default:
				}
			},
		})
		t.Setenv("CURSOR_DAEMON_TEST_HELPER", "1")

		if _, err := sup.Start(context.Background()); err != nil {
			t.Fatalf("initial Start failed: %v", err)
		}
		t.Cleanup(func() { _ = sup.Stop(context.Background()) })

		if err := sup.WatchSessionInteractions(context.Background(), "sess-crash"); err != nil {
			t.Fatalf("WatchSessionInteractions failed: %v", err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && len(sup.PendingInteractions("sess-crash")) == 0 {
			time.Sleep(15 * time.Millisecond)
		}
		if len(sup.PendingInteractions("sess-crash")) != 1 {
			t.Fatal("expected pending interaction before crash")
		}

		// Kill the daemon process directly to simulate an unexpected crash.
		sup.mu.Lock()
		proc := sup.cmd.Process
		sup.mu.Unlock()
		if err := proc.Kill(); err != nil {
			t.Fatalf("kill daemon child: %v", err)
		}

		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && (sup.Client() != nil || sup.DaemonInfo() != nil) {
			time.Sleep(20 * time.Millisecond)
		}
		if sup.Client() != nil || sup.DaemonInfo() != nil {
			t.Fatal("supervisor kept stale client/info after daemon process exited")
		}
		if got := sup.PendingInteractions("sess-crash"); len(got) != 0 {
			t.Fatalf("stale interactions remained after daemon exit: %+v", got)
		}

		// Supervisor must be able to restart cleanly after an unexpected exit.
		info2, err := sup.Start(context.Background())
		if err != nil || info2 == nil {
			t.Fatalf("restart Start after crash failed: info=%+v err=%v", info2, err)
		}
	})

	t.Run("watcher clears stale interactions on error, reconnects, and avoids races", func(t *testing.T) {
		sockPath := filepath.Join(cursorDaemonShortTempDir(t, "am-cd-watch-"), "d.sock")
		var attempts atomic.Int32
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/agent.v1.AgentHostService/WatchSessionInteractions":
				_, _ = cursorDaemonReadReqFrame(r.Body)
				n := attempts.Add(1)
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(http.StatusOK)
				if n == 1 {
					_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[{"interactionId":"i1","turnId":"t1"},{"interactionId":"i2","turnId":"t1"}]}}`))
					time.Sleep(40 * time.Millisecond)
					_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{"error":{"code":"unavailable","message":"dropped"}}`))
					return
				}
				_ = cursorDaemonWriteFrame(w, 0x00, []byte(`{"snapshot":{"interactions":[{"interactionId":"i-fresh","turnId":"t2"}]}}`))
				<-r.Context().Done()
			case "/agent.v1.AgentHostService/RespondToInteraction":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"INTERACTION_RESPONSE_STATUS_ACCEPTED"}`)
			default:
				http.NotFound(w, r)
			}
		})
		cursorDaemonStartH2CServer(t, sockPath, h)

		client := NewCursorDaemonClient(sockPath)
		t.Cleanup(client.Close)

		var sawEmpty atomic.Bool
		var sawFresh atomic.Bool
		sup := NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{
			OnInteractionChange: func(_ string, pending []CursorDaemonPendingInteraction) {
				for _, p := range pending {
					_ = p.InteractionID
					if p.InteractionID == "i-fresh" {
						sawFresh.Store(true)
					}
				}
				if len(pending) == 0 {
					sawEmpty.Store(true)
				}
			},
		})
		sup.mu.Lock()
		sup.started = true
		sup.client = client
		sup.mu.Unlock()
		t.Cleanup(func() { sup.StopWatchingSessionInteractions("s-watch") })

		if err := sup.WatchSessionInteractions(context.Background(), "s-watch"); err != nil {
			t.Fatalf("WatchSessionInteractions: %v", err)
		}

		// Concurrently resolve i1 while snapshots arrive to exercise slice copy safety under -race.
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				_, _ = sup.RespondToInteraction(context.Background(), NewCursorDaemonExecApprovalReply("s-watch", "i1", true, "", nil))
				time.Sleep(5 * time.Millisecond)
			}
		}()

		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) && (!sawEmpty.Load() || !sawFresh.Load()) {
			time.Sleep(25 * time.Millisecond)
		}
		wg.Wait()
		if !sawEmpty.Load() {
			t.Fatal("watcher did not clear stale interactions when stream errored")
		}
		if !sawFresh.Load() {
			t.Fatal("watcher did not reconnect after stream error")
		}
		got := sup.PendingInteractions("s-watch")
		if len(got) != 1 || got[0].InteractionID != "i-fresh" {
			t.Fatalf("unexpected pending interactions after reconnect: %+v", got)
		}
	})
}
