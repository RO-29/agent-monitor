package main

import (
	"os"
	"path/filepath"
	"strings"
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
	if code, out := postJSON(t, base+"/mode", `{"value":"ask"}`); code != 200 || field(out, "thread", "permissionMode") != "manual" {
		t.Fatalf("ask: %d %v", code, out)
	}
	log := e.fakeLog()
	for _, want := range []string{`"method":"session/set_mode"`, `"modeId":"plan"`, `"modeId":"ask"`, `"method":"session/set_model"`, `"modelId":"m2"`} {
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
