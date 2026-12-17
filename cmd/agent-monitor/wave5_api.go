package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Wave 5 integration layer: Claude UDS/Cowork, Codex hooks/bridge, Cursor daemon/persist, and P1 controls.

// ── Configurable path and test seams ──

var (
	wave5PathMu              sync.RWMutex
	wave5ClaudeSessionsDir   string
	wave5ClaudeAppSupportDir string
	wave5ClaudeTmpDir        string
	wave5CodexHooksPath      string
	wave5CodexBridgeDir      string
	wave5CursorPersistDir    string
	wave5CodexWakeFn         = CodexWakeDesktopThread
	wave5ListPersistTmuxFn   = listCursorPersistTmux
)

func getWave5ClaudeSessionsDir() string {
	wave5PathMu.RLock()
	d := wave5ClaudeSessionsDir
	wave5PathMu.RUnlock()
	if d != "" {
		return d
	}
	return claudeUDSDefaultSessionsDir()
}

func getWave5ClaudeAppSupportDir() string {
	wave5PathMu.RLock()
	d := wave5ClaudeAppSupportDir
	wave5PathMu.RUnlock()
	if d != "" {
		return d
	}
	return claudeCoworkDefaultAppSupportDir()
}

func getWave5ClaudeTmpDir() string {
	wave5PathMu.RLock()
	d := wave5ClaudeTmpDir
	wave5PathMu.RUnlock()
	if d != "" {
		return d
	}
	return os.TempDir()
}

func getWave5CodexHooksPath() string {
	wave5PathMu.RLock()
	p := wave5CodexHooksPath
	wave5PathMu.RUnlock()
	return p
}

func getWave5CodexBridgeDir() string {
	wave5PathMu.RLock()
	d := wave5CodexBridgeDir
	wave5PathMu.RUnlock()
	if d != "" {
		return d
	}
	return codexBridgeDir()
}

func getWave5CursorPersistDir() string {
	wave5PathMu.RLock()
	d := wave5CursorPersistDir
	wave5PathMu.RUnlock()
	if d != "" {
		return d
	}
	return filepath.Join("/tmp", fmt.Sprintf("cursor-agent-persist-%d", os.Getuid()))
}

// ── Non-blocking caches for fast /api/health, /api/needs-you, and /api/v3/threads (<30ms) ──

var claudeLiveCache = struct {
	mu         sync.Mutex
	sessions   []ClaudeLiveSession
	byID       map[string]ClaudeLiveSession
	byTmux     map[string]ClaudeLiveSession
	updatedAt  time.Time
	refreshing bool
}{}

const wave5CacheTTL = 3 * time.Second

func claudeLiveSnapshotCached() []ClaudeLiveSession {
	claudeLiveCache.mu.Lock()
	stale := time.Since(claudeLiveCache.updatedAt) > wave5CacheTTL
	if stale && !claudeLiveCache.refreshing {
		claudeLiveCache.refreshing = true
		go refreshClaudeLiveCache()
	}
	out := append([]ClaudeLiveSession(nil), claudeLiveCache.sessions...)
	claudeLiveCache.mu.Unlock()
	return out
}

func refreshClaudeLiveCache() {
	list, _ := ReadClaudeLiveSessions(getWave5ClaudeSessionsDir())
	byID := make(map[string]ClaudeLiveSession, len(list))
	byTmux := make(map[string]ClaudeLiveSession, len(list))
	for _, s := range list {
		if s.SessionID != "" {
			if cur, ok := byID[s.SessionID]; !ok || (s.MessagingReady && !cur.MessagingReady) || s.StartedAt > cur.StartedAt {
				byID[s.SessionID] = s
			}
		}
		if s.Tmux != "" {
			byTmux[s.Tmux] = s
			if _, pane := claudeUDSSplitTmux(s.Tmux); pane != "" {
				byTmux[pane] = s
			}
		}
	}
	claudeLiveCache.mu.Lock()
	claudeLiveCache.sessions = list
	claudeLiveCache.byID = byID
	claudeLiveCache.byTmux = byTmux
	claudeLiveCache.updatedAt = time.Now()
	claudeLiveCache.refreshing = false
	claudeLiveCache.mu.Unlock()
}

func lookupClaudeLiveCached(rawID, tmuxTarget string) (ClaudeLiveSession, bool) {
	claudeLiveCache.mu.Lock()
	stale := time.Since(claudeLiveCache.updatedAt) > wave5CacheTTL
	if stale && !claudeLiveCache.refreshing {
		claudeLiveCache.refreshing = true
		go refreshClaudeLiveCache()
	}
	if rawID != "" {
		if s, ok := claudeLiveCache.byID[rawID]; ok {
			claudeLiveCache.mu.Unlock()
			return s, true
		}
	}
	if tmuxTarget != "" {
		if s, ok := claudeLiveCache.byTmux[tmuxTarget]; ok {
			claudeLiveCache.mu.Unlock()
			return s, true
		}
	}
	claudeLiveCache.mu.Unlock()
	return ClaudeLiveSession{}, false
}

// tryClaudeUDSSend delivers agent-to-agent peer messages over Claude Code UDS.
func tryClaudeUDSSend(ctx context.Context, sessionID, tmuxTarget, text string) (bool, *ClaudeUDSResult, error) {
	dir := getWave5ClaudeSessionsDir()
	_, rawID := splitAgentID(sessionID)
	if rawID == "" {
		rawID = strings.TrimSpace(sessionID)
	}
	var live *ClaudeLiveSession
	if rawID != "" {
		if s, ok := FindClaudeLiveSessionByID(dir, rawID); ok && s != nil && s.MessagingReady {
			live = s
		}
	}
	if live == nil && strings.TrimSpace(tmuxTarget) != "" {
		if s, ok := FindClaudeLiveSessionByTmux(dir, tmuxTarget); ok && s != nil && s.MessagingReady {
			// Never redirect an explicit session ID to a different Claude session on a reused pane.
			if rawID == "" || s.SessionID == rawID {
				live = s
			}
		}
	}
	if live == nil || live.MessagingSocketPath == "" || live.KeyPath == "" {
		return false, nil, nil
	}
	if rawID == "" && live.SessionID != "" {
		targetID := sid(ToolClaude, live.SessionID)
		if _, err := wave5CheckSendAllowed(targetID); err != nil {
			return false, nil, err
		}
		if sessionWaitsForPermission(targetID) {
			return false, nil, errors.New("session is waiting for permission")
		}
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
	}
	res, err := ClaudeUDSSendUserMessage(ctx, live.MessagingSocketPath, live.KeyPath, text)
	if err != nil || res == nil || !res.Accepted {
		return false, res, err
	}
	return true, res, nil
}

var claudeCoworkCache = struct {
	mu         sync.Mutex
	sessions   []ClaudeCoworkSession
	extras     *ClaudeCodeTabExtras
	updatedAt  time.Time
	refreshing bool
}{}

func claudeCoworkSnapshotCached() ([]ClaudeCoworkSession, *ClaudeCodeTabExtras) {
	claudeCoworkCache.mu.Lock()
	stale := time.Since(claudeCoworkCache.updatedAt) > 10*time.Second
	if stale && !claudeCoworkCache.refreshing {
		claudeCoworkCache.refreshing = true
		go refreshClaudeCoworkCache()
	}
	sess := append([]ClaudeCoworkSession(nil), claudeCoworkCache.sessions...)
	ex := claudeCoworkCache.extras
	claudeCoworkCache.mu.Unlock()
	return sess, ex
}

func refreshClaudeCoworkCache() {
	dir := getWave5ClaudeAppSupportDir()
	sess, _ := ScanClaudeCoworkSessions(dir)
	ex, _ := ScanClaudeCodeTabExtras(dir)
	claudeCoworkCache.mu.Lock()
	claudeCoworkCache.sessions = sess
	claudeCoworkCache.extras = ex
	claudeCoworkCache.updatedAt = time.Now()
	claudeCoworkCache.refreshing = false
	claudeCoworkCache.mu.Unlock()
}

// ── Track 2: Singleton CodexHookManager & cached CodexBridge status ──

var (
	wave5CodexMu           sync.Mutex
	wave5CodexHookMgr      *CodexHookManager
	wave5CodexShutdownOnce sync.Once
)

func getCodexHookMgr() *CodexHookManager {
	wave5CodexMu.Lock()
	defer wave5CodexMu.Unlock()
	if wave5CodexHookMgr == nil {
		wave5CodexHookMgr = NewCodexHookManager(CodexHookManagerConfig{
			OnChange: func() {
				publishV3("needs-you", "", nil)
			},
		})
		wave5CodexShutdownOnce.Do(func() {
			onShutdown(func() {
				wave5CodexMu.Lock()
				m := wave5CodexHookMgr
				wave5CodexMu.Unlock()
				if m != nil {
					m.Shutdown()
				}
			})
		})
	}
	return wave5CodexHookMgr
}

func setCodexHookMgrForTest(m *CodexHookManager) func() {
	wave5CodexMu.Lock()
	prev := wave5CodexHookMgr
	wave5CodexHookMgr = m
	wave5CodexMu.Unlock()
	return func() {
		wave5CodexMu.Lock()
		wave5CodexHookMgr = prev
		wave5CodexMu.Unlock()
	}
}

type codexBridgeEntry struct {
	Meta   CodexBridgeMetadata `json:"meta"`
	Status *CodexBridgeStatus  `json:"status,omitempty"`
	Error  string              `json:"error,omitempty"`
}

var codexBridgeCache = struct {
	mu         sync.Mutex
	entries    []codexBridgeEntry
	updatedAt  time.Time
	refreshing bool
}{}

func probeCodexBridges(ctx context.Context, bridgeDir string) []codexBridgeEntry {
	metas, err := DiscoverCodexBridges(bridgeDir)
	if err != nil || len(metas) == 0 {
		return []codexBridgeEntry{}
	}
	out := make([]codexBridgeEntry, len(metas))
	var wg sync.WaitGroup
	for i, m := range metas {
		out[i].Meta = m
		wg.Add(1)
		go func(idx int, meta CodexBridgeMetadata) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
			st, err := NewCodexBridgeClient(meta.SocketPath).Status(pctx)
			if err != nil {
				out[idx].Error = err.Error()
				return
			}
			out[idx].Status = st
		}(i, m)
	}
	wg.Wait()
	return out
}

func codexBridgeSnapshotCached() []codexBridgeEntry {
	codexBridgeCache.mu.Lock()
	stale := time.Since(codexBridgeCache.updatedAt) > wave5CacheTTL
	if stale && !codexBridgeCache.refreshing {
		codexBridgeCache.refreshing = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			entries := probeCodexBridges(ctx, getWave5CodexBridgeDir())
			cancel()
			codexBridgeCache.mu.Lock()
			codexBridgeCache.entries = entries
			codexBridgeCache.updatedAt = time.Now()
			codexBridgeCache.refreshing = false
			codexBridgeCache.mu.Unlock()
		}()
	}
	out := append([]codexBridgeEntry(nil), codexBridgeCache.entries...)
	codexBridgeCache.mu.Unlock()
	return out
}

// validateCodexBridgeSocket prevents dialing arbitrary sockets outside discovered live bridges.
func validateCodexBridgeSocket(socketPath string) (string, error) {
	raw := strings.TrimSpace(socketPath)
	if raw == "" {
		return "", errors.New("socketPath is required")
	}
	bridgeDir := getWave5CodexBridgeDir()
	canonDir, err := filepath.EvalSymlinks(filepath.Clean(bridgeDir))
	if err != nil {
		canonDir = filepath.Clean(bridgeDir)
	}
	canonSock, err := filepath.EvalSymlinks(filepath.Clean(raw))
	if err != nil {
		return "", errors.New("socketPath does not exist or is not accessible")
	}
	if !pathWithin(canonSock, canonDir) {
		return "", errors.New("socketPath is outside codex-bridge directory")
	}
	metas, err := DiscoverCodexBridges(bridgeDir)
	if err != nil {
		return "", errors.New("failed to discover live codex-bridge sockets")
	}
	for _, m := range metas {
		mc, err := filepath.EvalSymlinks(filepath.Clean(m.SocketPath))
		if err != nil {
			mc = filepath.Clean(m.SocketPath)
		}
		if mc == canonSock {
			return mc, nil
		}
	}
	return "", errors.New("socketPath is not a discovered live codex-bridge socket")
}

// deliverCodexDesktopZeroFocus routes Codex Desktop sends across bridge, hooks followup, and wake tiers.
func deliverCodexDesktopZeroFocus(ctx context.Context, rawID, text string) (bool, string, error) {
	rawID = strings.TrimSpace(rawID)
	text = strings.TrimSpace(text)
	if rawID == "" || text == "" {
		return false, "", nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}

	// Tier 1: live codex-bridge socket attached to this thread.
	bridges := probeCodexBridges(ctx, getWave5CodexBridgeDir())
	for _, b := range bridges {
		if b.Status == nil || b.Meta.SocketPath == "" {
			continue
		}
		if b.Status.ThreadID == rawID && b.Status.ActiveTurnID != "" {
			if _, err := NewCodexBridgeClient(b.Meta.SocketPath).Steer(ctx, rawID, b.Status.ActiveTurnID, text); err == nil {
				return true, "codex-bridge", nil
			}
		}
	}

	// Tier 2: CodexHookManager QueueFollowup when hooks are active for a mid-turn thread.
	hm := getCodexHookMgr()
	if st, ok := hm.SessionState(rawID); ok {
		ev := strings.ToLower(strings.TrimSpace(st.LastEvent))
		midTurn := st.PendingApprovals > 0 || ev == "pretooluse" || ev == "posttooluse" || ev == "userpromptsubmit" || ev == "permissionrequest"
		if midTurn {
			if err := hm.QueueFollowup(rawID, text); err == nil {
				return true, "codex-hooks-followup", nil
			}
		}
	}

	// Tier 3: idle Codex Desktop thread wake via `codex queue` + `codex://threads/wake/<uuid>`.
	if CodexHookIsValidUUID(rawID) && isCodexDesktopSessionID(rawID) {
		if err := wave5CodexWakeFn(ctx, rawID, text); err == nil {
			return true, "codex-desktop-wake", nil
		}
	}

	return false, "", nil
}

func isCodexDesktopSessionID(rawID string) bool {
	if codexDesktopTargetID(sid(ToolCodex, rawID)) != "" {
		return true
	}
	if store == nil {
		return false
	}
	if s := store.Get(sid(ToolCodex, rawID)); s != nil && s.Entrypoint == "codex-desktop" {
		return true
	}
	return false
}

// ── Track 3: Lazily-started CursorDaemonSupervisor & cursor-agent persist discovery ──

var (
	wave5CursorMu           sync.Mutex
	wave5CursorSup          *CursorDaemonSupervisor
	wave5CursorShutdownOnce sync.Once
)

func getCursorDaemonSup() *CursorDaemonSupervisor {
	wave5CursorMu.Lock()
	defer wave5CursorMu.Unlock()
	if wave5CursorSup == nil {
		wave5CursorSup = NewCursorDaemonSupervisor(CursorDaemonSupervisorConfig{
			OnInteractionChange: func(string, []CursorDaemonPendingInteraction) {
				publishV3("needs-you", "", nil)
			},
		})
		wave5CursorShutdownOnce.Do(func() {
			onShutdown(func() {
				wave5CursorMu.Lock()
				sup := wave5CursorSup
				wave5CursorMu.Unlock()
				if sup != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = sup.Stop(ctx)
					cancel()
				}
			})
		})
	}
	return wave5CursorSup
}

func setCursorDaemonSupForTest(sup *CursorDaemonSupervisor) func() {
	wave5CursorMu.Lock()
	prev := wave5CursorSup
	wave5CursorSup = sup
	wave5CursorMu.Unlock()
	return func() {
		wave5CursorMu.Lock()
		wave5CursorSup = prev
		wave5CursorMu.Unlock()
	}
}

func cursorDaemonClientForRequest(ctx context.Context, requestedSocket string) (*CursorDaemonClient, bool, func(), error) {
	noop := func() {}
	sup := getCursorDaemonSup()
	requestedSocket = strings.TrimSpace(requestedSocket)
	if requestedSocket == "" {
		if cl := sup.Client(); cl != nil {
			return cl, true, noop, nil
		}
		socks := DiscoverCursorDaemonSockets(ctx, CursorDaemonDiscoverOptions{ProbeInfo: true, ProbeTimeout: 1200 * time.Millisecond})
		for _, s := range socks {
			if s.Reachable && s.SocketPath != "" {
				cl := NewCursorDaemonClient(s.SocketPath)
				return cl, false, cl.Close, nil
			}
		}
		return nil, false, noop, errors.New("cursor-daemon is not running; start it via POST /api/cursor-daemon/start")
	}
	canonReq, err := filepath.EvalSymlinks(filepath.Clean(requestedSocket))
	if err != nil {
		return nil, false, noop, errors.New("cursor-daemon socketPath not found")
	}
	if cl := sup.Client(); cl != nil {
		if mc, err := filepath.EvalSymlinks(filepath.Clean(cl.SocketPath())); err == nil && mc == canonReq {
			return cl, true, noop, nil
		}
	}
	socks := DiscoverCursorDaemonSockets(ctx, CursorDaemonDiscoverOptions{ProbeInfo: false})
	for _, s := range socks {
		sc, err := filepath.EvalSymlinks(filepath.Clean(s.SocketPath))
		if err != nil {
			sc = filepath.Clean(s.SocketPath)
		}
		if sc == canonReq {
			cl := NewCursorDaemonClient(sc)
			return cl, false, cl.Close, nil
		}
	}
	return nil, false, noop, errors.New("socketPath is not a discovered or managed cursor-daemon socket")
}

func writeCursorDaemonError(w http.ResponseWriter, err error) {
	if IsCursorDaemonUnimplemented(err) {
		writeJSONStatus(w, http.StatusNotImplemented, map[string]any{
			"error":       err.Error(),
			"code":        "unimplemented",
			"unsupported": true,
		})
		return
	}
	writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
}

// CursorPersistSession describes a read-only `agent persist` tmux session under /tmp/cursor-agent-persist-<uid>.
type CursorPersistSession struct {
	SocketPath    string `json:"socketPath"`
	SessionName   string `json:"sessionName"`
	ChatID        string `json:"chatId,omitempty"`
	WorkspaceHash string `json:"workspaceHash,omitempty"`
	PaneID        string `json:"paneId,omitempty"`
	Attached      bool   `json:"attached"`
}

func listCursorPersistTmux(sockPath string) ([]CursorPersistSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "-S", sockPath, "list-panes", "-a", "-F",
		"#{session_name}\t#{pane_id}\t#{session_attached}\t#{@cursor_chat_id}\t#{@cursor_workspace_hash}").Output()
	if err != nil {
		return nil, err
	}
	var sessions []CursorPersistSession
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		for len(parts) < 5 {
			parts = append(parts, "")
		}
		sessions = append(sessions, CursorPersistSession{
			SocketPath:    sockPath,
			SessionName:   strings.TrimSpace(parts[0]),
			PaneID:        strings.TrimSpace(parts[1]),
			Attached:      strings.TrimSpace(parts[2]) != "" && strings.TrimSpace(parts[2]) != "0",
			ChatID:        strings.TrimSpace(parts[3]),
			WorkspaceHash: strings.TrimSpace(parts[4]),
		})
	}
	return sessions, nil
}

var cursorPersistCache = struct {
	mu         sync.Mutex
	dir        string
	sessions   []CursorPersistSession
	updatedAt  time.Time
	refreshing bool
}{}

func cursorPersistSessionsCached() []CursorPersistSession {
	dir := getWave5CursorPersistDir()
	cursorPersistCache.mu.Lock()
	if cursorPersistCache.dir != dir {
		cursorPersistCache.sessions = nil
	}
	stale := cursorPersistCache.dir != dir || time.Since(cursorPersistCache.updatedAt) > 5*time.Second
	if stale && !cursorPersistCache.refreshing {
		cursorPersistCache.refreshing = true
		go func(d string) {
			list := DiscoverCursorPersistSessions()
			cursorPersistCache.mu.Lock()
			cursorPersistCache.dir = d
			cursorPersistCache.sessions = list
			cursorPersistCache.updatedAt = time.Now()
			cursorPersistCache.refreshing = false
			cursorPersistCache.mu.Unlock()
		}(dir)
	}
	out := append([]CursorPersistSession(nil), cursorPersistCache.sessions...)
	cursorPersistCache.mu.Unlock()
	return out
}

// DiscoverCursorPersistSessions reads `agent persist` tmux metadata without mutating any socket.
func DiscoverCursorPersistSessions() []CursorPersistSession {
	dir := getWave5CursorPersistDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []CursorPersistSession{}
	}
	var out []CursorPersistSession
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		if list, err := wave5ListPersistTmuxFn(p); err == nil {
			out = append(out, list...)
		}
	}
	if out == nil {
		out = []CursorPersistSession{}
	}
	return out
}

// ── Shared read-only and send-gate check for Wave 5 write endpoints ──

func wave5CheckSendAllowed(sessionID string) (int, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return 0, nil
	}
	if orchMgr != nil {
		candidates := []string{id}
		if _, raw := splitAgentID(id); raw != "" && raw != id {
			candidates = append(candidates, raw)
		}
		for _, cand := range candidates {
			if th, err := orchMgr.store.Thread(cand); err == nil && th != nil {
				if threadReadOnly(th) {
					return http.StatusForbidden, errors.New("thread is read-only")
				}
				if err := orchMgr.checkSendGates(th.ID); err != nil {
					return http.StatusConflict, err
				}
				return 0, nil
			}
			if thID := orchMgr.DrivenID(cand); thID != "" {
				if th, err := orchMgr.store.Thread(thID); err == nil && th != nil {
					if threadReadOnly(th) {
						return http.StatusForbidden, errors.New("thread is read-only")
					}
					if err := orchMgr.checkSendGates(th.ID); err != nil {
						return http.StatusConflict, err
					}
					return 0, nil
				}
			}
		}
	}
	return 0, nil
}

// ── Needs-You builders & unified approval/prompt resolution for Wave 5 ──

func needsYouCodexHooks() []NeedsYouItem {
	pending := getCodexHookMgr().PendingPermissions()
	if len(pending) == 0 {
		return nil
	}
	out := make([]NeedsYouItem, 0, len(pending))
	for _, p := range pending {
		key := "codex-hook:" + p.ID
		sessID := sid(ToolCodex, p.SessionID)
		toolName := firstOf(strings.TrimSpace(p.ToolName), "CodexTool")
		summary := firstOf(strings.TrimSpace(p.Summary), toolName, "Codex permission request")
		input := map[string]any{}
		if len(p.ToolInput) > 0 {
			_ = json.Unmarshal(p.ToolInput, &input)
		}
		a := &Approval{
			ID:        key,
			Agent:     string(ToolCodex),
			SessionID: sessID,
			Cwd:       p.Cwd,
			Kind:      "permission",
			ToolName:  toolName,
			Input:     input,
			Summary:   clipString(summary, 300),
			Risk:      "medium",
			State:     "pending",
			CreatedAt: p.CreatedAt,
		}
		out = append(out, NeedsYouItem{
			Kind:       "approval",
			Key:        key,
			SessionID:  sessID,
			Agent:      string(ToolCodex),
			Cwd:        p.Cwd,
			Title:      firstOf(sessionTitle(sessID), summary),
			At:         p.CreatedAt,
			Answerable: true,
			Approval:   a,
		})
	}
	return out
}

func needsYouCodexBridge() []NeedsYouItem {
	entries := codexBridgeSnapshotCached()
	var out []NeedsYouItem
	for _, b := range entries {
		if b.Status == nil || len(b.Status.PendingApprovals) == 0 {
			continue
		}
		for _, ap := range b.Status.PendingApprovals {
			reqKey := codexBridgeIDKey(ap.RequestID)
			key := fmt.Sprintf("codex-bridge:%d:%s", b.Meta.PID, reqKey)
			rawThread := firstOf(ap.ThreadID, b.Status.ThreadID)
			sessID := sid(ToolCodex, rawThread)
			summary := firstOf(ap.Method, "Codex bridge approval")
			if ap.TurnID != "" {
				summary += " (" + ap.TurnID + ")"
			}
			input := map[string]any{"method": ap.Method, "threadId": rawThread, "turnId": ap.TurnID}
			if len(ap.Params) > 0 {
				var pmap map[string]any
				if json.Unmarshal(ap.Params, &pmap) == nil {
					for k, v := range pmap {
						input[k] = v
					}
				}
			}
			cwd := ""
			if store != nil {
				if s := store.Get(sessID); s != nil {
					cwd = s.Cwd
				}
			}
			a := &Approval{
				ID:        key,
				Agent:     string(ToolCodex),
				SessionID: sessID,
				Cwd:       cwd,
				Kind:      "permission",
				ToolName:  firstOf(ap.Method, "CodexBridge"),
				Input:     input,
				Summary:   clipString(summary, 300),
				Risk:      "medium",
				State:     "pending",
				CreatedAt: ap.CreatedAt,
			}
			out = append(out, NeedsYouItem{
				Kind:       "approval",
				Key:        key,
				SessionID:  sessID,
				Agent:      string(ToolCodex),
				Cwd:        cwd,
				Title:      firstOf(sessionTitle(sessID), summary),
				At:         ap.CreatedAt,
				Answerable: true,
				Approval:   a,
			})
		}
	}
	return out
}

func needsYouCursorDaemon() []NeedsYouItem {
	all := getCursorDaemonSup().AllPendingInteractions()
	if len(all) == 0 {
		return nil
	}
	sids := make([]string, 0, len(all))
	for s := range all {
		sids = append(sids, s)
	}
	sort.Strings(sids)
	now := time.Now().UnixMilli()
	var out []NeedsYouItem
	for _, sessionID := range sids {
		sessID := sid(ToolCursor, sessionID)
		for _, item := range all[sessionID] {
			key := "cursor-daemon:" + sessionID + ":" + item.InteractionID
			a := &Approval{
				ID:        key,
				Agent:     string(ToolCursor),
				SessionID: sessID,
				Kind:      "permission",
				ToolName:  "CursorDaemon",
				Input:     map[string]any{"interactionId": item.InteractionID, "turnId": item.TurnID, "kind": item.Kind()},
				Risk:      "medium",
				State:     "pending",
				CreatedAt: now,
			}
			title := "Cursor daemon interaction"
			switch item.Kind() {
			case "askQuestionInteractionQuery":
				a.Kind = "question"
				a.ToolName = "AskQuestion"
				q := item.InteractionQuery.AskQuestionInteractionQuery
				if q != nil && q.Args != nil {
					title = firstOf(q.Args.Title, "Cursor question")
					a.Summary = title
					if len(q.Args.Questions) > 0 {
						a.Summary = q.Args.Questions[0].Prompt
						qs := make([]map[string]any, 0, len(q.Args.Questions))
						for _, qi := range q.Args.Questions {
							opts := make([]map[string]any, 0, len(qi.Options))
							for _, o := range qi.Options {
								opts = append(opts, map[string]any{"id": o.ID, "label": o.Label})
							}
							qs = append(qs, map[string]any{
								"id":          qi.ID,
								"question":    qi.Prompt,
								"multiSelect": qi.AllowMultiple,
								"options":     opts,
							})
						}
						a.Questions = qs
						a.Input["questions"] = qs
					}
				} else {
					title = "Cursor question"
					a.Summary = title
				}
			case "createPlanRequestQuery":
				a.Kind = "plan"
				a.ToolName = "ExitPlanMode"
				q := item.InteractionQuery.CreatePlanRequestQuery
				if q != nil && q.Args != nil {
					title = firstOf(q.Args.Name, "Approve Cursor plan")
					a.Summary = firstOf(q.Args.Overview, clipString(q.Args.Plan, 300), title)
					a.Input["plan"] = q.Args.Plan
					a.Input["overview"] = q.Args.Overview
					a.Input["isProject"] = q.Args.IsProject
					if len(q.Args.Phases) > 0 {
						a.Input["phases"] = q.Args.Phases
					}
				} else {
					title = "Approve Cursor plan"
					a.Summary = title
				}
			case "switchModeRequestQuery":
				a.ToolName = "SwitchMode"
				q := item.InteractionQuery.SwitchModeRequestQuery
				if q != nil && q.Args != nil {
					title = fmt.Sprintf("Switch mode to %s", firstOf(q.Args.TargetModeID, "new mode"))
					a.Summary = firstOf(q.Args.Explanation, title)
					a.Input["targetModeId"] = q.Args.TargetModeID
				} else {
					title = "Switch Cursor mode"
					a.Summary = title
				}
			case "mcpAuthRequestQuery":
				a.ToolName = "McpAuth"
				q := item.InteractionQuery.McpAuthRequestQuery
				if q != nil && q.Args != nil {
					title = fmt.Sprintf("MCP auth: %s", firstOf(q.Args.ServerIdentifier, "server"))
					a.Summary = firstOf(q.Args.PluginID, title)
					a.Input["serverIdentifier"] = q.Args.ServerIdentifier
				} else {
					title = "Cursor MCP auth"
					a.Summary = title
				}
			case "execApproval":
				a.ToolName = "Bash"
				title = "Cursor exec approval"
				if item.ExecApproval != nil {
					a.Summary = clipString(string(item.ExecApproval.Operation), 300)
					a.Input["operation"] = string(item.ExecApproval.Operation)
				}
			case "mcpElicitation":
				a.ToolName = "McpElicitation"
				title = "Cursor MCP elicitation"
				if item.McpElicitation != nil {
					title = fmt.Sprintf("MCP elicitation: %s/%s", item.McpElicitation.ServerName, item.McpElicitation.ToolName)
					a.Summary = clipString(string(item.McpElicitation.Elicitation), 300)
				}
			default:
				a.Summary = title
			}
			out = append(out, NeedsYouItem{
				Kind:       "approval",
				Key:        key,
				SessionID:  sessID,
				Agent:      string(ToolCursor),
				Title:      firstOf(sessionTitle(sessID), title),
				At:         now,
				Answerable: true,
				Approval:   a,
			})
		}
	}
	return out
}

// resolveWave5Approval handles unified resolution for codex-hook:, codex-bridge:, and cursor-daemon: IDs.
func resolveWave5Approval(ctx context.Context, id string, dec approvalDecision) (handled bool, out map[string]any, status int, err error) {
	allow := dec.Behavior == "allow" || dec.OptionID == "allow" || dec.OptionID == "approve"
	switch {
	case strings.HasPrefix(id, "codex-hook:"):
		permID := strings.TrimPrefix(id, "codex-hook:")
		if err := getCodexHookMgr().ResolvePermission(permID, allow, dec.Message); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, ErrCodexHookPermissionNotFound) {
				code = http.StatusNotFound
			}
			return true, nil, code, err
		}
		return true, map[string]any{"ok": true, "id": id, "state": map[bool]string{true: "allowed", false: "denied"}[allow]}, http.StatusOK, nil

	case strings.HasPrefix(id, "codex-bridge:"):
		rest := strings.TrimPrefix(id, "codex-bridge:")
		pidStr, reqKey, ok := strings.Cut(rest, ":")
		pid, perr := strconv.Atoi(pidStr)
		if !ok || perr != nil || reqKey == "" {
			return true, nil, http.StatusBadRequest, errors.New("invalid codex-bridge approval id")
		}
		entries := probeCodexBridges(ctx, getWave5CodexBridgeDir())
		for _, b := range entries {
			if b.Meta.PID != pid || b.Status == nil {
				continue
			}
			for _, ap := range b.Status.PendingApprovals {
				if codexBridgeIDKey(ap.RequestID) != reqKey {
					continue
				}
				decisionStr := "decline"
				if allow {
					decisionStr = "accept"
				}
				if err := NewCodexBridgeClient(b.Meta.SocketPath).ResolveApproval(ctx, ap.RequestID, map[string]any{"decision": decisionStr}); err != nil {
					return true, nil, http.StatusBadGateway, err
				}
				publishV3("needs-you", "", nil)
				return true, map[string]any{"ok": true, "id": id, "decision": decisionStr}, http.StatusOK, nil
			}
		}
		return true, nil, http.StatusNotFound, errors.New("codex-bridge pending approval not found")

	case strings.HasPrefix(id, "cursor-daemon:"):
		rest := strings.TrimPrefix(id, "cursor-daemon:")
		sessionID, interactionID, ok := strings.Cut(rest, ":")
		if !ok || sessionID == "" || interactionID == "" {
			return true, nil, http.StatusBadRequest, errors.New("invalid cursor-daemon interaction id")
		}
		sup := getCursorDaemonSup()
		var target *CursorDaemonPendingInteraction
		for _, it := range sup.PendingInteractions(sessionID) {
			if it.InteractionID == interactionID {
				cp := it
				target = &cp
				break
			}
		}
		if target == nil {
			return true, nil, http.StatusNotFound, errors.New("cursor-daemon pending interaction not found")
		}
		req := buildCursorDaemonReplyFromDecision(sessionID, *target, allow, dec)
		resp, err := sup.RespondToInteraction(ctx, req)
		if err != nil {
			return true, nil, http.StatusBadGateway, err
		}
		publishV3("needs-you", "", nil)
		return true, map[string]any{"ok": true, "id": id, "status": resp.Status}, http.StatusOK, nil
	}
	return false, nil, 0, nil
}

func buildCursorDaemonReplyFromDecision(sessionID string, item CursorDaemonPendingInteraction, allow bool, dec approvalDecision) *CursorDaemonRespondToInteractionRequest {
	var qid uint32
	if item.InteractionQuery != nil {
		qid = item.InteractionQuery.ID
	}
	switch item.Kind() {
	case "askQuestionInteractionQuery":
		var answers []CursorDaemonAskQuestionAnswer
		for k, v := range dec.Answers {
			answers = append(answers, CursorDaemonAskQuestionAnswer{
				QuestionID:   k,
				FreeformText: v,
			})
		}
		if len(answers) == 0 && item.InteractionQuery != nil && item.InteractionQuery.AskQuestionInteractionQuery != nil &&
			item.InteractionQuery.AskQuestionInteractionQuery.Args != nil && len(item.InteractionQuery.AskQuestionInteractionQuery.Args.Questions) > 0 {
			q0 := item.InteractionQuery.AskQuestionInteractionQuery.Args.Questions[0]
			ans := CursorDaemonAskQuestionAnswer{QuestionID: q0.ID}
			if dec.OptionID != "" {
				ans.SelectedOptionIDs = []string{dec.OptionID}
			} else {
				ans.FreeformText = dec.Message
			}
			answers = append(answers, ans)
		}
		return NewCursorDaemonAskQuestionReply(sessionID, item.InteractionID, qid, answers)
	case "createPlanRequestQuery":
		planURI := ""
		if dec.UpdatedInput != nil {
			planURI = strings.TrimSpace(str(dec.UpdatedInput["planUri"]))
		}
		if allow {
			return NewCursorDaemonCreatePlanReply(sessionID, item.InteractionID, qid, planURI, "")
		}
		return NewCursorDaemonCreatePlanReply(sessionID, item.InteractionID, qid, "", firstOf(dec.Message, "User rejected plan"))
	case "switchModeRequestQuery":
		return NewCursorDaemonSwitchModeReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected mode switch"))
	case "mcpAuthRequestQuery":
		return NewCursorDaemonMcpAuthReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected MCP auth"))
	default:
		return NewCursorDaemonExecApprovalReply(sessionID, item.InteractionID, allow, dec.Message, nil)
	}
}

// ── Route registration ──

func registerWave5Routes(mux *http.ServeMux) {
	// Ensure CodexHookManager singleton is initialized and registered for shutdown.
	_ = getCodexHookMgr()

	// Track 1: Claude daemon roster, Cowork watcher, and deep links.
	mux.HandleFunc("/api/claude/daemon-roster", handleClaudeDaemonRoster)
	mux.HandleFunc("/api/claude/cowork", handleClaudeCowork)
	mux.HandleFunc("/api/claude/deeplink", handleClaudeDeepLink)

	// Track 2: Codex hooks, wake, and bridge endpoints.
	mux.HandleFunc("/api/codex-hook", handleCodexHookEndpoint)
	mux.HandleFunc("/api/codex-hooks/status", handleCodexHooksStatus)
	mux.HandleFunc("/api/codex-hooks/pending", handleCodexHooksPending)
	mux.HandleFunc("/api/codex-hooks/resolve", handleCodexHooksResolve)
	mux.HandleFunc("/api/codex-hooks/followup", handleCodexHooksFollowup)
	mux.HandleFunc("/api/codex-desktop/wake", handleCodexDesktopWake)
	mux.HandleFunc("/api/codex-bridge/status", handleCodexBridgeStatus)
	mux.HandleFunc("/api/codex-bridge/action", handleCodexBridgeAction)

	// Track 3: Cursor daemon supervisor & interaction endpoints.
	mux.HandleFunc("/api/cursor-daemon/status", handleCursorDaemonStatus)
	mux.HandleFunc("/api/cursor-daemon/start", handleCursorDaemonStart)
	mux.HandleFunc("/api/cursor-daemon/stop", handleCursorDaemonStop)
	mux.HandleFunc("/api/cursor-daemon/sessions", handleCursorDaemonSessions)
	mux.HandleFunc("/api/cursor-daemon/send", handleCursorDaemonSend)
	mux.HandleFunc("/api/cursor-daemon/queue", handleCursorDaemonQueue)
	mux.HandleFunc("/api/cursor-daemon/interactions", handleCursorDaemonInteractions)
	mux.HandleFunc("/api/cursor-daemon/respond", handleCursorDaemonRespond)
	mux.HandleFunc("/api/cursor-daemon/checkpoints/restore", handleCursorDaemonRestoreCheckpoints)

	// Track 4: OpenCode P1 routes and Pi P1 routes.
	mux.HandleFunc("/api/opencode/global/health", handleOpencodeGlobalHealth)
	mux.HandleFunc("/api/opencode/tui/publish", handleOpencodeTUIPublish)
	mux.HandleFunc("/api/opencode/vcs", handleOpencodeVCS)
	mux.HandleFunc("/api/opencode/file/status", handleOpencodeFileStatus)
	mux.HandleFunc("/api/opencode/session/", handleOpencodeSessionRoute)
	mux.HandleFunc("/api/pi/session/", handlePiSessionRoute)

	// Track 5: Wave 5 aggregate capabilities summary.
	mux.HandleFunc("/api/wave5/capabilities", handleWave5Capabilities)
}

// ── Track 1 HTTP Handlers ──

func handleClaudeDaemonRoster(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	workers, err := ReadClaudeDaemonRoster(getWave5ClaudeTmpDir(), os.Getuid())
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if workers == nil {
		workers = []ClaudeDaemonWorker{}
	}
	writeJSON(w, map[string]any{
		"workers": workers,
		"count":   len(workers),
	})
}

func handleClaudeCowork(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dir := getWave5ClaudeAppSupportDir()
	sessions, err := ScanClaudeCoworkSessions(dir)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	extras, _ := ScanClaudeCodeTabExtras(dir)
	if sessions == nil {
		sessions = []ClaudeCoworkSession{}
	}
	writeJSON(w, map[string]any{
		"sessions":      sessions,
		"count":         len(sessions),
		"codeTabExtras": extras,
	})
}

func handleClaudeDeepLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Kind      string `json:"kind"`
		SessionID string `json:"sessionId"`
		Folder    string `json:"folder"`
		Prompt    string `json:"prompt"`
		Open      bool   `json:"open"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	rawURL, err := BuildClaudeDeepLink(req.Kind, req.SessionID, req.Folder, req.Prompt)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	opened := false
	if req.Open {
		if err := openClaudeDesktopURL(rawURL); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "url": rawURL})
			return
		}
		opened = true
	}
	writeJSON(w, map[string]any{
		"ok":     true,
		"url":    rawURL,
		"opened": opened,
	})
}

// ── Track 2 HTTP Handlers ──

func handleCodexHookEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !localCaller(r) {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "local hook caller required"})
		return
	}
	getCodexHookMgr().HandleHookHTTP(w, r)
}

func handleCodexHooksStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	hm := getCodexHookMgr()
	pending := hm.PendingPermissions()
	if pending == nil {
		pending = []CodexHookPendingPermission{}
	}
	sessions := hm.SessionStates()
	if sessions == nil {
		sessions = []CodexHookSessionState{}
	}
	bridges, _ := DiscoverCodexBridges(getWave5CodexBridgeDir())
	if bridges == nil {
		bridges = []CodexBridgeMetadata{}
	}
	writeJSON(w, map[string]any{
		"hooks":        ReadCodexHooksStatus(getWave5CodexHooksPath()),
		"pendingCount": len(pending),
		"pending":      pending,
		"sessions":     sessions,
		"bridges":      bridges,
	})
}

func handleCodexHooksPending(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pending := getCodexHookMgr().PendingPermissions()
	if pending == nil {
		pending = []CodexHookPendingPermission{}
	}
	writeJSON(w, map[string]any{
		"pending": pending,
		"count":   len(pending),
	})
}

func handleCodexHooksResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID      string `json:"id"`
		Allow   bool   `json:"allow"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	if err := getCodexHookMgr().ResolvePermission(req.ID, req.Allow, req.Message); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, ErrCodexHookPermissionNotFound) {
			code = http.StatusNotFound
		}
		writeJSONStatus(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "id": req.ID, "allow": req.Allow})
}

func handleCodexHooksFollowup(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var req struct {
			SessionID string `json:"sessionId"`
			Prompt    string `json:"prompt"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		req.SessionID = strings.TrimSpace(req.SessionID)
		req.Prompt = strings.TrimSpace(req.Prompt)
		if req.SessionID == "" || req.Prompt == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId and prompt are required"})
			return
		}
		if code, err := wave5CheckSendAllowed(req.SessionID); err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		hm := getCodexHookMgr()
		if err := hm.QueueFollowup(req.SessionID, req.Prompt); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ok":        true,
			"sessionId": req.SessionID,
			"queued":    len(hm.ListFollowups(req.SessionID)),
		})
	case http.MethodDelete:
		sid := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sid == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
			return
		}
		getCodexHookMgr().ClearFollowups(sid)
		writeJSON(w, map[string]any{"ok": true, "sessionId": sid})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleCodexDesktopWake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ThreadID string `json:"threadId"`
		Message  string `json:"message"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	req.ThreadID = strings.TrimSpace(req.ThreadID)
	req.Message = strings.TrimSpace(req.Message)
	if !CodexHookIsValidUUID(req.ThreadID) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "threadId must be a valid UUID"})
		return
	}
	if req.Message == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "message is required"})
		return
	}
	if code, err := wave5CheckSendAllowed(req.ThreadID); err != nil {
		writeJSONStatus(w, code, map[string]any{"error": err.Error()})
		return
	}
	if err := wave5CodexWakeFn(r.Context(), req.ThreadID, req.Message); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{
		"ok":        true,
		"threadId":  req.ThreadID,
		"transport": "codex-desktop-wake",
	})
}

func handleCodexBridgeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dir := getWave5CodexBridgeDir()
	entries := probeCodexBridges(r.Context(), dir)
	codexBridgeCache.mu.Lock()
	codexBridgeCache.entries = entries
	codexBridgeCache.updatedAt = time.Now()
	codexBridgeCache.mu.Unlock()
	writeJSON(w, map[string]any{
		"bridgeDir": dir,
		"bridges":   entries,
		"count":     len(entries),
	})
}

func handleCodexBridgeAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		SocketPath     string          `json:"socketPath"`
		Action         string          `json:"action"`
		ThreadID       string          `json:"threadId"`
		TurnID         string          `json:"turnId"`
		ExpectedTurnID string          `json:"expectedTurnId"`
		Text           string          `json:"text"`
		RequestID      json.RawMessage `json:"requestId"`
		Decision       string          `json:"decision"`
		Allow          *bool           `json:"allow"`
		Result         json.RawMessage `json:"result"`
		Method         string          `json:"method"`
		Params         any             `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	validSock, err := validateCodexBridgeSocket(req.SocketPath)
	if err != nil {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": err.Error()})
		return
	}
	cl := NewCodexBridgeClient(validSock)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "steer":
		if strings.TrimSpace(req.Text) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "text is required"})
			return
		}
		threadID := strings.TrimSpace(req.ThreadID)
		turnID := firstOf(strings.TrimSpace(req.ExpectedTurnID), strings.TrimSpace(req.TurnID))
		if threadID == "" || turnID == "" {
			st, serr := cl.Status(r.Context())
			if serr != nil {
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": serr.Error()})
				return
			}
			threadID = firstOf(threadID, strings.TrimSpace(st.ThreadID))
			turnID = firstOf(turnID, strings.TrimSpace(st.ActiveTurnID))
		}
		if threadID == "" {
			writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "codex bridge has no active threadId"})
			return
		}
		if code, err := wave5CheckSendAllowed(threadID); err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		res, err := cl.Steer(r.Context(), threadID, turnID, req.Text)
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "action": "steer", "result": res})
	case "interrupt":
		res, err := cl.Interrupt(r.Context(), strings.TrimSpace(req.ThreadID), strings.TrimSpace(req.TurnID))
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "action": "interrupt", "result": res})
	case "resolve_approval":
		if len(req.RequestID) == 0 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "requestId is required"})
			return
		}
		resVal, berr := codexBridgeBuildApprovalResult(CodexBridgeControlRequest{
			Result:   req.Result,
			Decision: req.Decision,
			Allow:    req.Allow,
		})
		if berr != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": berr.Error()})
			return
		}
		if err := cl.ResolveApproval(r.Context(), req.RequestID, resVal); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		publishV3("needs-you", "", nil)
		writeJSON(w, map[string]any{"ok": true, "action": "resolve_approval"})
	case "rpc":
		if callerLevel(r) < LevelAdmin {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "admin required for raw bridge rpc"})
			return
		}
		if strings.TrimSpace(req.Method) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "method is required"})
			return
		}
		res, err := cl.RPC(r.Context(), strings.TrimSpace(req.Method), req.Params)
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "action": "rpc", "result": res})
	default:
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "action must be steer, interrupt, resolve_approval, or rpc"})
	}
}

// ── Track 3 HTTP Handlers ──

func handleCursorDaemonStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sup := getCursorDaemonSup()
	rt, _ := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{})
	probe := r.URL.Query().Get("probe") != "0"
	socks := DiscoverCursorDaemonSockets(r.Context(), CursorDaemonDiscoverOptions{
		ProbeInfo:    probe,
		ProbeTimeout: 1200 * time.Millisecond,
	})
	if socks == nil {
		socks = []CursorDaemonDiscoveredSocket{}
	}
	info := sup.DaemonInfo()
	cl := sup.Client()
	running := cl != nil
	managedSock := ""
	if cl != nil {
		managedSock = cl.SocketPath()
	}
	var caps *CursorDaemonCapabilities
	if info != nil {
		c := CursorDaemonCapabilitiesFromInfo(info)
		caps = &c
	} else if rt != nil {
		c := rt.Capabilities
		caps = &c
	}
	allPending := sup.AllPendingInteractions()
	pendingCount := 0
	for _, list := range allPending {
		pendingCount += len(list)
	}
	writeJSON(w, map[string]any{
		"runtime":                  rt,
		"discoveredSockets":        socks,
		"running":                  running,
		"managedSocket":            managedSock,
		"daemonInfo":               info,
		"capabilities":             caps,
		"pendingInteractionsCount": pendingCount,
		"persistSessions":          DiscoverCursorPersistSessions(),
		"glassHooks":               CursorGlassHookCapabilities(),
	})
}

func handleCursorDaemonStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		BaseDir           string               `json:"baseDir"`
		SocketPath        string               `json:"socketPath"`
		AppPath           string               `json:"appPath"`
		AuthMode          CursorDaemonAuthMode `json:"authMode"`
		APIKey            string               `json:"apiKey"`
		APIKeyEnvVar      string               `json:"apiKeyEnvVar"`
		AccessToken       string               `json:"accessToken"`
		ClientInstanceID  string               `json:"clientInstanceId"`
		TrustedWorkspaces string               `json:"trustedWorkspaces"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
	}

	_ = getCursorDaemonSup()
	wave5CursorMu.Lock()
	sup := wave5CursorSup
	if sup == nil || sup.Client() == nil {
		var rt *CursorDaemonRuntime
		if strings.TrimSpace(req.AppPath) != "" {
			var rerr error
			rt, rerr = FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{
				AppBundles: []string{strings.TrimSpace(req.AppPath)},
			})
			if rerr != nil || rt == nil {
				wave5CursorMu.Unlock()
				msg := "daemon runtime not found"
				if rerr != nil {
					msg = rerr.Error()
				}
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid appPath: " + msg})
				return
			}
		}
		cfg := CursorDaemonSupervisorConfig{
			Runtime:           rt,
			BaseDir:           strings.TrimSpace(req.BaseDir),
			SocketPath:        strings.TrimSpace(req.SocketPath),
			AuthMode:          req.AuthMode,
			APIKey:            req.APIKey,
			APIKeyEnvVar:      strings.TrimSpace(req.APIKeyEnvVar),
			ClientInstanceID:  strings.TrimSpace(req.ClientInstanceID),
			TrustedWorkspaces: strings.TrimSpace(req.TrustedWorkspaces),
			OnInteractionChange: func(string, []CursorDaemonPendingInteraction) {
				publishV3("needs-you", "", nil)
			},
		}
		if sup == nil || req.BaseDir != "" || req.SocketPath != "" || req.AppPath != "" || req.AuthMode != "" || req.APIKey != "" || req.APIKeyEnvVar != "" {
			sup = NewCursorDaemonSupervisor(cfg)
			wave5CursorSup = sup
		}
	}
	wave5CursorMu.Unlock()

	info, err := sup.Start(r.Context())
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	authPushed := false
	if strings.TrimSpace(req.AccessToken) != "" {
		if _, err := sup.PushAuth(r.Context(), CursorDaemonAuthInput{
			ClientInstanceID: firstOf(strings.TrimSpace(req.ClientInstanceID), "agent-monitor"),
			AccessToken:      req.AccessToken,
		}); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "daemon started but auth push failed: " + err.Error()})
			return
		}
		authPushed = true
	}
	caps := CursorDaemonCapabilitiesFromInfo(info)
	sockPath := ""
	if cl := sup.Client(); cl != nil {
		sockPath = cl.SocketPath()
	}
	writeJSON(w, map[string]any{
		"ok":           true,
		"running":      true,
		"socketPath":   sockPath,
		"daemonInfo":   info,
		"capabilities": caps,
		"authPushed":   authPushed,
	})
}

func handleCursorDaemonStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := getCursorDaemonSup().Stop(r.Context()); err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	publishV3("needs-you", "", nil)
	writeJSON(w, map[string]any{"ok": true, "running": false})
}

func handleCursorDaemonSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cl, _, cleanup, err := cursorDaemonClientForRequest(r.Context(), r.URL.Query().Get("socketPath"))
		if err != nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		defer cleanup()
		sessResp, err := cl.ListSessions(r.Context(), &CursorDaemonListSessionsRequest{})
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		refresh := r.URL.Query().Get("refreshModels") == "1" || r.URL.Query().Get("refreshModels") == "true"
		modelsResp, _ := cl.ListModels(r.Context(), refresh)
		var models []CursorDaemonModel
		if modelsResp != nil {
			models = modelsResp.Models
		}
		if models == nil {
			models = []CursorDaemonModel{}
		}
		sessions := sessResp.Sessions
		if sessions == nil {
			sessions = []CursorDaemonSession{}
		}
		writeJSON(w, map[string]any{
			"sessions": sessions,
			"models":   models,
		})
	case http.MethodPost:
		var req struct {
			Action          string `json:"action"` // create (default) | fork | set_title | delete
			SocketPath      string `json:"socketPath"`
			SessionID       string `json:"sessionId"`
			SourceSessionID string `json:"sourceSessionId"`
			Title           string `json:"title"`
			WorkspacePath   string `json:"workspacePath"`
			Model           string `json:"model"`
			Mode            string `json:"mode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		cl, managed, cleanup, err := cursorDaemonClientForRequest(r.Context(), req.SocketPath)
		if err != nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		defer cleanup()
		act := strings.ToLower(strings.TrimSpace(req.Action))
		if act == "" {
			act = "create"
		}
		switch act {
		case "create":
			sidVal := strings.TrimSpace(req.SessionID)
			if sidVal == "" {
				sidVal = newApprovalID()
			}
			creq := &CursorDaemonCreateSessionRequest{
				SessionID: sidVal,
			}
			if wp := strings.TrimSpace(req.WorkspacePath); wp != "" {
				creq.SessionOptions = &CursorDaemonSessionOptions{
					WorkspacePaths: []string{wp},
					ProjectDir:     wp,
				}
			}
			if _, err := cl.CreateSession(r.Context(), creq); err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			if title := strings.TrimSpace(req.Title); title != "" {
				_, _ = cl.SetSessionTitle(r.Context(), sidVal, &title)
			}
			if managed {
				_ = getCursorDaemonSup().WatchSessionInteractions(context.Background(), sidVal)
			}
			writeJSON(w, map[string]any{"ok": true, "action": "create", "sessionId": sidVal})
		case "fork":
			src := strings.TrimSpace(req.SourceSessionID)
			if src == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sourceSessionId is required"})
				return
			}
			target := strings.TrimSpace(req.SessionID)
			freq := &CursorDaemonForkSessionRequest{
				SessionID:     src,
				ForkSessionID: target,
				Mode:          strings.TrimSpace(req.Mode),
				Title:         strings.TrimSpace(req.Title),
			}
			if strings.TrimSpace(req.Model) != "" {
				freq.RequestedModel = &CursorDaemonRequestedModel{ModelID: strings.TrimSpace(req.Model)}
			}
			resp, err := cl.ForkSession(r.Context(), freq)
			if err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			forkID := firstOf(resp.SessionID, target)
			if managed && forkID != "" {
				_ = getCursorDaemonSup().WatchSessionInteractions(context.Background(), forkID)
			}
			writeJSON(w, map[string]any{"ok": true, "action": "fork", "sessionId": forkID, "result": resp})
		case "set_title":
			if strings.TrimSpace(req.SessionID) == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
				return
			}
			title := strings.TrimSpace(req.Title)
			if _, err := cl.SetSessionTitle(r.Context(), strings.TrimSpace(req.SessionID), &title); err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "set_title", "sessionId": strings.TrimSpace(req.SessionID), "title": title})
		case "delete":
			if strings.TrimSpace(req.SessionID) == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
				return
			}
			if _, err := cl.DeleteSession(r.Context(), strings.TrimSpace(req.SessionID)); err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			if managed {
				getCursorDaemonSup().StopWatchingSessionInteractions(strings.TrimSpace(req.SessionID))
			}
			writeJSON(w, map[string]any{"ok": true, "action": "delete", "sessionId": strings.TrimSpace(req.SessionID)})
		default:
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "action must be create, fork, set_title, or delete"})
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleCursorDaemonSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Action     string `json:"action"` // send (default) | interrupt
		SocketPath string `json:"socketPath"`
		SessionID  string `json:"sessionId"`
		Message    string `json:"message"`
		TurnID     string `json:"turnId"`
		Mode       string `json:"mode"`
		Model      string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
		return
	}
	cl, managed, cleanup, err := cursorDaemonClientForRequest(r.Context(), req.SocketPath)
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	defer cleanup()
	act := strings.ToLower(strings.TrimSpace(req.Action))
	if act == "" {
		act = "send"
	}
	switch act {
	case "send":
		if strings.TrimSpace(req.Message) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "message is required"})
			return
		}
		if code, err := wave5CheckSendAllowed(req.SessionID); err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		if managed {
			_ = getCursorDaemonSup().WatchSessionInteractions(context.Background(), req.SessionID)
		}
		sreq := &CursorDaemonSendMessageRequest{
			SessionID: req.SessionID,
			Text:      req.Message,
		}
		if strings.TrimSpace(req.Model) != "" {
			sreq.ModelID = strings.TrimSpace(req.Model)
			sreq.RequestedModel = &CursorDaemonRequestedModel{ModelID: strings.TrimSpace(req.Model)}
		}
		if strings.TrimSpace(req.Mode) != "" {
			if rawOpts, err := json.Marshal(map[string]any{"mode": strings.TrimSpace(req.Mode)}); err == nil {
				sreq.TurnOptions = rawOpts
			}
		}
		resp, err := cl.SendMessage(r.Context(), sreq)
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "action": "send", "result": resp, "transport": "cursor-daemon"})
	case "interrupt":
		resp, err := cl.InterruptTurn(r.Context(), &CursorDaemonInterruptTurnRequest{
			SessionID: req.SessionID,
			TurnID:    strings.TrimSpace(req.TurnID),
		})
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "action": "interrupt", "result": resp})
	default:
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "action must be send or interrupt"})
	}
}

func handleCursorDaemonQueue(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sessionID == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
			return
		}
		cl, _, cleanup, err := cursorDaemonClientForRequest(r.Context(), r.URL.Query().Get("socketPath"))
		if err != nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		defer cleanup()
		resp, err := cl.ListQueuedTurns(r.Context(), sessionID)
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		turns := resp.Turns
		if turns == nil {
			turns = []CursorDaemonQueuedTurn{}
		}
		writeJSON(w, map[string]any{"sessionId": sessionID, "turns": turns})
	case http.MethodPost:
		var req struct {
			Action     string   `json:"action"` // hold | cancel | reorder | edit
			SocketPath string   `json:"socketPath"`
			SessionID  string   `json:"sessionId"`
			TurnID     string   `json:"turnId"`
			Hold       bool     `json:"hold"`
			TurnIDs    []string `json:"turnIds"`
			Text       string   `json:"text"`
			Command    string   `json:"command"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		req.SessionID = strings.TrimSpace(req.SessionID)
		if req.SessionID == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
			return
		}
		cl, _, cleanup, err := cursorDaemonClientForRequest(r.Context(), req.SocketPath)
		if err != nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		defer cleanup()
		switch strings.ToLower(strings.TrimSpace(req.Action)) {
		case "hold":
			if !req.Hold {
				if code, gerr := wave5CheckSendAllowed(req.SessionID); gerr != nil {
					writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
					return
				}
			}
			resp, err := cl.HoldQueuedTurn(r.Context(), &CursorDaemonHoldQueuedTurnRequest{
				SessionID: req.SessionID,
				TurnID:    strings.TrimSpace(req.TurnID),
				Held:      req.Hold,
			})
			if err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "hold", "result": resp})
		case "cancel":
			resp, err := cl.CancelQueuedTurn(r.Context(), &CursorDaemonCancelQueuedTurnRequest{
				SessionID: req.SessionID,
				TurnID:    strings.TrimSpace(req.TurnID),
			})
			if err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "cancel", "result": resp})
		case "reorder":
			if code, gerr := wave5CheckSendAllowed(req.SessionID); gerr != nil {
				writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
				return
			}
			if _, err := cl.ReorderQueuedTurns(r.Context(), req.SessionID, req.TurnIDs); err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "reorder"})
		case "edit":
			if strings.TrimSpace(req.Command) != "" && belowAdmin(r) {
				writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "admin required for shell command edit"})
				return
			}
			if code, gerr := wave5CheckSendAllowed(req.SessionID); gerr != nil {
				writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
				return
			}
			ereq := &CursorDaemonEditQueuedTurnRequest{
				SessionID: req.SessionID,
				TurnID:    strings.TrimSpace(req.TurnID),
			}
			if req.Command != "" {
				ereq.ShellCommand = &CursorDaemonQueuedShellCommandEdit{Command: req.Command}
			} else {
				ereq.UserMessage = &CursorDaemonQueuedUserMessageEdit{Text: req.Text}
			}
			resp, err := cl.EditQueuedTurn(r.Context(), ereq)
			if err != nil {
				writeCursorDaemonError(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "edit", "result": resp})
		default:
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "action must be hold, cancel, reorder, or edit"})
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleCursorDaemonInteractions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sup := getCursorDaemonSup()
	sidFilter := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sidFilter != "" && sup.Client() != nil {
		_ = sup.WatchSessionInteractions(context.Background(), sidFilter)
	}
	bySession := sup.AllPendingInteractions()
	if sidFilter != "" {
		filtered := map[string][]CursorDaemonPendingInteraction{}
		if list := bySession[sidFilter]; len(list) > 0 {
			filtered[sidFilter] = list
		}
		bySession = filtered
	}
	type flatInteraction struct {
		SessionID   string                         `json:"sessionId"`
		Kind        string                         `json:"kind"`
		Interaction CursorDaemonPendingInteraction `json:"interaction"`
	}
	flat := make([]flatInteraction, 0)
	sids := make([]string, 0, len(bySession))
	for s := range bySession {
		sids = append(sids, s)
	}
	sort.Strings(sids)
	for _, s := range sids {
		for _, it := range bySession[s] {
			flat = append(flat, flatInteraction{SessionID: s, Kind: it.Kind(), Interaction: it})
		}
	}
	writeJSON(w, map[string]any{
		"bySession": bySession,
		"pending":   flat,
		"count":     len(flat),
	})
}

func handleCursorDaemonRespond(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		SocketPath             string                              `json:"socketPath"`
		SessionID              string                              `json:"sessionId"`
		InteractionID          string                              `json:"interactionId"`
		Kind                   string                              `json:"kind"`
		QueryID                uint32                              `json:"queryId"`
		Approved               bool                                `json:"approved"`
		Reason                 string                              `json:"reason"`
		PlanURI                string                              `json:"planUri"`
		Answers                []CursorDaemonAskQuestionAnswer     `json:"answers"`
		Allowlist              []string                            `json:"allowlist"`
		Response               *CursorDaemonInteractionResponse    `json:"response"`
		ExecApprovalResult     *CursorDaemonApprovalResult         `json:"execApprovalResult"`
		McpElicitationResponse *CursorDaemonMcpElicitationResponse `json:"mcpElicitationResponse"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.InteractionID = strings.TrimSpace(req.InteractionID)
	if req.SessionID == "" || req.InteractionID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId and interactionId are required"})
		return
	}

	var rpcReq *CursorDaemonRespondToInteractionRequest
	if req.Response != nil || req.ExecApprovalResult != nil || req.McpElicitationResponse != nil {
		rpcReq = &CursorDaemonRespondToInteractionRequest{
			SessionID:           req.SessionID,
			InteractionID:       req.InteractionID,
			InteractionResponse: req.Response,
			ExecApproval:        req.ExecApprovalResult,
			McpElicitation:      req.McpElicitationResponse,
		}
	} else {
		switch strings.ToLower(strings.TrimSpace(req.Kind)) {
		case "ask_question", "askquestion":
			rpcReq = NewCursorDaemonAskQuestionReply(req.SessionID, req.InteractionID, req.QueryID, req.Answers)
		case "create_plan", "createplan":
			rejectErr := ""
			if !req.Approved {
				rejectErr = firstOf(req.Reason, "User rejected plan")
			}
			rpcReq = NewCursorDaemonCreatePlanReply(req.SessionID, req.InteractionID, req.QueryID, req.PlanURI, rejectErr)
		case "switch_mode", "switchmode":
			rpcReq = NewCursorDaemonSwitchModeReply(req.SessionID, req.InteractionID, req.QueryID, req.Approved, req.Reason)
		case "mcp_auth", "mcpauth":
			rpcReq = NewCursorDaemonMcpAuthReply(req.SessionID, req.InteractionID, req.QueryID, req.Approved, req.Reason)
		case "exec_approval", "execapproval", "":
			rpcReq = NewCursorDaemonExecApprovalReply(req.SessionID, req.InteractionID, req.Approved, req.Reason, req.Allowlist)
		default:
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "unsupported interaction kind"})
			return
		}
	}

	sup := getCursorDaemonSup()
	if strings.TrimSpace(req.SocketPath) == "" && sup.Client() != nil {
		resp, err := sup.RespondToInteraction(r.Context(), rpcReq)
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		publishV3("needs-you", "", nil)
		writeJSON(w, map[string]any{"ok": true, "result": resp})
		return
	}
	cl, _, cleanup, err := cursorDaemonClientForRequest(r.Context(), req.SocketPath)
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	defer cleanup()
	resp, err := cl.RespondToInteraction(r.Context(), rpcReq)
	if err != nil {
		writeCursorDaemonError(w, err)
		return
	}
	publishV3("needs-you", "", nil)
	writeJSON(w, map[string]any{"ok": true, "result": resp})
}

func handleCursorDaemonRestoreCheckpoints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		SocketPath    string `json:"socketPath"`
		SessionID     string `json:"sessionId"`
		BaseTurnCount uint32 `json:"baseTurnCount"`
		DryRun        bool   `json:"dryRun"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId is required"})
		return
	}
	cl, _, cleanup, err := cursorDaemonClientForRequest(r.Context(), req.SocketPath)
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	defer cleanup()
	resp, err := cl.RestoreFileCheckpoints(r.Context(), &CursorDaemonRestoreCheckpointsRequest{
		SessionID:     req.SessionID,
		BaseTurnCount: req.BaseTurnCount,
		DryRun:        req.DryRun,
	})
	if err != nil {
		writeCursorDaemonError(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "result": resp})
}

// ── Track 4 HTTP Handlers: OpenCode P1 & Pi P1 ──

func resolveOpencodeTarget(ctx context.Context, id string) (drv *opencodeHTTPDriver, cl *opencodeHTTPClient, rawSID string, err error) {
	id = strings.TrimSpace(id)
	if orchMgr != nil && id != "" {
		if d, derr := orchMgr.OpencodeDriver(id); derr == nil && d != nil {
			c, sid, cerr := d.ensureServer(ctx)
			if cerr != nil {
				return nil, nil, "", cerr
			}
			return d, c, sid, nil
		}
	}
	if id != "" {
		if c, raw, cerr := opencodeHTTP.ClientFor(id); cerr == nil && c != nil {
			return nil, c, raw, nil
		}
	}
	// Global queries without an explicit id pick the first active driven or watched OpenCode server.
	if id == "" {
		if orchMgr != nil {
			if d := orchMgr.AnyOpencodeDriver(); d != nil {
				if c, sid, cerr := d.ensureServer(ctx); cerr == nil {
					return d, c, sid, nil
				}
			}
		}
		opencodeHTTP.mu.Lock()
		for _, srv := range opencodeHTTP.servers {
			if srv != nil && srv.Client != nil {
				cl = srv.Client.withPreferReply()
				break
			}
		}
		opencodeHTTP.mu.Unlock()
		if cl != nil {
			return nil, cl, "", nil
		}
	}
	return nil, nil, "", errOpencodeHTTPNotActive
}

func handleOpencodeGlobalHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, cl, _, err := resolveOpencodeTarget(r.Context(), r.URL.Query().Get("id"))
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	raw, err := cl.GlobalHealth(r.Context())
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "health": raw})
}

func handleOpencodeTUIPublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID         string         `json:"id"`
		Type       string         `json:"type"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
		return
	}
	if strings.TrimSpace(req.Type) == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "type is required"})
		return
	}
	_, cl, _, err := resolveOpencodeTarget(r.Context(), req.ID)
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	if err := cl.TUIPublish(r.Context(), strings.TrimSpace(req.Type), req.Properties); err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func handleOpencodeVCS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, cl, _, err := resolveOpencodeTarget(r.Context(), r.URL.Query().Get("id"))
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	raw, err := cl.VCS(r.Context())
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "vcs": raw})
}

func handleOpencodeFileStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_, cl, _, err := resolveOpencodeTarget(r.Context(), r.URL.Query().Get("id"))
	if err != nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	raw, err := cl.FileStatus(r.Context())
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "files": raw})
}

func handleOpencodeSessionRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/opencode/session/")
	if rest == "" || strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid opencode session path"})
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) > 2 || parts[0] == "" || (len(parts) == 2 && parts[1] == "") {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid opencode session path"})
		return
	}
	id := parts[0]
	sub := ""
	if len(parts) == 2 {
		sub = parts[1]
	}
	drv, cl, rawSID, err := resolveOpencodeTarget(r.Context(), id)
	if err != nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	switch {
	case sub == "" && r.Method == http.MethodDelete:
		if err := cl.DeleteSession(r.Context(), rawSID); err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "deleted": rawSID})
	case sub == "" && r.Method == http.MethodPatch:
		var req struct {
			Title string `json:"title"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		info, err := cl.UpdateSession(r.Context(), rawSID, strings.TrimSpace(req.Title))
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "session": info})
	case sub == "diff" && r.Method == http.MethodGet:
		diffs, err := cl.Diff(r.Context(), rawSID, r.URL.Query().Get("messageId"))
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if diffs == nil {
			diffs = []opencodeFileDiff{}
		}
		writeJSON(w, map[string]any{"diffs": diffs})
	case sub == "todo" && r.Method == http.MethodGet:
		var todos []opencodeTodoItem
		if drv != nil {
			todos, err = drv.Todo(r.Context())
		} else {
			todos, err = cl.Todo(r.Context(), rawSID)
		}
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if todos == nil {
			todos = []opencodeTodoItem{}
		}
		writeJSON(w, map[string]any{"todos": todos})
	case sub == "children" && r.Method == http.MethodGet:
		children, err := cl.SessionChildren(r.Context(), rawSID)
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if children == nil {
			children = []opencodeHTTPSessionInfo{}
		}
		writeJSON(w, map[string]any{"children": children})
	case sub == "shell" && r.Method == http.MethodPost:
		if belowAdmin(r) {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "admin required for opencode shell"})
			return
		}
		if code, gerr := wave5CheckSendAllowed(id); gerr != nil {
			writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
			return
		}
		var req struct {
			Command string `json:"command"`
			Agent   string `json:"agent"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		if strings.TrimSpace(req.Command) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "command is required"})
			return
		}
		var raw json.RawMessage
		if drv != nil {
			raw, err = drv.Shell(r.Context(), req.Command)
		} else {
			raw, err = cl.Shell(r.Context(), rawSID, opencodeShellRequest{
				Agent:   firstOf(strings.TrimSpace(req.Agent), "build"),
				Command: req.Command,
			})
		}
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "result": raw})
	case sub == "command" && r.Method == http.MethodPost:
		if code, gerr := wave5CheckSendAllowed(id); gerr != nil {
			writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
			return
		}
		var req struct {
			Command   string `json:"command"`
			Arguments string `json:"arguments"`
			Agent     string `json:"agent"`
			Model     string `json:"model"`
			Variant   string `json:"variant"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		if strings.TrimSpace(req.Command) == "" {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "command is required"})
			return
		}
		var raw json.RawMessage
		if drv != nil {
			raw, err = drv.SendCommand(r.Context(), req.Command, req.Arguments)
		} else {
			raw, err = cl.SendCommand(r.Context(), rawSID, opencodeCommandRequest{
				Command:   req.Command,
				Arguments: req.Arguments,
				Agent:     req.Agent,
				Model:     req.Model,
				Variant:   req.Variant,
			})
		}
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "result": raw})
	default:
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "unknown opencode session action"})
	}
}

func handlePiSessionRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/pi/session/")
	if rest == "" || strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "expected /api/pi/session/{id}/{action}"})
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "expected /api/pi/session/{id}/{action}"})
		return
	}
	id, action := parts[0], parts[1]

	var drv *piDriver
	if orchMgr != nil {
		drv, _ = orchMgr.PiDriver(id)
	}
	watched := piExt.Active(id)
	if drv == nil && !watched {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "pi session is not active"})
		return
	}

	var body struct {
		Kind          string `json:"kind"`
		Text          string `json:"text"`
		Name          string `json:"name"`
		Command       string `json:"command"`
		ParentSession string `json:"parentSession"`
		Mode          string `json:"mode"`
		Enabled       *bool  `json:"enabled"`
		Provider      string `json:"provider"`
		ModelID       string `json:"modelId"`
		Level         string `json:"level"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
	}

	if drv != nil {
		switch action {
		case "clone":
			raw, err := drv.Clone(r.Context())
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "clone", "result": raw})
		case "new-session":
			cancelled, err := drv.NewSession(r.Context(), body.ParentSession)
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "new-session", "cancelled": cancelled})
		case "name":
			if err := drv.SetSessionName(r.Context(), firstOf(body.Name, body.Text)); err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "name", "name": firstOf(body.Name, body.Text)})
		case "bash":
			if belowAdmin(r) {
				writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "admin required for pi bash"})
				return
			}
			if code, gerr := wave5CheckSendAllowed(id); gerr != nil {
				writeJSONStatus(w, code, map[string]any{"error": gerr.Error()})
				return
			}
			raw, streamed, err := drv.Bash(r.Context(), firstOf(body.Command, body.Text))
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "bash", "result": raw, "streamed": streamed})
		case "steering-mode":
			if err := drv.SetSteeringMode(r.Context(), body.Mode); err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "steering-mode", "mode": body.Mode})
		case "follow-up-mode":
			if err := drv.SetFollowUpMode(r.Context(), body.Mode); err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "follow-up-mode", "mode": body.Mode})
		case "auto-compaction":
			if body.Enabled == nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "enabled is required"})
				return
			}
			if err := drv.SetAutoCompaction(r.Context(), *body.Enabled); err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "auto-compaction", "enabled": *body.Enabled})
		case "auto-retry":
			if body.Enabled == nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "enabled is required"})
				return
			}
			if err := drv.SetAutoRetry(r.Context(), *body.Enabled); err != nil {
				orchWriteErr(w, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true, "action": "auto-retry", "enabled": *body.Enabled})
		case "command":
			kind := strings.ToLower(strings.TrimSpace(firstOf(body.Kind, "steer")))
			switch kind {
			case "abort":
				if err := drv.Interrupt(); err != nil {
					orchWriteErr(w, err)
					return
				}
			case "set_session_name":
				if err := drv.SetSessionName(r.Context(), firstOf(body.Name, body.Text)); err != nil {
					orchWriteErr(w, err)
					return
				}
			case "set_thinking_level":
				if err := drv.SetThinkingLevel(firstOf(body.Level, body.Text)); err != nil {
					orchWriteErr(w, err)
					return
				}
			case "set_model":
				spec := firstOf(body.ModelID, body.Text)
				if body.Provider != "" && body.ModelID != "" {
					spec = body.Provider + "/" + body.ModelID
				}
				if err := drv.SetModel(spec); err != nil {
					orchWriteErr(w, err)
					return
				}
			default:
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "unsupported driven command kind"})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "via": "pi-rpc", "kind": kind})
		default:
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "unknown pi session action"})
		}
		return
	}

	// Watched Pi session via pi-ext poll queue.
	kind := action
	if action == "command" {
		kind = strings.ToLower(strings.TrimSpace(firstOf(body.Kind, "steer")))
	}
	switch kind {
	case "steer", "follow_up", "abort", "compact", "set_model", "set_thinking_level", "set_session_name", "name":
		if kind == "name" {
			kind = "set_session_name"
		}
		ok := piExt.EnqueueCommand(id, piExtMsg{
			Kind:     kind,
			Text:     body.Text,
			Provider: body.Provider,
			ModelID:  body.ModelID,
			Level:    firstOf(body.Level, body.Text),
			Name:     firstOf(body.Name, body.Text),
		})
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "watched pi session not active"})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "via": "pi-ext", "kind": kind})
	default:
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "unsupported watched pi action"})
	}
}

// ── Track 5: Wave 5 aggregate & per-session capabilities ──

type ThreadWave5Cap struct {
	ClaudeUDSReady    bool                   `json:"claudeUdsReady,omitempty"`
	ClaudeLiveStatus  string                 `json:"claudeLiveStatus,omitempty"`
	ClaudeLiveName    string                 `json:"claudeLiveName,omitempty"`
	CodexHooksActive  bool                   `json:"codexHooksActive,omitempty"`
	CodexBridgeActive bool                   `json:"codexBridgeActive,omitempty"`
	CodexWakeEligible bool                   `json:"codexWakeEligible,omitempty"`
	CursorDaemonLive  bool                   `json:"cursorDaemonLive,omitempty"`
	CursorGlassHooks  *CursorGlassHookCaps   `json:"cursorGlassHooks,omitempty"`
	CursorPersist     []CursorPersistSession `json:"cursorPersist,omitempty"`
	ModelConfig       []acpConfigOption      `json:"modelConfig,omitempty"`
	OpencodeVCSBranch string                 `json:"opencodeVcsBranch,omitempty"`
	OpencodeTodoCount int                    `json:"opencodeTodoCount,omitempty"`
	Transports        []string               `json:"transports,omitempty"`
}

func buildThreadWave5Cap(tool Tool, rawID string, drv any, paneSendable bool) *ThreadWave5Cap {
	cap := &ThreadWave5Cap{}
	switch tool {
	case ToolClaude:
		if live, ok := lookupClaudeLiveCached(rawID, ""); ok {
			cap.ClaudeUDSReady = live.MessagingReady
			cap.ClaudeLiveStatus = live.Status
			cap.ClaudeLiveName = live.Name
		}
		if paneSendable {
			if cap.ClaudeUDSReady {
				cap.Transports = []string{"tmux", "claude-uds"}
			} else {
				cap.Transports = []string{"tmux"}
			}
		} else if cap.ClaudeUDSReady {
			cap.Transports = []string{"claude-uds"}
		}
	case ToolCodex:
		if _, ok := getCodexHookMgr().SessionState(rawID); ok {
			cap.CodexHooksActive = true
		}
		for _, b := range codexBridgeSnapshotCached() {
			if b.Status != nil && (b.Status.ThreadID == rawID || rawID == "") {
				cap.CodexBridgeActive = true
				break
			}
		}
		cap.CodexWakeEligible = CodexHookIsValidUUID(rawID)
		var tr []string
		if cap.CodexBridgeActive {
			tr = append(tr, "codex-bridge")
		}
		if cap.CodexHooksActive {
			tr = append(tr, "codex-hooks-followup")
		}
		if cap.CodexWakeEligible {
			tr = append(tr, "codex-desktop-wake")
		}
		cap.Transports = tr
	case ToolCursor:
		gh := CursorGlassHookCapabilities()
		cap.CursorGlassHooks = &gh
		cap.CursorDaemonLive = getCursorDaemonSup().Client() != nil
		if ad, ok := drv.(*acpDriver); ok && ad != nil {
			cap.ModelConfig = ad.acpModelConfigOptions()
		}
		if persist := cursorPersistSessionsCached(); len(persist) > 0 {
			cap.CursorPersist = persist
		}
	case ToolOpencode:
		if od, ok := drv.(*opencodeHTTPDriver); ok && od != nil {
			cap.OpencodeVCSBranch = od.VCSBranch()
			cap.OpencodeTodoCount = len(od.CachedTodos())
		}
	}
	return cap
}

func handleWave5Capabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	claudeLive := claudeLiveSnapshotCached()
	udsReady := 0
	for _, s := range claudeLive {
		if s.MessagingReady {
			udsReady++
		}
	}
	cowork, _ := claudeCoworkSnapshotCached()
	workers, _ := ReadClaudeDaemonRoster(getWave5ClaudeTmpDir(), os.Getuid())

	hm := getCodexHookMgr()
	bridges := codexBridgeSnapshotCached()
	sup := getCursorDaemonSup()
	rt, _ := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{})
	var daemonCaps *CursorDaemonCapabilities
	if info := sup.DaemonInfo(); info != nil {
		c := CursorDaemonCapabilitiesFromInfo(info)
		daemonCaps = &c
	} else if rt != nil {
		c := rt.Capabilities
		daemonCaps = &c
	}
	pendingCursor := 0
	for _, list := range sup.AllPendingInteractions() {
		pendingCursor += len(list)
	}

	writeJSON(w, map[string]any{
		"claude": map[string]any{
			"udsLiveSessions":    len(claudeLive),
			"udsReadyCount":      udsReady,
			"daemonWorkersCount": len(workers),
			"coworkSessionCount": len(cowork),
			"deepLinksSupported": true,
		},
		"codex": map[string]any{
			"hooks":                  ReadCodexHooksStatus(getWave5CodexHooksPath()),
			"pendingHookPermissions": len(hm.PendingPermissions()),
			"liveHookSessions":       len(hm.SessionStates()),
			"bridgesCount":           len(bridges),
			"wakeSupported":          true,
		},
		"cursor": map[string]any{
			"daemonRunning":            sup.Client() != nil,
			"runtime":                  rt,
			"daemonCapabilities":       daemonCaps,
			"pendingInteractionsCount": pendingCursor,
			"persistSessions":          DiscoverCursorPersistSessions(),
			"glassHooks":               CursorGlassHookCapabilities(),
		},
		"opencode": map[string]any{
			"sseEvents": []string{"todo.updated", "session.compacted", "vcs.branch.updated"},
			"endpoints": []string{"diff", "todo", "children", "shell", "command", "delete", "patch", "global/health", "tui/publish", "vcs", "file/status"},
		},
		"pi": map[string]any{
			"watchedCommands":   []string{"steer", "follow_up", "abort", "compact", "set_model", "set_thinking_level", "set_session_name"},
			"watchedEvents":     []string{"session_tree", "model_select", "thinking_level_select", "session_info_changed", "agent_start", "agent_end", "agent_settled", "session_compact", "user_bash"},
			"drivenRpcCommands": []string{"clone", "new_session", "set_session_name", "bash", "set_steering_mode", "set_follow_up_mode", "set_auto_compaction", "set_auto_retry"},
		},
	})
}
