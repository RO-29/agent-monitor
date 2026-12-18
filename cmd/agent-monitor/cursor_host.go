package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const cursorHostPrefix = "cursorhost:"

func isCursorDesktopPath(p string) bool {
	return strings.HasPrefix(p, cursorDeskPrefix) || strings.HasPrefix(p, cursorHostPrefix)
}

func isSafeHostSessionID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	if strings.ContainsAny(id, "/\\?#@*[]~") || strings.Contains(id, "..") {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}

func cursorHostRoots() []string {
	if v := strings.TrimSpace(os.Getenv("CURSOR_AGENT_HOST_DIR")); v != "" {
		var out []string
		for _, p := range filepath.SplitList(v) {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, filepath.Clean(p))
			}
		}
		return out
	}
	home := homeDir()
	return []string{
		filepath.Join(home, ".grok", "agent-host-daemon"),
		filepath.Join(home, ".molten-glass"),
		filepath.Join(home, ".cursor-agents"),
		filepath.Join(home, ".agent-monitor", "cursor-agents"),
	}
}

func isContainedWithin(rootEval, target string) (string, bool) {
	if rootEval == "" || target == "" {
		return "", false
	}
	eval, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(rootEval, eval)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return eval, true
}

func cursorHostSessionDir(sessionID string) string {
	if !isSafeHostSessionID(sessionID) {
		return ""
	}
	checkDir := func(rootEval, cand string) string {
		evalDir, ok := isContainedWithin(rootEval, cand)
		if !ok {
			return ""
		}
		dbPath, ok := isContainedWithin(evalDir, filepath.Join(evalDir, "session.sqlite"))
		if !ok {
			return ""
		}
		if fi, err := os.Stat(dbPath); err == nil && !fi.IsDir() {
			return evalDir
		}
		return ""
	}
	checkSessionsDir := func(rootEval, sessionsDir string) string {
		sessionsEval, ok := isContainedWithin(rootEval, sessionsDir)
		if !ok {
			return ""
		}
		return checkDir(sessionsEval, filepath.Join(sessionsEval, sessionID))
	}
	for _, root := range cursorHostRoots() {
		rootEval, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if dir := checkSessionsDir(rootEval, filepath.Join(rootEval, "sessions")); dir != "" {
			return dir
		}
		if backends, err := os.ReadDir(filepath.Join(rootEval, "backends")); err == nil {
			for _, be := range backends {
				if !be.IsDir() {
					continue
				}
				if dir := checkSessionsDir(rootEval, filepath.Join(rootEval, "backends", be.Name(), "sessions")); dir != "" {
					return dir
				}
			}
		}
	}
	return ""
}

func cursorHostHasSession(sessionID string) bool {
	return cursorHostSessionDir(sessionID) != ""
}

func cursorHostDirFileStamp(dir string) string {
	if dir == "" {
		return ""
	}
	var b strings.Builder
	for _, name := range []string{"meta.json", "session.sqlite", "session.sqlite-wal"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil {
			fmt.Fprintf(&b, "%s=%d:%d;", name, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// cursorHostItemsStamp detects SQLite, WAL, meta, or live state changes for a Grok Build session.
func cursorHostItemsStamp(sessionID string) string {
	dir := cursorHostSessionDir(sessionID)
	st := cursorHostDirFileStamp(dir)
	if st == "" {
		return ""
	}
	stateTag := cursorSessionRunTag(sessionID)
	if s := sessionFor(sid(ToolCursor, sessionID)); s != nil && s.State == StateAwaitingPermission {
		stateTag += "|await=1"
	}
	return dir + ";" + st + stateTag
}

var cursorHostCache = struct {
	mu sync.Mutex
	m  map[string]cursorDeskCached
}{m: map[string]cursorDeskCached{}}

var cursorHostSubMeta = struct {
	mu sync.Mutex
	m  map[string]cursorHostParentRef
}{m: map[string]cursorHostParentRef{}}

type cursorHostParentRef struct {
	ParentSessionID  string `json:"parentSessionId"`
	ParentToolCallID string `json:"parentToolCallId"`
	RootSessionID    string `json:"rootSessionId"`
	Title            string `json:"-"`
}

func cursorHostSessionParent(sessionID string) (parentID, title string, ok bool) {
	cursorHostSubMeta.mu.Lock()
	ref, exists := cursorHostSubMeta.m[sessionID]
	cursorHostSubMeta.mu.Unlock()
	if !exists || ref.ParentSessionID == "" {
		return "", "", false
	}
	return ref.ParentSessionID, ref.Title, true
}

func openCursorHostDB(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type cursorHostDiskMeta struct {
	SessionID           string          `json:"sessionId"`
	Title               string          `json:"title"`
	CreatedAtMs         int64           `json:"createdAtMs"`
	UpdatedAtMs         int64           `json:"updatedAtMs"`
	IsArchived          bool            `json:"isArchived"`
	WorkspacePaths      []string        `json:"workspacePaths"`
	LatestRootBlobIDHex string          `json:"latestRootBlobIdHex"`
	ModelID             string          `json:"modelId"`
	Parent              json.RawMessage `json:"parent"`
}

func readCursorHostDiskMeta(dir string) (cursorHostDiskMeta, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || len(raw) == 0 {
		return cursorHostDiskMeta{}, false
	}
	var m cursorHostDiskMeta
	if json.Unmarshal(raw, &m) != nil {
		return cursorHostDiskMeta{}, false
	}
	return m, true
}

// cursorHostItems reads a Grok Build / agent-host-daemon session.sqlite transcript into OItems and ORuns.
func cursorHostItems(threadID, sessionID string) ([]*OItem, []*ORun, error) {
	dir := cursorHostSessionDir(sessionID)
	if dir == "" {
		return nil, nil, fmt.Errorf("cursor host session %s: %w", sessionID, os.ErrNotExist)
	}
	stamp := cursorHostItemsStamp(sessionID)
	cacheKey := dir + "\x00" + threadID
	if stamp != "" {
		cursorHostCache.mu.Lock()
		if c, ok := cursorHostCache.m[cacheKey]; ok && c.fileStamp == stamp {
			cursorHostCache.mu.Unlock()
			return c.items, c.runs, nil
		}
		cursorHostCache.mu.Unlock()
	}

	db, err := openCursorHostDB(filepath.Join(dir, "session.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()

	var createdAtMs int64
	var rootHex string
	var manifestRaw string
	if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key='agentHost:sessionManifest' LIMIT 1`).Scan(&manifestRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	if manifestRaw != "" {
		var man struct {
			CreatedAtMs         int64  `json:"createdAtMs"`
			LatestRootBlobIDHex string `json:"latestRootBlobIdHex"`
		}
		if json.Unmarshal([]byte(manifestRaw), &man) == nil {
			createdAtMs = man.CreatedAtMs
			rootHex = strings.TrimSpace(man.LatestRootBlobIDHex)
		}
	}
	if dm, ok := readCursorHostDiskMeta(dir); ok {
		if createdAtMs == 0 {
			createdAtMs = dm.CreatedAtMs
		}
		if rootHex == "" {
			rootHex = strings.TrimSpace(dm.LatestRootBlobIDHex)
		}
	}

	var prefixOrder []string
	var rootBody []byte
	if rootHex != "" {
		var rootRaw []byte
		for _, k := range []string{"agentKv:blob:" + strings.ToLower(rootHex), "agentKv:blob:" + strings.ToUpper(rootHex)} {
			if qerr := db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=? LIMIT 1`, k).Scan(&rootRaw); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return nil, nil, qerr
			}
			if len(rootRaw) > 0 {
				break
			}
		}
		if len(rootRaw) >= 4 {
			hdrLen := int(binary.LittleEndian.Uint32(rootRaw[:4]))
			if hdrLen > 0 && 4+hdrLen <= len(rootRaw) && rootRaw[4] == '{' {
				var hdr struct {
					PromptPrefix []string `json:"promptPrefix"`
				}
				if json.Unmarshal(rootRaw[4:4+hdrLen], &hdr) == nil {
					prefixOrder = hdr.PromptPrefix
				}
				rootBody = rootRaw[4+hdrLen:]
			} else {
				rootBody = rootRaw
			}
		}
	}

	var order []string
	seen := make(map[string]bool, len(prefixOrder)+16)
	addHex := func(hx string) {
		hx = strings.ToLower(strings.TrimSpace(hx))
		if len(hx) != 64 || seen[hx] {
			return
		}
		seen[hx] = true
		order = append(order, hx)
	}
	for _, hx := range prefixOrder {
		addHex(hx)
	}
	rows, qerr := db.Query(`SELECT value FROM cursorDiskKV WHERE key LIKE 'agentHost:prompt:%' ORDER BY key`)
	if qerr != nil {
		return nil, nil, qerr
	}
	for rows.Next() {
		var raw []byte
		if serr := rows.Scan(&raw); serr != nil {
			_ = rows.Close()
			return nil, nil, serr
		}
		if len(raw) == 32 {
			addHex(hex.EncodeToString(raw))
		}
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return nil, nil, rerr
	}
	_ = rows.Close()
	if len(order) == 0 && len(rootBody) > 0 {
		for _, hx := range cursorOrder(rootBody) {
			addHex(hx)
		}
	}

	blobs := make(map[string][]byte, len(order))
	const batchSize = 200
	for start := 0; start < len(order); start += batchSize {
		end := min(start+batchSize, len(order))
		chunk := order[start:end]
		ph := strings.Repeat("?,", len(chunk)*2)
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(chunk)*2)
		for _, hx := range chunk {
			args = append(args, "agentKv:blob:"+hx, "agentKv:blob:"+strings.ToUpper(hx))
		}
		brows, berr := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key IN (`+ph+`)`, args...)
		if berr != nil {
			return nil, nil, berr
		}
		for brows.Next() {
			var k string
			var v []byte
			if serr := brows.Scan(&k, &v); serr != nil {
				_ = brows.Close()
				return nil, nil, serr
			}
			hx := strings.ToLower(strings.TrimPrefix(k, "agentKv:blob:"))
			blobs[hx] = v
		}
		if rerr := brows.Err(); rerr != nil {
			_ = brows.Close()
			return nil, nil, rerr
		}
		_ = brows.Close()
	}

	items, runs := cursorBuild(threadID, order, blobs, createdAtMs)
	if s := sessionFor(threadID); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) && len(runs) > 0 {
		runs[len(runs)-1].Status, runs[len(runs)-1].EndedAt = "running", 0
	}
	if store != nil && len(items) > 0 {
		if sess := store.Get(sid(ToolCursor, sessionID)); sess != nil && sess.MessageCount != len(items) {
			store.Upsert(UpsertInput{
				Tool: ToolCursor, SessionID: sessionID,
				MessageCountSet: len(items), HasMessageCount: true,
				LastActivityAtOverride: sess.LastActivityAt,
			})
		}
	}

	cursorHostCache.mu.Lock()
	if len(cursorHostCache.m) > 16 {
		for k := range cursorHostCache.m {
			delete(cursorHostCache.m, k)
			if len(cursorHostCache.m) <= 8 {
				break
			}
		}
	}
	cursorHostCache.m[cacheKey] = cursorDeskCached{fileStamp: stamp, items: items, runs: runs}
	cursorHostCache.mu.Unlock()
	return items, runs, nil
}

func parseCursorHostRFC3339Ms(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func cursorHostWalMtimeMs(dir string) (size int64, mtimeNs int64, mtimeMs int64) {
	for _, name := range []string{"session.sqlite-wal", "session.sqlite"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil {
			size += fi.Size()
			ns := fi.ModTime().UnixNano()
			if ns > mtimeNs {
				mtimeNs = ns
				mtimeMs = fi.ModTime().UnixMilli()
			}
		}
	}
	return size, mtimeNs, mtimeMs
}

// startCursorHostWatcher keeps Grok Build / agent-host-daemon sessions live via WatchTurns, ListSessions, and disk metadata.
func startCursorHostWatcher(s *Store) {
	if s == nil {
		return
	}
	wakeCh := make(chan struct{}, 1)
	trigger := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}

	seen := map[string]string{}
	_ = scanCursorHostOnce(s, seen)

	// Stream WatchTurns events for instant turn-start and turn-settled updates, reconnecting if the daemon restarts.
	go func() {
		for {
			socks := discoverCursorHostSockets()
			if len(socks) == 0 {
				time.Sleep(3 * time.Second)
				continue
			}
			sockPath := socks[0].SocketPath
			client := NewCursorDaemonClient(sockPath,
				WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
				WithCursorDaemonDialTimeout(1500*time.Millisecond),
			)
			ctx, cancel := context.WithCancel(context.Background())
			_ = client.WatchTurns(ctx, "agent-monitor-watcher", func(ev CursorDaemonWatchTurnsEvent) error {
				if ev.Turn != nil || ev.Ready != nil {
					trigger()
				}
				return nil
			})
			cancel()
			client.Close()
			time.Sleep(1500 * time.Millisecond)
		}
	}()

	go func() {
		tk := time.NewTicker(1500 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
			case <-wakeCh:
			}
			_ = scanCursorHostOnce(s, seen)
		}
	}()
}

func discoverCursorHostSockets() []CursorDaemonDiscoveredSocket {
	ctx := context.Background()
	seen := map[string]struct{}{}
	var out []CursorDaemonDiscoveredSocket
	add := func(sockPath, source string) {
		clean := filepath.Clean(sockPath)
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		if entry, ok := cursorDaemonInspectSocket(ctx, clean, source, true, 1200*time.Millisecond, CursorDaemonProtocolAuto); ok {
			out = append(out, entry)
		}
	}
	for _, root := range cursorHostRoots() {
		add(filepath.Join(root, "daemon.sock"), filepath.Base(root))
		if matches, err := filepath.Glob(filepath.Join(root, "backends", "*", "daemon.sock")); err == nil {
			for _, m := range matches {
				add(m, filepath.Base(root)+":backend")
			}
		}
	}
	return out
}

func listCursorHostLiveSessions(ctx context.Context, socks []CursorDaemonDiscoveredSocket) (map[string]CursorDaemonSession, bool, bool) {
	out := map[string]CursorDaemonSession{}
	anyOK := false
	allOK := len(socks) > 0
	for _, sk := range socks {
		client := NewCursorDaemonClient(sk.SocketPath,
			WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
			WithCursorDaemonDialTimeout(time.Second),
			WithCursorDaemonUnaryTimeout(3*time.Second),
		)
		allWs := true
		incKids := true
		limit := uint32(200)
		resp, err := client.ListSessions(ctx, &CursorDaemonListSessionsRequest{
			AllWorkspaces:   &allWs,
			IncludeChildren: &incKids,
			Limit:           &limit,
		})
		if err == nil && resp != nil {
			anyOK = true
			for _, ls := range resp.Sessions {
				if !isSafeHostSessionID(ls.SessionID) {
					continue
				}
				if prev, ok := out[ls.SessionID]; !ok || parseCursorHostRFC3339Ms(ls.UpdatedAt) >= parseCursorHostRFC3339Ms(prev.UpdatedAt) {
					out[ls.SessionID] = ls
				}
			}
			if len(resp.Sessions) >= int(limit) {
				activeOnly := true
				if actResp, actErr := client.ListSessions(ctx, &CursorDaemonListSessionsRequest{
					AllWorkspaces:   &allWs,
					IncludeChildren: &incKids,
					ActiveOnly:      &activeOnly,
					Limit:           &limit,
				}); actErr == nil && actResp != nil {
					for _, ls := range actResp.Sessions {
						if isSafeHostSessionID(ls.SessionID) {
							out[ls.SessionID] = ls
						}
					}
				} else {
					allOK = false
				}
			}
		} else {
			allOK = false
			if err != nil {
				log.Printf("cursor host ListSessions (%s): %v", sk.SocketPath, err)
			}
		}
		client.Close()
	}
	return out, anyOK, allOK
}

type cursorHostEntry struct {
	sessionID string
	dir       string
	hasSQLite bool
	meta      *cursorHostDiskMeta
	live      *CursorDaemonSession
}

func scanCursorHostOnce(s *Store, seen map[string]string) int {
	if s == nil {
		return 0
	}
	socks := discoverCursorHostSockets()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	liveMap, daemonOK, allSocketsOK := listCursorHostLiveSessions(ctx, socks)

	entries := map[string]*cursorHostEntry{}
	addSessionDir := func(dir string) {
		id := filepath.Base(dir)
		if !isSafeHostSessionID(id) {
			return
		}
		sqFi, sqErr := os.Stat(filepath.Join(dir, "session.sqlite"))
		hasSQL := sqErr == nil && !sqFi.IsDir()
		dm, hasMeta := readCursorHostDiskMeta(dir)
		if !hasSQL && !hasMeta {
			return
		}
		ent := entries[id]
		if ent == nil {
			ent = &cursorHostEntry{sessionID: id, dir: dir, hasSQLite: hasSQL}
			entries[id] = ent
		} else if !ent.hasSQLite && hasSQL {
			ent.dir = dir
			ent.hasSQLite = true
		}
		if hasMeta && (ent.meta == nil || dm.UpdatedAtMs > ent.meta.UpdatedAtMs) {
			cp := dm
			ent.meta = &cp
		}
	}

	for _, root := range cursorHostRoots() {
		if list, err := os.ReadDir(filepath.Join(root, "sessions")); err == nil {
			for _, de := range list {
				if de.IsDir() {
					addSessionDir(filepath.Join(root, "sessions", de.Name()))
				}
			}
		}
		if backends, err := os.ReadDir(filepath.Join(root, "backends")); err == nil {
			for _, be := range backends {
				if !be.IsDir() {
					continue
				}
				if list, err := os.ReadDir(filepath.Join(root, "backends", be.Name(), "sessions")); err == nil {
					for _, de := range list {
						if de.IsDir() {
							addSessionDir(filepath.Join(root, "backends", be.Name(), "sessions", de.Name()))
						}
					}
				}
			}
		}
	}
	for id, ls := range liveMap {
		cp := ls
		ent := entries[id]
		if ent == nil {
			ent = &cursorHostEntry{sessionID: id}
			entries[id] = ent
		}
		ent.live = &cp
	}

	now := time.Now().UnixMilli()
	updated := 0
	for id, ent := range entries {
		archived := false
		if ent.meta != nil && ent.meta.IsArchived {
			archived = true
		}
		if ent.live != nil && ent.live.Marks != nil && ent.live.Marks.IsArchived {
			archived = true
		}
		if archived {
			if prev := s.Get(sid(ToolCursor, id)); prev != nil && (prev.State == StateRunning || prev.State == StateAwaitingPermission) {
				fallback := ClassifyAge(now - prev.LastActivityAt)
				if fallback == StateRunning {
					fallback = StateIdle
				}
				s.Upsert(UpsertInput{
					Tool: ToolCursor, SessionID: id,
					State: fallback, HasState: true,
					LastActivityAtOverride: prev.LastActivityAt,
				})
				updated++
			}
			continue
		}

		var createdMs, updatedMs int64
		var title, cwd, model string
		var parent cursorHostParentRef

		if ent.meta != nil {
			createdMs = ent.meta.CreatedAtMs
			updatedMs = ent.meta.UpdatedAtMs
			title = strings.TrimSpace(ent.meta.Title)
			model = strings.TrimSpace(ent.meta.ModelID)
			if len(ent.meta.WorkspacePaths) > 0 {
				cwd = strings.TrimSpace(ent.meta.WorkspacePaths[0])
			}
			if len(ent.meta.Parent) > 0 && string(ent.meta.Parent) != "null" {
				_ = json.Unmarshal(ent.meta.Parent, &parent)
			}
		}
		if ent.live != nil {
			if c := parseCursorHostRFC3339Ms(ent.live.CreatedAt); c > 0 {
				createdMs = c
			}
			if u := parseCursorHostRFC3339Ms(ent.live.UpdatedAt); u > updatedMs {
				updatedMs = u
			}
			if t := strings.TrimSpace(ent.live.Title); t != "" {
				title = t
			}
			if m := strings.TrimSpace(ent.live.ModelID); m != "" {
				model = m
			} else if ent.live.RequestedModel != nil && strings.TrimSpace(ent.live.RequestedModel.ModelID) != "" {
				model = strings.TrimSpace(ent.live.RequestedModel.ModelID)
			}
			if ent.live.Workspace != nil && len(ent.live.Workspace.WorkspacePaths) > 0 && strings.TrimSpace(ent.live.Workspace.WorkspacePaths[0]) != "" {
				cwd = strings.TrimSpace(ent.live.Workspace.WorkspacePaths[0])
			}
			if len(ent.live.Parent) > 0 && string(ent.live.Parent) != "null" {
				_ = json.Unmarshal(ent.live.Parent, &parent)
			}
		}

		walSize, walNs, walMs := cursorHostWalMtimeMs(ent.dir)
		if createdMs == 0 {
			createdMs = firstOfInt64(updatedMs, walMs, now)
		}
		if updatedMs == 0 {
			updatedMs = firstOfInt64(walMs, createdMs)
		}

		prev := s.Get(sid(ToolCursor, id))
		var state State
		hasLiveDaemon := daemonOK && ent.live != nil
		if hasLiveDaemon {
			switch ent.live.Status {
			case CursorDaemonSessionStatusRunning:
				state = StateRunning
				if walMs > updatedMs {
					updatedMs = walMs
				}
			case CursorDaemonSessionStatusAwaitingInput:
				state = StateAwaitingPermission
			default:
				state = ClassifyAge(now - updatedMs)
				if state == StateRunning {
					state = StateIdle
				}
			}
		} else if len(socks) > 0 && !allSocketsOK && prev != nil && (prev.State == StateRunning || prev.State == StateAwaitingPermission) {
			state = prev.State
		} else {
			state = ClassifyAge(now - updatedMs)
			if state == StateRunning {
				// Without a live daemon reporting running status, recent files must not show as active.
				state = StateIdle
			}
		}
		// Keep a session older than 365 days out unless it is actively running or awaiting input.
		if state != StateRunning && state != StateAwaitingPermission && now-updatedMs > int64(cursorScanAge/time.Millisecond) {
			continue
		}

		if parent.ParentSessionID != "" {
			if now-updatedMs > 3*24*3600_000 && state != StateRunning && state != StateAwaitingPermission {
				continue
			}
			parent.Title = title
			cursorHostSubMeta.mu.Lock()
			cursorHostSubMeta.m[id] = parent
			cursorHostSubMeta.mu.Unlock()
			cursorRecordSub(cursorSub{
				ID:         id,
				Parent:     parent.ParentSessionID,
				Name:       title,
				Type:       "agent",
				ToolCallID: strings.TrimSpace(parent.ParentToolCallID),
				Started:    createdMs,
			})
			if cwd == "" {
				if ps := s.Get(sid(ToolCursor, parent.ParentSessionID)); ps != nil && ps.Cwd != "" {
					cwd = ps.Cwd
				}
			}
		}

		sig := fmt.Sprintf("%s|%d|%d|%d|%s|%s|%s|%s", state, updatedMs, walSize, walNs, title, cwd, model, parent.ParentSessionID)
		if seen != nil && seen[id] == sig && prev != nil && prev.State == state && (!ent.hasSQLite || strings.HasPrefix(prev.TranscriptPath, cursorHostPrefix)) {
			continue
		}

		in := UpsertInput{
			Tool:                   ToolCursor,
			SessionID:              id,
			State:                  state,
			HasState:               true,
			EventKind:              "grok-host",
			Entrypoint:             "grok-build",
			HasEntrypoint:          true,
			StartedAtOverride:      createdMs,
			LastActivityAtOverride: updatedMs,
		}
		if ent.hasSQLite {
			in.TranscriptPath = cursorHostPrefix + id
			in.HasTranscript = true
		}
		if cwd != "" {
			in.Cwd, in.HasCwd = cwd, true
		}
		if title != "" {
			in.Title, in.HasTitle = title, true
		}
		if model != "" {
			in.Model, in.HasModel = model, true
		}
		s.Upsert(in)
		if seen != nil {
			seen[id] = sig
		}
		updated++
		if threadOnScreen(sid(ToolCursor, id), time.UnixMilli(now)) {
			wakeThreadPush()
		}
	}

	// Reconcile any existing cursorhost: session that went stale or disappeared from live ListSessions when daemon is down/restarted.
	for _, prev := range s.All() {
		if prev == nil || prev.Tool != ToolCursor || !strings.HasPrefix(prev.TranscriptPath, cursorHostPrefix) {
			continue
		}
		if prev.State != StateRunning && prev.State != StateAwaitingPermission {
			continue
		}
		if _, seenNow := entries[prev.SessionID]; seenNow {
			continue
		}
		if len(socks) > 0 && !allSocketsOK {
			continue
		}
		fallback := ClassifyAge(now - prev.LastActivityAt)
		if fallback == StateRunning {
			fallback = StateIdle
		}
		s.Upsert(UpsertInput{
			Tool: ToolCursor, SessionID: prev.SessionID,
			State: fallback, HasState: true,
			LastActivityAtOverride: prev.LastActivityAt,
		})
	}
	return updated
}
