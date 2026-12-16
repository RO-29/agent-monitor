package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// acpAgent is one registry entry that speaks the Agent Client Protocol over stdio.
type acpAgent struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
}

// orchAgentInfo is one row of GET /api/orch/agents.
type orchAgentInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	Models    []any  `json:"models,omitempty"`
	// Hint is the install command, set only while the agent is not installed.
	Hint string `json:"hint,omitempty"`
	// ModelRows is Models with a readable label; Models keeps its old shape for old clients.
	ModelRows []orchModelRow `json:"modelRows,omitempty"`
}

type orchModelRow struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Source string `json:"source,omitempty"`
	Status string `json:"status,omitempty"`
}

// cursor-agent 2026.11.05 has a hidden `acp` subcommand (loadSession false).
var acpBuiltins = []acpAgent{
	{ID: "opencode", Name: "OpenCode", Command: "opencode", Args: []string{"acp"}},
	{ID: "gemini", Name: "Gemini CLI", Command: "gemini", Args: []string{"--experimental-acp"}},
	{ID: "cursor", Name: "Cursor Agent", Command: "cursor-agent", Args: []string{"acp"}},
	{ID: "pi", Name: "Pi", Command: "pi", Args: []string{"--mode", "rpc"}},
	{ID: "hermes", Name: "Hermes", Command: "hermes", Args: []string{"acp"}},
	{ID: "goose", Name: "Goose", Command: "goose", Args: []string{"acp"}},
	{ID: "kiro", Name: "Kiro", Command: "kiro-cli", Args: []string{"acp"}},
	{ID: "grok", Name: "Grok", Command: "grok", Args: []string{"agent", "stdio"}},
	{ID: "qwen", Name: "Qwen Code", Command: "qwen", Args: []string{"--experimental-acp"}},
	{ID: "crush", Name: "Crush", Command: "crush", Args: []string{"acp"}},
}

var acpIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

const orchAgentCacheTTL = 5 * time.Minute

type orchAgentProbe struct {
	at         time.Time
	path       string
	mtime      int64
	version    string
	models     []any
	refreshing bool
}

type orchAgents struct {
	mu     sync.Mutex
	probes map[string]orchAgentProbe
	models map[string][]any
	// images records whether an ACP agent advertised promptCapabilities.image at initialize.
	images map[string]bool
	// version runs `<path> --version`; tests replace it.
	version func(path string) string
	// listModels reads the offline model list of an agent; tests replace it.
	listModels func(id, path string) []any
}

func newOrchAgents() *orchAgents {
	return &orchAgents{probes: map[string]orchAgentProbe{}, models: map[string][]any{}, images: map[string]bool{}, version: binaryVersion, listModels: listAgentModels}
}

func (a *orchAgents) setImages(id string, ok bool) {
	a.mu.Lock()
	a.images[id] = ok
	a.mu.Unlock()
}

// imageSupport reports what an ACP agent advertised; known is false before its first initialize.
func (a *orchAgents) imageSupport(id string) (ok, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ok, known = a.images[id]
	return ok, known
}

func (a *orchAgents) setModels(id string, models []any) {
	if len(models) == 0 {
		return
	}
	a.mu.Lock()
	a.models[id] = models
	a.mu.Unlock()
}

// acpRegistry returns the built-in entries overlaid by stateDir/acp-agents.json.
func (m *OrchManager) acpRegistry() []acpAgent {
	out := append([]acpAgent(nil), acpBuiltins...)
	b, err := os.ReadFile(filepath.Join(m.stateDir, "acp-agents.json"))
	if err != nil {
		return out
	}
	var user []acpAgent
	if json.Unmarshal(b, &user) != nil {
		return out
	}
	for _, u := range user {
		if !acpIDRe.MatchString(u.ID) || u.ID == "claude" || u.ID == "codex" || u.Command == "" {
			continue
		}
		if u.Name == "" {
			u.Name = u.ID
		}
		replaced := false
		for i := range out {
			if out[i].ID == u.ID {
				out[i], replaced = u, true
			}
		}
		if !replaced {
			out = append(out, u)
		}
	}
	return out
}

func (m *OrchManager) acpAgent(id string) (acpAgent, bool) {
	for _, a := range m.acpRegistry() {
		if a.ID == id {
			return a, true
		}
	}
	return acpAgent{}, false
}

// validAgent accepts claude, codex and any registry id.
func (m *OrchManager) validAgent(id string) bool {
	if id == "claude" || id == "codex" {
		return true
	}
	_, ok := m.acpAgent(id)
	return ok
}

func (m *OrchManager) agentError() error {
	ids := []string{"claude", "codex"}
	for _, a := range m.acpRegistry() {
		ids = append(ids, a.ID)
	}
	return orchBadRequest("agent must be one of " + strings.Join(ids, ", "))
}

// resolveBinary finds a command on PATH or in the usual user bin folders the daemon PATH may lack.
func resolveBinary(cmd string) string {
	if filepath.IsAbs(cmd) {
		if pathExists(cmd) {
			return cmd
		}
		return ""
	}
	if p, err := exec.LookPath(cmd); err == nil {
		return p
	}
	for _, dir := range agentBinDirs(homeDir(), filepath.Join(homeDir(), ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin") {
		if p := filepath.Join(dir, cmd); pathExists(p) {
			return p
		}
	}
	return ""
}

func binaryVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stdin = nil
	cmd.Env = binPathEnv(os.Environ(), path)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return clipString(strings.TrimSpace(firstLine(strings.TrimSpace(string(out)))), 80)
}

// fileMtime is the modification time of path (symlinks followed), or 0.
func fileMtime(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UnixNano()
	}
	return 0
}

// probe returns the cached path, version and models of one binary. A new path or mtime reprobes at once;
// an expired entry is served while one background refresh runs.
func (a *orchAgents) probe(key, id, command string) orchAgentProbe {
	path := resolveBinary(command)
	mt := fileMtime(path)
	a.mu.Lock()
	p, ok := a.probes[key]
	if ok && p.path == path && p.mtime == mt {
		if time.Since(p.at) >= orchAgentCacheTTL && !p.refreshing {
			p.refreshing = true
			a.probes[key] = p
			go a.refresh(key, id, path, mt)
		}
		a.mu.Unlock()
		return p
	}
	a.mu.Unlock()
	return a.refresh(key, id, path, mt)
}

func (a *orchAgents) refresh(key, id, path string, mt int64) orchAgentProbe {
	p := orchAgentProbe{at: time.Now(), path: path, mtime: mt}
	if path != "" {
		p.version = a.version(path)
		p.models = a.listModels(id, path)
	}
	a.mu.Lock()
	a.probes[key] = p
	a.mu.Unlock()
	return p
}

// Agents lists claude, codex and the ACP registry with install state.
func (m *OrchManager) Agents() []orchAgentInfo {
	reg := m.acpRegistry()
	out := []orchAgentInfo{
		{ID: "claude", Name: "Claude Code", Kind: "claude", Models: claudeDefaultModelIDs()},
		{ID: "codex", Name: "Codex", Kind: "codex"},
	}
	cmds := []string{claudeBinary(), codexBinary()}
	for _, r := range reg {
		out = append(out, orchAgentInfo{ID: r.ID, Name: r.Name, Kind: "acp"})
		cmds = append(cmds, r.Command)
	}
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := m.agents.probe(out[i].ID+"\x00"+cmds[i], out[i].ID, cmds[i])
			out[i].Installed, out[i].Path, out[i].Version = p.path != "", p.path, p.version
			if out[i].Models == nil {
				out[i].Models = p.models
			}
		}(i)
	}
	wg.Wait()
	m.agents.mu.Lock()
	for i := range out {
		if ms := m.agents.models[out[i].ID]; len(ms) > 0 {
			out[i].Models = ms
		}
	}
	m.agents.mu.Unlock()
	for i := range out {
		if out[i].ID == "pi" && !out[i].Installed {
			out[i].Hint = piInstallHint
		}
		out[i].ModelRows = orchModelRows(out[i])
	}
	return out
}

// orchModelRows gives each model a label: the served name, the Claude rule, or none.
func orchModelRows(a orchAgentInfo) []orchModelRow {
	var rows []orchModelRow
	byID := map[string]claudeModel{}
	if a.ID == "claude" {
		if ps := claudeProfiles(); len(ps) > 0 {
			for _, m := range claudeModelsCached(ps[0]) {
				byID[m.ID] = m
			}
		}
	}
	for _, m := range a.Models {
		switch v := m.(type) {
		case string:
			r := orchModelRow{ID: v, Label: claudeModelLabel(v)}
			if cm, ok := byID[v]; ok {
				r.Label, r.Source, r.Status = cm.Label, cm.Source, cm.Status
			}
			rows = append(rows, r)
		case map[string]any:
			id, _ := v["id"].(string)
			name, _ := v["name"].(string)
			if name == "" {
				name = id
			}
			if l := loadModelCatalog().Agents[a.ID].label(id); l != "" && v["name"] == nil {
				name = l
			}
			rows = append(rows, orchModelRow{ID: id, Label: name})
		}
	}
	return rows
}

func (m *OrchManager) agentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/orch/agents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, m.Agents())
	})
	for _, field := range []string{"model", "mode"} {
		field := field
		mux.HandleFunc("POST /api/orch/threads/{id}/"+field, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Value string `json:"value"`
				Model string `json:"model"`
				Mode  string `json:"mode"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
				orchWriteErr(w, orchBadRequest("value is required"))
				return
			}
			val := strings.TrimSpace(firstOf(in.Value, in.Model, in.Mode))
			if val == "" {
				orchWriteErr(w, orchBadRequest("value is required"))
				return
			}
			if field == "mode" && denyNoApprovals(w, r, "", val, "") {
				return
			}
			if err := m.setAcpSetting(r.PathValue("id"), field, val); err != nil {
				orchWriteErr(w, err)
				return
			}
			th, _ := m.store.Thread(r.PathValue("id"))
			writeJSON(w, map[string]any{"ok": true, "thread": th})
		})
	}
	mux.HandleFunc("POST /api/orch/threads/{id}/effort", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Effort string `json:"effort"`
			Value  string `json:"value"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("effort is required"))
			return
		}
		val := strings.TrimSpace(firstOf(in.Effort, in.Value))
		if val == "" {
			orchWriteErr(w, orchBadRequest("effort is required"))
			return
		}
		if err := m.setThreadEffort(r.PathValue("id"), val); err != nil {
			orchWriteErr(w, err)
			return
		}
		th, _ := m.store.Thread(r.PathValue("id"))
		writeJSON(w, map[string]any{"ok": true, "effort": val, "thread": th})
	})
}

// cursorACPArgs appends Cursor-specific CLI flags (-w, --worktree-base, --add-dir, --auto-review, --sandbox).
func cursorACPArgs(a acpAgent, th *OThread) []string {
	args := append([]string(nil), a.Args...)
	if a.ID != "cursor" || th == nil {
		return args
	}
	for _, dir := range th.AddDirs {
		if dir = strings.TrimSpace(dir); dir != "" && filepath.IsAbs(dir) {
			args = append(args, "--add-dir", filepath.Clean(dir))
		}
	}
	if th.Sandbox == "enabled" || th.Sandbox == "disabled" {
		args = append(args, "--sandbox", th.Sandbox)
	}
	if th.CursorAutoReview {
		args = append(args, "--auto-review")
	}
	if base := strings.TrimSpace(th.WorktreeBase); base != "" && !strings.HasPrefix(base, "-") {
		args = append(args, "--worktree-base", base)
	}
	// Place -w last because its optional [name] argument must not consume the acp subcommand.
	if wt := strings.TrimSpace(th.CursorWorktree); wt != "" && !strings.HasPrefix(wt, "-") {
		if wt == "true" || wt == "auto" {
			args = append(args, "-w")
		} else {
			args = append(args, "-w", wt)
		}
	}
	return args
}

func acpCommandFor(a acpAgent) (*exec.Cmd, error) {
	return acpCommandForThread(a, nil)
}

func acpCommandForThread(a acpAgent, th *OThread) (*exec.Cmd, error) {
	path := resolveBinary(a.Command)
	if path == "" {
		return nil, fmt.Errorf("%s is not installed (%s not found)", a.Name, a.Command)
	}
	cmd := exec.Command(path, cursorACPArgs(a, th)...)
	cmd.Env = binPathEnv(os.Environ(), path)
	return cmd, nil
}

var threadEffortState = struct {
	mu sync.Mutex
	m  map[string]string
}{m: map[string]string{}}

func setStoredThreadEffort(id, val string) {
	threadEffortState.mu.Lock()
	threadEffortState.m[id] = val
	threadEffortState.mu.Unlock()
}

func getStoredThreadEffort(id string) string {
	threadEffortState.mu.Lock()
	defer threadEffortState.mu.Unlock()
	return threadEffortState.m[id]
}

// setAcpSetting changes the model or mode of a driven thread.
func (m *OrchManager) setAcpSetting(id, field, value string) error {
	d, err := m.driver(id)
	if err != nil {
		return err
	}
	switch drv := d.(type) {
	case *piDriver:
		if field == "mode" {
			return orchBadRequest("pi does not support switching mode while the thread lives")
		}
		return drv.setModel(value)
	case *opencodeHTTPDriver:
		if field == "mode" {
			return drv.setMode(value)
		}
		return drv.setModel(value)
	case *acpDriver:
		if field == "mode" {
			return drv.setMode(value)
		}
		return drv.setModel(value)
	case *claudeDriver:
		if field == "mode" {
			return drv.setMode(value)
		}
		return drv.setModel(value)
	case *codexDriver:
		if field == "mode" {
			return drv.setMode(value)
		}
		return drv.setModel(value)
	default:
		return orchBadRequest("this agent does not support switching " + field + " while the thread lives")
	}
}

// setThreadEffort changes the reasoning effort of a driven thread.
func (m *OrchManager) setThreadEffort(id, value string) error {
	d, err := m.driver(id)
	if err != nil {
		return err
	}
	switch drv := d.(type) {
	case *claudeDriver:
		if err := drv.SetEffort(value); err != nil {
			return err
		}
		setStoredThreadEffort(id, strings.ToLower(strings.TrimSpace(value)))
		return nil
	case *piDriver:
		if err := drv.SetEffort(value); err != nil {
			return err
		}
		setStoredThreadEffort(id, strings.ToLower(strings.TrimSpace(value)))
		return nil
	case *opencodeHTTPDriver:
		if err := drv.SetEffort(value); err != nil {
			return err
		}
		setStoredThreadEffort(id, strings.ToLower(strings.TrimSpace(value)))
		return nil
	case *acpDriver:
		if err := drv.SetConfigOption("effort", value); err != nil {
			return err
		}
		setStoredThreadEffort(id, value)
		return nil
	case *codexDriver:
		if err := drv.setEffort(value); err != nil {
			return err
		}
		setStoredThreadEffort(id, strings.ToLower(strings.TrimSpace(value)))
		return nil
	default:
		return orchBadRequest("this agent does not support switching effort while the thread lives")
	}
}
