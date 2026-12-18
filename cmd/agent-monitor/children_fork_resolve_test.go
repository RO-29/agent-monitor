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

func TestSubagentForkTranscriptAndLiveIncremental(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "sess-fork-parent.jsonl")
	subDir := filepath.Join(dir, "sess-fork-parent", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentPath, []byte(`{"type":"user","timestamp":"2026-12-18T15:00:00Z","message":{"role":"user","content":"audit portal routes"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	subPath := filepath.Join(subDir, "agent-afork001.jsonl")
	lines := []string{
		`{"type":"fork-context-ref","agentId":"afork001","parentSessionId":"sess-fork-parent","parentLastUuid":"u-1","contextLength":42}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:49Z","message":{"id":"msg_parent","role":"assistant","model":"claude-test","usage":{"input_tokens":99999,"output_tokens":500},"content":[{"type":"text","text":"Launching fork now."},{"type":"tool_use","id":"toolu_launch_1","name":"Agent","input":{"description":"Portal routes missing days","subagent_type":"fork","prompt":"Check missing portal days"}}]}}`,
		`{"type":"user","isSidechain": true,"timestamp":"2026-12-18T15:00:51Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_launch_1","content":[{"type":"text","text":"Fork started"}]},{"type":"text","text":"<fork-boilerplate>\nYou are a worker fork.\n</fork-boilerplate>\n\nYour directive: Check missing portal days in ClickHouse"}]}}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:55Z","message":{"id":"msg_fork_1","role":"assistant","model":"claude-test","usage":{"input_tokens":500,"output_tokens":120},"content":[{"type":"thinking","thinking":"Inspecting slice 1."},{"type":"text","text":"Running slice 1 query."},{"type":"tool_use","id":"toolu_bash_1","name":"Bash","input":{"command":"echo slice-1"}}]}}`,
		`{"type":"user","isSidechain":true,"timestamp":"2026-12-18T15:00:56Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bash_1","content":"slice-1 ok"}]}}`,
	}
	if err := os.WriteFile(subPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ref := watchedRef{ID: "claude:sess-fork-parent", Tool: ToolClaude, RawID: "sess-fork-parent", Path: parentPath, Cwd: dir, Resolved: true}
	got, err := subagentItems(ref, "afork001", -1)
	if err != nil {
		t.Fatalf("subagentItems: %v", err)
	}
	if len(got.Runs) != 1 || got.Runs[0].Status != "running" {
		t.Fatalf("expected 1 running run, got %+v", got.Runs)
	}
	var sawUser, sawThinking, sawAsst, sawCmd bool
	for _, it := range got.Items {
		if strings.Contains(it.Text, "Launching fork now.") || strings.Contains(it.Command, "Agent") {
			t.Fatalf("parent launch line leaked into fork items: %+v", it)
		}
		switch it.Kind {
		case "user":
			sawUser = true
			if it.Text != "Check missing portal days in ClickHouse" {
				t.Fatalf("unexpected cleaned fork directive: %q", it.Text)
			}
		case "reasoning":
			sawThinking = true
		case "agent":
			if strings.Contains(it.Text, "Running slice 1 query.") {
				sawAsst = true
			}
		case "command":
			if it.Command == "echo slice-1" && it.Status == "completed" {
				sawCmd = true
			}
		}
	}
	if !sawUser || !sawThinking || !sawAsst || !sawCmd {
		t.Fatalf("missing expected fork items: user=%v thinking=%v asst=%v cmd=%v items=%d", sawUser, sawThinking, sawAsst, sawCmd, len(got.Items))
	}

	// Verify subagentStatsFor excludes parent launch tokens and launch tool_use.
	st := subagentStatsFor(subPath)
	if st == nil {
		t.Fatal("subagentStatsFor returned nil")
	}
	if st.tok.Input != 500 || st.tok.Output != 120 {
		t.Fatalf("unexpected fork tokens (parent launch leaked?): %+v", st.tok)
	}
	if _, hasLaunch := st.calls["toolu_launch_1"]; hasLaunch {
		t.Fatalf("parent launch tool_use recorded as nested call: %+v", st.calls)
	}

	// Append a new message and verify incremental cursor polling returns only the new item.
	f, err := os.OpenFile(subPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:01:10Z","message":{"id":"msg_fork_2","role":"assistant","model":"claude-test","usage":{"input_tokens":600,"output_tokens":40},"content":[{"type":"text","text":"Slice 1 complete, checking slice 2."}]}}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Bump mtime slightly so size/mtime check always sees the append.
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(subPath, future, future)

	inc, err := subagentItems(ref, "afork001", got.Cursor)
	if err != nil {
		t.Fatalf("incremental subagentItems: %v", err)
	}
	if inc.Reset {
		t.Fatalf("expected incremental response without reset")
	}
	if len(inc.Items) != 1 || !strings.Contains(inc.Items[0].Text, "Slice 1 complete") {
		t.Fatalf("unexpected incremental items: %+v", inc.Items)
	}

	// Writing finished=true to .meta.json immediately transitions the running run to completed.
	metaPath := filepath.Join(subDir, "agent-afork001.meta.json")
	if err := os.WriteFile(metaPath, []byte(`{"agentType":"fork","description":"Portal routes missing days","toolUseId":"toolu_launch_1","finished":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	done, err := subagentItems(ref, "afork001", inc.Cursor)
	if err != nil {
		t.Fatalf("finished subagentItems: %v", err)
	}
	if len(done.Runs) != 1 || done.Runs[0].Status != "completed" {
		t.Fatalf("expected completed run after meta finished=true, got %+v", done.Runs)
	}
}

func TestSubagentForkFallbackWithoutUserLine(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "sess-nouser.jsonl")
	subDir := filepath.Join(dir, "sess-nouser", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(subDir, "agent-afork002.jsonl")
	lines := []string{
		`{"type":"fork-context-ref","agentId":"afork002","parentSessionId":"sess-nouser"}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:49Z","message":{"id":"msg_p","role":"assistant","content":[{"type":"tool_use","id":"toolu_l2","name":"Agent","input":{"prompt":"Fallback task prompt"}}]}}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:52Z","message":{"id":"msg_f","role":"assistant","content":[{"type":"text","text":"Working without boot user line."}]}}`,
	}
	if err := os.WriteFile(subPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := watchedRef{ID: "claude:sess-nouser", Tool: ToolClaude, RawID: "sess-nouser", Path: parentPath, Cwd: dir, Resolved: true}
	got, err := subagentItems(ref, "afork002", -1)
	if err != nil {
		t.Fatalf("subagentItems: %v", err)
	}
	seenIDs := map[string]bool{}
	sawAsst := false
	for _, it := range got.Items {
		if seenIDs[it.ID] {
			t.Fatalf("duplicate item id %q", it.ID)
		}
		seenIDs[it.ID] = true
		if it.Kind == "agent" && strings.Contains(it.Text, "Working without boot user line.") {
			sawAsst = true
		}
	}
	if !sawAsst {
		t.Fatalf("expected fallback assistant item, got %+v", got.Items)
	}
}

func TestThreadPushChildrenStamp(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "sess-push.jsonl")
	subDir := filepath.Join(dir, "sess-push", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentPath, []byte(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(subDir, "agent-apush1.jsonl")
	if err := os.WriteFile(subPath, []byte(`{"type":"fork-context-ref"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s1 := claudeSubagentsStampWithTTL(parentPath, 0)
	if s1 == "" {
		t.Fatal("expected non-empty children stamp")
	}
	if err := os.WriteFile(subPath, []byte(`{"type":"fork-context-ref"}`+"\n"+`{"type":"user"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s2 := claudeSubagentsStampWithTTL(parentPath, 0)
	if s2 == "" || s2 == s1 {
		t.Fatalf("expected children stamp to change after subagent write: %q -> %q", s1, s2)
	}
}

func TestSubagentForkMixedToolsAndNonForkToolResult(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "sess-mixed.jsonl")
	subDir := filepath.Join(dir, "sess-mixed", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Mixed parent launch (Read + Agent) must still be skipped, and child Agent call kept in stats.
	subPath := filepath.Join(subDir, "agent-amixed1.jsonl")
	lines := []string{
		`{"type":"fork-context-ref","agentId":"amixed1","parentSessionId":"sess-mixed"}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:49Z","message":{"id":"msg_p","role":"assistant","usage":{"input_tokens":88888,"output_tokens":444},"content":[{"type":"tool_use","id":"toolu_read","name":"Read","input":{"file_path":"/tmp/x"}},{"type":"tool_use","id":"toolu_launch_m","name":"Agent","input":{"subagent_type":"fork","prompt":"Audit mixed launch"}}]}}`,
		`{"type":"user","isSidechain":  true,"timestamp":"2026-12-18T15:00:51Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_launch_m","content":"ok"},{"type":"text","text":"<fork-boilerplate>worker</fork-boilerplate>\n\nYour directive: Audit mixed launch"}]}}`,
		`{"type":"assistant","isSidechain":true,"timestamp":"2026-12-18T15:00:55Z","message":{"id":"msg_c","role":"assistant","usage":{"input_tokens":300,"output_tokens":50},"content":[{"type":"tool_use","id":"toolu_nested","name":"Agent","input":{"prompt":"Nested child"}}]}}`,
	}
	if err := os.WriteFile(subPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := watchedRef{ID: "claude:sess-mixed", Tool: ToolClaude, RawID: "sess-mixed", Path: parentPath, Cwd: dir, Resolved: true}
	got, err := subagentItems(ref, "amixed1", -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range got.Items {
		if it.Command == "Read" || strings.Contains(it.Text, "/tmp/x") {
			t.Fatalf("mixed parent launch leaked into fork items: %+v", it)
		}
	}
	st := subagentStatsFor(subPath)
	if st == nil || st.tok.Input != 300 || st.calls["toolu_launch_m"] != nil || st.calls["toolu_nested"] == nil {
		t.Fatalf("unexpected mixed fork stats: %+v", st)
	}

	// Non-fork subagent starting with an ordinary tool_result must not fabricate a "Fork" turn.
	ordPath := filepath.Join(subDir, "agent-aord1.jsonl")
	ordLines := []string{
		`{"type":"user","isSidechain":true,"timestamp":"2026-12-18T15:00:51Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_x","content":"plain output"}]}}`,
	}
	if err := os.WriteFile(ordPath, []byte(strings.Join(ordLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ord, err := subagentItems(ref, "aord1", -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ord.Items) != 0 {
		t.Fatalf("expected no fabricated Fork turn for ordinary tool_result, got %+v", ord.Items)
	}
}

func TestSessionResolveEndpointAndCursorFallback(t *testing.T) {
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() {
		store = prevStore
		searchCache.mu.Lock()
		searchCache.threadOf = nil
		searchCache.mu.Unlock()
	})

	uuidBoth := "3ee13698-a4c5-42bb-b4b1-4accd7bf5057"
	st.Upsert(UpsertInput{SessionID: uuidBoth, Tool: ToolCursor, Title: "Node Accessibility App Check", HasTitle: true, Cwd: "/tmp/proj"})
	st.Upsert(UpsertInput{SessionID: uuidBoth, Tool: ToolClaude, Title: "Claude Same UUID", HasTitle: true, Cwd: "/tmp/proj"})

	// Raw UUID with ?prefer=cursor picks cursor:<uuid> even when claude:<uuid> also exists.
	req := httptest.NewRequest(http.MethodGet, "/api/session/"+strings.ToUpper(uuidBoth)+"/resolve?prefer=cursor", nil)
	rec := httptest.NewRecorder()
	if !watchedSessionRoute(rec, req, strings.ToUpper(uuidBoth)+"/resolve") {
		t.Fatal("watchedSessionRoute did not match /resolve")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		ThreadID string `json:"threadId"`
		Agent    string `json:"agent"`
		Title    string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Resolved || body.ID != "cursor:"+uuidBoth || body.Agent != "cursor" || body.Title != "Node Accessibility App Check" {
		t.Fatalf("unexpected resolve response: %+v", body)
	}

	// Disk fallback for decayed Cursor subagent transcript under HOME/.cursor/projects/.../subagents/<uuid>.jsonl.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("CURSOR_AGENT_HOST_DIR", filepath.Join(fakeHome, "host-daemon"))
	decayedUUID := "11112222-3333-4444-5555-666677778888"
	subJSONL := filepath.Join(fakeHome, ".cursor", "projects", "p1", "agent-transcripts", "parent-id", "subagents", decayedUUID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(subJSONL), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subJSONL, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/session/"+decayedUUID+"/resolve?prefer=cursor", nil)
	rec2 := httptest.NewRecorder()
	watchedSessionRoute(rec2, req2, decayedUUID+"/resolve")
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for decayed cursor subagent, got %d: %s", rec2.Code, rec2.Body.String())
	}
	body = struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		ThreadID string `json:"threadId"`
		Agent    string `json:"agent"`
		Title    string `json:"title"`
	}{}
	if err := json.Unmarshal(rec2.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Resolved || body.ID != "cursor:"+decayedUUID || body.Agent != "cursor" {
		t.Fatalf("unexpected decayed cursor resolve response: %+v", body)
	}

	// Explicit cursor:<uuid> resolves to disk-only cursor even when claude:<uuid> exists in store.
	competeUUID := "22223333-4444-5555-6666-777788889999"
	st.Upsert(UpsertInput{SessionID: competeUUID, Tool: ToolClaude, Title: "Competing Claude", Cwd: "/tmp/proj"})
	competeJSONL := filepath.Join(fakeHome, ".cursor", "projects", "p1", "agent-transcripts", "parent-id", "subagents", competeUUID+".jsonl")
	if err := os.WriteFile(competeJSONL, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reqComp := httptest.NewRequest(http.MethodGet, "/api/session/cursor:"+competeUUID+"/resolve", nil)
	recComp := httptest.NewRecorder()
	watchedSessionRoute(recComp, reqComp, "cursor:"+competeUUID+"/resolve")
	if recComp.Code != http.StatusOK {
		t.Fatalf("expected 200 for explicit cursor:<uuid>, got %d: %s", recComp.Code, recComp.Body.String())
	}
	var compBody struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		Agent    string `json:"agent"`
	}
	if err := json.Unmarshal(recComp.Body.Bytes(), &compBody); err != nil {
		t.Fatal(err)
	}
	if !compBody.Resolved || compBody.ID != "cursor:"+competeUUID || compBody.Agent != "cursor" {
		t.Fatalf("explicit cursor:<uuid> resolved to wrong tool: %+v", compBody)
	}

	// Symlink escaping .cursor/projects must be rejected by cursorSubagentJSONL.
	outside := filepath.Join(t.TempDir(), "escape.jsonl")
	_ = os.WriteFile(outside, []byte("{}\n"), 0o644)
	symUUID := "99998888-7777-6666-5555-444433332222"
	symPath := filepath.Join(fakeHome, ".cursor", "projects", "p1", "agent-transcripts", "parent-id", "subagents", symUUID+".jsonl")
	if err := os.Symlink(outside, symPath); err == nil {
		if got := cursorSubagentJSONL(symUUID); got != "" {
			t.Fatalf("symlink outside .cursor/projects was accepted: %q", got)
		}
	}

	// Unknown ID returns 404.
	req3 := httptest.NewRequest(http.MethodGet, "/api/session/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/resolve", nil)
	rec3 := httptest.NewRecorder()
	watchedSessionRoute(rec3, req3, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee/resolve")
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown session, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestGrokHostProjectsAndResolveMetadata(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	hostRoot := filepath.Join(fakeHome, ".grok", "agent-host-daemon")
	t.Setenv("CURSOR_AGENT_HOST_DIR", hostRoot)

	oldStore := store
	store = NewStore()
	t.Cleanup(func() { store = oldStore })

	// 1. Subagent JSONL under ~/.grok/agent-host-daemon/projects resolves and extracts prompt title.
	subUUID := "66778899-1122-3344-5566-778899aabbcc"
	subDir := filepath.Join(hostRoot, "projects", "Users-test-proj", "agent-transcripts", "parent-uuid", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(subDir, subUUID+".jsonl")
	jsonl := `{"role":"user","message":{"content":[{"type":"text","text":"Inspect Mac Desk WKWebView open handler"}]}}` + "\n" +
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Found shared configuration bug."}]}}` + "\n"
	if err := os.WriteFile(subPath, []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/session/"+subUUID+"/resolve?prefer=cursor", nil)
	rec := httptest.NewRecorder()
	watchedSessionRoute(rec, req, subUUID+"/resolve")
	if rec.Code != http.StatusOK {
		t.Fatalf("grok projects subagent resolve status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		Agent    string `json:"agent"`
		Title    string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode resolve body: %v", err)
	}
	if !body.Resolved || body.ID != "cursor:"+subUUID || body.Agent != "cursor" {
		t.Fatalf("unexpected grok subagent resolve body: %+v", body)
	}
	if !strings.Contains(body.Title, "Inspect Mac Desk") {
		t.Fatalf("expected prompt-derived title, got %q", body.Title)
	}

	// Explicit grok:<uuid> and cursor-agent:<uuid> prefixes must also resolve.
	for _, pref := range []string{"grok:", "cursor-agent:"} {
		reqP := httptest.NewRequest(http.MethodGet, "/api/session/"+pref+subUUID+"/resolve", nil)
		recP := httptest.NewRecorder()
		watchedSessionRoute(recP, reqP, pref+subUUID+"/resolve")
		if recP.Code != http.StatusOK {
			t.Fatalf("%s resolve status = %d, want 200: %s", pref, recP.Code, recP.Body.String())
		}
	}

	// 2. Symlink escaping hostRoot/projects must be rejected.
	outside := filepath.Join(t.TempDir(), "escape.jsonl")
	_ = os.WriteFile(outside, []byte("{}\n"), 0o644)
	symUUID := "11223344-5566-7788-99aa-bbccddeeff00"
	symPath := filepath.Join(subDir, symUUID+".jsonl")
	if err := os.Symlink(outside, symPath); err == nil {
		if got := cursorSubagentJSONL(symUUID); got != "" {
			t.Fatalf("symlink outside host projects root was accepted: %q", got)
		}
	}

	// 3. Decayed Grok Build session.sqlite with meta.json missing title resolves cwd + prompt title.
	hostUUID := "167c0a61-6c7d-4f95-899b-f76882640070"
	sdir := filepath.Join(hostRoot, "sessions", hostUUID)
	uHex := strings.Repeat("22", 32)
	createTestCursorHostSessionDB(t, sdir, hostUUID, map[string]string{
		uHex: `{"role":"user","content":"Verify subagent click in Mac Desk"}`,
	}, []string{uHex})
	metaJSON := `{"workspacePaths":["/Users/rohit/agent-monitor"],"isSubagent":true}`
	if err := os.WriteFile(filepath.Join(sdir, "meta.json"), []byte(metaJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/session/"+hostUUID+"/resolve?prefer=cursor", nil)
	rec2 := httptest.NewRecorder()
	watchedSessionRoute(rec2, req2, hostUUID+"/resolve")
	if rec2.Code != http.StatusOK {
		t.Fatalf("grok host session resolve status = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
	var hostBody struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		Agent    string `json:"agent"`
		Title    string `json:"title"`
		CWD      string `json:"cwd"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &hostBody); err != nil {
		t.Fatalf("decode host resolve body: %v", err)
	}
	if !hostBody.Resolved || hostBody.ID != "cursor:"+hostUUID || hostBody.Agent != "cursor" {
		t.Fatalf("unexpected host resolve body: %+v", hostBody)
	}
	if hostBody.CWD != "/Users/rohit/agent-monitor" {
		t.Fatalf("expected cwd from meta.json, got %q", hostBody.CWD)
	}
	if !strings.Contains(hostBody.Title, "Verify subagent click") {
		t.Fatalf("expected prompt title fallback for decayed host session, got %q", hostBody.Title)
	}

	// 4. Corrupt session.sqlite must not hide a valid JSONL transcript.
	corruptUUID := "778899aa-bbcc-ddee-ff00-112233445566"
	corruptDir := filepath.Join(hostRoot, "sessions", corruptUUID)
	if err := os.MkdirAll(corruptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "session.sqlite"), []byte("not a sqlite file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, corruptUUID+".jsonl"), []byte(jsonl), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := resolveWatchedWithPrefer(corruptUUID, ToolCursor, false)
	if !ref.Resolved || !strings.HasSuffix(ref.Path, corruptUUID+".jsonl") {
		t.Fatalf("corrupt sqlite hid valid JSONL fallback: %+v", ref)
	}

	// 5. Authorization: /resolve requires LevelControl and is allowed through peer proxy.
	if lvl := routeLevel(http.MethodGet, "/api/session/"+hostUUID+"/resolve"); lvl != LevelControl {
		t.Fatalf("routeLevel(/resolve) = %v, want LevelControl", lvl)
	}
	if !peerRouteAllowed(http.MethodGet, "session/"+hostUUID+"/resolve") {
		t.Fatal("peerRouteAllowed rejected session/{id}/resolve")
	}
}
