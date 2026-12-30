package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func setupCustomPeerForTest(t *testing.T, h http.Handler) {
	t.Helper()
	prevOK := peerLoopbackOK
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	peerLoopbackOK = true
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		peerLoopbackOK = prevOK
		peerStore.Lock()
		peerStore.peers, peerStore.read, peerStore.corruptErr = nil, false, nil
		peerStore.Unlock()
	})
	peerStore.Lock()
	peerStore.peers = []Peer{{Name: "mac2", URL: srv.URL, Token: "tok_test", Level: "control"}}
	peerStore.read = true
	peerStore.corruptErr = nil
	peerStore.Unlock()
}

func TestPeerProxyRejectsOversizedRequestAndResponse(t *testing.T) {
	setupCustomPeerForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sessions":
			w.Header().Set("Content-Type", "application/json")
			// Stream >16 MiB to confirm the proxy refuses it before writing HTTP 200.
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("a"), 1<<20)
			_, _ = w.Write([]byte(`{"pad":"`))
			for i := 0; i < 17; i++ {
				_, _ = w.Write(chunk)
			}
			_, _ = w.Write([]byte(`"}`))
		default:
			writeJSON(w, map[string]any{"ok": true})
		}
	}))

	// POST body > 1 MiB must be rejected with 413 Request Entity Too Large (including chunked requests).
	bigBody := bytes.Repeat([]byte("x"), peerMaxRequestBytes+10)
	req := httptest.NewRequest(http.MethodPost, "/api/m/mac2/api/approvals/ap_1/decide", bytes.NewReader(bigBody))
	req.ContentLength = -1
	w := httptest.NewRecorder()
	servePeerProxy(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized chunked POST status = %d, want 413: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"payload_too_large"`) {
		t.Fatalf("oversized POST body missing code: %s", w.Body.String())
	}

	// Response > 16 MiB must return 502 JSON, never HTTP 200 with truncated JSON.
	req2 := httptest.NewRequest(http.MethodGet, "/api/m/mac2/api/sessions", nil)
	w2 := httptest.NewRecorder()
	servePeerProxy(w2, req2)
	if w2.Code != http.StatusBadGateway {
		t.Fatalf("oversized response status = %d, want 502", w2.Code)
	}
	var errResp map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("oversized response body is not valid JSON: %v", err)
	}
	if errResp["code"] != "peer_response_too_large" {
		t.Fatalf("oversized response code = %v, want peer_response_too_large", errResp["code"])
	}
}

func TestPeerProxyPreservesPlainText404And405(t *testing.T) {
	setupCustomPeerForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/s1/resolve":
			http.NotFound(w, r)
		case "/api/bg/stop":
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		case "/api/orch/continue":
			http.Error(w, "not implemented", http.StatusNotImplemented)
		case "/api/usage/limits":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"broken":`))
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>oops</html>"))
		}
	}))

	w404 := viewerReq(http.MethodGet, "/api/m/mac2/api/session/s1/resolve")
	if w404.Code != http.StatusNotFound {
		t.Fatalf("peer plain-text 404 got %d, want 404: %s", w404.Code, w404.Body.String())
	}
	if !strings.Contains(w404.Body.String(), `"peer_not_found"`) {
		t.Fatalf("404 body = %s", w404.Body.String())
	}

	w405 := viewerReq(http.MethodPost, "/api/m/mac2/api/bg/stop")
	if w405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("peer plain-text 405 got %d, want 405: %s", w405.Code, w405.Body.String())
	}
	if !strings.Contains(w405.Body.String(), `"peer_method_not_allowed"`) {
		t.Fatalf("405 body = %s", w405.Body.String())
	}

	w501 := viewerReq(http.MethodPost, "/api/m/mac2/api/orch/continue")
	if w501.Code != http.StatusNotImplemented || !strings.Contains(w501.Body.String(), `"peer_not_implemented"`) {
		t.Fatalf("peer plain-text 501 got %d %s", w501.Code, w501.Body.String())
	}

	// Malformed JSON response must be rejected with 502 instead of HTTP 200.
	wBadJSON := viewerReq(http.MethodGet, "/api/m/mac2/api/usage/limits")
	if wBadJSON.Code != http.StatusBadGateway || !strings.Contains(wBadJSON.Body.String(), `"peer_invalid_json"`) {
		t.Fatalf("peer invalid JSON got %d %s", wBadJSON.Code, wBadJSON.Body.String())
	}

	// Non-JSON 200 HTML still fails with 502.
	wHTML := viewerReq(http.MethodGet, "/api/m/mac2/api/sessions")
	if wHTML.Code != http.StatusBadGateway {
		t.Fatalf("peer HTML 200 got %d, want 502", wHTML.Code)
	}

	// Blocked route returns structured route_not_proxied code.
	wBlocked := viewerReq(http.MethodGet, "/api/m/mac2/api/term")
	if wBlocked.Code != http.StatusForbidden || !strings.Contains(wBlocked.Body.String(), `"route_not_proxied"`) {
		t.Fatalf("blocked route got %d %s", wBlocked.Code, wBlocked.Body.String())
	}
}

func TestCorruptPeersJSONMovedToBadAndRefusesOverwrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_MONITOR_HOME", dir)
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peersPath(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	peerStore.Lock()
	peerStore.peers, peerStore.read, peerStore.corruptErr = nil, false, nil
	loadPeersLocked()
	saveErr := savePeersLocked()
	peerStore.Unlock()
	t.Cleanup(func() {
		peerStore.Lock()
		peerStore.peers, peerStore.read, peerStore.corruptErr = nil, false, nil
		peerStore.Unlock()
	})

	if saveErr == nil {
		t.Fatal("savePeersLocked succeeded after corrupt peers.json; expected refusal")
	}
	if _, err := os.Stat(peersPath() + ".bad"); err != nil {
		t.Fatalf("corrupt peers.json was not moved to .bad: %v", err)
	}
	if _, err := os.Stat(peersPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peers.json should not be overwritten after corruption, err=%v", err)
	}
}

func TestHealthAndWSHelloAdvertiseVersionAndFeatures(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	h := daemonHealthPayload(req)
	if h["apiVersion"] != daemonAPIVersion || h["minClientVersion"] != daemonMinClientVersion {
		t.Fatalf("health versions = %v / %v", h["apiVersion"], h["minClientVersion"])
	}
	feats, ok := h["features"].([]string)
	if !ok {
		t.Fatalf("health features type = %T", h["features"])
	}
	for _, want := range []string{"threadWait", "resolve", "continueCwd", "bgRedirect", "livePrompt"} {
		if !slices.Contains(feats, want) {
			t.Errorf("health missing feature %q in %v", want, feats)
		}
	}

	ev := wsHelloEvent()
	if ev["kind"] != "needs-you" || ev["push"] != true || ev["threads"] != true {
		t.Fatalf("ws hello broke backward-compat fields: %+v", ev)
	}
	if ev["apiVersion"] != daemonAPIVersion {
		t.Fatalf("ws hello apiVersion = %v", ev["apiVersion"])
	}
	wsFeats, ok := ev["features"].([]string)
	if !ok || !slices.Contains(wsFeats, "threadWait") {
		t.Fatalf("ws hello features = %v", ev["features"])
	}
}

func TestSessionDBUserVersionAndUnknownFields(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sdb, err := openSessionDBAt(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	if err := sdb.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != sessionDBSchemaVersion {
		t.Fatalf("user_version = %d, err = %v", ver, err)
	}

	// Insert a row containing top-level and nested unknown future JSON fields, then LoadAll and Save.
	futureJSON := `{"id":"claude:s1","tool":"claude","sessionId":"s1","cwd":"/tmp","state":"idle","title":"old","startedAt":1,"lastActivityAt":2,"messageCount":1,"tokens":{"input":10,"futureMetric":7},"recentEvents":[],"futureFlag":"keep-me","futureObj":{"k":42}}`
	if _, err := sdb.db.Exec(`INSERT INTO sessions (id, tool, session_id, cwd, state, title, started_at, last_activity_at, message_count, updated_at, data) VALUES ('claude:s1','claude','s1','/tmp','idle','old',1,2,1,2,?)`, futureJSON); err != nil {
		t.Fatal(err)
	}
	loaded, err := sdb.LoadAll()
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadAll = %d, err = %v", len(loaded), err)
	}
	loaded[0].Title = "updated"
	if n, err := sdb.Save(loaded); err != nil || n != 1 {
		t.Fatalf("Save = %d, err = %v", n, err)
	}
	var stored string
	if err := sdb.db.QueryRow(`SELECT data FROM sessions WHERE id='claude:s1'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"futureFlag":"keep-me"`) || !strings.Contains(stored, `"futureObj":{"k":42}`) || !strings.Contains(stored, `"futureMetric":7`) {
		t.Fatalf("unknown JSON fields were dropped on Save: %s", stored)
	}
	if !strings.Contains(stored, `"title":"updated"`) {
		t.Fatalf("known field update missing: %s", stored)
	}

	// Bump user_version to a future schema and confirm read-only fallback.
	if _, err := sdb.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	sdb.Close()

	ro, err := openSessionDBAt(dbPath)
	if err != nil {
		t.Fatalf("open future sessions.db: %v", err)
	}
	defer ro.Close()
	if !ro.readOnly {
		t.Fatal("future sessions.db should open read-only")
	}
	loaded[0].Title = "should-not-write"
	if n, err := ro.Save(loaded); err != nil || n != 0 {
		t.Fatalf("read-only Save = %d, err = %v; want 0, nil", n, err)
	}
	if _, err := ro.LoadAll(); err != nil {
		t.Fatalf("read-only LoadAll failed: %v", err)
	}
}

func TestOrchStoreUserVersionAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	st, err := openOrchStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != orchDBSchemaVersion {
		t.Fatalf("orch user_version = %d, err = %v", ver, err)
	}

	// Seed a thread with an unknown future JSON field and update it through orchTx.
	raw := `{"id":"ot_1","kind":"thread","agent":"claude","title":"v1","cwd":"/tmp","status":"idle","createdAt":1,"updatedAt":1,"futureMeta":"keep"}`
	if _, err := st.db.Exec(`INSERT INTO threads(id, created_at, json, parent_id) VALUES('ot_1', 1, ?, NULL)`, raw); err != nil {
		t.Fatal(err)
	}
	if err := st.write(func(tx *orchTx) error {
		th, err := tx.thread("ot_1")
		if err != nil {
			return err
		}
		th.Title = "v2"
		return tx.putThread(th)
	}); err != nil {
		t.Fatal(err)
	}
	var js string
	if err := st.db.QueryRow(`SELECT json FROM threads WHERE id='ot_1'`).Scan(&js); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(js, `"futureMeta":"keep"`) || !strings.Contains(js, `"title":"v2"`) {
		t.Fatalf("orch thread lost unknown field or update: %s", js)
	}

	// Bump user_version to a future schema and confirm read-only fallback.
	if _, err := st.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	st.Close()

	ro, err := openOrchStore(dir, nil)
	if err != nil {
		t.Fatalf("open future orch.db: %v", err)
	}
	defer ro.Close()
	if !ro.readOnly {
		t.Fatal("future orch.db should open read-only")
	}
	if err := ro.write(func(tx *orchTx) error { return nil }); !errors.Is(err, errOrchReadOnly) {
		t.Fatalf("read-only orch write err = %v, want errOrchReadOnly", err)
	}
	if _, err := ro.Prune(time.Now()); !errors.Is(err, errOrchReadOnly) {
		t.Fatalf("read-only orch Prune err = %v, want errOrchReadOnly", err)
	}
}

func TestSessionRestoreRejectsFutureVersionAndCorruptJSON(t *testing.T) {
	// Future schema with incompatible field shape must be left untouched (not renamed to .bad).
	p1 := filepath.Join(t.TempDir(), "session-restore.json")
	orig := `{"version":99,"currentBootId":"b1","current":{"incompatible":true}}`
	if err := os.WriteFile(p1, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	sr := NewSessionRestoreManager(p1)
	sr.mu.Lock()
	err := sr.persistLocked()
	sr.mu.Unlock()
	if err == nil {
		t.Fatal("persistLocked succeeded for future schema version")
	}
	after, _ := os.ReadFile(p1)
	if string(after) != orig {
		t.Fatalf("future session-restore.json was modified: %s", string(after))
	}
	if _, err := os.Stat(p1 + ".bad"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("future session-restore.json should not be renamed to .bad")
	}

	// Corrupt JSON must be renamed to .bad and refuse overwrite.
	p2 := filepath.Join(t.TempDir(), "session-restore.json")
	if err := os.WriteFile(p2, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	sr2 := NewSessionRestoreManager(p2)
	sr2.mu.Lock()
	err2 := sr2.persistLocked()
	sr2.mu.Unlock()
	if err2 == nil {
		t.Fatal("persistLocked succeeded after corrupt session-restore.json")
	}
	if _, err := os.Stat(p2 + ".bad"); err != nil {
		t.Fatalf("corrupt session-restore.json not renamed to .bad: %v", err)
	}
}

func TestCursorAndGrokBundlePreferenceAligned(t *testing.T) {
	if !slices.Equal(cursorAppBundleCandidates, cursorDaemonDefaultAppBundles) {
		t.Fatalf("bundle preference diverged: bridge=%v daemon=%v", cursorAppBundleCandidates, cursorDaemonDefaultAppBundles)
	}
	if len(cursorAppBundleCandidates) < 2 || cursorAppBundleCandidates[0] != "/Applications/Grok Build.app" {
		t.Fatalf("expected Grok Build first, got %v", cursorAppBundleCandidates)
	}
}

func TestCursorHostSessionReadableRequiresBothTables(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	makeDB := func(sid string, ddl ...string) {
		dir := filepath.Join(home, ".grok", "agent-host-daemon", "sessions", sid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range ddl {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()
	}

	makeDB("only-item", `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	makeDB("only-kv", `CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`)
	makeDB("both-tables",
		`CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`,
		`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`,
	)

	if cursorHostSessionReadable("only-item") {
		t.Fatal("partial schema with only ItemTable reported readable")
	}
	if cursorHostSessionReadable("only-kv") {
		t.Fatal("partial schema with only cursorDiskKV reported readable")
	}
	if !cursorHostSessionReadable("both-tables") {
		t.Fatal("complete schema with both tables reported unreadable")
	}
}

func TestOpencodeDBAggregateErrorsWhenPartQueryFails(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "oc-partial.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE message (id text, session_id text, time_created integer, time_updated integer, data text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('msg_1','ses_a',1,1,'{"role":"user"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := opencodeDBAggregate(db, "ses_a", nil, 0); err == nil {
		t.Fatal("opencodeDBAggregate returned nil error when part table was missing")
	}
}

func TestThreadWaitSequenceReplaysEventsBetweenPolls(t *testing.T) {
	t.Cleanup(func() {
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	srv := httptest.NewServer(http.HandlerFunc(serveThreadWait))
	defer srv.Close()

	// Seed a baseline change to get a starting sequence cursor.
	wakeThreadWaiters(threadChange{ID: "claude:gap", Parts: []string{"items"}})
	threadWaiters.Lock()
	baseSeq := threadWaiters.seq
	threadWaiters.Unlock()

	// Emit a change while no waiter is connected.
	wakeThreadWaiters(threadChange{ID: "claude:gap", Parts: []string{"queue"}})

	body, _ := json.Marshal(map[string]any{
		"client": "peer-a",
		"ids":    []string{"claude:gap"},
		"after":  baseSeq,
	})
	resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Changes []threadChange `json:"changes"`
		Seq     int64          `json:"seq"`
		Gen     string         `json:"gen"`
		Reset   bool           `json:"reset"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Changes) != 1 || out.Changes[0].ID != "claude:gap" || !slices.Equal(out.Changes[0].Parts, []string{"queue"}) {
		t.Fatalf("expected missed event replay, got %+v", out)
	}
	if out.Seq <= baseSeq || out.Gen == "" {
		t.Fatalf("expected seq > %d and non-empty gen, got %+v", baseSeq, out)
	}

	// Generation mismatch (peer restarted) must return reset=true immediately.
	genBody, _ := json.Marshal(map[string]any{
		"client": "peer-a",
		"ids":    []string{"claude:gap"},
		"after":  out.Seq,
		"gen":    "stale-gen",
	})
	resp2, err := http.Post(srv.URL, "application/json", bytes.NewReader(genBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var out2 struct {
		Reset bool   `json:"reset"`
		Gen   string `json:"gen"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil {
		t.Fatal(err)
	}
	if !out2.Reset || out2.Gen != threadWaitGen {
		t.Fatalf("expected reset=true on gen mismatch, got %+v", out2)
	}
}

func TestSessionDBReadOnlyHealthAndAPIHealth(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sdb, err := openSessionDBAt(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if h := sdb.Health(); h.ReadOnly || h.ReadOnlyReason != "" || h.HasWarnings() {
		t.Fatalf("healthy SessionDB reported warnings: %+v", h)
	}
	prevDB := sessionDB
	t.Cleanup(func() { sessionDB = prevDB })
	sessionDB = sdb
	if p := daemonHealthPayload(nil); p["persistence"] != nil {
		t.Fatalf("healthy SessionDB should omit persistence warning, got %+v", p["persistence"])
	}

	if _, err := sdb.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	sdb.Close()

	ro, err := openSessionDBAt(dbPath)
	if err != nil {
		t.Fatalf("open future sessions.db: %v", err)
	}
	defer ro.Close()

	h := ro.Health()
	if !h.ReadOnly || !strings.Contains(h.ReadOnlyReason, "99") || !h.HasWarnings() {
		t.Fatalf("read-only Health = %+v, want ReadOnly=true with reason mentioning 99", h)
	}

	sessionDB = ro
	payload := daemonHealthPayload(nil)
	if payload["ok"] != true || payload["apiVersion"] != daemonAPIVersion || payload["minClientVersion"] != daemonMinClientVersion {
		t.Fatalf("core /api/health fields altered: %+v", payload)
	}
	if _, ok := payload["features"].([]string); !ok {
		t.Fatalf("missing features slice in /api/health: %+v", payload["features"])
	}
	ph, ok := payload["persistence"].(PersistenceHealth)
	if !ok || !ph.ReadOnly || ph.ReadOnlyReason == "" {
		t.Fatalf("expected persistence warning in /api/health, got %#v", payload["persistence"])
	}
}

func TestSessionDBLoadAllCountsSkippedRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sdb, err := openSessionDBAt(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()

	validJSON := `{"id":"claude:ok1","tool":"claude","sessionId":"ok1","cwd":"/tmp","state":"idle","title":"ok","startedAt":1,"lastActivityAt":3,"messageCount":1}`
	emptyIDJSON := `{"id":"","tool":"claude","sessionId":"bad1"}`
	for i, row := range []struct {
		id   string
		data string
	}{
		{"claude:ok1", validJSON},
		{"claude:corrupt", "{not-json"},
		{"claude:empty", emptyIDJSON},
	} {
		if _, err := sdb.db.Exec(
			`INSERT INTO sessions (id, tool, session_id, cwd, state, title, started_at, last_activity_at, message_count, updated_at, data) VALUES (?, 'claude', ?, '/tmp', 'idle', 't', 1, ?, 1, 1, ?)`,
			row.id, row.id, 10-i, row.data,
		); err != nil {
			t.Fatal(err)
		}
	}

	loaded, err := sdb.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll error: %v", err)
	}
	if len(loaded) != 1 || loaded[0].ID != "claude:ok1" {
		t.Fatalf("LoadAll returned %d sessions (%+v), want 1 (claude:ok1)", len(loaded), loaded)
	}
	h := sdb.Health()
	if h.SkippedRows != 2 || h.LoadErr != "" || !h.HasWarnings() {
		t.Fatalf("Health = %+v, want SkippedRows=2 LoadErr=\"\" HasWarnings=true", h)
	}
}

func TestPeerProxyAllowsSessionResume(t *testing.T) {
	if !peerRouteAllowed(http.MethodPost, "session/resume/claude:abc-123") {
		t.Fatal("peerRouteAllowed rejected POST session/resume/claude:abc-123")
	}
	if peerRouteAllowed(http.MethodGet, "session/resume/claude:abc-123") {
		t.Fatal("peerRouteAllowed should reject GET session/resume/claude:abc-123")
	}

	var gotPath, gotMethod string
	setupCustomPeerForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		writeJSONStatus(w, http.StatusCreated, map[string]any{"ok": true, "terminal": map[string]any{"hostId": "h1"}})
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/m/mac2/api/session/resume/claude:abc-123", strings.NewReader(`{"prompt":"continue"}`))
	w := httptest.NewRecorder()
	servePeerProxy(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("peer session resume status = %d, want 201: %s", w.Code, w.Body.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/session/resume/claude:abc-123" {
		t.Fatalf("proxied request = %s %s, want POST /api/session/resume/claude:abc-123", gotMethod, gotPath)
	}
}

func TestModelSlashCommandParser(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"/model opus", "opus", true},
		{"  /MODEL   gpt-5.4  ", "gpt-5.4", true},
		{"/model\tprovider/model-1", "provider/model-1", true},
		{"/model", "", false},
		{"/model   ", "", false},
		{"/models list", "", false},
		{"please /model opus", "", false},
	}
	for _, tc := range cases {
		got, ok := modelCommand(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("modelCommand(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
