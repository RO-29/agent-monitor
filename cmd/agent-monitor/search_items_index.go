package main

import (
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	cursorIndexMark   = "cursor#"
	opencodeFilesMark = "opencode.files#"
)

// itemOps turns chat items (Cursor, opencode storage files) into the prompt, reply, command and file docs the other agents produce.
func (ix *searchIndex) itemOps(st *searchFileState, items []*OItem, fallbackTs int64) []searchOp {
	var ops []searchOp
	for _, it := range items {
		ts := it.StartedAt
		if ts == 0 {
			ts = fallbackTs
		}
		base := searchDoc{Session: st.session, Agent: st.agent, Cwd: st.cwd, Repo: st.repo, Ts: ts, Turn: st.turn}
		text := strings.TrimSpace(it.Text)
		switch it.Kind {
		case "user":
			if text == "" {
				continue
			}
			st.turn++
			d := base
			d.Turn, d.Kind, d.Text = st.turn, "prompt", clipString(text, 8192)
			ops = append(ops, searchOp{doc: &d})
		case "agent":
			if text == "" {
				continue
			}
			d := base
			d.Kind, d.Text = "reply", clipString(text, 8192)
			ops = append(ops, searchOp{doc: &d})
		case "command", "fileChange", "other":
			name, input, raw := "Bash", map[string]any{"command": it.Command}, it.Command
			switch it.Kind {
			case "fileChange":
				paths := make([]string, 0, len(it.Files))
				for _, f := range it.Files {
					paths = append(paths, f.Path)
				}
				name, input, raw = "Edit", map[string]any{"file_path": strings.Join(paths, " ")}, it.Text
			case "other":
				name, input, raw = strings.Fields(it.Text + " tool")[0], map[string]any{}, it.Text
			}
			ops = append(ops, ix.toolOp(st, base, it.ID, spanID("s", it.ID), name, input, raw))
			if it.Status == "started" {
				continue
			}
			code := -1
			if it.ExitCode != nil {
				code = *it.ExitCode
			}
			ops = append(ops, searchOp{res: &spanResult{Ref: it.ID, Ts: firstNonZero(it.EndedAt, ts), IsErr: it.Status == "failed", Code: code, Text: it.Output, Turn: st.turn, Detect: true}})
		}
	}
	return ops
}

// cursorReadItems picks the reader that serves /api/session/cursor:<id>/items for the transcript path.
func cursorReadItems(id, path string) ([]*OItem, []*ORun, error) {
	if deskID, ok := strings.CutPrefix(path, cursorDeskPrefix); ok {
		return cursorDesktopItems(id, deskID)
	}
	if hostID, ok := strings.CutPrefix(path, cursorHostPrefix); ok {
		return cursorHostItems(id, hostID)
	}
	if isCursorTranscript(path) {
		return cursorTranscriptItems(id, path)
	}
	return cursorItemsFor(id, path)
}

func (ix *searchIndex) setMark(path, agent, session, cwd string, mtime int64) {
	_, _ = ix.w.Exec(`INSERT INTO files(path, size, mtime, offset, session, agent, cwd, turn, head) VALUES(?,0,?,0,?,?,?,0,'')
		ON CONFLICT(path) DO UPDATE SET mtime=excluded.mtime, session=excluded.session, agent=excluded.agent, cwd=excluded.cwd`,
		path, mtime, session, agent, cwd)
}

type cursorMarkRow struct {
	mtime  int64
	offset int64
	turn   int
	head   string
}

func (ix *searchIndex) loadCursorMarks() map[string]cursorMarkRow {
	out := map[string]cursorMarkRow{}
	rows, err := ix.w.Query(`SELECT path, mtime, offset, turn, COALESCE(head,'') FROM files WHERE path LIKE ?`, cursorIndexMark+"%")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var p, head string
		var mtime, off int64
		var turn int
		if rows.Scan(&p, &mtime, &off, &turn, &head) == nil {
			out[p] = cursorMarkRow{mtime: mtime, offset: off, turn: turn, head: head}
		}
	}
	return out
}

var cursorReadItemsFn = cursorReadItems

// cursorItemsPrefixHash fingerprints items[0:n] so append-only indexing detects in-place edits and mid-list shifts.
func cursorItemsPrefixHash(path string, items []*OItem, n int) string {
	if n <= 0 || len(items) == 0 {
		return ""
	}
	if n > len(items) {
		n = len(items)
	}
	h := sha1.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		_, _ = h.Write(buf[:])
		_, _ = io.WriteString(h, s)
	}
	writeStr(path)
	binary.LittleEndian.PutUint64(buf[:], uint64(n))
	_, _ = h.Write(buf[:])
	for i := 0; i < n; i++ {
		it := items[i]
		if it == nil {
			_, _ = h.Write([]byte{0})
			continue
		}
		_, _ = h.Write([]byte{1})
		writeStr(it.ID)
		writeStr(it.Kind)
		writeStr(it.Status)
		writeStr(it.Text)
		writeStr(it.Output)
		writeStr(it.Command)
		if it.ExitCode != nil {
			_, _ = h.Write([]byte{1})
			binary.LittleEndian.PutUint64(buf[:], uint64(*it.ExitCode))
			_, _ = h.Write(buf[:])
		} else {
			_, _ = h.Write([]byte{0})
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(len(it.Files)))
		_, _ = h.Write(buf[:])
		for _, f := range it.Files {
			writeStr(f.Path)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// indexCursor appends new Cursor items into FTS5 and falls back to purge+reindex on reset, edit, or shift.
func (ix *searchIndex) indexCursor() {
	if store == nil {
		return
	}
	var all []*Session
	for _, s := range store.All() {
		if s.Tool == ToolCursor && s.TranscriptPath != "" {
			all = append(all, s)
		}
	}
	known := ix.loadCursorMarks()
	ix.mu.Lock()
	ix.totalFiles += len(all)
	ix.mu.Unlock()
	for _, s := range all {
		mark := cursorIndexMark + s.ID
		prev, hasPrev := known[mark]
		if hasPrev && prev.mtime == s.LastActivityAt {
			continue
		}
		items, _, err := cursorReadItemsFn(s.ID, s.TranscriptPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				ix.setMark(mark, "cursor", s.ID, s.Cwd, s.LastActivityAt)
				continue
			}
			log.Printf("search: index cursor %s: %v", s.ID, err)
			continue
		}
		count := int64(len(items))
		if hasPrev && prev.offset > 0 && count >= prev.offset && prev.head != "" &&
			cursorItemsPrefixHash(s.TranscriptPath, items, int(prev.offset)) == prev.head {
			if count == prev.offset {
				_, _ = ix.w.Exec(`UPDATE files SET mtime=?, cwd=? WHERE path=?`, s.LastActivityAt, s.Cwd, mark)
				continue
			}
			nextHead := cursorItemsPrefixHash(s.TranscriptPath, items, len(items))
			st := &searchFileState{path: mark, agent: "cursor", session: s.ID, cwd: s.Cwd, size: count, mtime: s.LastActivityAt,
				offset: prev.offset, turn: prev.turn, head: nextHead, skipRef: map[string]bool{}, closedRef: map[string]bool{}}
			st.repo = ix.repoFor(s.Cwd)
			if err := ix.apply(st, ix.itemOps(st, items[prev.offset:], s.LastActivityAt), count); err != nil {
				log.Printf("search: index cursor %s: %v", s.ID, err)
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		nextHead := cursorItemsPrefixHash(s.TranscriptPath, items, len(items))
		st := &searchFileState{path: mark, agent: "cursor", session: s.ID, cwd: s.Cwd, size: count, mtime: s.LastActivityAt,
			head: nextHead, skipRef: map[string]bool{}, closedRef: map[string]bool{}}
		st.repo = ix.repoFor(s.Cwd)
		if err := ix.purgeSession(st.session); err != nil {
			log.Printf("search: index cursor %s: %v", s.ID, err)
			continue
		}
		if err := ix.apply(st, ix.itemOps(st, items, s.LastActivityAt), count); err != nil {
			log.Printf("search: index cursor %s: %v", s.ID, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// indexOpencodeFiles indexes the pre-SQLite storage layout (session/<project>/ses_*.json plus message and part dirs).
func (ix *searchIndex) indexOpencodeFiles() {
	root := filepath.Join(homeDir(), ".local", "share", "opencode", "storage")
	metas, _ := filepath.Glob(filepath.Join(root, "session", "*", "ses_*.json"))
	known := ix.loadFileRows()
	ix.mu.Lock()
	ix.totalFiles += len(metas)
	ix.mu.Unlock()
	for _, fp := range metas {
		data, err := readJSONCapped(fp)
		var rec opencodeSession
		if err != nil || json.Unmarshal(data, &rec) != nil || rec.ID == "" {
			continue
		}
		msgDir := filepath.Join(root, "message", rec.ID)
		stamp := opencodeFilesStamp(rec.Time.Updated, msgDir, ocPartRoot(msgDir))
		if k, ok := known[opencodeFilesMark+rec.ID]; ok && k[1] == stamp {
			continue
		}
		msgs, err := ocLoadFiles(msgDir)
		if err != nil && !os.IsNotExist(err) {
			log.Printf("search: index opencode %s: %v", rec.ID, err)
			continue
		}
		items, _ := opencodeBuild("opencode:"+rec.ID, msgs)
		st := &searchFileState{path: opencodeFilesMark + rec.ID, agent: "opencode", session: "opencode:" + rec.ID, cwd: rec.Directory, mtime: stamp,
			skipRef: map[string]bool{}, closedRef: map[string]bool{}}
		st.repo = ix.repoFor(rec.Directory)
		if err := ix.purgeSession(st.session); err != nil {
			log.Printf("search: index opencode %s: %v", rec.ID, err)
			continue
		}
		if err := ix.apply(st, ix.itemOps(st, items, rec.Time.Updated), 0); err != nil {
			log.Printf("search: index opencode %s: %v", rec.ID, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// opencodeFilesStamp is the newest of the session's updated time and the mtimes of its message dir and part dirs.
func opencodeFilesStamp(updated int64, msgDir, partRoot string) int64 {
	stamp := updated
	touch := func(p string) {
		if fi, err := os.Stat(p); err == nil {
			stamp = max(stamp, fi.ModTime().UnixMilli())
		}
	}
	touch(msgDir)
	es, _ := os.ReadDir(msgDir)
	for _, e := range es {
		if n, ok := strings.CutSuffix(e.Name(), ".json"); ok && !e.IsDir() {
			touch(filepath.Join(partRoot, n))
		}
	}
	return stamp
}
