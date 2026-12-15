package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Chat items for opencode sessions, read from opencode.db or the older storage/{message,part} JSON files.

type ocMsgExtra struct {
	Time struct {
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error json.RawMessage `json:"error"`
}

type ocPart struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
	Tool      string `json:"tool"`
	Time      struct {
		Start int64 `json:"start"`
		End   int64 `json:"end"`
	} `json:"time"`
	State struct {
		Status   string         `json:"status"`
		Input    map[string]any `json:"input"`
		Output   any            `json:"output"`
		Error    string         `json:"error"`
		Metadata map[string]any `json:"metadata"`
		Time     struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		} `json:"time"`
	} `json:"state"`
}

type ocMsg struct {
	rec   opencodeMsgRec
	extra ocMsgExtra
	parts []ocPart
}

func ocParseMsg(id, data string, created int64) (ocMsg, bool) {
	var m ocMsg
	if json.Unmarshal([]byte(data), &m.rec) != nil {
		return m, false
	}
	_ = json.Unmarshal([]byte(data), &m.extra)
	m.rec.ID = id
	if m.rec.Time.Created == 0 {
		m.rec.Time.Created = created
	}
	return m, true
}

func ocSortMsgs(msgs []ocMsg) {
	sort.SliceStable(msgs, func(i, j int) bool {
		a, b := msgs[i].rec, msgs[j].rec
		if a.Time.Created != b.Time.Created {
			return a.Time.Created < b.Time.Created
		}
		return a.ID < b.ID
	})
}

func ocLoadDB(db *sql.DB, id string) ([]ocMsg, error) {
	rows, err := db.Query(`SELECT id, time_created, data FROM message WHERE session_id = ? AND length(data) <= ? ORDER BY time_created, id`, id, opencodeJSONMax)
	if err != nil {
		return nil, err
	}
	var msgs []ocMsg
	for rows.Next() {
		var mid, data string
		var created int64
		if rows.Scan(&mid, &created, &data) != nil {
			continue
		}
		if m, ok := ocParseMsg(mid, data, created); ok {
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	parts := map[string][]ocPart{}
	prow, err := db.Query(`SELECT id, message_id, data FROM part WHERE session_id = ? AND length(data) <= ? ORDER BY id`, id, opencodeJSONMax)
	if err == nil {
		for prow.Next() {
			var pid, mid, data string
			var p ocPart
			if prow.Scan(&pid, &mid, &data) != nil || json.Unmarshal([]byte(data), &p) != nil {
				continue
			}
			p.ID = pid
			parts[mid] = append(parts[mid], p)
		}
		prow.Close()
	}
	for i := range msgs {
		msgs[i].parts = parts[msgs[i].rec.ID]
	}
	return msgs, nil
}

// ocPartRoot is storage/part for a message dir storage/message/<session>.
func ocPartRoot(msgDir string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(filepath.Clean(msgDir))), "part")
}

func ocLoadFiles(msgDir string) ([]ocMsg, error) {
	entries, err := os.ReadDir(msgDir)
	if err != nil {
		return nil, err
	}
	partRoot := ocPartRoot(msgDir)
	var msgs []ocMsg
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "msg_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := readJSONCapped(filepath.Join(msgDir, name))
		if err != nil {
			continue
		}
		m, ok := ocParseMsg(strings.TrimSuffix(name, ".json"), string(data), 0)
		if !ok {
			continue
		}
		pdir := filepath.Join(partRoot, m.rec.ID)
		pes, _ := os.ReadDir(pdir)
		for _, pe := range pes {
			if !strings.HasPrefix(pe.Name(), "prt_") || !strings.HasSuffix(pe.Name(), ".json") {
				continue
			}
			pd, err := readJSONCapped(filepath.Join(pdir, pe.Name()))
			var p ocPart
			if err != nil || json.Unmarshal(pd, &p) != nil {
				continue
			}
			if p.ID == "" {
				p.ID = strings.TrimSuffix(pe.Name(), ".json")
			}
			m.parts = append(m.parts, p)
		}
		msgs = append(msgs, m)
	}
	ocSortMsgs(msgs)
	return msgs, nil
}

// opencodeItemsFor reads a session by its transcript path: "opencode.db#<id>" or the storage message dir.
func opencodeItemsFor(threadID, transcript string) ([]*OItem, []*ORun, error) {
	var msgs []ocMsg
	if id, ok := opencodeDBSessionID(transcript); ok {
		db, err := opencodeDB()
		if err != nil {
			return nil, nil, err
		}
		if msgs, err = ocLoadDB(db, id); err != nil {
			return nil, nil, err
		}
	} else {
		var err error
		if msgs, err = ocLoadFiles(transcript); err != nil {
			return nil, nil, err
		}
	}
	items, runs := opencodeBuild(threadID, msgs)
	return items, runs, nil
}

func opencodeBuild(threadID string, msgs []ocMsg) ([]*OItem, []*ORun) {
	var items []*OItem
	var runs []*ORun
	var run *ORun
	var lastAsst *ocMsg
	pending := false
	closeRun := func(at int64) {
		if run == nil {
			return
		}
		switch {
		case lastAsst != nil && len(lastAsst.extra.Error) > 0 && string(lastAsst.extra.Error) != "null":
			run.Status = "failed"
		case pending:
			run.Status = "running"
		default:
			run.Status = "completed"
		}
		if run.Status != "running" {
			run.EndedAt = at
		}
	}
	lastAt := int64(0)
	for i := range msgs {
		m := &msgs[i]
		ts := m.rec.Time.Created
		add := func(id string, it *OItem) {
			it.ID, it.ThreadID, it.RunID = threadID+"@"+id, threadID, ""
			if run != nil {
				it.RunID = run.ID
			}
			if it.StartedAt == 0 {
				it.StartedAt = ts
			}
			items = append(items, it)
		}
		switch m.rec.Role {
		case "user":
			var texts []string
			for _, p := range m.parts {
				if p.Type == "text" && !p.Synthetic && strings.TrimSpace(p.Text) != "" {
					texts = append(texts, p.Text)
				}
			}
			if len(texts) == 0 {
				continue
			}
			closeRun(lastAt)
			text := strings.Join(texts, "\n")
			run = &ORun{ID: threadID + "@" + m.rec.ID, ThreadID: threadID, Index: len(runs), Prompt: text, Status: "running", StartedAt: ts}
			runs = append(runs, run)
			lastAsst, pending = nil, false
			add(m.rec.ID, &OItem{Kind: "user", Status: "completed", Text: text, EndedAt: ts})
		case "assistant":
			lastAsst = m
			t := m.rec.Tokens
			if run != nil && (t.Input+t.Output+t.Reasoning+t.Cache.Read+t.Cache.Write) > 0 {
				if run.Usage == nil {
					run.Usage = &OUsage{}
				}
				run.Usage.InTokens += int64(t.Input + t.Cache.Read + t.Cache.Write)
				run.Usage.CachedIn += int64(t.Cache.Read)
				run.Usage.OutTokens += int64(t.Output + t.Reasoning)
			}
			if m.extra.Time.Completed > ts {
				lastAt = m.extra.Time.Completed
			} else {
				lastAt = max(lastAt, ts)
			}
			for _, p := range m.parts {
				switch p.Type {
				case "text":
					if s := strings.TrimSpace(p.Text); s != "" && !p.Synthetic {
						add(p.ID, &OItem{Kind: "agent", Status: "completed", Text: s, StartedAt: p.Time.Start, EndedAt: p.Time.End})
					}
				case "reasoning":
					if s := strings.TrimSpace(p.Text); s != "" {
						add(p.ID, &OItem{Kind: "reasoning", Status: "completed", Text: s, StartedAt: p.Time.Start, EndedAt: p.Time.End})
					}
				case "tool":
					if p.Tool == "" {
						continue
					}
					it := opencodeToolItem(p)
					if it.Status == "started" {
						pending = true
					}
					add(p.ID, it)
				}
			}
		}
	}
	closeRun(lastAt)
	return items, runs
}

func ocOutputText(p ocPart) string {
	switch v := p.State.Output.(type) {
	case string:
		if v != "" {
			return v
		}
	case map[string]any:
		if s, _ := v["text"].(string); s != "" {
			return s
		}
	}
	return p.State.Error
}

func ocInputStr(in map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, _ := in[k].(string); v != "" {
			return v
		}
	}
	return ""
}

func ocLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func opencodeToolItem(p ocPart) *OItem {
	status := "started"
	switch p.State.Status {
	case "completed":
		status = "completed"
	case "error":
		status = "failed"
	}
	in := p.State.Input
	it := &OItem{Status: status, StartedAt: p.State.Time.Start, EndedAt: p.State.Time.End, Output: clipString(ocOutputText(p), 8192)}
	name := strings.ToLower(p.Tool)
	switch name {
	case "bash", "shell":
		it.Kind, it.Text, it.Command = "command", p.Tool, ocInputStr(in, "command", "cmd")
		it.Cwd = ocInputStr(in, "workdir", "cwd")
		if code, ok := p.State.Metadata["exit"].(float64); ok {
			c := int(code)
			it.ExitCode = &c
		}
	case "edit", "write", "multiedit", "patch", "apply_patch":
		path := ocInputStr(in, "filePath", "file_path", "path")
		it.Kind, it.Text = "fileChange", firstOf(path, p.Tool)
		f := OFile{Path: path, Kind: "update"}
		if name == "write" {
			f.Kind, f.Add = "add", ocLines(ocInputStr(in, "content"))
		} else {
			f.Add, f.Del = ocLines(ocInputStr(in, "newString", "new_string")), ocLines(ocInputStr(in, "oldString", "old_string"))
		}
		if path != "" {
			it.Files = []OFile{f}
		}
	default:
		detail := ocInputStr(in, "filePath", "file_path", "path", "pattern", "query", "url", "description", "prompt")
		if detail == "" && len(in) > 0 {
			b, _ := json.Marshal(in)
			detail = clipString(string(b), 200)
		}
		it.Kind, it.Text = "other", strings.TrimSpace(p.Tool+" "+detail)
	}
	return it
}

func serveOpencodeItems(w http.ResponseWriter, ref watchedRef, after int64) {
	items, runs, err := opencodeItemsFor(ref.ID, ref.Path)
	if errors.Is(err, fs.ErrNotExist) { // a new session has no message files yet
		items, runs, err = nil, nil, nil
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res := &WatchedItems{ID: ref.ID, Agent: ToolOpencode, Items: items, Runs: runs, Cursor: cursorChatCursor(items, runs)}
	if after >= 0 && after == res.Cursor {
		items, runs = nil, nil
	} else if after >= 0 {
		res.Reset = true
	}
	if items == nil {
		items = []*OItem{}
	}
	if runs == nil {
		runs = []*ORun{}
	}
	res.Items, res.Runs = items, runs
	writeJSON(w, res)
}
