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
	"sync"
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

const cursorACPModelCacheTTL = 15 * time.Minute

var cursorACPModelCache = struct {
	mu     sync.Mutex
	models []acpAvailableModel
	at     time.Time
}{}

func cacheCursorACPModels(models []acpAvailableModel) {
	if len(models) == 0 {
		return
	}
	cp := make([]acpAvailableModel, len(models))
	copy(cp, models)
	cursorACPModelCache.mu.Lock()
	cursorACPModelCache.models = cp
	cursorACPModelCache.at = time.Now()
	cursorACPModelCache.mu.Unlock()
}

func clearCursorACPModelCache() {
	cursorACPModelCache.mu.Lock()
	cursorACPModelCache.models = nil
	cursorACPModelCache.at = time.Time{}
	cursorACPModelCache.mu.Unlock()
}

func cursorACPParamKey(opt acpModelConfigOption) string {
	id := strings.ToLower(strings.TrimSpace(opt.ID))
	cat := strings.ToLower(strings.TrimSpace(opt.Category))
	name := strings.ToLower(strings.TrimSpace(opt.Name))
	switch {
	case cat == "thought_level" || id == "effort" || id == "thinking" || id == "reasoning" || id == "thought_level" ||
		strings.Contains(name, "effort") || strings.Contains(name, "thinking") || strings.Contains(name, "reasoning"):
		return "effort"
	case id == "context" || id == "context_window" || id == "max_mode" || id == "max" || strings.Contains(name, "context"):
		return "context"
	case id == "fast" || id == "fast_mode" || strings.Contains(name, "fast"):
		return "fast"
	default:
		return id
	}
}

// cursorACPModelRows formats cursor/list_available_models entries with parameterized effort, context, and fast options.
func cursorACPModelRows(models []acpAvailableModel, def string) []any {
	var rows []map[string]any
	seen := map[string]bool{}
	for _, m := range models {
		id := strings.TrimSpace(firstOf(m.Value, m.ID, m.ModelID))
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		row := modelRow(id, strings.TrimSpace(m.Name))
		if len(m.ConfigOptions) > 0 {
			configOpts := make([]map[string]any, 0, len(m.ConfigOptions))
			params := map[string]any{}
			for _, opt := range m.ConfigOptions {
				vals := make([]string, 0, len(opt.Options))
				optItems := make([]map[string]string, 0, len(opt.Options))
				for _, v := range opt.Options {
					val := strings.TrimSpace(v.Value)
					if val == "" {
						continue
					}
					vals = append(vals, val)
					item := map[string]string{"value": val}
					if n := strings.TrimSpace(v.Name); n != "" {
						item["name"] = n
					}
					optItems = append(optItems, item)
				}
				entry := map[string]any{
					"id":           opt.ID,
					"name":         firstOf(opt.Name, opt.ID),
					"category":     opt.Category,
					"currentValue": opt.CurrentValue,
					"options":      optItems,
				}
				configOpts = append(configOpts, entry)
				key := cursorACPParamKey(opt)
				if key != "" && len(vals) > 0 {
					params[key] = map[string]any{
						"id":      opt.ID,
						"name":    firstOf(opt.Name, opt.ID),
						"default": opt.CurrentValue,
						"values":  vals,
					}
					switch key {
					case "effort":
						row["efforts"] = vals
					case "context":
						row["context"] = vals
					case "fast":
						row["fast"] = vals
					}
				}
			}
			row["configOptions"] = configOpts
			if len(params) > 0 {
				row["parameters"] = params
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return withDefaultFirst(rows, def)
}

func activeCursorACPModels() []acpAvailableModel {
	cursorACPModelCache.mu.Lock()
	if len(cursorACPModelCache.models) > 0 && time.Since(cursorACPModelCache.at) < cursorACPModelCacheTTL {
		cp := make([]acpAvailableModel, len(cursorACPModelCache.models))
		copy(cp, cursorACPModelCache.models)
		cursorACPModelCache.mu.Unlock()
		return cp
	}
	cursorACPModelCache.mu.Unlock()

	if orchMgr == nil {
		return nil
	}
	orchMgr.mu.Lock()
	var drv *acpDriver
	for _, d := range orchMgr.drivers {
		if ad, ok := d.(*acpDriver); ok && ad.procAlive() {
			ad.mu.Lock()
			match := ad.agentID == "cursor" && ad.canListSessions
			ad.mu.Unlock()
			if match {
				drv = ad
				break
			}
		}
	}
	orchMgr.mu.Unlock()
	if drv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	models, err := drv.acpListAvailableModels(ctx)
	if err != nil {
		return nil
	}
	return models
}

func cursorConfigDefaultModel(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var c struct {
		Model struct {
			ID string `json:"modelId"`
		} `json:"model"`
	}
	if json.Unmarshal(b, &c) != nil {
		return ""
	}
	return strings.TrimSpace(c.Model.ID)
}

// cursorModels prefers parameterized ACP models when available, falling back to `cursor-agent models` and cli-config.json.
func cursorModels(path, cfg string) []any {
	if acpModels := activeCursorACPModels(); len(acpModels) > 0 {
		if ms := cursorACPModelRows(acpModels, cursorConfigDefaultModel(cfg)); len(ms) > 0 {
			return ms
		}
	}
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
