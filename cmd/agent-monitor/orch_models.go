package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// listAgentModels reads the models of one agent from its own offline sources: no network, no credentials.
func listAgentModels(id, path string) []any {
	home := homeDir()
	switch id {
	case "claude":
		return claudeAgentModels()
	case "codex":
		return parseCodexCatalog(runListCmd(path, "debug", "models"), tomlTopString(filepath.Join(home, ".codex", "config.toml"), "model"))
	case "opencode":
		def := jsonTopString(filepath.Join(home, ".config", "opencode", "opencode.json"), "model")
		return parseOpencodeModels(runListCmd(path, "models"), def)
	case "pi":
		return parsePiModels(runListCmd(path, "--list-models"), "")
	case "cursor":
		return cursorModels(path, filepath.Join(home, ".cursor", "cli-config.json"))
	}
	return nil
}

var claudeEffortOptions = []string{"low", "medium", "high", "xhigh", "max"}

func claudeModelRow(id, name string) map[string]any {
	if name == "" {
		name = claudeModelLabel(id)
	}
	row := modelRow(id, name)
	row["efforts"] = append([]string(nil), claudeEffortOptions...)
	return row
}

// claudeAgentModels returns offline Claude models and supported effort levels.
func claudeAgentModels() []any {
	var rows []map[string]any
	seen := map[string]bool{}
	def := ""
	if ps := claudeProfiles(); len(ps) > 0 {
		for _, m := range claudeModelsCached(ps[0]) {
			if m.ID == "" || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			if m.Default && def == "" {
				def = m.ID
			}
			rows = append(rows, claudeModelRow(m.ID, m.Label))
		}
	}
	if len(rows) == 0 {
		for _, id := range []string{"opus", "sonnet", "haiku", "opusplan"} {
			rows = append(rows, claudeModelRow(id, claudeModelLabel(id)))
		}
		def = "opus"
	}
	return withDefaultFirst(rows, def)
}

func runListCmd(path string, args ...string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = binPathEnv(os.Environ(), path)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return out
}

func modelRow(id, name string) map[string]any {
	if name == "" || name == id {
		return map[string]any{"id": id}
	}
	return map[string]any{"id": id, "name": name}
}

// withDefaultFirst moves the configured default to the front, or adds it when the list lacks it.
func withDefaultFirst(rows []map[string]any, def string) []any {
	var out []any
	if def != "" {
		var first map[string]any
		for _, r := range rows {
			if r["id"] == def {
				first = r
			}
		}
		if first == nil {
			first = modelRow(def, "")
		}
		out = append(out, first)
	}
	for _, r := range rows {
		if r["id"] != def {
			out = append(out, r)
		}
	}
	return out
}

// parseCodexCatalog reads `codex debug models` and keeps the models Codex lists, in its priority order.
func parseCodexCatalog(b []byte, def string) []any {
	var cat struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Priority   int    `json:"priority"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &cat) != nil {
		return nil
	}
	sort.SliceStable(cat.Models, func(i, j int) bool { return cat.Models[i].Priority < cat.Models[j].Priority })
	var rows []map[string]any
	for _, m := range cat.Models {
		if m.Slug != "" && m.Visibility == "list" {
			rows = append(rows, modelRow(m.Slug, m.Name))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, def)
}

// parseOpencodeModels reads `opencode models`: one provider/model id per line.
func parseOpencodeModels(b []byte, def string) []any {
	var rows []map[string]any
	for _, ln := range strings.Split(string(b), "\n") {
		if ln = strings.TrimSpace(ln); strings.Contains(ln, "/") && !strings.ContainsAny(ln, " \t") {
			rows = append(rows, modelRow(ln, ""))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, def)
}

var (
	reANSIModels  = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	reCursorModel = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._:/-]*) - (.+)$`)
	reCursorMark  = regexp.MustCompile(`\s*\((?:current|default)(?:,\s*(?:current|default))*\)\s*$`)
)

// cursorModels lists the account models from `cursor-agent models`; the config file is the offline fallback.
func cursorModels(path, cfg string) []any {
	if ms := parseCursorModels(runListCmd(path, "models")); len(ms) > 0 {
		return ms
	}
	return cursorConfigModels(cfg)
}

// parseCursorModels reads `id - Label` lines; header, tip and blank lines carry no " - " after an id and are skipped.
func parseCursorModels(b []byte) []any {
	clean := strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff':
			return -1
		}
		return r
	}, reANSIModels.ReplaceAllString(string(b), ""))
	var rows []map[string]any
	def := ""
	for _, ln := range strings.Split(clean, "\n") {
		m := reCursorModel.FindStringSubmatch(strings.TrimSpace(ln))
		if m == nil {
			continue
		}
		label := strings.TrimSpace(m[2])
		if t := reCursorMark.ReplaceAllString(label, ""); t != label {
			label, def = t, m[1]
		}
		rows = append(rows, modelRow(m[1], label))
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, def)
}

// cursorConfigModels lists the current model and the models chosen before; it decodes no other key.
func cursorConfigModels(path string) []any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var c struct {
		Model struct {
			ID   string `json:"modelId"`
			Name string `json:"displayName"`
		} `json:"model"`
		History []string `json:"modelSelectionHistory"`
	}
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	var rows []map[string]any
	seen := map[string]bool{}
	add := func(id, name string) {
		if id != "" && !seen[id] {
			seen[id] = true
			rows = append(rows, modelRow(id, name))
		}
	}
	add(c.Model.ID, c.Model.Name)
	for _, h := range c.History {
		add(h, "")
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, c.Model.ID)
}

// tomlTopString returns a top-level `key = "value"` of a TOML file, ignoring tables.
func tomlTopString(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "[") {
			return ""
		}
		k, v, ok := strings.Cut(ln, "=")
		if ok && strings.TrimSpace(k) == key {
			v, _, _ = strings.Cut(strings.TrimSpace(v), " #")
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func jsonTopString(path, key string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
