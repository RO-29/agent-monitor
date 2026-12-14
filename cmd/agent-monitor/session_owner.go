package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// sessionOwner is the live process that already runs a Claude or Codex session, and its tmux session.
type sessionOwner struct {
	Pid        int    `json:"pid"`
	Tmux       string `json:"tmux,omitempty"`
	Pane       string `json:"pane,omitempty"`
	Host       string `json:"hostId,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Entrypoint string `json:"entrypoint,omitempty"`
	Status     string `json:"status,omitempty"`
}

// psCommandsFn lists "pid command" lines; tests swap it.
var psCommandsFn = func() string {
	out, _ := exec.Command("ps", "-axo", "pid=,command=").Output()
	return string(out)
}

// tmuxPanesFn lists tmux panes; tests swap it.
var tmuxPanesFn = listTmuxPanes

// ownerPidAliveFn checks process liveness; tests swap it.
var ownerPidAliveFn = pidAlive

type claudeLiveSessionRec struct {
	Pid        int    `json:"pid"`
	SessionID  string `json:"sessionId"`
	Cwd        string `json:"cwd"`
	Kind       string `json:"kind"`
	Entrypoint string `json:"entrypoint"`
	Status     string `json:"status"`
	Tmux       string `json:"tmux"`
}

func claudeSessionFilesDirs() []string {
	seen := map[string]bool{}
	var dirs []string
	add := func(d string) {
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	add(filepath.Join(homeDir(), ".claude", "sessions"))
	if envDir := os.Getenv("CLAUDE_CONFIG_DIR"); envDir != "" {
		add(filepath.Join(envDir, "sessions"))
	}
	for _, p := range claudeProfiles() {
		add(filepath.Join(p.Dir, "sessions"))
	}
	return dirs
}

func parseSessionTmux(raw string) (sess, pane string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if s, rest, ok := strings.Cut(raw, ":"); ok {
		sess = s
		if i := strings.LastIndex(rest, "%"); i >= 0 {
			pane = rest[i:]
		}
		return sess, pane
	}
	return raw, ""
}

// claudeLiveSessions reads live ~/.claude/sessions/*.json records whose PIDs are running.
func claudeLiveSessions() map[string]*sessionOwner {
	out := map[string]*sessionOwner{}
	for _, dir := range claudeSessionFilesDirs() {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			var rec claudeLiveSessionRec
			if json.Unmarshal(b, &rec) != nil || rec.SessionID == "" || rec.Pid <= 0 || !ownerPidAliveFn(rec.Pid) {
				continue
			}
			tmuxSess, pane := parseSessionTmux(rec.Tmux)
			kind := rec.Kind
			if kind == "" && (rec.Entrypoint == "claude-desktop" || rec.Entrypoint == "local-agent") {
				kind = "claude-desktop"
			}
			out[rec.SessionID] = &sessionOwner{
				Pid:        rec.Pid,
				Tmux:       tmuxSess,
				Pane:       pane,
				Kind:       kind,
				Entrypoint: rec.Entrypoint,
				Status:     rec.Status,
			}
		}
	}
	return out
}

func isClaudeDesktopCmd(cmdPath string) bool {
	return strings.Contains(cmdPath, "Application Support/Claude/claude-code/") ||
		strings.Contains(cmdPath, "Claude.app/")
}

// claudeDesktopProcessOwner finds a live Claude Desktop bundled claude process owning raw.
func claudeDesktopProcessOwner(raw string) *sessionOwner {
	for _, line := range strings.Split(psCommandsFn(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.IndexAny(line, " \t")
		if idx <= 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:idx])
		if err != nil || pid <= 0 || !ownerPidAliveFn(pid) {
			continue
		}
		cmd := strings.TrimSpace(line[idx:])
		if !isClaudeDesktopCmd(cmd) {
			continue
		}
		f := strings.Fields(cmd)
		if slices.Contains(f, "--fork-session") {
			continue
		}
		for i := 0; i < len(f); i++ {
			hit := f[i] == "--resume="+raw || f[i] == "--session-id="+raw ||
				(i+1 < len(f) && f[i+1] == raw && (f[i] == "--resume" || f[i] == "-r" || f[i] == "--session-id"))
			if hit {
				return &sessionOwner{Pid: pid, Kind: "claude-desktop", Entrypoint: "claude-desktop"}
			}
		}
	}
	return nil
}

// resumePids are the agent processes whose command line resumes raw: `claude --resume <id>` or `codex resume <id>`.
// A fork writes a new session, so it does not count.
func resumePids(tool Tool, raw string) []int {
	var out []int
	for _, line := range strings.Split(psCommandsFn(), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || filepath.Base(f[1]) != string(tool) || slices.Contains(f, "--fork-session") {
			continue
		}
		for i := 2; i < len(f); i++ {
			hit := f[i] == "--resume="+raw || (i+1 < len(f) && f[i+1] == raw && (f[i] == "--resume" || f[i] == "-r" || f[i] == "resume"))
			if hit {
				if pid, err := strconv.Atoi(f[0]); err == nil {
					out = append(out, pid)
				}
				break
			}
		}
	}
	return out
}

// liveSessionOwner finds a running copy of a session: host, live Claude session file, Desktop process, or resume argv.
func liveSessionOwner(agentID string) *sessionOwner {
	tool, raw := splitAgentID(agentID)
	if raw == "" || (tool != ToolClaude && tool != ToolCodex) {
		return nil
	}
	var hosts []HostInfo
	if hostRegistry != nil {
		hosts = hostRegistry.List()
	}
	var o *sessionOwner
	if h := hostForSession(agentID); h != nil {
		o = &sessionOwner{Pid: h.AgentPid, Host: h.HostID}
	}
	if o == nil && tool == ToolClaude {
		if live := claudeLiveSessions()[raw]; live != nil {
			o = live
		}
	}
	if o == nil && tool == ToolClaude {
		o = claudeDesktopProcessOwner(raw)
	}
	if o == nil {
		// argv goes stale: a process started with --resume A that moved to B (/clear, /resume) owns B now.
		moved := map[int]bool{}
		for _, h := range hosts {
			if h.AgentPid > 0 && h.SessionID != "" && h.SessionID != raw {
				moved[h.AgentPid] = true
			}
		}
		for _, pid := range resumePids(tool, raw) {
			if !moved[pid] && ownerPidAliveFn(pid) {
				o = &sessionOwner{Pid: pid}
				break
			}
		}
	}
	if o == nil {
		return nil
	}
	pane := o.Pane
	for _, h := range hosts {
		if (o.Host != "" && h.HostID == o.Host) || (o.Pid > 0 && h.AgentPid == o.Pid) {
			o.Host, pane = h.HostID, h.TmuxPane
			break
		}
	}
	if o.Tmux == "" || o.Pane == "" {
		if panes, err := tmuxPanesFn(); err == nil {
			tree := procTree()
			for _, p := range panes {
				if (pane != "" && p.PaneID == pane) || (pane == "" && o.Pid > 0 && isDescendant(tree, p.PanePID, o.Pid)) {
					o.Tmux, o.Pane = p.SessionName, p.PaneID
					break
				}
			}
		}
	}
	return o
}

func registerSessionOwnerRoutes(mux *http.ServeMux) {
	// The CLI wrapper asks this before `claude --resume <id>`, so a session never runs twice.
	mux.HandleFunc("GET /api/session/owner/{id}", func(w http.ResponseWriter, r *http.Request) {
		o := liveSessionOwner(r.PathValue("id"))
		writeJSON(w, map[string]any{"live": o != nil, "owner": o})
	})
}
