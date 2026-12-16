package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestWave4FakePiNativeProcess is a helper subprocess simulating Pi 1.5.0 `pi --mode rpc`.
func TestWave4FakePiNativeProcess(t *testing.T) {
	if os.Getenv("WAVE4_FAKE_PI") != "1" {
		t.Skip("helper process")
	}
	runWave4FakePi()
	os.Exit(0)
}

func runWave4FakePi() {
	out := json.NewEncoder(os.Stdout)
	logFile, _ := os.OpenFile(os.Getenv("ORCH_FAKE_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if logFile != nil {
		defer logFile.Close()
		_, _ = logFile.WriteString("env AGENT_MONITOR_DRIVEN=" + os.Getenv("AGENT_MONITOR_DRIVEN") + "\n")
	}
	emit := func(v map[string]any) { _ = out.Encode(v) }
	delta := func(s string) {
		emit(map[string]any{
			"type":                  "message_update",
			"assistantMessageEvent": map[string]any{"type": "text_delta", "contentIndex": 0, "delta": s},
		})
	}
	endTurn := func(stop string) {
		emit(map[string]any{"type": "agent_end", "messages": []any{
			map[string]any{"role": "assistant", "stopReason": stop, "usage": map[string]any{
				"input": 100, "output": 25, "cacheRead": 10, "cacheWrite": 0,
				"cost": map[string]any{"total": 0.12},
			}},
		}})
		emit(map[string]any{"type": "agent_settled", "aborted": stop == "aborted"})
	}

	sessionID := "pi-native-s1"
	sessionFile := filepath.Join(os.Getenv("ORCH_FAKE_DIR"), "pi-native-s1.jsonl")
	curModel := map[string]any{"id": "claude-sonnet-4", "provider": "anthropic", "name": "Claude Sonnet 4", "contextWindow": 200000, "reasoning": true}
	thinkingLevel := "medium"
	var steeringQ []string
	var followUpQ []string
	var uiPhase string
	var uiNotes []string

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if logFile != nil {
			_, _ = logFile.WriteString("in " + line + "\n")
		}
		var c struct {
			ID                 string `json:"id"`
			Type               string `json:"type"`
			Message            string `json:"message"`
			Provider           string `json:"provider"`
			ModelID            string `json:"modelId"`
			Level              string `json:"level"`
			EntryID            string `json:"entryId"`
			SessionPath        string `json:"sessionPath"`
			CustomInstructions string `json:"customInstructions"`
			Confirmed          *bool  `json:"confirmed"`
			Value              string `json:"value"`
			Cancelled          bool   `json:"cancelled"`
		}
		_ = json.Unmarshal([]byte(line), &c)
		switch c.Type {
		case "get_state":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_state", "success": true,
				"data": map[string]any{
					"model":                 curModel,
					"thinkingLevel":         thinkingLevel,
					"isStreaming":           false,
					"isCompacting":          false,
					"steeringMode":          "one-at-a-time",
					"followUpMode":          "one-at-a-time",
					"sessionFile":           sessionFile,
					"sessionId":             sessionID,
					"sessionName":           "Native Session",
					"autoCompactionEnabled": true,
					"messageCount":          2,
					"pendingMessageCount":   len(steeringQ) + len(followUpQ),
				},
			})
		case "get_available_models":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_available_models", "success": true,
				"data": map[string]any{"models": []any{
					curModel,
					map[string]any{"id": "gpt-5", "provider": "openai", "name": "GPT-5", "contextWindow": 256000, "reasoning": true},
				}},
			})
		case "set_model":
			curModel = map[string]any{"id": c.ModelID, "provider": c.Provider, "name": c.ModelID, "contextWindow": 256000, "reasoning": true}
			emit(map[string]any{"type": "response", "id": c.ID, "command": "set_model", "success": true, "data": curModel})
		case "set_thinking_level":
			thinkingLevel = c.Level
			emit(map[string]any{"type": "thinking_level_changed", "level": thinkingLevel})
			emit(map[string]any{"type": "response", "id": c.ID, "command": "set_thinking_level", "success": true})
		case "get_available_thinking_levels":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_available_thinking_levels", "success": true,
				"data": map[string]any{"levels": []string{"off", "low", "medium", "high", "xhigh"}},
			})
		case "get_session_stats":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_session_stats", "success": true,
				"data": map[string]any{
					"sessionFile":       sessionFile,
					"sessionId":         sessionID,
					"userMessages":      2,
					"assistantMessages": 2,
					"toolCalls":         1,
					"toolResults":       1,
					"totalMessages":     5,
					"tokens":            map[string]any{"input": 30000, "output": 5000, "cacheRead": 10000, "cacheWrite": 0, "total": 45000},
					"cost":              0.42,
					"contextUsage":      map[string]any{"tokens": 45000, "contextWindow": 200000, "percent": 22.5},
				},
			})
		case "compact":
			emit(map[string]any{"type": "compaction_start", "reason": "manual"})
			emit(map[string]any{
				"type": "compaction_end", "reason": "manual", "aborted": false, "willRetry": false,
				"result": map[string]any{"summary": "compacted:" + c.CustomInstructions, "firstKeptEntryId": "e2", "tokensBefore": 45000},
			})
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "compact", "success": true,
				"data": map[string]any{
					"summary":              "compacted:" + c.CustomInstructions,
					"firstKeptEntryId":     "e2",
					"tokensBefore":         45000,
					"estimatedTokensAfter": 8000,
				},
			})
		case "get_commands":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_commands", "success": true,
				"data": map[string]any{"commands": []any{
					map[string]any{"name": "review", "description": "Review diff", "source": "extension"},
					map[string]any{"name": "deploy", "description": "Deploy staging", "source": "prompt"},
				}},
			})
		case "get_tree":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_tree", "success": true,
				"data": map[string]any{
					"leafId": "e2",
					"tree": []any{
						map[string]any{
							"entry": map[string]any{"type": "message", "id": "e1", "parentId": nil},
							"children": []any{
								map[string]any{"entry": map[string]any{"type": "message", "id": "e2", "parentId": "e1"}, "children": []any{}},
							},
						},
					},
				},
			})
		case "get_fork_messages":
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "get_fork_messages", "success": true,
				"data": map[string]any{"messages": []any{
					map[string]any{"entryId": "e1", "text": "hello"},
				}},
			})
		case "fork":
			sessionID = "pi-native-forked-" + c.EntryID
			sessionFile = filepath.Join(os.Getenv("ORCH_FAKE_DIR"), sessionID+".jsonl")
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "fork", "success": true,
				"data": map[string]any{"text": "hello", "cancelled": false},
			})
		case "switch_session":
			sessionID = "pi-native-switched"
			sessionFile = c.SessionPath
			emit(map[string]any{
				"type": "response", "id": c.ID, "command": "switch_session", "success": true,
				"data": map[string]any{"cancelled": false},
			})
		case "steer":
			steeringQ = append(steeringQ, c.Message)
			emit(map[string]any{"type": "queue_update", "steering": steeringQ, "followUp": followUpQ})
			emit(map[string]any{"type": "response", "id": c.ID, "command": "steer", "success": true, "data": map[string]any{"disposition": "queued"}})
		case "follow_up":
			followUpQ = append(followUpQ, c.Message)
			emit(map[string]any{"type": "queue_update", "steering": steeringQ, "followUp": followUpQ})
			emit(map[string]any{"type": "response", "id": c.ID, "command": "follow_up", "success": true, "data": map[string]any{"disposition": "queued"}})
		case "clear_queue":
			prevSt, prevFu := steeringQ, followUpQ
			steeringQ, followUpQ = nil, nil
			emit(map[string]any{"type": "queue_update", "steering": []string{}, "followUp": []string{}})
			emit(map[string]any{"type": "response", "id": c.ID, "command": "clear_queue", "success": true, "data": map[string]any{"steering": prevSt, "followUp": prevFu}})
		case "abort_bash":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "abort_bash", "success": true})
		case "abort_retry":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "abort_retry", "success": true})
		case "abort":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "abort", "success": true})
			endTurn("aborted")
		case "prompt":
			emit(map[string]any{"type": "response", "id": c.ID, "command": "prompt", "success": true, "data": map[string]any{"disposition": "started"}})
			emit(map[string]any{"type": "agent_start"})
			switch c.Message {
			case "stream-queue":
				delta("streaming")
			case "ui-dialogs":
				uiPhase = "confirm"
				uiNotes = nil
				emit(map[string]any{"type": "extension_ui_request", "id": "nb1", "method": "notify", "message": "Syncing workspace", "notifyType": "info"})
				emit(map[string]any{"type": "extension_ui_request", "id": "nb2", "method": "setStatus", "statusKey": "git", "statusText": "main"})
				emit(map[string]any{"type": "extension_ui_request", "id": "nb3", "method": "setWidget", "widgetKey": "build", "widgetLines": []string{"pass"}, "widgetPlacement": "aboveEditor"})
				emit(map[string]any{"type": "extension_ui_request", "id": "nb4", "method": "setTitle", "title": "UI Driven Title"})
				emit(map[string]any{"type": "extension_ui_request", "id": "nb5", "method": "set_editor_text", "text": "draft reply"})
				emit(map[string]any{"type": "extension_ui_request", "id": "c1", "method": "confirm", "title": "Deploy?", "message": "Deploy to staging?"})
			case "ui-confirm-deny":
				uiPhase = "confirm-deny"
				emit(map[string]any{"type": "extension_ui_request", "id": "cd1", "method": "confirm", "title": "Delete?", "message": "Delete old branch?"})
			default:
				delta("ready")
				endTurn("stop")
			}
		case "extension_ui_response":
			switch uiPhase {
			case "confirm":
				okVal := c.Confirmed != nil && *c.Confirmed
				uiNotes = append(uiNotes, "c1="+strconv.FormatBool(okVal))
				uiPhase = "select"
				emit(map[string]any{"type": "extension_ui_request", "id": "s1", "method": "select", "title": "Target env", "options": []string{"Dev", "Staging", "Prod"}})
			case "select":
				uiNotes = append(uiNotes, "s1="+c.Value)
				uiPhase = "input"
				emit(map[string]any{"type": "extension_ui_request", "id": "i1", "method": "input", "title": "Release tag", "placeholder": "v1.0.0"})
			case "input":
				uiNotes = append(uiNotes, "i1="+c.Value)
				uiPhase = "editor"
				emit(map[string]any{"type": "extension_ui_request", "id": "e1", "method": "editor", "title": "Changelog", "prefill": "- fix"})
			case "editor":
				if c.Cancelled {
					uiNotes = append(uiNotes, "e1=cancelled")
				} else {
					uiNotes = append(uiNotes, "e1="+c.Value)
				}
				uiPhase = ""
				delta(strings.Join(uiNotes, ","))
				endTurn("stop")
			case "confirm-deny":
				okVal := c.Confirmed != nil && *c.Confirmed
				uiPhase = ""
				delta("cd1=" + strconv.FormatBool(okVal))
				endTurn("stop")
			}
		}
	}
}

func (e *orchEnv) wave4PiSetup(m *OrchManager, extraEnv ...string) {
	e.t.Helper()
	reg := []acpAgent{{ID: "pi", Name: "Fake Pi 1.5", Command: os.Args[0], Args: []string{"--mode", "rpc"}}}
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(filepath.Join(e.dir, "acp-agents.json"), b, 0o644); err != nil {
		e.t.Fatal(err)
	}
	m.acpCommand = func(a acpAgent, th *OThread) (*exec.Cmd, error) {
		cmd := exec.Command(a.Command, "-test.run=^TestWave4FakePiNativeProcess$")
		cmd.Env = append(os.Environ(), append([]string{
			"WAVE4_FAKE_PI=1",
			"ORCH_FAKE_LOG=" + e.log,
			"ORCH_FAKE_DIR=" + e.dir,
		}, extraEnv...)...)
		return cmd, nil
	}
	m.acpCancelGrace = 500 * time.Millisecond
	m.agents.version = func(string) string { return "1.5.0" }
	m.agents.listModels = func(string, string) []any { return nil }
}

func TestWave4PiMidTurnSteerFollowUpAndInterrupt(t *testing.T) {
	e := newOrchEnv(t)
	e.wave4PiSetup(e.m)
	th := e.createPi("stream-queue")
	e.wait("item.started", func(d map[string]any) bool { return field(d, "item", "kind") == "agent" })

	if !strings.Contains(e.fakeLog(), "env AGENT_MONITOR_DRIVEN=1\n") {
		t.Fatalf("AGENT_MONITOR_DRIVEN=1 not passed to pi child:\n%s", e.fakeLog())
	}

	mode, err := e.m.Send(th.ID, "adjust plan")
	if err != nil || mode != "steer" {
		t.Fatalf("mid-turn send: mode=%q err=%v", mode, err)
	}
	e.wait("pi.queue_updated", nil)

	rawDrv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	pd, ok := rawDrv.(*piDriver)
	if !ok {
		t.Fatalf("driver type %T", rawDrv)
	}
	fmode, err := pd.FollowUp("then write docs", nil)
	if err != nil || fmode != "queued" {
		t.Fatalf("FollowUp: mode=%q err=%v", fmode, err)
	}
	e.wait("pi.queue_updated", func(d map[string]any) bool {
		fu, _ := d["followUp"].([]any)
		return len(fu) == 1
	})
	stQ, fuQ := pd.QueuedMessages()
	if len(stQ) != 1 || stQ[0] != "adjust plan" || len(fuQ) != 1 || fuQ[0] != "then write docs" {
		t.Fatalf("queued messages mismatch: steering=%v followUp=%v", stQ, fuQ)
	}

	if err := e.m.Interrupt(th.ID); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if run := e.waitRunEnd(); field(run, "run", "status") != "interrupted" {
		t.Fatalf("run after interrupt: %v", run)
	}

	log := e.fakeLog()
	for _, want := range []string{
		`"type":"steer"`,
		`"message":"adjust plan"`,
		`"type":"follow_up"`,
		`"message":"then write docs"`,
		`"type":"clear_queue"`,
		`"type":"abort_bash"`,
		`"type":"abort_retry"`,
		`"type":"abort"`,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("fake log missing %s:\n%s", want, log)
		}
	}
	iClear := strings.Index(log, `"type":"clear_queue"`)
	iAbort := strings.Index(log, `"type":"abort"`)
	if iClear > iAbort {
		t.Fatalf("clear_queue must precede abort:\n%s", log)
	}
}

func TestWave4PiExtensionUIBridge(t *testing.T) {
	e := newOrchEnv(t)
	e.wave4PiSetup(e.m)
	th := e.createPi("ui-dialogs")

	waitPending := func(wantKind string) *Approval {
		t.Helper()
		opened := e.wait("request.opened", nil)
		if field(opened, "request", "kind") != wantKind {
			t.Fatalf("request kind = %q want %q (%v)", field(opened, "request", "kind"), wantKind, opened)
		}
		a := e.pending(field(opened, "request", "approvalId"))
		if a == nil {
			t.Fatalf("missing pending approval for %v", opened)
		}
		return a
	}

	// 1. confirm -> allow -> confirmed:true
	aConfirm := waitPending("permission")
	if aConfirm.Summary != "Deploy to staging?" {
		t.Fatalf("confirm approval summary = %q", aConfirm.Summary)
	}
	e.decide(aConfirm.ID, approvalDecision{Behavior: "allow"})
	e.wait("request.closed", nil)

	// 2. select -> allow -> value:"Staging"
	aSelect := waitPending("question")
	if len(aSelect.Questions) != 1 || aSelect.Questions[0]["id"] != "s1" {
		t.Fatalf("select approval questions: %+v", aSelect.Questions)
	}
	e.decide(aSelect.ID, approvalDecision{Behavior: "allow", Answers: map[string]string{"s1": "Staging"}})
	e.wait("request.closed", nil)

	// 3. input -> allow -> value:"release-v4"
	aInput := waitPending("question")
	if len(aInput.Questions) != 1 || aInput.Questions[0]["id"] != "i1" || aInput.Questions[0]["placeholder"] != "v1.0.0" {
		t.Fatalf("input approval questions: %+v", aInput.Questions)
	}
	e.decide(aInput.ID, approvalDecision{Behavior: "allow", Answers: map[string]string{"i1": "release-v4"}})
	e.wait("request.closed", nil)

	// 4. editor -> deny -> cancelled:true
	aEditor := waitPending("question")
	if len(aEditor.Questions) != 1 || aEditor.Questions[0]["id"] != "e1" || aEditor.Questions[0]["prefill"] != "- fix" {
		t.Fatalf("editor approval questions: %+v", aEditor.Questions)
	}
	e.decide(aEditor.ID, approvalDecision{Behavior: "deny"})
	e.wait("request.closed", nil)

	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("ui-dialogs run: %v", run)
	}
	det := e.detail(th.ID)
	if got := agentText(det); got != "c1=true,s1=Staging,i1=release-v4,e1=cancelled" {
		t.Fatalf("dialog roundtrip text = %q", got)
	}

	// Verify non-blocking UI updates applied cleanly without sending extension_ui_response for them.
	rawDrv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	pd := rawDrv.(*piDriver)
	if st := pd.UIStatus(); st["git"] != "main" {
		t.Fatalf("setStatus mismatch: %+v", st)
	}
	if w := pd.UIWidgets(); len(w["build"].Lines) != 1 || w["build"].Lines[0] != "pass" {
		t.Fatalf("setWidget mismatch: %+v", w)
	}
	if pd.UIEditorText() != "draft reply" {
		t.Fatalf("set_editor_text = %q", pd.UIEditorText())
	}
	if notes := pd.UINotifications(); len(notes) != 1 || notes[0].Message != "Syncing workspace" {
		t.Fatalf("notify mismatch: %+v", notes)
	}
	if cur := e.mustThread(th.ID); cur.Title != "UI Driven Title" {
		t.Fatalf("setTitle not synced to thread: %+v", cur)
	}

	// Verify exact JSON payloads written back to stdin.
	var responses []map[string]any
	for _, line := range strings.Split(e.fakeLog(), "\n") {
		raw, ok := strings.CutPrefix(line, "in ")
		if !ok {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) == nil && m["type"] == "extension_ui_response" {
			responses = append(responses, m)
		}
	}
	if len(responses) != 4 {
		t.Fatalf("expected 4 extension_ui_response lines, got %d: %+v", len(responses), responses)
	}
	if responses[0]["id"] != "c1" || responses[0]["confirmed"] != true {
		t.Fatalf("confirm response mismatch: %+v", responses[0])
	}
	if responses[1]["id"] != "s1" || responses[1]["value"] != "Staging" {
		t.Fatalf("select response mismatch: %+v", responses[1])
	}
	if responses[2]["id"] != "i1" || responses[2]["value"] != "release-v4" {
		t.Fatalf("input response mismatch: %+v", responses[2])
	}
	if responses[3]["id"] != "e1" || responses[3]["cancelled"] != true {
		t.Fatalf("editor cancel response mismatch: %+v", responses[3])
	}

	// Also verify confirm deny sends confirmed:false.
	if _, err := e.m.Send(th.ID, "ui-confirm-deny"); err != nil {
		t.Fatal(err)
	}
	aDeny := waitPending("permission")
	e.decide(aDeny.ID, approvalDecision{Behavior: "deny"})
	e.wait("request.closed", nil)
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("ui-confirm-deny run: %v", run)
	}
	if !strings.Contains(e.fakeLog(), `"confirmed":false`) {
		t.Fatalf("confirm deny did not send confirmed:false:\n%s", e.fakeLog())
	}
}

func TestWave4PiNativeRPCControls(t *testing.T) {
	e := newOrchEnv(t)
	e.wave4PiSetup(e.m)
	th := e.createPi("hello")
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("initial run: %v", run)
	}
	rawDrv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	pd := rawDrv.(*piDriver)

	st, err := pd.GetState()
	if err != nil || st.SessionID != "pi-native-s1" || st.ThinkingLevel != "medium" {
		t.Fatalf("GetState: st=%+v err=%v", st, err)
	}
	models, err := pd.GetAvailableModels()
	if err != nil || len(models) != 2 || models[1].Provider != "openai" || models[1].ID != "gpt-5" {
		t.Fatalf("GetAvailableModels: %+v err=%v", models, err)
	}
	if err := pd.SetModel("openai/gpt-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if cur := e.mustThread(th.ID); cur.Model != "openai/gpt-5" {
		t.Fatalf("thread model = %q want openai/gpt-5", cur.Model)
	}
	if err := pd.SetThinkingLevel("high"); err != nil {
		t.Fatalf("SetThinkingLevel: %v", err)
	}
	if got := getStoredThreadEffort(th.ID); got != "high" {
		t.Fatalf("stored effort = %q want high", got)
	}
	if err := pd.SetThinkingLevel("bogus"); err == nil {
		t.Fatal("expected bogus thinking level to fail")
	}
	levels, err := pd.GetAvailableThinkingLevels()
	if err != nil || len(levels) != 5 {
		t.Fatalf("GetAvailableThinkingLevels: %v err=%v", levels, err)
	}
	stats, err := pd.GetSessionStats()
	if err != nil || stats.Tokens.Total != 45000 || stats.Cost != 0.42 || stats.ContextUsage == nil {
		t.Fatalf("GetSessionStats: %+v err=%v", stats, err)
	}
	ctxCap, ok := pd.ContextCap()
	if !ok || ctxCap.Used != 45000 || ctxCap.Window != 200000 || ctxCap.Percent != 22.5 || ctxCap.Source != "pi-rpc" {
		t.Fatalf("ContextCap: %+v ok=%v", ctxCap, ok)
	}
	cmp, err := pd.Compact("focus on bugs")
	if err != nil || cmp.Summary != "compacted:focus on bugs" || cmp.TokensBefore != 45000 {
		t.Fatalf("Compact: %+v err=%v", cmp, err)
	}
	cmds, err := pd.GetCommands()
	if err != nil || len(cmds) != 2 || cmds[0].Name != "review" || cmds[1].Source != "prompt" {
		t.Fatalf("GetCommands: %+v err=%v", cmds, err)
	}
	tree, err := pd.GetTree()
	if err != nil || tree.LeafID != "e2" || len(tree.Tree) != 1 || len(tree.Tree[0].Children) != 1 {
		t.Fatalf("GetTree: %+v err=%v", tree, err)
	}
	fms, err := pd.GetForkMessages()
	if err != nil || len(fms) != 1 || fms[0].EntryID != "e1" {
		t.Fatalf("GetForkMessages: %+v err=%v", fms, err)
	}
	forkRes, err := pd.Fork("e1")
	if err != nil || forkRes.Cancelled || forkRes.Text != "hello" {
		t.Fatalf("Fork: %+v err=%v", forkRes, err)
	}
	if cur := e.mustThread(th.ID); cur.NativeID != "pi-native-forked-e1" {
		t.Fatalf("NativeID after fork = %q", cur.NativeID)
	}
	cancelled, err := pd.SwitchSession("/tmp/other.jsonl")
	if err != nil || cancelled {
		t.Fatalf("SwitchSession: cancelled=%v err=%v", cancelled, err)
	}
	if cur := e.mustThread(th.ID); cur.NativeID != "pi-native-switched" {
		t.Fatalf("NativeID after switch_session = %q", cur.NativeID)
	}
}

func TestWave4PiExtensionDrivenGuard(t *testing.T) {
	src := piExtensionSource("/opt/am/agent-monitor")
	guardIdx := strings.Index(src, `process.env.AGENT_MONITOR_DRIVEN === "1"`)
	startIdx := strings.Index(src, `pi.on("session_start"`)
	toolIdx := strings.Index(src, `pi.on("tool_call"`)
	if guardIdx < 0 || startIdx < 0 || toolIdx < 0 || guardIdx > startIdx || guardIdx > toolIdx {
		t.Fatalf("AGENT_MONITOR_DRIVEN guard missing or placed after hook registrations")
	}
}

func TestWave4PiJSONLv3TreeAndServePiItems(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "2026-12-16T10-00-00_sess-v3.jsonl")
	lines := []string{
		`{"type":"session","version":3,"id":"sess-v3","timestamp":"2026-12-16T10:00:00.000Z","cwd":"/work/repo"}`,
		`{"type":"model_change","id":"e0","parentId":null,"timestamp":"2026-12-16T10:00:00.100Z","provider":"anthropic","modelId":"claude-sonnet-4"}`,
		`{"type":"message","id":"e1","parentId":"e0","timestamp":"2026-12-16T10:00:01.000Z","message":{"role":"user","content":"check repo status","timestamp":1797415201000}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"2026-12-16T10:00:02.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Inspect git status"},{"type":"text","text":"Running git status"},{"type":"toolCall","id":"tc1","name":"bash","arguments":{"command":"git status"}}],"model":"claude-sonnet-4","usage":{"input":100,"output":20,"cacheRead":5,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"toolUse","timestamp":1797415202000}}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2026-12-16T10:00:03.000Z","message":{"role":"toolResult","toolCallId":"tc1","toolName":"bash","content":"clean tree","isError":false,"timestamp":1797415203000}}`,
		// Dead forked branch off e3 that must be ignored when walking active leaf -> root.
		`{"type":"message","id":"dead1","parentId":"e3","timestamp":"2026-12-16T10:00:04.000Z","message":{"role":"user","content":"abandoned branch prompt","timestamp":1797415204000}}`,
		`{"type":"message","id":"dead2","parentId":"dead1","timestamp":"2026-12-16T10:00:05.000Z","message":{"role":"assistant","content":[{"type":"text","text":"abandoned reply"}],"stopReason":"stop","timestamp":1797415205000}}`,
		// Active branch continues from e3 with branch_summary, compaction, and array-content turn.
		`{"type":"branch_summary","id":"e4","parentId":"e3","timestamp":"2026-12-16T10:00:06.000Z","fromId":"dead2","summary":"Tried dead branch and rewound"}`,
		`{"type":"compaction","id":"e5","parentId":"e4","timestamp":"2026-12-16T10:00:07.000Z","summary":"Earlier status check was clean","firstKeptEntryId":"e4","tokensBefore":12000}`,
		`{"type":"message","id":"e6","parentId":"e5","timestamp":"2026-12-16T10:00:08.000Z","message":{"role":"user","content":[{"type":"text","text":"edit readme"}],"timestamp":1797415208000}}`,
		`{"type":"message","id":"e7","parentId":"e6","timestamp":"2026-12-16T10:00:09.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Update README line"},{"type":"text","text":"Updating README"},{"type":"toolCall","id":"tc2","name":"edit","arguments":{"path":"/work/repo/README.md","edits":[{"oldText":"v1","newText":"v1\nv2"}]}}],"model":"claude-sonnet-4","usage":{"input":120,"output":30,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.02}},"stopReason":"toolUse","timestamp":1797415209000}}`,
		`{"type":"message","id":"e8","parentId":"e7","timestamp":"2026-12-16T10:00:10.000Z","message":{"role":"toolResult","toolCallId":"tc2","toolName":"edit","content":[{"type":"text","text":"edited"}],"isError":false,"timestamp":1797415210000}}`,
		`{"type":"session_info","id":"e9","parentId":"e8","timestamp":"2026-12-16T10:00:11.000Z","name":"Repo Audit"}`,
	}
	if err := os.WriteFile(fp, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	agg, err := scanPiJSONL(fp, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if agg.SessionID != "sess-v3" || agg.SessionName != "Repo Audit" || agg.FirstMessage != "check repo status" || agg.MessageCount != 4 {
		t.Fatalf("scanPiJSONL agg wrong: %+v", agg)
	}

	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })
	piSync(store, fp)
	sess := store.Get("pi:sess-v3")
	if sess == nil || sess.Title != "Repo Audit" {
		t.Fatalf("piSync session title wrong: %+v", sess)
	}

	w := httptest.NewRecorder()
	serveWatchedItems(w, httptest.NewRequest("GET", "/api/session/pi:sess-v3/items", nil), "pi:sess-v3")
	if w.Code != http.StatusOK {
		t.Fatalf("serveWatchedItems(pi) code=%d body=%s", w.Code, w.Body.String())
	}
	var got WatchedItems
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode WatchedItems: %v", err)
	}
	if got.Agent != ToolPi || len(got.Runs) != 2 {
		t.Fatalf("WatchedItems agent=%q runs=%d", got.Agent, len(got.Runs))
	}
	wantKinds := []string{"user", "reasoning", "agent", "command", "other", "other", "user", "reasoning", "agent", "fileChange"}
	if len(got.Items) != len(wantKinds) {
		t.Fatalf("items len=%d want %d: %+v", len(got.Items), len(wantKinds), got.Items)
	}
	for i, wk := range wantKinds {
		if got.Items[i].Kind != wk {
			t.Fatalf("item[%d].Kind = %q want %q (%+v)", i, got.Items[i].Kind, wk, got.Items[i])
		}
	}
	if got.Items[0].Text != "check repo status" || got.Items[1].Text != "Inspect git status" {
		t.Fatalf("turn 1 user/thinking mismatch: %+v %+v", got.Items[0], got.Items[1])
	}
	if got.Items[3].Command != "git status" || got.Items[3].Output != "clean tree" || got.Items[3].ExitCode == nil || *got.Items[3].ExitCode != 0 {
		t.Fatalf("bash tool item mismatch: %+v", got.Items[3])
	}
	if got.Items[4].Command != "branch_summary" || !strings.Contains(got.Items[4].Output, "rewound") {
		t.Fatalf("branch_summary item mismatch: %+v", got.Items[4])
	}
	if got.Items[5].Command != "compact" || !strings.Contains(got.Items[5].Text, "12000") || got.Items[5].Output != "Earlier status check was clean" {
		t.Fatalf("compaction item mismatch: %+v", got.Items[5])
	}
	if got.Items[9].Output != "edited" || len(got.Items[9].Files) != 1 || got.Items[9].Files[0].Add != 1 {
		t.Fatalf("edit tool item mismatch: %+v", got.Items[9])
	}
	if strings.Contains(w.Body.String(), "abandoned branch") || strings.Contains(w.Body.String(), "abandoned reply") {
		t.Fatalf("dead branch leaked into served items: %s", w.Body.String())
	}

	// Unchanged cursor returns empty delta without reset.
	w2 := httptest.NewRecorder()
	serveWatchedItems(w2, httptest.NewRequest("GET", "/api/session/pi:sess-v3/items?after="+strconv.FormatInt(got.Cursor, 10), nil), "pi:sess-v3")
	var got2 WatchedItems
	if err := json.Unmarshal(w2.Body.Bytes(), &got2); err != nil {
		t.Fatal(err)
	}
	if w2.Code != http.StatusOK || len(got2.Items) != 0 || got2.Reset {
		t.Fatalf("unchanged cursor poll: code=%d got=%+v", w2.Code, got2)
	}
}

func TestWave4NvmMultiVersionResolution(t *testing.T) {
	vs := []string{"v18.20.0", "v20.19.0", "v22.3.0", "v22.22.2"}
	bin := func(h, v string) string { return filepath.Join(h, ".nvm", "versions", "node", v, "bin") }

	h := nvmHome(t, vs, map[string]string{"default": "v20.19.0"})
	got := nvmBinDirs(h)
	want := []string{bin(h, "v20.19.0"), bin(h, "v22.22.2"), bin(h, "v22.3.0"), bin(h, "v18.20.0")}
	if len(got) != len(want) {
		t.Fatalf("nvmBinDirs len=%d want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("nvmBinDirs[%d] = %q want %q", i, got[i], want[i])
		}
	}

	// pi installed only under non-default v22.22.2 is still discovered via defaultBinDirs.
	piBin := filepath.Join(bin(h, "v22.22.2"), "pi")
	if err := os.WriteFile(piBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := &usageLimits{binDirs: defaultBinDirs(h)}
	if !u.installed("pi") {
		t.Fatal("pi under non-default nvm version was not discovered")
	}

	// Unresolvable default alias still falls back to all installed versions in semver descending order.
	hBad := nvmHome(t, vs, map[string]string{"default": "lts/nonexistent"})
	gotBad := nvmBinDirs(hBad)
	wantBad := []string{bin(hBad, "v22.22.2"), bin(hBad, "v22.3.0"), bin(hBad, "v20.19.0"), bin(hBad, "v18.20.0")}
	if len(gotBad) != len(wantBad) || gotBad[0] != wantBad[0] || gotBad[3] != wantBad[3] {
		t.Fatalf("fallback nvmBinDirs = %v want %v", gotBad, wantBad)
	}
}

func TestWave4PiMCPDiscovery(t *testing.T) {
	cfg := `{
		"mcpServers": {
			"remote": {"type": "http", "url": "https://mcp.example.com/v1?token=SECRET", "headers": {"Authorization": "Bearer SECRET"}},
			"stream": {"type": "sse", "url": "https://sse.example.com/events"},
			"local": {"command": "/usr/local/bin/srv", "env": {"API_KEY": "SECRET"}},
			"off": {"command": "/usr/local/bin/off", "enabled": false}
		}
	}`
	got, err := parsePiMCPConfig([]byte(cfg))
	if err != nil || len(got) != 4 {
		t.Fatalf("parsePiMCPConfig: err=%v got=%+v", err, got)
	}
	if got[0].Name != "local" || got[0].Transport != "stdio" || got[0].Scope != "user" {
		t.Fatalf("local row: %+v", got[0])
	}
	if got[1].Name != "off" || got[1].Raw != "disabled" {
		t.Fatalf("disabled row: %+v", got[1])
	}
	if got[2].Name != "remote" || got[2].Transport != "http" || got[2].Host != "mcp.example.com" {
		t.Fatalf("remote row: %+v", got[2])
	}
	if got[3].Name != "stream" || got[3].Transport != "sse" || got[3].Host != "sse.example.com" {
		t.Fatalf("sse row: %+v", got[3])
	}
	for _, s := range got {
		if strings.Contains(s.Host+s.Raw+s.Name, "SECRET") {
			t.Fatalf("secret leaked in %+v", s)
		}
	}

	piDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", piDir)
	empty, err := readMCPGroup("pi", "")
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing mcp.json should return empty slice: err=%v got=%+v", err, empty)
	}
	if err := os.WriteFile(filepath.Join(piDir, "mcp.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := readMCPGroup("pi", "")
	if err != nil || len(loaded) != 4 {
		t.Fatalf("readMCPGroup(pi): err=%v got=%+v", err, loaded)
	}

	oldBin := mcpResolveBin
	t.Cleanup(func() { mcpResolveBin = oldBin })
	mcpResolveBin = func(c string) string { return "/opt/" + c }
	if cmd, ok := mcpAuthCommand("pi", "", "login", "remote"); !ok || cmd != `'/opt/pi' mcp login 'remote'` {
		t.Fatalf("pi login cmd: ok=%v cmd=%q", ok, cmd)
	}
	if cmd, ok := mcpAuthCommand("pi", "", "logout", "remote"); !ok || cmd != `'/opt/pi' mcp logout 'remote'` {
		t.Fatalf("pi logout cmd: ok=%v cmd=%q", ok, cmd)
	}
}
