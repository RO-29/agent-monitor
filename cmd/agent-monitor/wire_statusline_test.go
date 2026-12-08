package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const slSettings = `{
  "model": "opus",
  "statusLine": {"type": "command", "command": "other-tool statusline", "padding": 1},
  "env": {"A": "b"}
}
`

func slAllow(string) bool { return true }

func TestWireStatuslineChainsAndUnwires(t *testing.T) {
	e := newWenv(t)
	e.write(".claude/settings.json", slSettings, 0o600)
	wantAction(t, e.one("claude", "statusline"), "added")
	got := e.read(".claude/settings.json")
	if !strings.Contains(got, "statusline-collect --chain 'other-tool statusline'") || !strings.Contains(got, `"padding":1`) ||
		!strings.Contains(got, `"model": "opus"`) {
		t.Fatalf("settings after wiring:\n%s", got)
	}
	if baks, _ := filepath.Glob(filepath.Join(e.home, ".claude", "settings.json.bak-am-*")); len(baks) != 1 {
		t.Fatalf("backup files %v", baks)
	}
	wantAction(t, e.one("claude", "statusline"), "unchanged")
	if again := e.read(".claude/settings.json"); again != got {
		t.Fatal("a second run must not change the file")
	}
	if res := e.unwire("claude"); len(res) != 1 || res[0].Action != "removed" {
		t.Fatalf("unwire %+v", res)
	}
	if back := e.read(".claude/settings.json"); back != slSettings {
		t.Fatalf("unwire must restore the original:\n%s", back)
	}
	wantAction(t, e.one("claude", "statusline"), "removed by user")
}

func TestWireStatuslineWithoutPreviousCommand(t *testing.T) {
	e := newWenv(t)
	orig := "{\n  \"model\": \"opus\"\n}\n"
	e.write(".claude/settings.json", orig, 0o600)
	wantAction(t, e.one("claude", "statusline"), "added")
	if got := e.read(".claude/settings.json"); !strings.Contains(got, "statusline-collect") || strings.Contains(got, "--chain") {
		t.Fatalf("settings:\n%s", got)
	}
	e.unwire("claude")
	if back := e.read(".claude/settings.json"); back != orig {
		t.Fatalf("restored:\n%s", back)
	}

	e2 := newWenv(t)
	wantAction(t, e2.one("claude", "statusline"), "added")
	e2.unwire("claude")
	if got := e2.read(".claude/settings.json"); got != "<missing>" {
		t.Fatalf("a file we created must go away, got %q", got)
	}
}

func TestWireStatuslineNamedDirWaitsForConfirmation(t *testing.T) {
	e := newWenv(t)
	e.write(".claude-work/settings.json", slSettings, 0o600)
	e.write(".claude-work/projects/.keep", "", 0o600)
	settings := filepath.Join(e.home, ".claude-work", "settings.json")
	c := newWireCtx(false, func(k string) bool { return k != "statusline" })
	r := c.statuslineStep(settings)
	if r.Action != "skipped: waiting for your confirmation" || len(r.Entries) != 1 || !strings.Contains(r.Entries[0], "other-tool statusline") {
		t.Fatalf("held result %+v", r)
	}
	if e.read(".claude-work/settings.json") != slSettings {
		t.Fatal("nothing may be written before the user confirms")
	}
	if dry := newWireCtx(true, slAllow).statuslineStep(settings); dry.Action != "added" || e.read(".claude-work/settings.json") != slSettings {
		t.Fatalf("dry run %+v", dry)
	}
	wantAction(t, newWireCtx(false, slAllow).statuslineStep(settings), "added")
	if _, err := os.Stat(settings); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range claudeProfileRows() {
		if row.Name == "work" {
			found = true
			if !row.Statusline {
				t.Fatalf("profile row must report the collector: %+v", row)
			}
		}
	}
	if !found {
		t.Fatal("work profile not listed")
	}
}
