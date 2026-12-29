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
	"sort"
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
		if fi, err := os.Stat(dbPath); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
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

// cursorHostSessionReadable verifies session.sqlite has both required tables before preferring it over JSONL.
func cursorHostSessionReadable(sessionID string) bool {
	dir := cursorHostSessionDir(sessionID)
	if dir == "" {
		return false
	}
	db, err := openCursorHostDB(filepath.Join(dir, "session.sqlite"))
	if err != nil {
		return false
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(DISTINCT name) FROM sqlite_master WHERE type='table' AND name IN ('ItemTable','cursorDiskKV')`).Scan(&n); err != nil {
		return false
	}
	return n == 2
}

// cursorHostFirstPrompt returns a bounded title from the first prompt blobs without rebuilding the whole session.
func cursorHostFirstPrompt(threadID, sessionID string) string {
	dir := cursorHostSessionDir(sessionID)
	if dir == "" {
		return ""
	}
	dirStamp := cursorHostDirFileStamp(dir)
	cacheKey := dir + "\x00" + threadID
	if dirStamp != "" {
		cursorHostCache.mu.Lock()
		if c, ok := cursorHostCache.m[cacheKey]; ok && (c.fileStamp == dirStamp || strings.HasPrefix(c.fileStamp, dirStamp+"|")) && len(c.runs) > 0 && c.runs[0].Prompt != "" {
			p := c.runs[0].Prompt
			cursorHostCache.mu.Unlock()
			return clipString(cursorPromptTitle(p), 80)
		}
		cursorHostCache.mu.Unlock()
	}
	db, err := openCursorHostDB(filepath.Join(dir, "session.sqlite"))
	if err != nil {
		return ""
	}
	defer db.Close()
	var order []string
	rows, err := db.Query(`SELECT value FROM cursorDiskKV WHERE key LIKE 'agentHost:prompt:%' ORDER BY key LIMIT 16`)
	if err == nil {
		for rows.Next() {
			var raw []byte
			if rows.Scan(&raw) == nil && len(raw) == 32 {
				order = append(order, hex.EncodeToString(raw))
			}
		}
		_ = rows.Close()
	}
	if len(order) == 0 {
		return ""
	}
	blobs := make(map[string][]byte, len(order))
	for _, hx := range order {
		var v []byte
		for _, k := range []string{"agentKv:blob:" + hx, "agentKv:blob:" + strings.ToUpper(hx)} {
			if db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key=? LIMIT 1`, k).Scan(&v) == nil && len(v) > 0 {
				blobs[hx] = v
				break
			}
		}
	}
	_, runs := cursorBuild(threadID, order, blobs, 0)
	if len(runs) > 0 && runs[0].Prompt != "" {
		return clipString(cursorPromptTitle(runs[0].Prompt), 80)
	}
	return ""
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

// cursorHostItemsStamp detects SQLite, WAL, meta, live prompt, or run state changes for a Grok Build session.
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
	return dir + ";" + st + stateTag + cursorLivePromptStamp(sessionID)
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

func cursorHostFinalizeItems(threadID string, rawItems []*OItem, rawRuns []*ORun) ([]*OItem, []*ORun) {
	runs := rawRuns
	if s := sessionFor(threadID); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) && len(runs) > 0 {
		last := runs[len(runs)-1]
		if last != nil && (last.Status != "running" || last.EndedAt != 0) {
			outRuns := make([]*ORun, len(runs))
			copy(outRuns, runs)
			cp := *last
			cp.Status, cp.EndedAt = "running", 0
			outRuns[len(outRuns)-1] = &cp
			runs = outRuns
		}
	}
	return rawItems, runs
}

// cursorHostItems reads a Grok Build / agent-host-daemon session.sqlite transcript into OItems and ORuns.
func cursorHostItems(threadID, sessionID string) ([]*OItem, []*ORun, error) {
	dir := cursorHostSessionDir(sessionID)
	if dir == "" {
		return nil, nil, fmt.Errorf("cursor host session %s: %w", sessionID, os.ErrNotExist)
	}
	diskStamp := cursorHostDirFileStamp(dir)
	if s := sessionFor(sid(ToolCursor, sessionID)); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) {
		diskStamp += "|active=1"
	}
	cacheKey := dir + "\x00" + threadID
	if diskStamp != "" {
		cursorHostCache.mu.Lock()
		if c, ok := cursorHostCache.m[cacheKey]; ok && c.fileStamp == diskStamp {
			cachedItems, cachedRuns := c.items, c.runs
			cursorHostCache.mu.Unlock()
			outItems, outRuns := cursorHostFinalizeItems(threadID, cachedItems, cachedRuns)
			return outItems, outRuns, nil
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
	cursorHostCache.m[cacheKey] = cursorDeskCached{fileStamp: diskStamp, items: items, runs: runs}
	cursorHostCache.mu.Unlock()
	outItems, outRuns := cursorHostFinalizeItems(threadID, items, runs)
	return outItems, outRuns, nil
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

// startCursorHostWatcher keeps Grok Build / agent-host-daemon sessions live via WatchTurns, WatchSessions, ListSessions, and disk metadata.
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

	cursorHostInteractions.SetTrigger(trigger)
	cursorHostInteractionsShutdownOnce.Do(func() {
		onShutdown(func() { cursorHostInteractions.StopAll() })
	})

	syncExternalSockets := func(socks []CursorDaemonDiscoveredSocket) {
		paths := make([]string, 0, len(socks))
		for _, sk := range socks {
			paths = append(paths, sk.SocketPath)
		}
		cursorHostInteractions.SyncSockets(paths)
	}

	seen := map[string]string{}
	_ = scanCursorHostOnce(s, seen)
	syncExternalSockets(discoverCursorHostSockets())

	// Stream WatchTurns events for instant turn-start and turn-settled updates, reconnecting if the daemon restarts.
	go func() {
		for {
			socks := discoverCursorHostSockets()
			syncExternalSockets(socks)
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
				if ev.Turn != nil {
					if ev.Turn.Started != nil && ev.Turn.SessionID != "" {
						scheduleCursorHostPromptProbe(sockPath, ev.Turn.SessionID, ev.Turn.Started.TurnID, 250*time.Millisecond)
					} else if ev.Turn.Settled != nil && ev.Turn.SessionID != "" {
						markCursorLivePromptSettled(ev.Turn.SessionID, ev.Turn.Settled.TurnID)
					}
					trigger()
					wakeThreadPush()
				} else if ev.Ready != nil {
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
			syncExternalSockets(discoverCursorHostSockets())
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
			sockSessions := make([]CursorDaemonSession, 0, len(resp.Sessions))
			for _, ls := range resp.Sessions {
				if !isSafeHostSessionID(ls.SessionID) {
					continue
				}
				sockSessions = append(sockSessions, ls)
				if prev, ok := out[ls.SessionID]; !ok || parseCursorHostRFC3339Ms(ls.UpdatedAt) >= parseCursorHostRFC3339Ms(prev.UpdatedAt) {
					out[ls.SessionID] = ls
				}
			}
			actOK := true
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
							sockSessions = append(sockSessions, ls)
							out[ls.SessionID] = ls
						}
					}
				} else {
					actOK = false
					allOK = false
				}
			}
			if actOK && cursorHostInteractions.HasSocket(sk.SocketPath) {
				cursorHostInteractions.SyncSessions(sk.SocketPath, sockSessions)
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

// cursorDaemonWatchedItem binds a pending interaction to its socket and FIFO arrival time.
type cursorDaemonWatchedItem struct {
	SocketPath  string
	SessionID   string
	Interaction CursorDaemonPendingInteraction
	FirstSeenMs int64
	Managed     bool
}

type cursorHostSessionWatch struct {
	cancel      context.CancelFunc
	done        chan struct{}
	gotSnapshot bool
}

type cursorHostSocketWatch struct {
	socketPath             string
	ctx                    context.Context
	cancel                 context.CancelFunc
	done                   chan struct{}
	client                 *CursorDaemonClient
	statuses               map[string]string
	sessions               map[string]*cursorHostSessionWatch
	pending                map[string][]CursorDaemonPendingInteraction
	firstSeen              map[string]int64
	notifiedSnap           map[string]*Approval
	watchSessionsConnected bool
	missingScans           int
}

type cursorHostInteractionRegistry struct {
	mu      sync.Mutex
	stopped bool
	sockets map[string]*cursorHostSocketWatch
	trigger func()
}

var (
	cursorHostInteractions             = newCursorHostInteractionRegistry()
	cursorHostInteractionsShutdownOnce sync.Once
)

func newCursorHostInteractionRegistry() *cursorHostInteractionRegistry {
	return &cursorHostInteractionRegistry{
		sockets: map[string]*cursorHostSocketWatch{},
	}
}

func isCursorHostInteractionActiveStatus(status string) bool {
	return status == CursorDaemonSessionStatusRunning || status == CursorDaemonSessionStatusAwaitingInput
}

func cursorHostSockLogLabel(sockPath string) string {
	clean := filepath.Clean(sockPath)
	return filepath.Base(filepath.Dir(clean)) + "/" + filepath.Base(clean)
}

func (r *cursorHostInteractionRegistry) SetTrigger(fn func()) {
	r.mu.Lock()
	r.trigger = fn
	r.mu.Unlock()
}

func (r *cursorHostInteractionRegistry) fireTrigger() {
	r.mu.Lock()
	fn := r.trigger
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (r *cursorHostInteractionRegistry) HasSocket(sockPath string) bool {
	clean := filepath.Clean(strings.TrimSpace(sockPath))
	if clean == "" {
		return false
	}
	r.mu.Lock()
	_, ok := r.sockets[clean]
	r.mu.Unlock()
	return ok
}

// SyncSockets starts watchers for active external sockets and evicts dead or removed sockets.
func (r *cursorHostInteractionRegistry) SyncSockets(activePaths []string) {
	managedPath := ""
	if cl := getCursorDaemonSup().Client(); cl != nil {
		managedPath = filepath.Clean(cl.SocketPath())
	}
	active := make(map[string]bool, len(activePaths))
	for _, p := range activePaths {
		clean := filepath.Clean(strings.TrimSpace(p))
		if clean == "" || clean == "." || (managedPath != "" && clean == managedPath) {
			continue
		}
		active[clean] = true
		r.EnsureSocket(clean)
	}
	var stale []string
	r.mu.Lock()
	for p, sw := range r.sockets {
		if active[p] {
			sw.missingScans = 0
			continue
		}
		sw.missingScans++
		if _, err := os.Stat(p); err != nil || sw.missingScans >= 3 {
			stale = append(stale, p)
		}
	}
	r.mu.Unlock()
	for _, p := range stale {
		r.RemoveSocket(p)
	}
}

// EnsureSocket starts watching WatchSessions and active session interactions on sockPath.
func (r *cursorHostInteractionRegistry) EnsureSocket(sockPath string) {
	clean := filepath.Clean(strings.TrimSpace(sockPath))
	if clean == "" || clean == "." {
		return
	}
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	if _, ok := r.sockets[clean]; ok {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	client := NewCursorDaemonClient(clean,
		WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
		WithCursorDaemonDialTimeout(1500*time.Millisecond),
		WithCursorDaemonUnaryTimeout(10*time.Second),
	)
	sw := &cursorHostSocketWatch{
		socketPath:   clean,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		client:       client,
		statuses:     map[string]string{},
		sessions:     map[string]*cursorHostSessionWatch{},
		pending:      map[string][]CursorDaemonPendingInteraction{},
		firstSeen:    map[string]int64{},
		notifiedSnap: map[string]*Approval{},
	}
	r.sockets[clean] = sw
	r.mu.Unlock()

	go r.runSocketLoop(sw)
}

// RemoveSocket detaches sockPath, waits for its streams to exit, and resolves leftover items.
func (r *cursorHostInteractionRegistry) RemoveSocket(sockPath string) {
	clean := filepath.Clean(strings.TrimSpace(sockPath))
	if clean == "" {
		return
	}
	r.mu.Lock()
	sw, ok := r.sockets[clean]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.sockets, clean)
	sessWatches := make([]*cursorHostSessionWatch, 0, len(sw.sessions))
	for _, w := range sw.sessions {
		sessWatches = append(sessWatches, w)
	}
	sw.sessions = map[string]*cursorHostSessionWatch{}
	r.mu.Unlock()

	sw.cancel()
	for _, w := range sessWatches {
		w.cancel()
	}
	for _, w := range sessWatches {
		<-w.done
	}
	<-sw.done
	sw.client.Close()

	// All goroutines for sw have exited, so sw.pending cannot grow further.
	r.clearDetachedSocket(sw)
}

func (r *cursorHostInteractionRegistry) clearDetachedSocket(sw *cursorHostSocketWatch) {
	type resolveItem struct {
		pairKey   string
		sessionID string
		snap      *Approval
	}
	var toResolve []resolveItem

	r.mu.Lock()
	for sessionID, list := range sw.pending {
		for _, it := range list {
			pairKey := sessionID + ":" + it.InteractionID
			if r.existsOnAnyActiveSocketLocked(sessionID, it.InteractionID) {
				continue
			}
			toResolve = append(toResolve, resolveItem{
				pairKey:   pairKey,
				sessionID: sessionID,
				snap:      sw.notifiedSnap[pairKey],
			})
		}
	}
	sw.pending = map[string][]CursorDaemonPendingInteraction{}
	sw.firstSeen = map[string]int64{}
	sw.notifiedSnap = map[string]*Approval{}
	r.mu.Unlock()

	now := time.Now().UnixMilli()
	for _, ri := range toResolve {
		fullID := "cursor-daemon:" + ri.pairKey
		if notifier != nil {
			notifier.Resolve(fullID)
		}
		snap := resolvedCursorDaemonSnapshot(ri.snap, fullID, ri.sessionID, "resolved", "", "", now)
		publishV3("approval-done", "approval", snap)
	}
	if len(toResolve) > 0 {
		thCacheVer.Add(1)
		publishV3("needs-you", "", nil)
		wakeThreadPush()
	}
}

// StopAll marks the registry stopped and cancels every watched socket and session stream cleanly.
func (r *cursorHostInteractionRegistry) StopAll() {
	r.mu.Lock()
	r.stopped = true
	paths := make([]string, 0, len(r.sockets))
	for p := range r.sockets {
		paths = append(paths, p)
	}
	r.mu.Unlock()
	for _, p := range paths {
		r.RemoveSocket(p)
	}
}

func (r *cursorHostInteractionRegistry) runSocketLoop(sw *cursorHostSocketWatch) {
	defer close(sw.done)
	backoff := 500 * time.Millisecond
	const maxBackoff = 5 * time.Second
	loggedConn := false

	for {
		if sw.ctx.Err() != nil {
			return
		}
		allWs := true
		incSide := true
		err := sw.client.WatchSessions(sw.ctx, &CursorDaemonWatchSessionsRequest{
			AllWorkspaces:    &allWs,
			IncludeSideChats: &incSide,
		}, func(ev CursorDaemonWatchSessionsEvent) error {
			backoff = 500 * time.Millisecond
			switch {
			case ev.Snapshot != nil:
				r.mu.Lock()
				sw.watchSessionsConnected = true
				r.mu.Unlock()
				if !loggedConn {
					loggedConn = true
					log.Printf("cursor-host: WatchSessions connected on %s (%d sessions)", cursorHostSockLogLabel(sw.socketPath), len(ev.Snapshot.Sessions))
				}
				r.reconcileSnapshot(sw, ev.Snapshot.Sessions)
				r.fireTrigger()
			case ev.Added != nil && ev.Added.Session != nil:
				r.reconcileOne(sw, *ev.Added.Session)
				r.fireTrigger()
			case ev.Updated != nil && ev.Updated.Session != nil:
				r.reconcileOne(sw, *ev.Updated.Session)
				r.fireTrigger()
			case ev.Deleted != nil && ev.Deleted.SessionID != "":
				r.handleSessionDeleted(sw, ev.Deleted.SessionID)
				r.fireTrigger()
			}
			return nil
		})
		r.mu.Lock()
		sw.watchSessionsConnected = false
		r.mu.Unlock()
		if sw.ctx.Err() != nil {
			return
		}
		if IsCursorDaemonUnimplemented(err) {
			r.runListSessionsFallback(sw)
			return
		}
		loggedConn = false
		if _, statErr := os.Stat(sw.socketPath); statErr != nil {
			r.clearSocketPending(sw)
		}
		select {
		case <-sw.ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (r *cursorHostInteractionRegistry) runListSessionsFallback(sw *cursorHostSocketWatch) {
	tk := time.NewTicker(1500 * time.Millisecond)
	defer tk.Stop()
	poll := func() {
		allWs := true
		incKids := true
		limit := uint32(200)
		resp, err := sw.client.ListSessions(sw.ctx, &CursorDaemonListSessionsRequest{
			AllWorkspaces:   &allWs,
			IncludeChildren: &incKids,
			Limit:           &limit,
		})
		if err != nil || resp == nil {
			if _, statErr := os.Stat(sw.socketPath); statErr != nil {
				r.clearSocketPending(sw)
			}
			return
		}
		sessions := append([]CursorDaemonSession(nil), resp.Sessions...)
		if len(resp.Sessions) >= int(limit) {
			activeOnly := true
			actResp, actErr := sw.client.ListSessions(sw.ctx, &CursorDaemonListSessionsRequest{
				AllWorkspaces:   &allWs,
				IncludeChildren: &incKids,
				ActiveOnly:      &activeOnly,
				Limit:           &limit,
			})
			if actErr != nil || actResp == nil {
				return
			}
			sessions = append(sessions, actResp.Sessions...)
		}
		r.reconcileSnapshot(sw, sessions)
	}
	poll()
	for {
		select {
		case <-sw.ctx.Done():
			return
		case <-tk.C:
			poll()
		}
	}
}

// SyncSessions reconciles session statuses from ListSessions only when WatchSessions is disconnected.
func (r *cursorHostInteractionRegistry) SyncSessions(sockPath string, sessions []CursorDaemonSession) {
	clean := filepath.Clean(strings.TrimSpace(sockPath))
	if clean == "" {
		return
	}
	r.mu.Lock()
	sw, ok := r.sockets[clean]
	connected := ok && sw.watchSessionsConnected
	r.mu.Unlock()
	if !ok || connected {
		return
	}
	r.reconcileSnapshot(sw, sessions)
}

func (r *cursorHostInteractionRegistry) reconcileSnapshot(sw *cursorHostSocketWatch, sessions []CursorDaemonSession) {
	seen := make(map[string]string, len(sessions))
	for _, s := range sessions {
		if !isSafeHostSessionID(s.SessionID) {
			continue
		}
		seen[s.SessionID] = s.Status
	}

	var toStop []*cursorHostSessionWatch
	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw {
		r.mu.Unlock()
		return
	}
	sw.statuses = seen
	for sid, st := range seen {
		if isCursorHostInteractionActiveStatus(st) {
			r.startSessionWatchLocked(sw, sid)
		} else if w, ok := sw.sessions[sid]; ok && w.gotSnapshot && len(sw.pending[sid]) == 0 {
			delete(sw.sessions, sid)
			toStop = append(toStop, w)
		}
	}
	for sid, w := range sw.sessions {
		if _, exists := seen[sid]; !exists && w.gotSnapshot && len(sw.pending[sid]) == 0 {
			delete(sw.sessions, sid)
			toStop = append(toStop, w)
		}
	}
	r.mu.Unlock()

	for _, w := range toStop {
		w.cancel()
	}
}

func (r *cursorHostInteractionRegistry) reconcileOne(sw *cursorHostSocketWatch, sess CursorDaemonSession) {
	if !isSafeHostSessionID(sess.SessionID) {
		return
	}
	var toStop *cursorHostSessionWatch

	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw {
		r.mu.Unlock()
		return
	}
	sw.statuses[sess.SessionID] = sess.Status
	if isCursorHostInteractionActiveStatus(sess.Status) {
		r.startSessionWatchLocked(sw, sess.SessionID)
	} else if w, ok := sw.sessions[sess.SessionID]; ok && w.gotSnapshot && len(sw.pending[sess.SessionID]) == 0 {
		delete(sw.sessions, sess.SessionID)
		toStop = w
	}
	r.mu.Unlock()

	if toStop != nil {
		toStop.cancel()
	}
}

func (r *cursorHostInteractionRegistry) handleSessionDeleted(sw *cursorHostSocketWatch, sessionID string) {
	var toStop *cursorHostSessionWatch
	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw {
		r.mu.Unlock()
		return
	}
	delete(sw.statuses, sessionID)
	if w, ok := sw.sessions[sessionID]; ok {
		delete(sw.sessions, sessionID)
		toStop = w
	}
	r.mu.Unlock()
	if toStop != nil {
		toStop.cancel()
	}
	r.clearSessionPending(sw, sessionID)
}

func (r *cursorHostInteractionRegistry) clearSocketPending(sw *cursorHostSocketWatch) {
	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw {
		r.mu.Unlock()
		return
	}
	sids := make([]string, 0, len(sw.pending))
	for sid := range sw.pending {
		sids = append(sids, sid)
	}
	r.mu.Unlock()
	for _, sid := range sids {
		r.clearSessionPending(sw, sid)
	}
}

func (r *cursorHostInteractionRegistry) clearSessionPending(sw *cursorHostSocketWatch, sessionID string) {
	type resolveItem struct {
		pairKey string
		snap    *Approval
	}
	var toResolve []resolveItem

	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw {
		r.mu.Unlock()
		return
	}
	prev := sw.pending[sessionID]
	delete(sw.pending, sessionID)
	for _, old := range prev {
		pairKey := sessionID + ":" + old.InteractionID
		snap := sw.notifiedSnap[pairKey]
		delete(sw.firstSeen, pairKey)
		delete(sw.notifiedSnap, pairKey)
		if !r.existsOnOtherSocketLocked(sw, sessionID, old.InteractionID) {
			toResolve = append(toResolve, resolveItem{pairKey: pairKey, snap: snap})
		}
	}
	r.mu.Unlock()

	now := time.Now().UnixMilli()
	for _, ri := range toResolve {
		fullID := "cursor-daemon:" + ri.pairKey
		if notifier != nil {
			notifier.Resolve(fullID)
		}
		snap := resolvedCursorDaemonSnapshot(ri.snap, fullID, sessionID, "resolved", "", "", now)
		publishV3("approval-done", "approval", snap)
	}
	if len(toResolve) > 0 {
		thCacheVer.Add(1)
		publishV3("needs-you", "", nil)
		wakeThreadPush()
	}
}

func (r *cursorHostInteractionRegistry) startSessionWatchLocked(sw *cursorHostSocketWatch, sessionID string) {
	if _, exists := sw.sessions[sessionID]; exists {
		return
	}
	wCtx, cancel := context.WithCancel(sw.ctx)
	w := &cursorHostSessionWatch{cancel: cancel, done: make(chan struct{})}
	sw.sessions[sessionID] = w
	go r.runSessionInteractionLoop(wCtx, sw, sessionID, w)
}

func (r *cursorHostInteractionRegistry) runSessionInteractionLoop(ctx context.Context, sw *cursorHostSocketWatch, sessionID string, w *cursorHostSessionWatch) {
	defer func() {
		r.mu.Lock()
		if sw.sessions[sessionID] == w {
			delete(sw.sessions, sessionID)
		}
		r.mu.Unlock()
		close(w.done)
	}()

	backoff := 300 * time.Millisecond
	const maxBackoff = 3 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}
		err := sw.client.WatchSessionInteractions(ctx, sessionID, func(ev CursorDaemonInteractionsEvent) error {
			backoff = 300 * time.Millisecond
			switch {
			case ev.Snapshot != nil:
				r.applyPending(sw, w, sessionID, ev.Snapshot.Interactions, true)
			case ev.State != nil:
				r.applyPending(sw, w, sessionID, ev.State.Interactions, false)
			}
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if IsCursorDaemonUnimplemented(err) {
			r.clearSessionPending(sw, sessionID)
			return
		}
		var rpcErr *CursorDaemonRPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == CursorDaemonCodeNotFound {
			r.clearSessionPending(sw, sessionID)
			return
		}
		// Keep cached pending items across transient stream resets; clear only when socket disappears.
		if _, statErr := os.Stat(sw.socketPath); statErr != nil {
			r.clearSessionPending(sw, sessionID)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func cursorDaemonInteractionEqual(a, b CursorDaemonPendingInteraction) bool {
	if a.InteractionID != b.InteractionID || a.TurnID != b.TurnID || a.Kind() != b.Kind() {
		return false
	}
	ba, ea := json.Marshal(a)
	bb, eb := json.Marshal(b)
	return ea == nil && eb == nil && string(ba) == string(bb)
}

func cursorDaemonInteractionListEqual(a, b []CursorDaemonPendingInteraction) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !cursorDaemonInteractionEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func (r *cursorHostInteractionRegistry) applyPending(sw *cursorHostSocketWatch, w *cursorHostSessionWatch, sessionID string, raw []CursorDaemonPendingInteraction, isSnapshot bool) {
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
	var toStop *cursorHostSessionWatch
	changed := false

	r.mu.Lock()
	if r.sockets[sw.socketPath] != sw || sw.sessions[sessionID] != w {
		r.mu.Unlock()
		return
	}
	if isSnapshot {
		w.gotSnapshot = true
	}
	prev := sw.pending[sessionID]
	prevByID := make(map[string]CursorDaemonPendingInteraction, len(prev))
	for _, old := range prev {
		prevByID[old.InteractionID] = old
	}
	changed = !cursorDaemonInteractionListEqual(prev, list)
	if len(list) == 0 {
		delete(sw.pending, sessionID)
	} else {
		sw.pending[sessionID] = list
	}
	for _, it := range list {
		pairKey := sessionID + ":" + it.InteractionID
		ts := sw.firstSeen[pairKey]
		if ts == 0 {
			ts = now
			sw.firstSeen[pairKey] = ts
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
		snap := sw.notifiedSnap[pairKey]
		delete(sw.firstSeen, pairKey)
		delete(sw.notifiedSnap, pairKey)
		if !r.existsOnOtherSocketLocked(sw, sessionID, old.InteractionID) {
			toResolve = append(toResolve, resolveItem{pairKey: pairKey, snap: snap})
		}
	}
	// Stop per-session interaction stream once initial snapshot arrived, drained, and session is not active.
	if len(list) == 0 && w.gotSnapshot && !isCursorHostInteractionActiveStatus(sw.statuses[sessionID]) {
		delete(sw.sessions, sessionID)
		toStop = w
	}
	r.mu.Unlock()

	if toStop != nil {
		toStop.cancel()
	}

	for _, ei := range toEmit {
		a, _ := cursorDaemonInteractionToApproval(sessionID, ei.it, ei.firstSeen)
		r.mu.Lock()
		stillPresent := r.sockets[sw.socketPath] == sw && sw.firstSeen[ei.pairKey] != 0
		if stillPresent {
			sw.notifiedSnap[ei.pairKey] = copyApproval(a)
		}
		r.mu.Unlock()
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
	if changed || len(toEmit) > 0 || len(toResolve) > 0 {
		thCacheVer.Add(1)
		publishV3("needs-you", "", nil)
		wakeThreadPush()
	}
}

func (r *cursorHostInteractionRegistry) existsOnOtherSocketLocked(skip *cursorHostSocketWatch, sessionID, interactionID string) bool {
	for _, sw := range r.sockets {
		if sw == skip {
			continue
		}
		for _, it := range sw.pending[sessionID] {
			if it.InteractionID == interactionID {
				return true
			}
		}
	}
	return false
}

func (r *cursorHostInteractionRegistry) existsOnAnyActiveSocketLocked(sessionID, interactionID string) bool {
	return r.existsOnOtherSocketLocked(nil, sessionID, interactionID)
}

// EvictOnSocket removes a resolved interaction on sockPath (or all sockets if empty) and stops idle watchers.
func (r *cursorHostInteractionRegistry) EvictOnSocket(sockPath, sessionID, interactionID, finalState, decidedBy, msg string) bool {
	clean := ""
	if strings.TrimSpace(sockPath) != "" {
		clean = filepath.Clean(strings.TrimSpace(sockPath))
	}
	pairKey := sessionID + ":" + interactionID
	now := time.Now().UnixMilli()
	var snap *Approval
	var toStop []*cursorHostSessionWatch
	removed := false
	stillElsewhere := false

	r.mu.Lock()
	for p, sw := range r.sockets {
		if clean != "" && p != clean {
			continue
		}
		list := sw.pending[sessionID]
		kept := make([]CursorDaemonPendingInteraction, 0, len(list))
		sockRemoved := false
		for _, it := range list {
			if it.InteractionID == interactionID {
				sockRemoved = true
				continue
			}
			kept = append(kept, it)
		}
		if sockRemoved {
			removed = true
			if len(kept) == 0 {
				delete(sw.pending, sessionID)
				if w, ok := sw.sessions[sessionID]; ok && w.gotSnapshot && !isCursorHostInteractionActiveStatus(sw.statuses[sessionID]) {
					delete(sw.sessions, sessionID)
					toStop = append(toStop, w)
				}
			} else {
				sw.pending[sessionID] = kept
			}
		}
		if s := sw.notifiedSnap[pairKey]; s != nil && snap == nil {
			snap = s
		}
		if sw.firstSeen[pairKey] != 0 || sw.notifiedSnap[pairKey] != nil {
			removed = true
		}
		delete(sw.firstSeen, pairKey)
		delete(sw.notifiedSnap, pairKey)
	}
	stillElsewhere = r.existsOnAnyActiveSocketLocked(sessionID, interactionID)
	r.mu.Unlock()

	for _, w := range toStop {
		w.cancel()
	}

	if removed && !stillElsewhere {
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

// Evict removes a resolved interaction across all sockets.
func (r *cursorHostInteractionRegistry) Evict(sessionID, interactionID, finalState, decidedBy, msg string) bool {
	return r.EvictOnSocket("", sessionID, interactionID, finalState, decidedBy, msg)
}

func resolvedCursorDaemonSnapshot(prev *Approval, fullID, sessionID, state, decidedBy, msg string, now int64) *Approval {
	if prev != nil {
		cp := copyApproval(prev)
		cp.State = state
		cp.DecidedAt = now
		if decidedBy != "" {
			cp.DecidedBy = decidedBy
		}
		if msg != "" {
			cp.Message = msg
		}
		return cp
	}
	return &Approval{
		ID:        fullID,
		Agent:     string(ToolCursor),
		SessionID: sid(ToolCursor, sessionID),
		Kind:      "permission",
		ToolName:  "CursorDaemon",
		Risk:      "medium",
		State:     state,
		DecidedAt: now,
		DecidedBy: decidedBy,
		Message:   msg,
	}
}

// All returns all pending interactions watched across external daemon sockets in deterministic FIFO order.
func (r *cursorHostInteractionRegistry) All() []cursorDaemonWatchedItem {
	r.mu.Lock()
	var out []cursorDaemonWatchedItem
	for _, sw := range r.sockets {
		for sessionID, list := range sw.pending {
			for _, it := range list {
				out = append(out, cursorDaemonWatchedItem{
					SocketPath:  sw.socketPath,
					SessionID:   sessionID,
					Interaction: it,
					FirstSeenMs: sw.firstSeen[sessionID+":"+it.InteractionID],
				})
			}
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].FirstSeenMs != out[j].FirstSeenMs {
			return out[i].FirstSeenMs < out[j].FirstSeenMs
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		if out[i].Interaction.InteractionID != out[j].Interaction.InteractionID {
			return out[i].Interaction.InteractionID < out[j].Interaction.InteractionID
		}
		return out[i].SocketPath < out[j].SocketPath
	})
	return out
}

// FindForSocket looks up a pending interaction on sockPath, or deterministically across all sockets if empty.
func (r *cursorHostInteractionRegistry) FindForSocket(sockPath, sessionID, interactionID string) (*cursorDaemonWatchedItem, bool) {
	clean := ""
	if strings.TrimSpace(sockPath) != "" {
		clean = filepath.Clean(strings.TrimSpace(sockPath))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := make([]string, 0, len(r.sockets))
	for p := range r.sockets {
		if clean != "" && p != clean {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		sw := r.sockets[p]
		for _, it := range sw.pending[sessionID] {
			if it.InteractionID == interactionID {
				return &cursorDaemonWatchedItem{
					SocketPath:  sw.socketPath,
					SessionID:   sessionID,
					Interaction: it,
					FirstSeenMs: sw.firstSeen[sessionID+":"+interactionID],
				}, true
			}
		}
	}
	return nil, false
}

// Find looks up a single pending interaction across external sockets in deterministic socket order.
func (r *cursorHostInteractionRegistry) Find(sessionID, interactionID string) (*cursorDaemonWatchedItem, bool) {
	return r.FindForSocket("", sessionID, interactionID)
}

// Respond sends RespondToInteraction over the persistent watched client for sockPath when available.
func (r *cursorHostInteractionRegistry) Respond(ctx context.Context, sockPath string, req *CursorDaemonRespondToInteractionRequest) (*CursorDaemonRespondToInteractionResponse, error) {
	clean := filepath.Clean(strings.TrimSpace(sockPath))
	if clean == "" {
		return nil, errors.New("socket path is required")
	}
	r.mu.Lock()
	sw := r.sockets[clean]
	r.mu.Unlock()
	if sw != nil && sw.client != nil {
		return sw.client.RespondToInteraction(ctx, req)
	}
	cl := NewCursorDaemonClient(clean,
		WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
		WithCursorDaemonDialTimeout(1500*time.Millisecond),
		WithCursorDaemonUnaryTimeout(10*time.Second),
	)
	defer cl.Close()
	return cl.RespondToInteraction(ctx, req)
}

// WatchedSessionCount returns the number of active per-session interaction streams across all sockets.
func (r *cursorHostInteractionRegistry) WatchedSessionCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, sw := range r.sockets {
		n += len(sw.sessions)
	}
	return n
}
