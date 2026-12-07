package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"sort"
	"strings"
	"time"
)

// canonTool maps lowercase Pi and OpenCode tool names to the names toolFamily knows.
func canonTool(name string) string {
	switch name {
	case "bash", "read", "edit", "write", "grep", "glob":
		return strings.ToUpper(name[:1]) + name[1:]
	}
	return name
}

func (ix *searchIndex) parsePiLine(st *searchFileState, line []byte, ops []searchOp) []searchOp {
	var rec piLine
	if json.Unmarshal(line, &rec) != nil {
		return ops
	}
	ts := parseRFC3339Ms(rec.Timestamp)
	if rec.Type == "session" {
		if rec.ID != "" {
			st.session = "pi:" + rec.ID
		}
		if rec.Cwd != "" {
			st.cwd, st.repo = rec.Cwd, ix.repoFor(rec.Cwd)
		}
		return ops
	}
	m := rec.Message
	if rec.Type != "message" || m == nil {
		return ops
	}
	base := searchDoc{Session: st.session, Agent: "pi", Cwd: st.cwd, Repo: st.repo, Ts: ts, Turn: st.turn}
	switch m.Role {
	case "user":
		if t := strings.TrimSpace(piText(m.Content)); t != "" {
			st.turn++
			d := base
			d.Turn, d.Kind, d.Text = st.turn, "prompt", clipString(t, 8192)
			ops = append(ops, searchOp{doc: &d})
		}
	case "assistant":
		if t := strings.TrimSpace(piText(m.Content)); t != "" {
			d := base
			d.Kind, d.Text = "reply", clipString(t, 8192)
			ops = append(ops, searchOp{doc: &d})
		}
		for _, b := range m.Content {
			if b.Type != "toolCall" {
				continue
			}
			var input map[string]any
			_ = json.Unmarshal(b.Arguments, &input)
			ops = append(ops, ix.toolOp(st, base, b.ID, spanID("s", b.ID+b.Name), canonTool(b.Name), input, string(b.Arguments)))
		}
	case "toolResult":
		var extra struct {
			Message struct {
				IsError bool `json:"isError"`
			} `json:"message"`
		}
		_ = json.Unmarshal(line, &extra)
		ops = append(ops, searchOp{res: &spanResult{Ref: m.ToolCallID, Ts: ts, IsErr: extra.Message.IsError, Code: -1, Text: piText(m.Content), Turn: st.turn, Detect: true}})
	}
	return ops
}

// indexOpencode re-indexes each OpenCode session whose time_updated moved past the stored one.
func (ix *searchIndex) indexOpencode() {
	if !pathExists(opencodeDBPath()) {
		ix.indexOpencodeFiles()
		return
	}
	db, err := opencodeDB()
	if err != nil {
		return
	}
	rows, err := db.Query(`SELECT id, directory, time_updated FROM session ORDER BY time_updated DESC`)
	if err != nil {
		return
	}
	type sess struct {
		id, dir string
		updated int64
	}
	var all []sess
	for rows.Next() {
		var s sess
		var dir sql.NullString
		if rows.Scan(&s.id, &dir, &s.updated) == nil {
			s.dir = dir.String
			all = append(all, s)
		}
	}
	rows.Close()
	known := ix.loadFileRows()
	ix.mu.Lock()
	ix.totalFiles += len(all)
	ix.mu.Unlock()
	for _, s := range all {
		if k, ok := known[opencodeDBMark+s.id]; ok && k[1] == s.updated {
			continue
		}
		if err := ix.indexOpencodeSession(db, s.id, s.dir, s.updated); err != nil {
			log.Printf("search: index opencode %s: %v", s.id, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (ix *searchIndex) indexOpencodeSession(db *sql.DB, id, dir string, updated int64) error {
	st := &searchFileState{path: opencodeDBMark + id, agent: "opencode", session: "opencode:" + id, cwd: dir, mtime: updated,
		skipRef: map[string]bool{}, closedRef: map[string]bool{}}
	st.repo = ix.repoFor(dir)
	if err := ix.purgeSession(st.session); err != nil {
		return err
	}
	var det SessionDetail
	if _, err := opencodeDBAggregate(db, id, &det, 0); err != nil {
		return err
	}
	type item struct {
		ts   int64
		msg  *DetailMsg
		tool *DetailTool
	}
	var items []item
	for i := range det.Messages {
		items = append(items, item{ts: det.Messages[i].Ts, msg: &det.Messages[i]})
	}
	for i := range det.ToolCalls {
		items = append(items, item{ts: det.ToolCalls[i].Ts, tool: &det.ToolCalls[i]})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ts < items[j].ts })
	var ops []searchOp
	for _, it := range items {
		base := searchDoc{Session: st.session, Agent: "opencode", Cwd: st.cwd, Repo: st.repo, Ts: it.ts, Turn: st.turn}
		if m := it.msg; m != nil {
			t := strings.TrimSpace(m.Text)
			switch {
			case t == "":
			case m.Role == "user":
				st.turn++
				d := base
				d.Turn, d.Kind, d.Text = st.turn, "prompt", clipString(t, 8192)
				ops = append(ops, searchOp{doc: &d})
			case m.Role == "assistant":
				d := base
				d.Kind, d.Text = "reply", clipString(t, 8192)
				ops = append(ops, searchOp{doc: &d})
			}
			continue
		}
		tc := it.tool
		var input map[string]any
		_ = json.Unmarshal([]byte(tc.Args), &input)
		if input != nil && input["file_path"] == nil {
			if v, ok := input["filePath"]; ok {
				input["file_path"] = v
			}
		}
		ops = append(ops, ix.toolOp(st, base, tc.ID, spanID("s", tc.ID), canonTool(tc.Name), input, tc.Args))
		ops = append(ops, searchOp{res: &spanResult{Ref: tc.ID, Ts: tc.Ts, Code: -1, Text: tc.Result, Turn: st.turn, Detect: true}})
	}
	return ix.apply(st, ops, 0)
}
