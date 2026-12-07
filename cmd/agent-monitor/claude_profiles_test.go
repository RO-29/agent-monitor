package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const profileSession = "11111111-2222-3333-4444-555555555555"

// profileHome is a home with the default login and a second one in ~/.claude-work.
func profileHome(t *testing.T) (home, work string) {
	t.Helper()
	home = usageHome(t)
	work = filepath.Join(home, ".claude-work")
	if err := os.MkdirAll(filepath.Join(work, "projects", "-w-app"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(home, ".am"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("AGENT_MONITOR_CLAUDE_DIRS", "")
	return home, work
}

func TestClaudeProfilesDiscover(t *testing.T) {
	home, work := profileHome(t)
	writeFile(t, filepath.Join(home, ".claude.json"), "{}")
	writeFile(t, filepath.Join(home, ".claude.json.backup"), "{}")
	writeFile(t, filepath.Join(home, ".claude-empty", "notes.txt"), "x") // no projects, no login: not a config dir
	if err := os.Symlink(filepath.Join(home, ".claude"), filepath.Join(home, ".claude-link")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	writeFile(t, filepath.Join(other, ".claude.json"), "{}")
	ps := discoverClaudeProfiles(home, "", other+string(os.PathListSeparator)+"relative/dir", nil)
	if len(ps) != 3 {
		t.Fatalf("profiles %+v", ps)
	}
	if ps[0].Name != "" || ps[0].Dir != filepath.Join(home, ".claude") || ps[0].Cfg != filepath.Join(home, ".claude.json") {
		t.Fatalf("default %+v", ps[0])
	}
	if ps[1].Name != "work" || ps[1].Dir != work || ps[1].Cfg != filepath.Join(work, ".claude.json") {
		t.Fatalf("work %+v", ps[1])
	}
	if ps[2].Name != "elsewhere" || ps[2].Dir != other {
		t.Fatalf("env dir %+v", ps[2])
	}
	// A daemon started with CLAUDE_CONFIG_DIR keeps that dir first and still sees ~/.claude.
	ps = discoverClaudeProfiles(home, work, "", nil)
	if ps[0].Dir != work || ps[0].Name != "" || len(ps) != 2 || ps[1].Name != "main" || ps[1].Cfg != filepath.Join(home, ".claude.json") {
		t.Fatalf("env default %+v", ps)
	}
}

func TestClaudeSpawnEnvAndPrefix(t *testing.T) {
	home, work := profileHome(t)
	writeFile(t, filepath.Join(home, ".claude.json"), "{}")
	base := []string{"A=1", "CLAUDE_CONFIG_DIR=/stale", "B=2"}
	if got := strings.Join(claudeSpawnEnv(base, ""), " "); got != "A=1 CLAUDE_CONFIG_DIR=/stale B=2" {
		t.Fatalf("no dir must change nothing: %s", got)
	}
	if got := strings.Join(claudeSpawnEnv(base, work), " "); got != "A=1 B=2 CLAUDE_CONFIG_DIR="+work {
		t.Fatalf("work: %s", got)
	}
	// The home default keeps its login in ~/.claude.json only while the variable is unset.
	if got := strings.Join(claudeSpawnEnv(base, filepath.Join(home, ".claude")), " "); got != "A=1 B=2" {
		t.Fatalf("home default: %s", got)
	}
	if got := claudeShellPrefix(work); got != "CLAUDE_CONFIG_DIR="+shellQuote(work)+" " {
		t.Fatalf("prefix %q", got)
	}
	if got := claudeShellPrefix(filepath.Join(home, ".claude")); got != "unset CLAUDE_CONFIG_DIR; " {
		t.Fatalf("home prefix %q", got)
	}
	if claudeShellPrefix("") != "" {
		t.Fatal("no dir must give no prefix")
	}
}

func TestClaudeProfileOfSessionAndResume(t *testing.T) {
	home, work := profileHome(t)
	writeFile(t, filepath.Join(home, ".claude.json"), `{"oauthAccount":{"accountUuid":"a1","emailAddress":"dev@example.com","organizationName":"Main Co"}}`)
	writeFile(t, filepath.Join(work, ".claude.json"), `{"oauthAccount":{"accountUuid":"a2","emailAddress":"dev@example.com","organizationName":"Work Co"}}`)
	tr := filepath.Join(work, "projects", "-w-app", profileSession+".jsonl")
	writeFile(t, tr, "{}\n")
	if got := claudeDirOfNative(profileSession); got != work {
		t.Fatalf("dir of session %q", got)
	}
	if !claudeSessionExists(profileSession) {
		t.Fatal("a session in the second config dir must exist")
	}
	s := NewStore()
	got := s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: profileSession, TranscriptPath: tr, HasTranscript: true})
	if got.Profile != "work" || got.Account != "d•••@example.com · Work Co" {
		t.Fatalf("session profile %q account %q", got.Profile, got.Account)
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "dev@") {
		t.Fatal("the full email left the daemon")
	}
	cwd := t.TempDir()
	cmds := stubTerminalStart(t)
	if _, err := startTerminal(terminalStart{Agent: "claude", Cwd: cwd, Resume: profileSession}); err != nil {
		t.Fatal(err)
	}
	if c := cmds(); len(c) != 1 || !strings.Contains(c[0], " CLAUDE_CONFIG_DIR="+shellQuote(work)+" AM_HOST_ID_ASSIGN=") {
		t.Fatalf("resume must run under the owning config dir: %v", c)
	}
	if _, err := startTerminal(terminalStart{Agent: "claude", Cwd: cwd, Profile: "work"}); err != nil {
		t.Fatal(err)
	}
	if c := cmds(); len(c) != 2 || !strings.Contains(c[1], "CLAUDE_CONFIG_DIR=") {
		t.Fatalf("a named profile must set the config dir: %v", c)
	}
	if _, err := startTerminal(terminalStart{Agent: "claude", Cwd: cwd, Profile: "nope"}); err == nil {
		t.Fatal("an unknown profile was accepted")
	}
	if _, err := startTerminal(terminalStart{Agent: "codex", Cwd: cwd, Profile: "work"}); err == nil {
		t.Fatal("a profile on codex was accepted")
	}
	if _, err := startTerminal(terminalStart{Agent: "claude", Cwd: cwd}); err != nil {
		t.Fatal(err)
	}
	if c := cmds(); strings.Contains(c[len(c)-1], "CLAUDE_CONFIG_DIR") {
		t.Fatalf("a plain start must not touch the config dir: %v", c[len(c)-1])
	}
	th := &OThread{NativeID: profileSession}
	if claudeDirOfThread(th) != work {
		t.Fatal("a thread that continues the session must use its config dir")
	}
	if d := claudeDirOfThread(&OThread{NativeID: "99999999-2222-3333-4444-555555555555", Profile: "work"}); d != work {
		t.Fatalf("a new thread on a profile: %q", d)
	}
}

func TestClaudeLearnDir(t *testing.T) {
	_, _ = profileHome(t)
	far := filepath.Join(t.TempDir(), "cfg")
	tr := filepath.Join(far, "projects", "-w", profileSession+".jsonl")
	writeFile(t, tr, "{}\n")
	learnClaudeDir(filepath.Join(far, "projects", "-w", "not-a-session.jsonl"))
	learnClaudeDir(filepath.Join(far, "other", profileSession+".jsonl"))
	if _, ok := claudeProfileOfPath(tr); ok {
		t.Fatal("a path that is not a transcript taught a dir")
	}
	learnClaudeDir(tr)
	p, ok := claudeProfileOfPath(tr)
	if !ok || p.Dir != far || p.Name != "cfg" {
		t.Fatalf("learned %+v %v", p, ok)
	}
	b, err := os.ReadFile(filepath.Join(stateDir(), claudeLearnedFile))
	if err != nil || !strings.Contains(string(b), far) {
		t.Fatalf("the learned dir was not saved: %s %v", b, err)
	}
}

func usageWithProfiles(t *testing.T, home string) []agentUsage {
	t.Helper()
	u := newUsageLimits(home, "", func() time.Time { return usageNow })
	return u.get().Agents
}

func TestUsageSecondClaudeLogin(t *testing.T) {
	home, work := profileHome(t)
	writeFile(t, filepath.Join(home, ".claude.json"), claudeCfgJSON("acct-1", "acct-1", usageNow.Add(-time.Minute), false))
	cfg2 := strings.Replace(claudeCfgJSON("acct-2", "acct-2", usageNow.Add(-2*time.Minute), true),
		`"accountUuid":"acct-2","organizationType"`, `"accountUuid":"acct-2","emailAddress":"dev@example.com","organizationName":"Work Co","organizationType"`, 1)
	writeFile(t, filepath.Join(work, ".claude.json"), cfg2)
	line := func(id string, out int64) string {
		b, _ := json.Marshal(claudeAsst(-time.Hour, id, "r-"+id, out))
		return string(b) + "\n"
	}
	writeFile(t, filepath.Join(home, ".claude", "projects", "p1", "a.jsonl"), line("m1", 100))
	writeFile(t, filepath.Join(work, "projects", "-w-app", "b.jsonl"), line("m2", 700))
	agents := usageWithProfiles(t, home)
	if agents[0].Agent != "claude" || agents[1].Agent != "codex" {
		t.Fatalf("the first cards must keep their order: %s %s", agents[0].Agent, agents[1].Agent)
	}
	last := agents[len(agents)-1]
	if last.Agent != "claude" || last.Profile != "work" || last.Account == nil || last.Account.Org != "Work Co" || last.Account.Key == agents[0].Account.Key {
		t.Fatalf("second login card %+v", last)
	}
	if w := findWin(last, "weekly"); w.UsedPercent == nil || *w.UsedPercent != 41 {
		t.Fatalf("the second login's own plan reading: %+v", w)
	}
	if last.Credits == nil || agents[0].Credits != nil {
		t.Fatalf("credits must stay with their login: %+v %+v", last.Credits, agents[0].Credits)
	}
	if got := findLocal(last, "weekly").Tokens.Output; got != 700 {
		t.Fatalf("second login tokens %d", got)
	}
	if got := findLocal(agents[0], "weekly").Tokens.Output; got != 100 {
		t.Fatalf("default login tokens %d", got)
	}
	// One person in another organisation is another plan: its own card.
	org := func(o string) string {
		return strings.Replace(claudeCfgJSON("acct-1", "acct-1", usageNow, false), `"accountUuid":"acct-1","organizationType"`, `"accountUuid":"acct-1","organizationUuid":"`+o+`","organizationType"`, 1)
	}
	writeFile(t, filepath.Join(home, ".claude.json"), org("org-a"))
	writeFile(t, filepath.Join(work, ".claude.json"), org("org-b"))
	agents = usageWithProfiles(t, home)
	if last = agents[len(agents)-1]; last.Profile != "work" || last.Account.Key == agents[0].Account.Key {
		t.Fatalf("two organisations of one person must be two cards: %+v", last.Account)
	}
	writeFile(t, filepath.Join(home, ".claude.json"), claudeCfgJSON("acct-1", "acct-1", usageNow.Add(-time.Minute), false))
	// The same login in both dirs is one card with both dirs' tokens.
	writeFile(t, filepath.Join(work, ".claude.json"), claudeCfgJSON("acct-1", "acct-1", usageNow, false))
	agents = usageWithProfiles(t, home)
	n := 0
	for _, a := range agents {
		if a.Agent == "claude" {
			n++
		}
	}
	if got := findLocal(agents[0], "weekly").Tokens.Output; n != 1 || got != 800 {
		t.Fatalf("one login in two dirs: %d cards, %d tokens", n, got)
	}
}

func TestWireSecondClaudeDir(t *testing.T) {
	e := newWenv(t)
	e.write(".claude/settings.json", "{\n}\n", 0o600)
	e.write(".claude-work/settings.json", "{\n  \"model\": \"x\"\n}\n", 0o600)
	e.write(".claude-work/.claude.json", "{}", 0o600)
	hooks := 0
	for _, r := range newWireCtx(true, nil).runAll() {
		if r.Agent == "claude" && r.Kind == "hook" && strings.Contains(r.File, ".claude-work/settings.json") && r.Action == "added" {
			hooks++
		}
	}
	if hooks != 1 {
		t.Fatalf("the second config dir got %d hook plans", hooks)
	}
}

func TestClaudePaneOfSessionFile(t *testing.T) {
	me := os.Getpid()
	reg := claudePaneOfSessionFile(claudeSessionFile{Pid: me, SessionID: "s1", Cwd: "/w", Kind: "interactive", Tmux: "my.name:@3.%12"})
	if reg == nil || reg.PaneID != "%12" || reg.AgentID != sid(ToolClaude, "s1") || reg.Pid != me || reg.Source != "session-file" {
		t.Fatalf("reg %+v", reg)
	}
	for _, sf := range []claudeSessionFile{
		{Pid: me, SessionID: "s1", Kind: "interactive"},
		{Pid: me, SessionID: "s1", Kind: "sdk", Tmux: "a:@1.%1"},
		{Pid: me, Kind: "interactive", Tmux: "a:@1.%1"},
		{Pid: 0, SessionID: "s1", Kind: "interactive", Tmux: "a:@1.%1"},
	} {
		if claudePaneOfSessionFile(sf) != nil {
			t.Fatalf("want nil for %+v", sf)
		}
	}
}
