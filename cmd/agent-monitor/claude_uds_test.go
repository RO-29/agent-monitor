package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func claudeUDSTestShortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "amuds-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func claudeUDSTestWriteKey(t *testing.T, dir string, pid int, sockPath, token string, perm os.FileMode) string {
	t.Helper()
	sum := sha256.Sum256([]byte(sockPath))
	keyPath := filepath.Join(dir, fmt.Sprintf("%d.%s.key", pid, hex.EncodeToString(sum[:])))
	if err := os.WriteFile(keyPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	if perm != 0o600 {
		if err := os.Chmod(keyPath, perm); err != nil {
			t.Fatalf("chmod key: %v", err)
		}
	}
	return keyPath
}

func claudeUDSTestStartServer(t *testing.T, sockPath string, handler func(net.Conn)) {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				handler(c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
}

func TestClaudeUDSLiveSessionsAndLookup(t *testing.T) {
	sessionsDir := t.TempDir()
	sockDir := claudeUDSTestShortDir(t)

	liveSock := filepath.Join(sockDir, "1001.sock")
	claudeUDSTestStartServer(t, liveSock, func(c net.Conn) {})
	liveKey := claudeUDSTestWriteKey(t, sessionsDir, 1001, liveSock, "tok-live-1001", 0o600)

	badPermSock := filepath.Join(sockDir, "1002.sock")
	claudeUDSTestStartServer(t, badPermSock, func(c net.Conn) {})
	_ = claudeUDSTestWriteKey(t, sessionsDir, 1002, badPermSock, "tok-badperm-1002", 0o640)

	symSock := filepath.Join(sockDir, "1003.sock")
	claudeUDSTestStartServer(t, symSock, func(c net.Conn) {})
	realKey := filepath.Join(sessionsDir, "external.key")
	if err := os.WriteFile(realKey, []byte("tok-sym-1003"), 0o600); err != nil {
		t.Fatalf("write external key: %v", err)
	}
	symSum := sha256.Sum256([]byte(symSock))
	symKey := filepath.Join(sessionsDir, fmt.Sprintf("1003.%s.key", hex.EncodeToString(symSum[:])))
	if err := os.Symlink(realKey, symKey); err != nil {
		t.Fatalf("symlink key: %v", err)
	}

	notASock := filepath.Join(sockDir, "1004.not-sock")
	if err := os.WriteFile(notASock, []byte("plain"), 0o600); err != nil {
		t.Fatalf("write plain file: %v", err)
	}
	_ = claudeUDSTestWriteKey(t, sessionsDir, 1004, notASock, "tok-notsock", 0o600)

	writeSession := func(name string, payload map[string]any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sessionsDir, name), raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	writeSession("1001.json", map[string]any{
		"pid":                 1001,
		"sessionId":           "11111111-1111-4111-8111-111111111111",
		"cwd":                 "/tmp/example/work",
		"startedAt":           1700000001000,
		"procStart":           "Wed Dec 16 10:00:00 2026",
		"version":             "2.1.348",
		"peerProtocol":        1,
		"peerFeatures":        []string{"uds-messaging", "remote-control"},
		"kind":                "interactive",
		"entrypoint":          "cli",
		"pidDomain":           "host",
		"tmux":                "am-51dd3fc4:@53.%53",
		"messagingSocketPath": liveSock,
		"name":                "wave5-work",
		"nameSource":          "user",
		"updatedAt":           1700000099000,
		"status":              "idle",
		"statusUpdatedAt":     1700000099000,
		"bridgeSessionId":     "bridge-abc",
	})
	writeSession("1002.json", map[string]any{
		"pid":                 1002,
		"sessionId":           "22222222-2222-4222-8222-222222222222",
		"cwd":                 "/tmp/example/badperm",
		"updatedAt":           1700000050000,
		"messagingSocketPath": badPermSock,
	})
	writeSession("1003.json", map[string]any{
		"pid":                 1003,
		"sessionId":           "33333333-3333-4333-8333-333333333333",
		"cwd":                 "/tmp/example/symkey",
		"updatedAt":           1700000040000,
		"messagingSocketPath": symSock,
	})
	writeSession("1004.json", map[string]any{
		"pid":                 1004,
		"sessionId":           "44444444-4444-4444-8444-444444444444",
		"cwd":                 "/tmp/example/notsock",
		"updatedAt":           1700000030000,
		"messagingSocketPath": notASock,
	})
	writeSession("1005.json", map[string]any{
		"pid":                 1005,
		"sessionId":           "11111111-1111-4111-8111-111111111111",
		"cwd":                 "/tmp/example/dead-dup",
		"updatedAt":           1700000999000,
		"messagingSocketPath": liveSock,
	})
	// Non-numeric JSON and corrupt file must be ignored cleanly.
	if err := os.WriteFile(filepath.Join(sessionsDir, "config.json"), []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, "9999.json"), []byte(`{corrupt`), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}

	origAlive := claudeUDSPidAliveFn
	claudeUDSPidAliveFn = func(pid int) bool {
		return pid >= 1001 && pid <= 1004
	}
	t.Cleanup(func() { claudeUDSPidAliveFn = origAlive })

	sessions, err := ReadClaudeLiveSessions(sessionsDir)
	if err != nil {
		t.Fatalf("ReadClaudeLiveSessions: %v", err)
	}
	if len(sessions) != 4 {
		t.Fatalf("expected 4 live sessions (dead pid 1005 excluded), got %d", len(sessions))
	}

	byPID := make(map[int]ClaudeLiveSession, len(sessions))
	for _, s := range sessions {
		byPID[s.PID] = s
	}

	s1 := byPID[1001]
	if !s1.Alive || !s1.SocketExists || !s1.MessagingReady {
		t.Fatalf("pid 1001 expected live+sock+ready, got %+v", s1)
	}
	if s1.KeyPath != liveKey {
		t.Fatalf("pid 1001 key path = %q, want %q", s1.KeyPath, liveKey)
	}
	if s1.BridgeSessionID != "bridge-abc" || s1.Version != "2.1.348" || len(s1.PeerFeatures) != 2 {
		t.Fatalf("pid 1001 fields mismatch: %+v", s1)
	}

	s2 := byPID[1002]
	if !s2.SocketExists || s2.KeyPath != "" || s2.MessagingReady {
		t.Fatalf("pid 1002 group-readable key must be rejected, got %+v", s2)
	}

	s3 := byPID[1003]
	if !s3.SocketExists || s3.KeyPath != "" || s3.MessagingReady {
		t.Fatalf("pid 1003 symlink key must be rejected, got %+v", s3)
	}

	s4 := byPID[1004]
	if s4.SocketExists || s4.MessagingReady {
		t.Fatalf("pid 1004 non-socket file must not report SocketExists, got %+v", s4)
	}

	if _, exists := byPID[1005]; exists {
		t.Fatalf("pid 1005 dead pid must be filtered out")
	}

	// Lookup by ID prefers live ready session 1001 over dead newer session 1005.
	found, ok := FindClaudeLiveSessionByID(sessionsDir, "claude:11111111-1111-4111-8111-111111111111")
	if !ok || found.PID != 1001 {
		t.Fatalf("FindClaudeLiveSessionByID(prefixed) = (%+v, %v), want pid 1001", found, ok)
	}
	if _, ok := FindClaudeLiveSessionByID(sessionsDir, "99999999-9999-4999-8999-999999999999"); ok {
		t.Fatalf("expected missing session ID to return false")
	}

	// Lookup by tmux target supports exact, pane, session:pane, and session-only forms.
	for _, target := range []string{"am-51dd3fc4:@53.%53", "%53", "am-51dd3fc4:%53", "am-51dd3fc4"} {
		hit, ok := FindClaudeLiveSessionByTmux(sessionsDir, target)
		if !ok || hit.PID != 1001 {
			t.Fatalf("FindClaudeLiveSessionByTmux(%q) = (%+v, %v), want pid 1001", target, hit, ok)
		}
	}
	if _, ok := FindClaudeLiveSessionByTmux(sessionsDir, "%99"); ok {
		t.Fatalf("expected non-matching tmux pane to return false")
	}
}

func TestClaudeUDSSendUserMessageAndControl(t *testing.T) {
	origProbe := claudeUDSAuthProbeTimeout
	origReply := claudeUDSReplyTimeout
	claudeUDSAuthProbeTimeout = 15 * time.Millisecond
	claudeUDSReplyTimeout = 60 * time.Millisecond
	t.Cleanup(func() {
		claudeUDSAuthProbeTimeout = origProbe
		claudeUDSReplyTimeout = origReply
	})

	t.Run("silent_auth_user_message", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "silent.sock")
		token := "secret-silent-token-abc123"
		keyPath := claudeUDSTestWriteKey(t, dir, 42, sockPath, token, 0o600)

		gotLines := make(chan []string, 1)
		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
			var lines []string
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				lines = append(lines, sc.Text())
				if len(lines) == 2 {
					break
				}
			}
			gotLines <- lines
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		res, err := ClaudeUDSSendUserMessage(ctx, sockPath, keyPath, "hello from wave 5")
		if err != nil {
			t.Fatalf("ClaudeUDSSendUserMessage: %v", err)
		}
		if !res.Accepted {
			t.Fatalf("expected Accepted=true, got %+v", res)
		}

		lines := <-gotLines
		if len(lines) != 2 {
			t.Fatalf("expected 2 NDJSON lines, got %d: %v", len(lines), lines)
		}
		var authFrame struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &authFrame); err != nil {
			t.Fatalf("unmarshal auth: %v", err)
		}
		if authFrame.Type != "auth" || authFrame.Token != token {
			t.Fatalf("unexpected auth frame: %+v", authFrame)
		}

		var userFrame struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(lines[1]), &userFrame); err != nil {
			t.Fatalf("unmarshal user: %v", err)
		}
		if userFrame.Type != "user" || userFrame.Message.Role != "user" || userFrame.Message.Content != "hello from wave 5" {
			t.Fatalf("unexpected user frame: %+v", userFrame)
		}
	})

	t.Run("ack_and_reply_control_frame", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "control.sock")
		token := "secret-control-token-xyz789"
		keyPath := claudeUDSTestWriteKey(t, dir, 43, sockPath, token, 0o600)

		gotSecond := make(chan string, 1)
		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
			r := bufio.NewReader(c)
			line1, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if !strings.Contains(line1, token) {
				_, _ = c.Write([]byte(`{"type":"error","error":"unauthorized"}` + "\n"))
				return
			}
			_, _ = c.Write([]byte(`{"type":"auth_ok","ok":true}` + "\n"))
			line2, err := r.ReadString('\n')
			if err != nil {
				return
			}
			gotSecond <- strings.TrimSpace(line2)
			_, _ = c.Write([]byte(`{"type":"control_result","ok":true,"action":"enable_remote_control"}` + "\n"))
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		res, err := ClaudeUDSSendControl(ctx, sockPath, keyPath, "enable_remote_control")
		if err != nil {
			t.Fatalf("ClaudeUDSSendControl: %v", err)
		}
		if !res.Accepted || res.AuthAck == "" || res.Response == "" {
			t.Fatalf("expected accepted+authAck+response, got %+v", res)
		}
		if !strings.Contains(res.Response, "enable_remote_control") {
			t.Fatalf("unexpected response: %+v", res)
		}

		line2 := <-gotSecond
		var ctrl struct {
			Type   string `json:"type"`
			Action string `json:"action"`
		}
		if err := json.Unmarshal([]byte(line2), &ctrl); err != nil {
			t.Fatalf("unmarshal control: %v", err)
		}
		if ctrl.Type != "control" || ctrl.Action != "enable_remote_control" {
			t.Fatalf("unexpected control frame: %+v", ctrl)
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		ctx := context.Background()
		if _, err := ClaudeUDSSendUserMessage(ctx, "/tmp/none.sock", "/tmp/none.key", "   "); err == nil {
			t.Fatalf("expected error on empty user message")
		}
		if _, err := ClaudeUDSSendControl(ctx, "/tmp/none.sock", "/tmp/none.key", ""); err == nil {
			t.Fatalf("expected error on empty control action")
		}
	})
}

func TestClaudeUDSAuthFailureAndSecurity(t *testing.T) {
	origProbe := claudeUDSAuthProbeTimeout
	origReply := claudeUDSReplyTimeout
	claudeUDSAuthProbeTimeout = 30 * time.Millisecond
	claudeUDSReplyTimeout = 120 * time.Millisecond
	t.Cleanup(func() {
		claudeUDSAuthProbeTimeout = origProbe
		claudeUDSReplyTimeout = origReply
	})

	t.Run("auth_error_frame_never_leaks_token", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "autherr.sock")
		secret := "SUPER_SECRET_UDS_TOKEN_987654321"
		keyPath := claudeUDSTestWriteKey(t, dir, 51, sockPath, secret, 0o600)

		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
			r := bufio.NewReader(c)
			_, _ = r.ReadString('\n')
			// Intentionally echo secret in server error to confirm client redacts it.
			_, _ = fmt.Fprintf(c, `{"type":"error","error":"rejected token %s"}`+"\n", secret)
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		res, err := ClaudeUDSSendUserMessage(ctx, sockPath, keyPath, "ping")
		if err == nil {
			t.Fatalf("expected auth error, got res=%+v", res)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked secret token: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected redacted marker in error, got %q", err.Error())
		}
	})

	t.Run("auth_immediate_eof_fails", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "autheof.sock")
		secret := "SUPER_SECRET_EOF_TOKEN_111"
		keyPath := claudeUDSTestWriteKey(t, dir, 52, sockPath, secret, 0o600)

		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
			r := bufio.NewReader(c)
			_, _ = r.ReadString('\n')
			// Close immediately without ack, matching Claude Code 2.1.348 bad-auth drop.
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := ClaudeUDSSendUserMessage(ctx, sockPath, keyPath, "ping")
		if err == nil {
			t.Fatalf("expected auth failure on immediate EOF")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked secret token: %q", err.Error())
		}
	})

	t.Run("rejects_insecure_permissions_and_symlinks", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "sec.sock")
		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {})

		for _, perm := range []os.FileMode{0o640, 0o644, 0o604} {
			kp := claudeUDSTestWriteKey(t, dir, int(perm), sockPath, "tok-insecure", perm)
			_, err := ClaudeUDSSendUserMessage(context.Background(), sockPath, kp, "hi")
			if err == nil {
				t.Fatalf("expected rejection for key perm %o", perm)
			}
			if strings.Contains(err.Error(), "tok-insecure") {
				t.Fatalf("error leaked token: %q", err.Error())
			}
		}

		realKey := filepath.Join(dir, "real.key")
		if err := os.WriteFile(realKey, []byte("tok-sym"), 0o600); err != nil {
			t.Fatalf("write real key: %v", err)
		}
		symKey := filepath.Join(dir, "link.key")
		if err := os.Symlink(realKey, symKey); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := ClaudeUDSSendUserMessage(context.Background(), sockPath, symKey, "hi")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection, got err=%v", err)
		}
	})

	t.Run("context_timeout_and_cancel", func(t *testing.T) {
		dir := claudeUDSTestShortDir(t)
		sockPath := filepath.Join(dir, "hang.sock")
		keyPath := claudeUDSTestWriteKey(t, dir, 55, sockPath, "tok-hang", 0o600)

		unblock := make(chan struct{})
		claudeUDSTestStartServer(t, sockPath, func(c net.Conn) {
			<-unblock
		})
		// Register after server so LIFO cleanup unblocks handlers before wg.Wait.
		t.Cleanup(func() { close(unblock) })

		// Timeout shorter than reply timeout must deterministically return DeadlineExceeded.
		ctxTO, cancelTO := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancelTO()
		_, err := ClaudeUDSSendUserMessage(ctxTO, sockPath, keyPath, "slow")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}

		// Explicit cancellation mid-wait must return context.Canceled.
		ctxCancel, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		_, err = ClaudeUDSSendUserMessage(ctxCancel, sockPath, keyPath, "cancel-me")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestClaudeDaemonRoster(t *testing.T) {
	tmpDir := claudeUDSTestShortDir(t)
	uid := 501
	daemonRoot := filepath.Join(tmpDir, fmt.Sprintf("cc-daemon-%d", uid))

	dirA := filepath.Join(daemonRoot, "a1b2c3d4")
	dirB := filepath.Join(daemonRoot, "deadbeef")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatalf("mkdir dirA: %v", err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatalf("mkdir dirB: %v", err)
	}

	ptySock := filepath.Join(dirA, "worker-1.pty.sock")
	claimSock := filepath.Join(dirA, "worker-1.claim.sock")
	claudeUDSTestStartServer(t, ptySock, func(c net.Conn) {})
	claudeUDSTestStartServer(t, claimSock, func(c net.Conn) {})

	// Map-shaped v5 roster with secret tokens that must be ignored.
	rosterA := map[string]any{
		"version":       5,
		"supervisorPid": 7000,
		"updatedAt":     1700000100000,
		"workers": map[string]any{
			"worker-1": map[string]any{
				"pid":              7001,
				"replPid":          7002,
				"ptySockPath":      ptySock,
				"claimSockPath":    claimSock,
				"cwd":              "/tmp/example/repo-a",
				"name":             "bg-alpha",
				"status":           "running",
				"sessionId":        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				"startedAtEpochMs": 1700000050000,
				"flagArgs":         []string{"--resume", "abc"},
				"rvAuth":           "DO_NOT_EXPOSE_RV_AUTH",
				"ptyAuth":          "DO_NOT_EXPOSE_PTY_AUTH",
				"ownershipToken":   "DO_NOT_EXPOSE_OWNER_TOKEN",
			},
		},
	}
	rawA, _ := json.Marshal(rosterA)
	if err := os.WriteFile(filepath.Join(dirA, "roster.json"), rawA, 0o600); err != nil {
		t.Fatalf("write rosterA: %v", err)
	}

	// Array-shaped v5 roster with dead worker and missing sockets.
	rosterB := map[string]any{
		"version":       5,
		"supervisorPid": 8000,
		"workers": []map[string]any{
			{
				"id":             "worker-2",
				"pid":            8001,
				"ptySockPath":    filepath.Join(dirB, "missing.pty.sock"),
				"claimSockPath":  filepath.Join(dirB, "missing.claim.sock"),
				"cwd":            "/tmp/example/repo-b",
				"name":           "bg-beta",
				"status":         "exited",
				"pendingRespawn": true,
				"createdAtMs":    1700000010000,
			},
		},
	}
	rawB, _ := json.Marshal(rosterB)
	if err := os.WriteFile(filepath.Join(dirB, "roster.json"), rawB, 0o600); err != nil {
		t.Fatalf("write rosterB: %v", err)
	}

	origAlive := claudeUDSPidAliveFn
	claudeUDSPidAliveFn = func(pid int) bool {
		return pid == 7000 || pid == 7001 || pid == 7002
	}
	t.Cleanup(func() { claudeUDSPidAliveFn = origAlive })

	workers, err := ReadClaudeDaemonRoster(tmpDir, uid)
	if err != nil {
		t.Fatalf("ReadClaudeDaemonRoster: %v", err)
	}
	if len(workers) != 2 {
		t.Fatalf("expected 2 workers, got %d: %+v", len(workers), workers)
	}

	// Live worker sorts first.
	w1 := workers[0]
	if w1.ID != "worker-1" || filepath.Base(w1.DaemonDir) != "a1b2c3d4" || w1.RosterVersion != 5 {
		t.Fatalf("unexpected worker 0: %+v", w1)
	}
	if !w1.Alive || !w1.SupervisorAlive || !w1.PtySockExists || !w1.ClaimSockExists {
		t.Fatalf("worker-1 expected alive+sockets, got %+v", w1)
	}
	if w1.ReplPID != 7002 || len(w1.FlagArgs) != 2 {
		t.Fatalf("worker-1 repl/flags mismatch: %+v", w1)
	}

	// Confirm serialized struct contains no secret token values.
	encoded, _ := json.Marshal(workers)
	if strings.Contains(string(encoded), "DO_NOT_EXPOSE") {
		t.Fatalf("daemon roster output leaked secret field: %s", string(encoded))
	}

	w2 := workers[1]
	if w2.ID != "worker-2" || w2.Alive || w2.SupervisorAlive || w2.PtySockExists || w2.ClaimSockExists || !w2.PendingRespawn {
		t.Fatalf("unexpected worker 1: %+v", w2)
	}
}
