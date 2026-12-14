package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOrchACPAuthenticate(t *testing.T) {
	t.Run("signed in", func(t *testing.T) {
		e := newOrchEnv(t)
		e.acpSetup(e.m, "ORCH_FAKE_ACP_AUTH=cursor_login")
		e.createACP("hello", "")
		if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
			t.Fatalf("run %v", run)
		}
		log := e.fakeLog()
		a, n := strings.Index(log, `"method":"authenticate"`), strings.Index(log, `"method":"session/new"`)
		if a < 0 || n < 0 || a > n || !strings.Contains(log, `"methodId":"cursor_login"`) {
			t.Fatalf("authenticate must precede session/new:\n%s", log)
		}
	})
	t.Run("failure", func(t *testing.T) {
		e := newOrchEnv(t)
		e.acpSetup(e.m, "ORCH_FAKE_ACP_AUTH=cursor_login", "ORCH_FAKE_ACP_AUTHFAIL=1")
		th := e.createACP("hello", "")
		if run := e.waitRunEnd(); field(run, "run", "status") != "failed" {
			t.Fatalf("run %v", run)
		}
		got := e.wait("thread.updated", func(d map[string]any) bool { return field(d, "thread", "status") == "error" })
		if !strings.Contains(field(got, "thread", "error"), "Cursor is not signed in: run cursor-agent login") {
			t.Fatalf("thread error %v", got)
		}
		if strings.Contains(e.fakeLog(), `"method":"session/new"`) {
			t.Fatalf("session/new ran after a failed authenticate (%s)", th.ID)
		}
	})
	t.Run("other agents unchanged", func(t *testing.T) {
		e := newOrchEnv(t)
		e.acpSetup(e.m, "ORCH_FAKE_ACP_AUTH=other_method")
		e.createACP("hello", "")
		e.waitRunEnd()
		if strings.Contains(e.fakeLog(), `"method":"authenticate"`) {
			t.Fatal("authenticate called for an agent without cursor_login")
		}
	})
}

func TestParseCursorModels(t *testing.T) {
	raw := "\x1b[2K\x1b[1GLoading models\u2026\nAvailable models\n\n" +
		"auto - Auto\n" +
		"gemini-4-neon-high\u200b - Gemini 4 Neon\u200b High  (current, default)\n" +
		"composer-2.5 - Composer 2.5\n" +
		"\nTip: use --model to pick one\n"
	ms := parseCursorModels([]byte(raw))
	if len(ms) != 3 {
		t.Fatalf("models %v", ms)
	}
	first := ms[0].(map[string]any)
	if first["id"] != "gemini-4-neon-high" || first["name"] != "Gemini 4 Neon High" {
		t.Fatalf("default not first or label wrong: %v", first)
	}
	if ms[1].(map[string]any)["id"] != "auto" || ms[2].(map[string]any)["name"] != "Composer 2.5" {
		t.Fatalf("rows %v", ms)
	}
	if parseCursorModels([]byte("Error: not logged in\n")) != nil {
		t.Fatal("an error text produced models")
	}
}

func TestCursorModelsFallback(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cli-config.json")
	if err := os.WriteFile(cfg, []byte(`{"model":{"modelId":"cfg-model"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("#!/bin/sh\necho 'm-one - Model One'\necho 'm-two - Model Two'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ms := cursorModels(good, cfg)
	if len(ms) != 2 || ms[0].(map[string]any)["id"] != "m-one" {
		t.Fatalf("live list %v", ms)
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho 'Error: keychain locked'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ms = cursorModels(bad, cfg)
	if len(ms) != 1 || ms[0].(map[string]any)["id"] != "cfg-model" {
		t.Fatalf("fallback %v", ms)
	}
}

func TestOrchACPRuntimeSwitch(t *testing.T) {
	e := newOrchEnv(t)
	e.acpSetup(e.m, "ORCH_FAKE_ACP_CURSORMODES=1")
	th := e.createACP("hello", "")
	e.waitRunEnd()
	base := e.server().URL + "/api/orch/threads/" + th.ID
	if code, out := postJSON(t, base+"/mode", `{"value":"plan"}`); code != 200 || field(out, "thread", "permissionMode") != "plan" {
		t.Fatalf("mode: %d %v", code, out)
	}
	if code, _ := postJSON(t, base+"/mode", `{"value":"bogus"}`); code != 400 {
		t.Fatalf("unknown mode answered %d", code)
	}
	if code, out := postJSON(t, base+"/model", `{"value":"m2"}`); code != 200 || field(out, "thread", "model") != "m2" {
		t.Fatalf("model: %d %v", code, out)
	}
	if code, out := postJSON(t, base+"/mode", `{"value":"ask"}`); code != 200 || field(out, "thread", "permissionMode") != "ask" {
		t.Fatalf("ask: %d %v", code, out)
	}
	if code, out := postJSON(t, base+"/mode", `{"value":"auto"}`); code != 200 || field(out, "thread", "permissionMode") != "auto" {
		t.Fatalf("auto: %d %v", code, out)
	}
	if code, out := postJSON(t, base+"/mode", `{"value":"acceptEdits"}`); code != 200 || field(out, "thread", "permissionMode") != "acceptEdits" {
		t.Fatalf("acceptEdits: %d %v", code, out)
	}
	if code, out := postJSON(t, base+"/mode", `{"value":"plan"}`); code != 200 || field(out, "thread", "permissionMode") != "plan" {
		t.Fatalf("plan2: %d %v", code, out)
	}
	if code, out := postJSON(t, base+"/mode", `{"value":"agent"}`); code != 200 || field(out, "thread", "permissionMode") != "manual" {
		t.Fatalf("agent after plan: %d %v", code, out)
	}
	drv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	ad, ok := drv.(*acpDriver)
	if !ok {
		t.Fatalf("driver type %T", drv)
	}
	if err := ad.SetMode("ask"); err != nil {
		t.Fatalf("SetMode(ask): %v", err)
	}
	if err := ad.SetModel("m1"); err != nil {
		t.Fatalf("SetModel(m1): %v", err)
	}
	if cur := e.mustThread(th.ID); cur.PermissionMode != "ask" || cur.Model != "m1" {
		t.Fatalf("SetMode/SetModel thread state: %+v", cur)
	}
	log := e.fakeLog()
	for _, want := range []string{`"method":"session/set_mode"`, `"modeId":"plan"`, `"modeId":"ask"`, `"modeId":"agent"`, `"method":"session/set_model"`, `"modelId":"m2"`, `"modelId":"m1"`} {
		if !strings.Contains(log, want) {
			t.Fatalf("fake log lacks %s:\n%s", want, log)
		}
	}
	if code, _ := postJSON(t, base+"/mode", `{"value":""}`); code != 400 {
		t.Fatalf("empty value answered %d", code)
	}
}

func TestOrchACPQueuesFollowUp(t *testing.T) {
	e := newOrchEnv(t)
	e.acpSetup(e.m)
	e.m.queue = newQueueManager(e.store, orchQueueDriven{e.m}, &fakeQWatched{})
	th := e.createACP("slow", "")
	e.wait("run.started", nil)
	mode, err := e.m.Send(th.ID, "second")
	if err != nil || mode != "queued" {
		t.Fatalf("send while running: %q %v", mode, err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		runs := e.runs(th.ID)
		if len(runs) == 2 && runs[1].Status == "completed" {
			if runs[1].Prompt != "second" {
				t.Fatalf("prompt %q", runs[1].Prompt)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("queued message never ran: %d runs", len(e.runs(th.ID)))
}

func TestOrchACPAskQuestion(t *testing.T) {
	cases := []struct {
		name string
		dec  func(qid string) approvalDecision
		want string
	}{
		{"answer", func(qid string) approvalDecision {
			return approvalDecision{Behavior: "allow", Answers: map[string]string{qid: "Mint"}}
		}, "picked o_b"},
		{"by question text", func(string) approvalDecision {
			return approvalDecision{Behavior: "allow", Answers: map[string]string{"Which flavour?": "Vanilla"}}
		}, "picked o_a"},
		{"skip", func(string) approvalDecision { return approvalDecision{Behavior: "deny"} }, "picked __ask_question_skip__"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newOrchEnv(t)
			e.acpSetup(e.m)
			d := e.acpPermRun("ask", "", func(a *Approval) {
				if a.Kind != "question" || a.ToolName != "AskUserQuestion" || len(a.Questions) != 1 {
					t.Fatalf("approval %+v", a)
				}
				q := a.Questions[0]
				opts, _ := q["options"].([]any)
				if q["question"] != "Which flavour?" || len(opts) != 2 || q["multiSelect"] != false {
					t.Fatalf("question %v", q)
				}
				qid, _ := q["id"].(string)
				e.decide(a.ID, c.dec(qid))
			})
			if got := agentText(d); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
			if len(d.Requests) != 1 || d.Requests[0].Kind != "question" {
				t.Fatalf("requests %+v", d.Requests)
			}
		})
	}
}

func TestOrchACPCreatePlan(t *testing.T) {
	cases := []struct {
		name string
		dec  approvalDecision
		want string
	}{
		{"accept", approvalDecision{Behavior: "allow"}, `"outcome":"accepted"`},
		{"reject", approvalDecision{Behavior: "deny", Message: "too big"}, `"reason":"too big"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newOrchEnv(t)
			e.acpSetup(e.m)
			d := e.acpPermRun("plan", "", func(a *Approval) {
				if a.Kind != "plan" || a.ToolName != "ExitPlanMode" || !strings.Contains(a.Plan, "1. do x") {
					t.Fatalf("approval %+v", a)
				}
				e.decide(a.ID, c.dec)
			})
			if got := agentText(d); !strings.Contains(got, c.want) {
				t.Fatalf("got %q want %q", got, c.want)
			}
			if len(d.Requests) != 1 || d.Requests[0].Kind != "plan" {
				t.Fatalf("requests %+v", d.Requests)
			}
		})
	}
}

func TestOrchACPAskQuestionExtension(t *testing.T) {
	cases := []struct {
		name string
		dec  approvalDecision
		want []string
	}{
		{"answer", approvalDecision{Behavior: "allow", Answers: map[string]string{"q1": "Mint", "Toppings?": "Nuts, Fudge, hot"}},
			[]string{`"outcome":"answered"`, `{"questionId":"q1","selectedOptionIds":["o_b"]}`, `{"questionId":"q2","selectedOptionIds":["t_a","t_b"]}`}},
		{"deny", approvalDecision{Behavior: "deny"}, []string{`"outcome":"skipped"`, `User skipped questions`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newOrchEnv(t)
			e.acpSetup(e.m)
			d := e.acpPermRun("ask2", "", func(a *Approval) {
				if a.Kind != "question" || len(a.Questions) != 2 || a.Questions[0]["multiSelect"] != false || a.Questions[1]["multiSelect"] != true {
					t.Fatalf("approval %+v", a)
				}
				e.decide(a.ID, c.dec)
			})
			got := agentText(d)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Fatalf("got %q lacks %s", got, w)
				}
			}
			if len(d.Requests) != 1 {
				t.Fatalf("requests %+v", d.Requests)
			}
		})
	}
}

func TestOrchACPTurnErrorText(t *testing.T) {
	cases := []struct {
		prompt, status string
		errItem        bool
	}{{"errtext", "failed", true}, {"errprose", "completed", false}, {"errmid", "completed", false}}
	for _, c := range cases {
		t.Run(c.prompt, func(t *testing.T) {
			e := newOrchEnv(t)
			e.acpSetup(e.m)
			th := e.createACP(c.prompt, "")
			e.waitRunEnd()
			d := e.detail(th.ID)
			if len(d.Runs) == 0 || d.Runs[len(d.Runs)-1].Status != c.status {
				t.Fatalf("runs %+v want %s", d.Runs, c.status)
			}
			has := false
			for _, it := range d.Items {
				if it.Kind == "error" && strings.HasPrefix(it.Text, "Error: [unauthenticated]") {
					has = true
				}
			}
			if has != c.errItem {
				t.Fatalf("error item %v want %v: %+v", has, c.errItem, d.Items)
			}
		})
	}
}

func TestOrchACPInitializeMetaAndModes(t *testing.T) {
	e := newOrchEnv(t)
	e.acpSetup(e.m, "ORCH_FAKE_ACP_CURSORMODES=1")
	e.createACP("hello", "ask")
	if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
		t.Fatalf("run %v", run)
	}
	var initParams struct {
		Meta map[string]any `json:"_meta"`
		Caps struct {
			Meta map[string]any `json:"_meta"`
		} `json:"clientCapabilities"`
	}
	foundInit := false
	for _, line := range strings.Split(e.fakeLog(), "\n") {
		raw, ok := strings.CutPrefix(line, "in ")
		if !ok {
			continue
		}
		var m rpcMsg
		if json.Unmarshal([]byte(raw), &m) == nil && m.Method == "initialize" {
			if err := json.Unmarshal(m.Params, &initParams); err != nil {
				t.Fatalf("unmarshal initialize params: %v", err)
			}
			foundInit = true
			break
		}
	}
	if !foundInit {
		t.Fatalf("initialize request not logged:\n%s", e.fakeLog())
	}
	for label, meta := range map[string]map[string]any{"params._meta": initParams.Meta, "clientCapabilities._meta": initParams.Caps.Meta} {
		if meta["parameterizedModelPicker"] != true || meta["subagents"] != true {
			t.Fatalf("%s flags mismatch: %+v", label, meta)
		}
	}
	if !strings.Contains(e.fakeLog(), `"method":"session/set_mode"`) || !strings.Contains(e.fakeLog(), `"modeId":"ask"`) {
		t.Fatalf("ask permissionMode did not call session/set_mode ask:\n%s", e.fakeLog())
	}
	for _, mode := range []string{"", "manual", "acceptEdits", "plan", "ask", "auto"} {
		th := &OThread{}
		if err := acpThreadOptions(th, orchCreate{PermissionMode: mode}); err != nil {
			t.Fatalf("acpThreadOptions(%q) failed: %v", mode, err)
		}
	}
	if err := acpThreadOptions(&OThread{}, orchCreate{PermissionMode: "bogus"}); err == nil {
		t.Fatal("expected bogus permissionMode to fail")
	}
	modeCases := []struct {
		mode  string
		avail []string
		want  string
		ok    bool
	}{
		{"ask", []string{"agent", "plan", "ask"}, "ask", true},
		{"auto", []string{"agent", "plan", "ask"}, "agent", true},
		{"auto", []string{"agent", "plan", "ask", "auto"}, "auto", true},
		{"acceptEdits", []string{"build", "plan"}, "build", true},
		{"manual", []string{"build", "plan"}, "build", true},
		{"plan", []string{"agent", "plan"}, "plan", true},
		{"plan", []string{"agent"}, "", false},
		{"ask", []string{"build", "plan"}, "build", true},
		{"bogus", []string{"agent", "plan", "ask"}, "", false},
	}
	for _, tc := range modeCases {
		got, ok := acpSessionModeID(tc.mode, tc.avail)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("acpSessionModeID(%q, %v) = (%q, %v), want (%q, %v)", tc.mode, tc.avail, got, ok, tc.want, tc.ok)
		}
	}
}

func TestOrchACPExtensionsUpdatesDiffAndFreeform(t *testing.T) {
	e := newOrchEnv(t)
	th := &OThread{
		ID: "ot_acp_ext1", Agent: "cursor", NativeID: "ses_ext1",
		Cwd: e.cwd, Title: "Initial", Status: "running", PermissionMode: "manual",
	}
	if err := e.store.write(func(tx *orchTx) error { return tx.putThread(th) }); err != nil {
		t.Fatal(err)
	}
	d := newACPDriver(orchBase{id: th.ID, m: e.m}, th)
	d.runID = "or_ext1"

	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	conn := &codexConn{stdin: pw, rpc2: true}
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	readReply := func() rpcMsg {
		t.Helper()
		if !sc.Scan() {
			t.Fatalf("pipe closed waiting for reply: %v", sc.Err())
		}
		var m rpcMsg
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("bad json reply: %v (%s)", err, sc.Text())
		}
		return m
	}
	waitAppr := func() *Approval {
		t.Helper()
		opened := e.wait("request.opened", nil)
		a := e.pending(field(opened, "request", "approvalId"))
		if a == nil {
			t.Fatalf("missing pending approval for %v", opened)
		}
		return a
	}

	// 1) cursor/update_todos (initial + partial merge preserving content).
	d.onRequest(conn, json.RawMessage(`1`), "cursor/update_todos", json.RawMessage(`{"todos":[{"id":"t1","content":"First","status":"in_progress"},{"id":"t2","content":"Second","status":"pending"}]}`))
	if m := readReply(); m.Error != nil || string(m.Result) != "{}" {
		t.Fatalf("cursor/update_todos reply: res=%s err=%+v", string(m.Result), m.Error)
	}
	d.onRequest(conn, json.RawMessage(`2`), "cursor/update_todos", json.RawMessage(`{"merge":true,"todos":[{"id":"t1","status":"completed"}]}`))
	if m := readReply(); m.Error != nil || string(m.Result) != "{}" {
		t.Fatalf("cursor/update_todos merge reply: res=%s err=%+v", string(m.Result), m.Error)
	}

	// 2) cursor/task (start + completion update preserving description, plus permission-option routing).
	d.onRequest(conn, json.RawMessage(`3`), "cursor/task", json.RawMessage(`{"toolCallId":"tk1","description":"Inspect auth","subagent_type":"explore"}`))
	if m := readReply(); m.Error != nil || !strings.Contains(string(m.Result), `"accepted"`) {
		t.Fatalf("cursor/task start reply: res=%s err=%+v", string(m.Result), m.Error)
	}
	d.onRequest(conn, json.RawMessage(`4`), "cursor/task", json.RawMessage(`{"toolCallId":"tk1","status":"completed","result":"checked handlers"}`))
	if m := readReply(); m.Error != nil || !strings.Contains(string(m.Result), `"accepted"`) {
		t.Fatalf("cursor/task update reply: res=%s err=%+v", string(m.Result), m.Error)
	}
	d.onRequest(conn, json.RawMessage(`5`), "cursor/task", json.RawMessage(`{"toolCallId":"tk2","description":"Run audit","subagentType":"generalPurpose","options":[{"optionId":"allow_once","name":"Allow","kind":"allow_once"},{"optionId":"reject_once","name":"Reject","kind":"reject_once"}]}`))
	aTask := waitAppr()
	if aTask.ToolName != "Task" {
		t.Fatalf("expected Task approval, got %+v", aTask)
	}
	e.decide(aTask.ID, approvalDecision{Behavior: "allow"})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil || !strings.Contains(string(m.Result), `"optionId":"allow_once"`) {
		t.Fatalf("cursor/task approval reply: res=%s err=%+v", string(m.Result), m.Error)
	}

	// 3) cursor/generate_image is a post-completion notification with filePath; records completed item without opening an approval.
	d.onRequest(conn, json.RawMessage(`6`), "cursor/generate_image", json.RawMessage(`{"toolCallId":"gi1","description":"App icon","filePath":"/w/icon.png","referenceImagePaths":["/w/ref.png"]}`))
	if m := readReply(); m.Error != nil {
		t.Fatalf("cursor/generate_image reply error: res=%s err=%+v", string(m.Result), m.Error)
	}

	// 4) handlePermission copies {type:"diff"} into a.Input["old_string"]/["new_string"]/["file_path"].
	diffParams := json.RawMessage(`{"toolCall":{"toolCallId":"ed1","title":"Edit file","kind":"edit","content":[{"type":"diff","path":"/w/main.go","oldText":"oldVal\n","newText":"newVal\nextra\n"}]},"options":[{"optionId":"allow_once","name":"Allow","kind":"allow_once"},{"optionId":"reject_once","name":"Reject","kind":"reject_once"}]}`)
	d.onRequest(conn, json.RawMessage(`9`), "session/request_permission", diffParams)
	aDiff := waitAppr()
	if aDiff.Input["file_path"] != "/w/main.go" || aDiff.Input["old_string"] != "oldVal\n" || aDiff.Input["new_string"] != "newVal\nextra\n" {
		t.Fatalf("handlePermission did not copy diff fields: %+v", aDiff.Input)
	}
	e.decide(aDiff.ID, approvalDecision{Behavior: "allow"})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil {
		t.Fatalf("handlePermission reply error: %+v", m.Error)
	}

	// 5) handleWrite reads existing file into old_string (capped at 512 KB) and ignores missing files.
	bigPath := filepath.Join(e.cwd, "big.txt")
	if err := os.WriteFile(bigPath, []byte(strings.Repeat("x", (600<<10))), 0o644); err != nil {
		t.Fatal(err)
	}
	writeParams, _ := json.Marshal(map[string]any{"path": bigPath, "content": "updated"})
	d.onRequest(conn, json.RawMessage(`10`), "fs/write_text_file", writeParams)
	aWrite := waitAppr()
	oldS, _ := aWrite.Input["old_string"].(string)
	if len(oldS) != acpOldCap || aWrite.Input["new_string"] != "updated" || aWrite.Input["file_path"] != bigPath {
		t.Fatalf("handleWrite big old_string len=%d want %d, input=%+v", len(oldS), acpOldCap, aWrite.Input)
	}
	e.decide(aWrite.ID, approvalDecision{Behavior: "allow"})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil {
		t.Fatalf("handleWrite reply error: %+v", m.Error)
	}
	newPath := filepath.Join(e.cwd, "brand_new.txt")
	newWriteParams, _ := json.Marshal(map[string]any{"path": newPath, "content": "fresh"})
	d.onRequest(conn, json.RawMessage(`11`), "fs/write_text_file", newWriteParams)
	aNewWrite := waitAppr()
	if aNewWrite.Input["old_string"] != "" || aNewWrite.Input["new_string"] != "fresh" {
		t.Fatalf("handleWrite missing file should yield empty old_string: %+v", aNewWrite.Input)
	}
	e.decide(aNewWrite.ID, approvalDecision{Behavior: "allow"})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil {
		t.Fatalf("handleWrite new file reply error: %+v", m.Error)
	}

	// 6) handleAskQuestion preserves metadata, defaults isOther=false when options exist, and forwards freeform-only answers via skipped.reason.
	askParams := json.RawMessage(`{"questions":[
		{"id":"q1","header":"Editor","prompt":"Favorite editor?","options":[{"id":"o1","label":"Vim","description":"Modal","preview":"**vim**"},{"id":"o2","label":"Emacs"}]},
		{"id":"q2","header":"Secret","prompt":"API token?","isOther":false,"isSecret":true,"allowMultiple":true,"options":[{"id":"t1","label":"Env"}]}
	]}`)
	d.onRequest(conn, json.RawMessage(`12`), "cursor/ask_question", askParams)
	aAsk := waitAppr()
	if len(aAsk.Questions) != 2 {
		t.Fatalf("expected 2 questions, got %+v", aAsk.Questions)
	}
	q0, q1 := aAsk.Questions[0], aAsk.Questions[1]
	opts0, _ := q0["options"].([]any)
	opt0, _ := opts0[0].(map[string]any)
	if q0["id"] != "q1" || q0["isOther"] != false || opt0["preview"] != "**vim**" || opt0["id"] != "o1" {
		t.Fatalf("q0 metadata not preserved: %+v", q0)
	}
	if q1["id"] != "q2" || q1["isOther"] != false || q1["isSecret"] != true {
		t.Fatalf("q1 metadata not preserved: %+v", q1)
	}
	e.decide(aAsk.ID, approvalDecision{Behavior: "allow", Answers: map[string]string{"q1": "Vim", "q2": "Env"}})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil ||
		!strings.Contains(string(m.Result), `"outcome":"answered"`) ||
		!strings.Contains(string(m.Result), `"selectedOptionIds":["o1"]`) ||
		!strings.Contains(string(m.Result), `"selectedOptionIds":["t1"]`) {
		t.Fatalf("handleAskQuestion answered reply mismatch: res=%s err=%+v", string(m.Result), m.Error)
	}
	d.onRequest(conn, json.RawMessage(`120`), "cursor/ask_question", json.RawMessage(`{"questions":[{"id":"q1","header":"Editor","prompt":"Favorite editor?","isOther":true,"options":[{"id":"o1","label":"Vim"}]}]}`))
	aAskFree := waitAppr()
	e.decide(aAskFree.ID, approvalDecision{Behavior: "allow", Answers: map[string]string{"q1": "Helix, with LSP"}})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil ||
		!strings.Contains(string(m.Result), `"outcome":"skipped"`) ||
		!strings.Contains(string(m.Result), `"reason":"Editor: Helix, with LSP"`) {
		t.Fatalf("handleAskQuestion freeform-only reply must carry text in skipped.reason: res=%s err=%+v", string(m.Result), m.Error)
	}

	// 7) handleCreatePlan surfaces plan + allowedPrompts and accepts nil or non-nil UpdatedInput.
	planParams := json.RawMessage(`{"name":"Migrate","plan":"1. Add schema\n2. Run tests","allowedPrompts":[{"tool":"Bash","prompt":"run go test"}]}`)
	d.onRequest(conn, json.RawMessage(`13`), "cursor/create_plan", planParams)
	aPlan1 := waitAppr()
	if !strings.Contains(aPlan1.Plan, "1. Add schema") || len(aPlan1.AllowedPrompts) != 1 || aPlan1.AllowedPrompts[0] != "Bash: run go test" {
		t.Fatalf("handleCreatePlan approval missing plan/allowedPrompts: %+v", aPlan1)
	}
	e.decide(aPlan1.ID, approvalDecision{Behavior: "allow", UpdatedInput: nil})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil || !strings.Contains(string(m.Result), `"accepted"`) {
		t.Fatalf("handleCreatePlan nil UpdatedInput reply: res=%s err=%+v", string(m.Result), m.Error)
	}
	d.onRequest(conn, json.RawMessage(`14`), "cursor/create_plan", planParams)
	aPlan2 := waitAppr()
	e.decide(aPlan2.ID, approvalDecision{Behavior: "allow", UpdatedInput: map[string]any{"plan": "1. Add schema"}, PlanMode: "acceptEdits"})
	e.wait("request.closed", nil)
	if m := readReply(); m.Error != nil || !strings.Contains(string(m.Result), `"accepted"`) {
		t.Fatalf("handleCreatePlan non-nil UpdatedInput reply: res=%s err=%+v", string(m.Result), m.Error)
	}
	if cur := e.mustThread(th.ID); cur.PermissionMode != "acceptEdits" {
		t.Fatalf("handleCreatePlan PlanMode not applied: %+v", cur)
	}

	// 8) onNotify: session_info_update, current_mode_update, config_option_update, available_commands_update, user_message_chunk.
	notify := func(u map[string]any) {
		b, _ := json.Marshal(map[string]any{"sessionId": th.NativeID, "update": u})
		d.onNotify(conn, "session/update", b)
	}
	notify(map[string]any{"sessionUpdate": "session_info_update", "title": "Synced Title"})
	notify(map[string]any{"sessionUpdate": "session_info_update", "title": "   "})
	notify(map[string]any{"sessionUpdate": "current_mode_update", "currentModeId": "ask"})
	modeEvt := e.wait("thread.updated", func(ev map[string]any) bool { return field(ev, "thread", "permissionMode") == "ask" })
	if field(modeEvt, "thread", "permissionMode") != "ask" {
		t.Fatalf("current_mode_update did not emit thread.updated: %v", modeEvt)
	}
	notify(map[string]any{"sessionUpdate": "config_option_update", "configOptions": []any{
		map[string]any{"id": "model", "category": "model", "currentValue": "composer-2.5"},
		map[string]any{"id": "effort", "category": "thought_level", "value": "high"},
	}})
	notify(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{map[string]any{"name": "/compact", "description": "Compact context"}}})
	notify(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "Steered follow-up"}})

	updated, err := e.store.Thread(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != "Synced Title" || updated.PermissionMode != "ask" || updated.Model != "composer-2.5" {
		t.Fatalf("thread not synced from onNotify: %+v", updated)
	}
	d.mu.Lock()
	nCmds := len(d.commands)
	effortVal := ""
	for _, opt := range d.configOptions {
		if opt.ID == "effort" {
			effortVal = opt.CurrentValue
		}
	}
	d.mu.Unlock()
	if nCmds != 1 || effortVal != "high" {
		t.Fatalf("commands=%d effort=%q", nCmds, effortVal)
	}
	det := e.detail(th.ID)
	hasPlan, hasTaskDone, hasImgDone, hasUserChunk, userMisclassified := false, false, false, false, false
	for _, it := range det.Items {
		if it.Kind == "plan" && strings.Contains(it.Text, "- [x] First") && strings.Contains(it.Text, "- [ ] Second") {
			hasPlan = true
		}
		if it.Command == "Task" && strings.Contains(it.Text, "explore: Inspect auth") && it.Status == "completed" && it.Output == "checked handlers" {
			hasTaskDone = true
		}
		if it.Command == "GenerateImage" && strings.Contains(it.Text, "App icon") && it.Output == "/w/icon.png" && it.Status == "completed" {
			hasImgDone = true
		}
		if it.Kind == "user" && strings.Contains(it.Text, "Steered follow-up") {
			hasUserChunk = true
		}
		if it.Kind == "agent" && strings.Contains(it.Text, "Steered follow-up") {
			userMisclassified = true
		}
	}
	if !hasPlan || !hasTaskDone || !hasImgDone || !hasUserChunk || userMisclassified {
		t.Fatalf("items mismatch plan=%v task=%v imgDone=%v user=%v badAgent=%v: %+v",
			hasPlan, hasTaskDone, hasImgDone, hasUserChunk, userMisclassified, det.Items)
	}

	// 9) acpDriver.send queues messages with image attachments while a turn runs.
	_ = e.store.write(func(tx *orchTx) error {
		cur, err := tx.thread(th.ID)
		if err != nil {
			return err
		}
		cur.Status = "running"
		return tx.putThread(cur)
	})
	e.m.queue = newQueueManager(e.store, orchQueueDriven{e.m}, &fakeQWatched{})
	e.m.agents.setImages("cursor", true)
	img := orchImage{OAttachment: OAttachment{ID: "up_0123456789abcdef", Mime: "image/png", Name: "shot.png"}}
	mode, err := d.send("check screenshot", []orchImage{img})
	if err != nil || mode != "queued" {
		t.Fatalf("send with image while running: mode=%q err=%v", mode, err)
	}
	qs, err := e.m.queue.List(th.ID)
	if err != nil || len(qs) != 1 || len(qs[0].Attachments) != 1 || qs[0].Attachments[0] != "up_0123456789abcdef" {
		t.Fatalf("queued image attachment missing: err=%v qs=%+v", err, qs)
	}
}

func (e *orchEnv) cursorACPSetup(m *OrchManager, extraEnv ...string) {
	e.t.Helper()
	reg := []acpAgent{{ID: "cursor", Name: "Fake Cursor ACP", Command: os.Args[0], Args: []string{"-test.run=^TestOrchFakeACPProcess$"}}}
	b, _ := json.Marshal(reg)
	if err := os.WriteFile(filepath.Join(e.dir, "acp-agents.json"), b, 0o644); err != nil {
		e.t.Fatal(err)
	}
	m.acpCommand = func(a acpAgent, th *OThread) (*exec.Cmd, error) {
		cmd := exec.Command(a.Command, a.Args...)
		cmd.Env = append(os.Environ(), append([]string{"ORCH_FAKE_ACP=1", "ORCH_FAKE_LOG=" + e.log, "ORCH_FAKE_ACP_DIR=" + e.dir}, extraEnv...)...)
		return cmd, nil
	}
	m.acpCancelGrace = 300 * time.Millisecond
	m.agents.version = func(string) string { return "cursor 1.0" }
	m.agents.listModels = func(string, string) []any { return nil }
}

func TestOrchCursorACPSessionLoadAndFallback(t *testing.T) {
	t.Run("session/load succeeds even when loadSession capability is false", func(t *testing.T) {
		e := newOrchEnv(t)
		e.cursorACPSetup(e.m, "ORCH_FAKE_ACP_LOAD=0", "ORCH_FAKE_ACP_CURSORMODES=1")
		if err := os.WriteFile(filepath.Join(e.dir, "sessions"), []byte("cli_ses_123\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		th, err := e.m.newThread(orchCreate{Agent: "cursor", Cwd: e.cwd, Prompt: "hello", PermissionMode: "manual"}, "cli_ses_123")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.m.insertOrDrop(th); err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.startThread(th.ID, "hello"); err != nil {
			t.Fatal(err)
		}
		if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
			t.Fatalf("run %v", run)
		}
		log := e.fakeLog()
		if !strings.Contains(log, `"method":"session/load"`) || !strings.Contains(log, `"sessionId":"cli_ses_123"`) {
			t.Fatalf("expected session/load for cli_ses_123:\n%s", log)
		}
		if strings.Contains(log, `"method":"session/new"`) {
			t.Fatalf("unexpected session/new when session/load succeeded:\n%s", log)
		}
		if cur := e.mustThread(th.ID); cur.NativeID != "cli_ses_123" {
			t.Fatalf("native id changed to %q", cur.NativeID)
		}
	})

	t.Run("session/load falls back to session/new on error", func(t *testing.T) {
		e := newOrchEnv(t)
		e.cursorACPSetup(e.m, "ORCH_FAKE_ACP_LOAD=0", "ORCH_FAKE_ACP_CURSORMODES=1")
		th, err := e.m.newThread(orchCreate{Agent: "cursor", Cwd: e.cwd, Prompt: "hello", PermissionMode: "manual"}, "missing_ses_999")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.m.insertOrDrop(th); err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.startThread(th.ID, "hello"); err != nil {
			t.Fatal(err)
		}
		if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
			t.Fatalf("run %v", run)
		}
		log := e.fakeLog()
		if !strings.Contains(log, `"method":"session/load"`) || !strings.Contains(log, `"method":"session/new"`) {
			t.Fatalf("expected session/load then fallback to session/new:\n%s", log)
		}
		if cur := e.mustThread(th.ID); cur.NativeID == "" || cur.NativeID == "missing_ses_999" {
			t.Fatalf("expected fresh session id after fallback, got %q", cur.NativeID)
		}
	})

	t.Run("cursorContinueACP passes raw CLI session id for session/load", func(t *testing.T) {
		e := newOrchEnv(t)
		e.cursorACPSetup(e.m, "ORCH_FAKE_ACP_LOAD=0", "ORCH_FAKE_ACP_CURSORMODES=1")
		raw := "cli_resume_42"
		if err := os.WriteFile(filepath.Join(e.dir, "sessions"), []byte(raw+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		if err := os.MkdirAll(filepath.Join(fakeHome, ".cursor", "chats", "ws1", raw), 0o755); err != nil {
			t.Fatal(err)
		}
		prevMgr, prevStore := orchMgr, store
		orchMgr = e.m
		store = NewStore()
		t.Cleanup(func() { orchMgr, store = prevMgr, prevStore })
		store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: raw, Cwd: e.cwd, HasCwd: true, State: StateCompleted, HasState: true})

		th, code, err := cursorContinueACP(raw, "continue work")
		if err != nil || code != http.StatusOK || th == nil {
			t.Fatalf("cursorContinueACP: code=%d err=%v th=%+v", code, err, th)
		}
		if run := e.waitRunEnd(); field(run, "run", "status") != "completed" {
			t.Fatalf("run %v", run)
		}
		log := e.fakeLog()
		if !strings.Contains(log, `"method":"session/load"`) || !strings.Contains(log, `"sessionId":"`+raw+`"`) {
			t.Fatalf("cursorContinueACP did not trigger session/load for %s:\n%s", raw, log)
		}
		if cur := e.mustThread(th.ID); cur.NativeID != raw {
			t.Fatalf("native id = %q want %q", cur.NativeID, raw)
		}
	})
}

func TestOrchACPQueuesFollowUpWithImages(t *testing.T) {
	e := newOrchEnv(t)
	e.acpSetup(e.m, "ORCH_FAKE_ACP_IMAGE=1")
	e.m.queue = newQueueManager(e.store, orchQueueDriven{e.m}, &fakeQWatched{})
	th := e.createACP("slow", "")
	e.wait("run.started", nil)
	img, err := e.m.SaveUpload(th.ID, "shot.png", bytes.NewReader(onePixelPNG))
	if err != nil {
		t.Fatal(err)
	}
	mode, err := e.m.SendWith(th.ID, "inspect image", []string{img.ID})
	if err != nil || mode != "queued" {
		t.Fatalf("SendWith while running: %q %v", mode, err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		runs := e.runs(th.ID)
		if len(runs) == 2 && runs[1].Status == "completed" {
			log := e.fakeLog()
			if !strings.Contains(log, `"inspect image"`) || !strings.Contains(log, `"type":"image"`) {
				t.Fatalf("queued image attachment dropped from session/prompt:\n%s", log)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("queued image turn never completed: %d runs", len(e.runs(th.ID)))
}

func seedACPSubagentDriver(t *testing.T, e *orchEnv) (*acpDriver, *codexConn, <-chan string) {
	t.Helper()
	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	runID := orchID("or_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: thID, Kind: "driven", Agent: "cursor", Title: "subagent-test",
			Cwd: e.cwd, PermissionMode: "manual", Status: "running", NativeID: "ses_parent",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tx.putRun(&ORun{ID: runID, ThreadID: thID, Index: 1, Prompt: "run subagents", Status: "running", StartedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	d := newACPDriver(orchBase{m: e.m, id: thID}, &OThread{ID: thID, NativeID: "ses_parent", Status: "running"})
	d.runID = runID
	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
	d.conn = conn
	replies := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			replies <- sc.Text()
		}
		close(replies)
	}()
	t.Cleanup(func() {
		close(conn.done)
		_ = w.Close()
		_ = r.Close()
	})
	return d, conn, replies
}

func TestOrchACPSubagentLifecycleAndIsolation(t *testing.T) {
	e := newOrchEnv(t)
	d, conn, replies := seedACPSubagentDriver(t, e)
	runID := d.runID

	notify := func(sessionID string, update map[string]any) {
		b, _ := json.Marshal(map[string]any{"sessionId": sessionID, "update": update})
		d.onNotify(conn, "session/update", b)
	}

	// Start a parent message chunk and parent tool before spawning a subagent.
	notify("ses_parent", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "parent intro"}})
	notify("ses_parent", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "ptc1", "title": "Read file", "kind": "read", "status": "in_progress"})
	notify("ses_parent", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "after tool"}})
	d.mu.Lock()
	parentChunkBefore := d.chunkID
	parentMsgChunksBefore := d.msgChunks
	d.mu.Unlock()
	if parentChunkBefore == "" {
		t.Fatal("expected parent chunkID to be open before child spawn")
	}

	// Spawn outer subagent with toolCallId metadata.
	notify("ses_parent", map[string]any{
		"sessionUpdate":     "subagent_spawned",
		"subagentSessionId": "ses_child_1",
		"name":              "Explorer",
		"task":              "Inspect auth middleware",
		"_meta": map[string]any{
			"cursor": map[string]any{
				"toolCallId": "tc_sub_1",
				"agentId":    "ag_1",
				"model":      "sonnet",
			},
		},
	})
	// Re-open a parent chunk to verify child updates never disturb it.
	notify("ses_parent", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "parent running"}})
	d.mu.Lock()
	parentChunkOpen := d.chunkID
	parentMsgChunksAfter := d.msgChunks
	parentToolsLen := len(d.tools)
	d.mu.Unlock()

	// Route child updates: thought, message, and tool call must stay isolated from parent state.
	notify("ses_child_1", map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "child thinking"}})
	notify("ses_child_1", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "found 3 files"}})
	notify("ses_child_1", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "ctc1", "title": "grep auth", "kind": "execute", "status": "in_progress", "rawInput": map[string]any{"command": "rg auth"}})
	notify("ses_child_1", map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "ctc1", "status": "completed", "rawOutput": map[string]any{"output": "auth.go"}})

	d.mu.Lock()
	if d.chunkID != parentChunkOpen {
		t.Fatalf("child updates mutated parent chunkID: got %q want %q", d.chunkID, parentChunkOpen)
	}
	if d.msgChunks != parentMsgChunksAfter {
		t.Fatalf("child updates mutated parent msgChunks: got %d want %d", d.msgChunks, parentMsgChunksAfter)
	}
	if len(d.tools) != parentToolsLen || d.tools["ctc1"] != nil {
		t.Fatalf("child tool leaked into parent d.tools: %+v", d.tools)
	}
	sub1 := d.subagents["ses_child_1"]
	if sub1 == nil || sub1.tools["ctc1"] == nil || sub1.thought.String() != "child thinking" || sub1.text.String() != "found 3 files" {
		t.Fatalf("child state mismatch: %+v", sub1)
	}
	d.mu.Unlock()
	if parentMsgChunksAfter <= parentMsgChunksBefore {
		t.Fatalf("expected parent msgChunks to advance")
	}

	// Spawn nested grandchild subagent without toolCallId (uses fallback .sub.<id>).
	notify("ses_child_1", map[string]any{
		"sessionUpdate":     "subagent_spawned",
		"subagentSessionId": "ses_grandchild_1",
		"name":              "DeepSearch",
		"task":              "Check token parser",
	})
	d.mu.Lock()
	if d.chunkID != parentChunkOpen {
		t.Fatalf("nested subagent spawn mutated parent chunkID: got %q want %q", d.chunkID, parentChunkOpen)
	}
	grand := d.subagents["ses_grandchild_1"]
	d.mu.Unlock()
	if grand == nil || grand.parentSessionID != "ses_child_1" || grand.itemID != runID+".sub.ses_grandchild_1" || grand.parentItemID != runID+".task.tc_sub_1" {
		t.Fatalf("grandchild registration mismatch: %+v", grand)
	}

	// Child session/request_permission tracks tool in child.tools and attaches subagent metadata.
	permParams, _ := json.Marshal(map[string]any{
		"sessionId": "ses_child_1",
		"toolCall": map[string]any{
			"toolCallId": "ctc_perm",
			"title":      "Run tests",
			"kind":       "execute",
			"status":     "pending",
			"rawInput":   map[string]any{"command": "go test ./..."},
		},
		"options": []map[string]any{
			{"optionId": "allow_once", "name": "Allow", "kind": "allow_once"},
			{"optionId": "reject_once", "name": "Deny", "kind": "reject_once"},
		},
	})
	go d.handlePermission(conn, json.RawMessage(`41`), permParams)
	a := waitPendingParityApproval(t, e.appr)
	if a.Input["subagentName"] != "Explorer" || a.Input["subagentTask"] != "Inspect auth middleware" || a.Input["subagentSessionId"] != "ses_child_1" {
		t.Fatalf("subagent approval metadata missing: %+v", a.Input)
	}
	d.mu.Lock()
	if d.tools["ctc_perm"] != nil || sub1.tools["ctc_perm"] == nil {
		t.Fatalf("child permission tool not isolated: parent=%v child=%v", d.tools["ctc_perm"], sub1.tools["ctc_perm"])
	}
	d.mu.Unlock()
	if _, _, err := e.appr.decide(a.ID, approvalDecision{Behavior: "allow"}); err != nil {
		t.Fatalf("failed to decide child approval: %v", err)
	}
	reply := readParityReply(t, replies)
	out, _ := reply["outcome"].(map[string]any)
	if out["optionId"] != "allow_once" {
		t.Fatalf("unexpected child permission reply: %+v", reply)
	}

	// Object subagentType in cursor/task decodes cleanly and merges completion into matching subagent item.
	taskParams, _ := json.Marshal(map[string]any{
		"toolCallId":   "tc_sub_1",
		"description":  "Inspect auth middleware",
		"subagentType": map[string]any{"custom": "my-agent"},
		"status":       "completed",
		"result":       "All auth checks passed",
	})
	d.handleTask(conn, json.RawMessage(`42`), taskParams)
	taskReply := readParityReply(t, replies)
	if taskReply == nil {
		t.Fatal("expected valid cursor/task reply for object subagentType")
	}

	// Finalize grandchild with cancelled state and verify item status is failed.
	notify("ses_child_1", map[string]any{
		"sessionUpdate":     "subagent_state_update",
		"subagentSessionId": "ses_grandchild_1",
		"state":             "cancelled",
	})

	det, err := e.store.ThreadDetail(d.id)
	if err != nil {
		t.Fatal(err)
	}
	items := map[string]OItem{}
	for _, it := range det.Items {
		items[it.ID] = it
	}
	itSub1, ok := items[runID+".task.tc_sub_1"]
	if !ok || itSub1.Kind != "task" || itSub1.Status != "completed" || !strings.Contains(itSub1.Text, "my-agent") || itSub1.Output != "All auth checks passed" {
		t.Fatalf("subagent 1 item mismatch: %+v", itSub1)
	}
	itChildTool, ok := items[runID+".task.tc_sub_1.t.ctc1"]
	if !ok || itChildTool.ParentID != runID+".task.tc_sub_1" || itChildTool.Status != "completed" {
		t.Fatalf("child tool item mismatch: %+v", itChildTool)
	}
	itGrand, ok := items[runID+".sub.ses_grandchild_1"]
	if !ok || itGrand.Kind != "task" || itGrand.ParentID != runID+".task.tc_sub_1" || itGrand.Status != "failed" {
		t.Fatalf("grandchild item mismatch: %+v", itGrand)
	}

	// Also verify subagent_state_update finalizes disconnected / failed / completed cleanly.
	notify("ses_parent", map[string]any{
		"sessionUpdate":     "subagent_spawned",
		"subagentSessionId": "ses_child_2",
		"name":              "Verifier",
		"task":              "Run lint",
	})
	notify("ses_child_2", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "lint ok"}})
	notify("ses_parent", map[string]any{
		"sessionUpdate":     "subagent_state_update",
		"subagentSessionId": "ses_child_2",
		"state":             "completed",
	})
	det2, err := e.store.ThreadDetail(d.id)
	if err != nil {
		t.Fatal(err)
	}
	found2 := false
	for _, it := range det2.Items {
		if it.ID == runID+".sub.ses_child_2" {
			found2 = true
			if it.Status != "completed" || !strings.Contains(it.Output, "lint ok") {
				t.Fatalf("subagent 2 completion mismatch: %+v", it)
			}
		}
	}
	if !found2 {
		t.Fatal("subagent 2 item not found")
	}
}

func TestACPSubagentToolCallIDCollisionAndLocationRace(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now().UnixMilli()
	thID := orchID("ot_")
	runID := orchID("or_")
	if err := e.store.write(func(tx *orchTx) error {
		if err := tx.putThread(&OThread{
			ID: thID, Kind: "driven", Agent: "cursor", Title: "acp-nested",
			Cwd: e.cwd, Status: "running", NativeID: "ses_root",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tx.putRun(&ORun{ID: runID, ThreadID: thID, Index: 1, Prompt: "nested", Status: "running", StartedAt: now})
	}); err != nil {
		t.Fatal(err)
	}

	r, w := io.Pipe()
	conn := &codexConn{stdin: w, done: make(chan struct{}), pending: map[int64]chan rpcMsg{}, rpc2: true}
	d := newACPDriver(orchBase{m: e.m, id: thID}, &OThread{ID: thID, NativeID: "ses_root", Status: "running"})
	d.conn = conn
	d.runID = runID
	replies := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			replies <- sc.Text()
		}
		close(replies)
	}()
	t.Cleanup(func() { close(conn.done); _ = w.Close(); _ = r.Close() })

	notify := func(sessionID string, update map[string]any) {
		raw, _ := json.Marshal(map[string]any{"sessionId": sessionID, "update": update})
		d.onNotify(conn, "session/update", raw)
	}

	// Parent and child both reuse toolCallId "call_001".
	notify("ses_root", map[string]any{
		"sessionUpdate":     "subagent_spawned",
		"subagentSessionId": "ses_child_a",
		"name":              "ParentWorker",
		"task":              "Top task",
		"_meta":             map[string]any{"cursor": map[string]any{"toolCallId": "call_001"}},
	})
	notify("ses_child_a", map[string]any{
		"sessionUpdate":     "subagent_spawned",
		"subagentSessionId": "ses_grand_a",
		"name":              "NestedWorker",
		"task":              "Nested task",
		"_meta":             map[string]any{"cursor": map[string]any{"toolCallId": "call_001"}},
	})

	d.mu.Lock()
	childSub := d.subagents["ses_child_a"]
	grandSub := d.subagents["ses_grand_a"]
	d.mu.Unlock()
	if childSub == nil || grandSub == nil {
		t.Fatalf("missing subagents: child=%v grand=%v", childSub, grandSub)
	}
	wantChildID := runID + ".task.call_001"
	wantGrandID := runID + ".task.ses_child_a.call_001"
	if childSub.itemID != wantChildID || childSub.parentItemID != "" {
		t.Fatalf("child subagent mismatch: %+v", childSub)
	}
	if grandSub.itemID != wantGrandID || grandSub.parentItemID != wantChildID || grandSub.itemID == grandSub.parentItemID {
		t.Fatalf("grandchild subagent mismatch: %+v", grandSub)
	}

	// cursor/task from child session updates ONLY grandchild and never collides with parent task.
	childTaskParams, _ := json.Marshal(map[string]any{
		"sessionId":   "ses_child_a",
		"toolCallId":  "call_001",
		"description": "Nested task",
		"status":      "completed",
		"result":      "grandchild done",
	})
	d.handleTask(conn, json.RawMessage(`51`), childTaskParams)
	_ = readParityReply(t, replies)

	detMid, err := e.store.ThreadDetail(d.id)
	if err != nil {
		t.Fatal(err)
	}
	midItems := map[string]OItem{}
	for _, it := range detMid.Items {
		midItems[it.ID] = it
	}
	if it := midItems[wantGrandID]; it.Status != "completed" || it.Output != "grandchild done" || it.ParentID != wantChildID || it.ParentID == it.ID {
		t.Fatalf("grandchild item mismatch after child cursor/task: %+v", it)
	}
	if it := midItems[wantChildID]; it.Status != "started" || it.Output != "" || it.ParentID != "" {
		t.Fatalf("parent task was clobbered by child cursor/task: %+v", it)
	}

	// cursor/task from parent session updates ONLY parent task.
	parentTaskParams, _ := json.Marshal(map[string]any{
		"sessionId":   "ses_root",
		"toolCallId":  "call_001",
		"description": "Top task",
		"status":      "completed",
		"result":      "parent child done",
	})
	d.handleTask(conn, json.RawMessage(`52`), parentTaskParams)
	_ = readParityReply(t, replies)

	detEnd, err := e.store.ThreadDetail(d.id)
	if err != nil {
		t.Fatal(err)
	}
	endItems := map[string]OItem{}
	for _, it := range detEnd.Items {
		endItems[it.ID] = it
	}
	if it := endItems[wantChildID]; it.Status != "completed" || it.Output != "parent child done" || it.ParentID != "" {
		t.Fatalf("parent task item mismatch: %+v", it)
	}
	if it := endItems[wantGrandID]; it.Output != "grandchild done" || it.ParentID != wantChildID {
		t.Fatalf("grandchild item modified by parent cursor/task: %+v", it)
	}

	// Concurrent snapshot + location merges on both parent and child tools must be race-free.
	kind := "read"
	status := "in_progress"
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				title := fmt.Sprintf("read-%d-%d", worker, i)
				tc := &acpToolCall{
					ToolCallID: "shared_loc_tc",
					Title:      &title,
					Kind:       &kind,
					Status:     &status,
					Locations: []struct {
						Path string `json:"path"`
					}{
						{Path: fmt.Sprintf("file_%d_%d.go", worker, i)},
						{Path: fmt.Sprintf("other_%d.go", i)},
					},
				}
				pSnap := d.toolUpdate(runID, tc)
				_ = acpToolItem(pSnap, d.id, runID, e.cwd)
				cSnap := d.childToolUpdate(childSub, runID, tc)
				_ = acpToolItem(cSnap, d.id, runID, e.cwd)
			}
		}(g)
	}
	wg.Wait()
}
