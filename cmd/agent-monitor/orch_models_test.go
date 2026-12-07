package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func modelIDs(ms []any) []string {
	var ids []string
	for _, m := range ms {
		ids = append(ids, m.(map[string]any)["id"].(string))
	}
	return ids
}

func TestParseCodexCatalog(t *testing.T) {
	b := []byte(`{"models":[{"slug":"b","display_name":"B","visibility":"list","priority":2},{"slug":"h","visibility":"hide","priority":1},{"slug":"a","display_name":"A","visibility":"list","priority":3}]}`)
	if got := modelIDs(parseCodexCatalog(b, "")); !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Fatalf("priority order, hidden dropped: %v", got)
	}
	if got := modelIDs(parseCodexCatalog(b, "a")); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("default first: %v", got)
	}
	if got := modelIDs(parseCodexCatalog(b, "custom")); !reflect.DeepEqual(got, []string{"custom", "b", "a"}) {
		t.Fatalf("unlisted default is kept: %v", got)
	}
	if parseCodexCatalog([]byte("nope"), "x") != nil {
		t.Fatal("bad json must give no models")
	}
}

func TestParseOpencodeModels(t *testing.T) {
	out := []byte("opencode/a\nnoise line\nx/y\n\n")
	if got := modelIDs(parseOpencodeModels(out, "x/y")); !reflect.DeepEqual(got, []string{"x/y", "opencode/a"}) {
		t.Fatalf("%v", got)
	}
}

func TestCursorConfigModels(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cli-config.json")
	cfg := `{"authInfo":{"token":"secret"},"model":{"modelId":"m1","displayName":"M One"},"modelSelectionHistory":["m1","m2","m3","m2"]}`
	if err := os.WriteFile(p, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := cursorConfigModels(p)
	if got := modelIDs(ms); !reflect.DeepEqual(got, []string{"m1", "m2", "m3"}) || ms[0].(map[string]any)["name"] != "M One" {
		t.Fatalf("%v", ms)
	}
	if cursorConfigModels(filepath.Join(t.TempDir(), "none.json")) != nil {
		t.Fatal("missing file must give no models")
	}
}

func TestConfigTopString(t *testing.T) {
	d := t.TempDir()
	toml := filepath.Join(d, "c.toml")
	if err := os.WriteFile(toml, []byte("model_x = \"no\"\nmodel = \"gpt-x\" # note\n[tbl]\nmodel = \"other\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := tomlTopString(toml, "model"); got != "gpt-x" {
		t.Fatalf("toml %q", got)
	}
	js := filepath.Join(d, "c.json")
	if err := os.WriteFile(js, []byte(`{"model":"p/m"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := jsonTopString(js, "model"); got != "p/m" {
		t.Fatalf("json %q", got)
	}
}

func TestOrchAgentProbeCache(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := newOrchAgents()
	var vers, lists atomic.Int32
	a.version = func(string) string { vers.Add(1); return "v" }
	a.listModels = func(string, string) []any { lists.Add(1); return []any{"m"} }

	p := a.probe("k", "codex", bin)
	a.probe("k", "codex", bin)
	if vers.Load() != 1 || lists.Load() != 1 || p.version != "v" || len(p.models) != 1 {
		t.Fatalf("second call must hit the cache: versions %d lists %d", vers.Load(), lists.Load())
	}

	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(bin, future, future); err != nil {
		t.Fatal(err)
	}
	a.probe("k", "codex", bin)
	if vers.Load() != 2 || lists.Load() != 2 {
		t.Fatalf("a new mtime must reprobe: versions %d", vers.Load())
	}

	a.mu.Lock()
	e := a.probes["k"]
	e.at = time.Now().Add(-2 * orchAgentCacheTTL)
	a.probes["k"] = e
	a.mu.Unlock()
	a.probe("k", "codex", bin)
	if vers.Load() != 2 {
		t.Fatal("an expired entry is served at once, not probed in the request")
	}
	deadline := time.Now().Add(3 * time.Second)
	for vers.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if vers.Load() != 3 {
		t.Fatalf("an expired entry must refresh in the background: %d", vers.Load())
	}
}
