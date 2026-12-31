package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave4CodexFix_P0_1_ModeAndContinueBypassDenied(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	claudeID := orchID("ot_")
	readOnlyID := orchID("ot_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: claudeID, Kind: "driven", Agent: "claude", Title: "claude-mode-auth",
			Cwd: e.cwd, Model: "claude-opus-4-6", PermissionMode: "manual", Status: "idle",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tx.putThread(&OThread{
			ID: readOnlyID, Kind: "driven", Agent: "claude", Title: "claude-ro",
			Cwd: e.cwd, Workspace: "read-only", PermissionMode: "manual", Status: "idle",
			CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	e.m.command = func(th *OThread, extra []string) *exec.Cmd { return exec.Command("/nonexistent-codex-test-bin") }

	h, tok := authOrchServer(t, e)
	modePath := "/api/orch/threads/" + claudeID + "/mode"

	for _, val := range []string{
		"yolo", " YOLO ", "bypassPermissions", " bypasspermissions ",
		"dontAsk", " DONTASK ", "auto", "full-auto", "never", "danger-full-access",
	} {
		body, _ := json.Marshal(map[string]any{"value": val})
		code, out := postAuthedJSON(h, modePath, tok["control"], string(body))
		if code != http.StatusForbidden {
			t.Fatalf("control POST /mode %q: code=%d want 403 out=%v", val, code, out)
		}
		if cur := e.mustThread(claudeID); cur.PermissionMode != "manual" {
			t.Fatalf("control POST /mode %q mutated permissionMode to %q", val, cur.PermissionMode)
		}
	}

	// Non-bypass mode remains allowed for Control callers.
	if code, out := postAuthedJSON(h, modePath, tok["control"], `{"value":"plan"}`); code != http.StatusOK {
		t.Fatalf("control POST /mode plan: code=%d want 200 out=%v", code, out)
	}
	if cur := e.mustThread(claudeID); cur.PermissionMode != "plan" {
		t.Fatalf("permissionMode after control plan = %q, want plan", cur.PermissionMode)
	}

	// Admin callers can switch to no-approvals modes.
	for _, val := range []string{"yolo", "bypassPermissions", "dontAsk"} {
		body, _ := json.Marshal(map[string]any{"value": val})
		if code, out := postAuthedJSON(h, modePath, tok["admin"], string(body)); code != http.StatusOK {
			t.Fatalf("admin POST /mode %q: code=%d want 200 out=%v", val, code, out)
		}
	}

	// Continue route also blocks yolo and dontAsk for Control callers.
	for _, mode := range []string{"yolo", " YOLO ", "dontAsk", " dontask "} {
		body, _ := json.Marshal(map[string]any{
			"sessionId":   claudeID,
			"targetAgent": "codex",
			"mode":        mode,
			"followUp":    "continue",
		})
		code, out := postAuthedJSON(h, "/api/orch/continue", tok["control"], string(body))
		if code != http.StatusForbidden {
			t.Fatalf("control continue mode %q: code=%d want 403 out=%v", mode, code, out)
		}
	}
	if _, m, _ := continueBypassParams(" YOLO "); m != "bypassPermissions" {
		t.Fatalf("continueBypassParams(YOLO) mode = %q, want bypassPermissions", m)
	}
	if _, m, _ := continueBypassParams(" dontask "); m != "dontAsk" {
		t.Fatalf("continueBypassParams(dontask) mode = %q, want dontAsk", m)
	}

	// Read-only Claude threads cannot switch to writable modes.
	if code, _ := postAuthedJSON(h, "/api/orch/threads/"+readOnlyID+"/mode", tok["admin"], `{"value":"bypassPermissions"}`); code != http.StatusBadRequest {
		t.Fatalf("read-only thread bypassPermissions: code=%d want 400", code)
	}
}

func TestWave4CodexFix_P2_3_RouteAuthorizationLevels(t *testing.T) {
	cases := []struct {
		method, path string
		want         Level
	}{
		{"PATCH", "/api/orch/threads/ot_1/queue/q_1", LevelControl},
		{"DELETE", "/api/orch/threads/ot_1/queue/q_1", LevelControl},
		{"GET", "/api/orch/threads/ot_1/queue", LevelControl},
		{"POST", "/api/orch/threads/ot_1/queue", LevelControl},
		{"POST", "/api/orch/threads/ot_1/revert", LevelAdmin},
		{"POST", "/api/orch/threads/ot_1/restore", LevelAdmin},
		{"DELETE", "/api/orch/threads/ot_1", LevelAdmin},
	}
	for _, tc := range cases {
		if got := routeLevel(tc.method, tc.path); got != tc.want {
			t.Errorf("routeLevel(%s, %s) = %s, want %s", tc.method, tc.path, got, tc.want)
		}
	}

	h, tok := accessHarness(t)
	const ip = "100.64.0.9"
	reqs := []struct {
		who, method, path string
		want              int
	}{
		{"viewer", "PATCH", "/api/orch/threads/ot_1/queue/q_1", http.StatusForbidden},
		{"viewer", "DELETE", "/api/orch/threads/ot_1/queue/q_1", http.StatusForbidden},
		{"viewer", "POST", "/api/orch/threads/ot_1/revert", http.StatusForbidden},
		{"driver", "PATCH", "/api/orch/threads/ot_1/queue/q_1", http.StatusOK},
		{"driver", "DELETE", "/api/orch/threads/ot_1/queue/q_1", http.StatusOK},
		{"driver", "POST", "/api/orch/threads/ot_1/revert", http.StatusForbidden},
		{"phone", "POST", "/api/orch/threads/ot_1/revert", http.StatusOK},
	}
	for _, tc := range reqs {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, remoteReq(tc.method, tc.path, tok[tc.who], ip))
		if w.Code != tc.want {
			t.Errorf("%s %s %s: code=%d want %d", tc.who, tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestWave4CodexFix_P1_1_ClaudePendingForkSurvivesRestart(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	parentNative := "11111111-1111-4111-8111-111111111111"
	parent := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "root claude", Cwd: e.cwd,
		NativeID: parentNative, Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(parent); err != nil {
		t.Fatal(err)
	}

	child, _, _, err := e.m.Fork(parent.ID, orchForkIn{Strategy: "native", Name: "forked"})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	storedChild := e.mustThread(child.ID)
	if !storedChild.PendingFork || storedChild.NativeID != parentNative {
		t.Fatalf("stored child after fork: pendingFork=%v nativeId=%q", storedChild.PendingFork, storedChild.NativeID)
	}
	if got := e.m.DrivenID(parentNative); got != parent.ID {
		t.Fatalf("parent native mapping overwritten: got %q want %q", got, parent.ID)
	}

	// Simulate daemon restart against the same SQLite store.
	m2 := newOrchManager(e.store, e.appr)
	t.Cleanup(m2.Shutdown)
	if got := m2.DrivenID(parentNative); got != parent.ID {
		t.Fatalf("after restart parent native mapping = %q, want %q", got, parent.ID)
	}
	drv, err := m2.driver(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	cd := drv.(*claudeDriver)
	cd.mu.Lock()
	forkFlag := cd.forkSession
	cd.mu.Unlock()
	if !forkFlag {
		t.Fatal("recreated claudeDriver lost forkSession flag across restart")
	}

	args := strings.Join(claudeArgsWithOpts(storedChild, false, claudeLaunchOpts{ForkSession: forkFlag || storedChild.PendingFork}, nil), " ")
	if !strings.Contains(args, "--resume "+parentNative) || !strings.Contains(args, "--fork-session") {
		t.Fatalf("recreated launch args missing fork flags: %s", args)
	}

	// Init with unchanged session id must not clear PendingFork.
	cd.onSystem(&claudeLine{Type: "system", Subtype: "init", SessionID: parentNative, Model: "claude-opus-4-6"})
	if cur := e.mustThread(child.ID); !cur.PendingFork {
		t.Fatal("PendingFork cleared before receiving a distinct forked session id")
	}

	// Init with the new forked session id saves NativeID and clears PendingFork.
	childNative := "22222222-2222-4222-8222-222222222222"
	cd.onSystem(&claudeLine{Type: "system", Subtype: "init", SessionID: childNative, Model: "claude-opus-4-6"})
	cur := e.mustThread(child.ID)
	if cur.NativeID != childNative || cur.PendingFork {
		t.Fatalf("after init child state wrong: nativeId=%q pendingFork=%v", cur.NativeID, cur.PendingFork)
	}
	cd.mu.Lock()
	forkFlagAfter := cd.forkSession
	cd.mu.Unlock()
	if forkFlagAfter {
		t.Fatal("forkSession remained true after init saved forked session id")
	}
	if got := m2.DrivenID(childNative); got != child.ID {
		t.Fatalf("child native mapping = %q, want %q", got, child.ID)
	}
	if got := m2.DrivenID(parentNative); got != parent.ID {
		t.Fatalf("parent native mapping changed to %q, want %q", got, parent.ID)
	}
}

func TestWave4CodexFix_P1_2_PiNativeForkRestoresParentAndHandlesSwitchFailure(t *testing.T) {
	newMockPi := func(t *testing.T, switchMode string, createParentFile bool) (*orchEnv, *OThread, *piDriver, *[]string, *sync.Mutex) {
		t.Helper()
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		parentFile := filepath.Join(e.dir, "pi-parent-orig.jsonl")
		if createParentFile {
			if err := os.WriteFile(parentFile, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		parent := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "pi", Title: "pi-parent",
			Cwd: e.cwd, NativeID: "pi-parent-orig", Status: "idle", CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(parent); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}}
		pd := newPiDriver(orchBase{m: e.m, id: parent.ID}, parent)
		pd.conn = conn
		pd.sessionID = "pi-parent-orig"
		// Leave pd.sessionFile empty so forkForChild must resolve it via GetState.
		pd.sessionFile = ""
		e.m.mu.Lock()
		e.m.drivers[parent.ID] = pd
		e.m.mu.Unlock()

		var closeOnce sync.Once
		cleanupConn := func() {
			closeOnce.Do(func() {
				close(conn.done)
				_ = w.Close()
				_ = r.Close()
			})
		}
		t.Cleanup(cleanupConn)

		var mu sync.Mutex
		var seen []string
		curSessionID := "pi-parent-orig"
		curSessionFile := parentFile

		go func() {
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 1<<20), 1<<20)
			for sc.Scan() {
				var cmd struct {
					ID          string `json:"id"`
					Type        string `json:"type"`
					EntryID     string `json:"entryId"`
					SessionPath string `json:"sessionPath"`
				}
				if json.Unmarshal(sc.Bytes(), &cmd) != nil {
					continue
				}
				mu.Lock()
				seen = append(seen, cmd.Type)
				sidCur, fileCur := curSessionID, curSessionFile
				mu.Unlock()

				sendResp := func(success bool, errMsg string, data any) {
					msg := map[string]any{
						"type":    "response",
						"id":      cmd.ID,
						"command": cmd.Type,
						"success": success,
					}
					if errMsg != "" {
						msg["error"] = errMsg
					}
					if data != nil {
						msg["data"] = data
					}
					raw, _ := json.Marshal(msg)
					pd.onLine(conn, raw)
				}

				switch cmd.Type {
				case "get_state":
					sendResp(true, "", map[string]any{
						"sessionId":   sidCur,
						"sessionFile": fileCur,
					})
				case "get_fork_messages":
					sendResp(true, "", map[string]any{
						"messages": []any{map[string]any{"entryId": "e1", "text": "hello"}},
					})
				case "fork":
					mu.Lock()
					curSessionID = "pi-forked-child"
					curSessionFile = filepath.Join(e.dir, "pi-forked-child.jsonl")
					mu.Unlock()
					sendResp(true, "", map[string]any{"text": "hello", "cancelled": false})
				case "switch_session":
					switch switchMode {
					case "ok":
						mu.Lock()
						curSessionID = "pi-parent-orig"
						curSessionFile = cmd.SessionPath
						mu.Unlock()
						sendResp(true, "", map[string]any{"cancelled": false})
					case "wrong_id":
						mu.Lock()
						curSessionID = "pi-switched-ephemeral"
						curSessionFile = cmd.SessionPath
						mu.Unlock()
						sendResp(true, "", map[string]any{"cancelled": false})
					case "cancelled":
						sendResp(true, "", map[string]any{"cancelled": true})
					case "error":
						sendResp(false, "switch_session failed on disk", nil)
					}
				default:
					sendResp(true, "", map[string]any{})
				}
			}
		}()

		return e, parent, pd, &seen, &mu
	}

	assertNoParentChildWrite := func(t *testing.T, e *orchEnv, parentID string) {
		t.Helper()
		rows, err := e.store.db.Query(`SELECT data FROM events WHERE thread_id=? AND type='thread.updated'`, parentID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(raw, "pi-forked-child") {
				t.Fatalf("parent thread.updated event leaked child NativeID: %s", raw)
			}
		}
	}

	t.Run("happy path resolves oldFile and keeps parent SQLite untouched", func(t *testing.T) {
		e, parent, pd, seen, mu := newMockPi(t, "ok", true)
		child, _, _, err := e.m.Fork(parent.ID, orchForkIn{Strategy: "native", EntryID: "e1", Name: "pi-branch"})
		if err != nil {
			t.Fatalf("Pi native fork failed: %v", err)
		}
		if child.NativeID != "pi-forked-child" {
			t.Fatalf("child NativeID = %q, want pi-forked-child", child.NativeID)
		}
		if gotParent := e.mustThread(parent.ID); gotParent.NativeID != "pi-parent-orig" {
			t.Fatalf("parent SQLite NativeID = %q, want pi-parent-orig", gotParent.NativeID)
		}
		assertNoParentChildWrite(t, e, parent.ID)
		if gotDriven := e.m.DrivenID("pi-parent-orig"); gotDriven != parent.ID {
			t.Fatalf("parent DrivenID = %q, want %q", gotDriven, parent.ID)
		}
		pd.mu.Lock()
		gotFile := pd.sessionFile
		pd.mu.Unlock()
		if !strings.HasSuffix(gotFile, "pi-parent-orig.jsonl") {
			t.Fatalf("parent sessionFile = %q, want suffix pi-parent-orig.jsonl", gotFile)
		}
		mu.Lock()
		cmds := strings.Join(*seen, ",")
		mu.Unlock()
		if !strings.Contains(cmds, "get_state") || !strings.Contains(cmds, "fork") || !strings.Contains(cmds, "switch_session") {
			t.Fatalf("unexpected Pi command sequence: %s", cmds)
		}
	})

	t.Run("missing parent session file fails before sending fork RPC", func(t *testing.T) {
		e, parent, _, seen, mu := newMockPi(t, "ok", false)
		if _, _, _, err := e.m.Fork(parent.ID, orchForkIn{Strategy: "native", EntryID: "e1"}); err == nil {
			t.Fatal("expected error when parent session file does not exist on disk")
		}
		mu.Lock()
		cmds := strings.Join(*seen, ",")
		mu.Unlock()
		if strings.Contains(cmds, "fork") {
			t.Fatalf("fork RPC sent despite missing parent session file: %s", cmds)
		}
		assertNoParentChildWrite(t, e, parent.ID)
	})

	for _, mode := range []string{"cancelled", "error", "wrong_id"} {
		t.Run("switch_session "+mode+" drops conn without writing child id to parent", func(t *testing.T) {
			e, parent, pd, _, _ := newMockPi(t, mode, true)
			if _, _, _, err := e.m.Fork(parent.ID, orchForkIn{Strategy: "native", EntryID: "e1"}); err == nil {
				t.Fatalf("expected error when switch_session returns %s", mode)
			}
			if gotParent := e.mustThread(parent.ID); gotParent.NativeID != "pi-parent-orig" {
				t.Fatalf("parent SQLite NativeID = %q after %s, want pi-parent-orig", gotParent.NativeID, mode)
			}
			assertNoParentChildWrite(t, e, parent.ID)
			if gotDriven := e.m.DrivenID("pi-parent-orig"); gotDriven != parent.ID {
				t.Fatalf("parent DrivenID = %q after %s, want %q", gotDriven, mode, parent.ID)
			}
			pd.mu.Lock()
			connAfter := pd.conn
			pd.mu.Unlock()
			if connAfter != nil {
				t.Fatalf("expected stale Pi conn to be dropped when switch_session %s", mode)
			}
		})
	}
}

func TestWave4CodexFix_P1_4_CodexQueueStartTracksRunAndInterrupts(t *testing.T) {
	newMockCodex := func(t *testing.T) (*orchEnv, *OThread, *codexDriver, *codexConn, *io.PipeReader) {
		t.Helper()
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		th := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "codex", Title: "codex-qstart",
			Cwd: e.cwd, NativeID: "thr_codex_1", Status: "idle", CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(th); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}}
		d := &codexDriver{
			orchBase: orchBase{m: e.m, id: th.ID},
			nativeID: th.NativeID,
			conn:     conn,
			turnRuns: map[string]string{},
			waits:    map[string]*orchWait{},
		}
		e.m.mu.Lock()
		e.m.drivers[th.ID] = d
		e.m.mu.Unlock()
		t.Cleanup(func() {
			close(conn.done)
			_ = w.Close()
			_ = r.Close()
		})
		return e, th, d, conn, r
	}

	replyCodex := func(conn *codexConn, id int64, res any, rpcErr *rpcError) {
		msg := rpcMsg{Error: rpcErr}
		if res != nil {
			raw, _ := json.Marshal(res)
			msg.Result = raw
		}
		conn.pmu.Lock()
		ch := conn.pending[id]
		delete(conn.pending, id)
		conn.pmu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}

	t.Run("success tracks run, streams items, and Interrupt sends turn/interrupt", func(t *testing.T) {
		e, th, d, conn, r := newMockCodex(t)
		interruptedTurn := make(chan string, 1)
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
				case "thread/queue/start":
					replyCodex(conn, req.ID, map[string]any{
						"turn": map[string]any{"id": "turn_q_tracked", "status": "inProgress"},
					}, nil)
				case "turn/interrupt":
					tid, _ := req.Params["turnId"].(string)
					interruptedTurn <- tid
					replyCodex(conn, req.ID, map[string]any{}, nil)
				}
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := d.QueueStart(ctx)
		if err != nil || res.TurnID != "turn_q_tracked" {
			t.Fatalf("QueueStart: res=%+v err=%v", res, err)
		}

		d.mu.Lock()
		runID, turnID, mapped := d.runID, d.turnID, d.turnRuns["turn_q_tracked"]
		d.mu.Unlock()
		if runID == "" || turnID != "turn_q_tracked" || mapped != runID {
			t.Fatalf("driver tracking mismatch: runID=%q turnID=%q mapped=%q", runID, turnID, mapped)
		}
		runs := e.runs(th.ID)
		if len(runs) != 1 || runs[0].ID != runID || runs[0].Status != "running" || runs[0].TurnID != "turn_q_tracked" {
			t.Fatalf("stored runs mismatch: %+v", runs)
		}

		// Streamed item for turn_q_tracked must attach to the tracked run.
		itemParams, _ := json.Marshal(map[string]any{
			"threadId": th.NativeID,
			"turnId":   "turn_q_tracked",
			"item":     map[string]any{"id": "m1", "type": "agentMessage", "text": "from queued turn"},
		})
		d.onNotify(conn, "item/completed", itemParams)
		if it := itemOf(e.detail(th.ID), "agent"); it == nil || it.RunID != runID || it.Text != "from queued turn" {
			t.Fatalf("streamed queued item not tracked: %+v", it)
		}

		if err := d.interrupt(); err != nil {
			t.Fatalf("Interrupt after QueueStart failed: %v", err)
		}
		select {
		case tid := <-interruptedTurn:
			if tid != "turn_q_tracked" {
				t.Fatalf("turn/interrupt turnId = %q, want turn_q_tracked", tid)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn/interrupt")
		}

		doneParams, _ := json.Marshal(map[string]any{
			"threadId": th.NativeID,
			"turn":     map[string]any{"id": "turn_q_tracked", "status": "interrupted"},
		})
		d.onNotify(conn, "turn/completed", doneParams)
		runs = e.runs(th.ID)
		if len(runs) != 1 || runs[0].Status != "interrupted" {
			t.Fatalf("run after turn/completed: %+v", runs)
		}
	})

	t.Run("RPC failure fails and clears tracked run", func(t *testing.T) {
		e, th, d, conn, r := newMockCodex(t)
		go func() {
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 1<<20), 1<<20)
			for sc.Scan() {
				var req struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				if json.Unmarshal(sc.Bytes(), &req) != nil {
					continue
				}
				if req.Method == "thread/queue/start" {
					replyCodex(conn, req.ID, nil, &rpcError{Code: -32000, Message: "queue empty"})
				}
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.QueueStart(ctx); err == nil {
			t.Fatal("expected QueueStart RPC error")
		}
		d.mu.Lock()
		runAfter := d.runID
		d.mu.Unlock()
		if runAfter != "" {
			t.Fatalf("d.runID remained %q after QueueStart error", runAfter)
		}
		runs := e.runs(th.ID)
		if len(runs) != 1 || runs[0].Status != "failed" {
			t.Fatalf("expected failed run after RPC error, got %+v", runs)
		}
	})
}

func TestWave4CodexFix_P1_6_ACPSteerCancelsAndDrainsBeforeNewRun(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "cursor", Title: "acp-steer-drain",
		Cwd: e.cwd, PermissionMode: "manual", Status: "idle", NativeID: "ses_steer",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.write(func(tx *orchTx) error { return tx.putThread(th) }); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
	d := newACPDriver(orchBase{m: e.m, id: th.ID}, th)
	d.conn = conn
	d.sessionID = "ses_steer"
	e.m.mu.Lock()
	e.m.drivers[th.ID] = d
	e.m.mu.Unlock()
	t.Cleanup(func() {
		close(conn.done)
		_ = w.Close()
		_ = r.Close()
	})

	replyConn := func(id int64, res any) {
		raw, _ := json.Marshal(res)
		conn.pmu.Lock()
		ch := conn.pending[id]
		delete(conn.pending, id)
		conn.pmu.Unlock()
		if ch != nil {
			ch <- rpcMsg{Result: raw}
		}
	}
	emitChunk := func(text string) {
		params, _ := json.Marshal(map[string]any{
			"sessionId": "ses_steer",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			},
		})
		d.onNotify(conn, "session/update", params)
	}

	var mu sync.Mutex
	var order []string
	turn1Started := make(chan struct{}, 1)
	cancelCh := make(chan struct{}, 1)

	startAsyncMockACP(t, r, conn, func(id int64, text string) {
		mu.Lock()
		order = append(order, "prompt:"+text)
		mu.Unlock()
		if text == "turn-1" {
			turn1Started <- struct{}{}
			<-cancelCh
			// Emit trailing output from turn-1 before replying cancelled.
			emitChunk("trailing-from-turn-1")
			replyConn(id, map[string]any{"stopReason": "cancelled"})
			return
		}
		emitChunk("fresh-from-turn-2")
		replyConn(id, map[string]any{"stopReason": "end_turn"})
	}, func(_ int64, method string, _ map[string]any) {
		if method == "session/cancel" {
			mu.Lock()
			order = append(order, "cancel")
			mu.Unlock()
			select {
			case cancelCh <- struct{}{}:
			default:
			}
		}
	})

	if mode, err := d.send("turn-1", nil); err != nil || mode != "turn" {
		t.Fatalf("send turn-1: mode=%q err=%v", mode, err)
	}
	select {
	case <-turn1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn-1")
	}

	if mode, err := d.Steer("turn-2", nil); err != nil || mode != "steer" {
		t.Fatalf("Steer turn-2: mode=%q err=%v", mode, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runs := e.runs(th.ID)
		if len(runs) == 2 && runs[0].Status == "interrupted" && runs[1].Status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	det := e.detail(th.ID)
	if len(det.Runs) != 2 || det.Runs[0].Status != "interrupted" || det.Runs[1].Status != "completed" {
		t.Fatalf("runs mismatch: %+v", det.Runs)
	}
	mu.Lock()
	gotOrder := strings.Join(order, " -> ")
	mu.Unlock()
	if gotOrder != "prompt:turn-1 -> cancel -> prompt:turn-2" {
		t.Fatalf("unexpected RPC order: %s", gotOrder)
	}

	run1ID, run2ID := det.Runs[0].ID, det.Runs[1].ID
	var run1Text, run2Text string
	for _, it := range det.Items {
		if it.Kind != "agent" {
			continue
		}
		if it.RunID == run1ID {
			run1Text += it.Text
		}
		if it.RunID == run2ID {
			run2Text += it.Text
		}
	}
	if !strings.Contains(run1Text, "trailing-from-turn-1") {
		t.Fatalf("turn-1 missing trailing chunk: %q", run1Text)
	}
	if strings.Contains(run2Text, "trailing-from-turn-1") || run2Text != "fresh-from-turn-2" {
		t.Fatalf("turn-2 leaked old-turn chunk or wrong text: %q", run2Text)
	}
}

func TestWave4CodexFix_P1_10_OpenCodeAndCursorModes(t *testing.T) {
	ocCases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "build", true},
		{"build", "build", true},
		{"plan", "plan", true},
		{"manual", "build", true},
		{"acceptEdits", "build", true},
		{"bogus", "", false},
	}
	for _, tc := range ocCases {
		th := &OThread{Agent: "opencode"}
		err := opencodeThreadOptions(th, orchCreate{Agent: "opencode", PermissionMode: tc.in})
		if tc.ok && (err != nil || th.PermissionMode != tc.want) {
			t.Fatalf("opencodeThreadOptions(%q): mode=%q err=%v, want %q", tc.in, th.PermissionMode, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("opencodeThreadOptions(%q) expected error", tc.in)
		}
	}

	// Cursor accepts "agent" and normalizes it cleanly without HTTP 400.
	curTh := &OThread{Agent: "cursor"}
	if err := acpThreadOptions(curTh, orchCreate{Agent: "cursor", PermissionMode: "agent"}); err != nil {
		t.Fatalf("acpThreadOptions cursor agent failed: %v", err)
	}
	if curTh.PermissionMode != "manual" {
		t.Fatalf("cursor agent normalized mode = %q, want manual", curTh.PermissionMode)
	}
	if err := acpThreadOptions(&OThread{Agent: "gemini"}, orchCreate{Agent: "gemini", PermissionMode: "agent"}); err == nil {
		t.Fatal("non-cursor ACP agent should still reject agent mode")
	}
}

func TestWave4CodexFix_P1_11_QueueSendNowHonorsSteer(t *testing.T) {
	e := newOrchEnv(t)
	e.m.queue = newQueueManager(e.store, orchQueueDriven{e.m}, &fakeQWatched{})
	t.Cleanup(func() { e.m.queue.kicks.Wait() })
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "cursor", Title: "queue-steer-cursor",
		Cwd: e.cwd, PermissionMode: "manual", Status: "idle", NativeID: "ses_qsteer",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := e.store.write(func(tx *orchTx) error { return tx.putThread(th) }); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
	d := newACPDriver(orchBase{m: e.m, id: th.ID}, th)
	d.conn = conn
	d.sessionID = "ses_qsteer"
	e.m.mu.Lock()
	e.m.drivers[th.ID] = d
	e.m.mu.Unlock()
	t.Cleanup(func() {
		close(conn.done)
		_ = w.Close()
		_ = r.Close()
	})

	replyConn := func(id int64, res any) {
		raw, _ := json.Marshal(res)
		conn.pmu.Lock()
		ch := conn.pending[id]
		delete(conn.pending, id)
		conn.pmu.Unlock()
		if ch != nil {
			ch <- rpcMsg{Result: raw}
		}
	}

	turn1Started := make(chan struct{}, 1)
	cancelCh := make(chan struct{}, 1)
	gotSteerPrompt := make(chan string, 2)
	startAsyncMockACP(t, r, conn, func(id int64, text string) {
		if text == "long-turn" {
			turn1Started <- struct{}{}
			<-cancelCh
			replyConn(id, map[string]any{"stopReason": "cancelled"})
			return
		}
		gotSteerPrompt <- text
		replyConn(id, map[string]any{"stopReason": "end_turn"})
	}, func(_ int64, method string, _ map[string]any) {
		if method == "session/cancel" {
			select {
			case cancelCh <- struct{}{}:
			default:
			}
		}
	})

	if mode, err := e.m.Send(th.ID, "long-turn"); err != nil || mode != "turn" {
		t.Fatalf("Send long-turn: mode=%q err=%v", mode, err)
	}
	select {
	case <-turn1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long-turn")
	}

	// Sending while active queues the item into m.queue for Cursor ACP.
	if mode, err := e.m.Send(th.ID, "urgent-from-queue"); err != nil || mode != "queued" {
		t.Fatalf("Send while busy: mode=%q err=%v", mode, err)
	}
	items, err := e.m.queue.List(th.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 queued item, got %+v err=%v", items, err)
	}

	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Post(
		srv.URL+"/api/queue/"+th.ID+"/"+items[0].ID+"/send-now",
		"application/json",
		strings.NewReader(`{"steer":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK || out["mode"] != "steer" {
		t.Fatalf("send-now steer response: status=%d out=%v", resp.StatusCode, out)
	}

	// Item must not be re-queued into m.queue.
	afterItems, _ := e.m.queue.List(th.ID)
	if len(afterItems) != 0 {
		t.Fatalf("send-now steer re-queued item: %+v", afterItems)
	}

	select {
	case p := <-gotSteerPrompt:
		if p != "urgent-from-queue" {
			t.Fatalf("steered prompt = %q, want urgent-from-queue", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for steered prompt")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runs := e.runs(th.ID)
		if len(runs) == 2 && runs[0].Status == "interrupted" && runs[1].Status == "completed" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("steered queue runs mismatch: %+v", e.runs(th.ID))
}

func TestWave4CodexFix_P2_2_PiFinishDrainBoundedWithMultiplePendingDialogs(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "pi", Title: "pi-drain",
		Cwd: e.cwd, Status: "running", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(th); err != nil {
		t.Fatal(err)
	}
	pd := newPiDriver(orchBase{m: e.m, id: th.ID}, th)
	runID := orchID("or_")
	if err := pd.beginRun(runID, "hi", nil); err != nil {
		t.Fatal(err)
	}
	pd.mu.Lock()
	pd.runID = runID
	// Two pending dialogs whose done channels never close must still return in ~200ms.
	pd.uiPending["ui.1"] = piUIPending{runID: runID, done: make(chan struct{})}
	pd.uiPending["ui.2"] = piUIPending{runID: runID, done: make(chan struct{})}
	pd.mu.Unlock()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		pd.finish(runID, "interrupted", "")
		close(done)
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("finish took too long: %s", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("piDriver.finish hung with 2 blocked uiPending channels")
	}

	runs := e.runs(th.ID)
	if len(runs) != 1 || runs[0].Status != "interrupted" {
		t.Fatalf("run after finish: %+v", runs)
	}
}

func TestWave4CodexFix_P2_6_CapabilitiesCodexDesktopKind(t *testing.T) {
	prevStore, prevMgr := store, orchMgr
	store = NewStore()
	orchMgr = nil
	t.Cleanup(func() { store, orchMgr = prevStore, prevMgr })

	cwd := t.TempDir()
	appDir := filepath.Join(t.TempDir(), "Codex.app")
	if err := os.MkdirAll(filepath.Join(appDir, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>com.openai.codex</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(appDir, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_DESKTOP_APP", appDir)

	store.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: "codex-desk-1", Cwd: cwd, HasCwd: true,
		State: StateIdle, HasState: true,
	})
	capDesk, ok := computeThreadCapabilities("codex:codex-desk-1")
	if !ok || capDesk.Kind != "codex-desktop" || !capDesk.CanSend || !capDesk.CanQueue {
		t.Fatalf("pane-less watched codex with Codex.app: ok=%v cap=%+v", ok, capDesk)
	}

	prevWake := wave5CodexWakeFn
	t.Cleanup(func() { wave5CodexWakeFn = prevWake })
	calls := 0
	wave5CodexWakeFn = func(_ context.Context, threadID, message string) error {
		calls++
		if threadID != "codex-desk-1" || message != "hello" {
			t.Fatalf("wrong wake %q %q", threadID, message)
		}
		return errCodexQueuedWakeFailed
	}
	sent, err := cliSendMode("codex:codex-desk-1", "hello", "")
	if err != nil || !sent.Queued || sent.Transport != "codex-wake-pending" || calls != 1 {
		t.Fatalf("desktop delivery %+v calls=%d err=%v", sent, calls, err)
	}

	// Without Codex.app installed, explicit codex-desktop entrypoint still classifies as codex-desktop,
	// while a plain watched Codex CLI session stays watched-cli.
	t.Setenv("CODEX_DESKTOP_APP", filepath.Join(t.TempDir(), "Missing.app"))
	store.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: "codex-desk-ep", Cwd: cwd, HasCwd: true,
		State: StateIdle, HasState: true, Entrypoint: "codex-desktop", HasEntrypoint: true,
	})
	capEP, ok := computeThreadCapabilities("codex:codex-desk-ep")
	if !ok || capEP.Kind != "codex-desktop" {
		t.Fatalf("codex-desktop entrypoint cap: ok=%v cap=%+v", ok, capEP)
	}

	store.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: "codex-cli-1", Cwd: cwd, HasCwd: true,
		State: StateIdle, HasState: true, Entrypoint: "cli", HasEntrypoint: true,
	})
	capCLI, ok := computeThreadCapabilities("codex:codex-cli-1")
	if !ok || capCLI.Kind != "watched-cli" {
		t.Fatalf("watched codex cli cap: ok=%v cap=%+v", ok, capCLI)
	}
}

func TestWave4CodexFix_Pass2_P1_1_ApprovalPlanModeAndTerminalEscalation(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	rwThread := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "claude-rw",
		Cwd: e.cwd, PermissionMode: "manual", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	roThread := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "claude-ro",
		Cwd: e.cwd, Workspace: "read-only", PermissionMode: "plan", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(rwThread); err != nil {
		t.Fatal(err)
	}
	if err := e.m.insertThread(roThread); err != nil {
		t.Fatal(err)
	}

	prevStore, prevPw := deviceStore, authPassword
	ds, err := openDeviceStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	deviceStore, authPassword = ds, ""
	t.Cleanup(func() { ds.Close(); deviceStore, authPassword = prevStore, prevPw })
	tok := map[string]string{}
	for _, g := range []struct{ name, level string }{{"control", "control"}, {"admin", "admin"}} {
		_, tk, err := ds.CreateGrant(g.name, "device", g.level)
		if err != nil {
			t.Fatal(err)
		}
		tok[g.name] = tk
	}
	mux := http.NewServeMux()
	e.m.routes(mux)
	e.appr.routes(mux)
	h := authMiddleware(mux)

	addPlanPending := func(id, drivenID string) {
		e.appr.mu.Lock()
		e.appr.pending[id] = &pendingApproval{
			a: &Approval{
				ID:        id,
				Agent:     "claude",
				DrivenID:  drivenID,
				SessionID: "claude:nat-" + id,
				Kind:      "plan",
				ToolName:  "ExitPlanMode",
				State:     "pending",
				CreatedAt: now,
			},
			hook:  hookClaudePermission,
			reply: make(chan approvalDecision, 1),
		}
		e.appr.mu.Unlock()
	}

	// Control (limited) callers cannot escalate via planMode on /api/approvals/{id}/decide.
	for _, mode := range []string{"bypassPermissions", "dontAsk", "auto", "yolo", "full-auto", "never"} {
		id := orchID("ap_")
		addPlanPending(id, rwThread.ID)
		body, _ := json.Marshal(map[string]any{"behavior": "allow", "planMode": mode})
		code, out := postAuthedJSON(h, "/api/approvals/"+id+"/decide", tok["control"], string(body))
		if code != http.StatusForbidden {
			t.Fatalf("control decide planMode=%q: code=%d want 403 out=%v", mode, code, out)
		}
		// Admin remains allowed on the same writable thread.
		code, out = postAuthedJSON(h, "/api/approvals/"+id+"/decide", tok["admin"], string(body))
		if code != http.StatusOK {
			t.Fatalf("admin decide planMode=%q: code=%d want 200 out=%v", mode, code, out)
		}
	}

	// Control callers may still approve writable threads with non-escalating planMode.
	idRW := orchID("ap_")
	addPlanPending(idRW, rwThread.ID)
	if code, out := postAuthedJSON(h, "/api/approvals/"+idRW+"/decide", tok["control"], `{"behavior":"allow","planMode":"acceptEdits"}`); code != http.StatusOK {
		t.Fatalf("control decide acceptEdits on rw: code=%d want 200 out=%v", code, out)
	}

	// Read-only driven threads reject writable planMode even from admin callers.
	for _, mode := range []string{"acceptEdits", "manual", "default", "bypassPermissions", "auto"} {
		id := orchID("ap_")
		addPlanPending(id, roThread.ID)
		body, _ := json.Marshal(map[string]any{"behavior": "allow", "planMode": mode})
		code, out := postAuthedJSON(h, "/api/approvals/"+id+"/decide", tok["admin"], string(body))
		if code != http.StatusForbidden {
			t.Fatalf("read-only thread decide planMode=%q: code=%d want 403 out=%v", mode, code, out)
		}
	}
	idRO := orchID("ap_")
	addPlanPending(idRO, roThread.ID)
	if code, out := postAuthedJSON(h, "/api/approvals/"+idRO+"/decide", tok["admin"], `{"behavior":"allow","planMode":"plan"}`); code != http.StatusOK {
		t.Fatalf("read-only thread decide planMode=plan: code=%d want 200 out=%v", code, out)
	}

	// Terminal option/planMode guards block limited and read-only escalation.
	planOpts := []tqPlanOption{
		{N: 1, Label: "Yes, and use auto mode"},
		{N: 2, Label: "Yes, and auto-accept edits"},
		{N: 3, Label: "Yes, and manually approve edits"},
		{N: 4, Label: "Type here to tell Claude what to change", Feedback: true},
	}
	for _, dec := range []approvalDecision{
		{Behavior: "allow", OptionID: "1", limited: true},
		{Behavior: "allow", OptionID: "auto", limited: true},
		{Behavior: "allow", PlanMode: "bypassPermissions", limited: true},
		{Behavior: "allow", PlanMode: "dontAsk", limited: true},
		{Behavior: "allow", OptionID: "2", readOnly: true},
		{Behavior: "allow", PlanMode: "acceptEdits", readOnly: true},
		{Behavior: "allow", readOnly: true},
	} {
		if _, code, err := claudePlanSteps(planOpts, dec, ""); err == nil || code != http.StatusForbidden {
			t.Fatalf("claudePlanSteps(%+v): code=%d err=%v, want 403", dec, code, err)
		}
	}
	if _, code, err := claudePlanSteps(planOpts, approvalDecision{Behavior: "deny", readOnly: true}, ""); err != nil || code != 0 {
		t.Fatalf("claudePlanSteps deny on readOnly failed: code=%d err=%v", code, err)
	}

	permOpts := []promptOption{
		{N: 1, Label: "Yes"},
		{N: 2, Label: "Yes, and don't ask again for: git init:*"},
		{N: 3, Label: "Yes, and switch to auto mode"},
		{N: 4, Label: "No"},
	}
	for _, dec := range []approvalDecision{
		{Behavior: "allow", OptionID: "2", limited: true},
		{Behavior: "allow", OptionID: "3", limited: true},
		{Behavior: "allow", PlanMode: "auto", limited: true},
		{Behavior: "allow", OptionID: "3", readOnly: true},
		{Behavior: "allow", PlanMode: "acceptEdits", readOnly: true},
	} {
		if _, code, err := claudePermSteps(permOpts, dec, ""); err == nil || code != http.StatusForbidden {
			t.Fatalf("claudePermSteps(%+v): code=%d err=%v, want 403", dec, code, err)
		}
	}

	codexOpts := []promptOption{
		{N: 1, Label: "Yes, proceed (y)", Key: "y"},
		{N: 2, Label: "Yes, and don't ask again for commands that start with git status (p)", Key: "p"},
		{N: 3, Label: "No (esc)", Key: "esc"},
	}
	if _, code, err := codexKeySteps(codexOpts, approvalDecision{Behavior: "allow", OptionID: "2", limited: true}, ""); err == nil || code != http.StatusForbidden {
		t.Fatalf("codexKeySteps OptionID=2 limited: code=%d err=%v, want 403", code, err)
	}
}

func TestWave4CodexFix_Pass2_P1_2_OpenCodeReadOnlySandbox(t *testing.T) {
	cases := []struct {
		name string
		in   orchCreate
		want string
		ok   bool
	}{
		{"read-only sandbox empty mode", orchCreate{Agent: "opencode", Sandbox: "read-only"}, "plan", true},
		{"read-only sandbox inherited build", orchCreate{Agent: "opencode", Sandbox: "read-only", PermissionMode: "build"}, "plan", true},
		{"read-only workspace inherited build", orchCreate{Agent: "opencode", Workspace: "read-only", PermissionMode: "build"}, "plan", true},
		{"read-only sandbox invalid mode rejected", orchCreate{Agent: "opencode", Sandbox: "read-only", PermissionMode: "bogus"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			th := &OThread{Agent: "opencode", Sandbox: tc.in.Sandbox, Workspace: tc.in.Workspace}
			err := opencodeThreadOptions(th, tc.in)
			if tc.ok && (err != nil || th.PermissionMode != tc.want) {
				t.Fatalf("opencodeThreadOptions: mode=%q err=%v, want %q", th.PermissionMode, err, tc.want)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected error for invalid permissionMode")
			}
		})
	}
}

func TestWave4CodexFix_Pass2_P1_8_NativeQueueSendGates(t *testing.T) {
	t.Run("spendGate blocks NativeQueueAdd and NativeQueueStart", func(t *testing.T) {
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		th := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "codex", Title: "codex-spend-gate",
			Cwd: e.cwd, NativeID: "thr_spend_1", Status: "idle", CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(th); err != nil {
			t.Fatal(err)
		}
		if err := e.store.write(func(tx *orchTx) error {
			return tx.putRun(&ORun{
				ID: orchID("or_"), ThreadID: th.ID, Index: 0, Prompt: "prior", Status: "completed",
				StartedAt: now, EndedAt: now, Usage: &OUsage{CostUSD: 2.00},
			})
		}); err != nil {
			t.Fatal(err)
		}
		e.m.spendCfg = func() SpendSettings { return SpendSettings{PerThreadUSD: 1.00} }

		ctx := context.Background()
		var se *orchSpendError
		if _, err := e.m.NativeQueueAdd(ctx, th.ID, "queued work"); !errors.As(err, &se) {
			t.Fatalf("NativeQueueAdd under spend cap: err=%v, want *orchSpendError", err)
		}
		se = nil
		if _, err := e.m.NativeQueueStart(ctx, th.ID); !errors.As(err, &se) {
			t.Fatalf("NativeQueueStart under spend cap: err=%v, want *orchSpendError", err)
		}
	})

	t.Run("handover live blocks NativeQueueAdd and NativeQueueStart", func(t *testing.T) {
		prevStore := store
		store = NewStore()
		t.Cleanup(func() { store = prevStore })

		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		th := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "codex", Title: "codex-live-gate",
			Cwd: e.cwd, NativeID: "thr_live_1", Status: "idle", CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(th); err != nil {
			t.Fatal(err)
		}
		store.Upsert(UpsertInput{
			Tool: ToolCodex, SessionID: "thr_live_1", Cwd: e.cwd, HasCwd: true,
			Pid: os.Getpid(), HasPid: true, State: StateRunning, HasState: true,
		})

		ctx := context.Background()
		var he *orchHTTPError
		if _, err := e.m.NativeQueueAdd(ctx, th.ID, "queued work"); !errors.As(err, &he) || he.code != http.StatusConflict {
			t.Fatalf("NativeQueueAdd during live handover: err=%v, want 409 conflict", err)
		}
		he = nil
		if _, err := e.m.NativeQueueStart(ctx, th.ID); !errors.As(err, &he) || he.code != http.StatusConflict {
			t.Fatalf("NativeQueueStart during live handover: err=%v, want 409 conflict", err)
		}
	})
}

func TestWave4CodexFix_Pass2_P1_3_CodexQueueStartInterruptDuringBeginRun(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	th := &OThread{
		ID: orchID("ot_"), Kind: "driven", Agent: "codex", Title: "codex-qstart-race",
		Cwd: e.cwd, NativeID: "thr_codex_race", Status: "idle", CreatedAt: now, UpdatedAt: now,
	}
	if err := e.m.insertThread(th); err != nil {
		t.Fatal(err)
	}
	var spawned atomic.Int32
	e.m.command = func(th *OThread, extra []string) *exec.Cmd {
		spawned.Add(1)
		return exec.Command("/nonexistent-codex-test-bin")
	}
	d := &codexDriver{
		orchBase: orchBase{m: e.m, id: th.ID},
		nativeID: th.NativeID,
		turnRuns: map[string]string{},
		waits:    map[string]*orchWait{},
	}
	e.m.mu.Lock()
	e.m.drivers[th.ID] = d
	e.m.mu.Unlock()

	// Block beginRun inside e.store.write after QueueStart registers runID and startCancel.
	e.store.mu.Lock()
	qErrCh := make(chan error, 1)
	go func() {
		_, err := d.QueueStart(context.Background())
		qErrCh <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		hasRun := d.runID != "" && d.startCancel != nil
		d.mu.Unlock()
		if hasRun {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.mu.Lock()
	if d.runID == "" || d.startCancel == nil {
		d.mu.Unlock()
		e.store.mu.Unlock()
		t.Fatal("QueueStart did not register runID and startCancel before beginRun")
	}
	d.mu.Unlock()

	intErrCh := make(chan error, 1)
	go func() { intErrCh <- d.interrupt() }()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		cleared := d.runID == ""
		d.mu.Unlock()
		if cleared {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.store.mu.Unlock()

	select {
	case err := <-intErrCh:
		if err != nil {
			t.Fatalf("interrupt during QueueStart beginRun: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for interrupt")
	}
	select {
	case err := <-qErrCh:
		if err == nil {
			t.Fatal("expected QueueStart to fail after interrupt during beginRun")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for QueueStart")
	}

	if got := spawned.Load(); got != 0 {
		t.Fatalf("QueueStart spawned %d processes after interrupt, want 0", got)
	}
	runs := e.runs(th.ID)
	if len(runs) != 1 || runs[0].Status != "interrupted" {
		t.Fatalf("expected single interrupted run, got %+v", runs)
	}
	if cur := e.mustThread(th.ID); cur.Status != "idle" {
		t.Fatalf("thread status = %q, want idle", cur.Status)
	}
}

func TestWave4CodexFix_Pass2_P1_4_ACPSteerCancelFailureDoesNotCorruptRunID(t *testing.T) {
	setupStuckACP := func(t *testing.T, closePipeBeforeSteer bool) (*orchEnv, *OThread, *acpDriver, string) {
		t.Helper()
		e := newOrchEnv(t)
		e.m.acpCancelGrace = 80 * time.Millisecond
		now := time.Now().UnixMilli()
		th := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "cursor", Title: "acp-steer-stuck",
			Cwd: e.cwd, PermissionMode: "manual", Status: "idle", NativeID: "ses_stuck",
			CreatedAt: now, UpdatedAt: now,
		}
		if err := e.store.write(func(tx *orchTx) error { return tx.putThread(th) }); err != nil {
			t.Fatal(err)
		}
		r, w := io.Pipe()
		conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
		d := newACPDriver(orchBase{m: e.m, id: th.ID}, th)
		d.conn = conn
		d.sessionID = "ses_stuck"
		e.m.mu.Lock()
		e.m.drivers[th.ID] = d
		e.m.mu.Unlock()
		var closeOnce sync.Once
		t.Cleanup(func() {
			closeOnce.Do(func() {
				close(conn.done)
				_ = w.Close()
				_ = r.Close()
			})
		})

		turn1Started := make(chan struct{}, 1)
		startAsyncMockACP(t, r, conn, func(_ int64, text string) {
			if text == "turn-1" {
				select {
				case turn1Started <- struct{}{}:
				default:
				}
			}
			// Never reply so prevDone remains open even after session/cancel.
		}, nil)

		if mode, err := d.send("turn-1", nil); err != nil || mode != "turn" {
			t.Fatalf("send turn-1: mode=%q err=%v", mode, err)
		}
		select {
		case <-turn1Started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn-1")
		}
		d.mu.Lock()
		origRunID := d.runID
		d.mu.Unlock()
		if origRunID == "" {
			t.Fatal("expected active runID for turn-1")
		}
		if closePipeBeforeSteer {
			_ = w.Close()
		}
		return e, th, d, origRunID
	}

	for _, tc := range []struct {
		name      string
		closePipe bool
	}{
		{"cancel drain timeout refuses overlap and preserves runID", false},
		{"cancel notify error refuses overlap and preserves runID", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, th, d, origRunID := setupStuckACP(t, tc.closePipe)
			if _, err := d.Steer("turn-2", nil); err == nil {
				t.Fatal("expected Steer to return conflict error when previous turn does not stop")
			}
			d.mu.Lock()
			gotRunID, steering := d.runID, d.steering
			d.mu.Unlock()
			if gotRunID != origRunID {
				t.Fatalf("d.runID = %q, want original active %q", gotRunID, origRunID)
			}
			if steering {
				t.Fatal("d.steering remained true after failed Steer")
			}
			if runs := e.runs(th.ID); len(runs) != 1 || runs[0].ID != origRunID {
				t.Fatalf("overlapping run created on failed Steer: %+v", runs)
			}
		})
	}
}

func TestWave4CodexFix_Pass2_P1_7_And_P2_10_ClaudeOnSystemAndNestedFork(t *testing.T) {
	t.Run("onSystem preserves forkSession and nativeID when store.write fails", func(t *testing.T) {
		e := newOrchEnv(t)
		now := time.Now().UnixMilli()
		parentNative := "33333333-3333-4333-8333-333333333333"
		childNative := "44444444-4444-4444-8444-444444444444"
		child := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "pending-fork-child",
			Cwd: e.cwd, NativeID: parentNative, PendingFork: true, Status: "idle",
			CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(child); err != nil {
			t.Fatal(err)
		}
		drv, err := e.m.driver(child.ID)
		if err != nil {
			t.Fatal(err)
		}
		cd := drv.(*claudeDriver)

		if _, err := e.store.db.Exec(`CREATE TRIGGER fail_thread_update BEFORE UPDATE ON threads BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
			t.Fatal(err)
		}
		cd.onSystem(&claudeLine{Type: "system", Subtype: "init", SessionID: childNative, Model: "claude-opus-4-6"})

		cd.mu.Lock()
		gotNative, gotFork := cd.nativeID, cd.forkSession
		cd.mu.Unlock()
		if !gotFork || gotNative != parentNative {
			t.Fatalf("after failed store.write: nativeID=%q forkSession=%v, want %q and true", gotNative, gotFork, parentNative)
		}
		if got := e.m.DrivenID(childNative); got != "" {
			t.Fatalf("byNative updated despite store.write failure: got %q", got)
		}
		if cur := e.mustThread(child.ID); !cur.PendingFork || cur.NativeID != parentNative {
			t.Fatalf("SQLite mutated despite failed write: %+v", cur)
		}

		// Once storage recovers, a subsequent init persists and clears forkSession.
		if _, err := e.store.db.Exec(`DROP TRIGGER fail_thread_update;`); err != nil {
			t.Fatal(err)
		}
		cd.onSystem(&claudeLine{Type: "system", Subtype: "init", SessionID: childNative, Model: "claude-opus-4-6"})
		cd.mu.Lock()
		gotNative, gotFork = cd.nativeID, cd.forkSession
		cd.mu.Unlock()
		if gotFork || gotNative != childNative {
			t.Fatalf("after retry store.write: nativeID=%q forkSession=%v, want %q and false", gotNative, gotFork, childNative)
		}
		if cur := e.mustThread(child.ID); cur.PendingFork || cur.NativeID != childNative {
			t.Fatalf("SQLite after retry: %+v", cur)
		}
		if got := e.m.DrivenID(childNative); got != child.ID {
			t.Fatalf("byNative after retry = %q, want %q", got, child.ID)
		}
	})

	t.Run("nested pending Claude fork preserves original parent byNative mapping", func(t *testing.T) {
		e := newOrchEnv(t)
		repo := gitTestRepo(t)
		now := time.Now().UnixMilli()
		parentNative := "55555555-5555-4555-8555-555555555555"
		parent := &OThread{
			ID: orchID("ot_"), Kind: "driven", Agent: "claude", Title: "root-claude",
			Cwd: repo, NativeID: parentNative, Status: "idle", CreatedAt: now, UpdatedAt: now,
		}
		if err := e.m.insertThread(parent); err != nil {
			t.Fatal(err)
		}

		child1, _, _, err := e.m.Fork(parent.ID, orchForkIn{Strategy: "native", Name: "child1"})
		if err != nil {
			t.Fatalf("first fork: %v", err)
		}
		if !child1.PendingFork {
			t.Fatal("expected child1.PendingFork = true")
		}

		// Nested native fork from pending child1 must not point parentNative to child1.
		child2, _, _, err := e.m.Fork(child1.ID, orchForkIn{Strategy: "native", Name: "child2"})
		if err != nil {
			t.Fatalf("nested native fork: %v", err)
		}
		if !child2.PendingFork {
			t.Fatal("expected child2.PendingFork = true")
		}
		if got := e.m.DrivenID(parentNative); got != parent.ID {
			t.Fatalf("after nested native fork DrivenID(%q) = %q, want %q", parentNative, got, parent.ID)
		}

		// Nested worktree+native fork from pending child1 must also preserve parentNative -> parent.ID.
		child3, _, _, err := e.m.Fork(child1.ID, orchForkIn{Strategy: "worktree", Native: true, Name: "child3"})
		if err != nil {
			t.Fatalf("nested worktree native fork: %v", err)
		}
		if !child3.PendingFork {
			t.Fatal("expected child3.PendingFork = true")
		}
		if got := e.m.DrivenID(parentNative); got != parent.ID {
			t.Fatalf("after nested worktree fork DrivenID(%q) = %q, want %q", parentNative, got, parent.ID)
		}
	})
}

func TestWave4CodexFix_Pass2_P2_9_CursorHookNoProxy(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "bin", "cursor-hook.sh"))
	if err != nil {
		t.Fatalf("read cursor-hook.sh: %v", err)
	}
	count := 0
	for i, line := range strings.Split(string(raw), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if !strings.Contains(trim, "curl ") {
			continue
		}
		count++
		if !strings.Contains(trim, "-q") || !strings.Contains(trim, "--noproxy '*'") {
			t.Fatalf("cursor-hook.sh line %d missing -q --noproxy '*': %s", i+1, trim)
		}
	}
	if count < 4 {
		t.Fatalf("expected at least 4 curl invocations in cursor-hook.sh, found %d", count)
	}
}
