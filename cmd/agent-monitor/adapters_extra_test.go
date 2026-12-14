package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExtraAdaptersNoOpWhenDirsMissing(t *testing.T) {
	prevAider := aiderProcsFn
	aiderProcsFn = func() []aiderProc { return nil }
	t.Cleanup(func() { aiderProcsFn = prevAider })

	home := t.TempDir()
	s := NewStore()
	scanAllExtraAdapters(s, home, extraScanAge)
	if got := s.All(); len(got) != 0 {
		t.Fatalf("expected 0 sessions on empty home, got %d", len(got))
	}
}

func TestExtraAdaptersFixturesAndItems(t *testing.T) {
	prevAider := aiderProcsFn
	aiderProcsFn = func() []aiderProc { return nil }
	extraSeen.mu.Lock()
	extraSeen.m = map[string]string{}
	extraSeen.mu.Unlock()
	t.Cleanup(func() { aiderProcsFn = prevAider })

	home := t.TempDir()
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Gemini CLI JSON fixture.
	writeFixtureFile(t, filepath.Join(home, ".gemini", "tmp", "hash1", "chats", "session-gem-1.json"), `{
	  "sessionId": "gem-1",
	  "projectRoot": "/tmp/gem-repo",
	  "startTime": "`+now+`",
	  "messages": [
	    {"type": "user", "content": "Explain the cache", "timestamp": "`+now+`"},
	    {"type": "gemini", "content": "It uses an LRU map.", "model": "gemini-2.5-pro", "timestamp": "`+now+`"}
	  ]
	}`)

	// 2. Amp thread JSON fixture.
	writeFixtureFile(t, filepath.Join(home, ".local", "share", "amp", "threads", "amp-1.json"), `{
	  "id": "amp-1",
	  "title": "Refactor router",
	  "cwd": "/tmp/amp-repo",
	  "messages": [
	    {"role": "user", "content": "Split routes.go"},
	    {"role": "assistant", "content": "Split complete."}
	  ]
	}`)

	// 3. Goose SQLite + JSONL fixtures.
	gooseDBPath := filepath.Join(home, ".local", "share", "goose", "sessions", "sessions.db")
	if err := os.MkdirAll(filepath.Dir(gooseDBPath), 0o755); err != nil {
		t.Fatal(err)
	}
	gdb, err := sql.Open("sqlite", gooseDBPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, description TEXT, working_dir TEXT, created_at TEXT, updated_at TEXT);`,
		`CREATE TABLE messages (id INTEGER PRIMARY KEY, session_id TEXT, role TEXT, content_json TEXT, created_timestamp INTEGER);`,
		`INSERT INTO sessions VALUES ('goose-db-1', 'Migrate schema', '/tmp/goose-repo', '` + now + `', '` + now + `');`,
		`INSERT INTO messages VALUES (1, 'goose-db-1', 'user', '[{"type":"text","text":"Add index"}]', 1730000000);`,
		`INSERT INTO messages VALUES (2, 'goose-db-1', 'assistant', '[{"type":"text","text":"Index added"}]', 1730000005);`,
	} {
		if _, err := gdb.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = gdb.Close()
	writeFixtureFile(t, filepath.Join(home, ".local", "share", "goose", "sessions", "goose-j-1.jsonl"),
		"{\"role\":\"user\",\"content\":\"Check lint\"}\n{\"role\":\"assistant\",\"content\":\"Lint clean\"}\n")

	// 4. Qwen Code JSONL fixture.
	writeFixtureFile(t, filepath.Join(home, ".qwen", "projects", "p1", "chats", "qwen-1.jsonl"),
		"{\"role\":\"user\",\"content\":\"Audit auth\",\"cwd\":\"/tmp/qwen-repo\"}\n{\"role\":\"assistant\",\"content\":\"Auth looks solid\"}\n")

	// 5. Kiro JSON fixture.
	writeFixtureFile(t, filepath.Join(home, ".kiro", "sessions", "kiro-1.json"), `{
	  "id": "kiro-1",
	  "cwd": "/tmp/kiro-repo",
	  "messages": [
	    {"role": "user", "content": "Generate tests"},
	    {"role": "assistant", "content": "Generated 4 tests."}
	  ]
	}`)

	// 6. Crush SQLite fixture.
	crushDBPath := filepath.Join(home, ".local", "share", "crush", "crush.db")
	if err := os.MkdirAll(filepath.Dir(crushDBPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cdb, err := sql.Open("sqlite", crushDBPath)
	if err != nil {
		t.Fatal(err)
	}
	nowUnix := time.Now().Unix()
	for _, q := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT, created_at INTEGER, updated_at INTEGER);`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT, role TEXT, parts TEXT, model TEXT, created_at INTEGER);`,
	} {
		if _, err := cdb.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cdb.Exec(`INSERT INTO sessions VALUES ('crush-1', 'TUI cleanup', ?, ?)`, nowUnix-10, nowUnix); err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.Exec(`INSERT INTO messages VALUES ('m1', 'crush-1', 'user', '[{"type":"text","data":{"text":"Fix border"}}]', '', ?)`, nowUnix-9); err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.Exec(`INSERT INTO messages VALUES ('m2', 'crush-1', 'assistant', '[{"type":"text","data":{"text":"Border fixed"}}]', 'claude-sonnet', ?)`, nowUnix-2); err != nil {
		t.Fatal(err)
	}
	_ = cdb.Close()

	// 7. Grok JSONL fixture.
	writeFixtureFile(t, filepath.Join(home, ".grok", "sessions", "grok-1.jsonl"),
		"{\"role\":\"user\",\"content\":\"Profile query\"}\n{\"role\":\"assistant\",\"content\":\"Added covering index\"}\n")

	// 8. Aider history markdown fixture inside a project folder.
	aiderProj := filepath.Join(home, "proj-aider")
	aiderHist := filepath.Join(aiderProj, ".aider.chat.history.md")
	writeFixtureFile(t, aiderHist, "# aider chat started at 2026-12-15 01:00:00\n\n#### Refactor parser\n\nRefactored parser cleanly.\n")

	// 9. Muse JSON fixture.
	writeFixtureFile(t, filepath.Join(home, ".muse", "sessions", "muse-1.json"), `{
	  "id": "muse-1",
	  "cwd": "/tmp/muse-repo",
	  "messages": [
	    {"role": "user", "content": "Review diff"},
	    {"role": "assistant", "content": "No issues found."}
	  ]
	}`)

	s := NewStore()
	scanAllExtraAdapters(s, home, extraScanAge)
	aiderRec, err := parseAiderHistoryFile(aiderHist, aiderProj, 0)
	if err != nil {
		t.Fatalf("parseAiderHistoryFile: %v", err)
	}
	upsertExtraSession(s, aiderRec)

	wantIDs := []string{
		sid(ToolGemini, "gem-1"),
		sid(ToolAmp, "amp-1"),
		sid(ToolGoose, "goose-db-1"),
		sid(ToolGoose, "goose-j-1"),
		sid(ToolQwen, "qwen-1"),
		sid(ToolKiro, "kiro-1"),
		sid(ToolCrush, "crush-1"),
		sid(ToolGrok, "grok-1"),
		sid(ToolMuse, "muse-1"),
	}
	for _, id := range wantIDs {
		sess := s.Get(id)
		if sess == nil {
			t.Fatalf("missing session %s", id)
		}
		det := &SessionDetail{Session: sess}
		buildExtraAgentDetail(sess, det)
		if len(det.Messages) < 2 {
			t.Fatalf("%s detail messages = %d, want >= 2", id, len(det.Messages))
		}
		items, runs, err := extraAgentItemsFor(sess.ID, sess.Tool, sess.TranscriptPath)
		if err != nil || len(runs) == 0 || len(items) < 2 {
			t.Fatalf("%s items = (runs:%d, items:%d, err:%v)", id, len(runs), len(items), err)
		}
	}

	var aiderSess *Session
	for _, sess := range s.All() {
		if sess.Tool == ToolAider {
			aiderSess = sess
			break
		}
	}
	if aiderSess == nil {
		t.Fatal("missing aider session")
	}
	det := &SessionDetail{Session: aiderSess}
	buildExtraAgentDetail(aiderSess, det)
	if len(det.Messages) < 2 {
		t.Fatalf("aider messages = %+v", det.Messages)
	}
}

func TestPhase6CLIAgentPromptMatchersAndNoFalsePositives(t *testing.T) {
	cases := []struct {
		agent    string
		screen   string
		allow    []string
		always   []string
		deny     []string
		cmdInput string
	}{
		{
			agent:    "aider",
			screen:   "Run shell command: pytest\nRun shell command? (Y)es/(N)o/(A)ll/(S)kip all [Yes]:",
			allow:    []string{"y", "Enter"},
			always:   []string{"a", "Enter"},
			deny:     []string{"n", "Enter"},
			cmdInput: "pytest",
		},
		{
			agent:    "gemini",
			screen:   "Allow execution of: git push\n  ❯ 1. Yes, allow once\n    2. Yes, allow always\n    3. No (esc)",
			allow:    []string{"Enter"},
			always:   []string{"Down", "Enter"},
			deny:     []string{"Escape"},
			cmdInput: "git push",
		},
		{
			agent:    "qwen",
			screen:   "Confirm tool call: npm test\n  ❯ 1. Yes, allow once\n    2. Yes, allow always\n    3. No (esc)",
			allow:    []string{"Enter"},
			always:   []string{"Down", "Enter"},
			deny:     []string{"Escape"},
			cmdInput: "npm test",
		},
		{
			agent:    "kiro",
			screen:   "Execute command: make build\nAllow this action? [y/n/t]:",
			allow:    []string{"y", "Enter"},
			always:   []string{"t", "Enter"},
			deny:     []string{"n", "Enter"},
			cmdInput: "make build",
		},
		{
			agent:    "goose",
			screen:   "Goose would like to call shell: go test ./...\n  ❯ 1. Allow once\n    2. Always allow\n    3. Deny",
			allow:    []string{"Enter"},
			always:   []string{"Down", "Enter"},
			deny:     []string{"Down", "Down", "Enter"},
			cmdInput: "go test ./...",
		},
		{
			agent:    "crush",
			screen:   "Permission Required\nRun: ls -la\n[a] Allow  [s] Allow for this session  [d] Deny",
			allow:    []string{"a"},
			always:   []string{"s"},
			deny:     []string{"d"},
			cmdInput: "ls -la",
		},
		{
			agent:    "grok",
			screen:   "Approve tool execution: curl https://api.test\n[y/n/a]",
			allow:    []string{"y", "Enter"},
			always:   []string{"a", "Enter"},
			deny:     []string{"n", "Enter"},
			cmdInput: "curl https://api.test",
		},
		{
			agent:    "amp",
			screen:   "Allow tool Bash: rm tmp.log\nAllow once / Always / Reject",
			allow:    []string{"y", "Enter"},
			always:   []string{"a", "Enter"},
			deny:     []string{"n", "Enter"},
			cmdInput: "rm tmp.log",
		},
		{
			agent:    "muse",
			screen:   "Muse allow action: git diff\nAllow once / Deny",
			allow:    []string{"y", "Enter"},
			always:   []string{"a", "Enter"},
			deny:     []string{"n", "Enter"},
			cmdInput: "git diff",
		},
	}

	for _, tc := range cases {
		a := &Approval{Agent: tc.agent, Kind: "permission", ToolName: "Bash", Input: map[string]any{"command": tc.cmdInput}}
		if !promptOnScreen(a, tc.screen) {
			t.Fatalf("%s prompt not detected", tc.agent)
		}
		for mode, spec := range map[string]struct {
			d    approvalDecision
			want []string
		}{
			"allow":  {approvalDecision{Behavior: "allow"}, tc.allow},
			"always": {approvalDecision{Behavior: "allow", Always: true}, tc.always},
			"deny":   {approvalDecision{Behavior: "deny"}, tc.deny},
		} {
			steps, code, err := terminalKeySteps(a, spec.d, tc.screen)
			if err != nil || code != 0 || !reflect.DeepEqual(flatKeys(steps), spec.want) {
				t.Fatalf("%s %s = (%v, %d, %v), want %v", tc.agent, mode, flatKeys(steps), code, err, spec.want)
			}
		}
	}

	// Strict guard: none of these matchers may trigger on Claude, Codex, Cursor, or idle screens.
	foreignScreens := []string{
		"Do you want to proceed?\n ❯ 1. Yes\n   2. Yes, and don't ask again\n   3. No\nEsc to cancel",
		"Would you like to run the following command?\n  1. Yes, proceed (y)\n  2. Yes, and don't ask again (p)\n  3. No (esc)\nPress enter to confirm",
		"Run shell command? (y/n) y\ndone\n",
		"Idle prompt waiting for user input.\n",
	}
	agents := []string{"hermes", "aider", "gemini", "qwen", "kiro", "goose", "crush", "grok", "amp", "muse"}
	for _, ag := range agents {
		for _, scr := range foreignScreens {
			if cliAgentPromptOpen(ag, scr) {
				t.Fatalf("agent %s false-positived on foreign screen %q", ag, scr)
			}
		}
	}
}
