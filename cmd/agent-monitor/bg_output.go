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
	"sync"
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

// bgPathMatchesSession checks that p is an allowed tasks/<task>.output path belonging to session or transcriptPath.
func bgPathMatchesSession(p, session, transcriptPath, task string) bool {
	if !bgPathAllowed(p, task) {
		return false
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return false
	}
	resolved := filepath.Join(dir, filepath.Base(p))
	sessUUID := strings.TrimPrefix(session, "claude:")
	tpUUID := ""
	if transcriptPath != "" {
		tpUUID = strings.TrimSuffix(filepath.Base(transcriptPath), ".jsonl")
	}
	wantUID := "claude-" + strconv.Itoa(os.Getuid())
	for _, r := range bgTempRoots() {
		if er, err := filepath.EvalSymlinks(r); err == nil {
			r = er
		}
		rel, err := filepath.Rel(filepath.Clean(r), resolved)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 5 && parts[0] == wantUID && parts[3] == "tasks" && parts[4] == task+".output" {
			if (sessUUID != "" && parts[2] == sessUUID) || (tpUUID != "" && parts[2] == tpUUID) {
				return true
			}
		}
	}
	return false
}

func bgRegularOwned(p string) bool {
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(sys.Uid) == os.Getuid()
}

func bgExpectedSubagentPath(transcriptPath, task string) string {
	if transcriptPath == "" || !reSafeID.MatchString(task) {
		return ""
	}
	return filepath.Join(strings.TrimSuffix(transcriptPath, ".jsonl"), "subagents", "agent-"+task+".jsonl")
}

// bgResolveCandidate validates a task output candidate: regular owned file, or symlink only to the session's subagent JSONL.
func bgResolveCandidate(p, session, transcriptPath, task string, allowSubagent bool) (string, bool) {
	if p == "" || !bgPathMatchesSession(p, session, transcriptPath, task) {
		return "", false
	}
	st, err := os.Lstat(p)
	if err != nil {
		return "", false
	}
	if st.Mode().IsRegular() {
		sys, ok := st.Sys().(*syscall.Stat_t)
		return p, ok && int(sys.Uid) == os.Getuid()
	}
	if !allowSubagent || st.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || !bgRegularOwned(resolved) {
		return "", false
	}
	if expected := bgExpectedSubagentPath(transcriptPath, task); expected != "" && bgRegularOwned(expected) {
		if expDir, err := filepath.EvalSymlinks(filepath.Dir(expected)); err == nil && filepath.Join(expDir, filepath.Base(expected)) == resolved {
			return resolved, true
		}
	}
	return "", false
}

// bgOutputPathFor resolves a validated task output file for session, transcript UUID, metadata, and subagent JSONL fallback.
func bgOutputPathFor(session, transcriptPath, task string, meta bgMeta, allowSubagent bool) string {
	if !reSafeID.MatchString(task) {
		return ""
	}
	var cands []string
	if p := bgOutputPath(session, task); p != "" {
		cands = append(cands, p)
	}
	if transcriptPath != "" {
		if uuid := strings.TrimSuffix(filepath.Base(transcriptPath), ".jsonl"); uuid != "" && uuid != strings.TrimPrefix(session, "claude:") {
			if p := bgOutputPath("claude:"+uuid, task); p != "" {
				cands = append(cands, p)
			}
		}
	}
	if meta.OutputPath != "" && bgPathMatchesSession(meta.OutputPath, session, transcriptPath, task) {
		cands = append(cands, meta.OutputPath)
	}
	for _, c := range cands {
		if resolved, ok := bgResolveCandidate(c, session, transcriptPath, task, allowSubagent); ok {
			return resolved
		}
	}
	if allowSubagent {
		if sub := bgExpectedSubagentPath(transcriptPath, task); sub != "" && bgRegularOwned(sub) {
			return sub
		}
	}
	return ""
}

type bgSubEntry struct {
	dirMod    time.Time
	checkedAt time.Time
	paths     []string
}

var bgSubCache = struct {
	sync.Mutex
	m map[string]bgSubEntry
}{m: map[string]bgSubEntry{}}

var bgSessionDone = struct {
	sync.Mutex
	m map[string]map[string]bgDone
}{m: map[string]map[string]bgDone{}}

func bgSessionDoneRecord(parent string, finished map[string]bgDone) {
	if parent == "" || len(finished) == 0 {
		return
	}
	cut := time.Now().Add(-bgMaxAge).UnixMilli()
	bgSessionDone.Lock()
	defer bgSessionDone.Unlock()
	if len(bgSessionDone.m) > 256 {
		bgSessionDone.m = map[string]map[string]bgDone{}
	}
	cur := bgSessionDone.m[parent]
	if cur == nil {
		cur = map[string]bgDone{}
		bgSessionDone.m[parent] = cur
	}
	for k, d := range cur {
		if d.At < cut {
			delete(cur, k)
		}
	}
	for k, d := range finished {
		if d.At >= cut && d.At >= cur[k].At {
			cur[k] = d
		}
	}
}

func bgSessionDoneLookup(parent, task string) (bgDone, bool) {
	if parent == "" || task == "" {
		return bgDone{}, false
	}
	cut := time.Now().Add(-bgMaxAge).UnixMilli()
	bgSessionDone.Lock()
	defer bgSessionDone.Unlock()
	d, ok := bgSessionDone.m[parent][task]
	if !ok || d.At < cut {
		return bgDone{}, false
	}
	return d, true
}

// bgTranscripts is a session's transcript and its recent subagent transcripts: a subagent's background command is logged there.
func bgTranscripts(path string) []string {
	if path == "" {
		return nil
	}
	dir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	di, err := os.Stat(dir)
	if err != nil || !di.IsDir() {
		return []string{path}
	}
	now := time.Now()
	bgSubCache.Lock()
	if c, ok := bgSubCache.m[path]; ok && c.dirMod.Equal(di.ModTime()) && now.Sub(c.checkedAt) < 2*time.Second {
		out := append([]string(nil), c.paths...)
		bgSubCache.Unlock()
		return out
	}
	bgSubCache.Unlock()

	out := []string{path}
	files, _ := filepath.Glob(filepath.Join(dir, "agent-*.jsonl"))
	type fm struct {
		p string
		t time.Time
	}
	var recent []fm
	cut := now.Add(-bgMaxAge)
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
	bgSubCache.Lock()
	if len(bgSubCache.m) > 256 {
		bgSubCache.m = map[string]bgSubEntry{}
	}
	bgSubCache.m[path] = bgSubEntry{dirMod: di.ModTime(), checkedAt: now, paths: append([]string(nil), out...)}
	bgSubCache.Unlock()
	return out
}

const bgSubagentScanMax = 16

// bgRunsOf lists the open background runs of a session and of its subagents, dropping tasks finished in any sibling transcript.
func bgRunsOf(path string) []BgRun {
	paths := bgTranscripts(path)
	if len(paths) == 0 {
		return nil
	}
	var raw []BgRun
	seen := map[string]bool{}
	for _, p := range paths {
		for _, r := range runningBg(p) {
			if !seen[r.ID] {
				seen[r.ID] = true
				raw = append(raw, r)
			}
		}
	}
	doneMap := map[string]bgDone{}
	bgScan.Lock()
	for _, p := range paths {
		if st := bgScan.m[p]; st != nil {
			for t, d := range st.finished {
				if d.At >= doneMap[t].At {
					doneMap[t] = d
				}
			}
		}
	}
	bgScan.Unlock()
	if len(doneMap) > 0 {
		bgSessionDoneRecord(path, doneMap)
	}
	if len(raw) == 0 {
		return nil
	}
	out := make([]BgRun, 0, len(raw))
	for _, r := range raw {
		if r.Task != "" {
			if _, finished := doneMap[r.Task]; finished {
				continue
			}
			if _, finished := bgSessionDoneLookup(path, r.Task); finished {
				continue
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// bgOutputTail returns the last bytes of a regular, user-owned task output file; subagent JSONL becomes its last replies.
func bgOutputTail(path string, n int64) (string, int64, error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", 0, err
	}
	defer root.Close()
	st, err := root.Lstat(base)
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() {
		return "", 0, os.ErrNotExist
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return "", 0, os.ErrPermission
	}
	f, err := root.OpenFile(base, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(fi, st) {
		return "", 0, os.ErrNotExist
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return "", 0, os.ErrPermission
	}
	// A subagent's JSONL holds lines of 100 KB and more, so its tail must be far longer than a log's.
	head := make([]byte, 1)
	if nr, err := f.ReadAt(head, 0); (err == nil || err == io.EOF) && nr == 1 && head[0] == '{' {
		n = max(n, 4<<20)
	}
	off := max(0, fi.Size()-n)
	b := make([]byte, fi.Size()-off)
	nr, err := f.ReadAt(b, off)
	if err != nil && err != io.EOF {
		return "", 0, err
	}
	txt := bgTailSlice(b[:nr], off)
	if strings.HasPrefix(strings.TrimSpace(txt), "{") {
		txt = strings.ReplaceAll(reANSI.ReplaceAllString(agentReplies(txt), ""), "\x00", "")
	}
	return txt, fi.Size(), nil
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
		tp := transcriptOfSession(sess)
		done, isDone, meta := bgTaskInfo(tp, task)
		p := bgOutputPathFor(sess, tp, task, meta, true)
		txt, size, err := "", int64(0), error(nil)
		if p != "" {
			txt, size, err = bgOutputTail(p, 24<<10)
		}
		var redir bgRedirectResult
		missing := p == "" || os.IsNotExist(err)
		onlyMarker := !missing && size <= 256 && bgOnlyExitMarker(txt)
		if meta.Command != "" && (missing || onlyMarker) {
			doneAt := int64(0)
			if isDone {
				doneAt = done.At
			}
			redir = bgReadRedirects(meta, doneAt, 24<<10)
		}
		if missing {
			if redir.Source != "" {
				out := map[string]any{"text": redir.Text, "size": redir.Size, "source": redir.Source, "redirectedTo": redir.RedirectedTo}
				if isDone {
					out["done"], out["status"], out["summary"] = true, done.Status, done.Summary
				}
				writeJSON(w, out)
				return
			}
			out := map[string]any{"error": "output no longer on disk", "gone": true}
			if len(redir.RedirectedTo) > 0 {
				out["redirectedTo"] = redir.RedirectedTo
			}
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
		if onlyMarker && redir.Source != "" {
			out["text"], out["size"], out["source"] = redir.Text, redir.Size, redir.Source
		}
		if len(redir.RedirectedTo) > 0 {
			out["redirectedTo"] = redir.RedirectedTo
		}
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
		tp := transcriptOfSession(b.Session)
		_, isDone, meta := bgTaskInfo(tp, b.Task)
		if isDone {
			writeJSONStatus(w, http.StatusConflict, map[string]string{"error": "task already finished"})
			return
		}
		p := bgOutputPathFor(b.Session, tp, b.Task, meta, false)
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
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return 0, nil
	}
	if sys, ok := before.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return 0, nil
	}
	out, err := exec.Command("lsof", "-t", path).Output()
	if err != nil && len(out) == 0 {
		return 0, nil
	}
	// Re-verify the path was not swapped for another file or symlink while lsof ran.
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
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
