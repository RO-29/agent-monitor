package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScanPiJSONL(t *testing.T) {
	det := &SessionDetail{}
	agg, err := scanPiJSONL("testdata/pi/session.jsonl", det, 0)
	if err != nil {
		t.Fatal(err)
	}
	if agg.SessionID != "11111111-2222-3333-4444-555555555555" || agg.Cwd != "/work/demo" || agg.Model != "model-a" {
		t.Fatalf("header fields wrong: %+v", agg)
	}
	if agg.Tokens.Input != 250 || agg.Tokens.Output != 30 || agg.Tokens.CacheRead != 5 || agg.Tokens.CacheCreate != 7 {
		t.Fatalf("tokens wrong: %+v", agg.Tokens)
	}
	if agg.FirstMessage != "first prompt" || agg.LastMessage != "done" || agg.MessageCount != 3 {
		t.Fatalf("messages wrong: %+v", agg)
	}
	if agg.ToolUsage["bash"] != 1 {
		t.Fatalf("tool usage: %v", agg.ToolUsage)
	}
	if len(det.Messages) != 3 || len(det.ToolCalls) != 1 || det.ToolCalls[0].Result != "file.txt" {
		t.Fatalf("detail wrong: %+v", det)
	}
}

func TestScanPiJSONLSkipsOversizeLine(t *testing.T) {
	big := `{"type":"message","message":{"role":"user","content":[{"type":"text","text":"` + strings.Repeat("x", piLineMax+10) + `"}]}}` + "\n"
	hdr := `{"type":"session","id":"s1","timestamp":"2026-03-12T19:12:25.043Z","cwd":"/w"}` + "\n"
	fp := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(fp, []byte(hdr+big+hdr), 0o600); err != nil {
		t.Fatal(err)
	}
	agg, err := scanPiJSONL(fp, nil, 0)
	if err != nil || agg.SessionID != "s1" || agg.MessageCount != 0 {
		t.Fatalf("agg=%+v err=%v", agg, err)
	}
}

func TestPiUsageScanner(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "--work--")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1_800_000_000_000)
	at := now.Add(-time.Hour).UnixMilli()
	old := now.Add(-9 * 24 * time.Hour).UnixMilli()
	lines := []string{
		`{"type":"session","id":"s1","cwd":"/w","timestamp":"2027-01-15T07:00:00Z"}`,
		`{"type":"model_change","modelId":"sonnet-x"}`,
		fmt.Sprintf(`{"type":"message","message":{"role":"assistant","timestamp":%d,"usage":{"input":100,"output":50,"cacheRead":10,"cacheWrite":5,"cost":{"total":0.25}}}}`, at),
		fmt.Sprintf(`{"type":"message","message":{"role":"assistant","model":"gpt-y","timestamp":%d,"usage":{"input":1000000,"output":0}}}`, at),
		fmt.Sprintf(`{"type":"message","message":{"role":"assistant","timestamp":%d,"usage":{"input":7,"output":7}}}`, old),
		fmt.Sprintf(`{"type":"message","message":{"role":"user","timestamp":%d}}`, at),
	}
	p := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, now, now); err != nil {
		t.Fatal(err)
	}
	s := newPiUsageScanner(root, func() time.Time { return now })
	s.root = root
	s.scan()
	ms := s.modelTotals(now.Add(-5 * time.Hour).UnixMilli())
	if m := ms["sonnet-x"]; m == nil || m.InTokens != 100 || m.OutTokens != 50 || m.CacheRead != 10 || m.CacheWrite != 5 || m.CostUSD != 0.25 || m.Messages != 1 {
		t.Fatalf("sonnet-x %+v", m)
	}
	if m := ms["gpt-y"]; m == nil || m.Messages != 1 || m.CostUSD != 1.25 {
		t.Fatalf("gpt-y %+v", m)
	}
	if len(ms) != 2 || !s.estimated() {
		t.Fatalf("models %v estimated %v", len(ms), s.estimated())
	}
}
