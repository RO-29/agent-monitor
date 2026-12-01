package main

import (
	"os"
	"strings"
	"testing"
)

func readScreen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/screens/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStartMenuMCPDialog(t *testing.T) {
	p := detectStartPrompt(readScreen(t, "claude-mcp-start.txt"), "claude")
	if p == nil {
		t.Fatal("MCP start dialog not found")
	}
	if p.Kind != "mcp" || !strings.HasPrefix(p.Title, "New MCP server found") || !strings.Contains(p.Text, "require approval") {
		t.Fatalf("kind %q title %q text %q", p.Kind, p.Title, p.Text)
	}
	ids := []string{}
	for _, o := range p.Options {
		ids = append(ids, o.ID)
	}
	if strings.Join(ids, ",") != "option1,option2,deny" || p.cursor != 2 {
		t.Fatalf("options %v cursor %d", ids, p.cursor)
	}
	if p.Options[1].Label != "Use this and all future MCP servers in this project" {
		t.Fatalf("label %q", p.Options[1].Label)
	}
}

func TestStartMenuIgnoresNormalScreens(t *testing.T) {
	for _, f := range []string{"claude-idle.txt", "claude-slash.txt", "codex-idle.txt", "codex-draft.txt"} {
		if p := detectStartPrompt(readScreen(t, f), ""); p != nil {
			t.Errorf("%s: unexpected start menu %+v", f, p)
		}
	}
}

func TestStartMenuKeepsTrustDialog(t *testing.T) {
	p := detectStartPrompt(sprintf(claudeTrustScreen, "❯", " "), "claude")
	if p == nil || p.Kind != "trust" {
		t.Fatalf("trust dialog: %+v", p)
	}
}

func TestStartMenuCodexUpdateWrapped(t *testing.T) {
	for _, f := range []string{"codex-0.169-update.txt", "codex-0.169-update-wrapped.txt"} {
		p := detectStartPrompt(readScreen(t, f), "codex")
		if p == nil || len(p.Options) != 3 || p.cursor != 0 {
			t.Fatalf("%s: %+v", f, p)
		}
		if !strings.HasSuffix(p.Options[0].Label, `eval "$s"'`+"`)") || p.Options[1].ID != "deny" || !strings.HasPrefix(p.Title, "Update available") {
			t.Fatalf("%s: title %q options %+v", f, p.Title, p.Options)
		}
	}
}

func TestAnswerMenuMovesChecksAndConfirms(t *testing.T) {
	p := detectStartPrompt(readScreen(t, "codex-0.169-update-wrapped.txt"), "codex")
	var sent [][]string
	moved := *p
	moved.cursor = 1
	got, err := answerMenu(p, "deny", func(k []string) error { sent = append(sent, k); return nil }, func() (*hostPrompt, error) { return &moved, nil })
	if err != nil || got.Option != "deny" || len(sent) != 2 || sent[0][0] != "Down" || sent[1][0] != "Enter" {
		t.Fatalf("answer %+v err %v sent %v", got, err, sent)
	}
	sent = nil
	if _, err := answerMenu(p, "option3", func(k []string) error { sent = append(sent, k); return nil }, func() (*hostPrompt, error) { return p, nil }); err == nil || len(sent) != 1 {
		t.Fatalf("a stuck cursor must not confirm: err %v sent %v", err, sent)
	}
}

const cursorRunScreen = "  $ rm -rf build\n\n  Run this command?\n  → Run (once) (y)\n    Add Shell(rm) to allowlist? (tab)\n    Skip & tell the agent what to do instead (esc or n)\n"

func TestMenuCursorAgentKeys(t *testing.T) {
	p := screenMenu(cursorRunScreen)
	if p == nil || len(p.Options) != 3 || p.Title != "Run this command?" || p.Text != "$ rm -rf build" {
		t.Fatalf("cursor menu: %+v", p)
	}
	if strings.Join(p.keys, ",") != "y,Tab,n" || p.Options[2].ID != "deny" || p.Options[1].Label != "Add Shell(rm) to allowlist?" {
		t.Fatalf("keys %v options %+v", p.keys, p.Options)
	}
	var sent []string
	got, err := answerMenu(p, "option2", func(k []string) error { sent = append(sent, k...); return nil }, nil)
	if err != nil || got.Key != "Tab" || strings.Join(sent, ",") != "Tab" {
		t.Fatalf("answer %+v err %v sent %v", got, err, sent)
	}
	if promptKey(cursorRunScreen) == "" {
		t.Fatal("no fingerprint for a Cursor prompt")
	}
}

func TestMenuOpenCodePermissionRow(t *testing.T) {
	p := screenMenu(readScreen(t, "opencode-1.2-perm.txt"))
	if p == nil || !p.row || len(p.Options) != 3 || p.Options[2].ID != "deny" || p.Options[1].Label != "Allow always" {
		t.Fatalf("row menu: %+v", p)
	}
	if !strings.Contains(p.Title+" "+p.Text, "Permission required") {
		t.Fatalf("title %q text %q", p.Title, p.Text)
	}
	if k := rowSelected(readScreen(t, "opencode-1.2-perm-ansi.txt"), p); k != 0 {
		t.Fatalf("selected %d, want 0", k)
	}
	if _, err := answerMenu(p, "deny", func([]string) error { t.Fatal("sent with no known selection"); return nil }, nil); err == nil {
		t.Fatal("a row menu with no selection must refuse")
	}
	p.cursor = 0
	var sent [][]string
	moved := *p
	moved.cursor = 2
	if _, err := answerMenu(p, "deny", func(k []string) error { sent = append(sent, k); return nil }, func() (*hostPrompt, error) { return &moved, nil }); err != nil || len(sent) != 2 || strings.Join(sent[0], ",") != "Right,Right" || sent[1][0] != "Enter" {
		t.Fatalf("err %v sent %v", err, sent)
	}
	if promptKey(readScreen(t, "opencode-1.2-perm.txt")) == "" {
		t.Fatal("no fingerprint for an OpenCode prompt")
	}
}

func TestMenuOpenCodeQuestionDigits(t *testing.T) {
	p := screenMenu(readScreen(t, "opencode-1.2-question.txt"))
	if p == nil || len(p.Options) != 4 || p.cursor != -1 || p.Title != "Which color do you want?" || !strings.HasPrefix(p.Options[1].Label, "Green") {
		t.Fatalf("question menu: %+v", p)
	}
	var sent []string
	gone := func() (*hostPrompt, error) { return nil, nil }
	if _, err := answerMenu(p, "option2", func(k []string) error { sent = append(sent, k...); return nil }, gone); err != nil || strings.Join(sent, ",") != "2" {
		t.Fatalf("a digit that answers needs no Enter: err %v sent %v", err, sent)
	}
	sent = nil
	still := func() (*hostPrompt, error) { return p, nil }
	if _, err := answerMenu(p, "option3", func(k []string) error { sent = append(sent, k...); return nil }, still); err != nil || strings.Join(sent, ",") != "3,Enter" {
		t.Fatalf("a menu still open gets Enter: err %v sent %v", err, sent)
	}
}
