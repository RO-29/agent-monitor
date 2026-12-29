package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OpenCode 1.2+ keeps sessions in SQLite; only session, message and part are read, never account or credential.
const opencodeDBMark = "opencode.db#"

func opencodeDBPath() string {
	return filepath.Join(homeDir(), ".local", "share", "opencode", "opencode.db")
}

var (
	opencodeDBMu   sync.Mutex
	opencodeDBConn *sql.DB
)

func opencodeDB() (*sql.DB, error) {
	opencodeDBMu.Lock()
	defer opencodeDBMu.Unlock()
	if opencodeDBConn != nil {
		return opencodeDBConn, nil
	}
	db, err := sql.Open("sqlite", "file:"+opencodeDBPath()+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	opencodeDBConn = db
	return db, nil
}

type opencodeDBSession struct {
	ID, Directory, Title string
	Created, Updated     int64
}

// startOpencodeDBAdapter polls the session table by time_updated and reports true when the DB exists.
func startOpencodeDBAdapter(s *Store) bool {
	if !pathExists(opencodeDBPath()) {
		return false
	}
	db, err := opencodeDB()
	if err != nil {
		return false
	}
	since := time.Now().Add(-opencodeScanAge).UnixMilli()
	seen := map[string]int64{}
	tick := func() {
		rows, err := db.Query(`SELECT id, directory, title, time_created, time_updated FROM session
			WHERE time_updated > ? AND time_archived IS NULL ORDER BY time_updated LIMIT 500`, since)
		if err != nil {
			return
		}
		var got []opencodeDBSession
		for rows.Next() {
			var r opencodeDBSession
			if rows.Scan(&r.ID, &r.Directory, &r.Title, &r.Created, &r.Updated) == nil {
				got = append(got, r)
			}
		}
		rows.Close()
		for _, r := range got {
			if r.Updated > since {
				since = r.Updated
			}
			_, known := seen[r.ID]
			seen[r.ID] = r.Updated
			opencodeDBUpsert(s, db, r, !known)
		}
	}
	tick()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for range t.C {
			tick()
		}
	}()
	return true
}

func opencodeDBUpsert(s *Store, db *sql.DB, r opencodeDBSession, first bool) {
	in := UpsertInput{
		Tool: ToolOpencode, SessionID: r.ID,
		Cwd: r.Directory, HasCwd: true,
		LastActivityAtOverride: r.Updated,
		StartedAtOverride:      r.Created,
		TranscriptPath:         opencodeDBMark + r.ID, HasTranscript: true,
	}
	if first {
		in.State, in.HasState = ClassifyAge(time.Now().UnixMilli()-r.Updated), true
		in.EventKind, in.EventText = "seed", r.Title
	} else {
		in.State, in.HasState = StateRunning, true
		in.EventKind = "assistant_message"
	}
	if r.Title != "" && !opencodeDefaultTitle(r.Title) {
		in.Title, in.HasTitle = r.Title, true
	}
	if agg, err := opencodeDBAggregate(db, r.ID, nil, 0); err == nil {
		t := agg.Tokens
		in.Tokens = &t
		if first {
			in.ToolUsageDelta = agg.ToolUsage
		} else {
			in.ToolUsageDelta = opencodeToolDelta(r.ID, agg.ToolUsage)
		}
		opencodeAggNote(r.ID, agg.ToolUsage)
		if agg.FirstMessage != "" {
			in.FirstMessage, in.HasFirst = agg.FirstMessage, true
		}
		if agg.LastMessage != "" {
			in.Message, in.HasMessage = agg.LastMessage, true
		}
		if agg.Model != "" {
			in.Model, in.HasModel = agg.Model, true
		}
		in.FilesTouchedSet, in.HasFiles = len(agg.Files), true
		in.MessageCountSet, in.HasMessageCount = agg.MessageCount, true
	}
	s.Upsert(in)
}

// opencodeToolDelta returns the tool counts added since the last note for this session.
func opencodeToolDelta(id string, now map[string]int) map[string]int {
	opencodeAggMu.Lock()
	var prev map[string]int
	if st := opencodeAgg[id]; st != nil {
		prev = st.tools
	}
	opencodeAggMu.Unlock()
	delta := map[string]int{}
	for k, v := range now {
		if d := v - prev[k]; d > 0 {
			delta[k] = d
		}
	}
	return delta
}

// opencodeDBAggregate reads one session's messages and parts; rows over opencodeJSONMax are skipped.
func opencodeDBAggregate(db *sql.DB, id string, detailOut *SessionDetail, maxMessages int) (opencodeAggregate, error) {
	rows, err := db.Query(`SELECT id, time_created, data FROM message WHERE session_id = ? AND length(data) <= ? ORDER BY time_created, id`, id, opencodeJSONMax)
	if err != nil {
		return opencodeAggregate{}, err
	}
	var msgs []opencodeMsgRec
	for rows.Next() {
		var mid, data string
		var created int64
		if rows.Scan(&mid, &created, &data) != nil {
			continue
		}
		var rec opencodeMsgRec
		if json.Unmarshal([]byte(data), &rec) != nil {
			continue
		}
		rec.ID = mid
		if rec.Time.Created == 0 {
			rec.Time.Created = created
		}
		msgs = append(msgs, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return opencodeAggregate{}, err
	}
	rows.Close()
	parts := map[string][]opencodePartRec{}
	prow, err := db.Query(`SELECT id, message_id, data FROM part WHERE session_id = ? AND length(data) <= ? ORDER BY id`, id, opencodeJSONMax)
	if err != nil {
		return opencodeAggregate{}, err
	}
	for prow.Next() {
		var pid, mid, data string
		if err := prow.Scan(&pid, &mid, &data); err != nil {
			prow.Close()
			return opencodeAggregate{}, fmt.Errorf("opencode part scan: %w", err)
		}
		var p opencodePartRec
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			prow.Close()
			return opencodeAggregate{}, fmt.Errorf("opencode part %s decode: %w", pid, err)
		}
		p.ID, p.MessageID = pid, mid
		parts[mid] = append(parts[mid], p)
	}
	if err := prow.Err(); err != nil {
		prow.Close()
		return opencodeAggregate{}, err
	}
	prow.Close()
	return aggregateOpencode(msgs, func(mid string) []opencodePartRec { return parts[mid] }, detailOut, maxMessages), nil
}

// opencodeDBSessionID returns the session id when a transcript path points into opencode.db.
func opencodeDBSessionID(transcript string) (string, bool) {
	return strings.CutPrefix(transcript, opencodeDBMark)
}
