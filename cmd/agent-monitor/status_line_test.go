package main

import (
	"os"
	"strings"
	"testing"
)

func screenFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/screens/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantStatus(t *testing.T, got []string, first string, n int) {
	t.Helper()
	if len(got) != n || (n > 0 && !strings.HasPrefix(got[0], first)) {
		t.Fatalf("status = %q, want %d lines starting %q", got, n, first)
	}
}

func TestStatusLineClaudeIdle(t *testing.T) {
	got := paneStatusLine(ToolClaude, screenFixture(t, "claude-idle.txt"))
	wantStatus(t, got, "Opus 5.5", 3)
	if !strings.Contains(got[2], "auto mode") {
		t.Fatalf("mode line lost: %q", got)
	}
}

func TestStatusLineClaudePanelRuleBelow(t *testing.T) {
	scr := cliScreen("", " · ? for shortcuts") + cliRule + "\n  ◯ general-purpose  Checking things\n"
	wantStatus(t, paneStatusLine(ToolClaude, scr), "⏸ manual mode on", 1)
}

func TestStatusLineClaudeSlashSuggestions(t *testing.T) {
	// The real capture draws the list above the box, so the footer stays.
	wantStatus(t, paneStatusLine(ToolClaude, screenFixture(t, "claude-slash.txt")), "Opus 5.5", 3)
	box := "x\n" + cliRule + "\n❯ /us\n" + cliRule + "\n"
	below := box + "  /usage    Show usage\n  /statusline    Set up\n"
	if got := paneStatusLine(ToolClaude, below); got != nil {
		t.Fatalf("suggestions below the box: %q", got)
	}
	at := box + "  @src/a.go\n  @src/b.go\n"
	if got := paneStatusLine(ToolClaude, at); got != nil {
		t.Fatalf("@ suggestions below the box: %q", got)
	}
}

func TestStatusLineClaudePromptOpenAndNoBox(t *testing.T) {
	if got := paneStatusLine(ToolClaude, screenClaudeRm); got != nil {
		t.Fatalf("prompt open: %q", got)
	}
	if got := paneStatusLine(ToolClaude, "plain\ntext\n"); got != nil {
		t.Fatalf("no box: %q", got)
	}
}

func TestStatusLineCodexIdleAndDraft(t *testing.T) {
	idle := paneStatusLine(ToolCodex, screenFixture(t, "codex-idle.txt"))
	wantStatus(t, idle, "00000000", 3)
	draft := paneStatusLine(ToolCodex, screenFixture(t, "codex-draft.txt"))
	wantStatus(t, draft, "00000000", 3)
	for _, l := range draft {
		if strings.Contains(l, "line two") {
			t.Fatalf("draft line in status: %q", draft)
		}
	}
}

func TestStatusLineCodexTallPaneTrailingBlanks(t *testing.T) {
	scr := screenFixture(t, "codex-idle.txt") + "\n\n   \n\n"
	wantStatus(t, paneStatusLine(ToolCodex, scr), "00000000", 3)
}

func TestStatusLineCodexPromptOpen(t *testing.T) {
	if got := paneStatusLine(ToolCodex, screenCodexExec); got != nil {
		t.Fatalf("prompt open: %q", got)
	}
}

func TestStatusLineANSIAndClip(t *testing.T) {
	long := strings.Repeat("x", 300)
	scr := "x\n" + cliRule + "\n❯ \n" + cliRule + "\n\x1b[2m  " + long + "\x1b[0m\n  b\n  c\n  d\n  e\n"
	got := paneStatusLine(ToolClaude, scr)
	if len(got) != 4 || len([]rune(got[0])) != 200 || strings.Contains(got[0], "\x1b") {
		t.Fatalf("clip: %d lines, first %d runes", len(got), len([]rune(got[0])))
	}
	if paneStatusLine(ToolCursor, scr) != nil {
		t.Fatal("other agents get nothing")
	}
}

func TestStatusLineFooterStartingWithPath(t *testing.T) {
	scr := "x\n" + cliRule + "\n❯ \n" + cliRule + "\n  /Users/x/repo  main\n  Opus 5.5 │ repo\n"
	wantStatus(t, paneStatusLine(ToolClaude, scr), "/Users/x/repo", 2)
}

func TestClaudeBoxRulesDraftWithRuleLine(t *testing.T) {
	top := strings.Repeat("─", 60)
	draft := strings.Repeat("─", 30)
	scr := "out\n" + top + "\n❯ first\n  " + draft + "\n  more text\n" + top + "\n  Opus 5.5 │ repo\n"
	if box := cliInputBox(scr); !strings.Contains(box, "more text") {
		t.Fatalf("box cut at the draft rule: %q", box)
	}
	wantStatus(t, paneStatusLine(ToolClaude, scr), "Opus 5.5", 1)
}

func TestStatusLineSurvivesEarlyReturns(t *testing.T) {
	_, f := setupCLITest(t)
	f.tgt, f.screens = "%1", []string{screenFixture(t, "claude-idle.txt")}
	v, _, _ := cliQueueView("claude:missing-session", false)
	if v == nil || len(v.StatusLine) != 3 {
		t.Fatalf("status line lost on an early return: %+v", v)
	}
}

func TestPaneActivityDetailClaudeLiveBashAndQueued(t *testing.T) {
	// Blinking marker off, queued message between running tool and spinner.
	scrQueued := strings.Join([]string{
		"❯ Also check PR 42 review",
		"",
		"  Updating the staging config map and running nginx syntax test · 2m 7s",
		"  ⎿  $ export PATH=/usr/bin:/bin; cd /tmp/apply",
		"     /usr/bin/python3 -I - <<'EOF' || … (2m 7s · 8 lines)",
		"     (ctrl+b twice to run in background)",
		"",
		"❯ PR 42 is merged, deploy main",
		"  ⎿  Queued · ctrl+x ctrl+s to send now",
		"",
		"✢ Lollygagging… (8m 32s · ↓ 7.9k tokens)",
		"  ⎿  Tip: Use /btw to ask a side question without interrupting Claude",
		"                                        ✔ Update installed · Restart to update",
		"────────────────────────────────────────────────────",
		"❯ Press up to edit queued messages",
		"────────────────────────────────────────────────────",
	}, "\n")
	got := paneActivityDetail(ToolClaude, scrQueued)
	if len(got) != 3 {
		t.Fatalf("paneActivityDetail(queued) = %#v, want 3 lines", got)
	}
	if !strings.HasPrefix(got[0], "Updating the staging config map") || !strings.HasSuffix(got[0], "· 2m 7s") {
		t.Fatalf("header = %q", got[0])
	}
	if got[1] != "$ export PATH=/usr/bin:/bin; cd /tmp/apply" || !strings.Contains(got[2], "(2m 7s · 8 lines)") {
		t.Fatalf("body = %#v", got[1:])
	}

	// Bullet marker on, directly above spinner, after settled blocks.
	scrBullet := strings.Join([]string{
		"⏺ Skill(deploy-check)",
		"  ⎿  Loaded skill",
		"",
		"  Ran 1 shell command",
		"",
		"⏺ Reading the two release pipeline deploy jobs · 23s",
		"  ⎿  $ export PATH=/usr/bin:/bin",
		"     for job in release/job/web-app… (24s · 33 lines)",
		"     (ctrl+b twice to run in background)",
		"",
		"✢ Lollygagging… (9m 58s · ↓ 12.7k tokens)",
		"  ⎿  Tip: Use /btw to ask a side question",
		"────────────────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────────────────",
	}, "\n")
	got = paneActivityDetail(ToolClaude, scrBullet)
	if len(got) != 3 || got[0] != "Reading the two release pipeline deploy jobs · 23s" {
		t.Fatalf("paneActivityDetail(bullet) = %#v", got)
	}

	// Multiline queued message with an internal blank line must still be skipped to reach the running tool.
	scrMultiQueue := strings.Join([]string{
		"⏺ Running rollout check · 45s",
		"  ⎿  $ kubectl rollout status deploy/web (45s · 4 lines)",
		"",
		"❯ First paragraph of queued prompt",
		"",
		"  Second paragraph after blank line",
		"  ⎿  Queued · ctrl+x ctrl+s to send now",
		"",
		"✢ Thinking… (1m 5s)",
		"────────────────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────────────────",
	}, "\n")
	got = paneActivityDetail(ToolClaude, scrMultiQueue)
	if len(got) != 2 || got[0] != "Running rollout check · 45s" {
		t.Fatalf("paneActivityDetail(multiline queued) = %#v", got)
	}
}

func TestPaneActivityDetailIdleSettledAndCodex(t *testing.T) {
	if got := paneActivityDetail(ToolClaude, screenFixture(t, "claude-idle.txt")); got != nil {
		t.Fatalf("idle screen returned detail: %#v", got)
	}
	// Finished tool block above spinner must not be treated as live detail.
	settled := strings.Join([]string{
		"⏺ Skill(deploy-check)",
		"  ⎿  Loaded skill",
		"",
		"  Ran 4 shell commands",
		"",
		"✢ Thinking… (12s)",
		"────────────────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────────────────",
	}, "\n")
	if got := paneActivityDetail(ToolClaude, settled); got != nil {
		t.Fatalf("settled screen returned detail: %#v", got)
	}
	// Finished command whose stdout starts with "Running " (no ellipsis) must not trigger live detail.
	settledStdout := strings.Join([]string{
		"⏺ Bash(npm test)",
		"  ⎿  Running 12 tests",
		"     Exit code 0",
		"",
		"✢ Thinking… (5s)",
		"────────────────────────────────────────────────────",
		"❯ ",
		"────────────────────────────────────────────────────",
	}, "\n")
	if got := paneActivityDetail(ToolClaude, settledStdout); got != nil {
		t.Fatalf("settled stdout returned detail: %#v", got)
	}
	if got := paneActivityDetail(ToolClaude, screenClaudeRm); got != nil {
		t.Fatalf("prompt screen returned detail: %#v", got)
	}

	codexLive := "• Running go test ./...\n  └ ok cmd/agent-monitor\n\n• Working (8s • esc to interrupt)\n› \n"
	got := paneActivityDetail(ToolCodex, codexLive)
	if len(got) != 2 || got[0] != "Running go test ./..." || got[1] != "ok cmd/agent-monitor" {
		t.Fatalf("codex live detail = %#v", got)
	}
	codexDone := "• Ran go test ./...\n  └ ok\n\n• Working (8s • esc to interrupt)\n› \n"
	if got := paneActivityDetail(ToolCodex, codexDone); got != nil {
		t.Fatalf("codex settled detail = %#v", got)
	}
}
