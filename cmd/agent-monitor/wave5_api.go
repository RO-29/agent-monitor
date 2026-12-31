package main

import (
	"bytes"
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
		} else if errors.Is(err, errCodexQueuedWakeFailed) || ctx.Err() != nil {
			return false, "", err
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
			OnInteractionChange: func(sessionID string, list []CursorDaemonPendingInteraction) {
				syncManagedCursorInteractions(sessionID, list)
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
	all := allCursorDaemonPendingInteractions()
	if len(all) == 0 {
		return nil
	}
	out := make([]NeedsYouItem, 0, len(all))
	for _, entry := range all {
		a, fallbackTitle := cursorDaemonInteractionToApproval(entry.SessionID, entry.Interaction, entry.FirstSeenMs)
		out = append(out, NeedsYouItem{
			Kind:       "approval",
			Key:        a.ID,
			SessionID:  a.SessionID,
			Agent:      string(ToolCursor),
			Cwd:        a.Cwd,
			Title:      firstOf(sessionTitle(a.SessionID), fallbackTitle),
			At:         a.CreatedAt,
			Answerable: true,
			Approval:   a,
		})
	}
	return out
}

var managedCursorInteractions = struct {
	mu           sync.Mutex
	pending      map[string][]CursorDaemonPendingInteraction
	firstSeen    map[string]int64
	notifiedSnap map[string]*Approval
}{
	pending:      map[string][]CursorDaemonPendingInteraction{},
	firstSeen:    map[string]int64{},
	notifiedSnap: map[string]*Approval{},
}

func syncManagedCursorInteractions(sessionID string, raw []CursorDaemonPendingInteraction) {
	list := make([]CursorDaemonPendingInteraction, 0, len(raw))
	currSet := make(map[string]bool, len(raw))
	for _, it := range raw {
		if strings.TrimSpace(it.InteractionID) == "" || currSet[it.InteractionID] {
			continue
		}
		currSet[it.InteractionID] = true
		list = append(list, it)
	}
	type emitItem struct {
		pairKey   string
		it        CursorDaemonPendingInteraction
		firstSeen int64
		isNew     bool
	}
	type resolveItem struct {
		pairKey string
		snap    *Approval
	}
	now := time.Now().UnixMilli()
	var toEmit []emitItem
	var toResolve []resolveItem

	managedCursorInteractions.mu.Lock()
	prev := managedCursorInteractions.pending[sessionID]
	prevByID := make(map[string]CursorDaemonPendingInteraction, len(prev))
	for _, old := range prev {
		prevByID[old.InteractionID] = old
	}
	if len(list) == 0 {
		delete(managedCursorInteractions.pending, sessionID)
	} else {
		managedCursorInteractions.pending[sessionID] = list
	}
	for _, it := range list {
		pairKey := sessionID + ":" + it.InteractionID
		ts := managedCursorInteractions.firstSeen[pairKey]
		if ts == 0 {
			ts = now
			managedCursorInteractions.firstSeen[pairKey] = ts
		}
		old, had := prevByID[it.InteractionID]
		if !had {
			toEmit = append(toEmit, emitItem{pairKey: pairKey, it: it, firstSeen: ts, isNew: true})
		} else if !cursorDaemonInteractionEqual(old, it) {
			toEmit = append(toEmit, emitItem{pairKey: pairKey, it: it, firstSeen: ts, isNew: false})
		}
	}
	for _, old := range prev {
		if currSet[old.InteractionID] {
			continue
		}
		pairKey := sessionID + ":" + old.InteractionID
		snap := managedCursorInteractions.notifiedSnap[pairKey]
		delete(managedCursorInteractions.firstSeen, pairKey)
		delete(managedCursorInteractions.notifiedSnap, pairKey)
		toResolve = append(toResolve, resolveItem{pairKey: pairKey, snap: snap})
	}
	managedCursorInteractions.mu.Unlock()

	for _, ei := range toEmit {
		a, _ := cursorDaemonInteractionToApproval(sessionID, ei.it, ei.firstSeen)
		managedCursorInteractions.mu.Lock()
		stillPresent := managedCursorInteractions.firstSeen[ei.pairKey] != 0
		if stillPresent {
			managedCursorInteractions.notifiedSnap[ei.pairKey] = copyApproval(a)
		}
		managedCursorInteractions.mu.Unlock()
		if !stillPresent {
			continue
		}
		if ei.isNew {
			notifyWatchedApproval(a)
		}
		publishV3("approval", "approval", a)
	}
	for _, ri := range toResolve {
		fullID := "cursor-daemon:" + ri.pairKey
		if notifier != nil {
			notifier.Resolve(fullID)
		}
		snap := resolvedCursorDaemonSnapshot(ri.snap, fullID, sessionID, "resolved", "", "", now)
		publishV3("approval-done", "approval", snap)
	}
	thCacheVer.Add(1)
	publishV3("needs-you", "", nil)
	wakeThreadPush()
}

func evictManagedCursorInteraction(sessionID, interactionID, finalState, decidedBy, msg string) bool {
	pairKey := sessionID + ":" + interactionID
	now := time.Now().UnixMilli()
	var snap *Approval
	removed := false

	managedCursorInteractions.mu.Lock()
	list := managedCursorInteractions.pending[sessionID]
	kept := make([]CursorDaemonPendingInteraction, 0, len(list))
	for _, it := range list {
		if it.InteractionID == interactionID {
			removed = true
			continue
		}
		kept = append(kept, it)
	}
	if len(kept) == 0 {
		delete(managedCursorInteractions.pending, sessionID)
	} else {
		managedCursorInteractions.pending[sessionID] = kept
	}
	if s := managedCursorInteractions.notifiedSnap[pairKey]; s != nil {
		snap = s
		removed = true
	}
	if managedCursorInteractions.firstSeen[pairKey] != 0 {
		removed = true
	}
	delete(managedCursorInteractions.firstSeen, pairKey)
	delete(managedCursorInteractions.notifiedSnap, pairKey)
	managedCursorInteractions.mu.Unlock()

	if removed {
		fullID := "cursor-daemon:" + pairKey
		if notifier != nil {
			notifier.Resolve(fullID)
		}
		out := resolvedCursorDaemonSnapshot(snap, fullID, sessionID, firstOf(finalState, "resolved"), decidedBy, msg, now)
		thCacheVer.Add(1)
		publishV3("approval-done", "approval", out)
		publishV3("needs-you", "", nil)
		wakeThreadPush()
	}
	return removed
}

func allCursorDaemonPendingInteractions() []cursorDaemonWatchedItem {
	seen := map[string]bool{}
	var out []cursorDaemonWatchedItem
	now := time.Now().UnixMilli()

	sup := getCursorDaemonSup()
	managedSock := ""
	if cl := sup.Client(); cl != nil {
		managedSock = filepath.Clean(cl.SocketPath())
	}
	managedAll := sup.AllPendingInteractions()
	managedPairs := map[string]bool{}
	managedCursorInteractions.mu.Lock()
	for sessionID, list := range managedAll {
		for _, item := range list {
			pair := sessionID + ":" + item.InteractionID
			managedPairs[pair] = true
			if seen[pair] {
				continue
			}
			seen[pair] = true
			ts := managedCursorInteractions.firstSeen[pair]
			if ts == 0 {
				ts = now
				managedCursorInteractions.firstSeen[pair] = ts
			}
			out = append(out, cursorDaemonWatchedItem{
				SocketPath:  managedSock,
				SessionID:   sessionID,
				Interaction: item,
				FirstSeenMs: ts,
				Managed:     true,
			})
		}
	}
	for pair := range managedCursorInteractions.firstSeen {
		if !managedPairs[pair] {
			delete(managedCursorInteractions.firstSeen, pair)
			delete(managedCursorInteractions.notifiedSnap, pair)
		}
	}
	managedCursorInteractions.mu.Unlock()

	for _, entry := range cursorHostInteractions.All() {
		pair := entry.SessionID + ":" + entry.Interaction.InteractionID
		if seen[pair] {
			continue
		}
		seen[pair] = true
		out = append(out, entry)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].FirstSeenMs != out[j].FirstSeenMs {
			return out[i].FirstSeenMs < out[j].FirstSeenMs
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].Interaction.InteractionID < out[j].Interaction.InteractionID
	})
	return out
}

func findCursorDaemonPendingInteractionForSocket(sockPath, sessionID, interactionID string) (*cursorDaemonWatchedItem, bool) {
	clean := ""
	if strings.TrimSpace(sockPath) != "" {
		clean = filepath.Clean(strings.TrimSpace(sockPath))
	}
	sup := getCursorDaemonSup()
	managedSock := ""
	if cl := sup.Client(); cl != nil {
		managedSock = filepath.Clean(cl.SocketPath())
	}
	if clean == "" || (managedSock != "" && clean == managedSock) {
		for _, it := range sup.PendingInteractions(sessionID) {
			if it.InteractionID == interactionID {
				managedCursorInteractions.mu.Lock()
				ts := managedCursorInteractions.firstSeen[sessionID+":"+interactionID]
				managedCursorInteractions.mu.Unlock()
				cp := it
				return &cursorDaemonWatchedItem{
					SocketPath:  managedSock,
					SessionID:   sessionID,
					Interaction: cp,
					FirstSeenMs: ts,
					Managed:     true,
				}, true
			}
		}
		if clean != "" && managedSock != "" && clean == managedSock {
			return nil, false
		}
	}
	return cursorHostInteractions.FindForSocket(clean, sessionID, interactionID)
}

func findCursorDaemonPendingInteraction(sessionID, interactionID string) (*cursorDaemonWatchedItem, bool) {
	return findCursorDaemonPendingInteractionForSocket("", sessionID, interactionID)
}

func cursorDaemonPendingApprovals() []*Approval {
	all := allCursorDaemonPendingInteractions()
	if len(all) == 0 {
		return nil
	}
	out := make([]*Approval, 0, len(all))
	for _, entry := range all {
		a, _ := cursorDaemonInteractionToApproval(entry.SessionID, entry.Interaction, entry.FirstSeenMs)
		out = append(out, a)
	}
	return out
}

func cursorDaemonApprovalByID(id string) (*Approval, bool) {
	rest, ok := strings.CutPrefix(id, "cursor-daemon:")
	if !ok {
		return nil, false
	}
	sessionID, interactionID, ok := strings.Cut(rest, ":")
	if !ok || sessionID == "" || interactionID == "" {
		return nil, false
	}
	entry, found := findCursorDaemonPendingInteraction(sessionID, interactionID)
	if !found {
		return nil, false
	}
	a, _ := cursorDaemonInteractionToApproval(entry.SessionID, entry.Interaction, entry.FirstSeenMs)
	return a, true
}

func cursorDaemonDerefStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func formatCursorDaemonEnumNote(val, prefix, label string) string {
	v := strings.TrimSpace(val)
	if v == "" {
		return ""
	}
	v = strings.TrimPrefix(v, prefix)
	if v == "" || strings.EqualFold(v, "UNSPECIFIED") {
		return ""
	}
	pretty := strings.ToLower(strings.ReplaceAll(v, "_", " "))
	if label != "" {
		return label + ": " + pretty
	}
	return pretty
}

func collectCursorDaemonNotes(reason *string, reasons []CursorDaemonApprovalReason, smartReason *string, teamControl, hookSource, blockReason string) []string {
	seen := map[string]bool{}
	var notes []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		notes = append(notes, s)
	}
	if sr := cursorDaemonDerefStr(smartReason); sr != "" {
		add("Auto-review: " + sr)
	}
	if r := cursorDaemonDerefStr(reason); r != "" {
		add(r)
	}
	for _, rr := range reasons {
		if t := cursorDaemonDerefStr(rr.Text); t != "" {
			add(t)
			continue
		}
		if note := formatCursorDaemonEnumNote(rr.Kind, "AGENT_HOST_APPROVAL_REASON_KIND_", ""); note != "" {
			if len(rr.Commands) > 0 {
				note += " (" + strings.Join(rr.Commands, ", ") + ")"
			}
			add(note)
		}
	}
	add(formatCursorDaemonEnumNote(blockReason, "AGENT_HOST_APPROVAL_BLOCK_REASON_", "Policy"))
	add(formatCursorDaemonEnumNote(teamControl, "AGENT_HOST_APPROVAL_TEAM_CONTROL_", "Team policy"))
	add(formatCursorDaemonEnumNote(hookSource, "AGENT_HOST_APPROVAL_HOOK_SOURCE_", "Hook"))
	return notes
}

func cursorDaemonReasonsHighRisk(reasons []CursorDaemonApprovalReason, teamControl string) (bool, string) {
	if strings.Contains(strings.ToUpper(teamControl), "BLOCKLIST") {
		return true, "blocked by team policy"
	}
	for _, rr := range reasons {
		k := strings.ToUpper(strings.TrimSpace(rr.Kind))
		switch {
		case strings.Contains(k, "IN_BLOCKLIST"), strings.Contains(k, "IN_TEAM_BLOCKLIST"):
			return true, "command in blocklist"
		case strings.Contains(k, "RECURSIVE_DELETE"), strings.Contains(k, "DELETE_PROTECTION"):
			return true, "protected delete"
		}
	}
	return false, ""
}

func cursorDaemonInteractionToApproval(sessionID string, item CursorDaemonPendingInteraction, firstSeenMs int64) (*Approval, string) {
	sessID := sid(ToolCursor, sessionID)
	key := "cursor-daemon:" + sessionID + ":" + item.InteractionID
	cwd := ""
	if store != nil {
		if s := store.Get(sessID); s != nil {
			cwd = s.Cwd
		}
	}
	if firstSeenMs <= 0 {
		firstSeenMs = time.Now().UnixMilli()
	}
	a := &Approval{
		ID:        key,
		Agent:     string(ToolCursor),
		SessionID: sessID,
		Cwd:       cwd,
		Kind:      "permission",
		ToolName:  "CursorDaemon",
		Input:     map[string]any{"interactionId": item.InteractionID, "turnId": item.TurnID, "kind": item.Kind()},
		Risk:      "medium",
		State:     "pending",
		CreatedAt: firstSeenMs,
	}
	title := "Cursor daemon interaction"

	switch item.Kind() {
	case "askQuestionInteractionQuery":
		a.Kind = "question"
		a.ToolName = "AskQuestion"
		a.Risk = "low"
		q := item.InteractionQuery.AskQuestionInteractionQuery
		if q != nil {
			a.ToolUseID = q.ToolCallID
		}
		if q != nil && q.Args != nil {
			title = firstOf(q.Args.Title, "Cursor question")
			a.Summary = title
			if len(q.Args.Questions) > 0 {
				a.Summary = firstOf(q.Args.Questions[0].Prompt, q.Args.Questions[0].PromptMarkdown, title)
				qs := make([]map[string]any, 0, len(q.Args.Questions))
				for _, qi := range q.Args.Questions {
					opts := make([]map[string]any, 0, len(qi.Options))
					for _, o := range qi.Options {
						opts = append(opts, map[string]any{"id": o.ID, "label": o.Label})
					}
					qs = append(qs, map[string]any{
						"id":          qi.ID,
						"question":    firstOf(qi.Prompt, qi.PromptMarkdown),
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
		a.Risk = "low"
		q := item.InteractionQuery.CreatePlanRequestQuery
		if q != nil {
			a.ToolUseID = q.ToolCallID
		}
		if q != nil && q.Args != nil {
			title = firstOf(q.Args.Name, "Approve Cursor plan")
			a.Plan = q.Args.Plan
			a.Summary = firstOf(q.Args.Overview, clipString(q.Args.Plan, 300), title)
			a.Input["plan"] = q.Args.Plan
			a.Input["overview"] = q.Args.Overview
			a.Input["isProject"] = q.Args.IsProject
			if len(q.Args.Phases) > 0 {
				a.Input["phases"] = q.Args.Phases
			}
			if len(q.Args.Todos) > 0 {
				a.Input["todos"] = q.Args.Todos
			}
		} else {
			title = "Approve Cursor plan"
			a.Summary = title
		}

	case "switchModeRequestQuery":
		a.ToolName = "SwitchMode"
		a.Risk = "low"
		q := item.InteractionQuery.SwitchModeRequestQuery
		if q != nil && q.Args != nil {
			a.ToolUseID = q.Args.ToolCallID
			title = fmt.Sprintf("Switch mode to %s", firstOf(q.Args.TargetModeID, "new mode"))
			a.Summary = firstOf(q.Args.Explanation, title)
			a.Input["targetModeId"] = q.Args.TargetModeID
			if noApprovalsRequested("", q.Args.TargetModeID, "") {
				a.Risk = "high"
				a.RiskReason = "disables approvals"
			}
		} else {
			title = "Switch Cursor mode"
			a.Summary = title
		}

	case "mcpAuthRequestQuery":
		a.ToolName = "McpAuth"
		a.Risk = "medium"
		q := item.InteractionQuery.McpAuthRequestQuery
		if q != nil && q.Args != nil {
			a.ToolUseID = q.Args.ToolCallID
			title = fmt.Sprintf("MCP auth: %s", firstOf(q.Args.ServerIdentifier, "server"))
			a.Summary = firstOf(q.Args.PluginID, title)
			a.Input["serverIdentifier"] = q.Args.ServerIdentifier
		} else {
			title = "Cursor MCP auth"
			a.Summary = title
		}

	case "webSearchRequestQuery":
		a.ToolName = "WebSearch"
		a.Risk = "low"
		title = "Web search"
		var q struct {
			Args struct {
				SearchTerm string `json:"searchTerm"`
				ToolCallID string `json:"toolCallId"`
			} `json:"args"`
		}
		if item.InteractionQuery != nil && len(item.InteractionQuery.WebSearchRequestQuery) > 0 {
			_ = json.Unmarshal(item.InteractionQuery.WebSearchRequestQuery, &q)
		}
		a.ToolUseID = q.Args.ToolCallID
		a.Summary = firstOf(strings.TrimSpace(q.Args.SearchTerm), title)
		if q.Args.SearchTerm != "" {
			a.Input["searchTerm"] = q.Args.SearchTerm
		}

	case "webFetchRequestQuery":
		a.ToolName = "WebFetch"
		title = "Web fetch"
		var q struct {
			Args struct {
				URL        string `json:"url"`
				ToolCallID string `json:"toolCallId"`
			} `json:"args"`
		}
		if item.InteractionQuery != nil && len(item.InteractionQuery.WebFetchRequestQuery) > 0 {
			_ = json.Unmarshal(item.InteractionQuery.WebFetchRequestQuery, &q)
		}
		a.ToolUseID = q.Args.ToolCallID
		a.Summary = firstOf(strings.TrimSpace(q.Args.URL), title)
		if q.Args.URL != "" {
			a.Input["url"] = q.Args.URL
		}
		a.Risk, a.RiskReason = shownRisk("permission", "WebFetch", a.Summary)

	case "execApproval":
		title = "Cursor exec approval"
		if item.ExecApproval != nil {
			a.ToolUseID = item.ExecApproval.ToolCallID
			offered := item.ExecApproval.OfferedAllowlistEntries
			if len(offered) > 0 {
				a.Input["offeredAllowlistEntries"] = append([]string(nil), offered...)
			}
			op := item.ExecApproval.Operation
			switch {
			case op != nil && op.Shell != nil:
				sh := op.Shell
				a.ToolName = "Bash"
				cmd := strings.TrimSpace(sh.Command)
				title = "Run command"
				a.Summary = firstOf(cmd, title)
				a.Input["command"] = sh.Command
				if sh.WorkingDirectory != "" {
					a.Cwd = sh.WorkingDirectory
					a.Input["cwd"] = sh.WorkingDirectory
				}
				if sh.Timeout > 0 {
					a.Input["timeout"] = sh.Timeout
				}
				if sh.IsSandboxEnabled != nil {
					a.Input["sandboxEnabled"] = *sh.IsSandboxEnabled
				}
				a.Notes = collectCursorDaemonNotes(sh.Reason, sh.Reasons, sh.SmartModeApprovalReason, sh.TeamControl, sh.HookSource, "")
				a.Risk, a.RiskReason = shownRisk("permission", "Bash", cmd)
				if hi, why := cursorDaemonReasonsHighRisk(sh.Reasons, sh.TeamControl); hi {
					a.Risk = "high"
					if a.RiskReason == "" {
						a.RiskReason = why
					}
				}
				canAllow := sh.CanAllowlist != nil && *sh.CanAllowlist
				a.AlwaysOK = canAllow && len(offered) > 0 && a.Risk != "high" && !isCompoundShell(sh.Command)

			case op != nil && op.Write != nil:
				wr := op.Write
				if wr.IsNewFile {
					a.ToolName = "Write"
				} else {
					a.ToolName = "Edit"
				}
				title = a.ToolName + " " + firstOf(filepath.Base(wr.Path), "file")
				a.Summary = firstOf(wr.Path, title)
				a.Input["file_path"] = wr.Path
				a.Input["path"] = wr.Path
				a.Input["is_new_file"] = wr.IsNewFile
				if wr.DiffString != "" {
					a.Input["diff_string"] = wr.DiffString
				}
				if wr.Before != nil {
					a.Input["old_string"] = *wr.Before
				}
				if wr.After != nil {
					a.Input["new_string"] = *wr.After
					if wr.IsNewFile {
						a.Input["content"] = *wr.After
					}
				}
				if wr.Reason != "" {
					a.Input["reason"] = wr.Reason
				}
				if wr.BlockReason != "" {
					a.Input["block_reason"] = wr.BlockReason
				}
				var wReason *string
				if wr.Reason != "" {
					r := wr.Reason
					wReason = &r
				}
				a.Notes = collectCursorDaemonNotes(wReason, nil, nil, "", "", wr.BlockReason)
				a.Risk, a.RiskReason = shownRisk("permission", a.ToolName, wr.Path)
				br := strings.ToUpper(wr.BlockReason)
				if strings.Contains(br, "PROTECTED_CONFIG") {
					a.Risk = "high"
					a.RiskReason = "writes protected config"
				} else if strings.Contains(br, "OUT_OF_WORKSPACE") {
					a.Risk = "high"
					a.RiskReason = "writes outside workspace"
				}
				a.AlwaysOK = len(offered) > 0 && a.Risk != "high"

			case op != nil && op.Read != nil:
				rd := op.Read
				a.ToolName = "Read"
				title = "Read " + firstOf(filepath.Base(rd.Path), "file")
				a.Summary = firstOf(rd.Path, title)
				a.Input["file_path"] = rd.Path
				a.Input["path"] = rd.Path
				a.Notes = collectCursorDaemonNotes(rd.Reason, rd.Reasons, nil, rd.TeamControl, "", "")
				a.Risk, a.RiskReason = shownRisk("permission", "Read", rd.Path)
				if a.Risk == "low" && (rd.TeamControl != "" || len(rd.Reasons) > 0) {
					a.Risk = "medium"
					a.RiskReason = "reads outside workspace"
				}
				a.AlwaysOK = len(offered) > 0 && a.Risk != "high"

			case op != nil && op.Delete != nil:
				del := op.Delete
				a.ToolName = "Delete"
				title = "Delete " + firstOf(filepath.Base(del.Path), "file")
				a.Summary = firstOf(del.Path, title)
				a.Input["file_path"] = del.Path
				a.Input["path"] = del.Path
				a.Risk = "high"
				a.RiskReason = "deletes file"
				a.AlwaysOK = false

			case op != nil && op.Mcp != nil:
				mc := op.Mcp
				server := firstOf(mc.ProviderIdentifier, mc.Name, "mcp")
				tool := firstOf(mc.ToolName, mc.Name, "tool")
				a.ToolName = "mcp__" + server + "__" + tool
				title = "MCP: " + server + " / " + tool
				a.Summary = firstOf(cursorDaemonDerefStr(mc.ToolTitle), server+" / "+tool)
				a.Input["server"] = server
				a.Input["toolName"] = tool
				if tt := cursorDaemonDerefStr(mc.ToolTitle); tt != "" {
					a.Input["toolTitle"] = tt
				}
				if len(mc.Args) > 0 {
					a.Input["args"] = mc.Args
				}
				a.Notes = collectCursorDaemonNotes(mc.Reason, mc.Reasons, mc.SmartModeApprovalReason, mc.TeamControl, mc.HookSource, "")
				a.Risk, a.RiskReason = shownRisk("permission", a.ToolName, a.Summary)
				if mc.DestructiveHint != nil && *mc.DestructiveHint {
					a.Risk = "high"
					a.RiskReason = "destructive MCP tool"
				} else if hi, why := cursorDaemonReasonsHighRisk(mc.Reasons, mc.TeamControl); hi {
					a.Risk = "high"
					if a.RiskReason == "" {
						a.RiskReason = why
					}
				}
				canAllow := mc.CanAllowlist != nil && *mc.CanAllowlist
				a.AlwaysOK = canAllow && len(offered) > 0 && a.Risk != "high"

			default:
				a.ToolName = "CursorDaemon"
				rawOp := ""
				if op != nil && len(op.Raw) > 0 {
					rawOp = string(op.Raw)
					a.Input["operation"] = rawOp
				}
				a.Summary = firstOf(clipString(rawOp, 300), title)
				a.Risk = "high"
				a.RiskReason = "unclassified operation"
				a.AlwaysOK = false
			}
		}

	case "mcpElicitation":
		a.ToolName = "McpElicitation"
		a.Risk = "medium"
		title = "Cursor MCP elicitation"
		if el := item.McpElicitation; el != nil {
			a.ToolUseID = el.ToolCallID
			server := firstOf(el.ServerName, "mcp")
			tool := firstOf(el.ToolName, "tool")
			title = fmt.Sprintf("MCP elicitation: %s / %s", server, tool)
			a.Input["serverName"] = el.ServerName
			a.Input["toolName"] = el.ToolName
			msg := ""
			if el.Elicitation != nil {
				msg = strings.TrimSpace(el.Elicitation.Message)
				if el.Elicitation.RequestID != "" {
					a.Input["requestId"] = el.Elicitation.RequestID
				}
				if msg != "" {
					a.Input["message"] = msg
				}
				if el.Elicitation.RequestedSchemaJSON != "" {
					a.Input["requestedSchemaJson"] = el.Elicitation.RequestedSchemaJSON
				}
				if msg == "" && len(el.Elicitation.Raw) > 0 {
					msg = clipString(string(el.Elicitation.Raw), 300)
				}
			}
			a.Summary = firstOf(msg, title)
		} else {
			a.Summary = title
		}

	default:
		a.Summary = title
	}
	return a, title
}

func cursorDaemonApprovalReadOnly(a *Approval) bool {
	if a == nil {
		return false
	}
	if approvalStore != nil && approvalStore.approvalReadOnly(a) {
		return true
	}
	if orchMgr != nil && orchMgr.approvalThreadReadOnly(a) {
		return true
	}
	return false
}

func cursorDaemonInteractionMutates(item CursorDaemonPendingInteraction) bool {
	switch item.Kind() {
	case "askQuestionInteractionQuery", "webSearchRequestQuery":
		return false
	case "switchModeRequestQuery":
		if item.InteractionQuery != nil && item.InteractionQuery.SwitchModeRequestQuery != nil && item.InteractionQuery.SwitchModeRequestQuery.Args != nil {
			return planModeRequestsWrite(item.InteractionQuery.SwitchModeRequestQuery.Args.TargetModeID)
		}
		return true
	case "execApproval":
		if item.ExecApproval == nil || item.ExecApproval.Operation == nil {
			return true
		}
		// Never trust shell text heuristics as a read-only security boundary; only explicit file reads are non-mutating.
		return item.ExecApproval.Operation.Read == nil
	default:
		return true
	}
}

func filterOfferedAllowlist(requested, offered []string) ([]string, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	if len(offered) == 0 {
		return nil, errors.New("allowlist is not offered for this interaction")
	}
	allowed := make(map[string]bool, len(offered))
	for _, e := range offered {
		if e != "" {
			allowed[e] = true
		}
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, e := range requested {
		if e == "" || !allowed[e] {
			return nil, fmt.Errorf("allowlist entry %q was not offered by the daemon", e)
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out, nil
}

func finalizeCursorDaemonResolution(sockPath string, managed bool, sessionID, interactionID, status, finalState, decidedBy, msg string) {
	switch status {
	case "",
		CursorDaemonInteractionStatusAccepted,
		CursorDaemonInteractionStatusAlreadyResolved,
		CursorDaemonInteractionStatusNotFound:
		evicted := false
		if managed {
			evicted = evictManagedCursorInteraction(sessionID, interactionID, finalState, decidedBy, msg)
		} else {
			evicted = cursorHostInteractions.EvictOnSocket(sockPath, sessionID, interactionID, finalState, decidedBy, msg)
		}
		if !evicted {
			fullID := "cursor-daemon:" + sessionID + ":" + interactionID
			if notifier != nil {
				notifier.Resolve(fullID)
			}
			thCacheVer.Add(1)
			publishV3("needs-you", "", nil)
			wakeThreadPush()
		}
	}
}

// resolveWave5Approval handles unified resolution for codex-hook:, codex-bridge:, and cursor-daemon: IDs.
func resolveWave5Approval(ctx context.Context, id string, dec approvalDecision) (handled bool, out map[string]any, status int, err error) {
	beh := strings.ToLower(strings.TrimSpace(dec.Behavior))
	opt := strings.TrimSpace(dec.OptionID)
	if strings.HasPrefix(id, "cursor-daemon:") {
		if beh != "" && beh != "allow" && beh != "deny" && opt == "" {
			return true, nil, http.StatusBadRequest, errors.New("behavior must be allow or deny")
		}
		if beh == "deny" && (opt == "allow" || opt == "approve") {
			return true, nil, http.StatusBadRequest, errors.New("contradictory deny behavior and affirmative option")
		}
	}
	allow := beh == "allow" || (beh == "" && (opt == "allow" || opt == "approve"))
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
		target, found := findCursorDaemonPendingInteraction(sessionID, interactionID)
		if !found {
			return true, map[string]any{"error": "cursor-daemon pending interaction not found", "id": id, "elsewhere": true}, http.StatusConflict, errors.New("cursor-daemon pending interaction not found")
		}
		a, _ := cursorDaemonInteractionToApproval(sessionID, target.Interaction, target.FirstSeenMs)
		if dec.ForMinutes != 0 {
			if dec.limited {
				return true, nil, http.StatusForbidden, errors.New("a session window needs admin access; allow once instead")
			}
			return true, nil, http.StatusBadRequest, errors.New("session allow windows are not supported for cursor-daemon interactions")
		}
		if dec.limited && dec.Always {
			return true, nil, http.StatusForbidden, errors.New("always adds a lasting rule and needs admin access; allow once instead")
		}
		if dec.limited && dec.UpdatedInput != nil && a.Kind == "permission" {
			return true, nil, http.StatusForbidden, errors.New("an edited input needs admin access")
		}
		if dec.limited && dec.PlanMode != "" && noApprovalsRequested("", dec.PlanMode, "") {
			return true, nil, http.StatusForbidden, fmt.Errorf("planMode %q disables approvals and needs admin access", dec.PlanMode)
		}
		if dec.limited && allow && target.Interaction.Kind() == "switchModeRequestQuery" &&
			target.Interaction.InteractionQuery != nil &&
			target.Interaction.InteractionQuery.SwitchModeRequestQuery != nil &&
			target.Interaction.InteractionQuery.SwitchModeRequestQuery.Args != nil &&
			noApprovalsRequested("", target.Interaction.InteractionQuery.SwitchModeRequestQuery.Args.TargetModeID, "") {
			return true, nil, http.StatusForbidden, errors.New("switching to a no-approvals mode needs admin access")
		}
		if allow && cursorDaemonApprovalReadOnly(a) {
			if cursorDaemonInteractionMutates(target.Interaction) || (dec.PlanMode != "" && planModeRequestsWrite(dec.PlanMode)) {
				return true, nil, http.StatusForbidden, errors.New("read-only thread cannot approve mutating actions")
			}
		}
		if dec.Always {
			if !allow || target.Interaction.Kind() != "execApproval" {
				return true, nil, http.StatusBadRequest, errors.New("always is only offered for allowed exec approvals")
			}
			if a.Risk == "high" || !a.AlwaysOK {
				return true, nil, http.StatusBadRequest, errors.New("always is not offered for high-risk or disallowed approvals")
			}
		}

		req, buildErr := buildCursorDaemonReplyFromDecision(sessionID, target.Interaction, a, allow, dec)
		if buildErr != nil {
			return true, nil, http.StatusBadRequest, buildErr
		}

		var (
			resp *CursorDaemonRespondToInteractionResponse
			rerr error
		)
		if target.Managed {
			resp, rerr = getCursorDaemonSup().RespondToInteraction(ctx, req)
		} else {
			resp, rerr = cursorHostInteractions.Respond(ctx, target.SocketPath, req)
		}
		if rerr != nil {
			return true, nil, http.StatusBadGateway, rerr
		}

		finalState := "denied"
		if allow {
			finalState = "allowed"
		}
		by := firstOf(dec.Surface, "web")
		switch resp.Status {
		case CursorDaemonInteractionStatusAccepted:
			finalizeCursorDaemonResolution(target.SocketPath, target.Managed, sessionID, interactionID, resp.Status, finalState, by, dec.Message)
			return true, map[string]any{"ok": true, "id": id, "status": resp.Status, "state": finalState}, http.StatusOK, nil
		case CursorDaemonInteractionStatusAlreadyResolved, CursorDaemonInteractionStatusNotFound:
			finalizeCursorDaemonResolution(target.SocketPath, target.Managed, sessionID, interactionID, resp.Status, "resolved", "elsewhere", "")
			return true, map[string]any{"error": "interaction already resolved", "id": id, "status": resp.Status, "elsewhere": true}, http.StatusConflict, errors.New("interaction already resolved")
		default:
			return true, map[string]any{"error": "cursor-daemon rejected interaction response", "id": id, "status": resp.Status}, http.StatusBadGateway, fmt.Errorf("cursor-daemon did not accept response (%s)", resp.Status)
		}
	}
	return false, nil, 0, nil
}

func matchCursorDaemonQuestionOption(opts []CursorDaemonAskQuestionOption, tok string) (string, bool) {
	t := strings.TrimSpace(tok)
	if t == "" {
		return "", false
	}
	for _, o := range opts {
		if o.ID != "" && o.ID == t {
			return o.ID, true
		}
	}
	for _, o := range opts {
		if o.Label != "" && o.Label == t {
			return firstOf(o.ID, o.Label), true
		}
	}
	for _, o := range opts {
		if o.ID != "" && strings.EqualFold(o.ID, t) {
			return o.ID, true
		}
		if o.Label != "" && strings.EqualFold(o.Label, t) {
			return firstOf(o.ID, o.Label), true
		}
	}
	return "", false
}

func buildCursorDaemonAskAnswers(args *CursorDaemonAskQuestionArgs, dec approvalDecision) ([]CursorDaemonAskQuestionAnswer, error) {
	if args == nil || len(args.Questions) == 0 {
		keys := make([]string, 0, len(dec.Answers))
		for k := range dec.Answers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]CursorDaemonAskQuestionAnswer, 0, len(keys))
		for _, k := range keys {
			if v := strings.TrimSpace(dec.Answers[k]); v != "" {
				out = append(out, CursorDaemonAskQuestionAnswer{QuestionID: k, FreeformText: v})
			}
		}
		if len(out) == 0 {
			return nil, errors.New("answers required for a question")
		}
		return out, nil
	}

	out := make([]CursorDaemonAskQuestionAnswer, 0, len(args.Questions))
	for idx, qi := range args.Questions {
		rawVal := ""
		for _, cand := range []string{qi.ID, qi.Prompt, qi.PromptMarkdown, strconv.Itoa(idx)} {
			if cand == "" {
				continue
			}
			if v, ok := dec.Answers[cand]; ok && strings.TrimSpace(v) != "" {
				rawVal = strings.TrimSpace(v)
				break
			}
		}
		if rawVal == "" && idx == 0 && len(args.Questions) == 1 {
			if strings.TrimSpace(dec.OptionID) != "" {
				rawVal = strings.TrimSpace(dec.OptionID)
			} else if strings.TrimSpace(dec.Message) != "" {
				rawVal = strings.TrimSpace(dec.Message)
			}
		}
		if rawVal == "" {
			return nil, fmt.Errorf("answer required for question %q", firstOf(qi.ID, qi.Prompt, strconv.Itoa(idx+1)))
		}
		ans := CursorDaemonAskQuestionAnswer{QuestionID: qi.ID}
		if len(qi.Options) > 0 {
			if oid, ok := matchCursorDaemonQuestionOption(qi.Options, rawVal); ok {
				ans.SelectedOptionIDs = []string{oid}
			} else if qi.AllowMultiple {
				var sel []string
				var free []string
				seenSel := map[string]bool{}
				for _, part := range strings.Split(rawVal, ",") {
					p := strings.TrimSpace(part)
					if p == "" {
						continue
					}
					if oid, ok := matchCursorDaemonQuestionOption(qi.Options, p); ok {
						if !seenSel[oid] {
							seenSel[oid] = true
							sel = append(sel, oid)
						}
					} else {
						free = append(free, p)
					}
				}
				ans.SelectedOptionIDs = sel
				if len(free) > 0 {
					ans.FreeformText = strings.Join(free, ", ")
				}
			} else {
				ans.FreeformText = rawVal
			}
		} else {
			ans.FreeformText = rawVal
		}
		if len(ans.SelectedOptionIDs) == 0 && strings.TrimSpace(ans.FreeformText) == "" {
			return nil, fmt.Errorf("answer required for question %q", firstOf(qi.ID, qi.Prompt, strconv.Itoa(idx+1)))
		}
		out = append(out, ans)
	}
	return out, nil
}

func validateCursorDaemonAskAnswers(args *CursorDaemonAskQuestionArgs, answers []CursorDaemonAskQuestionAnswer) error {
	if len(answers) == 0 {
		return errors.New("answers are required for ask_question")
	}
	qByID := map[string]CursorDaemonAskQuestionItem{}
	if args != nil {
		for _, q := range args.Questions {
			qByID[q.ID] = q
		}
	}
	seenQ := map[string]bool{}
	for _, a := range answers {
		qid := strings.TrimSpace(a.QuestionID)
		if qid == "" {
			return errors.New("answer questionId is required")
		}
		if seenQ[qid] {
			return fmt.Errorf("duplicate answer for question %q", qid)
		}
		seenQ[qid] = true
		if len(a.SelectedOptionIDs) == 0 && strings.TrimSpace(a.FreeformText) == "" {
			return fmt.Errorf("answer for question %q must include selectedOptionIds or freeformText", qid)
		}
		if q, ok := qByID[qid]; ok {
			if !q.AllowMultiple && len(a.SelectedOptionIDs) > 1 {
				return fmt.Errorf("question %q accepts at most one option", qid)
			}
			validOpts := map[string]bool{}
			for _, o := range q.Options {
				if o.ID != "" {
					validOpts[o.ID] = true
				}
			}
			seenOpt := map[string]bool{}
			for _, oid := range a.SelectedOptionIDs {
				if strings.TrimSpace(oid) == "" {
					return fmt.Errorf("blank option id for question %q", qid)
				}
				if seenOpt[oid] {
					return fmt.Errorf("duplicate option %q for question %q", oid, qid)
				}
				seenOpt[oid] = true
				if len(validOpts) > 0 && !validOpts[oid] {
					return fmt.Errorf("unknown option %q for question %q", oid, qid)
				}
			}
		} else if len(qByID) > 0 {
			return fmt.Errorf("unknown questionId %q", qid)
		}
	}
	if args != nil {
		for _, q := range args.Questions {
			if !seenQ[q.ID] {
				return fmt.Errorf("missing answer for question %q", q.ID)
			}
		}
	}
	return nil
}

func buildCursorDaemonReplyFromDecision(sessionID string, item CursorDaemonPendingInteraction, a *Approval, allow bool, dec approvalDecision) (*CursorDaemonRespondToInteractionRequest, error) {
	var qid uint32
	if item.InteractionQuery != nil {
		qid = item.InteractionQuery.ID
	}
	switch item.Kind() {
	case "askQuestionInteractionQuery":
		if !allow {
			return NewCursorDaemonAskQuestionRejectReply(sessionID, item.InteractionID, qid, firstOf(dec.Message, "The user declined to answer.")), nil
		}
		var args *CursorDaemonAskQuestionArgs
		if item.InteractionQuery != nil && item.InteractionQuery.AskQuestionInteractionQuery != nil {
			args = item.InteractionQuery.AskQuestionInteractionQuery.Args
		}
		answers, err := buildCursorDaemonAskAnswers(args, dec)
		if err != nil {
			return nil, err
		}
		return NewCursorDaemonAskQuestionReply(sessionID, item.InteractionID, qid, answers), nil

	case "createPlanRequestQuery":
		planURI := ""
		if dec.UpdatedInput != nil {
			planURI = strings.TrimSpace(str(dec.UpdatedInput["planUri"]))
		}
		if allow {
			return NewCursorDaemonCreatePlanReply(sessionID, item.InteractionID, qid, planURI, ""), nil
		}
		return NewCursorDaemonCreatePlanReply(sessionID, item.InteractionID, qid, "", firstOf(dec.Message, "User rejected plan")), nil

	case "switchModeRequestQuery":
		return NewCursorDaemonSwitchModeReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected mode switch")), nil

	case "mcpAuthRequestQuery":
		return NewCursorDaemonMcpAuthReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected MCP auth")), nil

	case "webSearchRequestQuery":
		return NewCursorDaemonWebSearchReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected web search")), nil

	case "webFetchRequestQuery":
		return NewCursorDaemonWebFetchReply(sessionID, item.InteractionID, qid, allow, firstOf(dec.Message, "User rejected web fetch")), nil

	case "mcpElicitation":
		action := CursorDaemonMcpElicitationDecline
		var content json.RawMessage
		if allow {
			action = CursorDaemonMcpElicitationAccept
			if len(dec.UpdatedInput) > 0 {
				if raw, err := json.Marshal(dec.UpdatedInput); err == nil {
					content = raw
				}
			}
		}
		return NewCursorDaemonMcpElicitationReply(sessionID, item.InteractionID, action, content), nil

	case "execApproval":
		var allowlist []string
		if allow && dec.Always {
			if a == nil || a.Risk == "high" || !a.AlwaysOK || item.ExecApproval == nil || len(item.ExecApproval.OfferedAllowlistEntries) == 0 {
				return nil, errors.New("always is not offered for this approval")
			}
			var err error
			allowlist, err = filterOfferedAllowlist(item.ExecApproval.OfferedAllowlistEntries, item.ExecApproval.OfferedAllowlistEntries)
			if err != nil {
				return nil, err
			}
		}
		return NewCursorDaemonExecApprovalReply(sessionID, item.InteractionID, allow, dec.Message, allowlist), nil

	default:
		return nil, fmt.Errorf("unsupported cursor-daemon interaction kind %q", item.Kind())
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
		CommandID string `json:"commandId"`
		ThreadID  string `json:"threadId"`
		Message   string `json:"message"`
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
	thread := sid(ToolCodex, req.ThreadID)
	if !checkGeneration(w, r, thread) {
		return
	}
	if code, err := wave5CheckSendAllowed(thread); err != nil {
		writeJSONStatus(w, code, map[string]any{"error": err.Error()})
		return
	}
	receipt, err := watchedDelivery(r, thread, req.CommandID, "codex-wake", req.Message, func() (string, error) {
		err := wave5CodexWakeFn(r.Context(), req.ThreadID, req.Message)
		if errors.Is(err, errCodexQueuedWakeFailed) {
			return "codex-wake-pending", nil
		}
		if err != nil {
			return "", &orchHTTPError{http.StatusBadGateway, err.Error()}
		}
		return "queued", nil
	})
	if err != nil {
		orchWriteErr(w, err)
		return
	}
	transport := "codex-desktop-wake"
	if receipt.Mode == "codex-wake-pending" {
		transport = receipt.Mode
	}
	writeJSON(w, map[string]any{"ok": true, "threadId": req.ThreadID, "transport": transport, "receipt": receipt})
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
	pendingCount := len(allCursorDaemonPendingInteractions())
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
			OnInteractionChange: func(sessionID string, list []CursorDaemonPendingInteraction) {
				syncManagedCursorInteractions(sessionID, list)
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
		promptBaseline := captureCursorPromptBaseline(req.SessionID)
		resp, err := cl.SendMessage(r.Context(), sreq)
		if err != nil {
			writeCursorDaemonError(w, err)
			return
		}
		turnID := ""
		if resp != nil {
			turnID = strings.TrimSpace(resp.TurnID)
		}
		recordCursorLivePromptWithBaseline(req.SessionID, turnID, req.Message, 0, time.Now().UnixMilli(), promptBaseline)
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
	all := allCursorDaemonPendingInteractions()
	bySession := map[string][]CursorDaemonPendingInteraction{}
	type flatInteraction struct {
		SessionID   string                         `json:"sessionId"`
		Kind        string                         `json:"kind"`
		Interaction CursorDaemonPendingInteraction `json:"interaction"`
	}
	flat := make([]flatInteraction, 0, len(all))
	for _, entry := range all {
		if sidFilter != "" && entry.SessionID != sidFilter {
			continue
		}
		bySession[entry.SessionID] = append(bySession[entry.SessionID], entry.Interaction)
		flat = append(flat, flatInteraction{
			SessionID:   entry.SessionID,
			Kind:        entry.Interaction.Kind(),
			Interaction: entry.Interaction,
		})
	}
	writeJSON(w, map[string]any{
		"bySession": bySession,
		"pending":   flat,
		"count":     len(flat),
	})
}

func validateRawCursorDaemonInteractionResponse(target CursorDaemonPendingInteraction, ir *CursorDaemonInteractionResponse) (isApproving bool, err error) {
	if target.InteractionQuery == nil {
		return false, errors.New("interaction does not accept an interactionResponse")
	}
	if ir.ID != 0 && ir.ID != target.InteractionQuery.ID {
		return false, fmt.Errorf("response queryId %d does not match pending queryId %d", ir.ID, target.InteractionQuery.ID)
	}
	ir.ID = target.InteractionQuery.ID
	variants := 0
	if ir.AskQuestionInteractionResponse != nil {
		variants++
	}
	if ir.CreatePlanRequestResponse != nil {
		variants++
	}
	if ir.SwitchModeRequestResponse != nil {
		variants++
	}
	if ir.McpAuthRequestResponse != nil {
		variants++
	}
	if ir.WebSearchRequestResponse != nil {
		variants++
	}
	if ir.WebFetchRequestResponse != nil {
		variants++
	}
	if variants != 1 {
		return false, errors.New("interactionResponse must specify exactly one response variant")
	}
	switch target.Kind() {
	case "askQuestionInteractionQuery":
		if ir.AskQuestionInteractionResponse == nil || ir.AskQuestionInteractionResponse.Result == nil {
			return false, errors.New("expected askQuestionInteractionResponse")
		}
		res := ir.AskQuestionInteractionResponse.Result
		n := 0
		if res.Success != nil {
			n++
		}
		if res.Error != nil {
			n++
		}
		if res.Rejected != nil {
			n++
		}
		if res.Async != nil {
			n++
		}
		if n != 1 {
			return false, errors.New("askQuestionInteractionResponse result must specify exactly one case")
		}
		if res.Success != nil {
			var args *CursorDaemonAskQuestionArgs
			if target.InteractionQuery.AskQuestionInteractionQuery != nil {
				args = target.InteractionQuery.AskQuestionInteractionQuery.Args
			}
			if verr := validateCursorDaemonAskAnswers(args, res.Success.Answers); verr != nil {
				return false, verr
			}
			return true, nil
		}
		return res.Async != nil, nil
	case "createPlanRequestQuery":
		if ir.CreatePlanRequestResponse == nil || ir.CreatePlanRequestResponse.Result == nil {
			return false, errors.New("expected createPlanRequestResponse")
		}
		res := ir.CreatePlanRequestResponse.Result
		if (res.Success != nil) == (res.Error != nil) {
			return false, errors.New("createPlanRequestResponse result must specify exactly one of success or error")
		}
		return res.Success != nil, nil
	case "switchModeRequestQuery":
		if ir.SwitchModeRequestResponse == nil || (ir.SwitchModeRequestResponse.Approved != nil) == (ir.SwitchModeRequestResponse.Rejected != nil) {
			return false, errors.New("switchModeRequestResponse must specify exactly one of approved or rejected")
		}
		return ir.SwitchModeRequestResponse.Approved != nil, nil
	case "mcpAuthRequestQuery":
		if ir.McpAuthRequestResponse == nil || (ir.McpAuthRequestResponse.Approved != nil) == (ir.McpAuthRequestResponse.Rejected != nil) {
			return false, errors.New("mcpAuthRequestResponse must specify exactly one of approved or rejected")
		}
		return ir.McpAuthRequestResponse.Approved != nil, nil
	case "webSearchRequestQuery":
		if ir.WebSearchRequestResponse == nil || (ir.WebSearchRequestResponse.Approved != nil) == (ir.WebSearchRequestResponse.Rejected != nil) {
			return false, errors.New("webSearchRequestResponse must specify exactly one of approved or rejected")
		}
		return ir.WebSearchRequestResponse.Approved != nil, nil
	case "webFetchRequestQuery":
		if ir.WebFetchRequestResponse == nil || (ir.WebFetchRequestResponse.Approved != nil) == (ir.WebFetchRequestResponse.Rejected != nil) {
			return false, errors.New("webFetchRequestResponse must specify exactly one of approved or rejected")
		}
		return ir.WebFetchRequestResponse.Approved != nil, nil
	default:
		return false, errors.New("unsupported interaction query kind")
	}
}

func jsonHasNonEmptyValue(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && string(t) != "null" && string(t) != "{}" && string(t) != "[]"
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
	explicitSock := strings.TrimSpace(req.SocketPath)
	if req.SessionID == "" || req.InteractionID == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "sessionId and interactionId are required"})
		return
	}

	target, found := findCursorDaemonPendingInteractionForSocket(explicitSock, req.SessionID, req.InteractionID)
	if !found {
		writeJSONStatus(w, http.StatusConflict, map[string]any{
			"error":     "cursor-daemon pending interaction not found",
			"elsewhere": true,
			"result":    map[string]any{"status": CursorDaemonInteractionStatusNotFound},
		})
		return
	}
	targetApproval, _ := cursorDaemonInteractionToApproval(req.SessionID, target.Interaction, target.FirstSeenMs)
	if req.QueryID == 0 && target.Interaction.InteractionQuery != nil {
		req.QueryID = target.Interaction.InteractionQuery.ID
	}

	limited := callerLevel(r) < LevelAdmin
	readOnly := cursorDaemonApprovalReadOnly(targetApproval)

	rawVariants := 0
	if req.Response != nil {
		rawVariants++
	}
	if req.ExecApprovalResult != nil {
		rawVariants++
	}
	if req.McpElicitationResponse != nil {
		rawVariants++
	}
	if rawVariants > 1 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "specify at most one of response, execApprovalResult, or mcpElicitationResponse"})
		return
	}

	var rpcReq *CursorDaemonRespondToInteractionRequest
	isApproving := req.Approved
	if rawVariants == 1 {
		rpcReq = &CursorDaemonRespondToInteractionRequest{
			SessionID:           req.SessionID,
			InteractionID:       req.InteractionID,
			InteractionResponse: req.Response,
			ExecApproval:        req.ExecApprovalResult,
			McpElicitation:      req.McpElicitationResponse,
		}
		switch {
		case rpcReq.ExecApproval != nil:
			if target.Interaction.Kind() != "execApproval" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "execApprovalResult does not match pending interaction kind"})
				return
			}
			isApproving = rpcReq.ExecApproval.Approved
			answeredByPerson := true
			rpcReq.ExecApproval.AnsweredByThePerson = &answeredByPerson
		case rpcReq.McpElicitation != nil:
			if target.Interaction.Kind() != "mcpElicitation" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "mcpElicitationResponse does not match pending interaction kind"})
				return
			}
			norm, ok := NormalizeCursorDaemonMcpElicitationAction(rpcReq.McpElicitation.Action)
			if !ok {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid mcp elicitation action"})
				return
			}
			rpcReq.McpElicitation.Action = norm
			isApproving = norm == CursorDaemonMcpElicitationAccept
		case rpcReq.InteractionResponse != nil:
			if rpcReq.InteractionResponse.ID == 0 && req.QueryID != 0 {
				rpcReq.InteractionResponse.ID = req.QueryID
			}
			var verr error
			isApproving, verr = validateRawCursorDaemonInteractionResponse(target.Interaction, rpcReq.InteractionResponse)
			if verr != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": verr.Error()})
				return
			}
		}
	} else {
		switch strings.ToLower(strings.TrimSpace(req.Kind)) {
		case "ask_question", "askquestion":
			if target.Interaction.Kind() != "askQuestionInteractionQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not askQuestion"})
				return
			}
			var args *CursorDaemonAskQuestionArgs
			if target.Interaction.InteractionQuery != nil && target.Interaction.InteractionQuery.AskQuestionInteractionQuery != nil {
				args = target.Interaction.InteractionQuery.AskQuestionInteractionQuery.Args
			}
			if verr := validateCursorDaemonAskAnswers(args, req.Answers); verr != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": verr.Error()})
				return
			}
			isApproving = true
			rpcReq = NewCursorDaemonAskQuestionReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.Answers)
		case "create_plan", "createplan":
			if target.Interaction.Kind() != "createPlanRequestQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not createPlan"})
				return
			}
			rejectErr := ""
			if !req.Approved {
				rejectErr = firstOf(req.Reason, "User rejected plan")
			}
			rpcReq = NewCursorDaemonCreatePlanReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.PlanURI, rejectErr)
		case "switch_mode", "switchmode":
			if target.Interaction.Kind() != "switchModeRequestQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not switchMode"})
				return
			}
			rpcReq = NewCursorDaemonSwitchModeReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.Approved, firstOf(req.Reason, "User rejected mode switch"))
		case "mcp_auth", "mcpauth":
			if target.Interaction.Kind() != "mcpAuthRequestQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not mcpAuth"})
				return
			}
			rpcReq = NewCursorDaemonMcpAuthReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.Approved, firstOf(req.Reason, "User rejected MCP auth"))
		case "web_search", "websearch":
			if target.Interaction.Kind() != "webSearchRequestQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not webSearch"})
				return
			}
			rpcReq = NewCursorDaemonWebSearchReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.Approved, firstOf(req.Reason, "User rejected web search"))
		case "web_fetch", "webfetch":
			if target.Interaction.Kind() != "webFetchRequestQuery" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not webFetch"})
				return
			}
			rpcReq = NewCursorDaemonWebFetchReply(req.SessionID, req.InteractionID, target.Interaction.InteractionQuery.ID, req.Approved, firstOf(req.Reason, "User rejected web fetch"))
		case "mcp_elicitation", "mcpelicitation":
			if target.Interaction.Kind() != "mcpElicitation" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not mcpElicitation"})
				return
			}
			act := CursorDaemonMcpElicitationDecline
			if req.Approved {
				act = CursorDaemonMcpElicitationAccept
			}
			rpcReq = NewCursorDaemonMcpElicitationReply(req.SessionID, req.InteractionID, act, nil)
		case "exec_approval", "execapproval", "":
			if target.Interaction.Kind() != "execApproval" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "pending interaction is not execApproval"})
				return
			}
			rpcReq = NewCursorDaemonExecApprovalReply(req.SessionID, req.InteractionID, req.Approved, req.Reason, req.Allowlist)
		default:
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "unsupported interaction kind"})
			return
		}
	}

	if limited && rpcReq.McpElicitation != nil && jsonHasNonEmptyValue(rpcReq.McpElicitation.Content) {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "mcp elicitation content needs admin access"})
		return
	}
	if rpcReq.ExecApproval != nil && len(rpcReq.ExecApproval.AllowlistEntries) > 0 {
		if limited {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "always adds a lasting rule and needs admin access; allow once instead"})
			return
		}
		if !rpcReq.ExecApproval.Approved {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "allowlist entries require an approved decision"})
			return
		}
		if target.Interaction.ExecApproval == nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "cannot verify offered allowlist entries for this interaction"})
			return
		}
		if targetApproval.Risk == "high" || !targetApproval.AlwaysOK {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "always is not offered for high-risk or disallowed approvals"})
			return
		}
		filtered, ferr := filterOfferedAllowlist(rpcReq.ExecApproval.AllowlistEntries, target.Interaction.ExecApproval.OfferedAllowlistEntries)
		if ferr != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": ferr.Error()})
			return
		}
		rpcReq.ExecApproval.AllowlistEntries = filtered
	}
	if limited && isApproving && target.Interaction.Kind() == "switchModeRequestQuery" &&
		target.Interaction.InteractionQuery != nil &&
		target.Interaction.InteractionQuery.SwitchModeRequestQuery != nil &&
		target.Interaction.InteractionQuery.SwitchModeRequestQuery.Args != nil &&
		noApprovalsRequested("", target.Interaction.InteractionQuery.SwitchModeRequestQuery.Args.TargetModeID, "") {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "switching to a no-approvals mode needs admin access"})
		return
	}
	if readOnly && isApproving && cursorDaemonInteractionMutates(target.Interaction) {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "read-only thread cannot approve mutating actions"})
		return
	}

	finalState := "denied"
	if isApproving {
		finalState = "allowed"
	}

	var (
		resp *CursorDaemonRespondToInteractionResponse
		rerr error
	)
	if target.Managed {
		resp, rerr = getCursorDaemonSup().RespondToInteraction(r.Context(), rpcReq)
	} else {
		resp, rerr = cursorHostInteractions.Respond(r.Context(), target.SocketPath, rpcReq)
	}
	if rerr != nil {
		writeCursorDaemonError(w, rerr)
		return
	}
	switch resp.Status {
	case "", CursorDaemonInteractionStatusAccepted:
		finalizeCursorDaemonResolution(target.SocketPath, target.Managed, req.SessionID, req.InteractionID, resp.Status, finalState, "web", req.Reason)
		writeJSON(w, map[string]any{"ok": true, "result": resp})
	case CursorDaemonInteractionStatusAlreadyResolved, CursorDaemonInteractionStatusNotFound:
		finalizeCursorDaemonResolution(target.SocketPath, target.Managed, req.SessionID, req.InteractionID, resp.Status, "resolved", "elsewhere", "")
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "interaction already resolved", "elsewhere": true, "result": resp})
	default:
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "cursor-daemon rejected interaction response", "result": resp})
	}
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
	pendingCursor := len(allCursorDaemonPendingInteractions())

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
