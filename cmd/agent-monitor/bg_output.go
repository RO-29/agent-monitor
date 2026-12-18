package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var reSafeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// bgOutputPath finds tasks/<task>.output for a Claude session; both ids are checked so no path can escape.
// It looks under every temp root Claude Code can print (/tmp and /private/tmp are the same place on macOS).
func bgOutputPath(session, task string) string {
	uuid := strings.TrimPrefix(session, "claude:")
	if !reSafeID.MatchString(uuid) || !reSafeID.MatchString(task) {
		return ""
	}
	pats := []string{filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(taskOutputGlob())))), "*", uuid, "tasks", task+".output")}
	for _, r := range bgTempRoots() {
		pats = append(pats, filepath.Join(r, "claude-"+strconv.Itoa(os.Getuid()), "*", uuid, "tasks", task+".output"))
	}
	for _, pat := range pats {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return m[0]
		}
	}
	return ""
}

// bgTranscripts is a session's transcript and its recent subagent transcripts: a subagent's background command is logged there.
func bgTranscripts(path string) []string {
	if path == "" {
		return nil
	}
	out := []string{path}
	dir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	files, _ := filepath.Glob(filepath.Join(dir, "agent-*.jsonl"))
	type fm struct {
		p string
		t time.Time
	}
	var recent []fm
	cut := time.Now().Add(-bgMaxAge)
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(cut) {
			recent = append(recent, fm{f, fi.ModTime()})
		}
	}
	sort.Slice(recent, func(i, j int) bool { return recent[i].t.After(recent[j].t) })
	for i, f := range recent {
		if i >= bgSubagentScanMax {
			break
		}
		out = append(out, f.p)
	}
	return out
}

const bgSubagentScanMax = 16

// bgRunsOf lists the open background runs of a session and of its subagents.
func bgRunsOf(path string) []BgRun {
	var out []BgRun
	seen := map[string]bool{}
	for _, p := range bgTranscripts(path) {
		for _, r := range runningBg(p) {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// bgOutputTail returns the last bytes of a task's output; a subagent's JSONL becomes its last replies.
func bgOutputTail(path string, n int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	// A subagent's JSONL holds lines of 100 KB and more, so its tail must be far longer than a log's.
	head := make([]byte, 1)
	if _, err := f.ReadAt(head, 0); err == nil && head[0] == '{' {
		n = max(n, 4<<20)
	}
	off := max(0, fi.Size()-n)
	b := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
		return "", 0, err
	}
	txt := string(b)
	if off > 0 {
		if i := strings.IndexByte(txt, '\n'); i >= 0 {
			txt = txt[i+1:]
		}
	}
	if strings.HasPrefix(strings.TrimSpace(txt), "{") {
		txt = agentReplies(txt)
	}
	return reANSI.ReplaceAllString(txt, ""), fi.Size(), nil
}

func agentReplies(jsonl string) string {
	var out []string
	for _, ln := range strings.Split(jsonl, "\n") {
		var j struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(ln), &j) != nil || apiRequestLine(j.Type) || j.Message.Role != "assistant" {
			continue
		}
		var blocks []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if json.Unmarshal(j.Message.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					out = append(out, t)
				}
			case "tool_use":
				d, _ := b.Input["description"].(string)
				if d == "" {
					d, _ = b.Input["command"].(string)
				}
				out = append(out, "→ "+b.Name+" "+clipString(d, 160))
				// A hand-back or a message to the parent carries the agent's report: show it whole.
				if m, _ := b.Input["message"].(string); strings.TrimSpace(m) != "" && (strings.Contains(b.Name, "Handback") || b.Name == "SendMessage") {
					out = append(out, strings.TrimSpace(m))
				}
			}
		}
	}
	if len(out) > 40 {
		out = out[len(out)-40:]
	}
	return strings.Join(out, "\n")
}

func registerBgOutputRoute(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bg/output", func(w http.ResponseWriter, r *http.Request) {
		sess, task := r.URL.Query().Get("session"), r.URL.Query().Get("task")
		done, isDone := bgTaskDone(transcriptOfSession(sess), task)
		p := bgOutputPath(sess, task)
		txt, size, err := "", int64(0), error(nil)
		if p != "" {
			txt, size, err = bgOutputTail(p, 24<<10)
		}
		if p == "" || os.IsNotExist(err) {
			out := map[string]any{"error": "output no longer on disk", "gone": true}
			if isDone {
				out["done"], out["status"], out["summary"] = true, done.Status, done.Summary
			}
			writeJSONStatus(w, http.StatusNotFound, out)
			return
		}
		if err != nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]any{"text": txt, "size": size}
		if isDone {
			out["done"], out["status"], out["summary"] = true, done.Status, done.Summary
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/bg/running", func(w http.ResponseWriter, r *http.Request) {
		type item struct {
			Session string  `json:"session"`
			Title   string  `json:"title"`
			Cwd     string  `json:"cwd"`
			Runs    []BgRun `json:"runs"`
		}
		out := []item{}
		for _, s := range store.All() {
			if s.Tool != ToolClaude || s.State == StateCompleted || s.State == StateAbandoned || s.TranscriptPath == "" {
				continue
			}
			if runs := bgRunsOf(s.TranscriptPath); len(runs) > 0 {
				out = append(out, item{Session: s.ID, Title: s.Title, Cwd: s.Cwd, Runs: runs})
			}
		}
		writeJSON(w, map[string]any{"running": out})
	})
	mux.HandleFunc("POST /api/bg/stop", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Session, Task string }
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b) != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "send {session, task}"})
			return
		}
		p := bgOutputPath(b.Session, b.Task)
		if p == "" {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "no output file for this task"})
			return
		}
		n, _ := bgStop(p)
		if n == 0 {
			writeJSONStatus(w, http.StatusConflict, map[string]string{"error": "no running command holds this task; a background agent can only be stopped from its terminal"})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "stopped": n})
	})
}

// bgStop ends a background command: each process that holds its output file, by its own process group when it leads one.
// Claude Code never holds the file; names that look like an agent are skipped all the same, so a stop can never end the agent.
func bgStop(path string) (int, error) {
	out, err := exec.Command("lsof", "-t", path).Output()
	if err != nil && len(out) == 0 {
		return 0, nil
	}
	self := syscall.Getpgrp()
	n := 0
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		comm, _ := exec.Command("ps", "-o", "comm=", "-p", f).Output()
		name := strings.ToLower(filepath.Base(strings.TrimSpace(string(comm))))
		if name == "" || strings.Contains(name, "claude") || strings.Contains(name, "node") || strings.Contains(name, "codex") || strings.Contains(name, "agent-monitor") {
			continue
		}
		pg, err := syscall.Getpgid(pid)
		if err == nil && pg == pid && pg != self {
			err = syscall.Kill(-pg, syscall.SIGTERM)
		} else {
			err = syscall.Kill(pid, syscall.SIGTERM)
		}
		if err == nil {
			n++
		}
	}
	return n, nil
}

// directTranscriptOfSession finds a session's transcript path without touching searchCache.
func directTranscriptOfSession(id string) string {
	if id == "" || store == nil {
		return ""
	}
	for _, s := range store.All() {
		if s.TranscriptPath != "" && (s.ID == id || s.SessionID == id || strings.TrimSuffix(filepath.Base(s.TranscriptPath), ".jsonl") == strings.TrimPrefix(id, "claude:")) {
			return s.TranscriptPath
		}
	}
	if ref := resolveWatched(id); ref.Resolved && ref.Path != "" {
		return ref.Path
	}
	return ""
}

// transcriptOfSession finds a session or thread's transcript path by id, filename, watched resolver, or thread members.
func transcriptOfSession(id string) string {
	if p := directTranscriptOfSession(id); p != "" {
		return p
	}
	if id == "" || store == nil {
		return ""
	}
	if members := threadMembers(id); len(members) > 0 {
		var best *Session
		for _, mid := range members {
			if ms := store.Get(mid); ms != nil && ms.TranscriptPath != "" {
				if best == nil || ms.LastActivityAt > best.LastActivityAt {
					best = ms
				}
			}
		}
		if best != nil {
			return best.TranscriptPath
		}
	}
	return ""
}
