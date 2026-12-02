package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
