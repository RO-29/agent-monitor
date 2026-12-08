package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Screens rebuilt from the cursor-agent 2026.12.04 source (approval-dialog.tsx); not captured from a running CLI.
const (
	cursorTrustScreen = "\n" +
		" ╭──────────────────────────────────────────────────────────────╮\n" +
		" │                                                              │\n" +
		" │  ⚠ Workspace Trust Required                                  │\n" +
		" │                                                              │\n" +
		" │  Cursor Agent can execute code and access files in this      │\n" +
		" │  directory.                                                  │\n" +
		" │                                                              │\n" +
		" │  Do you trust the contents of this directory?                │\n" +
		" │                                                              │\n" +
		" │    /work/app                                                 │\n" +
		" │                                                              │\n" +
		" │  ▶ [a] Trust this workspace                                  │\n" +
		" │    [q] Quit                                                  │\n" +
		" │                                                              │\n" +
		" │  Use arrow keys to navigate, Enter to select, or press the   │\n" +
		" │  key shown                                                   │\n" +
		" ╰──────────────────────────────────────────────────────────────╯\n"
	cursorMCPScreen = "\n" +
		" ╭──────────────────────────────────────────────────────────────╮\n" +
		" │  ⚠ MCP Server Approval Required                              │\n" +
		" │                                                              │\n" +
		" │  Some MCP servers can execute code and read your data.       │\n" +
		" │  The following MCP servers need to be approved:              │\n" +
		" │                                                              │\n" +
		" │    • docs (command: npx)                                     │\n" +
		" │                                                              │\n" +
		" │  ▶ [a] Approve all servers                                   │\n" +
		" │    [c] Continue without approval                             │\n" +
		" │    [q] Quit                                                  │\n" +
		" │                                                              │\n" +
		" │  Use arrow keys to navigate, Enter to select, or press the   │\n" +
		" │  key shown                                                   │\n" +
		" ╰──────────────────────────────────────────────────────────────╯\n"
)

func TestTerminalFlagsCursor(t *testing.T) {
	id := "f7c3e243-d5fe-4cdc-806d-be083d3ff14d"
	ok := []struct {
		in   terminalStart
		want []string
	}{
		{terminalStart{Agent: "cursor"}, nil},
		{terminalStart{Agent: "cursor", Model: "composer-2.5", PermissionMode: "plan"}, []string{"--model", "composer-2.5", "--mode", "plan"}},
		{terminalStart{Agent: "cursor", PermissionMode: "ask", Resume: id}, []string{"--mode", "ask", "--resume", id}},
		{terminalStart{Agent: "cursor", PermissionMode: "manual"}, nil},
	}
	for _, c := range ok {
		got, err := terminalFlags(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%+v: %v %v", c.in, got, err)
		}
	}
	for _, b := range []terminalStart{
		{Agent: "cursor", PermissionMode: "auto"},
		{Agent: "cursor", PermissionMode: "acceptEdits"},
		{Agent: "cursor", Sandbox: "read-only"},
		{Agent: "cursor", ApprovalPolicy: "never"},
		{Agent: "cursor", Resume: "not-an-id"},
		{Agent: "cursor", Model: "--yolo"},
	} {
		if _, err := terminalFlags(b); err == nil {
			t.Fatalf("%+v accepted", b)
		}
	}
}

func TestStartTerminalCursorRunsCursorAgent(t *testing.T) {
	cmds := stubTerminalStart(t)
	cwd := t.TempDir()
	id := "f7c3e243-d5fe-4cdc-806d-be083d3ff14d"
	if _, err := startTerminal(terminalStart{Agent: "cursor", Cwd: cwd, Model: "composer-2.5", PermissionMode: "plan", Resume: id}); err != nil {
		t.Fatal(err)
	}
	c := cmds()
	want := "run 'cursor-agent' '--workspace' '" + cwd + "' '--model' 'composer-2.5' '--mode' 'plan' '--resume' '" + id + "'"
	if len(c) != 1 || !strings.HasSuffix(c[0], want) {
		t.Fatalf("cmds %q, want suffix %q", c, want)
	}
	for _, f := range []string{"--force", "--yolo", "--trust", "--approve-mcps"} {
		if strings.Contains(c[0], f) {
			t.Fatalf("default start carries %s: %q", f, c[0])
		}
	}
}

func TestLaunchCursorTerminal(t *testing.T) {
	e := newOrchEnv(t)
	cmds := stubTerminalStart(t)
	l, err := e.m.launch(orchCreate{Agent: "cursor", Where: "terminal", Cwd: e.cwd, PermissionMode: "manual", ApprovalPolicy: "never"})
	if err != nil || l.Terminal == nil || l.Thread != nil {
		t.Fatalf("launch %+v %v", l, err)
	}
	if _, err := e.m.launch(orchCreate{Agent: "cursor", Where: "terminal", Cwd: e.cwd, Workspace: "read-only"}); err != nil {
		t.Fatal(err)
	}
	c := cmds()
	if len(c) != 2 || !strings.Contains(c[0], "run 'cursor-agent'") || strings.Contains(c[0], "--mode") || !strings.HasSuffix(c[1], "'--mode' 'plan'") {
		t.Fatalf("cmds %q", c)
	}
}

func TestCursorWorkspaceTrustPrompt(t *testing.T) {
	p := detectStartPrompt(cursorTrustScreen, "cursor")
	if p == nil || p.Kind != "trust" || p.Agent != "cursor" {
		t.Fatalf("trust prompt: %+v", p)
	}
	ids := []string{p.Options[0].ID, p.Options[1].ID}
	if strings.Join(ids, ",") != "trust,deny" || p.Options[0].Label != "Trust this workspace" || strings.Join(p.keys, ",") != "a,q" || p.cursor != 0 {
		t.Fatalf("options %+v keys %v cursor %d", p.Options, p.keys, p.cursor)
	}
	var sent []string
	got, err := answerMenu(p, "trust", func(k []string) error { sent = append(sent, k...); return nil }, nil)
	if err != nil || got.Key != "a" || strings.Join(sent, ",") != "a" {
		t.Fatalf("answer %+v %v sent %v", got, err, sent)
	}
	if hostAgentNameOf("cursor-agent") != "cursor" || canonicalAgentName("Cursor") != "cursor" {
		t.Fatal("cursor is not a known host agent")
	}
}

func hostAgentNameOf(tool string) string { return hostAgentName(&HostInfo{Tool: Tool(tool)}) }

func TestCursorMCPApprovalPrompt(t *testing.T) {
	p := detectStartPrompt(cursorMCPScreen, "cursor")
	if p == nil || p.Kind != "mcp" || !strings.Contains(p.Title, "MCP Server Approval Required") {
		t.Fatalf("mcp prompt: %+v", p)
	}
	if len(p.Options) != 3 || p.Options[1].ID != "deny" || p.Options[0].Label != "Approve all servers" || strings.Join(p.keys, ",") != "a,c,q" {
		t.Fatalf("options %+v keys %v", p.Options, p.keys)
	}
	var sent []string
	if _, err := answerMenu(p, "cancel", func(k []string) error { sent = append(sent, k...); return nil }, nil); err != nil || strings.Join(sent, ",") != "c" {
		t.Fatalf("cancel sent %v %v", sent, err)
	}
}

func TestCursorDecisionKeys(t *testing.T) {
	cases := []struct {
		screen, answer, want string
	}{
		{cursorRunScreen, "yes", "y"},
		{cursorRunScreen, "no", "n"},
		{cursorTrustScreen, "yes", "a"},
		{cursorTrustScreen, "no", "q"},
		{cursorMCPScreen, "yes", "a"},
		{cursorMCPScreen, "no", "c"},
	}
	for i, c := range cases {
		if got := promptAnswerKeys(c.screen, c.answer); len(got) != 1 || got[0] != c.want {
			t.Errorf("case %d: got %v want %s", i, got, c.want)
		}
	}
	if got := promptAnswerKeys(screenCodexExec, "no"); len(got) != 1 || got[0] != "Escape" {
		t.Fatalf("a Codex prompt keeps Escape: %v", got)
	}
}

func TestCursorSessionResumeAndEnd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	id := "f7c3e243-d5fe-4cdc-806d-be083d3ff14d"
	chat := filepath.Join(home, ".cursor", "chats", "ws1", id)
	if err := os.MkdirAll(chat, 0o755); err != nil {
		t.Fatal(err)
	}
	prev := store
	store = NewStore()
	t.Cleanup(func() { store = prev })
	cwd := t.TempDir()
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: id, Cwd: cwd, HasCwd: true, State: StateCompleted, HasState: true, TranscriptPath: chat, HasTranscript: true})
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "desk1", Cwd: cwd, HasCwd: true, State: StateCompleted, HasState: true, TranscriptPath: cursorDeskPrefix + "desk1", HasTranscript: true})
	cmds := stubTerminalStart(t)

	if _, code, _ := resumeSession("cursor:desk1", "", nil); code != 400 {
		t.Fatalf("desktop chat: %d", code)
	}
	if _, code, _ := endSession("cursor:desk1"); code != 400 {
		t.Fatalf("end desktop chat: %d", code)
	}
	started, code, err := resumeSession("cursor:"+id, "", nil)
	if err != nil || code != 201 || started == nil {
		t.Fatalf("resume: %d %v", code, err)
	}
	if c := cmds(); len(c) != 1 || !strings.HasSuffix(c[0], "'--resume' '"+id+"'") || !strings.Contains(c[0], "run 'cursor-agent'") {
		t.Fatalf("cmds %q", c)
	}
	if !lifecycleAgent(store.Get("cursor:" + id)) {
		t.Fatal("a Cursor CLI chat is not a lifecycle agent")
	}
}
