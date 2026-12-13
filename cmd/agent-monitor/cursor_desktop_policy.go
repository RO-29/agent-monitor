package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	UseYoloMode             bool                     `json:"useYoloMode"`
	YoloEnableRunEverything bool                     `json:"yoloEnableRunEverything"`
	YoloCommandAllowlist    []string                 `json:"yoloCommandAllowlist"`
	YoloCommandDenylist     []string                 `json:"yoloCommandDenylist"`
	YoloMcpToolsDisabled    bool                     `json:"yoloMcpToolsDisabled"`
	MCPAllowedTools         []string                 `json:"mcpAllowedTools"`
	Modes4                  []cursorDesktopModeEntry `json:"modes4"`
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

	path := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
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

// cursorDesktopPolicy is "allow" when legacy Cursor auto-run rules allow the call by itself, else "".
func cursorDesktopPolicy(toolName string, input map[string]any) string {
	r := cursorDesktopRulesFn()
	if r == nil {
		return ""
	}
	if cursorDesktopRulesFullAuto(r) {
		return "allow"
	}
	if !r.UseYoloMode {
		return ""
	}
	if server, tool, ok := strings.Cut(strings.TrimPrefix(toolName, "mcp__"), "__"); ok && strings.HasPrefix(toolName, "mcp__") {
		if !r.YoloMcpToolsDisabled && (r.YoloEnableRunEverything || slices.Contains(r.MCPAllowedTools, server+":"+tool)) {
			return "allow"
		}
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
	for _, a := range r.YoloCommandAllowlist {
		if a != "" && (cmd == a || strings.HasPrefix(cmd, a+" ")) && !strings.ContainsAny(cmd, ";&|`$<>") {
			return "allow"
		}
	}
	return ""
}

// cursorDesktopInFront: the user sits at Cursor, so its own prompt is the fastest place to answer.
var cursorDesktopInFront = func() bool {
	out, err := macFrontBundle()
	return err == nil && strings.EqualFold(parseBundleID(out), cursorDesktopBundle)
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
