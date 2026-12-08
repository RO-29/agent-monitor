package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const slFixture = `{"session_id":"s-1","model":{"id":"claude-opus-4","display_name":"Opus"},
"context_window":{"used_percentage":42},
"rate_limits":{"five_hour":{"used_percentage":30.5,"resets_at":1790000000},"seven_day":{"used_percentage":12,"resets_at":1790500000}}}`

func slEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".am"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	return home
}

func collect(t *testing.T, stdin string, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := runStatuslineCollect(args, strings.NewReader(stdin), &out, usageNow)
	return code, out.String()
}

func readSaved(t *testing.T, path string) slSaved {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st slSaved
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestStatuslineCollectWritesPerLoginFiles(t *testing.T) {
	home := slEnv(t)
	code, out := collect(t, slFixture, "--chain", "cat >/dev/null; printf 'PREV LINE'")
	if code != 0 || out != "PREV LINE" {
		t.Fatalf("chain output %d %q", code, out)
	}
	def := filepath.Join(home, ".am", "statusline", "default.json")
	st := readSaved(t, def)
	if st.SessionID != "s-1" || st.Model != "claude-opus-4" || *st.RateLimits["five_hour"].UsedPercentage != 30.5 ||
		st.UpdatedAt != float64(usageNow.Unix()) {
		t.Fatalf("default file %+v", st)
	}
	if fi, _ := os.Stat(def); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}

	work := filepath.Join(home, ".claude-work")
	t.Setenv("CLAUDE_CONFIG_DIR", work)
	code, out = collect(t, slFixture)
	if code != 0 || !strings.Contains(out, "Opus") || !strings.Contains(out, "5h 30%") || !strings.Contains(out, "7d 12%") || !strings.Contains(out, "ctx 42%") {
		t.Fatalf("compact line %d %q", code, out)
	}
	wf := statuslineFile(filepath.Join(home, ".am"), home, work)
	if wf == def || readSaved(t, wf).ConfigDir != work {
		t.Fatalf("named dir file %s", wf)
	}
	if statuslineFile(filepath.Join(home, ".am"), home, filepath.Join(home, ".claude")) != def {
		t.Fatal("the home default dir must share the default file")
	}
}

func TestStatuslineCollectMalformedInput(t *testing.T) {
	home := slEnv(t)
	for _, in := range []string{"", "not json", `{"rate_limits":"x"}`, `{"rate_limits":{}}`} {
		code, out := collect(t, in)
		if code != 0 || strings.TrimSpace(out) == "" {
			t.Fatalf("input %q: code %d out %q", in, code, out)
		}
	}
	code, out := collect(t, "garbage", "--chain", "printf 'kept'")
	if code != 0 || out != "kept" {
		t.Fatalf("chain on bad input %d %q", code, out)
	}
	code, out = collect(t, slFixture, "--chain", "exit 3")
	if code != 0 || !strings.Contains(out, "5h 30%") {
		t.Fatalf("failed chain falls back to the compact line: %d %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".am", "statusline", "default.json")); err != nil {
		t.Fatal("a valid reading is saved even when the chain fails")
	}
}

func writeSL(t *testing.T, path string, at time.Time, five, week float64) {
	t.Helper()
	st := slSaved{UpdatedAt: float64(at.Unix()), RateLimits: map[string]slWindow{
		"five_hour": {UsedPercentage: &five, ResetsAt: float64(usageNow.Add(2 * time.Hour).Unix())},
		"seven_day": {UsedPercentage: &week, ResetsAt: float64(usageNow.Add(48 * time.Hour).Unix())}}}
	b, _ := json.Marshal(st)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUsageClaudeNewestSourcePerLogin(t *testing.T) {
	home := usageHome(t)
	work := filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(filepath.Join(work, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSL(t, filepath.Join(home, ".dietclaude", "state.json"), usageNow.Add(-30*time.Minute), 10, 20)
	writeSL(t, statuslineFile(home, home, ""), usageNow.Add(-time.Minute), 11, 21)
	writeSL(t, statuslineFile(home, home, work), usageNow.Add(-3*time.Hour), 55, 66)
	newU := func() *usageLimits {
		return newUsageLimits(home, filepath.Join(home, "hist.json"), func() time.Time { return usageNow })
	}

	r := newU().get()
	def, wk := r.Agents[0], r.Agents[len(r.Agents)-1]
	if wk.Profile != "work" {
		t.Fatalf("agents %+v", r.Agents)
	}
	if w := findWin(def, "5h"); w.UsedPercent == nil || *w.UsedPercent != 11 || def.Source != "agent-monitor status line collector" ||
		def.SourcePath != "~/statusline/default.json" || def.Stale {
		t.Fatalf("default card %+v source %q path %q", w, def.Source, def.SourcePath)
	}
	if def.MeasuredAt != usageNow.Add(-time.Minute).UnixMilli() {
		t.Fatalf("measuredAt %d", def.MeasuredAt)
	}
	w5, ww := findWin(wk, "5h"), findWin(wk, "weekly")
	if w5.UsedPercent == nil || *w5.UsedPercent != 55 || ww.UsedPercent == nil || *ww.UsedPercent != 66 {
		t.Fatalf("work card must show its own reading: %+v", wk.Windows)
	}
	if !wk.Stale || !strings.Contains(wk.Note, "Confirm wiring for this login in Settings, Agents to get a live reading.") {
		t.Fatalf("stale work card note %q stale %v", wk.Note, wk.Stale)
	}

	settings := `{"statusLine":{"type":"command","command":"am statusline-collect"}}`
	if err := os.WriteFile(filepath.Join(work, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	wk = newU().get().Agents[len(r.Agents)-1]
	if strings.Contains(wk.Note, "Confirm wiring") || !wk.Stale {
		t.Fatalf("a collected login gets no wiring hint: %q", wk.Note)
	}

	writeSL(t, filepath.Join(home, ".dietclaude", "state.json"), usageNow.Add(-10*time.Second), 12, 22)
	def = newU().get().Agents[0]
	// Every login writes that copy, so a newer one must not replace the login's own reading.
	if w := findWin(def, "5h"); w.UsedPercent == nil || *w.UsedPercent != 11 || def.Source != "agent-monitor status line collector" {
		t.Fatalf("the shared third-party copy replaced the default login's own reading: %+v %q", w, def.Source)
	}
}

func TestUsageClaudeLoginWithoutAnyReading(t *testing.T) {
	home := usageHome(t)
	a := newUsageLimits(home, filepath.Join(home, "hist.json"), func() time.Time { return usageNow }).get().Agents[0]
	if a.MeasuredAt != 0 || !strings.Contains(a.Note, "Confirm wiring for this login in Settings, Agents") {
		t.Fatalf("note %q", a.Note)
	}
}
