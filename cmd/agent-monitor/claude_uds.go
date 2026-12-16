package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	claudeUDSMaxSessionFileBytes = 1 << 20
	claudeUDSMaxKeyBytes         = 4096
	claudeUDSMaxResponseBytes    = 64 << 10
	claudeUDSMaxResponseLines    = 32
	claudeDaemonMaxRosterBytes   = 4 << 20
	claudeUDSDefaultTimeout      = 5 * time.Second
)

var (
	claudeUDSPidAliveFn       = claudeUDSPidAlive
	claudeUDSAuthProbeTimeout = 25 * time.Millisecond
	claudeUDSReplyTimeout     = 250 * time.Millisecond
)

// ClaudeLiveSession represents a live Claude Code ~/.claude/sessions/<pid>.json record.
type ClaudeLiveSession struct {
	PID                 int      `json:"pid"`
	SessionID           string   `json:"sessionId"`
	Cwd                 string   `json:"cwd"`
	StartedAt           int64    `json:"startedAt,omitempty"`
	ProcStart           string   `json:"procStart,omitempty"`
	Version             string   `json:"version,omitempty"`
	PeerProtocol        int      `json:"peerProtocol,omitempty"`
	PeerFeatures        []string `json:"peerFeatures,omitempty"`
	Kind                string   `json:"kind,omitempty"`
	Entrypoint          string   `json:"entrypoint,omitempty"`
	PIDDomain           string   `json:"pidDomain,omitempty"`
	Tmux                string   `json:"tmux,omitempty"`
	MessagingSocketPath string   `json:"messagingSocketPath,omitempty"`
	Name                string   `json:"name,omitempty"`
	NameSince           int64    `json:"nameSince,omitempty"`
	NameSource          string   `json:"nameSource,omitempty"`
	UpdatedAt           int64    `json:"updatedAt,omitempty"`
	Status              string   `json:"status,omitempty"`
	StatusUpdatedAt     int64    `json:"statusUpdatedAt,omitempty"`
	BridgeSessionID     string   `json:"bridgeSessionId,omitempty"`

	FilePath       string `json:"filePath,omitempty"`
	KeyPath        string `json:"keyPath,omitempty"`
	Alive          bool   `json:"alive"`
	SocketExists   bool   `json:"socketExists"`
	MessagingReady bool   `json:"messagingReady"`
}

// ClaudeUDSResult reports the outcome of a UDS message or control send.
type ClaudeUDSResult struct {
	SocketPath string   `json:"socketPath"`
	Kind       string   `json:"kind"`
	Action     string   `json:"action,omitempty"`
	Accepted   bool     `json:"accepted"`
	AuthAck    string   `json:"authAck,omitempty"`
	Response   string   `json:"response,omitempty"`
	RawFrames  []string `json:"rawFrames,omitempty"`
}

// ClaudeDaemonWorker describes one worker from <tmpDir>/cc-daemon-<uid>/*/roster.json.
type ClaudeDaemonWorker struct {
	ID                  string   `json:"id"`
	SessionID           string   `json:"sessionId,omitempty"`
	PID                 int      `json:"pid,omitempty"`
	ReplPID             int      `json:"replPid,omitempty"`
	SupervisorPID       int      `json:"supervisorPid,omitempty"`
	Cwd                 string   `json:"cwd,omitempty"`
	Name                string   `json:"name,omitempty"`
	Status              string   `json:"status,omitempty"`
	Version             string   `json:"version,omitempty"`
	ProcStart           string   `json:"procStart,omitempty"`
	ReplProcStart       string   `json:"replProcStart,omitempty"`
	StartedAt           int64    `json:"startedAt,omitempty"`
	UpdatedAt           int64    `json:"updatedAt,omitempty"`
	PtySockPath         string   `json:"ptySockPath,omitempty"`
	ClaimSockPath       string   `json:"claimSockPath,omitempty"`
	MessagingSocketPath string   `json:"messagingSocketPath,omitempty"`
	RendezvousSock      string   `json:"rendezvousSock,omitempty"`
	PendingRespawn      bool     `json:"pendingRespawn,omitempty"`
	FlagArgs            []string `json:"flagArgs,omitempty"`

	DaemonDir           string `json:"daemonDir"`
	RosterPath          string `json:"rosterPath"`
	RosterVersion       int    `json:"rosterVersion,omitempty"`
	Alive               bool   `json:"alive"`
	SupervisorAlive     bool   `json:"supervisorAlive"`
	PtySockExists       bool   `json:"ptySockExists"`
	ClaimSockExists     bool   `json:"claimSockExists"`
	MessagingSockExists bool   `json:"messagingSockExists"`
}

type claudeUDSAuthFrame struct {
	Type  string `json:"type"`
	Token string `json:"token"`
}

type claudeUDSUserMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type claudeUDSUserFrame struct {
	Type    string               `json:"type"`
	Message claudeUDSUserMessage `json:"message"`
}

type claudeUDSControlFrame struct {
	Type   string `json:"type"`
	Action string `json:"action"`
}

func claudeUDSPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func claudeUDSDefaultSessionsDir() string {
	if env := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); env != "" {
		return filepath.Join(env, "sessions")
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Join(h, ".claude", "sessions")
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return filepath.Join(h, ".claude", "sessions")
	}
	return filepath.Join(".claude", "sessions")
}

func claudeUDSIsSocket(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSocket != 0
}

// claudeUDSValidateKeyFile checks regular file, non-symlink, 0600-compatible mode, and owner.
func claudeUDSValidateKeyFile(keyPath string) error {
	p := strings.TrimSpace(keyPath)
	if p == "" {
		return errors.New("claude uds key path is empty")
	}
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("claude uds key stat failed: %w", err)
	}
	return claudeUDSCheckKeyFileInfo(info)
}

func claudeUDSCheckKeyFileInfo(info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("claude uds key file must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return errors.New("claude uds key file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("claude uds key file permissions too open (%#o)", info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("claude uds key file owner uid %d does not match euid %d", st.Uid, os.Geteuid())
		}
	}
	if info.Size() <= 0 || info.Size() > claudeUDSMaxKeyBytes {
		return fmt.Errorf("claude uds key file size invalid (%d bytes)", info.Size())
	}
	return nil
}

// claudeUDSReadKeyToken opens keyPath with O_NOFOLLOW and re-validates stat on the open fd.
func claudeUDSReadKeyToken(keyPath string) (string, error) {
	if err := claudeUDSValidateKeyFile(keyPath); err != nil {
		return "", err
	}
	f, err := os.OpenFile(keyPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("claude uds key open failed: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("claude uds key fstat failed: %w", err)
	}
	if err := claudeUDSCheckKeyFileInfo(info); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(f, claudeUDSMaxKeyBytes+1))
	defer claudeUDSZeroBytes(raw)
	if err != nil {
		return "", fmt.Errorf("claude uds key read failed: %w", err)
	}
	if len(raw) > claudeUDSMaxKeyBytes {
		return "", errors.New("claude uds key file exceeds max size")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("claude uds key file is empty")
	}
	return token, nil
}

func claudeUDSZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func claudeUDSRedactToken(msg, token string) string {
	if token == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, token, "[REDACTED]")
}

func claudeUDSSocketKeyName(pid int, sockPath string) string {
	sum := sha256.Sum256([]byte(sockPath))
	return fmt.Sprintf("%d.%s.key", pid, hex.EncodeToString(sum[:]))
}

// findClaudeSessionKeyPath resolves <pid>.<sha256(sockPath)>.key with mode 0600 and owner checks.
func findClaudeSessionKeyPath(sessionsDir string, pid int, sockPath string) string {
	dir := strings.TrimSpace(sessionsDir)
	if dir == "" || pid <= 0 {
		return ""
	}
	sock := strings.TrimSpace(sockPath)
	if sock != "" {
		candidates := []string{sock}
		if cleaned := filepath.Clean(sock); cleaned != sock {
			candidates = append(candidates, cleaned)
		}
		if resolved, err := filepath.EvalSymlinks(sock); err == nil && resolved != "" && resolved != sock {
			candidates = append(candidates, resolved)
		}
		for _, c := range candidates {
			kp := filepath.Join(dir, claudeUDSSocketKeyName(pid, c))
			if claudeUDSValidateKeyFile(kp) == nil {
				return kp
			}
		}
	}

	// Fallback: accept a unique valid <pid>.*.key match in sessionsDir.
	pattern := filepath.Join(dir, fmt.Sprintf("%d.*.key", pid))
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	var valid []string
	for _, m := range matches {
		if claudeUDSValidateKeyFile(m) == nil {
			valid = append(valid, m)
		}
	}
	if len(valid) == 1 {
		return valid[0]
	}
	return ""
}

// ReadClaudeLiveSessions reads live ~/.claude/sessions/<pid>.json records and checks sockets and keys.
func ReadClaudeLiveSessions(sessionsDir string) ([]ClaudeLiveSession, error) {
	dir := strings.TrimSpace(sessionsDir)
	if dir == "" {
		dir = claudeUDSDefaultSessionsDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ClaudeLiveSession{}, nil
		}
		return nil, err
	}

	out := make([]ClaudeLiveSession, 0, len(entries))
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		fp := filepath.Join(dir, name)
		info, err := os.Lstat(fp)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > claudeUDSMaxSessionFileBytes {
			continue
		}
		raw, err := os.ReadFile(fp)
		if err != nil {
			continue
		}
		var rec ClaudeLiveSession
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		rec.SessionID = strings.TrimSpace(rec.SessionID)
		if rec.PID <= 0 || rec.SessionID == "" {
			continue
		}
		if !claudeUDSPidAliveFn(rec.PID) {
			continue
		}
		rec.Alive = true
		rec.FilePath = fp
		rec.MessagingSocketPath = strings.TrimSpace(rec.MessagingSocketPath)
		rec.SocketExists = claudeUDSIsSocket(rec.MessagingSocketPath)
		if rec.MessagingSocketPath != "" {
			rec.KeyPath = findClaudeSessionKeyPath(dir, rec.PID, rec.MessagingSocketPath)
		}
		rec.MessagingReady = rec.Alive && rec.SocketExists && rec.KeyPath != ""
		out = append(out, rec)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ti := claudeUDSMaxInt64(out[i].UpdatedAt, out[i].StatusUpdatedAt, out[i].StartedAt)
		tj := claudeUDSMaxInt64(out[j].UpdatedAt, out[j].StatusUpdatedAt, out[j].StartedAt)
		if ti != tj {
			return ti > tj
		}
		return out[i].PID < out[j].PID
	})
	return out, nil
}

// FindClaudeLiveSessionByID finds the live Claude session matching sessionID (with or without claude: prefix).
func FindClaudeLiveSessionByID(sessionsDir, sessionID string) (*ClaudeLiveSession, bool) {
	want := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sessionID), "claude:"))
	if want == "" {
		return nil, false
	}
	sessions, err := ReadClaudeLiveSessions(sessionsDir)
	if err != nil {
		return nil, false
	}
	var best *ClaudeLiveSession
	for i := range sessions {
		if sessions[i].SessionID != want {
			continue
		}
		cand := sessions[i]
		if best == nil || (cand.MessagingReady && !best.MessagingReady) {
			cp := cand
			best = &cp
		}
	}
	return best, best != nil
}

// FindClaudeLiveSessionByTmux finds the live Claude session matching an exact target, pane ID, or tmux session name.
func FindClaudeLiveSessionByTmux(sessionsDir, tmuxTarget string) (*ClaudeLiveSession, bool) {
	want := strings.TrimSpace(tmuxTarget)
	if want == "" {
		return nil, false
	}
	sessions, err := ReadClaudeLiveSessions(sessionsDir)
	if err != nil {
		return nil, false
	}

	var best *ClaudeLiveSession
	bestRank := 0
	for i := range sessions {
		rank := claudeUDSTmuxMatchRank(sessions[i].Tmux, want)
		if rank == 0 {
			continue
		}
		if best == nil || rank > bestRank || (rank == bestRank && sessions[i].MessagingReady && !best.MessagingReady) {
			cp := sessions[i]
			best = &cp
			bestRank = rank
		}
	}
	return best, best != nil
}

func claudeUDSTmuxMatchRank(rawTmux, want string) int {
	raw := strings.TrimSpace(rawTmux)
	if raw == "" || want == "" {
		return 0
	}
	if raw == want {
		return 4
	}
	sess, pane := claudeUDSSplitTmux(raw)
	if pane != "" && want == pane {
		return 3
	}
	if sess != "" && pane != "" && (want == sess+":"+pane || want == sess+"."+pane) {
		return 3
	}
	if sess != "" && want == sess {
		return 2
	}
	return 0
}

func claudeUDSSplitTmux(raw string) (sess, pane string) {
	if s, rest, ok := strings.Cut(raw, ":"); ok {
		sess = strings.TrimSpace(s)
		if idx := strings.LastIndex(rest, "%"); idx >= 0 {
			pane = strings.TrimSpace(rest[idx:])
		}
		return sess, pane
	}
	if strings.HasPrefix(raw, "%") {
		return "", raw
	}
	return raw, ""
}

// ClaudeUDSSendUserMessage authenticates and injects a user message over a Claude Code messaging Unix socket.
func ClaudeUDSSendUserMessage(ctx context.Context, socketPath, keyPath, content string) (*ClaudeUDSResult, error) {
	if strings.TrimSpace(content) == "" {
		return nil, errors.New("claude uds user message content is empty")
	}
	payload, err := json.Marshal(claudeUDSUserFrame{
		Type: "user",
		Message: claudeUDSUserMessage{
			Role:    "user",
			Content: content,
		},
	})
	if err != nil {
		return nil, err
	}
	return claudeUDSSend(ctx, socketPath, keyPath, "user", "", payload)
}

// ClaudeUDSSendControl authenticates and sends a control action over a Claude Code messaging Unix socket.
func ClaudeUDSSendControl(ctx context.Context, socketPath, keyPath, action string) (*ClaudeUDSResult, error) {
	act := strings.TrimSpace(action)
	if act == "" {
		return nil, errors.New("claude uds control action is empty")
	}
	payload, err := json.Marshal(claudeUDSControlFrame{
		Type:   "control",
		Action: act,
	})
	if err != nil {
		return nil, err
	}
	return claudeUDSSend(ctx, socketPath, keyPath, "control", act, payload)
}

func claudeUDSSend(ctx context.Context, socketPath, keyPath, kind, action string, payload []byte) (*ClaudeUDSResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sock := strings.TrimSpace(socketPath)
	if !claudeUDSIsSocket(sock) {
		return nil, fmt.Errorf("claude uds socket unavailable: %s", sock)
	}

	token, err := claudeUDSReadKeyToken(keyPath)
	if err != nil {
		return nil, err
	}

	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		ctx, cancel = context.WithTimeout(ctx, claudeUDSDefaultTimeout)
		defer cancel()
	}
	deadline, _ := ctx.Deadline()

	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, fmt.Errorf("claude uds dial failed: %w", err)
	}
	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-watcherDone
		_ = conn.Close()
	}()

	authBytes, err := json.Marshal(claudeUDSAuthFrame{Type: "auth", Token: token})
	if err != nil {
		return nil, errors.New("claude uds auth frame marshal failed")
	}
	authBytes = append(authBytes, '\n')
	defer claudeUDSZeroBytes(authBytes)

	if err := conn.SetWriteDeadline(deadline); err != nil {
		return nil, fmt.Errorf("claude uds write deadline failed: %w", err)
	}
	if _, err := conn.Write(authBytes); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("claude uds auth write failed: %s", claudeUDSRedactToken(err.Error(), token))
	}

	res := &ClaudeUDSResult{
		SocketPath: sock,
		Kind:       kind,
		Action:     action,
	}
	reader := bufio.NewReaderSize(io.LimitReader(conn, claudeUDSMaxResponseBytes), 4096)

	// Probe briefly for an immediate auth ack or rejection before sending line 2.
	probeDeadline := time.Now().Add(claudeUDSAuthProbeTimeout)
	if !deadline.IsZero() && deadline.Before(probeDeadline) {
		probeDeadline = deadline
	}
	_ = conn.SetReadDeadline(probeDeadline)
	authLine, readErr := claudeUDSReadLine(reader)
	if authLine != "" {
		clean := claudeUDSRedactToken(authLine, token)
		res.AuthAck = clean
		res.RawFrames = append(res.RawFrames, clean)
		if isErr, msg := claudeUDSParseServerFrame(clean, token); isErr {
			return nil, fmt.Errorf("claude uds auth failed: %s", msg)
		}
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil, context.DeadlineExceeded
		}
		if errors.Is(readErr, io.EOF) {
			return nil, errors.New("claude uds auth failed: server closed connection")
		}
		if !claudeUDSIsTimeoutErr(readErr) {
			return nil, fmt.Errorf("claude uds auth read failed: %s", claudeUDSRedactToken(readErr.Error(), token))
		}
	}

	line2 := make([]byte, len(payload)+1)
	copy(line2, payload)
	line2[len(payload)] = '\n'
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return nil, fmt.Errorf("claude uds write deadline failed: %w", err)
	}
	if _, err := conn.Write(line2); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("claude uds %s write failed: %s", kind, claudeUDSRedactToken(err.Error(), token))
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}

	replyDeadline := time.Now().Add(claudeUDSReplyTimeout)
	if !deadline.IsZero() && deadline.Before(replyDeadline) {
		replyDeadline = deadline
	}
	_ = conn.SetReadDeadline(replyDeadline)

	for i := 0; i < claudeUDSMaxResponseLines; i++ {
		line, rerr := claudeUDSReadLine(reader)
		if line != "" {
			clean := claudeUDSRedactToken(line, token)
			res.RawFrames = append(res.RawFrames, clean)
			res.Response = clean
			if isErr, msg := claudeUDSParseServerFrame(clean, token); isErr {
				return nil, fmt.Errorf("claude uds %s rejected: %s", kind, msg)
			}
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				return nil, context.DeadlineExceeded
			}
			if errors.Is(rerr, io.EOF) || claudeUDSIsTimeoutErr(rerr) {
				break
			}
			if len(res.RawFrames) > 0 {
				break
			}
			return nil, fmt.Errorf("claude uds %s read failed: %s", kind, claudeUDSRedactToken(rerr.Error(), token))
		}
	}

	res.Accepted = true
	return res, nil
}

func claudeUDSReadLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	trimmed := strings.TrimSpace(line)
	if err != nil && errors.Is(err, io.EOF) && trimmed != "" {
		return trimmed, io.EOF
	}
	return trimmed, err
}

func claudeUDSIsTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func claudeUDSParseServerFrame(line, token string) (isErr bool, msg string) {
	var obj map[string]any
	if json.Unmarshal([]byte(line), &obj) != nil {
		return false, ""
	}
	typ := strings.ToLower(strings.TrimSpace(claudeUDSString(obj["type"])))
	status := strings.ToLower(strings.TrimSpace(claudeUDSString(obj["status"])))
	okVal, hasOK := obj["ok"].(bool)

	errText := claudeUDSExtractErrorText(obj)
	if typ == "error" || typ == "auth_error" || status == "error" || status == "rejected" || (hasOK && !okVal) || errText != "" {
		if errText == "" {
			errText = claudeUDSFirstNonEmpty(claudeUDSString(obj["reason"]), claudeUDSString(obj["message"]), typ, status, "request rejected")
		}
		return true, claudeUDSRedactToken(errText, token)
	}
	return false, ""
}

func claudeUDSExtractErrorText(obj map[string]any) string {
	switch v := obj["error"].(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		return claudeUDSFirstNonEmpty(claudeUDSString(v["message"]), claudeUDSString(v["code"]), claudeUDSString(v["type"]))
	}
	return ""
}

// ReadClaudeDaemonRoster scans <tmpDir>/cc-daemon-<uid>/*/roster.json (v5) and validates sockets and PIDs.
func ReadClaudeDaemonRoster(tmpDir string, uid int) ([]ClaudeDaemonWorker, error) {
	if uid < 0 {
		uid = os.Getuid()
	}
	roots := claudeDaemonTmpDirs(tmpDir)
	prefix := fmt.Sprintf("cc-daemon-%d", uid)

	var workers []ClaudeDaemonWorker
	seen := map[string]bool{}
	for _, root := range roots {
		daemonRoot := filepath.Join(root, prefix)
		info, err := os.Lstat(daemonRoot)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		subdirs, err := os.ReadDir(daemonRoot)
		if err != nil {
			continue
		}
		for _, sub := range subdirs {
			if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
				continue
			}
			subPath := filepath.Join(daemonRoot, sub.Name())
			subInfo, err := os.Lstat(subPath)
			if err != nil || !subInfo.IsDir() || subInfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			rosterPath := filepath.Join(subPath, "roster.json")
			if seen[rosterPath] {
				continue
			}
			seen[rosterPath] = true
			parsed, err := claudeDaemonReadRosterFile(subPath, rosterPath)
			if err != nil {
				continue
			}
			workers = append(workers, parsed...)
		}
	}

	sort.SliceStable(workers, func(i, j int) bool {
		ti := claudeUDSMaxInt64(workers[i].UpdatedAt, workers[i].StartedAt)
		tj := claudeUDSMaxInt64(workers[j].UpdatedAt, workers[j].StartedAt)
		if ti != tj {
			return ti > tj
		}
		if workers[i].ID != workers[j].ID {
			return workers[i].ID < workers[j].ID
		}
		return workers[i].PID < workers[j].PID
	})
	return workers, nil
}

func claudeDaemonTmpDirs(tmpDir string) []string {
	t := strings.TrimSpace(tmpDir)
	if t != "" {
		return []string{filepath.Clean(t)}
	}
	sysTmp := filepath.Clean(os.TempDir())
	if sysTmp == "/tmp" {
		return []string{"/tmp"}
	}
	return []string{sysTmp, "/tmp"}
}

type claudeDaemonRosterFile struct {
	Version       int             `json:"version"`
	SchemaVersion int             `json:"schemaVersion"`
	V             int             `json:"v"`
	SupervisorPID int             `json:"supervisorPid"`
	UpdatedAt     json.RawMessage `json:"updatedAt"`
	Workers       json.RawMessage `json:"workers"`
	Jobs          json.RawMessage `json:"jobs"`
	Entries       json.RawMessage `json:"entries"`
}

// claudeDaemonRawWorker omits secret fields (rvAuth, ptyAuth, ownershipToken).
type claudeDaemonRawWorker struct {
	ID                  string          `json:"id"`
	WorkerID            string          `json:"workerId"`
	JobID               string          `json:"jobId"`
	SessionID           string          `json:"sessionId"`
	PID                 int             `json:"pid"`
	ReplPID             int             `json:"replPid"`
	SupervisorPID       int             `json:"supervisorPid"`
	Cwd                 string          `json:"cwd"`
	Name                string          `json:"name"`
	Status              string          `json:"status"`
	Version             string          `json:"version"`
	CLIVersion          string          `json:"cliVersion"`
	ProcStart           string          `json:"procStart"`
	ReplProcStart       string          `json:"replProcStart"`
	StartedAt           json.RawMessage `json:"startedAt"`
	StartedAtEpochMs    json.RawMessage `json:"startedAtEpochMs"`
	CreatedAtMs         json.RawMessage `json:"createdAtMs"`
	CreatedAt           json.RawMessage `json:"createdAt"`
	UpdatedAt           json.RawMessage `json:"updatedAt"`
	PtySockPath         string          `json:"ptySockPath"`
	PtySock             string          `json:"ptySock"`
	ClaimSockPath       string          `json:"claimSockPath"`
	ClaimSock           string          `json:"claimSock"`
	MessagingSocketPath string          `json:"messagingSocketPath"`
	RendezvousSock      string          `json:"rendezvousSock"`
	PendingRespawn      bool            `json:"pendingRespawn"`
	FlagArgs            []string        `json:"flagArgs"`
}

func claudeDaemonReadRosterFile(daemonDir, rosterPath string) ([]ClaudeDaemonWorker, error) {
	info, err := os.Lstat(rosterPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > claudeDaemonMaxRosterBytes {
		return nil, errors.New("invalid roster file")
	}
	raw, err := os.ReadFile(rosterPath)
	if err != nil {
		return nil, err
	}
	var rf claudeDaemonRosterFile
	if err := json.Unmarshal(raw, &rf); err != nil {
		return nil, err
	}
	version := rf.Version
	if version == 0 {
		version = rf.SchemaVersion
	}
	if version == 0 {
		version = rf.V
	}
	rosterUpdated := claudeUDSParseTimeMs(rf.UpdatedAt)

	rawEntries := rf.Workers
	if len(bytes.TrimSpace(rawEntries)) == 0 || bytes.Equal(bytes.TrimSpace(rawEntries), []byte("null")) {
		rawEntries = rf.Jobs
	}
	if len(bytes.TrimSpace(rawEntries)) == 0 || bytes.Equal(bytes.TrimSpace(rawEntries), []byte("null")) {
		rawEntries = rf.Entries
	}
	items := claudeDaemonDecodeWorkers(rawEntries)

	out := make([]ClaudeDaemonWorker, 0, len(items))
	for _, pair := range items {
		rw := pair.worker
		id := claudeUDSFirstNonEmpty(rw.ID, rw.WorkerID, rw.JobID, pair.key, rw.SessionID)
		supPID := rw.SupervisorPID
		if supPID <= 0 {
			supPID = rf.SupervisorPID
		}
		ptySock := claudeUDSFirstNonEmpty(rw.PtySockPath, rw.PtySock)
		if ptySock == "" && id != "" {
			cand := filepath.Join(daemonDir, id+".pty.sock")
			if claudeUDSIsSocket(cand) {
				ptySock = cand
			}
		}
		claimSock := claudeUDSFirstNonEmpty(rw.ClaimSockPath, rw.ClaimSock)
		if claimSock == "" && id != "" {
			cand := filepath.Join(daemonDir, id+".claim.sock")
			if claudeUDSIsSocket(cand) {
				claimSock = cand
			}
		}
		msgSock := strings.TrimSpace(rw.MessagingSocketPath)
		startedAt := claudeUDSMaxInt64(
			claudeUDSParseTimeMs(rw.StartedAtEpochMs),
			claudeUDSParseTimeMs(rw.StartedAt),
			claudeUDSParseTimeMs(rw.CreatedAtMs),
			claudeUDSParseTimeMs(rw.CreatedAt),
		)
		updatedAt := claudeUDSMaxInt64(claudeUDSParseTimeMs(rw.UpdatedAt), rosterUpdated)

		alive := (rw.PID > 0 && claudeUDSPidAliveFn(rw.PID)) || (rw.ReplPID > 0 && claudeUDSPidAliveFn(rw.ReplPID))
		supAlive := supPID > 0 && claudeUDSPidAliveFn(supPID)

		out = append(out, ClaudeDaemonWorker{
			ID:                  id,
			SessionID:           strings.TrimSpace(rw.SessionID),
			PID:                 rw.PID,
			ReplPID:             rw.ReplPID,
			SupervisorPID:       supPID,
			Cwd:                 strings.TrimSpace(rw.Cwd),
			Name:                strings.TrimSpace(rw.Name),
			Status:              strings.TrimSpace(rw.Status),
			Version:             claudeUDSFirstNonEmpty(rw.Version, rw.CLIVersion),
			ProcStart:           strings.TrimSpace(rw.ProcStart),
			ReplProcStart:       strings.TrimSpace(rw.ReplProcStart),
			StartedAt:           startedAt,
			UpdatedAt:           updatedAt,
			PtySockPath:         ptySock,
			ClaimSockPath:       claimSock,
			MessagingSocketPath: msgSock,
			RendezvousSock:      strings.TrimSpace(rw.RendezvousSock),
			PendingRespawn:      rw.PendingRespawn,
			FlagArgs:            rw.FlagArgs,
			DaemonDir:           daemonDir,
			RosterPath:          rosterPath,
			RosterVersion:       version,
			Alive:               alive,
			SupervisorAlive:     supAlive,
			PtySockExists:       claudeUDSIsSocket(ptySock),
			ClaimSockExists:     claudeUDSIsSocket(claimSock),
			MessagingSockExists: claudeUDSIsSocket(msgSock),
		})
	}
	return out, nil
}

type claudeDaemonKeyedWorker struct {
	key    string
	worker claudeDaemonRawWorker
}

func claudeDaemonDecodeWorkers(raw json.RawMessage) []claudeDaemonKeyedWorker {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var list []claudeDaemonRawWorker
		if json.Unmarshal(trimmed, &list) != nil {
			return nil
		}
		out := make([]claudeDaemonKeyedWorker, 0, len(list))
		for _, w := range list {
			out = append(out, claudeDaemonKeyedWorker{worker: w})
		}
		return out
	}
	if trimmed[0] == '{' {
		var m map[string]claudeDaemonRawWorker
		if json.Unmarshal(trimmed, &m) != nil {
			return nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]claudeDaemonKeyedWorker, 0, len(keys))
		for _, k := range keys {
			out = append(out, claudeDaemonKeyedWorker{key: k, worker: m[k]})
		}
		return out
	}
	return nil
}

func claudeUDSParseTimeMs(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n < 1e12 {
			return n * 1000
		}
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
		n := int64(f)
		if n < 1e12 {
			return n * 1000
		}
		return n
	}
	var ts string
	if json.Unmarshal(raw, &ts) == nil && ts != "" {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UnixMilli()
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func claudeUDSString(v any) string {
	s, _ := v.(string)
	return s
}

func claudeUDSFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func claudeUDSMaxInt64(vals ...int64) int64 {
	var best int64
	for _, v := range vals {
		if v > best {
			best = v
		}
	}
	return best
}
