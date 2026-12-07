package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseClaudeMCPList(t *testing.T) {
	out := "Checking MCP server health…\n\n" +
		"claude.ai Slack: https://mcp.slack.com/mcp - ✔ Connected\n" +
		"claude.ai Notion: https://mcp.notion.com/mcp - ! Needs authentication\n" +
		"clickstack-prod: https://mcp.clickhouse.cloud/clickstack?k=1 (HTTP) - ✘ Failed to connect — ECONNRESET\n" +
		"local-db: /usr/bin/db --token abc - ✔ Connected\n" +
		"proj: /bin/x - ⏸ Pending approval\n" +
		"something odd with a key=secret\n"
	got := parseClaudeMCPList(out)
	if len(got) != 6 {
		t.Fatalf("got %d rows: %+v", len(got), got)
	}
	want := []struct{ name, state, transport, host string }{
		{"claude.ai Slack", "ok", "http", "mcp.slack.com"},
		{"claude.ai Notion", "needs-auth", "http", "mcp.notion.com"},
		{"clickstack-prod", "failed", "http", "mcp.clickhouse.cloud"},
		{"local-db", "ok", "stdio", ""},
		{"proj", "unknown", "stdio", ""},
		{"(unparsed line)", "unknown", "", ""},
	}
	for i, w := range want {
		g := got[i]
		if g.Name != w.name || g.State != w.state || g.Transport != w.transport || g.Host != w.host {
			t.Errorf("row %d: %+v, want %+v", i, g, w)
		}
	}
	if got[0].Scope != "connector" || got[4].Raw != "⏸ Pending approval" || got[5].Raw != "(line not shown)" {
		t.Errorf("scope or raw wrong: %+v", got)
	}
}

func TestParseCodexMCPJSON(t *testing.T) {
	in := `[{"name":"a","enabled":true,"transport":{"type":"streamable_http","url":"https://x.example.com/mcp?t=1","http_headers":{"Authorization":"SECRET"}},"auth_status":"not_logged_in"},
{"name":"b","enabled":true,"transport":{"type":"stdio","command":"/bin/b","env":{"K":"SECRET"}},"auth_status":"unsupported"},
{"name":"c","enabled":false,"transport":{"type":"stdio"},"auth_status":"weird"}]`
	got, err := parseCodexMCPJSON(in)
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %+v", err, got)
	}
	if got[0].State != "needs-auth" || got[0].Host != "x.example.com" || got[1].State != "ok" || got[1].Transport != "stdio" || got[2].State != "unknown" || got[2].Raw != "disabled" {
		t.Errorf("%+v", got)
	}
	if strings.Contains(strings.Join([]string{got[0].Raw, got[1].Raw, got[0].Host}, " "), "SECRET") {
		t.Error("a secret leaked")
	}
	if _, err := parseCodexMCPJSON("not json"); err == nil {
		t.Error("bad json must fail")
	}
}

func TestParseOpenCodeAndCursor(t *testing.T) {
	out := "\x1b[0m┌  MCP Servers\n│\n●  ✓ one \x1b[90mconnected\n│      /bin/one serve\n│\n●  ⚠ two \x1b[90mneeds authentication\n│      https://mcp.two.dev/sse\n│\n●  ✗ three failed\n│      bad\n│      https://three.dev\n│\n└  3 server(s)\n"
	got := parseOpenCodeMCPList(out)
	if len(got) != 3 || got[0].State != "ok" || got[0].Transport != "stdio" || got[1].State != "needs-auth" || got[1].Host != "mcp.two.dev" || got[2].State != "failed" {
		t.Fatalf("%+v", got)
	}
	cs, err := parseCursorMCPConfig([]byte(`{"mcpServers":{"z":{"url":"https://h.example.com/mcp","headers":{"A":"SECRET"}},"a":{"command":"x","env":{"K":"SECRET"}}}}`))
	if err != nil || len(cs) != 2 || cs[0].Name != "a" || cs[0].Transport != "stdio" || cs[1].Host != "h.example.com" || cs[1].State != "unknown" {
		t.Fatalf("%v %+v", err, cs)
	}
}

func TestMCPLoginRouteValidatesTheName(t *testing.T) {
	oldBin, oldStart, oldStore := mcpResolveBin, mcpStartRun, mcpStore
	t.Cleanup(func() { mcpResolveBin, mcpStartRun, mcpStore = oldBin, oldStart, oldStore })
	mcpResolveBin = func(c string) string { return "/opt/" + c }
	var started []string
	mcpStartRun = func(cmd, cwd, agent, reason string, timeout time.Duration) (*loginRun, error) {
		started = append(started, cmd)
		return &loginRun{ID: "r1"}, nil
	}
	mcpStore = &mcpCache{groups: map[string]*mcpGroup{
		mcpKey("codex", ""):      {Agent: "codex", Servers: []mcpServer{{Name: "doit"}, {Name: "-evil"}}},
		mcpKey("claude", "work"): {Agent: "claude", Profile: "work", dir: "/tmp/cfg", Servers: []mcpServer{{Name: "claude.ai Slack"}, {Name: "it's"}}},
		mcpKey("cursor", ""):     {Agent: "cursor", Servers: []mcpServer{{Name: "c1"}}},
		mcpKey("opencode", ""):   {Agent: "opencode", Servers: []mcpServer{{Name: "o1"}}},
	}}
	mux := http.NewServeMux()
	registerMCPRoutes(mux)
	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(body)))
		return w
	}
	for _, body := range []string{
		`{"agent":"codex","server":"nope"}`,
		`{"agent":"codex","server":"doit; rm -rf ~"}`,
		`{"agent":"codex","server":"$(id)"}`,
		`{"agent":"codex","server":"-evil"}`,
		`{"agent":"codex","profile":"work","server":"doit"}`,
		`{"agent":"claude","server":"claude.ai Slack"}`,
		`{"agent":"codex"}`,
	} {
		if w := post("/api/mcp/servers/login", body); w.Code != 400 {
			t.Errorf("%s: code %d", body, w.Code)
		}
	}
	if len(started) != 0 {
		t.Fatalf("a rejected name started %v", started)
	}
	cases := []struct{ path, body, want string }{
		{"/api/mcp/servers/login", `{"agent":"codex","server":"doit"}`, `'/opt/codex' mcp login 'doit'`},
		{"/api/mcp/servers/login", `{"agent":"claude","profile":"work","server":"claude.ai Slack"}`, `CLAUDE_CONFIG_DIR='/tmp/cfg' '/opt/claude' mcp login 'claude.ai Slack'`},
		{"/api/mcp/servers/login", `{"agent":"claude","profile":"work","server":"it's"}`, `CLAUDE_CONFIG_DIR='/tmp/cfg' '/opt/claude' mcp login 'it'\''s'`},
		{"/api/mcp/servers/login", `{"agent":"cursor","server":"c1"}`, `'/opt/cursor-agent' mcp login 'c1'`},
		{"/api/mcp/servers/login", `{"agent":"opencode","server":"o1"}`, `'/opt/opencode' mcp auth 'o1'`},
		{"/api/mcp/servers/logout", `{"agent":"codex","server":"doit"}`, `'/opt/codex' mcp logout 'doit'`},
	}
	for _, c := range cases {
		started = nil
		w := post(c.path, c.body)
		if w.Code != 200 || len(started) != 1 || started[0] != c.want || !strings.Contains(w.Body.String(), `"runId":"r1"`) {
			t.Errorf("%s: code %d started %q, want %q", c.body, w.Code, started, c.want)
		}
	}
	if w := post("/api/mcp/servers/logout", `{"agent":"cursor","server":"c1"}`); w.Code != http.StatusNotImplemented {
		t.Errorf("cursor has no logout: %d", w.Code)
	}
}

func TestMCPCacheServesAndRefreshes(t *testing.T) {
	oldBin, oldRead := mcpResolveBin, mcpRead
	t.Cleanup(func() { mcpResolveBin, mcpRead = oldBin, oldRead })
	mcpResolveBin = func(c string) string {
		if c == "codex" {
			return "/opt/codex"
		}
		return ""
	}
	calls := make(chan struct{}, 4)
	mcpRead = func(agent, dir string) ([]mcpServer, error) {
		calls <- struct{}{}
		return []mcpServer{{Name: "s", State: "ok"}}, nil
	}
	c := &mcpCache{groups: map[string]*mcpGroup{}}
	first := c.snapshot(false)
	if len(first) != 1 || len(first[0].Servers) != 0 {
		t.Fatalf("first read must not wait: %+v", first)
	}
	<-calls
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if g := c.snapshot(false); g[0].At > 0 && !g[0].Refreshing {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	g := c.snapshot(false)
	if len(g[0].Servers) != 1 || g[0].At == 0 || len(calls) != 0 {
		t.Fatalf("a fresh cache must not read again: %+v", g)
	}
	c.snapshot(true)
	select {
	case <-calls:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh=1 must read again")
	}
}

func TestMCPRouteLevels(t *testing.T) {
	for _, c := range []struct {
		m, p string
		want Level
	}{
		{"GET", "/api/mcp/servers", LevelView},
		{"POST", "/api/mcp/servers/login", LevelControl},
		{"POST", "/api/mcp/servers/logout", LevelControl},
	} {
		if got := routeLevel(c.m, c.p); got != c.want {
			t.Errorf("%s %s: %v, want %v", c.m, c.p, got, c.want)
		}
	}
}
