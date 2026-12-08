package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// cursorConfig holds the permission keys of ~/.cursor/cli-config.json; no other key is decoded.
type cursorConfig struct {
	Permissions struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	} `json:"permissions"`
	ApprovalMode string          `json:"approvalMode"`
	Sandbox      json.RawMessage `json:"sandbox"`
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

// sandboxOn: sandbox is the string "enabled" or an object whose mode is "enabled".
func (c *cursorConfig) sandboxOn() bool {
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
	case "Write", "StrReplace", "Delete", "Read":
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

// cursorPolicy applies Cursor's own allow and deny lists (~/.cursor/cli-config.json) to a hook request:
// "allow" or "deny" when a list decides, "" when Cursor would ask the user.
func cursorPolicy(toolName string, input map[string]any) string {
	cfg := readCursorConfig()
	if cfg == nil {
		return ""
	}
	kind, subjects := cursorRuleSubjects(toolName, input)
	if kind == "" {
		return ""
	}
	match := func(list []string) bool {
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
	switch {
	case match(cfg.Permissions.Deny):
		return "deny"
	case match(cfg.Permissions.Allow), cfg.ApprovalMode == "unrestricted":
		return "allow"
	}
	return ""
}

// cursorCLIWillAsk is true when the CLI shows its own prompt even after a hook "allow": no list and no mode covers the call.
func cursorCLIWillAsk(toolName string, input map[string]any, escalated bool) bool {
	if cursorPolicy(toolName, input) != "" {
		return false
	}
	if cfg := readCursorConfig(); cfg != nil && toolName == "Bash" && cfg.sandboxOn() && !escalated {
		return false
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
