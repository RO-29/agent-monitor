package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func encodeTestPath(p string, leadingDash bool) string {
	var b strings.Builder
	for _, r := range filepath.Clean(p) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := b.String()
	if !leadingDash {
		return strings.TrimPrefix(s, "-")
	}
	return s
}

func TestDecodePathFromDashEncoded(t *testing.T) {
	root := t.TempDir()
	// Resolve symlinks on TempDir (e.g. /var -> /private/var on macOS) so exact path checks match.
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}

	cases := []string{
		filepath.Join(root, ".claude", "projects", "-Users-alice", "memory"),
		filepath.Join(root, "Library", "Application Support", "my_app", "v1.2"),
		filepath.Join(root, "a-b-c-d-e-f-g-h", "sub-dir"),
	}
	for _, dir := range cases {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		encClaude := encodeTestPath(dir, true)
		if got := decodePathFromDashEncoded(encClaude, true); got != dir {
			t.Errorf("claude decode %q = %q, want %q", encClaude, got, dir)
		}
		encCursor := encodeTestPath(dir, false)
		if got := decodePathFromDashEncoded(encCursor, false); got != dir {
			t.Errorf("cursor decode %q = %q, want %q", encCursor, got, dir)
		}
	}

	// Symlink to an existing directory must decode cleanly too.
	target := filepath.Join(root, "real-target")
	link := filepath.Join(root, "sym-link")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	encLink := encodeTestPath(link, true)
	if got := decodePathFromDashEncoded(encLink, true); got != link {
		t.Errorf("symlink decode %q = %q, want %q", encLink, got, link)
	}

	// Deleted leaf with "--" in encoded suffix must never produce "//".
	missing := filepath.Join(root, ".claude", "projects", "-Users-gone", "deleted-leaf")
	encMissing := encodeTestPath(missing, true)
	gotMissing := decodePathFromDashEncoded(encMissing, true)
	if strings.Contains(gotMissing, "//") {
		t.Errorf("deleted decode %q produced double slash: %q", encMissing, gotMissing)
	}
	if !strings.HasPrefix(gotMissing, filepath.Join(root, ".claude", "projects")) {
		t.Errorf("deleted decode %q lost existing prefix: %q", encMissing, gotMissing)
	}

	// Trailing dash on a deleted dir (e.g. "repo-") must not falsely match existing "repo".
	existingRepo := filepath.Join(root, "repo")
	if err := os.MkdirAll(existingRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	encTrailing := encodeTestPath(existingRepo, true) + "-"
	if got := decodePathFromDashEncoded(encTrailing, true); got == existingRepo {
		t.Errorf("trailing-dash decode %q falsely matched existing dir %q", encTrailing, existingRepo)
	}

	// Unmatched all-dash suffix must not collapse back onto an existing parent directory.
	if got := fallbackDashRemainder(existingRepo, "---"); got == existingRepo {
		t.Errorf("fallbackDashRemainder collapsed all-dash suffix onto %q", existingRepo)
	}
}

func TestClaudeTranscriptCwdSeedTailAndPersistRepair(t *testing.T) {
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	realCwd := filepath.Join(root, ".claude", "projects", "-Users-bob", "memory")
	if err := os.MkdirAll(realCwd, 0o755); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(root, "projects", encodeTestPath(realCwd, true))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(projDir, "sess-cwd-1.jsonl")
	// Place the sidechain record LAST so we prove it never overwrites the main session cwd.
	lines := strings.Join([]string{
		`{"type":"summary","summary":"title"}`,
		`{"type":"user","cwd":` + mustJSONString(t, realCwd) + `,"timestamp":"2026-12-19T10:00:00Z","message":{"role":"user","content":"Check token"}}`,
		`{"type":"assistant","cwd":` + mustJSONString(t, realCwd) + `,"timestamp":"2026-12-19T10:02:00Z","message":{"role":"assistant","content":[{"type":"text","text":"Done"}]}}`,
		`{"type":"user","isSidechain":true,"cwd":"/tmp/sidechain-ignored","timestamp":"2026-12-19T10:03:00Z","message":{"role":"user","content":"sub"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := claudeTranscriptCwd(transcript); got != realCwd {
		t.Fatalf("claudeTranscriptCwd = %q, want %q", got, realCwd)
	}

	// Large transcript with >2 MiB of initial metadata before cwd must still recover latest cwd via tail scan.
	bigTranscript := filepath.Join(projDir, "sess-big.jsonl")
	bigPad := strings.Repeat(`{"type":"summary","summary":"`+strings.Repeat("x", 1000)+`"}`+"\n", 2300)
	bigLines := bigPad +
		`{"type":"user","cwd":` + mustJSONString(t, realCwd) + `,"message":{"role":"user","content":"late"}}` + "\n" +
		`{"type":"user","isSidechain":true,"cwd":"/tmp/sidechain-tail","message":{"role":"user","content":"side"}}` + "\n"
	if err := os.WriteFile(bigTranscript, []byte(bigLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := claudeTranscriptCwd(bigTranscript); got != realCwd {
		t.Fatalf("large claudeTranscriptCwd = %q, want %q", got, realCwd)
	}

	// Seed prefers JSONL cwd over a stale/wrong fallback cwd.
	s := NewStore()
	badCwd := filepath.Join(root, "nonexistent") + "//broken"
	gotCwd := seedClaudeFromTranscript(s, transcript, "sess-cwd-1", badCwd, StateIdle, time.Now().UnixMilli())
	if gotCwd != realCwd {
		t.Fatalf("seedClaudeFromTranscript returned %q, want %q", gotCwd, realCwd)
	}
	if sess := s.Get("claude:sess-cwd-1"); sess == nil || sess.Cwd != realCwd {
		t.Fatalf("seeded session cwd = %+v, want %q", sess, realCwd)
	}

	// SessionDB.LoadAll repairs a persisted Claude session with broken "//" cwd from its transcript.
	t.Setenv("AGENT_MONITOR_HOME", filepath.Join(root, "state"))
	p, err := OpenSessionDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if _, err := p.Save([]*Session{{
		ID:             "claude:sess-cwd-1",
		Tool:           ToolClaude,
		SessionID:      "sess-cwd-1",
		Cwd:            badCwd,
		TranscriptPath: transcript,
		State:          StateCompleted,
		StartedAt:      1000,
		LastActivityAt: 2000,
	}}); err != nil {
		t.Fatal(err)
	}
	loaded, err := p.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Cwd != realCwd {
		t.Fatalf("SessionDB.LoadAll repaired cwd = %+v, want %q", loaded, realCwd)
	}

	// repairClaudeCwd recovers a deleted hyphenated dir from JSONL when stored cwd is broken.
	deletedCwd := filepath.Join(root, "deleted-hyphen-dir")
	t2 := filepath.Join(projDir, "sess-cwd-2.jsonl")
	if err := os.WriteFile(t2, []byte(`{"type":"user","cwd":`+mustJSONString(t, deletedCwd)+`}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := repairClaudeCwd(filepath.Join(root, "deleted", "hyphen", "dir"), t2); got != deletedCwd {
		t.Fatalf("repairClaudeCwd deleted hyphen dir = %q, want %q", got, deletedCwd)
	}

	// ensureClaudeTail must not clobber a valid stored cwd with a missing fallback, and must adopt live JSONL cwd.
	tailPath := filepath.Join(projDir, "sess-tail-1.jsonl")
	if err := os.WriteFile(tailPath, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	s.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "sess-tail-1", Cwd: realCwd, HasCwd: true, State: StateIdle, HasState: true})
	ensureClaudeTail(s, tailPath, "sess-tail-1", badCwd)
	t.Cleanup(func() {
		claudeTailMu.Lock()
		if c := claudeTails["sess-tail-1"]; c != nil {
			c()
			delete(claudeTails, "sess-tail-1")
		}
		claudeTailMu.Unlock()
	})
	f, err := os.OpenFile(tailPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}` + "\n")
	_ = f.Sync()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := s.Get("claude:sess-tail-1"); got != nil && got.LastMessage == "hi" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := s.Get("claude:sess-tail-1"); got == nil || got.LastMessage != "hi" || got.Cwd != realCwd {
		_ = f.Close()
		t.Fatalf("tail failed or clobbered valid cwd: %+v, want msg=hi cwd=%q", got, realCwd)
	}
	// Live sidechain record must not overwrite the main session's cwd.
	sideDir := filepath.Join(root, "sidechain-dir")
	if err := os.MkdirAll(sideDir, 0o755); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","isSidechain":true,"cwd":` + mustJSONString(t, sideDir) + `,"message":{"role":"assistant","content":[{"type":"text","text":"side-msg"}]}}` + "\n")
	_ = f.Sync()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := s.Get("claude:sess-tail-1"); got != nil && got.LastMessage == "side-msg" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := s.Get("claude:sess-tail-1"); got == nil || got.LastMessage != "side-msg" || got.Cwd != realCwd {
		_ = f.Close()
		t.Fatalf("live sidechain overwrote main cwd: %+v, want %q", got, realCwd)
	}
	movedDir := filepath.Join(root, "moved-dir")
	if err := os.MkdirAll(movedDir, 0o755); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"user","cwd":` + mustJSONString(t, movedDir) + `,"message":{"role":"user","content":"next"}}` + "\n")
	_ = f.Sync()
	_ = f.Close()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := s.Get("claude:sess-tail-1"); got != nil && got.Cwd == movedDir {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := s.Get("claude:sess-tail-1"); got == nil || got.Cwd != movedDir {
		t.Fatalf("tail did not adopt live JSONL cwd: %+v, want %q", got, movedDir)
	}
}

func TestOrchContinueCwdValidationOverrideAndRepair(t *testing.T) {
	e := newOrchEnv(t)
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	fallbackDir := filepath.Join(root, "replacement")
	if err := os.MkdirAll(fallbackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(root, "sym-replacement")
	if err := os.Symlink(fallbackDir, symDir); err != nil {
		t.Fatal(err)
	}
	brokenSym := filepath.Join(root, "broken-sym")
	if err := os.Symlink(filepath.Join(root, "no-such-target"), brokenSym); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(root, "file.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(root, "gone-dir")

	// Prepare a Claude transcript whose real cwd exists while watched Cwd has stale "//".
	repairedDir := filepath.Join(root, ".claude", "projects", "-Users-test", "memory")
	if err := os.MkdirAll(repairedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeTranscript := filepath.Join(root, "repaired.jsonl")
	if err := os.WriteFile(claudeTranscript, []byte(
		`{"type":"user","cwd":`+mustJSONString(t, repairedDir)+`,"message":{"role":"user","content":"Rotate token"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	e.m.watched = func(id string) (*orchWatched, error) {
		switch id {
		case "claude:missing":
			return &orchWatched{Agent: "claude", NativeID: "missing", SessionID: id, Cwd: missingDir, Title: "Deleted dir work"}, nil
		case "claude:repaired":
			return &orchWatched{Agent: "claude", NativeID: "repaired", SessionID: id, Cwd: root + "//broken", Transcript: claudeTranscript, Title: "Repaired work"}, nil
		case "codex:same-dir":
			return &orchWatched{Agent: "codex", NativeID: "same-dir", SessionID: id, Cwd: fallbackDir, Title: "Same dir work"}, nil
		}
		return nil, errOrchNotFound
	}
	e.m.command = func(th *OThread, extra []string) *exec.Cmd { return exec.Command("/nonexistent-test-agent-bin") }

	mux := http.NewServeMux()
	e.m.routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. Missing source cwd without override returns 400 naming the missing path.
	code, out := postJSON(t, srv.URL+"/api/orch/continue", `{"sessionId":"claude:missing","targetAgent":"codex","followUp":"Review"}`)
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), missingDir) {
		t.Fatalf("missing cwd error: code=%d out=%v want path %q", code, out, missingDir)
	}

	// 2. Invalid overrides: relative path, non-existent path, regular file, broken symlink.
	badOverrides := []struct {
		cwd  string
		want string
	}{
		{"relative/path", "absolute"},
		{missingDir, missingDir},
		{regularFile, regularFile},
		{brokenSym, brokenSym},
	}
	for _, tc := range badOverrides {
		body := `{"sessionId":"claude:missing","targetAgent":"codex","cwd":` + mustJSONString(t, tc.cwd) + `}`
		code, out := postJSON(t, srv.URL+"/api/orch/continue", body)
		if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), tc.want) {
			t.Fatalf("override %q: code=%d out=%v want %q", tc.cwd, code, out, tc.want)
		}
	}

	// 3. Valid cwd override for cross-agent continue succeeds and records original directory in handoff prompt.
	code, out = postJSON(t, srv.URL+"/api/orch/continue",
		`{"sessionId":"claude:missing","targetAgent":"codex","cwd":`+mustJSONString(t, fallbackDir)+`,"followUp":"Continue here"}`)
	if code != http.StatusCreated {
		t.Fatalf("override continue: code=%d out=%v", code, out)
	}
	e.waitRunEnd()
	newID := field(out, "thread", "id")
	th := e.thread(newID)
	if th.Cwd != fallbackDir {
		t.Fatalf("thread cwd = %q, want %q", th.Cwd, fallbackDir)
	}
	runs := e.runs(newID)
	if len(runs) != 1 || !strings.Contains(runs[0].Prompt, "Original session directory: "+missingDir) || !strings.Contains(runs[0].Prompt, "Working directory: "+fallbackDir) {
		t.Fatalf("handoff prompt missing original/new dirs: %+v", runs)
	}

	// 4. Same-agent continue with a different cwd override uses handoff instead of native --resume.
	code, out = postJSON(t, srv.URL+"/api/orch/continue",
		`{"sessionId":"claude:missing","targetAgent":"claude","cwd":`+mustJSONString(t, symDir)+`,"followUp":"Keep going"}`)
	if code != http.StatusCreated {
		t.Fatalf("same-agent override continue: code=%d out=%v", code, out)
	}
	e.waitRunEnd()
	sameAgentID := field(out, "thread", "id")
	sameTh := e.thread(sameAgentID)
	if sameTh.NativeID == "missing" {
		t.Fatalf("same-agent cwd override must not native-resume source id, got nativeId=%q", sameTh.NativeID)
	}
	sameRuns := e.runs(sameAgentID)
	if len(sameRuns) != 1 || !strings.Contains(sameRuns[0].Prompt, "Original session directory: "+missingDir) {
		t.Fatalf("same-agent cwd override must send handoff prompt, got runs=%+v", sameRuns)
	}
	if sameTh.Cwd != symDir {
		t.Fatalf("symlink override cwd = %q, want %q", sameTh.Cwd, symDir)
	}

	// 5. Same-agent continue with symlink alias to the same directory preserves native resume.
	code, out = postJSON(t, srv.URL+"/api/orch/continue",
		`{"sessionId":"codex:same-dir","targetAgent":"codex","cwd":`+mustJSONString(t, symDir)+`}`)
	if code != http.StatusCreated || field(out, "thread", "nativeId") != "same-dir" {
		t.Fatalf("symlink-equal same-dir should native-resume: code=%d out=%v", code, out)
	}

	// 6. Watched Claude session with stale "//" cwd auto-repairs from transcript on continue.
	code, out = postJSON(t, srv.URL+"/api/orch/continue", `{"sessionId":"claude:repaired","targetAgent":"codex","followUp":"Review"}`)
	if code != http.StatusCreated {
		t.Fatalf("repaired claude continue: code=%d out=%v", code, out)
	}
	e.waitRunEnd()
	repTh := e.thread(field(out, "thread", "id"))
	if repTh.Cwd != repairedDir {
		t.Fatalf("repaired thread cwd = %q, want %q", repTh.Cwd, repairedDir)
	}

	// 7. Tilde override ("~") expands to HOME and succeeds.
	t.Setenv("HOME", fallbackDir)
	code, out = postJSON(t, srv.URL+"/api/orch/continue", `{"sessionId":"claude:missing","targetAgent":"codex","cwd":"~","followUp":"Home"}`)
	if code != http.StatusCreated {
		t.Fatalf("tilde continue: code=%d out=%v", code, out)
	}
	e.waitRunEnd()
	if tildeTh := e.thread(field(out, "thread", "id")); tildeTh.Cwd != fallbackDir {
		t.Fatalf("tilde thread cwd = %q, want %q", tildeTh.Cwd, fallbackDir)
	}

	// 8. Symlink-parent traversal (/work/link/..) resolves to OS target (/other), not lexical /work.
	workDir := filepath.Join(root, "work")
	otherDir := filepath.Join(root, "other")
	otherProj := filepath.Join(otherDir, "project")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherProj, 0o755); err != nil {
		t.Fatal(err)
	}
	workLink := filepath.Join(workDir, "link")
	if err := os.Symlink(otherProj, workLink); err != nil {
		t.Fatal(err)
	}
	gotTrav, err := validateExistingDir(workLink + "/..")
	if err != nil || !sameDir(gotTrav, otherDir) || sameDir(gotTrav, workDir) {
		t.Fatalf("validateExistingDir(%q) = %q (err=%v), want %q (not %q)", workLink+"/..", gotTrav, err, otherDir, workDir)
	}
}

func TestCapabilitiesCwdAndFallback(t *testing.T) {
	prevStore := store
	store = NewStore()
	t.Cleanup(func() { store = prevStore })

	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	existing := filepath.Join(root, "repo")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	deleted := filepath.Join(existing, "removed-wt", "nested")

	// Existing dir.
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "ok-1", Cwd: existing, HasCwd: true, State: StateCompleted, HasState: true})
	capOK, ok := watchedCapabilities("codex:ok-1")
	if !ok || capOK.Cwd != existing || capOK.CwdExists == nil || !*capOK.CwdExists || capOK.CwdFallback != "" {
		t.Fatalf("existing cwd cap = %+v (ok=%v)", capOK, ok)
	}

	// Deleted dir reports cwdExists=false and nearest existing ancestor.
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "gone-1", Cwd: deleted, HasCwd: true, State: StateCompleted, HasState: true})
	capGone, ok := watchedCapabilities("codex:gone-1")
	if !ok || capGone.Cwd != deleted || capGone.CwdExists == nil || *capGone.CwdExists || capGone.CwdFallback != existing {
		t.Fatalf("deleted cwd cap = %+v (ok=%v), want fallback %q", capGone, ok, existing)
	}

	// Claude session with broken "//" cwd gets repaired from its transcript.
	claudeDir := filepath.Join(root, ".claude", "projects", "-Users-cap", "memory")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tr := filepath.Join(root, "cap-claude.jsonl")
	if err := os.WriteFile(tr, []byte(`{"type":"user","cwd":`+mustJSONString(t, claudeDir)+`}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{
		Tool: ToolClaude, SessionID: "cap-1",
		Cwd: root + "//claude//broken", HasCwd: true,
		TranscriptPath: tr, HasTranscript: true,
		State: StateCompleted, HasState: true,
	})
	capRep, ok := watchedCapabilities("claude:cap-1")
	if !ok || capRep.Cwd != claudeDir || capRep.CwdExists == nil || !*capRep.CwdExists {
		t.Fatalf("repaired claude cap = %+v (ok=%v), want %q", capRep, ok, claudeDir)
	}

	// Driven thread with a removed worktree prefers Worktree.Origin even if the old path was recreated.
	origin := filepath.Join(root, "origin-repo")
	reusedWT := filepath.Join(root, "wt-reused")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(reusedWT, 0o755); err != nil {
		t.Fatal(err)
	}
	e := newOrchEnv(t)
	drivenCap := drivenCapabilities(e.m, &OThread{
		ID: "ot_wt", Agent: "codex", Status: "idle",
		Cwd:      reusedWT,
		Worktree: &OWorktree{Path: reusedWT, Removed: true, Origin: origin},
	})
	if drivenCap.CwdExists == nil || *drivenCap.CwdExists || drivenCap.CwdFallback != origin {
		t.Fatalf("driven removed worktree cap = %+v, want cwdExists=false fallback=%q", drivenCap, origin)
	}

	// Multi-session watched thread resolves capabilities from its latest session, matching lookupWatched.
	dirA := filepath.Join(root, "thread-a")
	dirB := filepath.Join(root, "thread-b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "multi-1", Cwd: dirA, HasCwd: true, State: StateCompleted, HasState: true, StartedAtOverride: 1000, LastActivityAtOverride: 2000})
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: "multi-2", Cwd: dirB, HasCwd: true, State: StateCompleted, HasState: true, StartedAtOverride: 3000, LastActivityAtOverride: 4000})
	codexLinks.mu.Lock()
	codexLinks.parentOf["multi-2"] = "multi-1"
	codexLinks.mu.Unlock()
	t.Cleanup(func() {
		codexLinks.mu.Lock()
		delete(codexLinks.parentOf, "multi-2")
		codexLinks.mu.Unlock()
	})
	capMulti, ok := watchedCapabilities("codex:multi-1")
	if !ok || capMulti.Cwd != dirB {
		t.Fatalf("multi-session capabilities cwd = %q (ok=%v), want latest session cwd %q", capMulti.Cwd, ok, dirB)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
