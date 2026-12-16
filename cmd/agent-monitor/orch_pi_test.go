package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// piArgsLog holds the pi arguments of each process the manager started in this test.
var piArgsLog []string

// TestOrchFakePiProcess is not a test: it is the fake `pi --mode rpc`, built from the documented shapes.
func TestOrchFakePiProcess(t *testing.T) {
	if os.Getenv("ORCH_FAKE_PI") != "1" {
		t.Skip("helper process")
	}
	runFakePi()
	os.Exit(0)
}

func runFakePi() {
	out := json.NewEncoder(os.Stdout)
	log, _ := os.OpenFile(os.Getenv("ORCH_FAKE_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	emit := func(v map[string]any) { _ = out.Encode(v) }
	delta := func(s string) {
		emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "contentIndex": 0, "delta": s}})
	}
	end := func(stop string) {
		emit(map[string]any{"type": "agent_end", "messages": []any{
			map[string]any{"role": "user", "content": "x"},
			map[string]any{"role": "assistant", "stopReason": stop, "usage": map[string]any{"input": 10, "output": 5, "cacheRead": 2, "cacheWrite": 0, "cost": map[string]any{"total": 0.5}}},
		}})
		if os.Getenv("FAKE_PI_SETTLE") == "1" {
			emit(map[string]any{"type": "agent_settled", "aborted": stop == "aborted"})
		}
	}
	text := func(s string) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		log.WriteString("in " + sc.Text() + "\n")
		var c struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(sc.Bytes(), &c)
		switch c.Type {
		case "get_state":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "get_state", "success": true, "data": map[string]any{
				"sessionFile": filepath.Join(os.Getenv("ORCH_FAKE_DIR"), "s1.jsonl"), "sessionId": "s1", "isStreaming": false,
				"model": map[string]any{"id": "m1", "provider": "p1"}}})
		case "abort":
			emit(map[string]any{"type": "response", "command": "abort", "success": true})
			if os.Getenv("FAKE_PI_DEAF") != "1" {
				end("aborted")
			}
		case "steer":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "steer", "success": true})
		case "follow_up":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "follow_up", "success": true})
		case "prompt":
			if c.Message == "reject" {
				emit(map[string]any{"type": "response", "id": c.ID, "command": "prompt", "success": false, "error": "no model"})
				continue
			}
			emit(map[string]any{"type": "response", "id": c.ID, "command": "prompt", "success": true})
			emit(map[string]any{"type": "agent_start"})
			emit(map[string]any{"type": "extension_ui_request", "id": "ui1", "method": "confirm", "title": "ok?"})
			delta("Hel")
			delta("lo")
			switch c.Message {
			case "hang":
				continue
			case "crash":
				os.Stderr.WriteString("pi crashed\n")
				os.Exit(3)
			}
			ls := map[string]any{"command": "ls -la"}
			emit(map[string]any{"type": "tool_execution_start", "toolCallId": "c1", "toolName": "bash", "args": ls})
			emit(map[string]any{"type": "tool_execution_update", "toolCallId": "c1", "toolName": "bash", "args": ls, "partialResult": text("a.txt")})
			emit(map[string]any{"type": "tool_execution_end", "toolCallId": "c1", "toolName": "bash", "isError": false, "result": text("a.txt\nb.txt")})
			edit := map[string]any{"path": "/w/a.txt", "edits": []any{map[string]any{"oldText": "one", "newText": "one\ntwo"}}}
			emit(map[string]any{"type": "tool_execution_start", "toolCallId": "c2", "toolName": "edit", "args": edit})
			emit(map[string]any{"type": "tool_execution_end", "toolCallId": "c2", "toolName": "edit", "isError": false, "result": text("ok")})
			bad := map[string]any{"command": "false"}
			emit(map[string]any{"type": "tool_execution_start", "toolCallId": "c3", "toolName": "bash", "args": bad})
			emit(map[string]any{"type": "tool_execution_end", "toolCallId": "c3", "toolName": "bash", "isError": true, "result": text("Command exited with code 1")})
			delta(" done")
			end("stop")
		}
	}
}

func (e *orchEnv) piSetup(m *OrchManager, extraEnv ...string) {
	e.t.Helper()
	piArgsLog = nil
	reg := []acpAgent{{ID: "pi", Name: "Fake Pi", Command: os.Args[0], Args: []string{"--mode", "rpc"}}}
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(filepath.Join(e.dir, "acp-agents.json"), b, 0o644); err != nil {
		e.t.Fatal(err)
	}
	m.acpCommand = func(a acpAgent, th *OThread) (*exec.Cmd, error) {
		cmd := exec.Command(a.Command, "-test.run=^TestOrchFakePiProcess$")
		cmd.Env = append(os.Environ(), append([]string{"ORCH_FAKE_PI=1", "ORCH_FAKE_LOG=" + e.log, "ORCH_FAKE_DIR=" + e.dir}, extraEnv...)...)
		piArgsLog = append(piArgsLog, strings.Join(a.Args, " "))
		return cmd, nil
	}
	m.acpCancelGrace = 300 * time.Millisecond
	m.agents.version = func(string) string { return "0.73.1" }
	m.agents.listModels = func(string, string) []any { return nil }
}

func (e *orchEnv) createPi(prompt string) *OThread {
	e.t.Helper()
	th, err := e.m.CreateThread(orchCreate{Agent: "pi", Cwd: e.cwd, Prompt: prompt})
	if err != nil {
		e.t.Fatal(err)
	}
	return th
}

func TestOrchPiTurnAndFollowUp(t *testing.T) {
	e := newOrchEnv(t)
	e.piSetup(e.m, "FAKE_PI_SETTLE=1")
	th := e.createPi("hello")
	run := e.waitRunEnd()
	if field(run, "run", "status") != "completed" {
		t.Fatalf("run %v", run)
	}
	d := e.detail(th.ID)
	if got := agentText(d); got != "Hello| done" {
		t.Fatalf("agent items %q", got)
	}
	var cmds []OItem
	for _, it := range d.Items {
		if it.Kind == "command" {
			cmds = append(cmds, it)
		}
	}
	if len(cmds) != 2 || cmds[0].Command != "ls -la" || cmds[0].Output != "a.txt\nb.txt" || cmds[0].ExitCode == nil || *cmds[0].ExitCode != 0 || cmds[0].Status != "completed" || cmds[0].Cwd != e.cwd {
		t.Fatalf("commands %+v", cmds)
	}
	if cmds[1].Status != "failed" || cmds[1].ExitCode == nil || *cmds[1].ExitCode != 1 {
		t.Fatalf("failed command %+v", cmds[1])
	}
	fc := itemOf(d, "fileChange")
	if fc == nil || len(fc.Files) != 1 || fc.Files[0] != (OFile{Path: "/w/a.txt", Kind: "update", Add: 1, Del: 0}) {
		t.Fatalf("fileChange %+v", fc)
	}
	u := d.Runs[0].Usage
	if u == nil || u.InTokens != 12 || u.OutTokens != 5 || u.CostUSD != 0.5 {
		t.Fatalf("usage %+v", u)
	}
	if d.Thread.NativeID != "s1" || d.Thread.Model != "p1/m1" || d.Thread.Status != "idle" || d.Thread.Agent != "pi" {
		t.Fatalf("thread %+v", d.Thread)
	}
	if !strings.Contains(e.fakeLog(), `"type":"extension_ui_response"`) || !strings.Contains(e.fakeLog(), `"cancelled":true`) {
		t.Fatalf("dialog not cancelled:\n%s", e.fakeLog())
	}
	if _, err := e.m.Send(th.ID, "again"); err != nil {
		t.Fatal(err)
	}
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("follow-up run %v", run)
	}
	if n := strings.Count(e.fakeLog(), `"type":"get_state"`); n != 1 || len(piArgsLog) != 1 || piArgsLog[0] != "--mode rpc" {
		t.Fatalf("process reused: %d get_state, args %q", n, piArgsLog)
	}
}

func TestOrchPiEndsWithoutSettledEvent(t *testing.T) {
	old := piSettleGrace
	piSettleGrace = 50 * time.Millisecond
	defer func() { piSettleGrace = old }()
	e := newOrchEnv(t)
	e.piSetup(e.m)
	e.createPi("hello")
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("run %v", run)
	}
}

func TestOrchPiAbort(t *testing.T) {
	e := newOrchEnv(t)
	e.piSetup(e.m, "FAKE_PI_SETTLE=1")
	th := e.createPi("hang")
	e.wait("item.started", func(d map[string]any) bool { return field(d, "item", "kind") == "agent" })
	mode, err := e.m.Send(th.ID, "steer mid-turn")
	if err != nil || mode != "steer" {
		t.Fatalf("mid-turn send should steer natively: mode=%q err=%v", mode, err)
	}
	if !strings.Contains(e.fakeLog(), `"type":"steer"`) {
		t.Fatalf("expected steer command in fake log:\n%s", e.fakeLog())
	}
	if err := e.m.Interrupt(th.ID); err != nil {
		t.Fatal(err)
	}
	if run := e.waitRunEnd(); field(run, "run", "status") != "interrupted" {
		t.Fatalf("run %v", run)
	}
	if !strings.Contains(e.fakeLog(), `"type":"abort"`) {
		t.Fatal("no abort sent")
	}
}

func TestOrchPiAbortDeafAgentEndsAfterGrace(t *testing.T) {
	e := newOrchEnv(t)
	e.piSetup(e.m, "FAKE_PI_DEAF=1")
	th := e.createPi("hang")
	e.wait("item.started", func(d map[string]any) bool { return field(d, "item", "kind") == "agent" })
	if err := e.m.Interrupt(th.ID); err != nil {
		t.Fatal(err)
	}
	if run := e.waitRunEnd(); field(run, "run", "status") != "interrupted" {
		t.Fatalf("run %v", run)
	}
}

func TestOrchPiExitMidTurnThenResume(t *testing.T) {
	e := newOrchEnv(t)
	t.Setenv("PI_CODING_AGENT_DIR", e.dir)
	e.piSetup(e.m, "FAKE_PI_SETTLE=1")
	th := e.createPi("crash")
	if run := e.waitRunEnd(); field(run, "run", "status") != "failed" {
		t.Fatalf("run %v", run)
	}
	got := e.wait("thread.updated", func(d map[string]any) bool { return field(d, "thread", "status") == "error" })
	if !strings.Contains(field(got, "thread", "error"), "pi crashed") {
		t.Fatalf("thread error %v", got)
	}
	if _, err := e.m.Send(th.ID, "after"); err != nil {
		t.Fatal(err)
	}
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("resume run %v", run)
	}
	if len(piArgsLog) != 2 || piArgsLog[1] != "--mode rpc --session s1 --model p1/m1" {
		t.Fatalf("resume args %q", piArgsLog)
	}
	sdir := filepath.Join(e.dir, "sessions", "--w--")
	_ = os.MkdirAll(sdir, 0o755)
	file := filepath.Join(sdir, "2026-12-08T00-00-00_s1.jsonl")
	_ = os.WriteFile(file, []byte("{}\n"), 0o644)
	if got := piSessionArg("s1"); got != file {
		t.Fatalf("session arg %q, want %q", got, file)
	}
}

func TestOrchPiRejectedPrompt(t *testing.T) {
	e := newOrchEnv(t)
	e.piSetup(e.m, "FAKE_PI_SETTLE=1")
	th := e.createPi("reject")
	run := e.waitRunEnd()
	if field(run, "run", "status") != "failed" {
		t.Fatalf("run %v", run)
	}
	if it := itemOf(e.detail(th.ID), "error"); it == nil || !strings.Contains(it.Text, "no model") {
		t.Fatalf("error item %+v", it)
	}
}

func TestOrchPiAgentRowNotInstalled(t *testing.T) {
	e := newOrchEnv(t)
	reg := `[{"id":"pi","name":"Pi","command":"/nonexistent/pi","args":["--mode","rpc"]}]`
	if err := os.WriteFile(filepath.Join(e.dir, "acp-agents.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}
	e.m.agents.listModels = func(string, string) []any { return nil }
	for _, a := range e.m.Agents() {
		if a.ID == "pi" {
			if a.Installed || a.Name != "Pi" || a.Hint != piInstallHint {
				t.Fatalf("pi row %+v", a)
			}
			return
		}
	}
	t.Fatal("no pi row")
}

func TestParsePiModels(t *testing.T) {
	in := "provider        model             context  max-out  thinking  images\nanthropic       claude-sonnet-4   200K     16K      yes       yes\nopenai          gpt-4o            128K     16K      no        yes\n"
	ms := parsePiModels([]byte(in), "")
	if len(ms) != 2 || ms[0].(map[string]any)["id"] != "anthropic/claude-sonnet-4" || ms[1].(map[string]any)["id"] != "openai/gpt-4o" {
		t.Fatalf("models %v", ms)
	}
	if parsePiModels([]byte("Warning: No models available.\n"), "") != nil {
		t.Fatal("warning must give no models")
	}
}
