package main

import (
	_ "embed"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

//go:embed models_catalog.json
var defaultModelCatalog []byte

type catalogSource struct {
	URL  string `json:"url"`
	Date string `json:"date"`
	Note string `json:"note,omitempty"`
}

type catalogModel struct {
	ID              string   `json:"id"`
	Label           string   `json:"label,omitempty"`
	Family          string   `json:"family,omitempty"`
	Version         string   `json:"version,omitempty"`
	Aliases         []string `json:"aliases,omitempty"`
	ContextVariants []string `json:"contextVariants,omitempty"`
	Plans           []string `json:"plans,omitempty"` // plan globs that include the model; empty means unknown
	Deprecated      bool     `json:"deprecated,omitempty"`
	Alias           bool     `json:"alias,omitempty"` // the id is an alias such as "opus", listed after the exact ids
	Removed         bool     `json:"removed,omitempty"`
}

// catalogRule applies to a login whose plan, organisation type and name match every glob it sets.
type catalogRule struct {
	Plan    string   `json:"plan,omitempty"`
	OrgType string   `json:"orgType,omitempty"`
	Login   string   `json:"login,omitempty"`
	Allow   []string `json:"allow,omitempty"`
	Deny    []string `json:"deny,omitempty"`
}

type catalogAgent struct {
	Models []catalogModel `json:"models"`
	Rules  []catalogRule  `json:"rules"`
}

type modelCatalog struct {
	Version int                     `json:"version"`
	Updated string                  `json:"updated"`
	Sources []catalogSource         `json:"sources"`
	Agents  map[string]catalogAgent `json:"agents"`
}

type loginCtx struct{ Plan, OrgType, Login string }

// mergeCatalog lays over on base: a model overrides by agent and id, removed drops it, over's rules run first.
func mergeCatalog(base, over modelCatalog) modelCatalog {
	out := modelCatalog{Version: base.Version, Updated: base.Updated, Sources: append(append([]catalogSource{}, base.Sources...), over.Sources...), Agents: map[string]catalogAgent{}}
	if over.Updated > out.Updated {
		out.Updated = over.Updated
	}
	ids := map[string]bool{}
	for k := range base.Agents {
		ids[k] = true
	}
	for k := range over.Agents {
		ids[k] = true
	}
	for id := range ids {
		b, o := base.Agents[id], over.Agents[id]
		pos := map[string]int{}
		var models []catalogModel
		for _, m := range append(append([]catalogModel{}, b.Models...), o.Models...) {
			if i, ok := pos[m.ID]; ok {
				models[i] = m
				continue
			}
			pos[m.ID] = len(models)
			models = append(models, m)
		}
		kept := models[:0]
		for _, m := range models {
			if !m.Removed {
				kept = append(kept, m)
			}
		}
		out.Agents[id] = catalogAgent{Models: kept, Rules: append(append([]catalogRule{}, o.Rules...), b.Rules...)}
	}
	return out
}

var (
	defaultCatalogOnce sync.Once
	defaultCatalogVal  modelCatalog
)

// loadModelCatalog reads the embedded catalog and merges <state dir>/models.json over it.
func loadModelCatalog() modelCatalog {
	defaultCatalogOnce.Do(func() { _ = json.Unmarshal(defaultModelCatalog, &defaultCatalogVal) })
	var over modelCatalog
	if b, err := os.ReadFile(filepath.Join(stateDir(), "models.json")); err == nil && json.Unmarshal(b, &over) == nil {
		return mergeCatalog(defaultCatalogVal, over)
	}
	return defaultCatalogVal
}

func globAny(pats []string, s string) bool {
	for _, p := range pats {
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(s)); ok {
			return true
		}
	}
	return false
}

func (r catalogRule) applies(c loginCtx) bool {
	for _, x := range []struct{ pat, val string }{{r.Plan, c.Plan}, {r.OrgType, c.OrgType}, {r.Login, c.Login}} {
		if x.pat != "" && !globAny([]string{x.pat}, x.val) {
			return false
		}
	}
	return true
}

// allowedFor says whether the catalog lists a model for a login: keep is false when a rule denies it.
func (a catalogAgent) allowedFor(m catalogModel, c loginCtx) (status string, keep bool) {
	for _, r := range a.Rules {
		if !r.applies(c) {
			continue
		}
		if globAny(r.Deny, m.ID) {
			return "", false
		}
		if globAny(r.Allow, m.ID) {
			return "listed", true
		}
	}
	if len(m.Plans) > 0 && globAny(m.Plans, c.Plan) {
		return "listed", true
	}
	return "unknown", true
}

// label gives the catalog label of an id, also for an id with a context suffix; "" when the catalog lacks it.
func (a catalogAgent) label(id string) string {
	for _, m := range a.Models {
		if m.ID == id && m.Label != "" {
			return m.Label
		}
	}
	if i := strings.Index(id, "["); i > 0 && strings.HasSuffix(id, "]") {
		if l := a.label(id[:i]); l != "" {
			return l + " [" + strings.ToUpper(id[i+1:len(id)-1]) + "]"
		}
	}
	return ""
}

// claudeLoginCtx reads the plan fields of a login; no other account field is decoded.
func claudeLoginCtx(p claudeProfile) loginCtx {
	var c struct {
		OA *struct {
			OrgType string `json:"organizationType"`
		} `json:"oauthAccount"`
	}
	name := p.Name
	if name == "" {
		name = "default"
	}
	ctx := loginCtx{Login: name}
	if b, err := os.ReadFile(p.Cfg); err == nil && json.Unmarshal(b, &c) == nil && c.OA != nil {
		ctx.OrgType = c.OA.OrgType
		ctx.Plan = strings.TrimPrefix(c.OA.OrgType, "claude_")
	}
	return ctx
}
