package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const sessionDBSchemaVersion = 1

var structJSONKeysCache sync.Map // reflect.Type -> map[string]bool

// structJSONFields returns top-level JSON field names mapped to their field types.
func structJSONFields(t reflect.Type) map[string]reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if cached, ok := structJSONKeysCache.Load(t); ok {
		return cached.(map[string]reflect.Type)
	}
	fields := map[string]reflect.Type{}
	var collect func(reflect.Type)
	collect = func(rt reflect.Type) {
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if f.Anonymous && name == "" {
				ft := f.Type
				for ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				collect(ft)
				continue
			}
			if name == "" {
				name = f.Name
			}
			fields[name] = f.Type
		}
	}
	collect(t)
	structJSONKeysCache.Store(t, fields)
	return fields
}

// extractUnknownJSONFields returns unknown JSON entries, recursing into nested struct objects.
func extractUnknownJSONFields(blob []byte, t reflect.Type) map[string]json.RawMessage {
	var raw map[string]json.RawMessage
	if json.Unmarshal(blob, &raw) != nil || len(raw) == 0 {
		return nil
	}
	known := structJSONFields(t)
	var extras map[string]json.RawMessage
	for k, v := range raw {
		ft, ok := known[k]
		if !ok {
			if extras == nil {
				extras = map[string]json.RawMessage{}
			}
			extras[k] = v
			continue
		}
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct {
			if sub := extractUnknownJSONFields(v, ft); len(sub) > 0 {
				if encoded, err := json.Marshal(sub); err == nil {
					if extras == nil {
						extras = map[string]json.RawMessage{}
					}
					extras[k] = encoded
				}
			}
		}
	}
	return extras
}

// mergeUnknownJSONFields preserves unknown top-level and nested struct fields in a JSON object.
func mergeUnknownJSONFields(blob []byte, extras map[string]json.RawMessage) []byte {
	if len(extras) == 0 {
		return blob
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(blob, &obj) != nil || obj == nil {
		return blob
	}
	changed := false
	for k, v := range extras {
		existing, exists := obj[k]
		if !exists {
			obj[k] = v
			changed = true
			continue
		}
		var subExtras map[string]json.RawMessage
		if json.Unmarshal(v, &subExtras) == nil && len(subExtras) > 0 {
			mergedSub := mergeUnknownJSONFields(existing, subExtras)
			if string(mergedSub) != string(existing) {
				obj[k] = mergedSub
				changed = true
			}
		}
	}
	if !changed {
		return blob
	}
	merged, err := json.Marshal(obj)
	if err != nil {
		return blob
	}
	return merged
}

// probeSQLiteUserVersion reads PRAGMA user_version in read-only mode without modifying WAL or schema.
func probeSQLiteUserVersion(dbPath string) (ver int, exists bool, err error) {
	fi, statErr := os.Stat(dbPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return 0, false, nil
		}
		return 0, false, statErr
	}
	if fi.Size() == 0 {
		return 0, true, nil
	}
	roDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	if err != nil {
		return 0, true, err
	}
	defer roDB.Close()
	if err := roDB.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		return 0, true, err
	}
	return ver, true, nil
}

// backupSQLiteFile writes a consistent snapshot including WAL frames before a schema migration.
func backupSQLiteFile(db *sql.DB, dbPath string, fromVersion int) error {
	fi, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Size() == 0 {
		return nil
	}
	bakPath := fmt.Sprintf("%s.bak-v%d", dbPath, fromVersion)
	if _, err := os.Stat(bakPath); err == nil {
		return nil
	}
	tmp := bakPath + ".tmp"
	_ = os.Remove(tmp)
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("backup %s: %w", filepath.Base(dbPath), err)
	}
	if err := os.Rename(tmp, bakPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("backup rename %s: %w", filepath.Base(dbPath), err)
	}
	return nil
}

// PersistenceHealth reports read-only fallback and row load warnings for SessionDB.
type PersistenceHealth struct {
	ReadOnly       bool   `json:"readOnly,omitempty"`
	ReadOnlyReason string `json:"readOnlyReason,omitempty"`
	SkippedRows    int    `json:"skippedRows,omitempty"`
	LoadErr        string `json:"loadErr,omitempty"`
}

func (h PersistenceHealth) HasWarnings() bool {
	return h.ReadOnly || h.SkippedRows > 0 || h.LoadErr != ""
}

// SessionDB is a local SQLite mirror of the in-memory session store.
type SessionDB struct {
	db             *sql.DB
	readOnly       bool
	readOnlyReason string
	savedMu        sync.Mutex
	saved          map[string]uint64 // id to a hash of the last saved record
	rawExtras      map[string]map[string]json.RawMessage
	skippedRows    int
	loadErr        string
}

func (d *SessionDB) Health() PersistenceHealth {
	if d == nil {
		return PersistenceHealth{}
	}
	d.savedMu.Lock()
	skipped := d.skippedRows
	loadErr := d.loadErr
	d.savedMu.Unlock()
	return PersistenceHealth{
		ReadOnly:       d.readOnly,
		ReadOnlyReason: d.readOnlyReason,
		SkippedRows:    skipped,
		LoadErr:        loadErr,
	}
}

func sessionDBPath() string { return filepath.Join(stateDir(), "sessions.db") }

func OpenSessionDB() (*SessionDB, error) {
	return openSessionDBAt(sessionDBPath())
}

func openSessionDBAt(dbPath string) (*SessionDB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, err
	}
	ver, exists, err := probeSQLiteUserVersion(dbPath)
	if err != nil {
		return nil, err
	}
	if exists && ver > sessionDBSchemaVersion {
		roDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
		if err != nil {
			return nil, err
		}
		roDB.SetMaxOpenConns(1)
		reason := fmt.Sprintf("schema version %d is newer than supported %d", ver, sessionDBSchemaVersion)
		log.Printf("sessions.db: %s; opening read-only", reason)
		return &SessionDB{db: roDB, readOnly: true, readOnlyReason: reason}, nil
	}
	// _busy_timeout avoids SQLITE_BUSY mid-snapshot; WAL enables crash-safe incremental writes.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		db.Close()
		return nil, err
	}
	if ver > sessionDBSchemaVersion {
		db.Close()
		roDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
		if err != nil {
			return nil, err
		}
		roDB.SetMaxOpenConns(1)
		reason := fmt.Sprintf("schema version %d is newer than supported %d", ver, sessionDBSchemaVersion)
		log.Printf("sessions.db: %s; opening read-only", reason)
		return &SessionDB{db: roDB, readOnly: true, readOnlyReason: reason}, nil
	}
	if ver < sessionDBSchemaVersion {
		var hasSessions int
		_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&hasSessions)
		if ver > 0 || hasSessions > 0 {
			if err := backupSQLiteFile(db, dbPath, ver); err != nil {
				db.Close()
				return nil, err
			}
		}
		tx, err := db.Begin()
		if err != nil {
			db.Close()
			return nil, err
		}
		if _, err := tx.Exec(`
			CREATE TABLE IF NOT EXISTS sessions (
				id               TEXT PRIMARY KEY,
				tool             TEXT,
				session_id       TEXT,
				cwd              TEXT,
				state            TEXT,
				title            TEXT,
				started_at       INTEGER,
				last_activity_at INTEGER,
				message_count    INTEGER,
				updated_at       INTEGER,
				data             TEXT NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_sessions_last ON sessions(last_activity_at);
		`); err != nil {
			_ = tx.Rollback()
			db.Close()
			return nil, err
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, sessionDBSchemaVersion)); err != nil {
			_ = tx.Rollback()
			db.Close()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &SessionDB{db: db}, nil
}

// Save upserts every session by id, preserving unknown JSON fields from newer versions.
func (d *SessionDB) Save(sessions []*Session) (int, error) {
	if d.readOnly {
		return 0, nil
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	stmt, err := tx.Prepare(`
		INSERT INTO sessions (id, tool, session_id, cwd, state, title, started_at, last_activity_at, message_count, updated_at, data)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			tool=excluded.tool, session_id=excluded.session_id, cwd=excluded.cwd,
			state=excluded.state, title=excluded.title, started_at=excluded.started_at,
			last_activity_at=excluded.last_activity_at, message_count=excluded.message_count,
			updated_at=excluded.updated_at, data=excluded.data`)
	if err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	defer stmt.Close()
	now := time.Now().UnixMilli()
	n := 0
	d.savedMu.Lock()
	defer d.savedMu.Unlock()
	if d.saved == nil {
		d.saved = map[string]uint64{}
	}
	wrote := map[string]uint64{}
	for _, s := range sessions {
		blob, err := json.Marshal(s)
		if err != nil {
			continue
		}
		if extras := d.rawExtras[s.ID]; len(extras) > 0 {
			blob = mergeUnknownJSONFields(blob, extras)
		}
		h := fnv.New64a()
		h.Write(blob)
		sum := h.Sum64()
		if d.saved[s.ID] == sum {
			continue // unchanged since the last save: each save rewrote every session
		}
		wrote[s.ID] = sum
		if _, err := stmt.Exec(s.ID, string(s.Tool), s.SessionID, s.Cwd, string(s.State),
			s.Title, s.StartedAt, s.LastActivityAt, s.MessageCount, now, string(blob)); err != nil {
			_ = tx.Rollback()
			return n, err
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for id, sum := range wrote {
		d.saved[id] = sum
	}
	return n, nil
}

// LoadAll returns every persisted session, newest activity first.
func (d *SessionDB) LoadAll() ([]*Session, error) {
	rows, err := d.db.Query(`SELECT data FROM sessions ORDER BY last_activity_at DESC`)
	if err != nil {
		d.savedMu.Lock()
		d.loadErr = err.Error()
		d.savedMu.Unlock()
		return nil, err
	}
	defer rows.Close()
	var out []*Session
	in := interner{}
	projCache := map[string]string{}
	loadedExtras := map[string]map[string]json.RawMessage{}
	sessType := reflect.TypeOf(Session{})
	skipped := 0
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			skipped++
			continue
		}
		var s Session
		if json.Unmarshal(blob, &s) == nil && s.ID != "" {
			if extras := extractUnknownJSONFields(blob, sessType); len(extras) > 0 {
				loadedExtras[s.ID] = extras
			}
			if s.Tool == ToolClaude {
				s.Cwd = repairClaudeCwdCached(s.Cwd, s.TranscriptPath, projCache)
			}
			in.session(&s)
			out = append(out, &s)
		} else {
			skipped++
		}
	}
	rowsErr := rows.Err()
	if skipped > 0 {
		log.Printf("sessions.db: skipped %d unreadable or corrupt session row(s) during load", skipped)
	}
	d.savedMu.Lock()
	d.skippedRows = skipped
	if rowsErr != nil {
		d.loadErr = rowsErr.Error()
	} else {
		d.loadErr = ""
	}
	if len(loadedExtras) > 0 {
		if d.rawExtras == nil {
			d.rawExtras = map[string]map[string]json.RawMessage{}
		}
		for id, ex := range loadedExtras {
			d.rawExtras[id] = ex
		}
	}
	d.savedMu.Unlock()
	return out, rowsErr
}

// interner shares equal strings across restored sessions; process ticks repeat one text thousands of times.
type interner map[string]string

func (in interner) str(s string) string {
	if s == "" {
		return s
	}
	if v, ok := in[s]; ok {
		return v
	}
	in[s] = s
	return s
}

func (in interner) session(s *Session) {
	s.Cwd, s.Model, s.Branch, s.Mode = in.str(s.Cwd), in.str(s.Model), in.str(s.Branch), in.str(s.Mode)
	s.Tool, s.State = Tool(in.str(string(s.Tool))), State(in.str(string(s.State)))
	if len(s.RecentEvents) == 0 {
		return
	}
	ev := make([]RecentEvent, len(s.RecentEvents))
	for i, e := range s.RecentEvents {
		ev[i] = RecentEvent{Ts: e.Ts, Kind: in.str(e.Kind), Text: in.str(e.Text)}
	}
	s.RecentEvents = ev
}

func (d *SessionDB) Count() int {
	var n int
	_ = d.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n)
	return n
}

func (d *SessionDB) Close() error { return d.db.Close() }

// dropCursorProcessRows deletes rows the process scan made; a live run comes back within one scan.
func (d *SessionDB) dropCursorProcessRows() {
	if d.readOnly {
		return
	}
	if r, err := d.db.Exec(`DELETE FROM sessions WHERE tool = ? AND session_id LIKE 'pid-%'`, string(ToolCursorAgent)); err == nil {
		if n, _ := r.RowsAffected(); n > 0 {
			log.Printf("sessions.db: dropped %d cursor-agent process row(s)", n)
		}
	}
}

// importSnapshotIfEmpty seeds the DB from the newest sessions-snapshot-*.json
// (written by hand before the sqlite migration) the first time the DB is empty,
// so the migration restart doesn't lose the sessions that were only in memory.
func (d *SessionDB) importSnapshotIfEmpty() {
	if d.Count() > 0 {
		return
	}
	dir := stateDir()
	entries, _ := filepath.Glob(filepath.Join(dir, "sessions-snapshot-*.json"))
	if len(entries) == 0 {
		return
	}
	sort.Strings(entries)
	newest := entries[len(entries)-1]
	raw, err := os.ReadFile(newest)
	if err != nil {
		return
	}
	var wrap struct {
		Sessions []*Session `json:"sessions"`
	}
	if json.Unmarshal(raw, &wrap) != nil || len(wrap.Sessions) == 0 {
		return
	}
	if n, err := d.Save(wrap.Sessions); err == nil {
		log.Printf("sessions.db: imported %d session(s) from %s", n, filepath.Base(newest))
	}
}

// StartSessionPersistence loads persisted history into the store, then snapshots
// the store to SQLite every `every` and returns a flush func for shutdown.
func StartSessionPersistence(s *Store, db *SessionDB, every time.Duration) (flush func()) {
	db.importSnapshotIfEmpty()
	db.dropCursorProcessRows()
	if hist, err := db.LoadAll(); err != nil {
		log.Printf("sessions.db: load failed: %v", err)
		if len(hist) > 0 {
			added := s.LoadHistorical(hist)
			log.Printf("sessions.db: restored %d partial historical session(s) (%d already live)", added, len(hist)-added)
		}
	} else if len(hist) > 0 {
		added := s.LoadHistorical(hist)
		log.Printf("sessions.db: restored %d historical session(s) (%d already live)", added, len(hist)-added)
	}
	snapshot := func() {
		if n, err := db.Save(s.All()); err != nil {
			log.Printf("sessions.db: snapshot failed: %v", err)
		} else {
			log.Printf("sessions.db: snapshotted %d session(s)", n)
		}
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for range t.C {
			snapshot()
		}
	}()
	return snapshot
}
