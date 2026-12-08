package main

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// usageStaleAfter marks a Claude plan reading as old: Claude Code refreshes it only while it runs.
const usageStaleAfter = time.Hour

type claudeMoney struct {
	AmountMinor float64 `json:"amount_minor"`
	Currency    string  `json:"currency"`
	Exponent    int     `json:"exponent"`
}

func (m claudeMoney) major() float64 { return m.AmountMinor / math.Pow10(m.Exponent) }

type claudeLimitRow struct {
	Kind     string   `json:"kind"`
	Percent  *float64 `json:"percent"`
	ResetsAt string   `json:"resets_at"`
	Active   bool     `json:"is_active"`
	Scope    *struct {
		Model *struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

// claudeCachedUsage is the part of cachedUsageUtilization the usage page uses; it holds no account id.
type claudeCachedUsage struct {
	FetchedAtMs int64
	Limits      []claudeLimitRow
	Spend       *claudeSpend
	CapReached  bool
}

type claudeSpend struct {
	Used    claudeMoney `json:"used"`
	Limit   claudeMoney `json:"limit"`
	Percent *float64    `json:"percent"`
	Enabled bool        `json:"enabled"`
}

func parseClaudeUtilization(fetchedAtMs int64, raw json.RawMessage) *claudeCachedUsage {
	var u struct {
		Limits     []claudeLimitRow `json:"limits"`
		Spend      *claudeSpend     `json:"spend"`
		ExtraUsage *struct {
			Reached bool `json:"spend_limit_reached"`
		} `json:"extra_usage"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil {
		return nil
	}
	c := &claudeCachedUsage{FetchedAtMs: fetchedAtMs, Limits: u.Limits, Spend: u.Spend}
	c.CapReached = u.ExtraUsage != nil && u.ExtraUsage.Reached
	return c
}

// applyClaudeUtilization overlays the cached reading from ~/.claude.json on the statusLine windows.
func (u *usageLimits) applyClaudeUtilization(a *agentUsage, now time.Time) {
	u.claudeConfig(now)
	if u.applyClaudeCached(a, u.claudePlan.usage, "claude", "Claude Code cached usage ("+u.homeRel(u.claudeCfg)+")", now) {
		a.SourcePath = u.homeRel(u.claudeCfg)
	}
}

// applyClaudeCached overlays one login's cached reading; hk keys its history and peaks ("claude" for the default login).
// It reports whether the cache is the newest reading, so the caller names it as the source.
func (u *usageLimits) applyClaudeCached(a *agentUsage, c *claudeCachedUsage, hk, source string, now time.Time) bool {
	if c == nil || c.FetchedAtMs <= 0 {
		return false
	}
	stMeasured := a.MeasuredAt
	newest := c.FetchedAtMs > stMeasured || stMeasured == 0
	a.MeasuredAt = max(a.MeasuredAt, c.FetchedAtMs)
	if newest {
		a.Source = source
	}
	a.Stale = now.Sub(time.UnixMilli(a.MeasuredAt)) > usageStaleAfter
	a.Note = ""
	scoped := 0
	for _, r := range c.Limits {
		// is_active marks the binding limit only; /usage shows every row.
		if r.Percent == nil {
			continue
		}
		t, err := time.Parse(time.RFC3339, r.ResetsAt)
		resets := int64(0)
		if err == nil {
			resets = roundMinuteMs(t.UnixMilli())
		}
		switch r.Kind {
		case "session", "weekly_all":
			key, mins := "5h", 300
			if r.Kind == "weekly_all" {
				key, mins = "weekly", 10080
			}
			for i := range a.Windows {
				// The cache wins only when newer than the statusLine copy, or when the copy lacks the window.
				old := a.Windows[i]
				if old.Key == key && (c.FetchedAtMs > stMeasured || (old.UsedPercent == nil && old.LastPercent == nil)) {
					pct := u.monotonic(hk+"/"+key, r.Percent, resets)
					a.Windows[i] = u.window(hk, key, mins, pct, resets, c.FetchedAtMs, now)
				}
			}
		case "weekly_scoped":
			label := "Week (scoped)"
			if r.Scope != nil && r.Scope.Model != nil && r.Scope.Model.DisplayName != "" {
				label = "Week (" + r.Scope.Model.DisplayName + ")"
			}
			key := "weekly_scoped"
			if scoped > 0 {
				key += ":" + strings.ToLower(strings.ReplaceAll(label, " ", "-"))
			}
			scoped++
			pct := u.monotonic(hk+"/"+key, r.Percent, resets)
			w := u.window(hk, key, 10080, pct, resets, c.FetchedAtMs, now)
			w.Label = label
			a.Windows = append(a.Windows, w)
		}
	}
	if s := c.Spend; s != nil && s.Enabled {
		spent, limit := s.Used.major(), s.Limit.major()
		cr := &usageCredits{Source: source, MeasuredAt: c.FetchedAtMs,
			Spent: &spent, Limit: &limit, Currency: s.Limit.Currency, Percent: s.Percent, CapReached: c.CapReached}
		if cr.Currency == "" {
			cr.Currency = s.Used.Currency
		}
		a.Credits = cr
		if c.CapReached {
			a.Alert = "Extra usage spend limit reached."
		}
	}
	return newest
}

func statuslineRoot(histPath string) string {
	if histPath == "" {
		return ""
	}
	return filepath.Dir(histPath)
}

// ownStatus reads the collector file of one config dir; nil when there is none.
func (u *usageLimits) ownStatus(dir string) *statusReading {
	if u.slDir == "" {
		return nil
	}
	return readStatusFile(statuslineFile(u.slDir, u.home, dir), "agent-monitor status line collector")
}

// applyStatus builds the two plan windows from one status line reading (nil gives empty windows).
func (u *usageLimits) applyStatus(a *agentUsage, rd *statusReading, hk string, now time.Time) {
	a.Windows = nil
	if rd != nil {
		a.Source, a.SourcePath, a.MeasuredAt = rd.source, u.homeRel(rd.path), rd.at
	}
	for _, spec := range []struct {
		name, key string
		min       int
	}{{"five_hour", "5h", 300}, {"seven_day", "weekly", 10080}} {
		var rl slWindow
		if rd != nil {
			rl = rd.rl[spec.name]
		}
		resets := roundMinuteMs(int64(rl.ResetsAt * 1000))
		pct := u.monotonic(hk+"/"+spec.key, rl.UsedPercentage, resets)
		var at int64
		if rd != nil {
			at = rd.at
		}
		a.Windows = append(a.Windows, u.window(hk, spec.key, spec.min, pct, resets, at, now))
	}
}

const claudeWireHint = "Confirm wiring for this login in Settings, Agents to get a live reading."

// claudeLiveNote sets Stale from the newest reading and, for an old or missing one, a note with the fix.
func (u *usageLimits) claudeLiveNote(a *agentUsage, collected bool, now time.Time) {
	if a.MeasuredAt > 0 {
		a.Stale = now.Sub(time.UnixMilli(a.MeasuredAt)) > usageStaleAfter
	}
	if a.MeasuredAt > 0 && !a.Stale {
		return
	}
	lead := "No plan reading yet."
	if a.Stale {
		lead = fmt.Sprintf("Plan reading is %d h old.", int(now.Sub(time.UnixMilli(a.MeasuredAt)).Hours()))
	}
	switch {
	case !collected:
		a.Note = lead + " " + claudeWireHint
	case a.Note == "":
		a.Note = lead + " The status line of this login saves a reading while a session of it runs."
	}
}

// roundMinuteMs rounds a reset time to the minute, so the statusLine copy and the cache share one window identity.
func roundMinuteMs(ms int64) int64 { return (ms + 30_000) / 60_000 * 60_000 }

// claudeUsageProfile is one more Claude config dir (another login) in the usage reading.
type claudeUsageProfile struct {
	p    claudeProfile
	scan *usageScanner
	plan cachedPlan
}

// syncClaudeExtra matches the scanners to the config dirs found now; caller holds u.mu.
func (u *usageLimits) syncClaudeExtra() []*claudeUsageProfile {
	var out []*claudeUsageProfile
	if u.claudeDirs == nil {
		return out
	}
	live := map[string]bool{}
	for _, p := range u.claudeDirs() {
		root := p.Projects()
		if root == u.claude.root || realPath(root) == realPath(u.claude.root) || live[p.Dir] {
			continue
		}
		live[p.Dir] = true
		e := u.claudeExtra[p.Dir]
		if e == nil {
			e = &claudeUsageProfile{scan: newUsageScanner(root, false, u.now)}
			if d, ok := u.savedExtra[root]; ok && !e.scan.restore(d) {
				e.scan.files, e.scan.seen = map[string]*usageFile{}, map[uint64]usageSeen{}
			}
			delete(u.savedExtra, root)
			if u.claudeExtra == nil {
				u.claudeExtra = map[string]*claudeUsageProfile{}
			}
			u.claudeExtra[p.Dir] = e
		}
		e.p = p
		out = append(out, e)
	}
	for dir := range u.claudeExtra {
		if !live[dir] {
			delete(u.claudeExtra, dir)
		}
	}
	return out
}

func sumModelTotals(fns ...func(int64) map[string]*usageModel) func(int64) map[string]*usageModel {
	if len(fns) == 1 {
		return fns[0]
	}
	return func(from int64) map[string]*usageModel {
		out := map[string]*usageModel{}
		for _, fn := range fns {
			for k, m := range fn(from) {
				o := out[k]
				if o == nil {
					c := *m
					out[k] = &c
					continue
				}
				o.InTokens += m.InTokens
				o.OutTokens += m.OutTokens
				o.CacheRead += m.CacheRead
				o.CacheWrite += m.CacheWrite
				o.CostUSD += m.CostUSD
				o.Messages += m.Messages
			}
		}
		return out
	}
}

// claudeExtraUsage gives one card per extra login; a dir on the default login adds its tokens to the default card instead.
func (u *usageLimits) claudeExtraUsage(def *agentUsage, extra []*claudeUsageProfile, now time.Time) []agentUsage {
	type group struct {
		first *claudeUsageProfile
		fns   []func(int64) map[string]*usageModel
		names []string
		dirs  []string
	}
	groups := map[string]*group{}
	var order []string
	defFns := []func(int64) map[string]*usageModel{u.claude.modelTotals}
	for _, e := range extra {
		e.scan.scan()
		e.plan.read(e.p.Cfg, now)
		if e.plan.acct == nil {
			// No login in this dir (an API key, or signed out): the dir itself is the identity.
			e.plan.acct = newUsageAccount("dir:"+e.p.Dir, "", "")
		}
		key := e.plan.acct.Key
		if def.Account != nil && def.Account.Key == key {
			defFns = append(defFns, e.scan.modelTotals)
			if rd := u.ownStatus(e.p.Dir); rd != nil && rd.at > def.MeasuredAt {
				def.SourcePath = ""
				u.applyStatus(def, rd, "claude", now)
				u.applyClaudeUtilization(def, now)
				u.claudeLiveNote(def, statuslineDirHasCollector(e.p.Dir) || statuslineDirHasCollector(filepath.Join(u.home, ".claude")), now)
			}
			continue
		}
		g := groups[key]
		if g == nil {
			g = &group{first: e}
			groups[key] = g
			order = append(order, key)
		} else if e.plan.usage != nil && (g.first.plan.usage == nil || e.plan.usage.FetchedAtMs > g.first.plan.usage.FetchedAtMs) {
			g.first = e
		}
		g.fns = append(g.fns, e.scan.modelTotals)
		g.names = append(g.names, e.p.Name)
		g.dirs = append(g.dirs, e.p.Dir)
	}
	if len(defFns) > 1 {
		def.Local, def.Models = u.local(sumModelTotals(defFns...), def.Windows, now, true)
	}
	var out []agentUsage
	for _, key := range order {
		g := groups[key]
		e := g.first
		hk := "claude@" + key
		a := agentUsage{Agent: "claude", Installed: def.Installed, Source: "none", SourcePath: e.p.Cfg, Plan: e.plan.plan, Account: e.plan.acct,
			Profile:     strings.Join(g.names, ", "),
			LocalSource: "Claude Code transcripts in " + u.homeRel(e.p.Projects()) + ", cost at public list prices"}
		var rds []*statusReading
		collected := false
		for _, d := range g.dirs {
			rds = append(rds, u.ownStatus(d))
			collected = collected || statuslineDirHasCollector(d)
		}
		u.applyStatus(&a, newestStatus(rds...), hk, now)
		if u.applyClaudeCached(&a, e.plan.usage, hk, "Claude Code cached usage ("+u.homeRel(e.p.Cfg)+")", now) {
			a.SourcePath = e.p.Cfg
		}
		u.claudeLiveNote(&a, collected, now)
		a.Local, a.Models = u.local(sumModelTotals(g.fns...), a.Windows, now, true)
		out = append(out, a)
	}
	return out
}

func (u *usageLimits) homeRel(p string) string {
	if r, ok := strings.CutPrefix(p, u.home+"/"); ok && u.home != "" {
		return "~/" + r
	}
	return p
}
