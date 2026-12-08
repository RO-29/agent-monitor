package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const claudeModelsNote = "Configured, recently used and listed by the model catalog for this plan. It is not an entitlement list: status verified or denied comes from a check call on this login."

type claudeModel struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Source    string `json:"source"` // configured, account, used, catalog, alias
	Status    string `json:"status"` // verified, denied, used, listed, unknown
	LastUsed  int64  `json:"lastUsed,omitempty"`
	ProbedAt  int64  `json:"probedAt,omitempty"`
	ProbeNote string `json:"probeNote,omitempty"`
	Default   bool   `json:"default,omitempty"`
}

var (
	claudeModelRe  = regexp.MustCompile(`^claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-(\d{8}))?$`)
	claudeOldModel = regexp.MustCompile(`^claude-(\d+)(?:-(\d{1,2}))?-([a-z]+)(?:-(\d{8}))?$`)
)

func titleWord(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// claudeModelLabel derives "Opus 5.5" from a model id; an unknown shape keeps the raw id.
func claudeModelLabel(id string) string {
	switch id {
	case "opus", "sonnet", "haiku", "opusplan":
		return titleWord(id) + " (latest)"
	}
	base, suffix := id, ""
	if i := strings.Index(id, "["); i > 0 && strings.HasSuffix(id, "]") {
		base, suffix = id[:i], strings.ToUpper(id[i+1:len(id)-1])
	}
	var fam, maj, min, date string
	if m := claudeModelRe.FindStringSubmatch(base); m != nil {
		fam, maj, min, date = m[1], m[2], m[3], m[4]
	} else if m := claudeOldModel.FindStringSubmatch(base); m != nil {
		maj, min, fam, date = m[1], m[2], m[3], m[4]
	} else {
		return id
	}
	out := titleWord(fam) + " " + maj
	if min != "" {
		out += "." + min
	}
	if date != "" {
		out += " (" + date[:4] + "-" + date[4:6] + "-" + date[6:] + ")"
	}
	if suffix != "" {
		out += " [" + suffix + "]"
	}
	return out
}

func claudeModelOK(id string) bool {
	return id != "" && terminalModelPattern.MatchString(id)
}

// claudeSettingsModel reads the top-level model of <dir>/settings.json.
func claudeSettingsModel(dir string) string {
	return jsonTopString(filepath.Join(dir, "settings.json"), "model")
}

// claudeAccountModels reads the extra models Claude Code's /model picker offers for this login. Only that key is decoded.
func claudeAccountModels(cfg string) []string {
	b, err := os.ReadFile(cfg)
	if err != nil {
		return nil
	}
	var c struct {
		Extra []struct {
			Value string `json:"value"`
		} `json:"additionalModelOptionsCache"`
		Access []json.RawMessage `json:"modelAccessCache"`
	}
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	var ids []string
	for _, e := range c.Extra {
		ids = append(ids, e.Value)
	}
	for _, raw := range c.Access {
		var s string
		var o struct{ ID, Value string }
		if json.Unmarshal(raw, &s) == nil {
			ids = append(ids, s)
		} else if json.Unmarshal(raw, &o) == nil {
			ids = append(ids, o.ID+o.Value)
		}
	}
	return ids
}

var (
	claudeModelKey = []byte(`"model":"`)
	claudeTimeKey  = []byte(`"timestamp":"`)
)

// claudeUsedModels maps each model id seen in the newest transcripts of a login to its last use in ms.
func claudeUsedModels(projects string, now time.Time) map[string]int64 {
	type fileAge struct {
		path string
		mod  time.Time
	}
	var files []fileAge
	cutoff := now.Add(-30 * 24 * time.Hour)
	_ = filepath.WalkDir(projects, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if fi, e := d.Info(); e == nil && fi.ModTime().After(cutoff) {
			files = append(files, fileAge{p, fi.ModTime()})
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	if len(files) > 40 {
		files = files[:40]
	}
	used := map[string]int64{}
	for _, f := range files {
		scanClaudeModelsFile(f.path, f.mod.UnixMilli(), used)
	}
	return used
}

func scanClaudeModelsFile(path string, modMs int64, used map[string]int64) {
	fh, err := os.Open(path)
	if err != nil {
		return
	}
	defer fh.Close()
	const tail = 8 << 20
	if fi, err := fh.Stat(); err == nil && fi.Size() > tail {
		_, _ = fh.Seek(fi.Size()-tail, 0)
	}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		ln := sc.Bytes()
		i := bytes.Index(ln, claudeModelKey)
		if i < 0 {
			continue
		}
		rest := ln[i+len(claudeModelKey):]
		j := bytes.IndexByte(rest, '"')
		if j <= 0 {
			continue
		}
		id := string(rest[:j])
		if !strings.HasPrefix(id, "claude-") || !claudeModelOK(id) {
			continue
		}
		at := modMs
		if k := bytes.Index(ln, claudeTimeKey); k >= 0 {
			t := ln[k+len(claudeTimeKey):]
			if e := bytes.IndexByte(t, '"'); e > 0 {
				if ts, err := time.Parse(time.RFC3339Nano, string(t[:e])); err == nil {
					at = ts.UnixMilli()
				}
			}
		}
		if at > used[id] {
			used[id] = at
		}
	}
}

// claudeModelList builds one login's list from the catalog, the login's own files and the learned probes.
func claudeModelList(p claudeProfile, now time.Time) []claudeModel {
	return claudeModelListWith(p, now, loadModelCatalog().Agents["claude"], claudeLoginCtx(p), loadProbes())
}

// claudeModelListWith orders entries: configured, account extras, used (newest first), catalog ids, aliases.
func claudeModelListWith(p claudeProfile, now time.Time, cat catalogAgent, ctx loginCtx, probes map[string]probeRecord) []claudeModel {
	var out []claudeModel
	seen := map[string]bool{}
	byID := map[string]catalogModel{}
	for _, m := range cat.Models {
		byID[m.ID] = m
	}
	used := claudeUsedModels(p.Projects(), now)
	add := func(id, src string, at int64, def bool) {
		if !claudeModelOK(id) || seen[id] {
			return
		}
		status := "unknown"
		if cm, ok := byID[id]; ok {
			var keep bool
			if status, keep = cat.allowedFor(cm, ctx); !keep {
				return
			}
		}
		if _, ok := used[id]; ok {
			status = "used"
		}
		label := cat.label(id)
		if label == "" {
			label = claudeModelLabel(id)
		}
		e := claudeModel{ID: id, Label: label, Source: src, LastUsed: at, Default: def, Status: status}
		if r, ok := probes[probeKey("claude", ctx.Login, id)]; ok {
			e.ProbedAt, e.ProbeNote = r.At, r.Note
			if r.Status == "verified" || r.Status == "denied" {
				e.Status = r.Status
			}
		}
		seen[id] = true
		out = append(out, e)
	}
	if m := claudeSettingsModel(p.Dir); m != "" {
		add(m, "configured", used[m], true)
	}
	for _, id := range claudeAccountModels(p.Cfg) {
		add(id, "account", used[id], false)
	}
	ids := make([]string, 0, len(used))
	for id := range used {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if used[ids[i]] != used[ids[j]] {
			return used[ids[i]] > used[ids[j]]
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		add(id, "used", used[id], false)
	}
	for _, m := range cat.Models {
		if !m.Alias && !m.Deprecated {
			add(m.ID, "catalog", 0, false)
		}
	}
	for _, m := range cat.Models {
		if m.Alias {
			add(m.ID, "alias", 0, false)
		}
	}
	for _, a := range []string{"opus", "sonnet", "haiku"} {
		add(a, "alias", 0, false)
	}
	return out
}

type claudeModelCacheEntry struct {
	at   time.Time
	list []claudeModel
}

var claudeModelCache sync.Map // config dir -> claudeModelCacheEntry

// claudeModelsCached serves a list for 5 minutes; the transcript scan is not cheap.
func claudeModelsCached(p claudeProfile) []claudeModel {
	if v, ok := claudeModelCache.Load(p.Dir); ok {
		if e := v.(claudeModelCacheEntry); time.Since(e.at) < orchAgentCacheTTL {
			return e.list
		}
	}
	l := claudeModelList(p, time.Now())
	claudeModelCache.Store(p.Dir, claudeModelCacheEntry{time.Now(), l})
	return l
}

// claudeDefaultModelIDs is the default login's ids, for the old models:string[] shape.
func claudeDefaultModelIDs() []any {
	ps := claudeProfiles()
	if len(ps) == 0 {
		return []any{"opus", "sonnet", "haiku"}
	}
	var ids []any
	for _, m := range claudeModelsCached(ps[0]) {
		ids = append(ids, m.ID)
	}
	return ids
}
