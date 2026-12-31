package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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

func strPtr(s string) *string { return &s }

func TestCodexHookPermissionRequestAllowDenyAndStrictSchema(t *testing.T) {
	var changes atomic.Int32
	mgr := NewCodexHookManager(CodexHookManagerConfig{
		PermissionTimeout: 5 * time.Second,
		OnChange:          func() { changes.Add(1) },
	})
	defer mgr.Close()

	// Verify validator rejects every codex 0.178.0 fail-closed forbidden field.
	badOutputs := []string{
		`{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"no","interrupt":true}}}`,
		`{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"no","interrupt":false}}}`,
		`{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow","updatedInput":{"command":"ls"}}}}`,
		`{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow","updatedPermissions":[]}}}`,
		`{"continue":false,"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"no"}}}`,
		`{"suppressOutput":true,"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`,
		`{"stopReason":"done","hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`,
	}
	for _, raw := range badOutputs {
		if err := ValidateCodexPermissionRequestOutput([]byte(raw)); err == nil {
			t.Fatalf("expected forbidden field rejection for %s", raw)
		}
	}

	req := CodexHookEventInput{
		SessionID:      "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b",
		TurnID:         "turn_1",
		TranscriptPath: strPtr("/tmp/rollout.jsonl"),
		Cwd:            "/tmp/repo",
		HookEventName:  "PermissionRequest",
		Model:          "gpt-5.4",
		PermissionMode: "default",
		ToolName:       "Bash",
		ToolInput:      json.RawMessage(`{"command":"git push origin main"}`),
	}

	// 1. Allow flow.
	allowDone := make(chan CodexPermissionRequestOutput, 1)
	go func() {
		allowDone <- mgr.HandlePermissionRequest(context.Background(), req)
	}()

	var pending []CodexHookPendingPermission
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pending = mgr.PendingPermissions()
		if len(pending) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending permission, got %d", len(pending))
	}
	if pending[0].SessionID != req.SessionID || pending[0].TurnID != "turn_1" || !strings.Contains(pending[0].Summary, "git push origin main") {
		t.Fatalf("unexpected pending permission: %+v", pending[0])
	}
	st, ok := mgr.SessionState(req.SessionID)
	if !ok || st.State != "waiting_approval" || st.PendingApprovals != 1 {
		t.Fatalf("unexpected waiting session state: ok=%v st=%+v", ok, st)
	}

	if err := mgr.ResolvePermission(pending[0].ID, true, ""); err != nil {
		t.Fatalf("ResolvePermission allow: %v", err)
	}
	if err := mgr.ResolvePermission(pending[0].ID, true, ""); !errors.Is(err, ErrCodexHookPermissionNotFound) {
		t.Fatalf("expected ErrCodexHookPermissionNotFound on duplicate resolve, got %v", err)
	}

	out := <-allowDone
	rawAllow, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateCodexPermissionRequestOutput(rawAllow); err != nil {
		t.Fatalf("allow output failed strict schema validation: %v (%s)", err, rawAllow)
	}
	wantAllow := `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`
	if string(rawAllow) != wantAllow {
		t.Fatalf("allow output = %s, want %s", rawAllow, wantAllow)
	}
	st, _ = mgr.SessionState(req.SessionID)
	if st.State != "busy" || st.PendingApprovals != 0 {
		t.Fatalf("session state after resolve = %+v", st)
	}

	// 2. Deny flow with explicit message.
	denyDone := make(chan CodexPermissionRequestOutput, 1)
	go func() {
		denyDone <- mgr.HandlePermissionRequest(context.Background(), req)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pending = mgr.PendingPermissions()
		if len(pending) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending deny permission, got %d", len(pending))
	}
	if err := mgr.ResolvePermission(pending[0].ID, false, "Blocked by operator"); err != nil {
		t.Fatalf("ResolvePermission deny: %v", err)
	}
	outDeny := <-denyDone
	rawDeny, err := json.Marshal(outDeny)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateCodexPermissionRequestOutput(rawDeny); err != nil {
		t.Fatalf("deny output failed strict schema validation: %v (%s)", err, rawDeny)
	}
	wantDeny := `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"Blocked by operator"}}}`
	if string(rawDeny) != wantDeny {
		t.Fatalf("deny output = %s, want %s", rawDeny, wantDeny)
	}
	if changes.Load() < 4 {
		t.Fatalf("expected OnChange >= 4, got %d", changes.Load())
	}
}

func TestCodexHookPermissionRequestTimeoutCancelAndShutdown(t *testing.T) {
	// Timeout fallback returns empty JSON {} so Desktop prompts natively.
	mgr := NewCodexHookManager(CodexHookManagerConfig{
		PermissionTimeout:    60 * time.Millisecond,
		MaxPendingPerSession: 2,
	})
	req := CodexHookEventInput{
		SessionID:     "sess-timeout",
		TurnID:        "turn-1",
		Cwd:           "/tmp/work",
		HookEventName: "PermissionRequest",
		ToolName:      "Bash",
		ToolInput:     json.RawMessage(`{"command":"ls"}`),
	}

	out := mgr.HandlePermissionRequest(context.Background(), req)
	raw, _ := json.Marshal(out)
	if string(raw) != "{}" {
		t.Fatalf("timeout output = %s, want {}", raw)
	}
	if err := ValidateCodexPermissionRequestOutput(raw); err != nil {
		t.Fatalf("timeout fallback failed validation: %v", err)
	}
	if len(mgr.PendingPermissions()) != 0 {
		t.Fatalf("expected 0 pending after timeout, got %+v", mgr.PendingPermissions())
	}
	mgr.Close()

	// Context cancellation unblocks promptly with {}.
	mgr2 := NewCodexHookManager(CodexHookManagerConfig{PermissionTimeout: 10 * time.Second})
	defer mgr2.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	out2 := mgr2.HandlePermissionRequest(ctx, req)
	if raw2, _ := json.Marshal(out2); string(raw2) != "{}" {
		t.Fatalf("cancel output = %s, want {}", raw2)
	}

	// Shutdown unblocks multiple waiters cleanly.
	mgr3 := NewCodexHookManager(CodexHookManagerConfig{PermissionTimeout: 10 * time.Second, MaxPendingPerSession: 2})
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o := mgr3.HandlePermissionRequest(context.Background(), req)
			b, _ := json.Marshal(o)
			results <- string(b)
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(mgr3.PendingPermissions()) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Third concurrent request exceeds MaxPendingPerSession=2 and falls back immediately.
	overflow := mgr3.HandlePermissionRequest(context.Background(), req)
	if b, _ := json.Marshal(overflow); string(b) != "{}" {
		t.Fatalf("overflow output = %s, want {}", b)
	}

	mgr3.Shutdown()
	wg.Wait()
	close(results)
	for r := range results {
		if r != "{}" {
			t.Fatalf("shutdown output = %s, want {}", r)
		}
	}
}

func TestCodexHookStopFollowupDequeueAndLoopGuard(t *testing.T) {
	mgr := NewCodexHookManager(CodexHookManagerConfig{
		MaxAutoFollowups:    2,
		MaxFollowupsPerSess: 3,
	})
	defer mgr.Close()

	if err := mgr.QueueFollowup("", "msg"); err == nil {
		t.Fatal("expected error for empty sessionID")
	}
	if err := mgr.QueueFollowup("sess-1", "   "); err == nil {
		t.Fatal("expected error for blank prompt")
	}
	for _, p := range []string{"step 1", "step 2", "step 3"} {
		if err := mgr.QueueFollowup("sess-1", p); err != nil {
			t.Fatalf("QueueFollowup(%q): %v", p, err)
		}
	}
	if err := mgr.QueueFollowup("sess-1", "step 4"); err == nil {
		t.Fatal("expected queue full error past MaxFollowupsPerSess")
	}
	if got := mgr.ListFollowups("sess-1"); len(got) != 3 || got[0].Prompt != "step 1" || got[2].Prompt != "step 3" {
		t.Fatalf("unexpected ListFollowups: %+v", got)
	}

	// First Stop (stop_hook_active=false) delivers step 1.
	out1 := mgr.HandleStop(CodexHookEventInput{
		SessionID:            "sess-1",
		TurnID:               "turn-1",
		HookEventName:        "Stop",
		StopHookActive:       false,
		LastAssistantMessage: strPtr("Finished initial pass"),
		Cwd:                  "/tmp/repo",
		Model:                "gpt-5.4",
		PermissionMode:       "default",
	})
	if out1.Decision != "block" || out1.Reason != "step 1" {
		t.Fatalf("Stop #1 output = %+v, want block/step 1", out1)
	}
	st, ok := mgr.SessionState("sess-1")
	if !ok || st.LastAssistantMessage != "Finished initial pass" || st.LastTurnID != "turn-1" || st.State != "busy" {
		t.Fatalf("session state after Stop #1 = %+v", st)
	}

	// Second Stop (stop_hook_active=true) delivers step 2 (count reaches MaxAutoFollowups=2).
	out2 := mgr.HandleStop(CodexHookEventInput{
		SessionID:      "sess-1",
		TurnID:         "turn-2",
		HookEventName:  "Stop",
		StopHookActive: true,
	})
	if out2.Decision != "block" || out2.Reason != "step 2" {
		t.Fatalf("Stop #2 output = %+v, want block/step 2", out2)
	}

	// Third Stop (stop_hook_active=true) trips runaway loop guard, leaves step 3 queued, marks idle.
	out3 := mgr.HandleStop(CodexHookEventInput{
		SessionID:      "sess-1",
		TurnID:         "turn-3",
		HookEventName:  "Stop",
		StopHookActive: true,
	})
	if b, _ := json.Marshal(out3); string(b) != "{}" {
		t.Fatalf("Stop #3 guard output = %s, want {}", b)
	}
	if rem := mgr.ListFollowups("sess-1"); len(rem) != 1 || rem[0].Prompt != "step 3" {
		t.Fatalf("remaining followups after guard = %+v, want [step 3]", rem)
	}
	st, _ = mgr.SessionState("sess-1")
	if st.State != "idle" {
		t.Fatalf("expected idle after loop guard, got %q", st.State)
	}

	// SubagentStop must target agent_id and never steal parent session's step 3.
	mgr.HandleLifecycleEvent("UserPromptSubmit", CodexHookEventInput{SessionID: "sess-1", TurnID: "turn-4", Prompt: "go"})
	mgr.HandleLifecycleEvent("SubagentStart", CodexHookEventInput{SessionID: "sess-1", TurnID: "turn-4", AgentID: "sub-1", AgentType: "explorer"})
	subNoQ := mgr.HandleStop(CodexHookEventInput{
		SessionID:     "sess-1",
		TurnID:        "turn-4",
		HookEventName: "SubagentStop",
		AgentID:       "sub-1",
		AgentType:     "explorer",
	})
	if b, _ := json.Marshal(subNoQ); string(b) != "{}" {
		t.Fatalf("SubagentStop without subagent queue stole parent followup: %s", b)
	}
	st, _ = mgr.SessionState("sess-1")
	if st.State != "busy" || len(st.ActiveSubagents) != 0 {
		t.Fatalf("parent state after SubagentStop = %+v", st)
	}

	if err := mgr.QueueFollowup("sub-2", "check edge cases"); err != nil {
		t.Fatal(err)
	}
	subQ := mgr.HandleStop(CodexHookEventInput{
		SessionID:     "sess-1",
		TurnID:        "turn-4",
		HookEventName: "SubagentStop",
		AgentID:       "sub-2",
		AgentType:     "explorer",
	})
	if subQ.Decision != "block" || subQ.Reason != "check edge cases" {
		t.Fatalf("SubagentStop targeted followup = %+v", subQ)
	}

	mgr.ClearFollowups("sess-1")
	if got := mgr.ListFollowups("sess-1"); len(got) != 0 {
		t.Fatalf("ClearFollowups left %+v", got)
	}

	// MaxAutoFollowups=1 refuses any stop_hook_active=true even with fresh manager state.
	strictMgr := NewCodexHookManager(CodexHookManagerConfig{MaxAutoFollowups: 1})
	defer strictMgr.Close()
	_ = strictMgr.QueueFollowup("sess-strict", "do not loop")
	outStrict := strictMgr.HandleStop(CodexHookEventInput{
		SessionID:      "sess-strict",
		HookEventName:  "Stop",
		StopHookActive: true,
	})
	if b, _ := json.Marshal(outStrict); string(b) != "{}" {
		t.Fatalf("strict stop_hook_active guard output = %s, want {}", b)
	}
}

func TestCodexHookLifecycleTransitionsAndConcurrency(t *testing.T) {
	mgr := NewCodexHookManager(CodexHookManagerConfig{
		PermissionTimeout: 2 * time.Second,
		MaxSessions:       4,
	})
	defer mgr.Close()

	sid := "sess-life"
	mgr.HandleLifecycleEvent("SessionStart", CodexHookEventInput{
		SessionID: sid, Cwd: "/repo", Model: "gpt-5.4", PermissionMode: "default", Source: "startup",
		TranscriptPath: strPtr("/tmp/t.jsonl"),
	})
	st, ok := mgr.SessionState(sid)
	if !ok || st.State != "idle" || st.Source != "startup" || st.TranscriptPath != "/tmp/t.jsonl" {
		t.Fatalf("SessionStart state = %+v", st)
	}

	mgr.HandleLifecycleEvent("UserPromptSubmit", CodexHookEventInput{SessionID: sid, TurnID: "t1", Prompt: "audit repo"})
	st, _ = mgr.SessionState(sid)
	if st.State != "busy" || st.LastPrompt != "audit repo" || st.LastTurnID != "t1" {
		t.Fatalf("UserPromptSubmit state = %+v", st)
	}

	mgr.HandleLifecycleEvent("PreToolUse", CodexHookEventInput{SessionID: sid, TurnID: "t1", ToolName: "Bash"})
	mgr.HandleLifecycleEvent("PostToolUse", CodexHookEventInput{SessionID: sid, TurnID: "t1", ToolName: "Bash"})
	mgr.HandleLifecycleEvent("PreCompact", CodexHookEventInput{SessionID: sid, TurnID: "t1", Trigger: "auto"})
	st, _ = mgr.SessionState(sid)
	if !st.Compacting || st.LastTool != "Bash" {
		t.Fatalf("PreCompact state = %+v", st)
	}
	mgr.HandleLifecycleEvent("PostCompact", CodexHookEventInput{SessionID: sid, TurnID: "t1", Trigger: "auto"})
	mgr.HandleLifecycleEvent("Interrupt", CodexHookEventInput{SessionID: sid, TurnID: "t1"})
	st, _ = mgr.SessionState(sid)
	if st.Compacting || st.State != "idle" {
		t.Fatalf("Interrupt state = %+v", st)
	}
	mgr.HandleLifecycleEvent("SessionEnd", CodexHookEventInput{SessionID: sid, Reason: "other"})
	st, _ = mgr.SessionState(sid)
	if st.State != "ended" || st.Reason != "other" {
		t.Fatalf("SessionEnd state = %+v", st)
	}

	// Session map cap enforcement under concurrent load.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("sess-cap-%d", idx)
			mgr.HandleLifecycleEvent("SessionStart", CodexHookEventInput{SessionID: id, Cwd: "/tmp"})
			mgr.HandleLifecycleEvent("UserPromptSubmit", CodexHookEventInput{SessionID: id, Prompt: "hi"})
			_ = mgr.QueueFollowup(id, "next")
			_ = mgr.HandleStop(CodexHookEventInput{SessionID: id, HookEventName: "Stop"})
			_ = mgr.SessionStates()
		}(i)
	}
	wg.Wait()
	if got := len(mgr.SessionStates()); got > 4 {
		t.Fatalf("session count %d exceeded MaxSessions=4", got)
	}
}

func TestCodexHookHTTPHandlerAndShellShim(t *testing.T) {
	mgr := NewCodexHookManager(CodexHookManagerConfig{PermissionTimeout: 5 * time.Second})
	defer mgr.Close()

	mux := http.NewServeMux()
	mux.Handle("/api/codex-hook", mgr)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Verify GET returns 405 and invalid JSON returns 400.
	resp, err := http.Get(srv.URL + "/api/codex-hook")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}
	resp, err = http.Post(srv.URL+"/api/codex-hook", "application/json", strings.NewReader("{bad"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", resp.StatusCode)
	}

	// Verify every non-comment curl call in bin/codex-hook.sh uses -q --noproxy '*'.
	shimPath, err := filepath.Abs(filepath.Join("..", "..", "bin", "codex-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	shimRaw, err := os.ReadFile(shimPath)
	if err != nil {
		t.Fatalf("read codex-hook.sh: %v", err)
	}
	curlCalls := 0
	for i, line := range strings.Split(string(shimRaw), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") || !strings.Contains(trim, "curl ") {
			continue
		}
		curlCalls++
		if !strings.Contains(trim, "-q") || !strings.Contains(trim, "--noproxy '*'") {
			t.Fatalf("codex-hook.sh line %d missing -q --noproxy '*': %s", i+1, trim)
		}
	}
	if curlCalls < 5 {
		t.Fatalf("expected at least 5 curl invocations in codex-hook.sh, got %d", curlCalls)
	}

	// Run bin/codex-hook.sh PermissionRequest via $1 against live httptest server.
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	permPayload := `{"session_id":"shim-s1","turn_id":"t1","transcript_path":null,"cwd":"/tmp/r","hook_event_name":"PermissionRequest","model":"gpt-5.4","permission_mode":"default","tool_name":"Bash","tool_input":{"command":"echo ok"}}`

	cmd := exec.Command("/usr/bin/env", "bash", shimPath, "PermissionRequest")
	cmd.Env = append(os.Environ(), "AM_PORT="+port, "AM_CODEX_HOOK_TIMEOUT=5", "AGENT_MONITOR_URL=", "AGENT_MONITOR_HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader(permPayload)
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start codex-hook.sh: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := mgr.PendingPermissions(); len(p) == 1 {
			if err := mgr.ResolvePermission(p[0].ID, true, ""); err != nil {
				t.Fatalf("ResolvePermission: %v", err)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("codex-hook.sh PermissionRequest failed: %v", err)
	}
	gotPerm := strings.TrimSpace(outBuf.String())
	if err := ValidateCodexPermissionRequestOutput([]byte(gotPerm)); err != nil {
		t.Fatalf("shim PermissionRequest output invalid: %v (%s)", err, gotPerm)
	}
	if !strings.Contains(gotPerm, `"behavior":"allow"`) {
		t.Fatalf("unexpected shim PermissionRequest output: %s", gotPerm)
	}

	// Run bin/codex-hook.sh Stop reading hook_event_name from stdin JSON (no $1, AM_PORT set).
	if err := mgr.QueueFollowup("shim-s1", "run tests now"); err != nil {
		t.Fatal(err)
	}
	stopPayload := `{"session_id":"shim-s1","turn_id":"t1","transcript_path":null,"cwd":"/tmp/r","hook_event_name":"Stop","model":"gpt-5.4","permission_mode":"default","stop_hook_active":false,"last_assistant_message":"done"}`
	stopCmd := exec.Command("/usr/bin/env", "bash", shimPath)
	stopCmd.Env = append(os.Environ(), "AM_PORT="+port, "AGENT_MONITOR_URL=", "AGENT_MONITOR_HOME="+t.TempDir())
	stopCmd.Stdin = strings.NewReader(stopPayload)
	stopOut, err := stopCmd.Output()
	if err != nil {
		t.Fatalf("codex-hook.sh Stop failed: %v", err)
	}
	if strings.TrimSpace(string(stopOut)) != `{"decision":"block","reason":"run tests now"}` {
		t.Fatalf("shim Stop output = %q", string(stopOut))
	}

	// Unreachable port must exit 0 with {}.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := strings.TrimPrefix(ln.Addr().String(), "127.0.0.1:")
	_ = ln.Close()

	downCmd := exec.Command("/usr/bin/env", "bash", shimPath, "PermissionRequest")
	downCmd.Env = append(os.Environ(), "AM_PORT="+deadPort, "AGENT_MONITOR_URL=", "AGENT_MONITOR_HOME="+t.TempDir())
	downCmd.Stdin = strings.NewReader(permPayload)
	downOut, err := downCmd.Output()
	if err != nil {
		t.Fatalf("unreachable codex-hook.sh exited non-zero: %v", err)
	}
	if strings.TrimSpace(string(downOut)) != "{}" {
		t.Fatalf("unreachable shim output = %q, want {}", string(downOut))
	}

	// Server returning forbidden interrupt:true must be rejected by shim and fall back to {}.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName": "PermissionRequest",
				"decision":      map[string]any{"behavior": "deny", "message": "bad", "interrupt": true},
			},
		})
	}))
	defer badSrv.Close()
	badPort := strings.TrimPrefix(badSrv.URL, "http://127.0.0.1:")
	badCmd := exec.Command("/usr/bin/env", "bash", shimPath, "PermissionRequest")
	badCmd.Env = append(os.Environ(), "AM_PORT="+badPort, "AGENT_MONITOR_URL=", "AGENT_MONITOR_HOME="+t.TempDir())
	badCmd.Stdin = strings.NewReader(permPayload)
	badOut, err := badCmd.Output()
	if err != nil {
		t.Fatalf("forbidden-field codex-hook.sh exited non-zero: %v", err)
	}
	if strings.TrimSpace(string(badOut)) != "{}" {
		t.Fatalf("forbidden-field shim output = %q, want {}", string(badOut))
	}
}

func TestCodexWakeDesktopThreadValidationAndExecution(t *testing.T) {
	badIDs := []string{
		"",
		"not-a-uuid",
		"--help",
		"../etc/passwd",
		"11111111-2222-4333-8444-555555555555?x=1",
		"11111111-2222-4333-8444-555555555555#frag",
		"11111111-2222-4333-8444-55555555555g",
		"11111111-2222-4333-8444-555555555555\n",
	}
	for _, id := range badIDs {
		if CodexHookIsValidUUID(id) {
			t.Fatalf("CodexHookIsValidUUID(%q) = true, want false", id)
		}
		if err := CodexWakeDesktopThreadWithOptions(context.Background(), id, "hello", CodexWakeOptions{}); err == nil {
			t.Fatalf("expected error for invalid uuid %q", id)
		}
	}

	validUUID := "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"
	if err := CodexWakeDesktopThreadWithOptions(context.Background(), validUUID, "   ", CodexWakeOptions{}); err == nil {
		t.Fatal("expected error for blank message")
	}

	// Verify call ordering and exact wake URL.
	var steps []string
	var gotBin, gotTID, gotMsg, gotBundle, gotURL string
	err := CodexWakeDesktopThreadWithOptions(context.Background(), validUUID, "continue build", CodexWakeOptions{
		CodexBin: "/fake/codex",
		RunQueue: func(_ context.Context, bin, threadID, message string) error {
			steps = append(steps, "queue")
			gotBin, gotTID, gotMsg = bin, threadID, message
			return nil
		},
		RunOpen: func(_ context.Context, bundleID, wakeURL string) error {
			steps = append(steps, "open")
			gotBundle, gotURL = bundleID, wakeURL
			return nil
		},
	})
	if err != nil {
		t.Fatalf("CodexWakeDesktopThreadWithOptions: %v", err)
	}
	if !reflect.DeepEqual(steps, []string{"queue", "open"}) {
		t.Fatalf("steps = %v, want [queue open]", steps)
	}
	if gotBin != "/fake/codex" || gotTID != validUUID || gotMsg != "continue build" {
		t.Fatalf("queue args = (%q, %q, %q)", gotBin, gotTID, gotMsg)
	}
	if gotBundle != "com.openai.codex" || gotURL != "codex://threads/wake/"+validUUID {
		t.Fatalf("open args = (%q, %q)", gotBundle, gotURL)
	}

	queued := 0
	err = CodexWakeDesktopThreadWithOptions(context.Background(), validUUID, "msg", CodexWakeOptions{
		RunQueue: func(context.Context, string, string, string) error { queued++; return nil },
		RunOpen:  func(context.Context, string, string) error { return errors.New("open failed") },
	})
	if queued != 1 || !errors.Is(err, errCodexQueuedWakeFailed) {
		t.Fatalf("queued=%d err=%v", queued, err)
	}

	// Queue failure must not invoke open.
	openCalled := false
	err = CodexWakeDesktopThreadWithOptions(context.Background(), validUUID, "msg", CodexWakeOptions{
		RunQueue: func(context.Context, string, string, string) error { return errors.New("queue broken") },
		RunOpen:  func(context.Context, string, string) error { openCalled = true; return nil },
	})
	if err == nil || openCalled {
		t.Fatalf("expected error without calling open: err=%v openCalled=%v", err, openCalled)
	}

	// Verify real CLI flag formatting with a leading-dash message via fake executable.
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "args.txt")
	fakeBin := filepath.Join(tmp, "codex")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	err = CodexWakeDesktopThreadWithOptions(context.Background(), validUUID, "--leading-dash", CodexWakeOptions{
		CodexBin: fakeBin,
		RunOpen:  func(context.Context, string, string) error { return nil },
	})
	if err != nil {
		t.Fatalf("fake cli queue failed: %v", err)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	wantArgs := []string{"queue", "--thread=" + validUUID, "--message=--leading-dash"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("cli args = %v, want %v", gotArgs, wantArgs)
	}
}

func TestCodexHooksReadStatusAndInstallerScript(t *testing.T) {
	tmp := t.TempDir()
	missingPath := filepath.Join(tmp, "missing-hooks.json")
	st := ReadCodexHooksStatus(missingPath)
	if st.Exists || st.Installed || len(st.MissingRequired) != len(codexHookRequiredEvents) {
		t.Fatalf("missing hooks status = %+v", st)
	}

	badPath := filepath.Join(tmp, "bad-hooks.json")
	if err := os.WriteFile(badPath, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	stBad := ReadCodexHooksStatus(badPath)
	if !stBad.Exists || stBad.ValidJSON || stBad.Installed || stBad.Error == "" {
		t.Fatalf("bad json status = %+v", stBad)
	}

	// Seed hooks.json with existing user hooks that must be preserved verbatim.
	hooksPath := filepath.Join(tmp, "hooks.json")
	seed := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "/usr/bin/python3 /tmp/custom-guard.py",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
`
	if err := os.WriteFile(hooksPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	installerPath, err := filepath.Abs(filepath.Join("..", "..", "bin", "install-codex-hooks.sh"))
	if err != nil {
		t.Fatal(err)
	}

	// Dry-run must not modify hooksPath or create a backup.
	dryCmd := exec.Command("/usr/bin/env", "bash", installerPath, "--hooks-file", hooksPath, "--dry-run")
	dryOut, err := dryCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install-codex-hooks.sh --dry-run failed: %v\n%s", err, dryOut)
	}
	afterDry, _ := os.ReadFile(hooksPath)
	if string(afterDry) != seed {
		t.Fatal("dry-run modified hooks.json")
	}

	// Real install into temp file creates backup, merges all 9 events, and preserves custom-guard.py.
	runCmd := exec.Command("/usr/bin/env", "bash", installerPath, "--hooks-file", hooksPath)
	runOut, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install-codex-hooks.sh failed: %v\n%s", err, runOut)
	}
	if !strings.Contains(string(runOut), "backup:") {
		t.Fatalf("expected backup path in installer output:\n%s", runOut)
	}
	installedRaw, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(installedRaw), "/tmp/custom-guard.py") {
		t.Fatalf("installer clobbered existing user hook:\n%s", installedRaw)
	}

	stFull := ReadCodexHooksStatus(hooksPath)
	if !stFull.Exists || !stFull.ValidJSON || !stFull.Installed ||
		!stFull.PermissionRequest || !stFull.Stop || !stFull.SubagentStop ||
		!stFull.LifecycleEvents["Interrupt"] || !stFull.LifecycleEvents["SessionStart"] ||
		len(stFull.MissingRequired) != 0 {
		t.Fatalf("installed status mismatch: %+v", stFull)
	}

	// Second run must be idempotent with zero duplicates and unchanged bytes.
	run2Cmd := exec.Command("/usr/bin/env", "bash", installerPath, "--hooks-file", hooksPath)
	run2Out, err := run2Cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("second install-codex-hooks.sh failed: %v\n%s", err, run2Out)
	}
	if !strings.Contains(string(run2Out), "unchanged:") {
		t.Fatalf("expected unchanged on second run, got:\n%s", run2Out)
	}
	installedRaw2, _ := os.ReadFile(hooksPath)
	if string(installedRaw2) != string(installedRaw) {
		t.Fatal("second installer run mutated hooks.json")
	}
}

func TestCodexHookResolvePermissionTimeoutRace(t *testing.T) {
	mgr := NewCodexHookManager(CodexHookManagerConfig{PermissionTimeout: 3 * time.Millisecond})
	t.Cleanup(mgr.Close)

	for i := 0; i < 60; i++ {
		req := CodexHookEventInput{
			SessionID:     "sess-race",
			HookEventName: "PermissionRequest",
			ToolName:      "Bash",
			ToolInput:     json.RawMessage(`{"command":"echo race"}`),
		}
		outCh := make(chan CodexPermissionRequestOutput, 1)
		go func() {
			outCh <- mgr.HandlePermissionRequest(context.Background(), req)
		}()

		var pendingID string
		deadline := time.Now().Add(50 * time.Millisecond)
		for time.Now().Before(deadline) {
			if list := mgr.PendingPermissions(); len(list) > 0 {
				pendingID = list[0].ID
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		var resolveErr error
		if pendingID != "" {
			resolveErr = mgr.ResolvePermission(pendingID, false, "blocked")
		}
		out := <-outCh
		if pendingID != "" && resolveErr == nil {
			if out.HookSpecificOutput == nil || out.HookSpecificOutput.Decision.Behavior != "deny" {
				t.Fatalf("iter %d: ResolvePermission succeeded but HandlePermissionRequest returned %+v", i, out)
			}
		}
	}
}
