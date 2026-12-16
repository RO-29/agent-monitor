package main

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The CLI reports versions like 2026.11.17-f532c45; the desktop app like 3.30.14.
var cursorCLIVersion = regexp.MustCompile(`^\d{4}\.\d{1,2}\.\d{1,2}`)

func cursorFromCLI(version string) bool { return cursorCLIVersion.MatchString(version) }

const cursorDesktopBundle = "com.todesktop.230313mzl4w4u92"

type cursorDesktopModeEntry struct {
	ID          string `json:"id"`
	AutoRun     bool   `json:"autoRun"`
	FullAutoRun bool   `json:"fullAutoRun"`
}

type cursorDesktopRules struct {
	UseYoloMode                  bool                     `json:"useYoloMode"`
	YoloEnableRunEverything      bool                     `json:"yoloEnableRunEverything"`
	YoloCommandAllowlist         []string                 `json:"yoloCommandAllowlist"`
	YoloCommandDenylist          []string                 `json:"yoloCommandDenylist"`
	YoloMcpToolsDisabled         bool                     `json:"yoloMcpToolsDisabled"`
	MCPAllowedTools              []string                 `json:"mcpAllowedTools"`
	AutoAcceptWebSearchTool      bool                     `json:"autoAcceptWebSearchTool"`
	WebFetchDomainAllowlist      []string                 `json:"webFetchDomainAllowlist"`
	YoloDeleteFileDisabled       bool                     `json:"yoloDeleteFileDisabled"`
	YoloDotFilesDisabled         bool                     `json:"yoloDotFilesDisabled"`
	YoloOutsideWorkspaceDisabled bool                     `json:"yoloOutsideWorkspaceDisabled"`
	Modes4                       []cursorDesktopModeEntry `json:"modes4"`
}

var cursorDesktopRulesFn = readCursorDesktopRules

var cursorDesktopRulesCache struct {
	sync.Mutex
	at    time.Time
	home  string
	rules *cursorDesktopRules
}

// readCursorDesktopRules reads Cursor's non-auth run settings from state.vscdb; cached 5 s per HOME.
func readCursorDesktopRules() *cursorDesktopRules {
	home := homeDir()
	cursorDesktopRulesCache.Lock()
	if cursorDesktopRulesCache.home == home && time.Since(cursorDesktopRulesCache.at) < 5*time.Second {
		r := cursorDesktopRulesCache.rules
		cursorDesktopRulesCache.Unlock()
		return r
	}
	cursorDesktopRulesCache.Unlock()

	path := filepath.Join(cursorDesktopDir(), "globalStorage", "state.vscdb")
	var parsed *cursorDesktopRules
	if db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)"); err == nil {
		var raw string
		if db.QueryRow(`SELECT value FROM ItemTable WHERE key = 'src.vs.platform.reactivestorage.browser.reactiveStorageServiceImpl.persistentStorage.applicationUser'`).Scan(&raw) == nil {
			var v struct {
				ComposerState cursorDesktopRules `json:"composerState"`
			}
			if json.Unmarshal([]byte(raw), &v) == nil {
				parsed = &v.ComposerState
			}
		}
		db.Close()
	}

	cursorDesktopRulesCache.Lock()
	cursorDesktopRulesCache.at, cursorDesktopRulesCache.home, cursorDesktopRulesCache.rules = time.Now(), home, parsed
	cursorDesktopRulesCache.Unlock()
	syncCursorHookGateMarker(cursorDesktopRulesFullAuto(parsed))
	return parsed
}

func cursorDesktopRulesFullAuto(r *cursorDesktopRules) bool {
	if r == nil {
		return false
	}
	for _, m := range r.Modes4 {
		if m.ID == "agent" {
			return m.FullAutoRun
		}
	}
	return r.UseYoloMode && r.YoloEnableRunEverything
}

// cursorDesktopFullAuto is true when Cursor Desktop Agent mode runs with Run Everything (Hook-Gate mode).
func cursorDesktopFullAuto() bool {
	return cursorDesktopRulesFullAuto(cursorDesktopRulesFn())
}

func cursorDesktopRulesAutoRun(r *cursorDesktopRules) bool {
	if r == nil {
		return false
	}
	for _, m := range r.Modes4 {
		if m.ID == "agent" {
			return m.AutoRun || m.FullAutoRun
		}
	}
	return r.UseYoloMode
}

func cursorDesktopAutoRun() bool {
	return cursorDesktopRulesAutoRun(cursorDesktopRulesFn())
}

// syncCursorHookGateMarker keeps ~/.agent-monitor/cursor-hook-gate in sync so cursor-hook.sh fails closed when offline.
func syncCursorHookGateMarker(fullAuto bool) {
	p := filepath.Join(stateDir(), "cursor-hook-gate")
	if fullAuto {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("1\n"), 0o600)
	} else {
		_ = os.Remove(p)
	}
}

func cursorIsDotfile(path string) bool {
	if path == "" {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if len(seg) > 1 && strings.HasPrefix(seg, ".") && seg != ".." {
			return true
		}
	}
	return false
}

func cursorAllowlistedShellCmd(cmd string, allow, deny []string) bool {
	if cmd == "" || strings.ContainsAny(cmd, ";|`$<>\n\r") {
		return false
	}
	for _, d := range deny {
		if d != "" && strings.HasPrefix(cmd, d) {
			return false
		}
	}
	parts := strings.Split(cmd, "&&")
	matched := 0
	for _, part := range parts {
		seg := strings.TrimSpace(part)
		if seg == "" || strings.Contains(seg, "&") {
			return false
		}
		for _, d := range deny {
			if d != "" && strings.HasPrefix(seg, d) {
				return false
			}
		}
		ok := false
		for _, a := range allow {
			if a != "" && (seg == a || strings.HasPrefix(seg, a+" ")) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
		matched++
	}
	return matched > 0
}

func cursorWebFetchAllowed(rawURL string, allowlist []string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, d := range allowlist {
		d = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, "*.")))
		if d != "" && (host == d || strings.HasSuffix(host, "."+d)) {
			return true
		}
	}
	return false
}

// cursorDesktopPolicy is "allow" when Cursor Desktop's own auto-run rules allow the call by itself, else "".
func cursorDesktopPolicy(toolName string, input map[string]any) string {
	return cursorDesktopPolicyForPayload(toolName, input, hookPayload{})
}

func cursorDesktopPolicyForPayload(toolName string, input map[string]any, p hookPayload) string {
	proj := readProjectCursorConfig(p.Cwd, p.WorkspaceRoots, input)
	if proj != nil && cursorConfigMatch(proj, toolName, input) == "deny" {
		return "deny"
	}
	r := cursorDesktopRulesFn()
	perms := readCursorPermissions()
	if r != nil && cursorDesktopRulesFullAuto(r) {
		return "allow"
	}
	if proj != nil && cursorConfigMatch(proj, toolName, input) == "allow" {
		if toolName != "Bash" || (len(cursorEscalations(p.raw, input)) == 0 && cursorReviewReason(p.raw, input) == "") {
			return "allow"
		}
	}
	if r == nil {
		if perms == nil {
			return ""
		}
		if server, tool, ok := strings.Cut(strings.TrimPrefix(toolName, "mcp__"), "__"); ok && strings.HasPrefix(toolName, "mcp__") {
			if cursorMCPAllowed(server, tool, perms.MCPAllowlist) {
				return "allow"
			}
			return ""
		}
		if toolName == "Bash" && len(cursorEscalations(p.raw, input)) == 0 && cursorReviewReason(p.raw, input) == "" {
			if cursorAllowlistedShellCmd(strings.TrimSpace(str(input["command"])), perms.TerminalAllowlist, nil) {
				return "allow"
			}
		}
		return ""
	}
	if !cursorDesktopRulesAutoRun(r) {
		return ""
	}
	switch toolName {
	case "Task":
		return "allow"
	case "Read":
		fp := firstOf(str(input["file_path"]), str(input["path"]))
		if r.YoloDotFilesDisabled && cursorIsDotfile(fp) {
			return ""
		}
		if r.YoloOutsideWorkspaceDisabled && (len(p.WorkspaceRoots) > 0 || p.Cwd != "") && !cursorInWorkspace(fp, p.WorkspaceRoots, p.Cwd) {
			return ""
		}
		return "allow"
	case "WebSearch":
		if r.AutoAcceptWebSearchTool {
			return "allow"
		}
		return ""
	case "WebFetch":
		if cursorWebFetchAllowed(str(input["url"]), r.WebFetchDomainAllowlist) {
			return "allow"
		}
		return ""
	case "Write", "Edit", "StrReplace", "Delete", "EditNotebook", "ApplyPatch":
		fp := firstOf(str(input["file_path"]), str(input["path"]))
		if toolName == "Delete" && r.YoloDeleteFileDisabled {
			return ""
		}
		if r.YoloDotFilesDisabled && cursorIsDotfile(fp) {
			return ""
		}
		if r.YoloOutsideWorkspaceDisabled && (len(p.WorkspaceRoots) > 0 || p.Cwd != "") && !cursorInWorkspace(fp, p.WorkspaceRoots, p.Cwd) {
			return ""
		}
		return "allow"
	}
	if server, tool, ok := strings.Cut(strings.TrimPrefix(toolName, "mcp__"), "__"); ok && strings.HasPrefix(toolName, "mcp__") {
		mcpAllow := r.MCPAllowedTools
		if perms != nil && len(perms.MCPAllowlist) > 0 {
			mcpAllow = append(append([]string{}, r.MCPAllowedTools...), perms.MCPAllowlist...)
		}
		if !r.YoloMcpToolsDisabled && (r.YoloEnableRunEverything || cursorMCPAllowed(server, tool, mcpAllow)) {
			return "allow"
		}
		return ""
	}
	if len(cursorEscalations(p.raw, input)) > 0 || cursorReviewReason(p.raw, input) != "" {
		return ""
	}
	cmd := strings.TrimSpace(str(input["command"]))
	for _, d := range r.YoloCommandDenylist {
		if d != "" && strings.HasPrefix(cmd, d) {
			return ""
		}
	}
	if r.YoloEnableRunEverything {
		return "allow"
	}
	cmdAllow := r.YoloCommandAllowlist
	if perms != nil && len(perms.TerminalAllowlist) > 0 {
		cmdAllow = append(append([]string{}, r.YoloCommandAllowlist...), perms.TerminalAllowlist...)
	}
	if cursorAllowlistedShellCmd(cmd, cmdAllow, r.YoloCommandDenylist) {
		return "allow"
	}
	return ""
}

var (
	cursorBundleIDsOnce sync.Once
	cursorBundleIDsList []string
	rePlistBundleID     = regexp.MustCompile(`<key>CFBundleIdentifier</key>\s*<string>([^<]+)</string>`)
)

func cursorDesktopBundleIDs() []string {
	cursorBundleIDsOnce.Do(func() {
		seen := map[string]bool{strings.ToLower(cursorDesktopBundle): true}
		ids := []string{cursorDesktopBundle}
		for _, app := range cursorAppBundleCandidates {
			raw, err := os.ReadFile(filepath.Join(app, "Contents", "Info.plist"))
			if err != nil {
				continue
			}
			if m := rePlistBundleID.FindSubmatch(raw); len(m) == 2 {
				id := strings.TrimSpace(string(m[1]))
				low := strings.ToLower(id)
				if id != "" && !seen[low] {
					seen[low] = true
					ids = append(ids, id)
				}
			}
		}
		cursorBundleIDsList = ids
	})
	return cursorBundleIDsList
}

func isCursorDesktopBundleID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, want := range cursorDesktopBundleIDs() {
		if strings.EqualFold(id, want) {
			return true
		}
	}
	return false
}

// cursorDesktopInFront: the user sits at Cursor or Grok Build, so its own prompt is fastest to answer.
var cursorDesktopInFront = func() bool {
	out, err := macFrontBundle()
	return err == nil && isCursorDesktopBundleID(parseBundleID(out))
}

var cursorSelectedCache struct {
	sync.Mutex
	stamp string
	id    string
}

// cursorDesktopSelectedChat reads Cursor Glass's active chat UUID from state.vscdb, cached by DB/WAL stamp.
func cursorDesktopSelectedChat() string {
	stamp := cursorDesktopFileStamp()
	if stamp == "" {
		return ""
	}
	cursorSelectedCache.Lock()
	if cursorSelectedCache.stamp == stamp {
		id := cursorSelectedCache.id
		cursorSelectedCache.Unlock()
		return id
	}
	cursorSelectedCache.Unlock()

	id := ""
	if db, err := openCursorDesktop(); err == nil {
		var raw string
		if db.QueryRow(`SELECT value FROM ItemTable WHERE key='cursor/glass.selectedAgent' LIMIT 1`).Scan(&raw) == nil {
			id = strings.Trim(strings.TrimSpace(raw), `"`)
		}
		db.Close()
	}
	cursorSelectedCache.Lock()
	cursorSelectedCache.stamp, cursorSelectedCache.id = stamp, id
	cursorSelectedCache.Unlock()
	return id
}

var cursorDesktopSelectedChatFn = cursorDesktopSelectedChat

// cursorDesktopChatInFront is true when the user actively views sessionID in Cursor on this Mac.
func cursorDesktopChatInFront(sessionID string) bool {
	if !cursorDesktopInFront() || macIdle() >= 30*time.Second {
		return false
	}
	raw := strings.TrimPrefix(sessionID, "cursor:")
	if raw == "" {
		return true
	}
	if threadOnScreen(sid(ToolCursor, raw), time.Now()) {
		return false
	}
	sel := cursorDesktopSelectedChatFn()
	return sel == "" || sel == raw
}
