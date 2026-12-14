package main

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func makeHermesFixtureDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Exact Hermes v0.9.0 schema: sessions has no cwd column; timestamps are REAL seconds.
	stmts := []string{
		`PRAGMA journal_mode=WAL;`,
		`CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			model TEXT,
			title TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			end_reason TEXT,
			message_count INTEGER DEFAULT 0,
			tool_call_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0
		);`,
		`CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			reasoning TEXT
		);`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	now := float64(time.Now().Unix())
	if _, err := db.Exec(
		`INSERT INTO sessions (id, source, model, title, started_at, ended_at, message_count, tool_call_count, input_tokens, output_tokens) VALUES
		 ('h-live', 'cli', 'claude-sonnet-4', 'Fix billing race', ?, NULL, 3, 1, 120, 80),
		 ('h-done', 'cli', 'claude-sonnet-4', 'Old audit', ?, ?, 2, 0, 50, 40)`,
		now-30, now-3600, now-3500,
	); err != nil {
		t.Fatal(err)
	}
	tcJSON := `[{"id":"tc_1","type":"function","function":{"name":"terminal","arguments":"{\"command\":\"git status\"}"}}]`
	if _, err := db.Exec(
		`INSERT INTO messages (session_id, role, content, tool_call_id, tool_calls, tool_name, timestamp, reasoning) VALUES
		 ('h-live', 'user', 'Check git status please', NULL, NULL, NULL, ?, NULL),
		 ('h-live', 'assistant', 'Running git status now.', NULL, ?, NULL, ?, 'Need to inspect working tree'),
		 ('h-live', 'tool', 'On branch main', 'tc_1', NULL, 'terminal', ?, NULL),
		 ('h-done', 'user', 'Summarize logs', NULL, NULL, NULL, ?, NULL),
		 ('h-done', 'assistant', 'All logs are clean.', NULL, NULL, NULL, ?, NULL)`,
		now-25, tcJSON, now-20, now-18, now-3590, now-3550,
	); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func TestHermesStateDBSyncDetailAndItems(t *testing.T) {
	dbPath := makeHermesFixtureDB(t)
	prevLive := hermesLiveProcFn
	hermesLiveProcFn = func(string) (int, string) { return 8888, "/tmp/hermes-work" }
	hermesCache.mu.Lock()
	hermesCache.seen = map[string]string{}
	hermesCache.mu.Unlock()
	t.Cleanup(func() { hermesLiveProcFn = prevLive })

	s := NewStore()
	if err := hermesSyncDB(s, dbPath, float64(time.Now().Add(-24*time.Hour).Unix())); err != nil {
		t.Fatalf("hermesSyncDB: %v", err)
	}

	live := s.Get(sid(ToolHermes, "h-live"))
	if live == nil {
		t.Fatal("missing h-live session")
	}
	if live.State != StateRunning || live.Cwd != "/tmp/hermes-work" || live.Pid != 8888 || live.Model != "claude-sonnet-4" {
		t.Fatalf("h-live = %+v", live)
	}
	done := s.Get(sid(ToolHermes, "h-done"))
	if done == nil {
		t.Fatal("missing h-done session")
	}
	// History sessions with no cwd column must still load with empty cwd.
	if done.State != StateCompleted || done.Cwd != "" {
		t.Fatalf("h-done = %+v", done)
	}

	det := &SessionDetail{Session: live}
	buildHermesDetail(live, det)
	if len(det.Messages) < 2 || len(det.ToolCalls) != 1 || det.ToolCalls[0].Name != "terminal" {
		t.Fatalf("detail = %+v", det)
	}

	items, runs, err := hermesItemsFor(live.ID, live.TranscriptPath)
	if err != nil {
		t.Fatalf("hermesItemsFor: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	kinds := map[string]int{}
	var cmdItem *OItem
	for _, it := range items {
		kinds[it.Kind]++
		if it.Kind == "command" {
			cmdItem = it
		}
	}
	if kinds["user"] != 1 || kinds["reasoning"] != 1 || kinds["command"] != 1 || kinds["agent"] != 1 {
		t.Fatalf("item kinds = %+v", kinds)
	}
	if cmdItem == nil || cmdItem.Command != "git status" || cmdItem.Output != "On branch main" {
		t.Fatalf("paired command item = %+v", cmdItem)
	}
}

const hermesBoxScreen = `
╭──────────────────────────────────────────╮
│ Dangerous Command                        │
│  rm -rf ./tmp                            │
│                                          │
│  ❯ Allow once                            │
│    Allow for this session                │
│    Add to permanent allowlist            │
│    Deny                                  │
╰──────────────────────────────────────────╯
`

const hermesFallbackScreen = `
DANGEROUS COMMAND: rm -rf ./tmp
  [o]nce  |  [s]ession  |  [a]lways  |  [d]eny
Choice [o/s/a/D]:
`

const hermesFallbackNoAlwaysScreen = `
DANGEROUS COMMAND: rm -rf ./tmp
  [o]nce  |  [s]ession  |  [d]eny
Choice [o/s/D]:
`

func flatKeys(steps []keyStep) []string {
	var out []string
	for _, st := range steps {
		out = append(out, st.Keys...)
	}
	return out
}

func TestHermesPromptMatchersBothVariants(t *testing.T) {
	a := &Approval{Agent: "hermes", Kind: "permission", ToolName: "Bash", Input: map[string]any{"command": "rm -rf ./tmp"}}

	// Variant (a): prompt_toolkit box.
	if !promptOnScreen(a, hermesBoxScreen) {
		t.Fatal("Hermes box prompt not detected")
	}
	steps, code, err := terminalKeySteps(a, approvalDecision{Behavior: "allow"}, hermesBoxScreen)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"Enter"}) {
		t.Fatalf("box allow once = (%v, %d, %v)", flatKeys(steps), code, err)
	}
	steps, code, err = terminalKeySteps(a, approvalDecision{Behavior: "allow", OptionID: "session"}, hermesBoxScreen)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"Down", "Enter"}) {
		t.Fatalf("box allow session = (%v, %d, %v)", flatKeys(steps), code, err)
	}
	steps, code, err = terminalKeySteps(a, approvalDecision{Behavior: "allow", Always: true}, hermesBoxScreen)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"Down", "Down", "Enter"}) {
		t.Fatalf("box allow always = (%v, %d, %v)", flatKeys(steps), code, err)
	}
	steps, code, err = terminalKeySteps(a, approvalDecision{Behavior: "deny"}, hermesBoxScreen)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"C-c"}) {
		t.Fatalf("box deny = (%v, %d, %v)", flatKeys(steps), code, err)
	}

	// Cursor already on "Allow for this session": Allow once must press Up + Enter.
	movedCursor := `
╭──────────────────────────────────────────╮
│ Dangerous Command                        │
│  rm -rf ./tmp                            │
│    Allow once                            │
│  ❯ Allow for this session                │
│    Deny                                  │
╰──────────────────────────────────────────╯
`
	steps, code, err = terminalKeySteps(a, approvalDecision{Behavior: "allow"}, movedCursor)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"Up", "Enter"}) {
		t.Fatalf("box cursor-up allow once = (%v, %d, %v)", flatKeys(steps), code, err)
	}

	// Variant (b): non-TUI fallback Choice [o/s/a/D]: (never sends bare Enter).
	if !promptOnScreen(a, hermesFallbackScreen) {
		t.Fatal("Hermes fallback prompt not detected")
	}
	for _, tc := range []struct {
		name string
		d    approvalDecision
		want []string
	}{
		{"once", approvalDecision{Behavior: "allow"}, []string{"o", "Enter"}},
		{"session", approvalDecision{Behavior: "allow", OptionID: "session"}, []string{"s", "Enter"}},
		{"always", approvalDecision{Behavior: "allow", Always: true}, []string{"a", "Enter"}},
		{"deny", approvalDecision{Behavior: "deny"}, []string{"d", "Enter"}},
	} {
		steps, code, err = terminalKeySteps(a, tc.d, hermesFallbackScreen)
		if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), tc.want) {
			t.Fatalf("fallback %s = (%v, %d, %v), want %v", tc.name, flatKeys(steps), code, err, tc.want)
		}
	}

	// Without [a]lways, explicit OptionID "always" returns 409; Always:true falls back to "s".
	_, code, err = terminalKeySteps(a, approvalDecision{Behavior: "allow", OptionID: "always"}, hermesFallbackNoAlwaysScreen)
	if err == nil || code != http.StatusConflict {
		t.Fatalf("expected 409 when always unavailable, got (%d, %v)", code, err)
	}
	steps, code, err = terminalKeySteps(a, approvalDecision{Behavior: "allow", Always: true}, hermesFallbackNoAlwaysScreen)
	if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), []string{"s", "Enter"}) {
		t.Fatalf("fallback no-always Always:true = (%v, %d, %v)", flatKeys(steps), code, err)
	}

	// Negative tests: must not match Claude, Codex, or idle screens.
	for _, other := range []string{
		"Do you want to proceed?\n ❯ 1. Yes\n   2. No\nEsc to cancel",
		"Would you like to run the following command?\n  1. Yes, proceed (y)\n  2. No (esc)\nPress enter to confirm",
		"hermes> ready for input\n",
	} {
		if cliAgentPromptOpen("hermes", other) {
			t.Fatalf("Hermes false-positived on %q", other)
		}
	}
}

func TestHermesNoMismatchedLiveProcWithoutSessionEvidence(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	dbPath := makeHermesFixtureDB(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := float64(time.Now().Unix())
	if _, err := db.Exec(
		`INSERT INTO sessions (id, source, model, title, started_at, ended_at, message_count, tool_call_count, input_tokens, output_tokens) VALUES
		 ('h-other', 'cli', 'claude-sonnet-4', 'Other active', ?, NULL, 1, 0, 10, 10)`,
		now-15,
	); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	prevLive, prevPS, prevCwd := hermesLiveProcFn, hermesListPSFn, hermesProcCwdFn
	prevList, prevReg := listPanesFn, paneRegistry
	hermesLiveProcFn = findHermesLiveProc
	paneRegistry = NewPaneRegistry()
	listPanesFn = func() ([]TmuxPane, error) {
		return []TmuxPane{{PaneID: "%9", CurrentCommand: "hermes", PanePID: 4100, CurrentPath: "/tmp/unrelated-repo"}}, nil
	}
	hermesListPSFn = func() ([]byte, error) {
		return []byte("4100 /usr/local/bin/hermes\n"), nil
	}
	hermesProcCwdFn = func(pid int) string {
		switch pid {
		case 4100:
			return "/tmp/unrelated-repo"
		case 4200:
			return "/tmp/matched-repo"
		case 4300:
			return "/tmp/historical-repo"
		}
		return ""
	}
	clearCache := func() {
		hermesCache.mu.Lock()
		hermesCache.seen = map[string]string{}
		hermesCache.mu.Unlock()
	}
	clearCache()
	t.Cleanup(func() {
		hermesLiveProcFn, hermesListPSFn, hermesProcCwdFn = prevLive, prevPS, prevCwd
		listPanesFn, paneRegistry = prevList, prevReg
		clearCache()
	})

	// Unrelated Hermes pane/process must not attach to historical or active sessions.
	s := NewStore()
	if err := hermesSyncDB(s, dbPath, float64(time.Now().Add(-24*time.Hour).Unix())); err != nil {
		t.Fatalf("hermesSyncDB: %v", err)
	}
	for _, id := range []string{"h-live", "h-other", "h-done"} {
		got := s.Get(sid(ToolHermes, id))
		if got == nil {
			t.Fatalf("missing session %s", id)
		}
		if got.Pid != 0 || got.Cwd != "" {
			t.Fatalf("%s received mismatched proc without evidence: pid=%d cwd=%q", id, got.Pid, got.Cwd)
		}
	}

	// Explicit --resume/--session cmdline matches only the named active session, never historical ones.
	hermesListPSFn = func() ([]byte, error) {
		return []byte("4100 /usr/local/bin/hermes\n4200 /usr/local/bin/hermes --resume h-live\n4300 /usr/local/bin/hermes --session h-done\n"), nil
	}
	clearCache()
	s2 := NewStore()
	if err := hermesSyncDB(s2, dbPath, float64(time.Now().Add(-24*time.Hour).Unix())); err != nil {
		t.Fatalf("hermesSyncDB cmdline match: %v", err)
	}
	if live := s2.Get(sid(ToolHermes, "h-live")); live == nil || live.Pid != 4200 || live.Cwd != "/tmp/matched-repo" {
		t.Fatalf("h-live with --resume = %+v, want pid 4200 cwd /tmp/matched-repo", live)
	}
	if other := s2.Get(sid(ToolHermes, "h-other")); other == nil || other.Pid != 0 || other.Cwd != "" {
		t.Fatalf("h-other must remain unmatched, got %+v", other)
	}
	if done := s2.Get(sid(ToolHermes, "h-done")); done == nil || done.State != StateCompleted || done.Pid != 0 || done.Cwd != "" {
		t.Fatalf("historical h-done must never attach a live proc, got %+v", done)
	}

	// Exact pane-registry match attaches only to that registered sessionID.
	paneRegistry.Register(&PaneRegistration{
		AgentID:   sid(ToolHermes, "h-other"),
		Tool:      ToolHermes,
		SessionID: "h-other",
		PaneID:    "%12",
		Pid:       4400,
		Cwd:       "/tmp/registered-repo",
		Source:    "hook",
	})
	if pid, cwd := findHermesLiveProc("h-other"); pid != 4400 || cwd != "/tmp/registered-repo" {
		t.Fatalf("exact registry match = (%d, %q), want (4400, /tmp/registered-repo)", pid, cwd)
	}
	if pid, cwd := findHermesLiveProc("h-unmatched"); pid != 0 || cwd != "" {
		t.Fatalf("unmatched session = (%d, %q), want (0, \"\")", pid, cwd)
	}
}

func TestHermesAnsweredAndScrolledPromptsDoNotMatch(t *testing.T) {
	a := &Approval{Agent: "hermes", Kind: "permission", ToolName: "Bash", Input: map[string]any{"command": "rm -rf ./tmp"}}

	staleCases := []struct {
		name   string
		screen string
	}{
		{
			name: "answered choice without trailing output",
			screen: "DANGEROUS COMMAND: rm -rf ./tmp\n" +
				"  [o]nce  |  [s]ession  |  [a]lways  |  [d]eny\n" +
				"Choice [o/s/a/D]: o\n",
		},
		{
			name: "answered choice with trailing command output",
			screen: "DANGEROUS COMMAND: rm -rf ./tmp\n" +
				"  [o]nce  |  [s]ession  |  [a]lways  |  [d]eny\n" +
				"Choice [o/s/a/D]: o\n" +
				"Running: rm -rf ./tmp\n" +
				"Done.\n",
		},
		{
			name: "unanswered choice followed by command output",
			screen: "DANGEROUS COMMAND: rm -rf ./tmp\n" +
				"  [o]nce  |  [s]ession  |  [a]lways  |  [d]eny\n" +
				"Choice [o/s/a/D]:\n" +
				"Command completed.\n",
		},
		{
			name:   "scrolled-past dangerous command box followed by output",
			screen: hermesBoxScreen + "Running: rm -rf ./tmp\nDone.\n",
		},
		{
			name:   "scrolled-past dangerous command box followed by prompt",
			screen: hermesBoxScreen + "hermes> \n",
		},
		{
			name: "inactive dangerous command box without selection cursor",
			screen: "╭──────────────────────────────────────────╮\n" +
				"│ Dangerous Command                        │\n" +
				"│  rm -rf ./tmp                            │\n" +
				"│    Allow once                            │\n" +
				"│    Deny                                  │\n" +
				"╰──────────────────────────────────────────╯\n",
		},
	}
	for _, tc := range staleCases {
		if opts := hermesBoxOptions(tc.screen); opts != nil {
			t.Fatalf("%s: hermesBoxOptions = %+v, want nil", tc.name, opts)
		}
		if ok, _ := hermesFallbackPrompt(tc.screen); ok {
			t.Fatalf("%s: hermesFallbackPrompt = true, want false", tc.name)
		}
		if cliAgentPromptOpen("hermes", tc.screen) || promptOnScreen(a, tc.screen) {
			t.Fatalf("%s: stale screen classified as awaiting permission", tc.name)
		}
	}

	// Active prompts with trailing blank/cursor lines or preceding scrollback still match.
	if ok, allowAlways := hermesFallbackPrompt(hermesFallbackScreen + "\n█\n"); !ok || !allowAlways {
		t.Fatalf("live fallback with cursor line = (%v, %v), want (true, true)", ok, allowAlways)
	}
	if ok, allowAlways := hermesFallbackPrompt(hermesFallbackNoAlwaysScreen); !ok || allowAlways {
		t.Fatalf("live fallback without always = (%v, %v), want (true, false)", ok, allowAlways)
	}
	liveBoxWithHistory := "Previous output line\nhermes> clean temp\n" + hermesBoxScreen + "\n"
	if opts := hermesBoxOptions(liveBoxWithHistory); len(opts) != 4 {
		t.Fatalf("live box with scrollback = %+v, want 4 options", opts)
	}
	if !cliAgentPromptOpen("hermes", liveBoxWithHistory) || !promptOnScreen(a, liveBoxWithHistory) {
		t.Fatal("live box with scrollback did not match")
	}
}
