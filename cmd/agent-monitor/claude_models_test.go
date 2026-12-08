package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeModelLabel(t *testing.T) {
	for id, want := range map[string]string{
		"claude-opus-5-5":            "Opus 5.5",
		"claude-sonnet-4-20250514":   "Sonnet 4 (2025-05-14)",
		"claude-haiku-4-5-20251001":  "Haiku 4.5 (2025-10-01)",
		"claude-fable-5-2[1m]":       "Fable 5.2 [1M]",
		"claude-3-5-sonnet-20241022": "Sonnet 3.5 (2024-10-22)",
		"opus":                       "Opus (latest)",
		"my-custom/model":            "my-custom/model",
		"claude-":                    "claude-",
	} {
		if got := claudeModelLabel(id); got != want {
			t.Errorf("label(%q) = %q, want %q", id, got, want)
		}
	}
}

func writeTranscript(t *testing.T, dir, name string, lines ...string) {
	t.Helper()
	p := filepath.Join(dir, "projects", "p1")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeModelListOrderAndDedupe(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":"claude-mythos-5-2"}`), 0o644)
	cfg := filepath.Join(dir, ".claude.json")
	os.WriteFile(cfg, []byte(`{"additionalModelOptionsCache":[{"value":"claude-fable-5-2[1m]","label":"Fable"}],"oauthAccount":{"emailAddress":"x@example.com","organizationType":"claude_team"}}`), 0o644)
	now := time.Now()
	old := now.Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
	recent := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339Nano)
	writeTranscript(t, dir, "a.jsonl",
		`{"timestamp":"`+old+`","message":{"model":"claude-sonnet-5-5"}}`,
		`{"timestamp":"`+recent+`","message":{"model":"claude-haiku-5-5"}}`,
		`{"timestamp":"`+recent+`","message":{"model":"claude-mythos-5-2"}}`,
		`{"timestamp":"`+recent+`","message":{"model":"<synthetic>"}}`,
		`{"timestamp":"`+old+`","message":{"model":"claude-sonnet-5-5"}}`)
	cat := catalogAgent{Models: []catalogModel{
		{ID: "claude-opus-5-5", Label: "Opus 5.5", Plans: []string{"team"}},
		{ID: "claude-sonnet-5-5", Label: "Sonnet 5.5"},
		{ID: "claude-opus-4-1", Deprecated: true},
		{ID: "opus", Label: "Opus (latest)", Alias: true},
	}}
	p := claudeProfile{Name: "work", Dir: dir, Cfg: cfg}
	got := claudeModelListWith(p, now, cat, claudeLoginCtx(p), nil)
	var ids, srcs, sts []string
	for _, m := range got {
		ids, srcs, sts = append(ids, m.ID), append(srcs, m.Source), append(sts, m.Status)
	}
	wantIDs := "claude-mythos-5-2,claude-fable-5-2[1m],claude-haiku-5-5,claude-sonnet-5-5,claude-opus-5-5,opus,sonnet,haiku"
	wantSrc := "configured,account,used,used,catalog,alias,alias,alias"
	wantSt := "used,unknown,used,used,listed,unknown,unknown,unknown"
	if strings.Join(ids, ",") != wantIDs || strings.Join(srcs, ",") != wantSrc || strings.Join(sts, ",") != wantSt {
		t.Fatalf("ids %v sources %v statuses %v", ids, srcs, sts)
	}
	if !got[0].Default || got[0].LastUsed == 0 || got[0].Label != "Mythos 5.2" || got[3].Label != "Sonnet 5.5" || got[5].LastUsed != 0 {
		t.Fatalf("entries %+v %+v", got[0], got[5])
	}
}

func TestCatalogMergeAndRules(t *testing.T) {
	base := modelCatalog{Agents: map[string]catalogAgent{"claude": {Models: []catalogModel{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}, {ID: "c"}}, Rules: []catalogRule{{Plan: "team", Allow: []string{"b"}}}}}}
	over := modelCatalog{Agents: map[string]catalogAgent{
		"claude":   {Models: []catalogModel{{ID: "a", Label: "A2"}, {ID: "c", Removed: true}, {ID: "d"}}, Rules: []catalogRule{{Login: "work", Deny: []string{"b"}}}},
		"newagent": {Models: []catalogModel{{ID: "x"}}},
	}}
	m := mergeCatalog(base, over)
	var ids []string
	for _, x := range m.Agents["claude"].Models {
		ids = append(ids, x.ID+"="+x.Label)
	}
	if strings.Join(ids, ",") != "a=A2,b=B,d=" || len(m.Agents["newagent"].Models) != 1 {
		t.Fatalf("merged %v", ids)
	}
	ag := m.Agents["claude"]
	b := catalogModel{ID: "b", Plans: []string{"pro"}}
	if st, keep := ag.allowedFor(b, loginCtx{Plan: "team", Login: "work"}); keep {
		t.Fatalf("deny rule did not apply: %q", st)
	}
	if st, keep := ag.allowedFor(b, loginCtx{Plan: "team", Login: "default"}); !keep || st != "listed" {
		t.Fatalf("allow rule: %q %v", st, keep)
	}
	if st, _ := ag.allowedFor(b, loginCtx{Plan: "pro", Login: "default"}); st != "listed" {
		t.Fatalf("plans glob: %q", st)
	}
	if st, keep := ag.allowedFor(catalogModel{ID: "z"}, loginCtx{Plan: "max"}); st != "unknown" || !keep {
		t.Fatalf("unknown: %q", st)
	}
}

func TestCatalogLoadsDefaultAndOverride(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	if c := loadModelCatalog(); len(c.Agents["claude"].Models) < 5 || len(c.Sources) == 0 {
		t.Fatalf("default catalog is thin: %+v", c.Agents["claude"])
	}
	os.WriteFile(filepath.Join(stateDir(), "models.json"), []byte(`{"agents":{"claude":{"models":[{"id":"opus","removed":true},{"id":"claude-zeta-9","label":"Zeta 9"}]}}}`), 0o644)
	var ids []string
	for _, m := range loadModelCatalog().Agents["claude"].Models {
		ids = append(ids, m.ID)
	}
	j := strings.Join(ids, ",")
	if strings.Contains(","+j+",", ",opus,") || !strings.Contains(j, "claude-zeta-9") {
		t.Fatalf("override not applied: %s", j)
	}
}

func TestModelStatusPrecedence(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeTranscript(t, dir, "a.jsonl", `{"timestamp":"`+now.UTC().Format(time.RFC3339Nano)+`","message":{"model":"claude-opus-5-5"}}`)
	cat := catalogAgent{Models: []catalogModel{{ID: "claude-opus-5-5", Plans: []string{"team"}}, {ID: "claude-fable-5-2"}, {ID: "claude-sonnet-5-5"}}}
	probes := map[string]probeRecord{
		probeKey("claude", "work", "claude-opus-5-5"):   {Status: "denied", At: 1},
		probeKey("claude", "work", "claude-fable-5-2"):  {Status: "verified", At: 2},
		probeKey("claude", "work", "claude-sonnet-5-5"): {Status: "limited", At: 3, Note: "usage limit"},
	}
	got := claudeModelListWith(claudeProfile{Name: "work", Dir: dir}, now, cat, loginCtx{Plan: "team", Login: "work"}, probes)
	st := map[string]string{}
	for _, m := range got {
		st[m.ID] = m.Status
	}
	if st["claude-opus-5-5"] != "denied" || st["claude-fable-5-2"] != "verified" || st["claude-sonnet-5-5"] != "unknown" {
		t.Fatalf("statuses %v", st)
	}
}

func TestClassifyProbe(t *testing.T) {
	for _, c := range []struct {
		exit    int
		out     string
		timeout bool
		want    string
	}{
		{0, "ok\n", false, "verified"},
		{1, "There's an issue with the selected model (claude-nonexistent-9-9). It may not exist or you may not have access to it. Run --model to pick a different model.\n[claude-code:unrecognized_model] {}", false, "denied"},
		{1, "Claude usage limit reached. Your limit will reset at 5pm.", false, "limited"},
		{1, "API Error: 429 rate_limit_error", false, "limited"},
		{0, "5-hour limit reached", false, "limited"},
		{1, "something else broke", false, "error"},
		{-1, "", true, "error"},
	} {
		if got, _ := classifyProbe(c.exit, c.out, c.timeout); got != c.want {
			t.Errorf("classify(%d,%q) = %s, want %s", c.exit, c.out, got, c.want)
		}
	}
}

func TestProbeRouteLevelAndValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	var gotArgs []string
	old := probeRun
	probeRun = func(bin string, args, env []string, dir string, to time.Duration) (int, string, bool) {
		gotArgs = args
		return 0, "ok", false
	}
	defer func() { probeRun = old }()
	mux := http.NewServeMux()
	claudeProfileRoutes(mux)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/models/probe", strings.NewReader(body)))
		return rec
	}
	if r := post(`{"agent":"claude","profile":"default","model":"opus; rm -rf /"}`); r.Code != 400 {
		t.Fatalf("shell chars: %d", r.Code)
	}
	if r := post(`{"agent":"claude","profile":"nope","model":"opus"}`); r.Code != 400 {
		t.Fatalf("profile: %d", r.Code)
	}
	if r := post(`{"agent":"codex","profile":"default","model":"gpt-x"}`); r.Code != 400 {
		t.Fatalf("agent: %d", r.Code)
	}
	r := post(`{"agent":"claude","profile":"default","model":"claude-opus-5-5[1m]"}`)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"verified"`) || strings.Join(gotArgs, " ") == "" {
		t.Fatalf("ok probe: %d %s", r.Code, r.Body.String())
	}
	if r := post(`{"agent":"claude","profile":"default","model":"claude-opus-5-5[1m]"}`); r.Code != 429 {
		t.Fatalf("cooldown: %d", r.Code)
	}
	if rec := loadProbes()[probeKey("claude", "default", "claude-opus-5-5[1m]")]; rec.Status != "verified" {
		t.Fatalf("not stored: %+v", rec)
	}
	if lv := routeLevel("POST", "/api/models/probe"); lv != LevelControl {
		t.Fatalf("level %v", lv)
	}
}

func TestClaudeProfilesRouteHasModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AGENT_MONITOR_CLAUDE_DIRS", "")
	claudeModelCache.Range(func(k, _ any) bool { claudeModelCache.Delete(k); return true })
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"model":"opus"}`), 0o644)
	mux := http.NewServeMux()
	claudeProfileRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/claude/profiles", nil))
	var out struct {
		Profiles []map[string]any `json:"profiles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Profiles) == 0 {
		t.Fatalf("%v %s", err, rec.Body.String())
	}
	allowed := map[string]bool{"name": true, "dir": true, "account": true, "default": true, "hooks": true, "statusline": true, "models": true, "modelsNote": true}
	for k := range out.Profiles[0] {
		if !allowed[k] {
			t.Errorf("unexpected key %q", k)
		}
	}
	ms, _ := out.Profiles[0]["models"].([]any)
	if len(ms) < 3 || out.Profiles[0]["modelsNote"] == "" {
		t.Fatalf("models %v", ms)
	}
}

func TestClaudeModelIDValidation(t *testing.T) {
	for _, id := range []string{"claude-opus-5-5", "claude-fable-5-2[1m]", "opus", "claude-haiku-4-5-20251001"} {
		if _, err := terminalFlags(terminalStart{Agent: "claude", Model: id}); err != nil {
			t.Errorf("%q rejected: %v", id, err)
		}
	}
	for _, id := range []string{"opus; rm -rf /", "a b", "$(x)", "`x`", "-x", "a|b", "a\nb"} {
		if _, err := terminalFlags(terminalStart{Agent: "claude", Model: id}); err == nil {
			t.Errorf("%q accepted", id)
		}
		m := &OrchManager{}
		if _, err := m.newThread(orchCreate{Agent: "claude", Cwd: t.TempDir(), Model: id}, ""); err == nil || !strings.Contains(err.Error(), "model") {
			t.Errorf("newThread accepted %q: %v", id, err)
		}
	}
}
