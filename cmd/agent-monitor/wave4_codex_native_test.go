package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestWave4FakeCodexNativeProcess simulates Codex 0.178.0 app-server for native RPC and event tests.
func TestWave4FakeCodexNativeProcess(t *testing.T) {
	if os.Getenv("WAVE4_FAKE_CODEX") != "1" {
		t.Skip("helper process")
	}
	runWave4FakeCodex()
	os.Exit(0)
}

type wave4FakeCodex struct {
	in         chan rpcMsg
	out        *json.Encoder
	log        *os.File
	thread     string
	title      string
	archived   bool
	turns      int
	queue      []map[string]any
	nextQID    int
	lastDenied string
}

func runWave4FakeCodex() {
	f := &wave4FakeCodex{
		in:     make(chan rpcMsg, 128),
		out:    json.NewEncoder(os.Stdout),
		thread: "thr_wave4_1",
	}
	if p := os.Getenv("WAVE4_FAKE_LOG"); p != "" {
		f.log, _ = os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var m rpcMsg
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				if f.log != nil {
					fmt.Fprintf(f.log, "%s %s\n", m.Method, string(m.Params))
				}
				f.in <- m
			}
		}
		close(f.in)
	}()
	for m := range f.in {
		f.handle(m)
	}
}

func (f *wave4FakeCodex) send(v map[string]any) { _ = f.out.Encode(v) }

func (f *wave4FakeCodex) notify(method string, params map[string]any) {
	if _, ok := params["threadId"]; !ok {
		params["threadId"] = f.thread
	}
	f.send(map[string]any{"method": method, "params": params})
}

func (f *wave4FakeCodex) waitFor(match func(rpcMsg) bool) rpcMsg {
	for m := range f.in {
		if match(m) {
			return m
		}
		f.handle(m)
	}
	os.Exit(0)
	return rpcMsg{}
}

func (f *wave4FakeCodex) handle(m rpcMsg) {
	var p map[string]any
	_ = json.Unmarshal(m.Params, &p)
	reply := func(res any) { f.send(map[string]any{"id": m.ID, "result": res}) }
	switch m.Method {
	case "initialize":
		reply(map[string]any{"userAgent": "codex-cli/0.178.0", "platformOs": "macos"})
	case "initialized":
	case "thread/start":
		reply(map[string]any{"thread": map[string]any{"id": f.thread}, "model": "gpt-5.4", "cwd": p["cwd"]})
	case "thread/resume":
		if tid, _ := p["threadId"].(string); tid != "" {
			f.thread = tid
		}
		reply(map[string]any{"thread": map[string]any{"id": f.thread}, "model": "gpt-5.4"})
	case "thread/queue/add":
		if code := os.Getenv("WAVE4_REJECT_QUEUE"); code != "" {
			f.send(map[string]any{"id": m.ID, "error": map[string]any{"code": json.Number(code), "message": "rejected"}})
			return
		}
		f.nextQID++
		qid := fmt.Sprintf("q_%d", f.nextQID)
		sub := map[string]any{
			"id":                  qid,
			"clientUserMessageId": p["clientUserMessageId"],
			"input":               p["input"],
		}
		f.queue = append(f.queue, sub)
		switch os.Getenv("WAVE4_DROP_QUEUE_REPLY") {
		case "timeout":
			return
		case "disconnect":
			os.Exit(0)
		}
		f.notify("thread/queue/changed", map[string]any{"count": len(f.queue)})
		reply(map[string]any{"queuedSubmission": sub})
	case "thread/queue/list":
		reply(map[string]any{"data": f.queue, "nextCursor": nil})
	case "thread/queue/update":
		id, _ := p["queuedSubmissionId"].(string)
		var updated map[string]any
		for _, it := range f.queue {
			if it["id"] == id {
				it["input"] = p["input"]
				updated = it
				break
			}
		}
		f.notify("thread/queue/changed", map[string]any{"count": len(f.queue)})
		reply(map[string]any{"queuedSubmission": updated})
	case "thread/queue/delete":
		id, _ := p["queuedSubmissionId"].(string)
		deleted := false
		kept := make([]map[string]any, 0, len(f.queue))
		for _, it := range f.queue {
			if it["id"] == id {
				deleted = true
				continue
			}
			kept = append(kept, it)
		}
		f.queue = kept
		f.notify("thread/queue/changed", map[string]any{"count": len(f.queue)})
		reply(map[string]any{"deleted": deleted})
	case "thread/queue/reorder":
		rawIDs, _ := p["queuedSubmissionIds"].([]any)
		byID := map[string]map[string]any{}
		for _, it := range f.queue {
			byID[fmt.Sprint(it["id"])] = it
		}
		reordered := make([]map[string]any, 0, len(rawIDs))
		for _, raw := range rawIDs {
			if it, ok := byID[fmt.Sprint(raw)]; ok {
				reordered = append(reordered, it)
			}
		}
		f.queue = reordered
		f.notify("thread/queue/changed", map[string]any{"count": len(f.queue)})
		reply(map[string]any{})
	case "thread/queue/start":
		f.turns++
		turnID := fmt.Sprintf("turn_q_%d", f.turns)
		if len(f.queue) > 0 {
			f.queue = f.queue[1:]
		}
		reply(map[string]any{"turn": map[string]any{"id": turnID, "status": "inProgress"}})
	case "thread/fork":
		reply(map[string]any{
			"thread":        map[string]any{"id": f.thread + "_fork"},
			"model":         "gpt-5.4",
			"modelProvider": "openai",
			"cwd":           "/tmp/work",
		})
	case "thread/revert":
		reply(map[string]any{
			"thread":               map[string]any{"id": f.thread},
			"turnsBackwardsCursor": "cur_turns_1",
			"itemsBackwardsCursor": "cur_items_1",
		})
	case "thread/rollback":
		reply(map[string]any{"thread": map[string]any{"id": f.thread}})
	case "review/start":
		f.turns++
		reply(map[string]any{
			"reviewThreadId": f.thread,
			"turn":           map[string]any{"id": fmt.Sprintf("turn_rev_%d", f.turns), "status": "inProgress"},
		})
	case "turn/settings/update":
		reply(map[string]any{"status": "applied"})
	case "model/list":
		reply(map[string]any{
			"data": []any{
				map[string]any{
					"id":                        "gpt-5.4",
					"model":                     "gpt-5.4",
					"displayName":               "GPT-5.4",
					"isDefault":                 true,
					"defaultReasoningEffort":    "medium",
					"supportedReasoningEfforts": []any{"low", "medium", "high", "xhigh"},
				},
			},
			"nextCursor": nil,
		})
	case "skills/list":
		reply(map[string]any{
			"data": []any{
				map[string]any{
					"cwd": "/tmp/work",
					"skills": []any{
						map[string]any{"name": "review-diff", "description": "Audit patch", "path": "/tmp/skills/review", "enabled": true},
					},
				},
			},
		})
	case "mcpServerStatus/list":
		reply(map[string]any{
			"data": []any{
				map[string]any{
					"name":       "docs",
					"authStatus": "authenticated",
					"httpUrl":    "https://mcp.example.test",
					"tools":      map[string]any{"search": map[string]any{}, "read": map[string]any{}},
					"resources":  []any{map[string]any{"uri": "doc://1"}},
				},
			},
			"nextCursor": nil,
		})
	case "hooks/list":
		reply(map[string]any{
			"data": []any{
				map[string]any{
					"cwd": "/tmp/work",
					"hooks": []any{
						map[string]any{"event": "PreToolUse", "handlerType": "command", "command": "/tmp/hook.sh", "enabled": true},
					},
				},
			},
		})
	case "thread/backgroundTerminals/clean":
		reply(map[string]any{})
	case "thread/attachment/add":
		reply(map[string]any{
			"outcome": "created",
			"attachment": map[string]any{
				"id":             "att_1",
				"attachmentType": p["attachmentType"],
				"identityKey":    p["identityKey"],
				"payload":        p["payload"],
				"createdAt":      1734300000,
			},
		})
	case "thread/approveGuardianDeniedAction":
		f.lastDenied = string(m.Params)
		reply(map[string]any{})
	case "thread/archive":
		f.archived = true
		reply(map[string]any{})
	case "thread/unarchive":
		f.archived = false
		reply(map[string]any{})
	case "thread/name/set":
		f.title, _ = p["name"].(string)
		reply(map[string]any{})
	case "turn/start":
		f.turns++
		turn := fmt.Sprintf("turn_%d", f.turns)
		reply(map[string]any{"turn": map[string]any{"id": turn, "items": []any{}, "status": "inProgress"}})
		text := p["input"].([]any)[0].(map[string]any)["text"].(string)
		f.scenario(turn, text)
	default:
		if m.Method != "" && len(m.ID) > 0 {
			reply(map[string]any{})
		}
	}
}

func (f *wave4FakeCodex) agent(turn, id, text string) {
	f.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"type": "agentMessage", "id": id, "text": ""}})
	f.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"type": "agentMessage", "id": id, "text": text}})
}

func (f *wave4FakeCodex) done(turn, status string) {
	f.notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "items": []any{}, "status": status}})
}

func (f *wave4FakeCodex) scenario(turn, text string) {
	f.notify("turn/started", map[string]any{"turn": map[string]any{"id": turn, "items": []any{}, "status": "inProgress"}})
	switch text {
	case "plan_impl":
		f.notify("turn/plan/updated", map[string]any{
			"turnId":      turn,
			"explanation": "Rollout sequence",
			"plan": []any{
				map[string]any{"step": "Add helper", "status": "pending"},
				map[string]any{"step": "Add tests", "status": "pending"},
			},
		})
		f.send(map[string]any{
			"id":     "plan-req-1",
			"method": "item/plan/requestImplementation",
			"params": map[string]any{
				"threadId": f.thread,
				"turnId":   turn,
				"itemId":   "plan_1",
				"title":    "Ready to build",
			},
		})
		resp := f.waitFor(func(m rpcMsg) bool { return m.Method == "" && string(m.ID) == `"plan-req-1"` })
		f.notify("serverRequest/resolved", map[string]any{"requestId": "plan-req-1"})
		f.agent(turn, "m_plan", string(resp.Result))
		f.done(turn, "completed")
	case "option_picker":
		f.send(map[string]any{
			"id":     "opt-req-1",
			"method": "item/tool/requestOptionPicker",
			"params": map[string]any{
				"threadId":      f.thread,
				"turnId":        turn,
				"itemId":        "pick_1",
				"header":        "Target",
				"prompt":        "Choose deployment mode",
				"allowFreeform": true,
				"options": []any{
					map[string]any{"id": "opt_canary", "label": "Canary", "description": "10% traffic"},
					map[string]any{"id": "opt_full", "label": "Full", "description": "100% traffic"},
				},
			},
		})
		resp := f.waitFor(func(m rpcMsg) bool { return m.Method == "" && string(m.ID) == `"opt-req-1"` })
		f.notify("serverRequest/resolved", map[string]any{"requestId": "opt-req-1"})
		f.agent(turn, "m_opt", string(resp.Result))
		f.done(turn, "completed")
	case "notifications":
		f.notify("turn/diff/updated", map[string]any{
			"turnId": turn,
			"diff":   "--- a/main.go\n+++ b/main.go\n@@ -1 +1,2 @@\n-old\n+new\n+added\n",
		})
		f.notify("turn/plan/updated", map[string]any{
			"turnId":      turn,
			"explanation": "Execution plan",
			"plan": []any{
				map[string]any{"step": "Step one", "status": "completed"},
				map[string]any{"step": "Step two", "status": "inProgress"},
			},
		})
		f.notify("item/started", map[string]any{
			"turnId": turn,
			"item":   map[string]any{"type": "fileChange", "id": "fc_1", "status": "inProgress"},
		})
		f.notify("item/fileChange/patchUpdated", map[string]any{
			"turnId": turn,
			"itemId": "fc_1",
			"changes": []any{
				map[string]any{"path": "main.go", "kind": map[string]any{"type": "update"}, "diff": "@@\n-a\n+b\n+c\n"},
			},
		})
		f.notify("item/autoApprovalReview/started", map[string]any{
			"turnId":       turn,
			"reviewId":     "rev_guard_1",
			"targetItemId": "cmd_1",
			"startedAtMs":  1734300001000,
			"action":       map[string]any{"type": "command", "command": "rm -rf build", "cwd": "/tmp/work", "source": "shell"},
			"review":       map[string]any{"status": "inProgress"},
		})
		f.notify("item/autoApprovalReview/completed", map[string]any{
			"turnId":         turn,
			"reviewId":       "rev_guard_1",
			"targetItemId":   "cmd_1",
			"startedAtMs":    1734300001000,
			"completedAtMs":  1734300002000,
			"decisionSource": "agent",
			"action":         map[string]any{"type": "command", "command": "rm -rf build", "cwd": "/tmp/work", "source": "shell"},
			"review":         map[string]any{"status": "denied", "riskLevel": "high", "rationale": "Recursive delete", "userAuthorization": "low"},
		})
		f.notify("thread/queue/changed", map[string]any{"count": 2})
		f.notify("thread/tokenUsage/updated", map[string]any{
			"turnId": turn,
			"tokenUsage": map[string]any{
				"modelContextWindow": 200000,
				"total":              map[string]any{"inputTokens": 500, "cachedInputTokens": 200, "cacheWriteInputTokens": 50, "outputTokens": 100, "reasoningOutputTokens": 40, "totalTokens": 600},
				"last":               map[string]any{"inputTokens": 500, "cachedInputTokens": 200, "outputTokens": 100},
			},
		})
		f.notify("codex/event/collab_agent_spawn_begin", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "sc_1", "sender_thread_id": f.thread, "prompt": "Audit tests"},
		})
		f.notify("codex/event/collab_agent_spawn_end", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "sc_1", "sender_thread_id": f.thread, "new_thread_id": "thr_sub_1", "new_agent_nickname": "Scout", "new_agent_role": "explorer", "status": "running"},
		})
		f.notify("codex/event/collab_agent_interaction_begin", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "ic_1", "receiver_thread_id": "thr_sub_1", "prompt": "Check edge case"},
		})
		f.notify("codex/event/collab_agent_interaction_end", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "ic_1", "receiver_thread_id": "thr_sub_1", "status": "completed"},
		})
		f.notify("codex/event/collab_waiting_begin", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "wc_1", "receiver_thread_ids": []any{"thr_sub_1"}},
		})
		f.notify("codex/event/collab_waiting_end", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "wc_1", "receiver_thread_ids": []any{"thr_sub_1"}, "status": "completed"},
		})
		f.notify("codex/event/collab_resume_begin", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "rc_1", "receiver_thread_id": "thr_sub_1"},
		})
		f.notify("codex/event/collab_resume_end", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "rc_1", "receiver_thread_id": "thr_sub_1", "status": "running"},
		})
		f.notify("codex/event/collab_close_begin", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "cc_1", "receiver_thread_id": "thr_sub_1"},
		})
		f.notify("codex/event/collab_close_end", map[string]any{
			"turnId": turn,
			"msg":    map[string]any{"call_id": "cc_1", "receiver_thread_id": "thr_sub_1", "status": "completed"},
		})
		f.notify("item/completed", map[string]any{
			"turnId": turn,
			"item": map[string]any{
				"type":          "subAgentActivity",
				"id":            "sa_1",
				"kind":          "started",
				"agentThreadId": "thr_sub_1",
				"agentNickname": "Scout",
				"agentRole":     "explorer",
				"status":        "completed",
			},
		})
		f.agent(turn, "m_done", "all-events-emitted")
		f.done(turn, "completed")
	default:
		f.agent(turn, "m1", "ok:"+text)
		f.done(turn, "completed")
	}
}

func newWave4CodexEnv(t *testing.T) (*orchEnv, string) {
	t.Helper()
	e := newOrchEnv(t)
	logPath := filepath.Join(e.dir, "wave4-fake.log")
	e.m.command = func(th *OThread, extra []string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWave4FakeCodexNativeProcess$")
		cmd.Env = append(os.Environ(), "WAVE4_FAKE_CODEX=1", "WAVE4_FAKE_LOG="+logPath)
		return cmd
	}
	return e, logPath
}

func TestWave4CodexDesktopSQLiteFixtures(t *testing.T) {
	codexHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(codexHome, "sqlite"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Missing DBs must return empty snapshots without error.
	if st, err := readCodexStateDB(codexHome); err != nil || len(st.Threads) != 0 {
		t.Fatalf("missing state_5.sqlite: %v %+v", err, st)
	}
	if dk, err := readCodexDesktopDB(codexHome); err != nil || len(dk.Catalog) != 0 {
		t.Fatalf("missing codex.db: %v %+v", err, dk)
	}
	if q, err := readCodexQueuedItems(codexHome, "t1"); err != nil || len(q) != 0 {
		t.Fatalf("missing queue_1.sqlite: %v %+v", err, q)
	}
	if h, err := readCodexThreadHistorySummary(codexHome, "t1"); err != nil || h.TurnCount != 0 {
		t.Fatalf("missing thread_history_1.sqlite: %v %+v", err, h)
	}

	// Populate state_5.sqlite fixture.
	stateDB, err := sql.Open("sqlite", filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE threads (
			id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
			source TEXT NOT NULL, thread_source TEXT, originator TEXT, cli_version TEXT NOT NULL DEFAULT '',
			cwd TEXT NOT NULL, title TEXT NOT NULL, name TEXT, sandbox_policy TEXT NOT NULL, approval_mode TEXT NOT NULL,
			model TEXT, reasoning_effort TEXT, archived INTEGER NOT NULL DEFAULT 0, is_pinned INTEGER NOT NULL DEFAULT 0,
			thread_section_id TEXT, project_id TEXT, git_branch TEXT, tokens_used INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE thread_spawn_edges (parent_thread_id TEXT NOT NULL, child_thread_id TEXT NOT NULL PRIMARY KEY, status TEXT NOT NULL)`,
		`CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, metadata TEXT NOT NULL DEFAULT '{}', position INTEGER NOT NULL, created_at_ms INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL)`,
		`CREATE TABLE project_roots (project_id TEXT NOT NULL, position INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY (project_id, position))`,
		`CREATE TABLE thread_attachments (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, attachment_type TEXT NOT NULL, identity_key TEXT NOT NULL, payload TEXT NOT NULL, created_at INTEGER NOT NULL)`,
		`INSERT INTO projects VALUES('proj_1', 'Core', '{"color":"blue"}', 0, 1000, 2000)`,
		`INSERT INTO project_roots VALUES('proj_1', 0, '/tmp/core')`,
		`INSERT INTO threads VALUES('thr_1', '/tmp/r1.jsonl', 1734300000, 1734300500, 'cli', 'local', 'codex-desktop', '0.178.0', '/tmp/core', 'Fix parser', 'parser-fix', 'workspace-write', 'on-request', 'gpt-5.4', 'high', 0, 1, 'sec_1', 'proj_1', 'feat/parser', 4200)`,
		`INSERT INTO thread_spawn_edges VALUES('thr_1', 'thr_child_1', 'completed')`,
		`INSERT INTO thread_attachments VALUES('att_1', 'thr_1', 'worktree', '/tmp/wt-1', '{"path":"/tmp/wt-1"}', 1734300100)`,
	} {
		if _, err := stateDB.Exec(stmt); err != nil {
			t.Fatalf("state_5 exec %q: %v", stmt, err)
		}
	}
	_ = stateDB.Close()

	st, err := readCodexStateDB(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Threads) != 1 || st.Threads[0].ID != "thr_1" || st.Threads[0].CLIVersion != "0.178.0" ||
		!st.Threads[0].IsPinned || st.Threads[0].Archived || st.Threads[0].TokensUsed != 4200 ||
		st.Threads[0].Originator != "codex-desktop" || st.Threads[0].GitBranch != "feat/parser" {
		t.Fatalf("unexpected state threads: %+v", st.Threads)
	}
	if len(st.SpawnEdges) != 1 || st.SpawnEdges[0].ParentThreadID != "thr_1" || st.SpawnEdges[0].ChildThreadID != "thr_child_1" {
		t.Fatalf("unexpected spawn edges: %+v", st.SpawnEdges)
	}
	if len(st.Projects) != 1 || st.Projects[0].Name != "Core" || !reflect.DeepEqual(st.Projects[0].Roots, []string{"/tmp/core"}) {
		t.Fatalf("unexpected projects: %+v", st.Projects)
	}
	if len(st.Attachments) != 1 || st.Attachments[0].AttachmentType != "worktree" || st.Attachments[0].IdentityKey != "/tmp/wt-1" {
		t.Fatalf("unexpected attachments: %+v", st.Attachments)
	}

	// Populate sqlite/codex.db fixture (omitting automation_runs first to confirm missing-table skipping).
	deskDB, err := sql.Open("sqlite", filepath.Join(codexHome, "sqlite", "codex.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE local_thread_catalog (
			host_id TEXT NOT NULL, thread_id TEXT NOT NULL, display_title TEXT NOT NULL,
			source_created_at REAL NOT NULL, source_updated_at REAL NOT NULL, cwd TEXT,
			source_kind TEXT NOT NULL, source_detail TEXT, model_provider TEXT, git_branch TEXT,
			thread_source TEXT, project_id TEXT, originator TEXT, missing_candidate INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (host_id, thread_id)
		)`,
		`CREATE TABLE active_chat_turns (profile TEXT NOT NULL, account_id TEXT NOT NULL, user_id TEXT NOT NULL, thread_id TEXT NOT NULL, launch_id TEXT NOT NULL, observed_at_ms INTEGER NOT NULL)`,
		`CREATE TABLE automations (id TEXT PRIMARY KEY, name TEXT NOT NULL, prompt TEXT NOT NULL, status TEXT NOT NULL, next_run_at INTEGER, last_run_at INTEGER, cwds TEXT NOT NULL, rrule TEXT NOT NULL, model TEXT, reasoning_effort TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, target_type TEXT, project_id TEXT, kind TEXT NOT NULL, target_thread_id TEXT)`,
		`CREATE TABLE inbox_items (id TEXT PRIMARY KEY, title TEXT, description TEXT, thread_id TEXT, read_at INTEGER, created_at INTEGER)`,
		`INSERT INTO local_thread_catalog VALUES('local', 'thr_1', 'Fix parser', 1734300000, 1734300500, '/tmp/core', 'local', 'desktop', 'openai', 'main', 'desktop', 'proj_1', 'codex-desktop', 0)`,
		`INSERT INTO active_chat_turns VALUES('default', 'acct_1', 'usr_1', 'thr_1', 'launch_1', 1734300600000)`,
		`INSERT INTO automations VALUES('auto_1', 'Nightly audit', 'Run checks', 'ACTIVE', 1734400000, 1734300000, '["/tmp/core"]', 'FREQ=DAILY', 'gpt-5.4', 'medium', 1000, 2000, 'local', 'proj_1', 'cron', 'thr_1')`,
		`INSERT INTO inbox_items VALUES('in_1', 'Audit ready', '2 findings', 'thr_1', NULL, 1734300700)`,
	} {
		if _, err := deskDB.Exec(stmt); err != nil {
			t.Fatalf("codex.db exec %q: %v", stmt, err)
		}
	}
	_ = deskDB.Close()

	dk, err := readCodexDesktopDB(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(dk.Catalog) != 1 || dk.Catalog[0].DisplayTitle != "Fix parser" || dk.Catalog[0].HostID != "local" {
		t.Fatalf("unexpected catalog: %+v", dk.Catalog)
	}
	if len(dk.ActiveTurns) != 1 || dk.ActiveTurns[0].ThreadID != "thr_1" || dk.ActiveTurns[0].LaunchID != "launch_1" {
		t.Fatalf("unexpected active turns: %+v", dk.ActiveTurns)
	}
	if len(dk.Automations) != 1 || dk.Automations[0].Name != "Nightly audit" || dk.Automations[0].Status != "ACTIVE" {
		t.Fatalf("unexpected automations: %+v", dk.Automations)
	}
	if len(dk.AutomationRuns) != 0 {
		t.Fatalf("missing automation_runs table should yield empty slice: %+v", dk.AutomationRuns)
	}
	if len(dk.InboxItems) != 1 || dk.InboxItems[0].Title != "Audit ready" {
		t.Fatalf("unexpected inbox items: %+v", dk.InboxItems)
	}

	// Populate queue_1.sqlite fixture.
	qDB, err := sql.Open("sqlite", filepath.Join(codexHome, "queue_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE queued_items (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, payload_json TEXT NOT NULL, queue_order INTEGER NOT NULL, created_at_ms INTEGER NOT NULL, updated_at_ms INTEGER NOT NULL)`,
		`INSERT INTO queued_items VALUES('qi_2', 'thr_1', '{"input":[{"type":"text","text":"second msg"}]}', 2, 2000, 2000)`,
		`INSERT INTO queued_items VALUES('qi_1', 'thr_1', '{"input":[{"type":"text","text":"first msg"}]}', 1, 1000, 1000)`,
		`INSERT INTO queued_items VALUES('qi_other', 'thr_2', '{"text":"other thread"}', 1, 1500, 1500)`,
	} {
		if _, err := qDB.Exec(stmt); err != nil {
			t.Fatalf("queue_1 exec %q: %v", stmt, err)
		}
	}
	_ = qDB.Close()

	qItems, err := readCodexQueuedItems(codexHome, "thr_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(qItems) != 2 || qItems[0].ID != "qi_1" || qItems[0].Text != "first msg" || qItems[1].ID != "qi_2" || qItems[1].Text != "second msg" {
		t.Fatalf("unexpected queued items: %+v", qItems)
	}

	// Populate thread_history_1.sqlite fixture.
	histDB, err := sql.Open("sqlite", filepath.Join(codexHome, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE thread_turns (thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, rollout_ordinal INTEGER NOT NULL, status TEXT NOT NULL, started_at INTEGER, completed_at INTEGER)`,
		`CREATE TABLE thread_items (thread_id TEXT NOT NULL, turn_id TEXT NOT NULL, item_id TEXT NOT NULL, rollout_ordinal INTEGER NOT NULL, created_at_ms INTEGER NOT NULL, item_json TEXT NOT NULL, item_type TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO thread_turns VALUES('thr_1', 't1', 1, 'completed', 1000, 2000)`,
		`INSERT INTO thread_turns VALUES('thr_1', 't2', 2, 'completed', 3000, 4000)`,
		`INSERT INTO thread_items VALUES('thr_1', 't1', 'i1', 1, 1500, '{}', 'userMessage')`,
		`INSERT INTO thread_items VALUES('thr_1', 't1', 'i2', 2, 1900, '{}', 'agentMessage')`,
		`INSERT INTO thread_items VALUES('thr_1', 't2', 'i3', 3, 4100, '{}', 'agentMessage')`,
	} {
		if _, err := histDB.Exec(stmt); err != nil {
			t.Fatalf("thread_history exec %q: %v", stmt, err)
		}
	}
	_ = histDB.Close()

	hSum, err := readCodexThreadHistorySummary(codexHome, "thr_1")
	if err != nil {
		t.Fatal(err)
	}
	if hSum.TurnCount != 2 || hSum.ItemCount != 3 || hSum.LastTurnID != "t2" || hSum.LastActivityMs != 4100 || hSum.ItemTypeCounts["agentMessage"] != 2 {
		t.Fatalf("unexpected history summary: %+v", hSum)
	}
}

func TestWave4CodexDesktopBundlePIDAndBinaryResolution(t *testing.T) {
	tmp := t.TempDir()
	codexHome := filepath.Join(tmp, "codex-home")
	appBundle := filepath.Join(tmp, "ChatGPT.app")
	supportDir := filepath.Join(tmp, "support")
	if err := os.MkdirAll(filepath.Join(appBundle, "Contents", "Resources", "codex-cli", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(supportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>CFBundleAlternateNames</key><array><string>Codex</string></array>
  <key>CFBundleIdentifier</key><string>com.openai.codex</string>
  <key>CFBundleShortVersionString</key><string>26.1212.41233</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(appBundle, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_DESKTOP_APP", appBundle)
	t.Setenv("CODEX_DESKTOP_SUPPORT_DIR", supportDir)
	t.Setenv("AGENT_MONITOR_CODEX_BIN", "")
	t.Setenv("CODEX_BIN", "")

	prevLookPath := codexLookPathFn
	codexLookPathFn = func(name string) (string, error) { return "/usr/local/bin/codex-path", nil }
	t.Cleanup(func() { codexLookPathFn = prevLookPath })

	if !codexDesktopAppInstalled() || codexDesktopBundlePath() != appBundle || codexDesktopBundleVersion(appBundle) != "26.1212.41233" {
		t.Fatalf("bundle detection failed: installed=%v path=%q ver=%q", codexDesktopAppInstalled(), codexDesktopBundlePath(), codexDesktopBundleVersion(appBundle))
	}

	// SingletonLock with live PID vs stale PID.
	lockPath := filepath.Join(supportDir, "SingletonLock")
	if err := os.Symlink("test-host-"+strconv.Itoa(os.Getpid()), lockPath); err != nil {
		t.Fatal(err)
	}
	if !codexDesktopRunning() {
		t.Fatal("expected running=true for current PID SingletonLock")
	}
	_ = os.Remove(lockPath)
	if err := os.Symlink("test-host-99999999", lockPath); err != nil {
		t.Fatal(err)
	}
	if codexDesktopRunning() {
		t.Fatal("expected running=false for dead PID SingletonLock")
	}

	// Precedence: PATH fallback -> ChatGPT.app bundle -> daemon 0.178.0 -> CODEX_BIN override.
	if got := codexBinaryPath(); got != "/usr/local/bin/codex-path" {
		t.Fatalf("PATH fallback got %q", got)
	}
	appBin := filepath.Join(appBundle, "Contents", "Resources", "codex-cli", "bin", "codex")
	if err := os.WriteFile(appBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := codexBinaryPath(); got != appBin {
		t.Fatalf("app bundle bin got %q, want %q", got, appBin)
	}
	daemonBin := filepath.Join(codexHome, "packages", "app-server-daemon", "current", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(daemonBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemonBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := codexBinaryPath(); got != daemonBin {
		t.Fatalf("daemon bin got %q, want %q", got, daemonBin)
	}
	t.Setenv("CODEX_BIN", "/tmp/custom-codex")
	if got := codexBinaryPath(); got != "/tmp/custom-codex" {
		t.Fatalf("CODEX_BIN override got %q", got)
	}
}

func TestWave4CodexDesktopDeepLinksAndZeroFocusWake(t *testing.T) {
	uuid := "11111111-2222-4333-8444-555555555555"

	if got := codexDesktopURLWake(uuid); got != "codex://threads/wake/"+uuid {
		t.Fatalf("wake url = %q", got)
	}
	if got := codexDesktopURLWake("bad/id"); got != "" {
		t.Fatalf("invalid wake id accepted: %q", got)
	}

	if got := codexDesktopURLThread(uuid, CodexThreadURLOpts{}); got != "codex://threads/"+uuid {
		t.Fatalf("plain thread url = %q", got)
	}
	reviewURL := codexDesktopURLThread(uuid, CodexThreadURLOpts{View: "review", DiffFilter: "last-turn", Path: "cmd/main.go"})
	u, err := url.Parse(reviewURL)
	if err != nil || u.Scheme != "codex" || u.Host != "threads" || u.Path != "/"+uuid {
		t.Fatalf("review url parse failed: %q %v", reviewURL, err)
	}
	q := u.Query()
	if q.Get("view") != "review" || q.Get("diffFilter") != "last-turn" || q.Get("path") != "cmd/main.go" {
		t.Fatalf("review query params mismatch: %v", q)
	}

	newURL := codexDesktopURLNew("/tmp/repo", "work", "Review changes")
	nu, err := url.Parse(newURL)
	if err != nil || nu.Scheme != "codex" || nu.Host != "threads" || nu.Path != "/new" ||
		nu.Query().Get("path") != "/tmp/repo" || nu.Query().Get("mode") != "work" || nu.Query().Get("prompt") != "Review changes" {
		t.Fatalf("new thread url mismatch: %q %v", newURL, err)
	}
	if got := codexDesktopURLNew("", "", ""); got != "codex://threads/new" {
		t.Fatalf("bare new thread url = %q", got)
	}

	if got := codexDesktopURLAutomation("", "", false); got != "codex://automations" {
		t.Fatalf("bare automation url = %q", got)
	}
	autoURL := codexDesktopURLAutomation("auto_42", "local", true)
	au, err := url.Parse(autoURL)
	if err != nil || au.Scheme != "codex" || au.Host != "automations" || au.Path != "/auto_42" ||
		au.Query().Get("automationSource") != "local" || au.Query().Get("edit") != "true" {
		t.Fatalf("automation url mismatch: %q %v", autoURL, err)
	}

	// Verify zero-focus wake passes open -g -b com.openai.codex -- codex://threads/wake/<uuid>.
	var openCalls [][]string
	prevOpen := codexDesktopOpenFn
	prevRPC := codexQueueRPCFn
	prevCLI := codexQueueCLIFn
	t.Cleanup(func() {
		codexDesktopOpenFn = prevOpen
		codexQueueRPCFn = prevRPC
		codexQueueCLIFn = prevCLI
	})
	codexDesktopOpenFn = func(_ context.Context, args ...string) error {
		openCalls = append(openCalls, append([]string(nil), args...))
		return nil
	}

	if err := codexDesktopWakeQueuedThread(context.Background(), uuid); err != nil {
		t.Fatal(err)
	}
	wantOpen := []string{"-g", "-b", "com.openai.codex", "--", "codex://threads/wake/" + uuid}
	if len(openCalls) != 1 || !reflect.DeepEqual(openCalls[0], wantOpen) {
		t.Fatalf("wake open args = %v, want %v", openCalls, wantOpen)
	}

	// Queue via RPC succeeds -> skips CLI, wakes in background.
	cliCalled := false
	codexQueueRPCFn = func(_ context.Context, tid, text string) error {
		if tid != uuid || text != "hello desktop" {
			t.Fatalf("unexpected rpc args %q %q", tid, text)
		}
		return nil
	}
	codexQueueCLIFn = func(_ context.Context, _, _ string) error {
		cliCalled = true
		return nil
	}
	if err := codexQueueMessageAndWakeDesktop(context.Background(), uuid, "hello desktop"); err != nil {
		t.Fatal(err)
	}
	if cliCalled || len(openCalls) != 2 {
		t.Fatalf("rpc queue path failed: cliCalled=%v openCalls=%d", cliCalled, len(openCalls))
	}

	// Queue via RPC unavailable -> falls back to CLI, then wakes in background.
	codexQueueRPCFn = func(_ context.Context, _, _ string) error { return errCodexControlSocketUnavailable }
	codexQueueCLIFn = func(_ context.Context, tid, text string) error {
		cliCalled = tid == uuid && text == "fallback msg"
		return nil
	}
	if err := codexQueueMessageAndWakeDesktop(context.Background(), uuid, "fallback msg"); err != nil {
		t.Fatal(err)
	}
	if !cliCalled || len(openCalls) != 3 || !reflect.DeepEqual(openCalls[2], wantOpen) {
		t.Fatalf("cli fallback path failed: cliCalled=%v openCalls=%v", cliCalled, openCalls)
	}
}

func TestWave4CodexControlSocketProxyAndFallback(t *testing.T) {
	// Keep temp dir short so the Unix domain socket fits macOS sun_path limits.
	codexHome, err := os.MkdirTemp("/tmp", "am-cx-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(codexHome) })

	sockDir := filepath.Join(codexHome, "app-server-control")
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, "app-server-control.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	// Create fake daemon binary that fails on "proxy" and runs fake app-server on direct "app-server".
	daemonBin := filepath.Join(codexHome, "packages", "app-server-daemon", "current", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(daemonBin), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"app-server\" ] && [ \"$2\" = \"proxy\" ]; then\n  if [ \"$WAVE4_PROXY_STALL\" = 1 ]; then exec sleep 30; fi\n  echo 'proxy unavailable'  >&2\n  exit 2\nfi\nif [ \"$WAVE4_DIRECT_MODE\" = \"driver\" ]; then\n  WAVE4_FAKE_CODEX=1 exec '" + os.Args[0] + "' -test.run='^TestWave4FakeCodexNativeProcess$'\nfi\nFAKE_CODEX_APP_SERVER=ok exec '" + os.Args[0] + "' -test.run='^TestFakeCodexAppServer$'\n"
	if err := os.WriteFile(daemonBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("AGENT_MONITOR_CODEX_BIN", "")
	t.Setenv("CODEX_BIN", "")

	cmds := codexAppServerCommands("-c", "foo=bar")
	if len(cmds) != 2 {
		t.Fatalf("expected proxy + direct commands, got %d", len(cmds))
	}
	wantProxy := []string{daemonBin, "app-server", "proxy", "--sock", sockPath, "-c", "foo=bar"}
	wantDirect := []string{daemonBin, "app-server", "-c", "foo=bar"}
	if !reflect.DeepEqual(cmds[0].Args, wantProxy) {
		t.Fatalf("proxy args = %v, want %v", cmds[0].Args, wantProxy)
	}
	if !reflect.DeepEqual(cmds[1].Args, wantDirect) {
		t.Fatalf("direct args = %v, want %v", cmds[1].Args, wantDirect)
	}

	// Verify codexRateRead falls back seamlessly when proxy exits immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, err := codexRateRead(ctx)
	if err != nil {
		t.Fatalf("codexRateRead fallback failed: %v", err)
	}
	if !strings.Contains(string(raw), `"planType":"business"`) {
		t.Fatalf("unexpected rate read payload: %s", raw)
	}

	// Verify codexDriver.ensureProcess falls back from proxy exit to direct app-server.
	t.Setenv("WAVE4_DIRECT_MODE", "driver")
	e := newOrchEnv(t)
	e.m.command = func(th *OThread, extra []string) *exec.Cmd {
		return newCodexAppServerCmd(extra...)
	}
	th := e.create("fallback")
	e.waitRunEnd()
	if got := lastAgentText(e.detail(th.ID)); got != "ok:fallback" {
		t.Fatalf("driver proxy fallback reply = %q, want ok:fallback", got)
	}

	t.Setenv("WAVE4_PROXY_STALL", "1")
	stalled := e.create("stalled")
	e.waitRunEnd()
	if got := lastAgentText(e.detail(stalled.ID)); got != "ok:stalled" {
		t.Fatalf("stalled proxy fallback reply = %q", got)
	}

	// Verify CODEX_BIN skips the control socket proxy.
	t.Setenv("CODEX_BIN", "/tmp/override-codex")
	ovCmds := codexAppServerCommands()
	if len(ovCmds) != 1 || !reflect.DeepEqual(ovCmds[0].Args, []string{"/tmp/override-codex", "app-server"}) {
		t.Fatalf("override commands = %v", ovCmds)
	}
}

func TestWave4CodexNativeRPCMethods(t *testing.T) {
	e, logPath := newWave4CodexEnv(t)
	th := e.create("hello")
	e.waitRunEnd()

	drv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := drv.(*codexDriver)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Native thread/queue/* round-trips.
	q1, err := d.QueueAdd(ctx, "first queued")
	if err != nil || q1.ID != "q_1" || q1.Text != "first queued" {
		t.Fatalf("QueueAdd 1: %+v %v", q1, err)
	}
	q2, err := d.QueueAdd(ctx, "second queued")
	if err != nil || q2.ID != "q_2" {
		t.Fatalf("QueueAdd 2: %+v %v", q2, err)
	}
	list, err := d.QueueList(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("QueueList: %+v %v", list, err)
	}
	upd, err := d.QueueUpdate(ctx, q1.ID, "first edited")
	if err != nil || upd.Text != "first edited" {
		t.Fatalf("QueueUpdate: %+v %v", upd, err)
	}
	if err := d.QueueReorder(ctx, []string{q2.ID, q1.ID}); err != nil {
		t.Fatalf("QueueReorder: %v", err)
	}
	list, err = d.QueueList(ctx)
	if err != nil || len(list) != 2 || list[0].ID != q2.ID {
		t.Fatalf("QueueList after reorder: %+v %v", list, err)
	}
	if deleted, err := d.QueueDelete(ctx, q2.ID); err != nil || !deleted {
		t.Fatalf("QueueDelete: deleted=%v err=%v", deleted, err)
	}
	started, err := d.QueueStart(ctx)
	if err != nil || !strings.HasPrefix(started.TurnID, "turn_q_") {
		t.Fatalf("QueueStart: %+v %v", started, err)
	}

	// Branching, revert, rollback, review.
	forked, err := d.Fork(ctx)
	if err != nil || forked.ThreadID != "thr_wave4_1_fork" || forked.Model != "gpt-5.4" {
		t.Fatalf("Fork: %+v %v", forked, err)
	}
	rev, err := d.Revert(ctx, "turn_1")
	if err != nil || rev.TurnsBackwardsCursor != "cur_turns_1" {
		t.Fatalf("Revert: %+v %v", rev, err)
	}
	rb, err := d.Rollback(ctx, 1)
	if err != nil || rb.ThreadID != "thr_wave4_1" {
		t.Fatalf("Rollback: %+v %v", rb, err)
	}
	rv, err := d.ReviewStart(ctx, CodexReviewTarget{Type: "baseBranch", Branch: "main"})
	if err != nil || rv.ReviewThreadID != "thr_wave4_1" || rv.TurnID == "" {
		t.Fatalf("ReviewStart: %+v %v", rv, err)
	}

	// Settings, models, skills, MCP, hooks, worktrees, guardian, archive, rename.
	status, err := d.TurnSettingsUpdate(ctx, CodexTurnSettingsParams{TurnID: "turn_1", Model: "gpt-5.4", Effort: "high", ApprovalsReviewer: "guardian_subagent"})
	if err != nil || status != "applied" {
		t.Fatalf("TurnSettingsUpdate: %q %v", status, err)
	}
	models, err := d.ModelList(ctx)
	if err != nil || len(models) != 1 || models[0].ID != "gpt-5.4" || len(models[0].SupportedReasoningEfforts) != 4 {
		t.Fatalf("ModelList: %+v %v", models, err)
	}
	skills, err := d.SkillsList(ctx)
	if err != nil || len(skills) != 1 || skills[0].Name != "review-diff" || !skills[0].Enabled {
		t.Fatalf("SkillsList: %+v %v", skills, err)
	}
	mcps, err := d.MCPServerStatusList(ctx)
	if err != nil || len(mcps) != 1 || mcps[0].Name != "docs" || mcps[0].AuthStatus != "authenticated" || mcps[0].ToolCount != 2 || mcps[0].ResourceCount != 1 {
		t.Fatalf("MCPServerStatusList: %+v %v", mcps, err)
	}
	hooks, err := d.HooksList(ctx)
	if err != nil || len(hooks) != 1 || hooks[0].Event != "PreToolUse" || hooks[0].Command != "/tmp/hook.sh" {
		t.Fatalf("HooksList: %+v %v", hooks, err)
	}
	if err := d.BackgroundTerminalsClean(ctx); err != nil {
		t.Fatalf("BackgroundTerminalsClean: %v", err)
	}
	att, err := d.AttachWorktree(ctx, "/tmp/wt-feature")
	if err != nil || att.Outcome != "created" || att.Attachment.AttachmentType != "worktree" || att.Attachment.IdentityKey != "/tmp/wt-feature" {
		t.Fatalf("AttachWorktree: %+v %v", att, err)
	}
	if err := d.ApproveGuardianDeniedAction(ctx, "rev_direct_1"); err != nil {
		t.Fatalf("ApproveGuardianDeniedAction: %v", err)
	}
	if err := d.ThreadArchive(ctx, true); err != nil {
		t.Fatalf("ThreadArchive(true): %v", err)
	}
	if err := d.ThreadArchive(ctx, false); err != nil {
		t.Fatalf("ThreadArchive(false): %v", err)
	}
	if err := d.ThreadRename(ctx, "Renamed thread"); err != nil {
		t.Fatalf("ThreadRename: %v", err)
	}
	if got, err := e.store.Thread(th.ID); err != nil || got.Title != "Renamed thread" {
		t.Fatalf("store thread title after rename: %+v %v", got, err)
	}

	rawLog, _ := os.ReadFile(logPath)
	lg := string(rawLog)
	for _, want := range []string{
		"thread/queue/add", "thread/queue/list", "thread/queue/update", "thread/queue/reorder", "thread/queue/delete", "thread/queue/start",
		"thread/fork", "thread/revert", "thread/rollback", "review/start",
		"turn/settings/update", "model/list", "skills/list", "mcpServerStatus/list", "hooks/list",
		"thread/backgroundTerminals/clean", "thread/attachment/add", "thread/approveGuardianDeniedAction",
		"thread/archive", "thread/unarchive", "thread/name/set",
	} {
		if !strings.Contains(lg, want) {
			t.Fatalf("fake log missing %q:\n%s", want, lg)
		}
	}
}

func TestWave4CodexInteractiveApprovalsPlanAndOptionPicker(t *testing.T) {
	// 1. item/plan/requestImplementation through ApprovalStore (inherits lastPlanText from turn/plan/updated).
	e, _ := newWave4CodexEnv(t)
	th := e.create("plan_impl")
	opened := e.wait("request.opened", nil)
	if field(opened, "request", "kind") != "plan" {
		t.Fatalf("plan request kind = %v", opened)
	}
	apprID := field(opened, "request", "approvalId")
	e.appr.mu.Lock()
	pa := e.appr.pending[apprID]
	e.appr.mu.Unlock()
	if pa == nil || pa.a.Kind != "plan" || pa.a.ToolName != "ExitPlanMode" || !strings.Contains(pa.a.Plan, "Add helper") {
		t.Fatalf("unexpected plan approval: %+v", pa)
	}
	if _, _, err := e.appr.decide(apprID, approvalDecision{Behavior: "allow", PlanMode: "acceptEdits", Message: "go ahead"}); err != nil {
		t.Fatal(err)
	}
	e.waitRunEnd()
	d := e.detail(th.ID)
	var planResp map[string]any
	if err := json.Unmarshal([]byte(lastAgentText(d)), &planResp); err != nil {
		t.Fatalf("plan resp parse %q: %v", lastAgentText(d), err)
	}
	if planResp["decision"] != "accept" || planResp["approved"] != true || planResp["mode"] != "acceptEdits" {
		t.Fatalf("unexpected plan response: %v", planResp)
	}

	// 2. item/tool/requestOptionPicker through ApprovalStore (option match).
	e2, _ := newWave4CodexEnv(t)
	th2 := e2.create("option_picker")
	opened2 := e2.wait("request.opened", nil)
	if field(opened2, "request", "kind") != "question" {
		t.Fatalf("option picker request kind = %v", opened2)
	}
	apprID2 := field(opened2, "request", "approvalId")
	e2.appr.mu.Lock()
	pa2 := e2.appr.pending[apprID2]
	e2.appr.mu.Unlock()
	if pa2 == nil || pa2.a.Kind != "question" || len(pa2.a.Questions) != 1 {
		t.Fatalf("unexpected option picker approval: %+v", pa2)
	}
	if _, _, err := e2.appr.decide(apprID2, approvalDecision{Behavior: "allow", Answers: map[string]string{"pick_1": "Canary"}}); err != nil {
		t.Fatal(err)
	}
	e2.waitRunEnd()
	d2 := e2.detail(th2.ID)
	var optResp map[string]any
	if err := json.Unmarshal([]byte(lastAgentText(d2)), &optResp); err != nil {
		t.Fatalf("option picker resp parse %q: %v", lastAgentText(d2), err)
	}
	if optResp["action"] != "select" || !reflect.DeepEqual(optResp["selectedOptions"], []any{"opt_canary"}) || optResp["freeformAnswer"] != nil {
		t.Fatalf("unexpected option picker response: %v", optResp)
	}

	// 3. Option picker freeform & dismiss shapes directly via codexApprovalResponse.
	pickerParams := codexApprovalParams{
		ItemID:        "pick_2",
		Prompt:        "Pick one",
		AllowFreeform: true,
		Options:       []codexPickerOption{{ID: "a", Label: "Alpha"}},
	}
	freeResp := codexApprovalResponse("item/tool/requestOptionPicker", approvalDecision{Behavior: "allow", Answers: map[string]string{"pick_2": "Custom path"}}, pickerParams).(map[string]any)
	if freeResp["action"] != "select" || freeResp["freeformAnswer"] != "Custom path" || len(freeResp["selectedOptions"].([]string)) != 0 {
		t.Fatalf("unexpected freeform option picker response: %v", freeResp)
	}
	dismissResp := codexApprovalResponse("item/tool/requestOptionPicker", approvalDecision{Behavior: "deny"}, pickerParams).(map[string]any)
	if dismissResp["action"] != "dismiss" || dismissResp["freeformAnswer"] != nil || len(dismissResp["selectedOptions"].([]string)) != 0 {
		t.Fatalf("unexpected dismiss option picker response: %v", dismissResp)
	}
}

func TestWave4CodexLiveNotifications(t *testing.T) {
	e, logPath := newWave4CodexEnv(t)
	th := e.create("notifications")
	e.waitRunEnd()

	evs, err := e.store.EventsAfter(0, 500)
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string][]map[string]any{}
	for _, ev := range evs {
		var m map[string]any
		_ = json.Unmarshal(ev.Data, &m)
		byType[ev.Type] = append(byType[ev.Type], m)
	}

	// turn/diff/updated
	if diffs := byType["turn.diff.updated"]; len(diffs) != 1 || diffs[0]["add"] != float64(2) || diffs[0]["del"] != float64(1) {
		t.Fatalf("turn.diff.updated mismatch: %v", diffs)
	}
	// turn/plan/updated
	if plans := byType["turn.plan.updated"]; len(plans) != 1 || plans[0]["explanation"] != "Execution plan" {
		t.Fatalf("turn.plan.updated mismatch: %v", plans)
	}
	// item/fileChange/patchUpdated
	if patches := byType["item.patch.updated"]; len(patches) != 1 || !strings.Contains(fmt.Sprint(patches[0]["patch"]), "main.go") {
		t.Fatalf("item.patch.updated mismatch: %v", patches)
	}
	// item/autoApprovalReview/started & completed
	if len(byType["guardian.review.started"]) != 1 {
		t.Fatalf("guardian.review.started missing: %v", byType["guardian.review.started"])
	}
	if gDone := byType["guardian.review.completed"]; len(gDone) != 1 || gDone[0]["status"] != "denied" || gDone[0]["riskLevel"] != "high" {
		t.Fatalf("guardian.review.completed mismatch: %v", gDone)
	}
	// thread/queue/changed
	if qs := byType["thread.queue.changed"]; len(qs) != 1 || qs[0]["count"] != float64(2) {
		t.Fatalf("thread.queue.changed mismatch: %v", qs)
	}
	// thread/tokenUsage/updated
	if tu := byType["thread.tokenUsage.updated"]; len(tu) != 1 || tu[0]["modelContextWindow"] != float64(200000) || tu[0]["reasoningOutputTokens"] != float64(40) {
		t.Fatalf("thread.tokenUsage.updated mismatch: %v", tu)
	}
	// Collab events (10 begin/end events).
	collabSeen := map[string]bool{}
	for _, ce := range byType["collab.event"] {
		collabSeen[fmt.Sprint(ce["event"])] = true
	}
	for _, want := range []string{
		"collab_agent_spawn_begin", "collab_agent_spawn_end",
		"collab_agent_interaction_begin", "collab_agent_interaction_end",
		"collab_waiting_begin", "collab_waiting_end",
		"collab_resume_begin", "collab_resume_end",
		"collab_close_begin", "collab_close_end",
	} {
		if !collabSeen[want] {
			t.Fatalf("collab event %q not emitted; saw %v", want, collabSeen)
		}
	}

	// Verify persisted items: plan, updated fileChange, declined guardian item, collab and subAgentActivity items.
	detail := e.detail(th.ID)
	var sawPlan, sawPatch, sawGuardian, sawCollabItem, sawSubagentItem bool
	for _, it := range detail.Items {
		if it.Kind == "plan" && strings.Contains(it.Text, "[x] Step one") && strings.Contains(it.Text, "[~] Step two") {
			sawPlan = true
		}
		if it.Kind == "fileChange" && len(it.Files) == 1 && it.Files[0].Path == "main.go" && it.Files[0].Add == 2 && it.Files[0].Del == 1 {
			sawPatch = true
		}
		if it.Command == "guardian" && it.Status == "declined" && strings.Contains(it.Text, "Recursive delete") {
			sawGuardian = true
		}
		if strings.Contains(it.ID, ".collab.sc_1") && it.Command == "subagent" && it.ChildID == "thr_sub_1" && strings.Contains(it.Text, "Scout") {
			sawCollabItem = true
		}
		if strings.HasSuffix(it.ID, ".sa_1") && it.Command == "subagent" && it.ChildID == "thr_sub_1" && strings.Contains(it.Text, "Scout") {
			sawSubagentItem = true
		}
	}
	if !sawPlan || !sawPatch || !sawGuardian || !sawCollabItem || !sawSubagentItem {
		t.Fatalf("persisted items missing: plan=%v patch=%v guardian=%v collab=%v subagent=%v items=%+v", sawPlan, sawPatch, sawGuardian, sawCollabItem, sawSubagentItem, detail.Items)
	}

	// Verify ApproveGuardianDeniedAction forwards the cached guardian review payload.
	drv, err := e.m.driver(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := drv.(*codexDriver)
	if err := d.ApproveGuardianDeniedAction(context.Background(), "rev_guard_1"); err != nil {
		t.Fatalf("ApproveGuardianDeniedAction(cached): %v", err)
	}
	rawLog, _ := os.ReadFile(logPath)
	if !strings.Contains(string(rawLog), `"Recursive delete"`) {
		t.Fatalf("expected cached guardian payload in approveGuardianDeniedAction log:\n%s", rawLog)
	}
}

func TestWave4CodexDesktopErrorsOnEmptyInputs(t *testing.T) {
	if err := codexDesktopWakeQueuedThread(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty thread id")
	}
	if err := codexDesktopOpenURL(context.Background(), "", true); err == nil {
		t.Fatal("expected error for empty deep-link url")
	}
	if err := codexQueueMessageAndWakeDesktop(context.Background(), "", "hi"); err == nil {
		t.Fatal("expected error for empty thread id")
	}
	if err := codexQueueMessageAndWakeDesktop(context.Background(), "thr_1", "   "); err == nil {
		t.Fatal("expected error for empty text")
	}
	prevRPC, prevCLI := codexQueueRPCFn, codexQueueCLIFn
	t.Cleanup(func() { codexQueueRPCFn, codexQueueCLIFn = prevRPC, prevCLI })
	codexQueueRPCFn = func(context.Context, string, string) error { return errors.New("rpc down") }
	codexQueueCLIFn = func(context.Context, string, string) error { return errors.New("cli down") }
	if err := codexQueueMessageAndWakeDesktop(context.Background(), "thr_1", "msg"); err == nil || !strings.Contains(err.Error(), "cli down") {
		t.Fatalf("expected combined error, got %v", err)
	}
}
