package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHelperCodexBridgeFakeChild acts as a fake codex app-server child for bridge tests.
func TestHelperCodexBridgeFakeChild(t *testing.T) {
	if os.Getenv("AM_TEST_CODEX_BRIDGE_CHILD") != "1" {
		t.Skip("helper process")
	}
	runCodexBridgeFakeChild()
	os.Exit(0)
}

func runCodexBridgeFakeChild() {
	if os.Getenv("AM_TEST_CODEX_BRIDGE_STALL") == "1" {
		// Intentionally sleep without reading stdin so tests can exercise blocked stdin cancellation.
		select {}
	}
	var outMu sync.Mutex
	writeObj := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		b = append(b, '\n')
		outMu.Lock()
		_, _ = os.Stdout.Write(b)
		outMu.Unlock()
	}

	var dupMu sync.Mutex
	approvalReplyCount := map[string]int{}

	br := bufio.NewReaderSize(os.Stdin, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var env struct {
				ID     json.RawMessage `json:"id,omitempty"`
				Method string          `json:"method,omitempty"`
				Params json.RawMessage `json:"params,omitempty"`
				Result json.RawMessage `json:"result,omitempty"`
			}
			if json.Unmarshal(trimmed, &env) == nil {
				switch {
				case env.Method == "" && len(env.ID) > 0:
					key := string(bytes.TrimSpace(env.ID))
					dupMu.Lock()
					approvalReplyCount[key]++
					cnt := approvalReplyCount[key]
					dupMu.Unlock()
					writeObj(map[string]any{
						"method": "codex/approvalReceived",
						"params": map[string]any{
							"requestId": env.ID,
							"result":    env.Result,
							"count":     cnt,
						},
					})
				case env.Method == "env/check":
					writeObj(map[string]any{
						"id": env.ID,
						"result": map[string]any{
							"codexCliPath": os.Getenv("CODEX_CLI_PATH"),
							"args":         os.Args[1:],
						},
					})
				case env.Method == "thread/start":
					writeObj(map[string]any{
						"id": env.ID,
						"result": map[string]any{
							"thread": map[string]any{"id": "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"},
						},
					})
				case env.Method == "turn/start":
					writeObj(map[string]any{
						"id": env.ID,
						"result": map[string]any{
							"turn": map[string]any{"id": "turn_live_1", "status": "inProgress"},
						},
					})
					writeObj(map[string]any{
						"method": "turn/started",
						"params": map[string]any{
							"threadId": "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b",
							"turn":     map[string]any{"id": "turn_live_1"},
						},
					})
				case env.Method == "echo/large":
					var p struct {
						Payload string `json:"payload"`
					}
					_ = json.Unmarshal(env.Params, &p)
					writeObj(map[string]any{
						"id": env.ID,
						"result": map[string]any{
							"len":     len(p.Payload),
							"payload": p.Payload,
						},
					})
				case env.Method == "turn/steer":
					var p struct {
						ThreadID       string `json:"threadId"`
						ExpectedTurnID string `json:"expectedTurnId"`
						Input          []struct {
							Text string `json:"text"`
						} `json:"input"`
					}
					_ = json.Unmarshal(env.Params, &p)
					txt := ""
					if len(p.Input) > 0 {
						txt = p.Input[0].Text
					}
					writeObj(map[string]any{
						"id": env.ID,
						"result": map[string]any{
							"steered":        true,
							"threadId":       p.ThreadID,
							"expectedTurnId": p.ExpectedTurnID,
							"text":           txt,
						},
					})
				case env.Method == "turn/interrupt":
					var p struct {
						ThreadID string `json:"threadId"`
						TurnID   string `json:"turnId"`
					}
					_ = json.Unmarshal(env.Params, &p)
					writeObj(map[string]any{
						"id":     env.ID,
						"result": map[string]any{"interrupted": true},
					})
					writeObj(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{
							"threadId": p.ThreadID,
							"turn":     map[string]any{"id": p.TurnID, "status": "interrupted"},
						},
					})
				case env.Method == "trigger/approval":
					var p struct {
						ReqID    json.RawMessage `json:"reqId"`
						ThreadID string          `json:"threadId"`
						TurnID   string          `json:"turnId"`
						Command  string          `json:"command"`
					}
					_ = json.Unmarshal(env.Params, &p)
					writeObj(map[string]any{
						"id":     p.ReqID,
						"method": "item/commandExecution/requestApproval",
						"params": map[string]any{
							"threadId": p.ThreadID,
							"turnId":   p.TurnID,
							"command":  p.Command,
						},
					})
					writeObj(map[string]any{"id": env.ID, "result": map[string]any{"sent": true}})
				case env.Method == "ping":
					writeObj(map[string]any{"id": env.ID, "result": env.Params})
				default:
					if len(env.ID) > 0 {
						writeObj(map[string]any{"id": env.ID, "result": map[string]any{"method": env.Method}})
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func makeFakeCodexBridgeBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "fake-codex")
	script := fmt.Sprintf("#!/bin/sh\nAM_TEST_CODEX_BRIDGE_CHILD=1 exec '%s' -test.run='^TestHelperCodexBridgeFakeChild$' -- \"$@\"\n", os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func shortBridgeTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "am-cb-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestCodexBridgeEndToEndMultiplexingAndIsolation(t *testing.T) {
	bridgeDir := shortBridgeTempDir(t)
	fakeBin := makeFakeCodexBridgeBin(t)

	t.Setenv("AM_CODEX_BRIDGE_DIR", bridgeDir)
	t.Setenv("AM_CODEX_REAL_BIN", fakeBin)
	t.Setenv("CODEX_CLI_PATH", "/tmp/should-never-reach-child")

	parentInR, parentInW := io.Pipe()
	parentOutR, parentOutW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- RunCodexBridgeCLI(ctx, []string{"app-server", "--stdio"}, parentInR, parentOutW, io.Discard)
		_ = parentOutW.Close()
	}()

	// Wait for discovery to find the live bridge socket and verify 0600 modes.
	var meta CodexBridgeMetadata
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list, err := DiscoverCodexBridges(bridgeDir)
		if err == nil && len(list) == 1 {
			meta = list[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if meta.SocketPath == "" {
		t.Fatal("timed out waiting for DiscoverCodexBridges")
	}
	if meta.PID != os.Getpid() || meta.RealBin != fakeBin {
		t.Fatalf("unexpected bridge metadata: %+v", meta)
	}
	if sfi, err := os.Stat(meta.SocketPath); err != nil || sfi.Mode().Perm() != 0o600 {
		t.Fatalf("socket perms = %v err=%v, want 0600", sfi.Mode().Perm(), err)
	}
	if mfi, err := os.Stat(meta.MetaPath); err != nil || mfi.Mode().Perm() != 0o600 {
		t.Fatalf("metadata perms = %v err=%v, want 0600", mfi.Mode().Perm(), err)
	}

	// Collect all frames delivered to fake ChatGPT.app parent stdout.
	type parentFrame struct {
		ID     json.RawMessage `json:"id,omitempty"`
		Method string          `json:"method,omitempty"`
		Params json.RawMessage `json:"params,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
	}
	parentFrames := make(chan parentFrame, 256)
	var leakedBridgeID atomic.Bool
	var parentReaderWG sync.WaitGroup
	parentReaderWG.Add(1)
	go func() {
		defer parentReaderWG.Done()
		br := bufio.NewReaderSize(parentOutR, 256*1024)
		for {
			line, err := br.ReadBytes('\n')
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var f parentFrame
				if json.Unmarshal(trimmed, &f) == nil {
					if sid, ok := codexBridgeStringID(f.ID); ok && strings.HasPrefix(sid, codexBridgeIDPrefix) {
						leakedBridgeID.Store(true)
					}
					parentFrames <- f
				}
			}
			if err != nil {
				close(parentFrames)
				return
			}
		}
	}()

	var parentWriteMu sync.Mutex
	sendParent := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, '\n')
		parentWriteMu.Lock()
		_, err = parentInW.Write(b)
		parentWriteMu.Unlock()
		if err != nil {
			t.Fatalf("write parent stdin: %v", err)
		}
	}

	waitParent := func(match func(parentFrame) bool) parentFrame {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case f, ok := <-parentFrames:
				if !ok {
					t.Fatal("parent stdout closed early")
				}
				if match(f) {
					return f
				}
			case <-timer.C:
				t.Fatal("timed out waiting for parent frame")
			}
		}
	}

	client := NewCodexBridgeClient(meta.SocketPath)

	// 1. Verify CODEX_CLI_PATH was stripped (zero recursion) and exact args reached child.
	envRaw, err := client.RPC(ctx, "env/check", map[string]any{})
	if err != nil {
		t.Fatalf("env/check rpc: %v", err)
	}
	var envRes struct {
		CodexCLIPath string   `json:"codexCliPath"`
		Args         []string `json:"args"`
	}
	if err := json.Unmarshal(envRaw, &envRes); err != nil {
		t.Fatalf("unmarshal env/check: %v", err)
	}
	if envRes.CodexCLIPath != "" {
		t.Fatalf("CODEX_CLI_PATH leaked to child: %q", envRes.CodexCLIPath)
	}
	// Fake wrapper passes "--" before args; verify trailing args match ["app-server", "--stdio"].
	if len(envRes.Args) < 2 || !reflect.DeepEqual(envRes.Args[len(envRes.Args)-2:], []string{"app-server", "--stdio"}) {
		t.Fatalf("child args = %v, want trailing [app-server --stdio]", envRes.Args)
	}

	// 2. Verify >1.2 MB frame round-trip through parent stdio without truncation.
	bigPayload := strings.Repeat("A", 1250*1024)
	sendParent(map[string]any{"id": 1, "method": "echo/large", "params": map[string]any{"payload": bigPayload}})
	bigResp := waitParent(func(f parentFrame) bool { return string(bytes.TrimSpace(f.ID)) == "1" })
	var bigOut struct {
		Len     int    `json:"len"`
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(bigResp.Result, &bigOut); err != nil {
		t.Fatalf("unmarshal large response: %v", err)
	}
	if bigOut.Len != len(bigPayload) || bigOut.Payload != bigPayload {
		t.Fatalf("large frame corrupted: got len=%d want %d", bigOut.Len, len(bigPayload))
	}

	// 3. Subscribe to bridge events before starting thread/turn.
	subEvents, stopSub, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stopSub()

	// Start thread and turn from parent so bridge observes threadId and activeTurnId.
	sendParent(map[string]any{"id": 2, "method": "thread/start", "params": map[string]any{"cwd": "/tmp"}})
	waitParent(func(f parentFrame) bool { return string(bytes.TrimSpace(f.ID)) == "2" })
	sendParent(map[string]any{"id": 3, "method": "turn/start", "params": map[string]any{"threadId": "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b"}})
	waitParent(func(f parentFrame) bool { return f.Method == "turn/started" })

	st, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.ThreadID != "019a1b2c-3d4e-7f60-8a9b-0c1d2e3f4a5b" || st.ActiveTurnID != "turn_live_1" {
		t.Fatalf("observed status mismatch: %+v", st)
	}

	// 4. Concurrent parent requests + control-socket turn/steer verifying strict ID isolation.
	const nConcurrent = 15
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < nConcurrent; i++ {
			id := 100 + i
			sendParent(map[string]any{"id": id, "method": "ping", "params": map[string]any{"n": i}})
		}
	}()
	steerErrs := make(chan error, nConcurrent)
	go func() {
		defer wg.Done()
		var swg sync.WaitGroup
		for i := 0; i < nConcurrent; i++ {
			swg.Add(1)
			go func(idx int) {
				defer swg.Done()
				msg := fmt.Sprintf("steer-%d", idx)
				res, err := client.Steer(ctx, "", "", msg)
				if err != nil {
					steerErrs <- err
					return
				}
				var sr struct {
					Steered bool   `json:"steered"`
					Text    string `json:"text"`
				}
				if err := json.Unmarshal(res, &sr); err != nil || !sr.Steered || sr.Text != msg {
					steerErrs <- fmt.Errorf("steer mismatch for %s: %s (%v)", msg, res, err)
				}
			}(i)
		}
		swg.Wait()
		close(steerErrs)
	}()

	seenPings := map[string]bool{}
	for len(seenPings) < nConcurrent {
		f := waitParent(func(f parentFrame) bool {
			return f.Method == "" && len(f.ID) > 0
		})
		seenPings[string(bytes.TrimSpace(f.ID))] = true
	}
	wg.Wait()
	for err := range steerErrs {
		t.Fatalf("concurrent steer error: %v", err)
	}
	if leakedBridgeID.Load() {
		t.Fatal("injected am-bridge- response ID leaked to parent stdout")
	}

	// 5. Approval interception (numeric ID 42) + ResolveApproval + serverRequest/resolved + duplicate parent drop.
	if _, err := client.RPC(ctx, "trigger/approval", map[string]any{
		"reqId":    42,
		"threadId": st.ThreadID,
		"turnId":   st.ActiveTurnID,
		"command":  "rm -rf dist",
	}); err != nil {
		t.Fatalf("trigger/approval: %v", err)
	}
	waitParent(func(f parentFrame) bool {
		return f.Method == "item/commandExecution/requestApproval" && string(bytes.TrimSpace(f.ID)) == "42"
	})

	st, err = client.Status(ctx)
	if err != nil || len(st.PendingApprovals) != 1 || string(bytes.TrimSpace(st.PendingApprovals[0].RequestID)) != "42" {
		t.Fatalf("pending approval not tracked: st=%+v err=%v", st, err)
	}

	if err := client.ResolveApproval(ctx, json.RawMessage(`42`), map[string]any{"decision": "accept"}); err != nil {
		t.Fatalf("ResolveApproval(42): %v", err)
	}

	// Parent must receive serverRequest/resolved AND child must report approvalReceived with count=1.
	var sawResolved, sawChildRecv bool
	for !(sawResolved && sawChildRecv) {
		f := waitParent(func(f parentFrame) bool {
			return f.Method == "serverRequest/resolved" || f.Method == "codex/approvalReceived"
		})
		if f.Method == "serverRequest/resolved" {
			var p struct {
				ThreadID  string          `json:"threadId"`
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(f.Params, &p)
			if string(bytes.TrimSpace(p.RequestID)) == "42" && p.ThreadID == st.ThreadID {
				sawResolved = true
			}
		}
		if f.Method == "codex/approvalReceived" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
				Count     int             `json:"count"`
				Result    struct {
					Decision string `json:"decision"`
				} `json:"result"`
			}
			_ = json.Unmarshal(f.Params, &p)
			if string(bytes.TrimSpace(p.RequestID)) == "42" && p.Count == 1 && p.Result.Decision == "accept" {
				sawChildRecv = true
			}
		}
	}

	// Late duplicate reply from Desktop for ID 42 must be dropped (not forwarded to child).
	sendParent(map[string]any{"id": 42, "result": map[string]any{"decision": "decline"}})
	sendParent(map[string]any{"id": 999, "method": "ping", "params": map[string]any{"afterDup": true}})
	for {
		f := waitParent(func(f parentFrame) bool {
			return f.Method == "codex/approvalReceived" || string(bytes.TrimSpace(f.ID)) == "999"
		})
		if f.Method == "codex/approvalReceived" {
			t.Fatalf("duplicate late parent approval reply leaked to child: %s", f.Params)
		}
		if string(bytes.TrimSpace(f.ID)) == "999" {
			break
		}
	}

	// Verify Subscribe received approval_request and approval_resolved events.
	var subSawReq, subSawRes bool
	subDeadline := time.After(2 * time.Second)
	for !(subSawReq && subSawRes) {
		select {
		case ev := <-subEvents:
			if ev.Type == "approval_request" && string(bytes.TrimSpace(ev.RequestID)) == "42" {
				subSawReq = true
			}
			if ev.Type == "approval_resolved" && string(bytes.TrimSpace(ev.RequestID)) == "42" {
				subSawRes = true
			}
		case <-subDeadline:
			t.Fatalf("subscriber missing events: sawReq=%v sawRes=%v", subSawReq, subSawRes)
		}
	}

	// 5b. Approval with string ID resolved via bridge, plus parent-native resolution cleanup.
	if _, err := client.RPC(ctx, "trigger/approval", map[string]any{
		"reqId":    "appr-str-1",
		"threadId": st.ThreadID,
		"turnId":   st.ActiveTurnID,
		"command":  "git status",
	}); err != nil {
		t.Fatalf("trigger/approval string id: %v", err)
	}
	waitParent(func(f parentFrame) bool {
		return f.Method == "item/commandExecution/requestApproval" && string(bytes.TrimSpace(f.ID)) == `"appr-str-1"`
	})
	if err := client.ResolveApproval(ctx, json.RawMessage(`"appr-str-1"`), map[string]any{"decision": "decline"}); err != nil {
		t.Fatalf("ResolveApproval(appr-str-1): %v", err)
	}
	var sawStrResolved, sawStrRecv bool
	for !(sawStrResolved && sawStrRecv) {
		f := waitParent(func(f parentFrame) bool {
			return f.Method == "serverRequest/resolved" || f.Method == "codex/approvalReceived"
		})
		if f.Method == "serverRequest/resolved" && strings.Contains(string(f.Params), `"appr-str-1"`) {
			sawStrResolved = true
		}
		if f.Method == "codex/approvalReceived" && strings.Contains(string(f.Params), `"appr-str-1"`) && strings.Contains(string(f.Params), `"decline"`) {
			sawStrRecv = true
		}
	}

	// Approval resolved natively by Desktop clears pendingApprovals cleanly.
	if _, err := client.RPC(ctx, "trigger/approval", map[string]any{
		"reqId":    "appr-parent-1",
		"threadId": st.ThreadID,
		"turnId":   st.ActiveTurnID,
		"command":  "ls",
	}); err != nil {
		t.Fatalf("trigger/approval parent native: %v", err)
	}
	waitParent(func(f parentFrame) bool {
		return f.Method == "item/commandExecution/requestApproval" && string(bytes.TrimSpace(f.ID)) == `"appr-parent-1"`
	})
	sendParent(map[string]any{"id": "appr-parent-1", "result": map[string]any{"decision": "accept"}})
	waitParent(func(f parentFrame) bool {
		return f.Method == "codex/approvalReceived" && strings.Contains(string(f.Params), `"appr-parent-1"`)
	})
	st, err = client.Status(ctx)
	if err != nil || len(st.PendingApprovals) != 0 {
		t.Fatalf("expected 0 pending approvals after native Desktop reply, got %+v (err=%v)", st.PendingApprovals, err)
	}

	// 6. Interrupt active turn via control socket clears activeTurnId on turn/completed.
	if _, err := client.Interrupt(ctx, "", ""); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	waitParent(func(f parentFrame) bool { return f.Method == "turn/completed" })
	st, err = client.Status(ctx)
	if err != nil || st.ActiveTurnID != "" {
		t.Fatalf("expected activeTurnId cleared after interrupt, got st=%+v err=%v", st, err)
	}

	// 7. Close parent stdin -> clean child exit and socket + metadata removal.
	stopSub()
	_ = parentInW.Close()
	select {
	case err := <-bridgeDone:
		if err != nil {
			t.Fatalf("RunCodexBridgeCLI returned error on clean EOF: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunCodexBridgeCLI exit")
	}
	parentReaderWG.Wait()

	if _, err := os.Stat(meta.SocketPath); !os.IsNotExist(err) {
		t.Fatalf("bridge socket not removed on exit: %v", err)
	}
	if _, err := os.Stat(meta.MetaPath); !os.IsNotExist(err) {
		t.Fatalf("bridge metadata not removed on exit: %v", err)
	}
}

func TestCodexBridgeDiscoverIgnoresStaleAndInsecureFiles(t *testing.T) {
	dir := shortBridgeTempDir(t)
	// Dead PID metadata should be ignored.
	deadMeta := filepath.Join(dir, "99999999.json")
	if err := os.WriteFile(deadMeta, []byte(`{"pid":99999999,"socketPath":"/tmp/nope.sock","startedAt":1,"realBin":"/bin/true"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Group/world-readable metadata should be ignored.
	badPermMeta := filepath.Join(dir, "badperm.json")
	if err := os.WriteFile(badPermMeta, []byte(fmt.Sprintf(`{"pid":%d,"socketPath":"/tmp/nope.sock","startedAt":2,"realBin":"/bin/true"}`, os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := DiscoverCodexBridges(dir)
	if err != nil {
		t.Fatalf("DiscoverCodexBridges: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected 0 bridges, got %+v", list)
	}
}

func TestCodexBridgeContextCancelCleansUp(t *testing.T) {
	bridgeDir := shortBridgeTempDir(t)
	fakeBin := makeFakeCodexBridgeBin(t)

	t.Setenv("AM_CODEX_BRIDGE_DIR", bridgeDir)
	t.Setenv("AM_CODEX_REAL_BIN", fakeBin)

	parentInR, parentInW := io.Pipe()
	defer parentInW.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunCodexBridgeCLI(ctx, []string{"app-server"}, parentInR, io.Discard, io.Discard)
	}()

	var meta CodexBridgeMetadata
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if list, err := DiscoverCodexBridges(bridgeDir); err == nil && len(list) == 1 {
			meta = list[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if meta.SocketPath == "" {
		t.Fatal("bridge did not become discoverable")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bridge shutdown on context cancel")
	}
	if _, err := os.Stat(meta.SocketPath); !os.IsNotExist(err) {
		t.Fatalf("socket remained after cancel: %v", err)
	}
	if _, err := os.Stat(meta.MetaPath); !os.IsNotExist(err) {
		t.Fatalf("metadata remained after cancel: %v", err)
	}
}

func TestCodexBridgeReviewRegressions(t *testing.T) {
	t.Run("idle control conn closes cleanly on shutdown", func(t *testing.T) {
		bridgeDir := shortBridgeTempDir(t)
		fakeBin := makeFakeCodexBridgeBin(t)
		t.Setenv("AM_CODEX_BRIDGE_DIR", bridgeDir)
		t.Setenv("AM_CODEX_REAL_BIN", fakeBin)

		parentInR, parentInW := io.Pipe()
		defer parentInW.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- RunCodexBridgeCLI(ctx, []string{"app-server"}, parentInR, io.Discard, io.Discard)
		}()

		var sockPath string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if list, err := DiscoverCodexBridges(bridgeDir); err == nil && len(list) == 1 {
				sockPath = list[0].SocketPath
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if sockPath == "" {
			t.Fatal("bridge socket not ready")
		}

		// Hold an idle control connection open without sending any line.
		idleConn, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("dial idle control conn: %v", err)
		}
		defer idleConn.Close()

		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("bridge shutdown hung waiting for idle control connection")
		}
	})

	t.Run("blocked child stdin cancels RPC and bridge shutdown", func(t *testing.T) {
		bridgeDir := shortBridgeTempDir(t)
		fakeBin := makeFakeCodexBridgeBin(t)
		t.Setenv("AM_CODEX_BRIDGE_DIR", bridgeDir)
		t.Setenv("AM_CODEX_REAL_BIN", fakeBin)
		t.Setenv("AM_TEST_CODEX_BRIDGE_STALL", "1")

		parentInR, parentInW := io.Pipe()
		defer parentInW.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- RunCodexBridgeCLI(ctx, []string{"app-server"}, parentInR, io.Discard, io.Discard)
		}()

		var sockPath string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if list, err := DiscoverCodexBridges(bridgeDir); err == nil && len(list) == 1 {
				sockPath = list[0].SocketPath
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if sockPath == "" {
			t.Fatal("stalled bridge socket not ready")
		}

		// Fill the child stdin pipe buffer with a large RPC so writes block in the OS pipe.
		cl := NewCodexBridgeClient(sockPath)
		big := strings.Repeat("A", 256*1024)
		rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer rpcCancel()
		if _, err := cl.RPC(rpcCtx, "echo/large", map[string]any{"payload": big}); err == nil {
			t.Fatal("expected blocked RPC to time out")
		}

		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("bridge shutdown deadlocked on blocked child stdin")
		}
	})

	t.Run("parent am-bridge prefix passthrough and failed approval rollback", func(t *testing.T) {
		bridgeDir := shortBridgeTempDir(t)
		fakeBin := makeFakeCodexBridgeBin(t)
		t.Setenv("AM_CODEX_BRIDGE_DIR", bridgeDir)
		t.Setenv("AM_CODEX_REAL_BIN", fakeBin)

		parentInR, parentInW := io.Pipe()
		parentOutR, parentOutW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- RunCodexBridgeCLI(ctx, []string{"app-server"}, parentInR, parentOutW, io.Discard)
		}()

		var sockPath string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if list, err := DiscoverCodexBridges(bridgeDir); err == nil && len(list) == 1 {
				sockPath = list[0].SocketPath
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if sockPath == "" {
			t.Fatal("bridge socket not ready")
		}

		linesCh := make(chan string, 128)
		go func() {
			br := bufio.NewReaderSize(parentOutR, 256*1024)
			for {
				line, err := br.ReadString('\n')
				if len(line) > 0 {
					linesCh <- strings.TrimSpace(line)
				}
				if err != nil {
					return
				}
			}
		}()

		// Parent request using the "am-bridge-" prefix must still receive its response.
		_, _ = io.WriteString(parentInW, `{"id":"am-bridge-parent-7","method":"echo/large","params":{"payload":"keep"}}`+"\n")
		select {
		case line := <-linesCh:
			if !strings.Contains(line, `"id":"am-bridge-parent-7"`) || !strings.Contains(line, `"payload":"keep"`) {
				t.Fatalf("unexpected parent passthrough line: %s", line)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("parent response with am-bridge- prefix was wrongly suppressed")
		}

		// Trigger an approval and test that an invalid resolve_approval leaves it pending.
		_, _ = io.WriteString(parentInW, `{"id":50,"method":"trigger/approval","params":{"reqId":501,"threadId":"thr_rb","turnId":"turn_rb","command":"ls"}}`+"\n")
		select {
		case <-linesCh:
		case <-time.After(3 * time.Second):
			t.Fatal("did not observe triggered approval")
		}

		cl := NewCodexBridgeClient(sockPath)
		rawResp, err := cl.do(context.Background(), CodexBridgeControlRequest{
			Action:    "resolve_approval",
			RequestID: json.RawMessage(`501`),
		})
		if err == nil || (rawResp != nil && rawResp.OK) {
			t.Fatalf("expected invalid resolve_approval without decision/result/allow to fail, got resp=%+v err=%v", rawResp, err)
		}

		st, err := cl.Status(context.Background())
		if err != nil {
			t.Fatalf("Status after failed resolve: %v", err)
		}
		if len(st.PendingApprovals) != 1 {
			t.Fatalf("failed resolve_approval wrongly consumed pending approval: %+v", st.PendingApprovals)
		}

		// Valid resolve_approval must now succeed.
		if err := cl.ResolveApproval(context.Background(), json.RawMessage(`501`), map[string]any{"decision": "accept"}); err != nil {
			t.Fatalf("subsequent valid ResolveApproval failed: %v", err)
		}

		_ = parentInW.Close()
		cancel()
		<-done
	})
}
