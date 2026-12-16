package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// mcpServer is one configured MCP server of an agent CLI. It never carries headers, env values, args or tokens.
type mcpServer struct {
	Name      string `json:"name"`
	Transport string `json:"transport,omitempty"` // stdio, http, sse
	Host      string `json:"host,omitempty"`
	Scope     string `json:"scope,omitempty"`
	State     string `json:"state"` // ok, needs-auth, failed, unknown
	Raw       string `json:"raw,omitempty"`
}

type mcpGroup struct {
	Agent      string      `json:"agent"`
	Profile    string      `json:"profile,omitempty"`
	Servers    []mcpServer `json:"servers"`
	At         int64       `json:"at"` // ms of the last reading, 0 before the first
	Refreshing bool        `json:"refreshing,omitempty"`
	Error      string      `json:"error,omitempty"`
	dir        string
}

type mcpCache struct {
	mu     sync.Mutex
	groups map[string]*mcpGroup
}

var mcpStore = &mcpCache{groups: map[string]*mcpGroup{}}

const mcpTTL = 5 * time.Minute

var (
	mcpResolveBin = resolveBinary
	mcpStartRun   = startRun
	mcpRead       = readMCPGroup
	reMCPURL      = regexp.MustCompile(`(https?://[^\s?#]+)[^\s]*`)
	reMCPClaude   = regexp.MustCompile(`^(.+?): (.*) - (✔|!|✘|⏸|…|Not checked)\s*(.*)$`)
	reMCPOpenCode = regexp.MustCompile(`^([✓⚠✗○])\s+(\S.*?)\s+(connected|disabled|needs authentication|needs client registration|failed|not initialized)\b`)
)

func mcpKey(agent, profile string) string { return agent + "|" + profile }

func mcpHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

// mcpSafeRaw keeps an unparsed line for the person, minus URL queries; a line with '=' may hold a secret, so it is dropped.
func mcpSafeRaw(line string) string {
	line = strings.TrimSpace(line)
	if strings.Contains(line, "=") {
		return "(line not shown)"
	}
	line = reMCPURL.ReplaceAllString(line, "$1")
	if utf8.RuneCountInString(line) > 160 {
		line = string([]rune(line)[:160])
	}
	return line
}

func mcpClaudeScope(name string) string {
	switch {
	case strings.HasPrefix(name, "claude.ai "):
		return "connector"
	case strings.HasPrefix(name, "plugin:"):
		return "plugin"
	}
	return ""
}

// parseClaudeMCPList reads `claude mcp list`: "name: target - <icon> <status>" per server.
func parseClaudeMCPList(out string) []mcpServer {
	servers := []mcpServer{}
	for _, ln := range strings.Split(reANSI.ReplaceAllString(out, ""), "\n") {
		ln = strings.TrimRight(ln, " \t\r")
		if strings.TrimSpace(ln) == "" || strings.HasPrefix(ln, "Checking MCP server health") {
			continue
		}
		m := reMCPClaude.FindStringSubmatch(ln)
		if m == nil {
			if strings.HasPrefix(ln, " ") || strings.HasPrefix(ln, "\t") {
				continue // the continuation of a long error
			}
			servers = append(servers, mcpServer{Name: "(unparsed line)", State: "unknown", Raw: mcpSafeRaw(ln)})
			continue
		}
		s := mcpServer{Name: m[1], Scope: mcpClaudeScope(m[1]), State: "unknown"}
		target := m[2]
		switch {
		case strings.Contains(target, "(SSE)"):
			s.Transport = "sse"
		case strings.Contains(target, "(HTTP)") || strings.HasPrefix(target, "http"):
			s.Transport = "http"
		default:
			s.Transport = "stdio"
		}
		if s.Transport != "stdio" {
			s.Host = mcpHost(strings.Fields(target)[0])
		}
		status := m[3] + " " + m[4]
		switch {
		case strings.Contains(status, "Connected"):
			s.State = "ok"
		case strings.Contains(status, "Needs authentication"):
			s.State = "needs-auth"
		case strings.Contains(status, "Failed"):
			s.State = "failed"
		default:
			s.Raw = mcpSafeRaw(strings.TrimSpace(status))
		}
		servers = append(servers, s)
	}
	return servers
}

// parseCodexMCPJSON reads `codex mcp list --json`; only name, transport type, URL host and auth status are used.
func parseCodexMCPJSON(out string) ([]mcpServer, error) {
	var rows []struct {
		Name      string `json:"name"`
		Enabled   bool   `json:"enabled"`
		Transport struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"transport"`
		Auth string `json:"auth_status"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, err
	}
	servers := []mcpServer{}
	for _, r := range rows {
		s := mcpServer{Name: r.Name, State: "unknown", Transport: "stdio"}
		if r.Transport.URL != "" {
			s.Transport, s.Host = "http", mcpHost(r.Transport.URL)
		}
		switch r.Auth {
		case "not_logged_in":
			s.State = "needs-auth"
		case "o_auth", "bearer_token", "unsupported":
			s.State = "ok"
		default:
			s.Raw = "auth " + mcpSafeRaw(r.Auth)
		}
		if !r.Enabled {
			s.State, s.Raw = "unknown", "disabled"
		}
		servers = append(servers, s)
	}
	return servers, nil
}

// parseOpenCodeMCPList reads `opencode mcp list`: an icon line per server, then its URL or command.
func parseOpenCodeMCPList(out string) []mcpServer {
	servers := []mcpServer{}
	lines := strings.Split(reANSI.ReplaceAllString(out, ""), "\n")
	for i, ln := range lines {
		ln = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(ln), "│●◇◆└┌"))
		m := reMCPOpenCode.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		s := mcpServer{Name: m[2], State: "unknown", Transport: "stdio"}
		switch m[3] {
		case "connected":
			s.State = "ok"
		case "needs authentication":
			s.State = "needs-auth"
		case "failed", "needs client registration":
			s.State = "failed"
		default:
			s.Raw = m[3]
		}
		for j := i + 1; j < len(lines) && j <= i+4; j++ {
			t := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(lines[j]), "│●"))
			if strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") {
				s.Transport, s.Host = "http", mcpHost(t)
				break
			}
			if reMCPOpenCode.MatchString(t) {
				break
			}
		}
		servers = append(servers, s)
	}
	return servers
}

// parseCursorMCPConfig reads ~/.cursor/mcp.json names and URL hosts; its headers and env are never decoded.
func parseCursorMCPConfig(b []byte) ([]mcpServer, error) {
	var cfg struct {
		Servers map[string]struct {
			URL     string `json:"url"`
			Command string `json:"command"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	servers := []mcpServer{}
	for name, s := range cfg.Servers {
		row := mcpServer{Name: name, Scope: "user", State: "unknown", Transport: "stdio"}
		if s.URL != "" {
			row.Transport, row.Host = "http", mcpHost(s.URL)
		}
		servers = append(servers, row)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
	return servers, nil
}

// piMCPConfigPath is Pi's global mcp.json path, honoring PI_CODING_AGENT_DIR.
func piMCPConfigPath() string {
	if v := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); v != "" {
		return filepath.Join(v, "mcp.json")
	}
	return filepath.Join(homeDir(), ".pi", "agent", "mcp.json")
}

// parsePiMCPConfig reads ~/.pi/agent/mcp.json names, transports and URL hosts without decoding secrets.
func parsePiMCPConfig(b []byte) ([]mcpServer, error) {
	var cfg struct {
		Servers map[string]struct {
			Type    string `json:"type"`
			URL     string `json:"url"`
			Command string `json:"command"`
			Enabled *bool  `json:"enabled"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	servers := []mcpServer{}
	for name, s := range cfg.Servers {
		row := mcpServer{Name: name, Scope: "user", State: "unknown", Transport: "stdio"}
		if s.URL != "" {
			row.Transport, row.Host = "http", mcpHost(s.URL)
			if strings.EqualFold(s.Type, "sse") {
				row.Transport = "sse"
			}
		}
		if s.Enabled != nil && !*s.Enabled {
			row.Raw = "disabled"
		}
		servers = append(servers, row)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].Name < servers[j].Name })
	return servers, nil
}

func runMCPCmd(bin, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = homeDir()
	if dir != "" {
		cmd.Env = claudeSpawnEnv(os.Environ(), dir)
	}
	out, err := cmd.Output()
	return string(out), err
}

// readMCPGroup reads one agent's servers with the cheapest source that CLI has.
func readMCPGroup(agent, dir string) ([]mcpServer, error) {
	switch agent {
	case "claude":
		out, err := runMCPCmd(mcpResolveBin("claude"), dir, "mcp", "list")
		if err != nil && out == "" {
			return nil, err
		}
		return parseClaudeMCPList(out), nil
	case "codex":
		out, err := runMCPCmd(mcpResolveBin("codex"), "", "mcp", "list", "--json")
		if err != nil {
			return nil, err
		}
		return parseCodexMCPJSON(out)
	case "opencode":
		out, err := runMCPCmd(mcpResolveBin("opencode"), "", "mcp", "list")
		if err != nil && out == "" {
			return nil, err
		}
		return parseOpenCodeMCPList(out), nil
	case "cursor":
		b, err := os.ReadFile(filepath.Join(homeDir(), ".cursor", "mcp.json"))
		if err != nil {
			return nil, err
		}
		return parseCursorMCPConfig(b)
	case "pi":
		b, err := os.ReadFile(piMCPConfigPath())
		if err != nil {
			if os.IsNotExist(err) {
				return []mcpServer{}, nil
			}
			return nil, err
		}
		return parsePiMCPConfig(b)
	}
	return nil, os.ErrInvalid
}

type mcpTarget struct{ agent, profile, dir string }

// mcpTargets lists what is installed: Claude per profile, then Codex, Cursor Agent, opencode and pi.
func mcpTargets() []mcpTarget {
	var ts []mcpTarget
	if mcpResolveBin("claude") != "" {
		for _, p := range claudeProfiles() {
			ts = append(ts, mcpTarget{"claude", p.Name, p.Dir})
		}
	}
	for _, a := range []struct{ agent, bin string }{{"codex", "codex"}, {"cursor", "cursor-agent"}, {"opencode", "opencode"}, {"pi", "pi"}} {
		if mcpResolveBin(a.bin) != "" {
			ts = append(ts, mcpTarget{a.agent, "", ""})
		}
	}
	return ts
}

func (c *mcpCache) refresh(t mcpTarget) {
	key := mcpKey(t.agent, t.profile)
	c.mu.Lock()
	g := c.groups[key]
	if g == nil {
		g = &mcpGroup{Agent: t.agent, Profile: t.profile, Servers: []mcpServer{}}
		c.groups[key] = g
	}
	if g.Refreshing {
		c.mu.Unlock()
		return
	}
	g.Refreshing, g.dir = true, t.dir
	c.mu.Unlock()
	go func() {
		servers, err := mcpRead(t.agent, t.dir)
		c.mu.Lock()
		defer c.mu.Unlock()
		g.Refreshing, g.At = false, time.Now().UnixMilli()
		if err != nil {
			g.Error = "could not read the list: " + mcpSafeRaw(strings.SplitN(err.Error(), "\n", 2)[0])
			return
		}
		g.Error, g.Servers = "", servers
	}()
}

// snapshot returns the cached groups and starts a background read for any that is missing or older than the TTL.
func (c *mcpCache) snapshot(force bool) []mcpGroup {
	targets := mcpTargets()
	out := make([]mcpGroup, 0, len(targets))
	for _, t := range targets {
		c.mu.Lock()
		g := c.groups[mcpKey(t.agent, t.profile)]
		stale := g == nil || force || time.Since(time.UnixMilli(g.At)) > mcpTTL
		c.mu.Unlock()
		if stale {
			c.refresh(t)
		}
		c.mu.Lock()
		cp := *c.groups[mcpKey(t.agent, t.profile)]
		cp.Servers = append([]mcpServer{}, cp.Servers...)
		c.mu.Unlock()
		out = append(out, cp)
	}
	return out
}

func (c *mcpCache) has(agent, profile, server string) (mcpGroup, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.groups[mcpKey(agent, profile)]
	if g == nil {
		return mcpGroup{}, false
	}
	for _, s := range g.Servers {
		if s.Name == server {
			return *g, true
		}
	}
	return mcpGroup{}, false
}

// mcpAuthCommand is the fixed sign-in or sign-out command line of a CLI; ok is false when it has none.
func mcpAuthCommand(agent, dir, verb, server string) (string, bool) {
	var bin, args string
	switch agent {
	case "claude":
		bin, args = mcpResolveBin("claude"), "mcp "+verb
	case "codex":
		bin, args = mcpResolveBin("codex"), "mcp "+verb
	case "cursor":
		if verb != "login" {
			return "", false
		}
		bin, args = mcpResolveBin("cursor-agent"), "mcp login"
	case "opencode":
		bin, args = mcpResolveBin("opencode"), "mcp "+map[string]string{"login": "auth", "logout": "logout"}[verb]
	case "pi":
		bin, args = mcpResolveBin("pi"), "mcp "+verb
	}
	if bin == "" {
		return "", false
	}
	prefix := ""
	if agent == "claude" {
		prefix = claudeShellPrefix(dir)
	}
	return prefix + shQuote(bin) + " " + args + " " + shQuote(server), true
}

func registerMCPRoutes(mux *http.ServeMux) {
	bad := func(w http.ResponseWriter, code int, msg string) {
		writeJSONStatus(w, code, map[string]any{"error": msg})
	}
	mux.HandleFunc("GET /api/mcp/servers", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"groups": mcpStore.snapshot(r.URL.Query().Get("refresh") == "1"), "ttlSec": int(mcpTTL.Seconds())})
	})
	for _, verb := range []string{"login", "logout"} {
		mux.HandleFunc("POST /api/mcp/servers/"+verb, func(w http.ResponseWriter, r *http.Request) {
			var in struct{ Agent, Profile, Server string }
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in) != nil || in.Agent == "" || in.Server == "" {
				bad(w, http.StatusBadRequest, "send {agent, profile, server}")
				return
			}
			g, ok := mcpStore.has(in.Agent, in.Profile, in.Server)
			if !ok || strings.HasPrefix(in.Server, "-") || strings.ContainsAny(in.Server, "\x00\r\n") {
				bad(w, http.StatusBadRequest, "server is not in the list of this agent; refresh the list")
				return
			}
			dir := g.dir
			cmd, ok := mcpAuthCommand(in.Agent, dir, verb, in.Server)
			if !ok {
				bad(w, http.StatusNotImplemented, in.Agent+" has no mcp "+verb+" command")
				return
			}
			who := "you"
			if d := callerDevice(r); d != nil && d.Name != "" {
				who = d.Name
			}
			run, err := mcpStartRun(cmd, homeDir(), who, "MCP "+verb+": "+in.Server, 15*time.Minute)
			if err != nil {
				bad(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, map[string]any{"id": run.ID, "runId": run.ID, "command": cmd})
		})
	}
}
