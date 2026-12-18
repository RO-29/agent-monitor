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
	meta      map[string]bgMeta // task id to command, cwd and output file path
	uses      map[string]bgUse  // tool-use id to what started it, for a launch the tool call did not ask for
	bangCmd   string            // the last ! command label, named by its background notice
	bangFull  string            // the last ! command full text, for redirect inspection
	bangCwd   string            // working directory of the last ! command
}

// bgUse is an Agent or Bash call seen in the transcript; a background launch result may name it later.
type bgUse struct {
	label, tool, command, cwd string
	at                        int64
}

// bgMeta keeps the command, cwd and output path of a task for /api/bg/output.
type bgMeta struct {
	Command    string
	Cwd        string
	OutputPath string
	StartedAt  int64
	At         int64
}

type bgDone struct {
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
	At      int64  `json:"at"`
}

const bgMetaMaxAge = 24 * time.Hour

func isTerminalTaskStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "completed", "failed", "killed", "stopped", "cancelled", "canceled", "error", "timeout", "timed_out":
		return true
	}
	return false
}

func taskTypeTool(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "local_agent", "remote_agent", "agent", "subagent", "in_process_teammate":
		return "Agent"
	default:
		return "Bash"
	}
}

func (st *bgState) setMeta(task string, m bgMeta) {
	if task == "" {
		return
	}
	if st.meta == nil {
		st.meta = map[string]bgMeta{}
	}
	if len(st.meta) >= 512 {
		cut := time.Now().Add(-bgMetaMaxAge).UnixMilli()
		for k, v := range st.meta {
			if v.At < cut {
				delete(st.meta, k)
			}
		}
		if len(st.meta) >= 512 {
			for k := range st.meta {
				if _, active := st.byTask[k]; !active {
					delete(st.meta, k)
				}
			}
		}
	}
	cur := st.meta[task]
	newer := cur.At == 0 || m.At == 0 || m.At >= cur.At
	if m.Command != "" && (newer || cur.Command == "") {
		cur.Command = m.Command
	}
	if m.Cwd != "" && (newer || cur.Cwd == "") {
		cur.Cwd = m.Cwd
	}
	if m.OutputPath != "" && (newer || cur.OutputPath == "") {
		cur.OutputPath = m.OutputPath
	}
	if m.StartedAt > 0 && (cur.StartedAt == 0 || m.StartedAt < cur.StartedAt) {
		cur.StartedAt = m.StartedAt
	}
	if m.At > cur.At {
		cur.At = m.At
	}
	st.meta[task] = cur
}

// bgTaskInfo returns completion state and metadata for task across the session and subagent transcripts in one scan.
func bgTaskInfo(path, task string) (bgDone, bool, bgMeta) {
	if path == "" || task == "" {
		return bgDone{}, false, bgMeta{}
	}
	var done bgDone
	hasDone := false
	var merged bgMeta
	for _, p := range bgTranscripts(path) {
		runningBg(p)
		bgScan.Lock()
		st := bgScan.m[p]
		var d bgDone
		dOK := false
		var m bgMeta
		mOK := false
		if st != nil {
			d, dOK = st.finished[task]
			if st.meta != nil {
				m, mOK = st.meta[task]
			}
		}
		bgScan.Unlock()
		if dOK && (!hasDone || d.At >= done.At) {
			done, hasDone = d, true
		}
		if mOK {
			newer := merged.At == 0 || m.At >= merged.At
			if m.Command != "" && (newer || merged.Command == "") {
				merged.Command = m.Command
			}
			if m.Cwd != "" && (newer || merged.Cwd == "") {
				merged.Cwd = m.Cwd
			}
			if m.OutputPath != "" && (newer || merged.OutputPath == "") {
				merged.OutputPath = m.OutputPath
			}
			if m.StartedAt > 0 && (merged.StartedAt == 0 || m.StartedAt < merged.StartedAt) {
				merged.StartedAt = m.StartedAt
			}
			if m.At > merged.At {
				merged.At = m.At
			}
		}
	}
	if hasDone {
		bgSessionDoneRecord(path, map[string]bgDone{task: done})
	} else if d, ok := bgSessionDoneLookup(path, task); ok {
		done, hasDone = d, true
	}
	return done, hasDone, merged
}

func bgTaskMeta(path, task string) bgMeta {
	_, _, meta := bgTaskInfo(path, task)
	return meta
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
	d, ok, _ := bgTaskInfo(path, task)
	return d, ok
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
	reTaskID         = regexp.MustCompile(`^(?:Command running in background with ID: |Command [^\n]{0,160}?moved to the background \(ID: |Async agent launched[^\n]*\nagentId: )([A-Za-z0-9_-]+)`)
	reReplTask       = regexp.MustCompile(`(?:went on as task|continues as background task) ([A-Za-z0-9_-]+)`)
	reBangBg         = regexp.MustCompile(`moved to the background \(ID: ([A-Za-z0-9_-]+)\)`)
	reBgResultOutput = regexp.MustCompile(`(?:Output is being written to: |writing to )(\S+?\.output)\b`)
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
	if toolUseID == "" {
		return
	}
	delete(st.open, toolUseID)
	for t, u := range st.byTask {
		if u == toolUseID {
			delete(st.byTask, t)
		}
	}
}

func (st *bgState) dropTask(task string) {
	if task == "" {
		return
	}
	if u, ok := st.byTask[task]; ok {
		st.drop(u)
	}
	for id, r := range st.open {
		if r.Task == task {
			st.drop(id)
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

func (st *bgState) remember(id, label, tool, command, cwd string, at int64) {
	if st.uses == nil {
		st.uses = map[string]bgUse{}
	} else if len(st.uses) > 512 {
		cut := time.Now().Add(-bgMaxAge).UnixMilli()
		for k, v := range st.uses {
			if v.at < cut {
				delete(st.uses, k)
			}
		}
		if len(st.uses) > 512 {
			st.uses = map[string]bgUse{}
		}
	}
	st.uses[id] = bgUse{label: label, tool: tool, command: command, cwd: cwd, at: at}
}

// extractRawTextBlocks reads a JSON string or an array of {"type":"text"} blocks, ignoring tool_result blocks.
func extractRawTextBlocks(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	if raw[0] != '[' {
		return ""
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func bgLine(line []byte, st *bgState) {
	start := bytes.Contains(line, []byte(`"run_in_background":true`)) || bytes.Contains(line, []byte(`"run_in_background":"true"`))
	done := bytes.Contains(line, []byte(`<task-notification>`))
	failed := bytes.Contains(line, []byte(`"is_error":true`))
	launched := bytes.Contains(line, []byte(`running in background with ID: `)) || bytes.Contains(line, []byte(`agentId: `)) ||
		bytes.Contains(line, bBgMoved) || bytes.Contains(line, []byte(`went on as task`)) || bytes.Contains(line, bBgWentOn) ||
		bytes.Contains(line, []byte(`"backgroundTaskId"`)) || bytes.Contains(line, []byte(`"async_launched"`)) ||
		bytes.Contains(line, []byte(`"isAsync":true`))
	status := bytes.Contains(line, []byte(`"task_status"`))
	stopped := bytes.Contains(line, []byte(`Successfully stopped task`))
	use := bgUseLine(line)
	bang := bytes.Contains(line, bBgBashIn)
	if !start && !done && !failed && !launched && !status && !stopped && !use && !bang {
		return
	}
	var j struct {
		Type      string          `json:"type"`
		Timestamp string          `json:"timestamp"`
		Cwd       string          `json:"cwd"`
		Content   json.RawMessage `json:"content"`
		Origin    *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
		Attachment *struct {
			Type           string          `json:"type"`
			Prompt         json.RawMessage `json:"prompt"`
			TaskID         string          `json:"taskId"`
			TaskType       string          `json:"taskType"`
			Description    string          `json:"description"`
			Status         string          `json:"status"`
			OutputFilePath string          `json:"outputFilePath"`
			Shell          *struct {
				Command   string `json:"command"`
				Kind      string `json:"kind"`
				ToolUseID string `json:"toolUseId"`
			} `json:"shell"`
		} `json:"attachment"`
		ToolUseResult json.RawMessage `json:"toolUseResult"`
		Message       struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &j) != nil || apiRequestLine(j.Type) {
		return
	}
	ts := time.Now().UnixMilli()
	parsedAt, tsErr := time.Parse(time.RFC3339Nano, j.Timestamp)
	if tsErr == nil {
		ts = parsedAt.UnixMilli()
	}
	if j.Type == "attachment" && j.Attachment != nil && j.Attachment.Type == "task_status" && j.Attachment.TaskID != "" {
		a := j.Attachment
		task := strings.TrimSpace(a.TaskID)
		cmd, tid := "", ""
		if a.Shell != nil {
			cmd, tid = a.Shell.Command, a.Shell.ToolUseID
		}
		stName := strings.ToLower(strings.TrimSpace(a.Status))
		if stName == "running" {
			if _, finished := st.finished[task]; finished {
				return
			}
			st.setMeta(task, bgMeta{Command: cmd, Cwd: j.Cwd, OutputPath: a.OutputFilePath, StartedAt: ts, At: ts})
			id := firstOf(st.byTask[task], tid, task)
			if run, ok := st.open[id]; ok {
				if run.Task == "" {
					run.Task = task
				}
				if run.Label == "" {
					run.Label = firstOf(a.Description, firstNonEmptyLine(cmd))
				}
				st.open[id] = run
				st.byTask[task] = id
			} else if _, known := st.byTask[task]; !known {
				tool := taskTypeTool(a.TaskType)
				st.open[id] = BgRun{ID: id, Label: firstOf(a.Description, firstNonEmptyLine(cmd)), Tool: tool, StartedAt: ts, Task: task}
				st.byTask[task] = id
			}
		} else if isTerminalTaskStatus(stName) {
			if _, already := st.finished[task]; !already {
				st.setMeta(task, bgMeta{Command: cmd, Cwd: j.Cwd, OutputPath: a.OutputFilePath, At: ts})
				st.finish(task, stName, a.Description, ts)
			}
			st.dropTask(task)
			st.drop(tid)
		}
		return
	}
	if done {
		txt := ""
		isUser := false
		switch {
		case j.Type == "queue-operation":
			txt = extractRawTextBlocks(j.Content)
		case j.Type == "attachment" && j.Attachment != nil && j.Attachment.Type == "queued_command":
			txt = extractRawTextBlocks(j.Attachment.Prompt)
		case (j.Type == "user" || j.Type == "") && j.Message.Role == "user":
			isUser = true
			txt = extractRawTextBlocks(j.Message.Content)
		}
		trimmed := strings.TrimSpace(txt)
		trustedOrigin := !isUser || (j.Origin != nil && j.Origin.Kind == "task-notification") || strings.HasPrefix(trimmed, "<task-notification>")
		if trustedOrigin && strings.Contains(txt, "<task-notification>") && strings.Contains(txt, "</task-notification>") {
			fresh := tsErr == nil && time.Since(parsedAt) < 5*time.Minute
			for _, part := range strings.Split(txt, "<task-notification>")[1:] {
				body, _, hasClose := strings.Cut(part, "</task-notification>")
				if !hasClose || noticeInterim(body) {
					continue
				}
				task, id := "", ""
				if t := reNoticeTask.FindStringSubmatch(body); t != nil {
					task = t[1]
				}
				if m := reToolUseID.FindStringSubmatch(body); m != nil {
					id = m[1]
				}
				if u, ok := st.byTask[task]; ok && task != "" {
					id = u // a repeat notice names the task only, and a ! command's notice names a made-up tool-use id
				}
				if outFile := strings.TrimSpace(extractTagValue(body, "output-file")); task != "" && outFile != "" {
					st.setMeta(task, bgMeta{OutputPath: outFile, At: ts})
				}
				sMatch := reTaskStatus.FindStringSubmatch(body)
				if (id == "" && task == "") || sMatch == nil {
					continue
				}
				statusText := strings.TrimSpace(sMatch[1])
				if !isTerminalTaskStatus(statusText) {
					continue
				}
				run, ok := st.open[id]
				e := bgEnd{Run: run, Status: statusText}
				if s := reTaskSummary.FindStringSubmatch(body); s != nil {
					e.Summary = strings.TrimSpace(s[1])
				}
				if task == "" {
					task = run.Task
				}
				if task == "" {
					task = st.taskOf(id)
				}
				st.finish(task, e.Status, e.Summary, ts)
				if ok && fresh && ts-run.StartedAt >= bgNoticeMin.Milliseconds() {
					st.ended = append(st.ended, e)
				}
				st.drop(id)
				st.dropTask(task)
			}
			if !isUser || (len(j.Message.Content) > 0 && j.Message.Content[0] != '[') {
				return
			}
		}
	}
	var str string
	if json.Unmarshal(j.Message.Content, &str) == nil {
		st.bangLine(str, j.Cwd, ts)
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
		var tur struct {
			BackgroundTaskID     string `json:"backgroundTaskId"`
			BackgroundOutputPath string `json:"backgroundOutputPath"`
			IsAsync              bool   `json:"isAsync"`
			Status               string `json:"status"`
			AgentID              string `json:"agentId"`
			Description          string `json:"description"`
			OutputFile           string `json:"outputFile"`
		}
		hasTUR := len(j.ToolUseResult) > 0 && j.ToolUseResult[0] == '{' && json.Unmarshal(j.ToolUseResult, &tur) == nil
		resCount := 0
		for _, b := range blocks {
			if b.Type == "tool_result" {
				resCount++
			}
		}
		useTUR := hasTUR && resCount == 1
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
			_, isOpen := st.open[b.ToolUseID]
			turTask, turOut, turDesc, turAsync := "", "", "", false
			if useTUR {
				turAsync = tur.IsAsync || tur.Status == "async_launched"
				if tur.BackgroundTaskID != "" {
					turTask = tur.BackgroundTaskID
				} else if turAsync && tur.AgentID != "" {
					turTask = tur.AgentID
				}
				turOut = firstOf(tur.BackgroundOutputPath, tur.OutputFile)
				turDesc = tur.Description
			}
			if isOpen || seen || turTask != "" {
				txtTask := ""
				if m := reTaskID.FindStringSubmatch(txt); m != nil {
					txtTask = m[1]
				} else if m := reReplTask.FindStringSubmatch(txt); m != nil && u.tool == "REPL" {
					txtTask = m[1]
				}
				task := txtTask
				if task == "" {
					task = turTask
				}
				if task == "" {
					continue
				}
				if txtTask != "" && turTask != "" && txtTask != turTask {
					turOut, turDesc, turAsync = "", "", false
				}
				outPath := ""
				if m := reBgResultOutput.FindStringSubmatch(txt); m != nil {
					outPath = m[1]
				}
				if outPath == "" {
					outPath = turOut
				}
				run, ok := st.open[b.ToolUseID]
				if !ok { // the call did not ask for a background run: Claude Code moved it, or the agent is async by default
					tool := u.tool
					if tool == "" {
						if turAsync {
							tool = "Agent"
						} else {
							tool = "Bash"
						}
					}
					at := u.at
					if at == 0 {
						at = ts
					}
					run = BgRun{ID: b.ToolUseID, Label: firstOf(u.label, turDesc), Tool: tool, StartedAt: at}
				} else if run.Label == "" && turDesc != "" {
					run.Label = turDesc
				}
				st.byTask[task] = b.ToolUseID
				run.Task = task
				st.open[b.ToolUseID] = run
				st.setMeta(task, bgMeta{Command: u.command, Cwd: firstOf(u.cwd, j.Cwd), OutputPath: outPath, StartedAt: run.StartedAt, At: ts})
				continue
			}
			var stop struct {
				Message string `json:"message"`
				TaskID  string `json:"task_id"`
			}
			if strings.HasPrefix(txt, `{"message":"Successfully stopped task`) && json.Unmarshal([]byte(txt), &stop) == nil {
				st.dropTask(stop.TaskID)
				st.finish(stop.TaskID, "killed", "", ts)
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
		cmd, _ := b.Input["command"].(string)
		label, _ := b.Input["description"].(string)
		if label == "" {
			label = firstNonEmptyLine(cmd)
		}
		isBg := b.Input["run_in_background"] == true || b.Input["run_in_background"] == "true"
		if isBg {
			st.open[b.ID] = BgRun{ID: b.ID, Label: label, Tool: b.Name, StartedAt: ts}
			st.remember(b.ID, label, b.Name, cmd, j.Cwd, ts)
		} else if b.Name == "Agent" || b.Name == "Task" || b.Name == "Bash" || b.Name == "REPL" {
			st.remember(b.ID, label, b.Name, cmd, j.Cwd, ts)
		}
	}
}

// bangLine follows a ! command typed in the session: when it is moved to the background, its task joins the open runs.
func (st *bgState) bangLine(text, cwd string, ts int64) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "<bash-input>") {
		full := html.UnescapeString(extractTagValue(t, "bash-input"))
		st.bangFull = full
		st.bangCmd = firstNonEmptyLine(full)
		st.bangCwd = cwd
		return
	}
	if !strings.Contains(t, "<bash-stdout>") {
		return
	}
	cmd, full, bcwd := st.bangCmd, st.bangFull, st.bangCwd
	st.bangCmd, st.bangFull, st.bangCwd = "", "", ""
	unesc := html.UnescapeString(t)
	m := reBangBg.FindStringSubmatch(unesc)
	if m == nil {
		return
	}
	outPath := ""
	if om := reBgResultOutput.FindStringSubmatch(unesc); om != nil {
		outPath = om[1]
	}
	st.open[m[1]] = BgRun{ID: m[1], Label: firstOf(cmd, "! command"), Tool: "Bash", StartedAt: ts, Task: m[1]}
	st.byTask[m[1]] = m[1]
	st.setMeta(m[1], bgMeta{Command: full, Cwd: firstOf(bcwd, cwd), OutputPath: outPath, StartedAt: ts, At: ts})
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
