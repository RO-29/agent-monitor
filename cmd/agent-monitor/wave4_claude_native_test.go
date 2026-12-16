package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWave4ClaudeDesktopPostTurnAndWorktrees(t *testing.T) {
	resetClaudeDeskGlobals(t)
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))

	nowMs := time.Now().UnixMilli()
	claudeDir := filepath.Join(tmp, "Library", "Application Support", "Claude")
	ccDir := filepath.Join(claudeDir, "claude-code-sessions", "org1", "ws1")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeJSON := func(p string, v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	wtPath := filepath.Join(tmp, "wt", "migrate-auth")
	repoPath := filepath.Join(tmp, "repos", "app")
	writeJSON(filepath.Join(claudeDir, "git-worktrees.json"), map[string]any{
		"schemaVersion": 2,
		"worktrees": map[string]any{
			wtPath: map[string]any{
				"worktreePath": wtPath,
				"branch":       "feat/migrate-auth",
				"repoRoot":     repoPath,
				"baseBranch":   "main",
				"sessionId":    "local_str_action",
			},
		},
		"sessions": map[string]any{
			"cli-bool-false": map[string]any{
				"path":     filepath.Join(tmp, "wt", "review-pr"),
				"branch":   "fix/review-pr",
				"repoPath": repoPath,
			},
		},
	})

	// Desktop 19.28495.1 writes postTurnSummary.needs_action as a string, plus companion fields.
	writeJSON(filepath.Join(ccDir, "local_str_action.json"), map[string]any{
		"sessionId":               "local_str_action",
		"cliSessionId":            "cli-str-action",
		"cwd":                     wtPath,
		"originCwd":               repoPath,
		"title":                   "Migration Plan",
		"model":                   "claude-opus-4-6",
		"permissionMode":          "acceptEdits",
		"lastActivityAt":          nowMs,
		"postTurnSummaryFor":      "uuid-turn-42",
		"taskSummary":             "Upgrade auth tables",
		"stoppedUntilPersonSends": true,
		"turnWrapUp": map[string]any{
			"description": "Ready for migration sign-off",
			"needsUser":   true,
			"asksUser":    true,
		},
		"standingAsk": map[string]any{
			"at":   nowMs - 2000,
			"text": "Confirm zero-downtime migration window?",
			"id":   "ask-1",
		},
		"postTurnSummary": map[string]any{
			"title":           "Migration ready",
			"description":     "Prepared schema diff and rollback script",
			"status_category": "need_input",
			"status_detail":   "Waiting on user choice",
			"recent_action":   "Ran dry-run schema diff",
			"needs_action":    "Approve migration plan",
			"asks_user":       true,
			"goes_on":         false,
			"is_noteworthy":   true,
			"summarizes_uuid": "uuid-turn-42",
		},
	})

	// Boolean needs_action=true and string needs_action="none"/"false"/"".
	writeJSON(filepath.Join(ccDir, "local_bool_true.json"), map[string]any{
		"sessionId":      "local_bool_true",
		"cliSessionId":   "cli-bool-true",
		"cwd":            repoPath,
		"lastActivityAt": nowMs - 1000,
		"postTurnSummary": map[string]any{
			"status_category": "blocked",
			"needs_action":    true,
			"goes_on":         true,
			"title":           "Deploy blocked",
			"description":     "Needs approval for production flag",
		},
	})
	writeJSON(filepath.Join(ccDir, "local_bool_false.json"), map[string]any{
		"sessionId":      "local_bool_false",
		"cliSessionId":   "cli-bool-false",
		"cwd":            filepath.Join(tmp, "wt", "review-pr"),
		"lastActivityAt": nowMs - 2000,
		"postTurnSummary": map[string]any{
			"status_category": "review_ready",
			"needs_action":    "none",
			"asks_user":       "false",
			"recent_action":   "All unit checks green",
		},
	})
	writeJSON(filepath.Join(ccDir, "local_empty_action.json"), map[string]any{
		"sessionId":      "local_empty_action",
		"cliSessionId":   "cli-empty-action",
		"cwd":            repoPath,
		"lastActivityAt": nowMs - 3000,
		"postTurnSummary": map[string]any{
			"status_category": "failed",
			"needs_action":    "",
			"description":     "Build failed on lint check",
		},
	})

	m1 := claudeDesktopMeta("cli-str-action")
	if m1 == nil {
		t.Fatal("string needs_action dropped Desktop session")
	}
	if !m1.PostTurnSummary.NeedsAction || m1.PostTurnSummary.NeedsActionText != "Approve migration plan" {
		t.Fatalf("unexpected string needs_action: %+v", m1.PostTurnSummary)
	}
	if m1.PostTurnSummary.StatusCategory != "need_input" || !m1.PostTurnSummary.AsksUser || m1.PostTurnSummary.GoesOn || !m1.PostTurnSummary.IsNoteworthy || m1.PostTurnSummary.SummarizesUUID != "uuid-turn-42" {
		t.Fatalf("unexpected postTurnSummary fields: %+v", m1.PostTurnSummary)
	}
	if m1.PostTurnSummaryFor != "uuid-turn-42" || m1.TaskSummary != "Upgrade auth tables" || !m1.StoppedUntilPersonSends {
		t.Fatalf("unexpected companion fields: %+v", m1)
	}
	if m1.TurnWrapUp.Description != "Ready for migration sign-off" || !m1.TurnWrapUp.NeedsUser || !m1.TurnWrapUp.AsksUser {
		t.Fatalf("unexpected turnWrapUp: %+v", m1.TurnWrapUp)
	}
	if m1.StandingAsk.ID != "ask-1" || m1.StandingAsk.Text != "Confirm zero-downtime migration window?" || m1.StandingAsk.At != nowMs-2000 {
		t.Fatalf("unexpected standingAsk: %+v", m1.StandingAsk)
	}
	if m1.WorktreePath != wtPath || m1.WorktreeBranch != "feat/migrate-auth" || m1.WorktreeRepo != repoPath {
		t.Fatalf("unexpected worktree resolution: path=%q branch=%q repo=%q", m1.WorktreePath, m1.WorktreeBranch, m1.WorktreeRepo)
	}
	if got := m1.summaryMessage(); got != "Confirm zero-downtime migration window?" {
		t.Fatalf("expected standingAsk surfaced first, got %q", got)
	}

	m2 := claudeDesktopMeta("cli-bool-true")
	if m2 == nil || !m2.PostTurnSummary.NeedsAction || !m2.PostTurnSummary.GoesOn || m2.PostTurnSummary.NeedsActionText != "" {
		t.Fatalf("unexpected bool true session: %+v", m2)
	}
	if got := m2.summaryHeadline(); got != "Deploy blocked" {
		t.Fatalf("expected title fallback headline, got %q", got)
	}

	m3 := claudeDesktopMeta("cli-bool-false")
	if m3 == nil || m3.PostTurnSummary.NeedsAction || m3.PostTurnSummary.AsksUser || m3.needsUserInput() {
		t.Fatalf("expected needs_action=none and asks_user=false to be false: %+v", m3)
	}
	if m3.WorktreeBranch != "fix/review-pr" || m3.summaryHeadline() != "All unit checks green" {
		t.Fatalf("unexpected review_ready worktree/headline: branch=%q msg=%q", m3.WorktreeBranch, m3.summaryHeadline())
	}

	m4 := claudeDesktopMeta("cli-empty-action")
	if m4 == nil || m4.PostTurnSummary.NeedsAction || !m4.needsUserInput() || m4.summaryHeadline() != "Build failed on lint check" {
		t.Fatalf("unexpected failed session: %+v", m4)
	}

	st := NewStore()
	store = st
	syncClaudeDesktopSessions(st)
	s1 := st.Get("claude:cli-str-action")
	if s1 == nil || s1.Branch != "feat/migrate-auth" || s1.LastMessage != "Confirm zero-downtime migration window?" || s1.State != StateAwaitingInput {
		t.Fatalf("unexpected synced session: %+v", s1)
	}
	seq := st.Seq()
	syncClaudeDesktopSessions(st)
	if st.Seq() != seq {
		t.Fatalf("expected second syncClaudeDesktopSessions to be a no-op, seq %d -> %d", seq, st.Seq())
	}
}

func TestWave4ClaudeDesktopDeepLinks(t *testing.T) {
	resetClaudeDeskGlobals(t)
	prevURL := openClaudeDesktopURL
	t.Cleanup(func() { openClaudeDesktopURL = prevURL })

	cont := claudeDesktopDeepLinkContinue("claude:local_abc 123")
	if cont != "claude://code/continue?session=local_abc%20123&source=agent-monitor" {
		t.Fatalf("continue deep link = %q", cont)
	}
	u, err := url.Parse(cont)
	if err != nil || u.Scheme != "claude" || u.Host != "code" || u.Path != "/continue" || u.Query().Get("session") != "local_abc 123" || u.Query().Get("source") != "agent-monitor" {
		t.Fatalf("bad continue url parse: %v %+v", err, u)
	}

	need := claudeDesktopDeepLinkNeedsInput("local_wait-1")
	if need != "claude://code/needs-input?session=local_wait-1" {
		t.Fatalf("needs-input deep link = %q", need)
	}

	newLink := claudeDesktopDeepLinkNew("/tmp/my repo", "fix auth & tests")
	if newLink != "claude://code/new?folder=%2Ftmp%2Fmy%20repo&prompt=fix%20auth%20%26%20tests&source=agent-monitor" {
		t.Fatalf("new deep link = %q", newLink)
	}
	nu, err := url.Parse(newLink)
	if err != nil || nu.Query().Get("folder") != "/tmp/my repo" || nu.Query().Get("prompt") != "fix auth & tests" || nu.Query().Get("source") != "agent-monitor" {
		t.Fatalf("bad new url parse: %v %+v", err, nu)
	}

	res := claudeDesktopDeepLinkResumeCLI("claude:11111111-2222-3333-4444-555555555555")
	if res != "claude://resume?session=11111111-2222-3333-4444-555555555555" {
		t.Fatalf("resume deep link = %q", res)
	}
	if claudeDesktopDeepLinkContinue("") != "" || claudeDesktopDeepLinkNeedsInput("  ") != "" || claudeDesktopDeepLinkResumeCLI("") != "" {
		t.Fatal("empty session ids must produce empty deep links")
	}

	// Open route prefers claude://code/needs-input or claude://code/continue before AX fallback.
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(tmp, ".agent-monitor"))
	ccDir := filepath.Join(tmp, "Library", "Application Support", "Claude", "claude-code-sessions", "org1", "ws1")
	if err := os.MkdirAll(ccDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UnixMilli()
	bWait, _ := json.Marshal(map[string]any{
		"sessionId": "local_open_wait", "cliSessionId": "cli-open-wait",
		"lastActivityAt": nowMs, "postTurnSummary": map[string]any{"needs_action": "Approve tool"},
	})
	bIdle, _ := json.Marshal(map[string]any{
		"sessionId": "local_open_idle", "cliSessionId": "cli-open-idle",
		"lastActivityAt": nowMs,
	})
	_ = os.WriteFile(filepath.Join(ccDir, "local_open_wait.json"), bWait, 0o600)
	_ = os.WriteFile(filepath.Join(ccDir, "local_open_idle.json"), bIdle, 0o600)

	var openedURLs []string
	openClaudeDesktopURL = func(rawURL string) error {
		openedURLs = append(openedURLs, rawURL)
		return nil
	}
	mux := http.NewServeMux()
	registerClaudeDeskRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:cli-open-wait/open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("open waiting status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/claude-desk/chat/claude:cli-open-idle/open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("open idle status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantURLs := []string{
		"claude://code/needs-input?session=local_open_wait",
		"claude://code/continue?session=local_open_idle&source=agent-monitor",
	}
	if !slices.Equal(openedURLs, wantURLs) {
		t.Fatalf("openedURLs = %v, want %v", openedURLs, wantURLs)
	}
}

func TestWave4ClaudeArgsAndControlRequests(t *testing.T) {
	// Launch options: --effort, --allow-dangerously-skip-permissions, --fork-session, --include-hook-events.
	args := claudeArgsWithOpts(
		&OThread{NativeID: "sess-1", PermissionMode: "yolo", Model: "claude-opus-4-6"},
		false,
		claudeLaunchOpts{Effort: "xhigh", ForkSession: true, IncludeHookEvents: true},
		nil,
	)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--include-hook-events",
		"--resume sess-1",
		"--fork-session",
		"--effort xhigh",
		"--allow-dangerously-skip-permissions",
		"--permission-mode bypassPermissions",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("claudeArgsWithOpts missing %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "--session-id") {
		t.Fatalf("forked launch must not pass --session-id: %q", joined)
	}

	// Read-only workspace must never enable bypassPermissions even if yolo was requested.
	roArgs := claudeArgsWithOpts(
		&OThread{NativeID: "sess-2", PermissionMode: "yolo", Workspace: "read-only"},
		false,
		claudeLaunchOpts{Effort: "high"},
		nil,
	)
	if slices.Contains(roArgs, "--allow-dangerously-skip-permissions") {
		t.Fatalf("read-only thread must not pass --allow-dangerously-skip-permissions: %v", roArgs)
	}

	// Fake bidirectional stream-json control channel round-trips.
	inR, inW := io.Pipe()
	proc := &claudeProc{stdin: inW, pending: map[string]chan claudeCtlResp{}, done: make(chan struct{})}
	t.Cleanup(func() {
		close(proc.done)
		_ = inW.Close()
		_ = inR.Close()
	})

	var reqMu sync.Mutex
	seen := map[string]map[string]any{}
	go func() {
		sc := bufio.NewScanner(inR)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var env struct {
				Type      string         `json:"type"`
				RequestID string         `json:"request_id"`
				Request   map[string]any `json:"request"`
			}
			if json.Unmarshal(sc.Bytes(), &env) != nil || env.Type != "control_request" {
				continue
			}
			sub, _ := env.Request["subtype"].(string)
			reqMu.Lock()
			seen[sub] = env.Request
			reqMu.Unlock()

			var resp any = map[string]any{"ok": true}
			switch sub {
			case "rewind_files":
				resp = map[string]any{"canRewind": true, "filesChanged": []string{"a.go", "b.go"}, "insertions": 5, "deletions": 2}
			case "get_context_usage":
				resp = map[string]any{
					"totalTokens": 12000, "maxTokens": 200000, "percentage": 6.0,
					"isAutoCompactEnabled": true, "categories": []map[string]any{{"name": "messages", "tokens": 10000}},
				}
			case "get_plan":
				resp = map[string]any{"plan": "# Ship Wave 4", "planFilePath": "/tmp/plan.md", "active": true}
			case "mcp_status":
				resp = map[string]any{
					"mcpServers": []map[string]any{
						{"name": "github", "status": "connected", "tools": []any{"list_prs", map[string]any{"name": "get_pr"}}},
					},
				}
			case "interrupt":
				resp = map[string]any{"still_queued": []any{}}
			}
			line, _ := json.Marshal(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"subtype":    "success",
					"request_id": env.RequestID,
					"response":   resp,
				},
			})
			proc.resolve(line)
		}
	}()

	d := &claudeDriver{proc: proc}
	ctx := context.Background()

	rw, err := d.RewindFiles(ctx, "user-msg-1", true)
	if err != nil || !rw.CanRewind || !slices.Equal(rw.FilesChanged, []string{"a.go", "b.go"}) || rw.Insertions != 5 || rw.Deletions != 2 {
		t.Fatalf("RewindFiles: err=%v res=%+v", err, rw)
	}
	cu, err := d.GetContextUsage(ctx)
	if err != nil || cu.TotalTokens != 12000 || cu.MaxTokens != 200000 || !cu.IsAutoCompactEnabled || len(cu.Categories) != 1 {
		t.Fatalf("GetContextUsage: err=%v res=%+v", err, cu)
	}
	pl, err := d.GetPlan(ctx)
	if err != nil || pl.Plan != "# Ship Wave 4" || pl.PlanFilePath != "/tmp/plan.md" || !pl.Active {
		t.Fatalf("GetPlan: err=%v res=%+v", err, pl)
	}
	if err := d.RenameSession(ctx, "Wave 4 Refactor"); err != nil {
		t.Fatalf("RenameSession: %v", err)
	}
	if _, err := d.UpdateQueuedMessage(ctx, "q-uuid-1", "updated follow-up"); err != nil {
		t.Fatalf("UpdateQueuedMessage: %v", err)
	}
	if _, err := d.CancelAsyncMessage(ctx, "q-uuid-2"); err != nil {
		t.Fatalf("CancelAsyncMessage: %v", err)
	}
	if _, err := d.InterruptMode(ctx, "cancel_queued"); err != nil {
		t.Fatalf("InterruptMode(cancel_queued): %v", err)
	}
	reqMu.Lock()
	if seen["interrupt"]["mode"] != "cancel_queued" {
		reqMu.Unlock()
		t.Fatalf("unexpected interrupt(cancel_queued) request: %+v", seen["interrupt"])
	}
	reqMu.Unlock()
	if _, err := d.InterruptMode(ctx, "send_now"); err != nil {
		t.Fatalf("InterruptMode(send_now): %v", err)
	}
	reqMu.Lock()
	if seen["interrupt"]["mode"] != "send_now" {
		reqMu.Unlock()
		t.Fatalf("unexpected interrupt(send_now) request: %+v", seen["interrupt"])
	}
	reqMu.Unlock()
	if _, err := d.InterruptMode(ctx, "bogus"); err == nil {
		t.Fatal("expected error for invalid interrupt mode")
	}
	ms, err := d.MCPStatus(ctx)
	if err != nil || len(ms.Servers) != 1 || ms.Servers[0].Name != "github" || !slices.Equal(ms.Servers[0].Tools, []string{"list_prs", "get_pr"}) {
		t.Fatalf("MCPStatus: err=%v res=%+v", err, ms)
	}
	if _, err := d.MCPReconnect(ctx, "github"); err != nil {
		t.Fatalf("MCPReconnect: %v", err)
	}
	if _, err := d.MCPToggle(ctx, "github", false); err != nil {
		t.Fatalf("MCPToggle: %v", err)
	}

	reqMu.Lock()
	defer reqMu.Unlock()
	if seen["rewind_files"]["user_message_id"] != "user-msg-1" || seen["rewind_files"]["dry_run"] != true {
		t.Fatalf("unexpected rewind_files request: %+v", seen["rewind_files"])
	}
	if seen["rename_session"]["title"] != "Wave 4 Refactor" {
		t.Fatalf("unexpected rename_session request: %+v", seen["rename_session"])
	}
	if seen["update_queued_message"]["uuid"] != "q-uuid-1" || seen["update_queued_message"]["text"] != "updated follow-up" {
		t.Fatalf("unexpected update_queued_message request: %+v", seen["update_queued_message"])
	}
	if seen["cancel_async_message"]["uuid"] != "q-uuid-2" {
		t.Fatalf("unexpected cancel_async_message request: %+v", seen["cancel_async_message"])
	}
	if seen["mcp_toggle"]["serverName"] != "github" || seen["mcp_toggle"]["enabled"] != false {
		t.Fatalf("unexpected mcp_toggle request: %+v", seen["mcp_toggle"])
	}

	// Hook lifecycle lines under --include-hook-events must be ignored cleanly.
	d.onLine(proc, []byte(`{"type":"system","subtype":"hook_started","hook_id":"h1","hook_name":"PreCompact"}`))
	d.onLine(proc, []byte(`{"type":"system","subtype":"hook_response","hook_id":"h1","outcome":"success"}`))
	d.onLine(proc, []byte(`{"type":"hook_event","hook_event":"PostCompact"}`))
}

func TestWave4ClaudeBackgroundAgentsAndHooks(t *testing.T) {
	prevCmd := claudeAgentsCmdFn
	t.Cleanup(func() {
		claudeAgentsCmdFn = prevCmd
		resetClaudeHookMeta()
	})

	raw := []byte(`[
		{"id":"bg111111","cwd":"/tmp/app","kind":"background","startedAt":1787667310038,"sessionId":"11111111-2222-4333-8444-555555555555","name":"Audit Runner","state":"running"},
		{"id":"bg222222","cwd":"/tmp/api","kind":"background","started_at":"2026-12-16T05:00:00Z","session_id":"8899aabb-1111-2222-3333-444444444444","title":"Migrator","status":"completed"}
	]`)
	agents, err := parseClaudeBackgroundAgents(raw)
	if err != nil || len(agents) != 2 {
		t.Fatalf("parseClaudeBackgroundAgents: err=%v agents=%+v", err, agents)
	}
	if agents[0].ID != "bg111111" || agents[0].State != "running" || agents[0].Name != "Audit Runner" || agents[0].StartedAt != 1787667310038 {
		t.Fatalf("unexpected agent[0]: %+v", agents[0])
	}
	if agents[1].SessionID != "8899aabb-1111-2222-3333-444444444444" || agents[1].State != "completed" || agents[1].Name != "Migrator" || agents[1].StartedAt == 0 {
		t.Fatalf("unexpected agent[1]: %+v", agents[1])
	}

	// Unsupported CLI subcommand fails gracefully with nil, nil.
	claudeAgentsCmdFn = func(ctx context.Context) ([]byte, []byte, error) {
		return nil, []byte("error: unknown command 'agents'"), errors.New("exit status 1")
	}
	if got, err := listClaudeBackgroundAgents(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("expected graceful empty list for unsupported CLI, got %+v err=%v", got, err)
	}

	// Additive hook registration includes all 5 new events without clobbering user hooks.
	for _, ev := range []string{"PreCompact", "PostCompact", "CwdChanged", "TaskCreated", "TaskCompleted"} {
		if !slices.Contains(claudeEvents, ev) {
			t.Fatalf("claudeEvents missing %s: %v", ev, claudeEvents)
		}
	}
	e := newWenv(t)
	userSettings := `{
  "hooks": {
    "PreCompact": [
      {"matcher": "", "hooks": [{"type": "command", "command": "/usr/local/bin/user-precompact.sh"}]}
    ]
  }
}
`
	e.write(".claude/settings.json", userSettings, 0o600)
	wantAction(t, e.one("claude", "hook"), "added")
	wired := e.read(".claude/settings.json")
	if !strings.Contains(wired, "/usr/local/bin/user-precompact.sh") {
		t.Fatalf("user PreCompact hook was clobbered:\n%s", wired)
	}
	for _, ev := range []string{"PreCompact", "PostCompact", "CwdChanged", "TaskCreated", "TaskCompleted"} {
		if !strings.Contains(wired, `"`+ev+`"`) {
			t.Fatalf("wired settings missing %s:\n%s", ev, wired)
		}
	}

	// Runtime hook handling updates session metadata/activity without clobbering awaiting-permission.
	st := NewStore()
	sidStr := "hook-w4-1"
	handleHook(st, ToolClaude, ClaudeHookPayload{
		SessionID: sidStr, Cwd: "/tmp/old-dir", HookEventName: "SessionStart",
	})

	if err := handleClaudeHookJSON(st, ToolClaude, []byte(`{"session_id":"hook-w4-1","cwd":"/tmp/old-dir","hook_event_name":"PreCompact","trigger":"auto"}`)); err != nil {
		t.Fatalf("PreCompact: %v", err)
	}
	if meta := claudeHookMetaFor("claude:hook-w4-1"); meta == nil || !meta.Compacting || meta.LastCompactTrigger != "auto" {
		t.Fatalf("expected compacting meta after PreCompact: %+v", meta)
	}

	if err := handleClaudeHookJSON(st, ToolClaude, []byte(`{"session_id":"hook-w4-1","cwd":"/tmp/old-dir","hook_event_name":"PostCompact","trigger":"auto","compact_summary":"Retained 3 active tasks"}`)); err != nil {
		t.Fatalf("PostCompact: %v", err)
	}
	if meta := claudeHookMetaFor("claude:hook-w4-1"); meta == nil || meta.Compacting || meta.LastCompactSummary != "Retained 3 active tasks" {
		t.Fatalf("expected post-compact meta: %+v", meta)
	}
	if s := st.Get("claude:hook-w4-1"); s == nil || s.LastMessage != "Retained 3 active tasks" {
		t.Fatalf("expected PostCompact summary on session: %+v", s)
	}

	// Set awaiting-permission and ensure CwdChanged / TaskCreated / TaskCompleted do not clobber it.
	st.SetState(ToolClaude, sidStr, StateAwaitingPermission, "Allow Bash?")
	if err := handleClaudeHookJSON(st, ToolClaude, []byte(`{"session_id":"hook-w4-1","cwd":"/tmp/old-dir","old_cwd":"/tmp/old-dir","new_cwd":"/tmp/new-dir","hook_event_name":"CwdChanged"}`)); err != nil {
		t.Fatalf("CwdChanged: %v", err)
	}
	if s := st.Get("claude:hook-w4-1"); s == nil || s.Cwd != "/tmp/new-dir" || s.State != StateAwaitingPermission {
		t.Fatalf("CwdChanged did not update cwd or clobbered state: %+v", s)
	}

	if err := handleClaudeHookJSON(st, ToolClaude, []byte(`{"session_id":"hook-w4-1","cwd":"/tmp/new-dir","hook_event_name":"TaskCreated","task_id":"t-1","task_subject":"Run audit"}`)); err != nil {
		t.Fatalf("TaskCreated: %v", err)
	}
	if err := handleClaudeHookJSON(st, ToolClaude, []byte(`{"session_id":"hook-w4-1","cwd":"/tmp/new-dir","hook_event_name":"TaskCompleted","task_id":"t-1","task_subject":"Run audit"}`)); err != nil {
		t.Fatalf("TaskCompleted: %v", err)
	}
	s := st.Get("claude:hook-w4-1")
	if s == nil || s.State != StateAwaitingPermission {
		t.Fatalf("Task hooks clobbered StateAwaitingPermission: %+v", s)
	}
	meta := claudeHookMetaFor("claude:hook-w4-1")
	if meta == nil || meta.Tasks["t-1"].Status != "completed" || meta.Tasks["t-1"].Subject != "Run audit" {
		t.Fatalf("unexpected task metadata: %+v", meta)
	}
	var kinds []string
	for _, ev := range s.RecentEvents {
		kinds = append(kinds, ev.Kind)
	}
	for _, want := range []string{"PreCompact", "PostCompact", "CwdChanged", "TaskCreated", "TaskCompleted"} {
		if !slices.Contains(kinds, want) {
			t.Fatalf("session recent events missing %s: %v", want, kinds)
		}
	}
}

func TestWave4AddGitWorktreeCowAndFallback(t *testing.T) {
	prevLook, prevRun := lookCowWorktree, runGitWorktreeCmd
	t.Cleanup(func() {
		lookCowWorktree = prevLook
		runGitWorktreeCmd = prevRun
	})

	// Case 1: git-cow-worktree present and succeeds.
	var calls [][]string
	lookCowWorktree = func() (string, error) { return "/usr/local/bin/git-cow-worktree", nil }
	runGitWorktreeCmd = func(_ context.Context, _ string, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}
	if err := addGitWorktree(context.Background(), "/tmp/repo", "/tmp/wt/1", "am/task-1", "HEAD"); err != nil {
		t.Fatalf("cow success: %v", err)
	}
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"cow-worktree", "/tmp/wt/1", "-b", "am/task-1", "HEAD"}) {
		t.Fatalf("unexpected cow calls: %v", calls)
	}

	// Case 2: git-cow-worktree fails on non-CoW FS -> cleans up and falls back to git worktree add.
	calls = nil
	runGitWorktreeCmd = func(_ context.Context, _ string, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "cow-worktree" {
			return errors.New("reflink not supported")
		}
		return nil
	}
	if err := addGitWorktree(context.Background(), "/tmp/repo", filepath.Join(t.TempDir(), "wt2"), "am/task-2", "HEAD"); err != nil {
		t.Fatalf("cow fallback: %v", err)
	}
	if len(calls) != 4 || calls[0][0] != "cow-worktree" || calls[1][0] != "worktree" || calls[1][1] != "remove" || calls[2][0] != "branch" || calls[3][0] != "worktree" || calls[3][1] != "add" {
		t.Fatalf("unexpected fallback calls: %v", calls)
	}

	// Case 3: git-cow-worktree absent -> directly runs git worktree add.
	calls = nil
	lookCowWorktree = func() (string, error) { return "", errors.New("not found") }
	runGitWorktreeCmd = func(_ context.Context, _ string, args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		return nil
	}
	if err := addGitWorktree(context.Background(), "/tmp/repo", "/tmp/wt/3", "am/task-3", "HEAD"); err != nil {
		t.Fatalf("plain fallback: %v", err)
	}
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"worktree", "add", "-b", "am/task-3", "/tmp/wt/3", "HEAD"}) {
		t.Fatalf("unexpected plain calls: %v", calls)
	}
}
