package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// BgRun is a background command or agent that started and has not sent its finish notice yet.
type BgRun struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Tool      string `json:"tool"`
	StartedAt int64  `json:"startedAt"`
	Task      string `json:"task,omitempty"` // Claude Code task id; its output file is tasks/<task>.output
}

type bgState struct {
	off       int64
	open      map[string]BgRun
	byTask    map[string]string // task id (b…/agent id) to tool-use id; TaskStop writes no finish notice
	skipFirst bool              // a tail scan starts mid-line
	ended     []bgEnd           // finished since the last takeBgEnded; old notices on a first scan never count
	finished  map[string]bgDone // task id to how it ended, so an output view can stop polling
	uses      map[string]bgUse  // tool-use id to what started it, for a launch the tool call did not ask for
	bangCmd   string            // the last ! command line, named by its background notice
}

// bgUse is an Agent or Bash call seen in the transcript; a background launch result may name it later.
type bgUse struct {
	label, tool string
	at          int64
}

type bgDone struct {
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
	At      int64  `json:"at"`
}

// finish records how a task ended; the record lives as long as the task could still show.
func (st *bgState) finish(task, status, summary string, at int64) {
	if task == "" {
		return
	}
	if st.finished == nil {
		st.finished = map[string]bgDone{}
	}
	cut := time.Now().Add(-bgMaxAge).UnixMilli()
	for k, d := range st.finished {
		if d.At < cut {
			delete(st.finished, k)
		}
	}
	st.finished[task] = bgDone{Status: status, Summary: summary, At: at}
}

// bgTaskDone reports how a task ended, or false while it runs or when the transcript does not say.
func bgTaskDone(path, task string) (bgDone, bool) {
	for _, p := range bgTranscripts(path) {
		runningBg(p)
		bgScan.Lock()
		st := bgScan.m[p]
		var d bgDone
		ok := false
		if st != nil {
			d, ok = st.finished[task]
		}
		bgScan.Unlock()
		if ok {
			return d, true
		}
	}
	return bgDone{}, false
}

type bgEnd struct {
	Run     BgRun
	Status  string // completed, failed, killed
	Summary string
}

// bgNoticeMin: shorter tasks end too often to be worth a notice.
const bgNoticeMin = time.Minute

var (
	reTaskStatus  = regexp.MustCompile(`<status>([^<]+)</status>`)
	reTaskSummary = regexp.MustCompile(`<summary>([^<]*)</summary>`)
	reNoticeTask  = regexp.MustCompile(`<task-id>([A-Za-z0-9_-]+)</task-id>`)
)

// takeBgEnded hands over the long tasks that ended since the last call.
func takeBgEnded(path string) []bgEnd {
	bgScan.Lock()
	defer bgScan.Unlock()
	st := bgScan.m[path]
	if st == nil {
		return nil
	}
	out := st.ended
	st.ended = nil
	return out
}

var bgScan = struct {
	sync.Mutex
	m map[string]*bgState
}{m: map[string]*bgState{}}

const (
	bgTailBytes = 8 << 20 // a first scan reads at most the last 8 MB
	bgMaxAge    = 6 * time.Hour
)

var (
	reToolUseID = regexp.MustCompile(`<tool-use-id>([^<]+)</tool-use-id>`)
	// Wordings seen in real transcripts: run_in_background, a command moved to the background after a timeout or by a message, an async agent.
	reTaskID   = regexp.MustCompile(`^(?:Command running in background with ID: |Command [^\n]{0,160}?moved to the background \(ID: |Async agent launched[^\n]*\nagentId: )([A-Za-z0-9_-]+)`)
	reReplTask = regexp.MustCompile(`(?:went on as task|continues as background task) ([A-Za-z0-9_-]+)`)
	reBangBg   = regexp.MustCompile(`moved to the background \(ID: ([A-Za-z0-9_-]+)\)`)
)

func (st *bgState) taskOf(toolUseID string) string {
	for t, u := range st.byTask {
		if u == toolUseID {
			return t
		}
	}
	return ""
}

func (st *bgState) drop(toolUseID string) {
	delete(st.open, toolUseID)
	for t, u := range st.byTask {
		if u == toolUseID {
			delete(st.byTask, t)
		}
	}
}

// runningBg reads only the bytes added since the last call, so a poll costs one stat.
func runningBg(path string) []BgRun {
	if path == "" {
		return nil
	}
	bgScan.Lock()
	defer bgScan.Unlock()
	st := bgScan.m[path]
	fi, err := os.Stat(path)
	if err != nil {
		delete(bgScan.m, path)
		return nil
	}
	if st == nil || fi.Size() < st.off {
		off := max(0, fi.Size()-bgTailBytes)
		st = &bgState{off: off, open: map[string]BgRun{}, byTask: map[string]string{}, skipFirst: off > 0}
		bgScan.m[path] = st
	}
	if fi.Size() > st.off {
		bgRead(path, st)
	}
	cut := time.Now().Add(-bgMaxAge).UnixMilli()
	out := make([]BgRun, 0, len(st.open))
	for id, b := range st.open {
		if b.StartedAt < cut {
			st.drop(id)
			continue
		}
		out = append(out, b)
	}
	// Tasks started in one message share a time; the id breaks the tie, because map order is random.
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func bgRead(path string, st *bgState) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(st.off, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 256<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return // a partial last line waits for the next call
		}
		st.off += int64(len(line))
		if st.skipFirst {
			st.skipFirst = false
			continue
		}
		bgLine(line, st)
	}
}

var (
	bToolUse  = []byte(`"type":"tool_use"`)
	bBgNames  = [][]byte{[]byte(`"name":"Agent"`), []byte(`"name":"Task"`), []byte(`"name":"Bash"`), []byte(`"name":"REPL"`)}
	bBgMoved  = []byte(`moved to the background`)
	bBgWentOn = []byte(`as background task`)
	bBgBashIn = []byte(`bash-input`)
)

func bgUseLine(line []byte) bool {
	if !bytes.Contains(line, bToolUse) {
		return false
	}
	for _, n := range bBgNames {
		if bytes.Contains(line, n) {
			return true
		}
	}
	return false
}

func (st *bgState) remember(id, label, tool string, at int64) {
	if st.uses == nil || len(st.uses) > 512 {
		st.uses = map[string]bgUse{}
	}
	st.uses[id] = bgUse{label: label, tool: tool, at: at}
}

func bgLine(line []byte, st *bgState) {
	start := bytes.Contains(line, []byte(`"run_in_background":true`))
	done := bytes.Contains(line, []byte(`<task-notification>`))
	failed := bytes.Contains(line, []byte(`"is_error":true`))
	launched := bytes.Contains(line, []byte(`running in background with ID: `)) || bytes.Contains(line, []byte(`agentId: `)) ||
		bytes.Contains(line, bBgMoved) || bytes.Contains(line, []byte(`went on as task`)) || bytes.Contains(line, bBgWentOn)
	stopped := bytes.Contains(line, []byte(`Successfully stopped task`))
	use := bgUseLine(line)
	bang := bytes.Contains(line, bBgBashIn)
	if !start && !done && !failed && !launched && !stopped && !use && !bang {
		return
	}
	var j struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Content   string `json:"content"`
		Message   struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &j) != nil || apiRequestLine(j.Type) {
		return
	}
	ts := time.Now().UnixMilli()
	if t, err := time.Parse(time.RFC3339Nano, j.Timestamp); err == nil {
		ts = t.UnixMilli()
	}
	if done {
		txt := j.Content
		if txt == "" {
			_ = json.Unmarshal(j.Message.Content, &txt)
		}
		if strings.Contains(txt, "<task-notification>") {
			at, err := time.Parse(time.RFC3339Nano, j.Timestamp)
			fresh := err == nil && time.Since(at) < 5*time.Minute
			for _, part := range strings.Split(txt, "<task-notification>")[1:] {
				task, id := "", ""
				if t := reNoticeTask.FindStringSubmatch(part); t != nil {
					task = t[1]
				}
				if m := reToolUseID.FindStringSubmatch(part); m != nil {
					id = m[1]
				}
				if u, ok := st.byTask[task]; ok && task != "" {
					id = u // a repeat notice names the task only, and a ! command's notice names a made-up tool-use id
				}
				if (id == "" && task == "") || noticeInterim(part) {
					continue
				}
				run, ok := st.open[id]
				e := bgEnd{Run: run, Status: "completed"}
				if s := reTaskStatus.FindStringSubmatch(part); s != nil {
					e.Status = strings.TrimSpace(s[1])
				}
				if s := reTaskSummary.FindStringSubmatch(part); s != nil {
					e.Summary = strings.TrimSpace(s[1])
				}
				if task == "" {
					task = run.Task
				}
				if task == "" {
					task = st.taskOf(id)
				}
				st.finish(task, e.Status, e.Summary, at.UnixMilli())
				if ok && fresh && at.UnixMilli()-run.StartedAt >= bgNoticeMin.Milliseconds() {
					st.ended = append(st.ended, e)
				}
				st.drop(id)
			}
			return
		}
	}
	var str string
	if json.Unmarshal(j.Message.Content, &str) == nil {
		st.bangLine(str, ts)
		return
	}
	var blocks []struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     map[string]any  `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		IsError   bool            `json:"is_error"`
		Content   json.RawMessage `json:"content"`
	}
	if json.Unmarshal(j.Message.Content, &blocks) != nil {
		return
	}
	if j.Message.Role == "user" {
		for _, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			if b.IsError { // a refused or failed start never sends a finish notice
				st.drop(b.ToolUseID)
				continue
			}
			txt := strings.TrimSpace(resultText(b.Content))
			u, seen := st.uses[b.ToolUseID]
			if _, ok := st.open[b.ToolUseID]; ok || seen {
				task := ""
				if m := reTaskID.FindStringSubmatch(txt); m != nil {
					task = m[1]
				} else if m := reReplTask.FindStringSubmatch(txt); m != nil && u.tool == "REPL" {
					task = m[1]
				}
				if task == "" {
					continue
				}
				run, ok := st.open[b.ToolUseID]
				if !ok { // the call did not ask for a background run: Claude Code moved it, or the agent is async by default
					run = BgRun{ID: b.ToolUseID, Label: u.label, Tool: u.tool, StartedAt: u.at}
				}
				st.byTask[task] = b.ToolUseID
				run.Task = task
				st.open[b.ToolUseID] = run
				continue
			}
			var stop struct {
				Message string `json:"message"`
				TaskID  string `json:"task_id"`
			}
			if strings.HasPrefix(txt, `{"message":"Successfully stopped task`) && json.Unmarshal([]byte(txt), &stop) == nil {
				if u, ok := st.byTask[stop.TaskID]; ok {
					st.drop(u)
				}
				st.finish(stop.TaskID, "killed", "", time.Now().UnixMilli())
			}
		}
		return
	}
	if j.Message.Role != "assistant" {
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		label, _ := b.Input["description"].(string)
		if label == "" {
			c, _ := b.Input["command"].(string)
			label = firstNonEmptyLine(c)
		}
		if b.Input["run_in_background"] == true {
			st.open[b.ID] = BgRun{ID: b.ID, Label: label, Tool: b.Name, StartedAt: ts}
		} else if b.Name == "Agent" || b.Name == "Task" || b.Name == "Bash" || b.Name == "REPL" {
			st.remember(b.ID, label, b.Name, ts)
		}
	}
}

// bangLine follows a ! command typed in the session: when it is moved to the background, its task joins the open runs.
func (st *bgState) bangLine(text string, ts int64) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "<bash-input>") {
		st.bangCmd = firstNonEmptyLine(html.UnescapeString(extractTagValue(t, "bash-input")))
		return
	}
	if !strings.Contains(t, "<bash-stdout>") {
		return
	}
	cmd := st.bangCmd
	st.bangCmd = ""
	m := reBangBg.FindStringSubmatch(html.UnescapeString(t))
	if m == nil {
		return
	}
	st.open[m[1]] = BgRun{ID: m[1], Label: firstOf(cmd, "! command"), Tool: "Bash", StartedAt: ts, Task: m[1]}
	st.byTask[m[1]] = m[1]
}

// apiRequestLine: Claude Code 2.1.332+ logs each API request with the whole history in it; replaying it would reopen old work.
func apiRequestLine(kind string) bool { return strings.HasPrefix(kind, "api-request") }

// notifyBgEnd tells the person that a long background task ended; a failure counts as an error notice.
func notifyBgEnd(s *Session, e bgEnd) {
	if notifier == nil {
		return
	}
	name := s.Title
	if name == "" {
		name = filepath.Base(s.Cwd)
	}
	label := firstOf(e.Run.Label, e.Run.Tool)
	kind, verb := "finished", "finished"
	if e.Status != "completed" {
		kind, verb = "error", e.Status
	}
	took := time.Duration(time.Now().UnixMilli()-e.Run.StartedAt) * time.Millisecond
	link := ""
	if e.Run.Task != "" {
		thread := firstOf(cachedThreadOf()[s.ID], s.ID)
		link = "/w/" + url.PathEscape(thread) + "?bgtask=" + url.QueryEscape(e.Run.Task) + "&bgsession=" + url.QueryEscape(s.ID)
	}
	notifier.Emit(notifyEvent{Kind: kind, ThreadID: s.ID, URL: link, Title: name + ": " + label + " " + verb, Body: clipString(firstOf(e.Summary, "after "+took.Round(time.Second).String()), 300)})
}
