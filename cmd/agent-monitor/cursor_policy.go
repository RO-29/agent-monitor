package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// cursorConfig holds the permission keys of ~/.cursor/cli-config.json or project .cursor/cli.json.
type cursorConfig struct {
	Permissions struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	} `json:"permissions"`
	ApprovalMode string          `json:"approvalMode"`
	Sandbox      json.RawMessage `json:"sandbox"`
}

// cursorPermissions holds allowlist entries from ~/.cursor/permissions.json.
type cursorPermissions struct {
	TerminalAllowlist []string
	MCPAllowlist      []string
}

var readCursorConfig = func() *cursorConfig {
	raw, err := os.ReadFile(filepath.Join(homeDir(), ".cursor", "cli-config.json"))
	if err != nil {
		return nil
	}
	var cfg cursorConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	return &cfg
}

type cursorFileStamp struct {
	size  int64
	mtime int64
}

var cursorPermsCache = struct {
	sync.Mutex
	path  string
	stamp cursorFileStamp
	perms *cursorPermissions
}{}

var cursorProjCfgCache = struct {
	sync.Mutex
	m map[string]struct {
		stamp cursorFileStamp
		cfg   *cursorConfig
	}
}{m: map[string]struct {
	stamp cursorFileStamp
	cfg   *cursorConfig
}{}}

func parseCursorPermissionEntries(raw []json.RawMessage, mcp bool) []string {
	var out []string
	for _, item := range raw {
		var s string
		if json.Unmarshal(item, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
			continue
		}
		var obj map[string]any
		if json.Unmarshal(item, &obj) != nil {
			continue
		}
		if mcp {
			srv := firstOf(str(obj["server"]), str(obj["serverName"]), str(obj["mcpServer"]))
			tool := firstOf(str(obj["tool"]), str(obj["toolName"]), str(obj["name"]))
			switch {
			case srv != "" && tool != "":
				out = append(out, srv+":"+tool)
			case srv != "":
				out = append(out, srv)
			case tool != "":
				out = append(out, tool)
			}
		} else if cmd := firstOf(str(obj["command"]), str(obj["pattern"]), str(obj["value"]), str(obj["name"])); cmd != "" {
			out = append(out, cmd)
		}
	}
	return out
}

// readCursorPermissions loads ~/.cursor/permissions.json, cached by file size and mtime.
func readCursorPermissions() *cursorPermissions {
	path := filepath.Join(homeDir(), ".cursor", "permissions.json")
	st, err := os.Stat(path)
	if err != nil {
		cursorPermsCache.Lock()
		if cursorPermsCache.path == path {
			cursorPermsCache.perms = nil
			cursorPermsCache.stamp = cursorFileStamp{}
		}
		cursorPermsCache.Unlock()
		return nil
	}
	stamp := cursorFileStamp{size: st.Size(), mtime: st.ModTime().UnixNano()}
	cursorPermsCache.Lock()
	if cursorPermsCache.path == path && cursorPermsCache.stamp == stamp {
		p := cursorPermsCache.perms
		cursorPermsCache.Unlock()
		return p
	}
	cursorPermsCache.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc struct {
		TerminalAllowlist []json.RawMessage `json:"terminalAllowlist"`
		MCPAllowlist      []json.RawMessage `json:"mcpAllowlist"`
	}
	var parsed *cursorPermissions
	if json.Unmarshal(raw, &doc) == nil {
		parsed = &cursorPermissions{
			TerminalAllowlist: parseCursorPermissionEntries(doc.TerminalAllowlist, false),
			MCPAllowlist:      parseCursorPermissionEntries(doc.MCPAllowlist, true),
		}
	}
	cursorPermsCache.Lock()
	cursorPermsCache.path, cursorPermsCache.stamp, cursorPermsCache.perms = path, stamp, parsed
	cursorPermsCache.Unlock()
	return parsed
}

func readCursorConfigFile(path string) *cursorConfig {
	st, err := os.Stat(path)
	if err != nil {
		cursorProjCfgCache.Lock()
		delete(cursorProjCfgCache.m, path)
		cursorProjCfgCache.Unlock()
		return nil
	}
	stamp := cursorFileStamp{size: st.Size(), mtime: st.ModTime().UnixNano()}
	cursorProjCfgCache.Lock()
	if e, ok := cursorProjCfgCache.m[path]; ok && e.stamp == stamp {
		cursorProjCfgCache.Unlock()
		return e.cfg
	}
	cursorProjCfgCache.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg cursorConfig
	var parsed *cursorConfig
	if json.Unmarshal(raw, &cfg) == nil {
		parsed = &cfg
	}
	cursorProjCfgCache.Lock()
	if len(cursorProjCfgCache.m) > 64 {
		cursorProjCfgCache.m = map[string]struct {
			stamp cursorFileStamp
			cfg   *cursorConfig
		}{}
	}
	cursorProjCfgCache.m[path] = struct {
		stamp cursorFileStamp
		cfg   *cursorConfig
	}{stamp: stamp, cfg: parsed}
	cursorProjCfgCache.Unlock()
	return parsed
}

// readProjectCursorConfig loads the first project .cursor/cli.json matching workspace roots, cwd, or input paths.
func readProjectCursorConfig(cwd string, roots []string, input map[string]any) *cursorConfig {
	home := filepath.Clean(homeDir())
	seen := map[string]bool{}
	tryDir := func(dir string) *cursorConfig {
		if dir == "" {
			return nil
		}
		dir = filepath.Clean(dir)
		if dir == "." || dir == home || seen[dir] {
			return nil
		}
		seen[dir] = true
		return readCursorConfigFile(filepath.Join(dir, ".cursor", "cli.json"))
	}
	for _, r := range roots {
		if cfg := tryDir(r); cfg != nil {
			return cfg
		}
	}
	if cfg := tryDir(cwd); cfg != nil {
		return cfg
	}
	if input != nil {
		for _, k := range []string{"cwd", "working_directory", "workdir"} {
			if cfg := tryDir(str(input[k])); cfg != nil {
				return cfg
			}
		}
		if fp := firstOf(str(input["file_path"]), str(input["path"])); filepath.IsAbs(fp) {
			cur := filepath.Dir(filepath.Clean(fp))
			for depth := 0; depth < 8 && cur != "" && cur != "/" && cur != "." && cur != home; depth++ {
				if cfg := tryDir(cur); cfg != nil {
					return cfg
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
	}
	return nil
}

// sandboxOn: sandbox is the string "enabled" or an object whose mode is "enabled".
func (c *cursorConfig) sandboxOn() bool {
	if c == nil {
		return false
	}
	var mode string
	if json.Unmarshal(c.Sandbox, &mode) != nil {
		var o struct {
			Mode string `json:"mode"`
		}
		_ = json.Unmarshal(c.Sandbox, &o)
		mode = o.Mode
	}
	return mode == "enabled"
}

// cursorRuleSubjects names the rule family of a tool and the strings its rules match against.
func cursorRuleSubjects(toolName string, input map[string]any) (kind string, subjects []string) {
	path := firstOf(str(input["file_path"]), str(input["path"]))
	switch toolName {
	case "Bash":
		return "Shell", []string{strings.TrimSpace(str(input["command"]))}
	case "Write", "Edit", "StrReplace", "Delete", "Read", "EditNotebook", "ApplyPatch":
		return toolName, []string{path}
	case "WebFetch":
		subs := []string{str(input["url"])}
		if u, err := url.Parse(str(input["url"])); err == nil && u.Host != "" {
			subs = append(subs, u.Host)
		}
		return toolName, subs
	case "WebSearch":
		return toolName, []string{firstOf(str(input["query"]), str(input["search_term"]))}
	}
	if rest, ok := strings.CutPrefix(toolName, "mcp__"); ok {
		return "Mcp", []string{rest}
	}
	return "", nil
}

func cursorMatchRuleList(list []string, kind string, subjects []string) bool {
	for _, rule := range list {
		pat, ok := strings.CutPrefix(rule, kind+"(")
		if !ok || !strings.HasSuffix(pat, ")") {
			continue
		}
		for _, s := range subjects {
			if s != "" && cursorGlob(strings.TrimSuffix(pat, ")"), s) {
				return true
			}
		}
	}
	return false
}

func cursorConfigMatch(cfg *cursorConfig, toolName string, input map[string]any) string {
	if cfg == nil {
		return ""
	}
	kind, subjects := cursorRuleSubjects(toolName, input)
	if kind == "" {
		return ""
	}
	switch {
	case cursorMatchRuleList(cfg.Permissions.Deny, kind, subjects):
		return "deny"
	case cursorMatchRuleList(cfg.Permissions.Allow, kind, subjects), cfg.ApprovalMode == "unrestricted":
		return "allow"
	}
	return ""
}

func cursorMCPAllowed(server, tool string, allow []string) bool {
	if server == "" && tool == "" {
		return false
	}
	colon := server + ":" + tool
	dunder := server + "__" + tool
	slash := server + "/" + tool
	for _, entry := range allow {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if e == "*" || e == "**" || e == colon || e == dunder || e == slash {
			return true
		}
		if server != "" && (e == server || e == server+":*" || e == server+"__*" || e == server+"/*") {
			return true
		}
		if strings.Contains(e, "*") && (cursorGlob(e, colon) || cursorGlob(e, dunder) || cursorGlob(e, slash)) {
			return true
		}
	}
	return false
}

// cursorPolicy applies ~/.cursor/cli-config.json, project .cursor/cli.json, and ~/.cursor/permissions.json.
func cursorPolicy(toolName string, input map[string]any) string {
	cfg := readCursorConfig()
	proj := readProjectCursorConfig("", nil, input)
	perms := readCursorPermissions()
	if cfg == nil && proj == nil && perms == nil {
		return ""
	}
	kind, subjects := cursorRuleSubjects(toolName, input)
	if kind != "" {
		if (cfg != nil && cursorMatchRuleList(cfg.Permissions.Deny, kind, subjects)) ||
			(proj != nil && cursorMatchRuleList(proj.Permissions.Deny, kind, subjects)) {
			return "deny"
		}
		if (cfg != nil && (cursorMatchRuleList(cfg.Permissions.Allow, kind, subjects) || cfg.ApprovalMode == "unrestricted")) ||
			(proj != nil && (cursorMatchRuleList(proj.Permissions.Allow, kind, subjects) || proj.ApprovalMode == "unrestricted")) {
			return "allow"
		}
	}
	if perms != nil {
		if toolName == "Bash" && cursorAllowlistedShellCmd(strings.TrimSpace(str(input["command"])), perms.TerminalAllowlist, nil) {
			return "allow"
		}
		if server, tool, ok := strings.Cut(strings.TrimPrefix(toolName, "mcp__"), "__"); ok && strings.HasPrefix(toolName, "mcp__") {
			if cursorMCPAllowed(server, tool, perms.MCPAllowlist) {
				return "allow"
			}
		}
	}
	return ""
}

// cursorCLIWillAsk is true when the CLI shows its own prompt even after a hook "allow": no list and no mode covers the call.
func cursorCLIWillAsk(toolName string, input map[string]any, escalated bool) bool {
	if cursorPolicy(toolName, input) != "" {
		return false
	}
	if toolName == "Bash" && !escalated {
		if cfg := readCursorConfig(); cfg != nil && cfg.sandboxOn() {
			return false
		}
		if proj := readProjectCursorConfig("", nil, input); proj != nil && proj.sandboxOn() {
			return false
		}
	}
	return true
}

// cursorGlob matches Cursor's permission patterns: * and ** match any run of characters.
func cursorGlob(pat, s string) bool {
	if pat == "*" || pat == "**" {
		return true
	}
	re := "^" + strings.ReplaceAll(regexp.QuoteMeta(strings.ReplaceAll(pat, "**", "*")), `\*`, ".*") + "$"
	ok, _ := regexp.MatchString(re, s)
	return ok
}
