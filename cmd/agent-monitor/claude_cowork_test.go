package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestClaudeCoworkSessions(t *testing.T) {
	appDir := t.TempDir()
	orgDir := filepath.Join(appDir, "local-agent-mode-sessions", "acct-1", "org-1")
	agentDir := filepath.Join(orgDir, "agent")
	skillsDir := filepath.Join(orgDir, "skills-plugin")
	for _, d := range []string{orgDir, agentDir, skillsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	fixedNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	origNow := claudeCoworkNowFn
	claudeCoworkNowFn = func() time.Time { return fixedNow }
	t.Cleanup(func() { claudeCoworkNowFn = origNow })

	recentTS := fixedNow.Add(-30 * time.Second).Format(time.RFC3339Nano)
	oldTS := fixedNow.Add(-2 * time.Hour).Format(time.RFC3339Nano)

	// Load order index: starred (u4) + unindexed (u2) come first, then active by day desc (u1), then archived (u3).
	idxRaw := `{
  "v": 1,
  "s": {
    "local_11111111-1111-4111-8111-111111111111": [20438, 0],
    "local_33333333-3333-4333-8333-333333333333": [20439, 1],
    "local_44444444-4444-4444-8444-444444444444": [20430, 2]
  }
}`
	if err := os.WriteFile(filepath.Join(orgDir, "session-load-order.idx"), []byte(idxRaw), 0o600); err != nil {
		t.Fatalf("write idx: %v", err)
	}

	writeJSON := func(path string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %s: %v", path, err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	// Session 1: active running session with >64 KiB audit.jsonl and isolated transcript.
	u1 := "local_11111111-1111-4111-8111-111111111111"
	writeJSON(filepath.Join(orgDir, u1+".json"), map[string]any{
		"sessionId":           u1,
		"cliSessionId":        "cli-1111",
		"cwd":                 "/tmp/example/project-1",
		"createdAt":           fixedNow.Add(-1 * time.Hour).UnixMilli(),
		"lastActivityAt":      fixedNow.Add(-1 * time.Minute).UnixMilli(),
		"model":               "claude-opus-4-6",
		"title":               "Build Cowork Watcher",
		"sessionType":         "cowork",
		"userSelectedFolders": []string{"/tmp/example/project-1"},
	})
	u1Dir := filepath.Join(orgDir, u1)
	u1Proj := filepath.Join(u1Dir, ".claude", "projects", "-tmp-example-project-1")
	if err := os.MkdirAll(u1Proj, 0o700); err != nil {
		t.Fatalf("mkdir u1Proj: %v", err)
	}
	u1Transcript := filepath.Join(u1Proj, "cli-1111.jsonl")
	if err := os.WriteFile(u1Transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	// Pad audit.jsonl beyond 64 KiB so bounded tail reading is exercised.
	var auditBuf strings.Builder
	padLine := `{"_audit_timestamp":"` + oldTS + `","type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("x", 1024) + `"}]}}` + "\n"
	for i := 0; i < 80; i++ {
		auditBuf.WriteString(padLine)
	}
	auditBuf.WriteString(`{"_audit_timestamp":"` + recentTS + `","type":"assistant","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"text","text":"Running tests now"},{"type":"tool_use","name":"Bash"}]}}` + "\n")
	if err := os.WriteFile(filepath.Join(u1Dir, "audit.jsonl"), []byte(auditBuf.String()), 0o600); err != nil {
		t.Fatalf("write u1 audit: %v", err)
	}

	// Session 2: unindexed session using 8-hex short dir with AskUserQuestion -> waiting.
	u2 := "local_22222222-2222-4222-8222-222222222222"
	writeJSON(filepath.Join(orgDir, u2+".json"), map[string]any{
		"sessionId":      u2,
		"cwd":            "/tmp/example/project-2",
		"createdAt":      fixedNow.Add(-20 * time.Minute).UnixMilli(),
		"lastActivityAt": fixedNow.Add(-10 * time.Minute).UnixMilli(),
		"model":          "claude-sonnet-4-6",
		"initialMessage": "Deploy staging service",
		"sessionType":    "cowork",
	})
	u2ShortDir := filepath.Join(orgDir, "22222222")
	if err := os.MkdirAll(u2ShortDir, 0o700); err != nil {
		t.Fatalf("mkdir u2ShortDir: %v", err)
	}
	u2Audit := `{"_audit_timestamp":"` + recentTS + `","type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Approve deploy?"},{"type":"tool_use","name":"AskUserQuestion"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(u2ShortDir, "audit.jsonl"), []byte(u2Audit), 0o600); err != nil {
		t.Fatalf("write u2 audit: %v", err)
	}

	// Session 3: archived completed session -> idle, sorted after active.
	u3 := "local_33333333-3333-4333-8333-333333333333"
	writeJSON(filepath.Join(orgDir, u3+".json"), map[string]any{
		"sessionId":      u3,
		"cwd":            "/tmp/example/project-3",
		"createdAt":      fixedNow.Add(-5 * time.Hour).UnixMilli(),
		"lastActivityAt": fixedNow.Add(-2 * time.Hour).UnixMilli(),
		"isArchived":     true,
		"title":          "Archived Research",
		"sessionType":    "cowork",
	})
	u3Dir := filepath.Join(orgDir, u3)
	if err := os.MkdirAll(u3Dir, 0o700); err != nil {
		t.Fatalf("mkdir u3Dir: %v", err)
	}
	u3Audit := `{"_audit_timestamp":"` + oldTS + `","type":"result","subtype":"success","result":"Done inspecting"}` + "\n"
	if err := os.WriteFile(filepath.Join(u3Dir, "audit.jsonl"), []byte(u3Audit), 0o600); err != nil {
		t.Fatalf("write u3 audit: %v", err)
	}

	// Session 4: starred agent/ session with questionAskedAt -> waiting.
	u4 := "local_44444444-4444-4444-8444-444444444444"
	qTS := fixedNow.Add(-5 * time.Minute).UnixMilli()
	writeJSON(filepath.Join(agentDir, u4+".json"), map[string]any{
		"sessionId":       u4,
		"cliSessionId":    "cli-4444",
		"cwd":             "/tmp/example/agent-dir",
		"createdAt":       fixedNow.Add(-30 * time.Minute).UnixMilli(),
		"lastActivityAt":  qTS,
		"questionAskedAt": qTS,
		"isStarred":       true,
		"title":           "Agent Task",
		"sessionType":     "agent",
	})

	// Excluded files and secret configs must never be parsed or exposed.
	writeJSON(filepath.Join(skillsDir, "local_99999999-9999-4999-8999-999999999999.json"), map[string]any{
		"sessionId": "local_99999999-9999-4999-8999-999999999999",
		"title":     "Must Be Skipped",
	})
	if err := os.WriteFile(filepath.Join(appDir, "config.json"), []byte(`{"oauth":"SECRET_CONFIG_VAL"}`), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orgDir, "remote-control-state.json"), []byte(`{"token":"SECRET_RC_VAL"}`), 0o600); err != nil {
		t.Fatalf("write remote-control-state.json: %v", err)
	}

	sessions, err := ScanClaudeCoworkSessions(appDir)
	if err != nil {
		t.Fatalf("ScanClaudeCoworkSessions: %v", err)
	}
	if len(sessions) != 4 {
		t.Fatalf("expected 4 sessions, got %d: %+v", len(sessions), sessions)
	}

	// Verify load-order: unindexed (u2) + starred (u4) before active (u1) before archived (u3).
	pos := make(map[string]int, len(sessions))
	byID := make(map[string]ClaudeCoworkSession, len(sessions))
	for i, s := range sessions {
		pos[s.SessionID] = i
		byID[s.SessionID] = s
	}
	if !(pos[u2] < pos[u1] && pos[u4] < pos[u1] && pos[u1] < pos[u3]) {
		t.Fatalf("unexpected load order positions: u2=%d u4=%d u1=%d u3=%d", pos[u2], pos[u4], pos[u1], pos[u3])
	}

	s1 := byID[u1]
	if s1.Status != "running" || s1.LastToolName != "Bash" || s1.LastSnippet != "Running tests now" {
		t.Fatalf("s1 status/tool/snippet mismatch: %+v", s1)
	}
	if s1.CLISessionID != "cli-1111" || s1.Model != "claude-opus-4-6" || len(s1.TranscriptPaths) != 1 || s1.TranscriptPaths[0] != u1Transcript {
		t.Fatalf("s1 metadata/transcript mismatch: %+v", s1)
	}
	if len(s1.SelectedFolders) != 1 || s1.SelectedFolders[0] != "/tmp/example/project-1" {
		t.Fatalf("s1 folders mismatch: %+v", s1.SelectedFolders)
	}

	s2 := byID[u2]
	if s2.Status != "waiting" || s2.LastToolName != "AskUserQuestion" || s2.Title != "Deploy staging service" {
		t.Fatalf("s2 mismatch: %+v", s2)
	}
	if !strings.HasSuffix(s2.AuditPath, filepath.Join("22222222", "audit.jsonl")) {
		t.Fatalf("s2 expected 8-hex audit path, got %q", s2.AuditPath)
	}

	s3 := byID[u3]
	if s3.Status != "idle" || !s3.IsArchived || s3.LastSnippet != "Done inspecting" {
		t.Fatalf("s3 mismatch: %+v", s3)
	}

	s4 := byID[u4]
	if s4.Status != "waiting" || !s4.IsStarred || s4.SessionType != "agent" {
		t.Fatalf("s4 mismatch: %+v", s4)
	}

	encoded, _ := json.Marshal(sessions)
	if strings.Contains(string(encoded), "SECRET_") || strings.Contains(string(encoded), "Must Be Skipped") {
		t.Fatalf("output included excluded or secret data: %s", string(encoded))
	}
}

func TestClaudeCodeTabExtras(t *testing.T) {
	appDir := t.TempDir()
	orgDir := filepath.Join(appDir, "claude-code-sessions", "acct-1", "org-1")
	waitDir := filepath.Join(orgDir, "waiting-input")
	limitDir := filepath.Join(orgDir, "limit-held")
	for _, d := range []string{waitDir, limitDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// v1 manifest in waiting-input.
	waitManifest := `{
  "v": 1,
  "sessionId": "local_aaaa",
  "cleanShutdown": true,
  "readIfOpen": false,
  "savedAt": 1700000500000,
  "entries": [
    {
      "uuid": "entry-1",
      "initiator": "user",
      "cause": "needs-approval",
      "heldForAge": false,
      "msg": {
        "type": "user",
        "uuid": "msg-1",
        "session_id": "cli-aaaa",
        "timestamp": "2026-12-16T11:55:00Z",
        "message": {
          "role": "user",
          "content": [{"type": "text", "text": "Continue with migration"}]
        }
      }
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(waitDir, "local_aaaa.json"), []byte(waitManifest), 0o600); err != nil {
		t.Fatalf("write wait manifest: %v", err)
	}

	// Flat marker fallback in waiting-input.
	flatMarker := `{"sessionId":"local_bbbb","cliSessionId":"cli-bbbb","reason":"tool-permission","toolName":"Edit","prompt":"Allow edit to main.go?"}`
	if err := os.WriteFile(filepath.Join(waitDir, "local_bbbb.json"), []byte(flatMarker), 0o600); err != nil {
		t.Fatalf("write flat marker: %v", err)
	}

	// Forbidden secret file inside waiting-input must be skipped.
	if err := os.WriteFile(filepath.Join(waitDir, "config.json"), []byte(`{"secret":"DO_NOT_READ"}`), 0o600); err != nil {
		t.Fatalf("write forbidden file: %v", err)
	}

	// v1 manifest in limit-held with limitResetsAt.
	limitManifest := `{
  "v": 1,
  "sessionId": "local_cccc",
  "savedAt": 1700000600000,
  "entries": [
    {
      "uuid": "entry-limit-1",
      "initiator": "user",
      "cause": "rate-limit",
      "limitHeld": true,
      "limitResetsAt": 1700004200000,
      "msg": {
        "type": "user",
        "uuid": "msg-limit-1",
        "session_id": "cli-cccc",
        "timestamp": "2026-12-16T11:58:00Z",
        "message": {
          "role": "user",
          "content": "Resume after reset"
        }
      }
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(limitDir, "local_cccc.json"), []byte(limitManifest), 0o600); err != nil {
		t.Fatalf("write limit manifest: %v", err)
	}

	// git-worktrees.json schemaVersion 2.
	wtRaw := `{
  "schemaVersion": 2,
  "worktrees": {
    "wt-alpha": {
      "name": "wt-alpha",
      "path": "/tmp/example/.claude-worktrees/repo/wt-alpha",
      "baseRepo": "/tmp/example/repo",
      "branch": "claude/wt-alpha",
      "sourceBranch": "main",
      "leasedBy": "local_aaaa",
      "status": "leased",
      "remote": true,
      "hookBased": false,
      "adopted": false,
      "createdAt": 1700000100000
    },
    "wt-pool": {
      "path": "/tmp/example/.claude-worktrees/repo/wt-pool",
      "baseRepo": "/tmp/example/repo",
      "branch": "claude/wt-pool",
      "status": "pooled",
      "pooledAt": 1700000200000,
      "createdAt": 1700000050000
    }
  },
  "untrackedDirGc": {
    "sightings": {},
    "roots": {"/tmp/example/repo": "/tmp/example/.claude-worktrees"},
    "cwds": {"/tmp/example/repo": 1700000100000}
  }
}`
	if err := os.WriteFile(filepath.Join(appDir, "git-worktrees.json"), []byte(wtRaw), 0o600); err != nil {
		t.Fatalf("write git-worktrees.json: %v", err)
	}

	extras, err := ScanClaudeCodeTabExtras(appDir)
	if err != nil {
		t.Fatalf("ScanClaudeCodeTabExtras: %v", err)
	}
	if len(extras.WaitingInput) != 2 {
		t.Fatalf("expected 2 waiting-input items, got %d: %+v", len(extras.WaitingInput), extras.WaitingInput)
	}
	if len(extras.LimitHeld) != 1 {
		t.Fatalf("expected 1 limit-held item, got %d: %+v", len(extras.LimitHeld), extras.LimitHeld)
	}

	var foundA, foundB bool
	for _, it := range extras.WaitingInput {
		switch it.SessionID {
		case "local_aaaa":
			foundA = true
			if it.Kind != "waiting-input" || it.Version != 1 || !it.CleanShutdown || len(it.Entries) != 1 {
				t.Fatalf("unexpected local_aaaa item: %+v", it)
			}
			if it.Entries[0].Prompt != "Continue with migration" || it.Entries[0].CLISessionID != "cli-aaaa" {
				t.Fatalf("unexpected local_aaaa entry: %+v", it.Entries[0])
			}
		case "local_bbbb":
			foundB = true
			if len(it.Entries) != 1 || it.CLISessionID != "cli-bbbb" || it.Entries[0].Prompt != "Allow edit to main.go?" {
				t.Fatalf("unexpected local_bbbb flat marker: %+v", it)
			}
		}
	}
	if !foundA || !foundB {
		t.Fatalf("missing expected waiting-input items: foundA=%v foundB=%v", foundA, foundB)
	}

	lh := extras.LimitHeld[0]
	if lh.SessionID != "local_cccc" || lh.Kind != "limit-held" || len(lh.Entries) != 1 {
		t.Fatalf("unexpected limit-held item: %+v", lh)
	}
	if !lh.Entries[0].LimitHeld || lh.Entries[0].LimitResetsAt != 1700004200000 || lh.Entries[0].Prompt != "Resume after reset" {
		t.Fatalf("unexpected limit-held entry: %+v", lh.Entries[0])
	}

	if extras.WorktreeSchemaVer != 2 || len(extras.Worktrees) != 2 {
		t.Fatalf("unexpected worktrees metadata: version=%d count=%d", extras.WorktreeSchemaVer, len(extras.Worktrees))
	}
	if extras.Worktrees[0].Name != "wt-alpha" || extras.Worktrees[0].LeasedBy != "local_aaaa" || !extras.Worktrees[0].Remote || extras.Worktrees[1].Name != "wt-pool" {
		t.Fatalf("unexpected worktrees list: %+v", extras.Worktrees)
	}
	if len(extras.UntrackedDirRoots) != 1 || len(extras.UntrackedDirCwds) != 1 {
		t.Fatalf("unexpected untracked gc metadata: roots=%v cwds=%v", extras.UntrackedDirRoots, extras.UntrackedDirCwds)
	}

	encoded, _ := json.Marshal(extras)
	if strings.Contains(string(encoded), "DO_NOT_READ") {
		t.Fatalf("extras leaked forbidden config.json content")
	}
}

func TestClaudeDeepLink(t *testing.T) {
	validUUID := "11111111-2222-4333-8444-555555555555"

	got, err := BuildClaudeDeepLink("resume", validUUID, "", "")
	if err != nil {
		t.Fatalf("resume valid: %v", err)
	}
	if got != "claude://resume?session="+validUUID {
		t.Fatalf("resume = %q", got)
	}
	if _, err := BuildClaudeDeepLink("resume", "not-a-uuid", "", ""); err == nil {
		t.Fatalf("expected resume invalid uuid error")
	}

	got, err = BuildClaudeDeepLink("code-needs-input", "local_abc-123", "", "")
	if err != nil {
		t.Fatalf("code-needs-input with session: %v", err)
	}
	if got != "claude://code/needs-input?session=local_abc-123" {
		t.Fatalf("code-needs-input = %q", got)
	}

	got, err = BuildClaudeDeepLink("code-needs-input", "", "", "")
	if err != nil || got != "claude://code/needs-input" {
		t.Fatalf("code-needs-input empty = (%q, %v)", got, err)
	}

	got, err = BuildClaudeDeepLink("code-continue", "last", "", "")
	if err != nil || got != "claude://code/continue?session=last" {
		t.Fatalf("code-continue = (%q, %v)", got, err)
	}
	if _, err := BuildClaudeDeepLink("code-continue", "", "", ""); err == nil {
		t.Fatalf("expected code-continue empty session error")
	}

	got, err = BuildClaudeDeepLink("code-new", "", "/tmp/example/My Repo", "fix bug & run tests + 100%")
	if err != nil {
		t.Fatalf("code-new: %v", err)
	}
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse url %q: %v", got, err)
	}
	if parsed.Scheme != "claude" || parsed.Host != "code" || parsed.Path != "/new" {
		t.Fatalf("unexpected parsed code-new URL: %q", got)
	}
	if parsed.Query().Get("folder") != "/tmp/example/My Repo" || parsed.Query().Get("q") != "fix bug & run tests + 100%" {
		t.Fatalf("query round-trip mismatch: %v", parsed.Query())
	}
	// Ensure spaces use %20 rather than '+' for strict URL scheme handlers.
	if strings.Contains(parsed.RawQuery, "+") {
		t.Fatalf("raw query should use %%20 instead of '+': %q", parsed.RawQuery)
	}

	// Prompt exceeding 14336 chars must be truncated cleanly on valid UTF-8 boundaries.
	longPrompt := strings.Repeat("a", 14334) + "😀😀😀"
	got, err = BuildClaudeDeepLink("cowork-new", "", "/tmp/example/work", longPrompt)
	if err != nil {
		t.Fatalf("cowork-new long prompt: %v", err)
	}
	parsedCowork, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse cowork url: %v", err)
	}
	if parsedCowork.Scheme != "claude" || parsedCowork.Host != "cowork" || parsedCowork.Path != "/new" {
		t.Fatalf("unexpected cowork URL: %q", got)
	}
	qVal := parsedCowork.Query().Get("q")
	if !utf8.ValidString(qVal) {
		t.Fatalf("truncated prompt is invalid UTF-8")
	}
	if utf8.RuneCountInString(qVal) > claudeCoworkMaxPromptChars {
		t.Fatalf("truncated prompt runes = %d > %d", utf8.RuneCountInString(qVal), claudeCoworkMaxPromptChars)
	}
	// 14334 ASCII + one 4-byte emoji (2 UTF-16 code units) = 14336 UTF-16 units; next emoji excluded.
	if qVal != strings.Repeat("a", 14334)+"😀" {
		t.Fatalf("unexpected UTF-16 boundary truncation: len=%d suffix=%q", len(qVal), qVal[len(qVal)-8:])
	}

	if _, err := BuildClaudeDeepLink("unknown-kind", "", "", ""); err == nil {
		t.Fatalf("expected unknown kind error")
	}
	if _, err := BuildClaudeDeepLink("code-continue", "bad\nid", "", ""); err == nil {
		t.Fatalf("expected control char rejection")
	}
}
