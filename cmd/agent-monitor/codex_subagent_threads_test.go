package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func resetCodexSubagentTestState(t *testing.T, ids ...string) {
	t.Helper()
	t.Cleanup(func() {
		codexLinks.mu.Lock()
		for _, id := range ids {
			delete(codexLinks.subagents, id)
			delete(codexLinks.subagentMeta, id)
			delete(codexLinks.parentOf, id)
			delete(codexLinks.children, id)
		}
		codexLinks.mu.Unlock()
		invalidateChildLinks()
		invalidateThreads()
	})
}

func TestCodexForkedSubagentHiddenFromTopLevelAndCleanlyTitled(t *testing.T) {
	prevStore := store
	prevPanes := paneRegistry
	store = NewStore()
	paneRegistry = NewPaneRegistry()
	t.Cleanup(func() {
		store = prevStore
		paneRegistry = prevPanes
		searchCache.mu.Lock()
		searchCache.threadOf = nil
		searchCache.mu.Unlock()
	})

	parentRaw := "test-cx-parent-001"
	childRaw := "test-cx-child-001"
	orphanRaw := "test-cx-orphan-001"
	resetCodexSubagentTestState(t, parentRaw, childRaw, orphanRaw, "test-cx-missing-parent")

	dir := t.TempDir()
	childFile := filepath.Join(dir, "rollout-child.jsonl")
	orphanFile := filepath.Join(dir, "rollout-orphan.jsonl")
	childMetaLine := `{"timestamp":"2026-12-30T12:51:10.371Z","type":"session_meta","payload":{"id":"` + childRaw + `","forked_from_id":"` + parentRaw + `","parent_thread_id":"` + parentRaw + `","cwd":"/Users/rohit","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentRaw + `","depth":1,"agent_path":"/root/boardfix","agent_nickname":"Ohm","agent_role":"worker"}}},"thread_source":"subagent","agent_nickname":"Ohm","agent_role":"worker","agent_path":"/root/boardfix"}}`
	copiedParentMeta := `{"timestamp":"2026-12-30T12:51:10.371Z","type":"session_meta","payload":{"id":"` + parentRaw + `","cwd":"/Users/rohit","source":"vscode","thread_source":"user"}}`
	copiedPromptLine := `{"timestamp":"2026-12-30T12:51:10.380Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"??"}]}}`
	if err := os.WriteFile(childFile, []byte(childMetaLine+"\n"+copiedParentMeta+"\n"+copiedPromptLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanMetaLine := `{"timestamp":"2026-12-30T12:52:10.000Z","type":"session_meta","payload":{"id":"` + orphanRaw + `","parent_thread_id":"test-cx-missing-parent","cwd":"/Users/rohit","thread_source":"subagent","agent_nickname":"Gauss","agent_role":"worker","agent_path":"/root/orphanfix"}}`
	if err := os.WriteFile(orphanFile, []byte(orphanMetaLine+"\n"+copiedPromptLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		codexMu.Lock()
		delete(codexSessionMeta, childFile)
		delete(codexSessionMeta, orphanFile)
		codexMu.Unlock()
	})

	store.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: parentRaw,
		Cwd: "/Users/rohit", HasCwd: true,
		State: StateCompleted, HasState: true,
		Title: "Review agent monitor orchestration", HasTitle: true,
		FirstMessage: "??", HasFirst: true,
	})

	// Feed both line 1 (child) and line 2 (copied parent session_meta) to verify line 2 does not hijack fp.
	codexHandleLine(store, childFile, childMetaLine)
	codexHandleLine(store, childFile, copiedParentMeta)
	codexHandleLine(store, orphanFile, orphanMetaLine)

	codexMu.Lock()
	gotMeta := codexSessionMeta[childFile]
	codexMu.Unlock()
	if gotMeta.SessionID != childRaw {
		t.Fatalf("copied parent session_meta overwrote fp meta: got %q want %q", gotMeta.SessionID, childRaw)
	}

	childSess := store.Get(sid(ToolCodex, childRaw))
	if childSess == nil {
		t.Fatalf("child session missing from store")
	}
	if childSess.Title != "boardfix · Ohm" {
		t.Fatalf("child title = %q, want %q", childSess.Title, "boardfix · Ohm")
	}

	invalidateChildLinks()
	invalidateThreads()

	topResp := threadsResponse(false, false)
	topThreads := topResp["threads"].([]ThreadV3)
	if len(topThreads) != 1 || topThreads[0].ID != sid(ToolCodex, parentRaw) {
		t.Fatalf("top-level threads leaked subagent: got %+v", topThreads)
	}
	if topThreads[0].ChildCount != 1 {
		t.Fatalf("parent ChildCount = %d, want 1", topThreads[0].ChildCount)
	}

	allResp := threadsResponse(true, false)
	var foundChild *ThreadV3
	for i := range allResp["threads"].([]ThreadV3) {
		th := allResp["threads"].([]ThreadV3)[i]
		if th.ID == sid(ToolCodex, childRaw) {
			cp := th
			foundChild = &cp
		}
	}
	if foundChild == nil {
		t.Fatalf("all=true response missing child thread")
	}
	if foundChild.ParentThread != sid(ToolCodex, parentRaw) || foundChild.ChildKind != "subagent" {
		t.Fatalf("child parentage = (%q, %q), want (%q, subagent)", foundChild.ParentThread, foundChild.ChildKind, sid(ToolCodex, parentRaw))
	}
	if foundChild.Display != "boardfix · Ohm" {
		t.Fatalf("child Display = %q, want %q", foundChild.Display, "boardfix · Ohm")
	}

	spawnParent, spawnChildren := matchSpawns(store.All())
	if spawnParent[sid(ToolCodex, childRaw)] != sid(ToolCodex, parentRaw) {
		t.Fatalf("matchSpawns parent = %q, want %q", spawnParent[sid(ToolCodex, childRaw)], sid(ToolCodex, parentRaw))
	}
	if kids := spawnChildren[sid(ToolCodex, parentRaw)]; len(kids) != 1 || kids[0].Name != "boardfix · Ohm" {
		t.Fatalf("matchSpawns children = %+v", kids)
	}

	scan := &childScan{}
	orphans := scan.codexOrphans(watchedRef{ID: sid(ToolCodex, parentRaw), RawID: parentRaw, Tool: ToolCodex}, map[string]bool{}, 0)
	if len(orphans) != 1 || orphans[0].Description != "boardfix · Ohm" {
		t.Fatalf("codexOrphans = %+v", orphans)
	}

	rec := httptest.NewRecorder()
	serveSessionResolve(rec, httptest.NewRequest(http.MethodGet, "/api/resolve/"+childRaw, nil), childRaw)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resolved struct {
		Resolved bool   `json:"resolved"`
		ID       string `json:"id"`
		Title    string `json:"title"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resolved); err != nil {
		t.Fatal(err)
	}
	if !resolved.Resolved || resolved.ID != sid(ToolCodex, childRaw) || resolved.Title != "boardfix · Ohm" {
		t.Fatalf("resolve = %+v", resolved)
	}

	// A forked Codex subagent sharing a handoff plan reference must stay a child lane, not merge into the parent thread.
	handoffChildRaw := "test-cx-handoff-child-001"
	resetCodexSubagentTestState(t, handoffChildRaw)
	handoffFile := filepath.Join(dir, "rollout-handoff-child.jsonl")
	handoffMeta := `{"timestamp":"2026-12-30T12:53:10.000Z","type":"session_meta","payload":{"id":"` + handoffChildRaw + `","parent_thread_id":"` + parentRaw + `","cwd":"/Users/rohit","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parentRaw + `","depth":1,"agent_path":"/root/native","agent_nickname":"Leibniz","agent_role":"worker"}}},"thread_source":"subagent"}}`
	handoffPrompt := `{"timestamp":"2026-12-30T12:53:10.100Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Follow REVIEW_PLAN.md and fix issues"}]}}`
	if err := os.WriteFile(handoffFile, []byte(handoffMeta+"\n"+handoffPrompt+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		codexMu.Lock()
		delete(codexSessionMeta, handoffFile)
		codexMu.Unlock()
	})
	store.Upsert(UpsertInput{
		Tool: ToolCodex, SessionID: parentRaw,
		FirstMessage: "Follow REVIEW_PLAN.md and review orchestration", HasFirst: true,
	})
	codexHandleLine(store, handoffFile, handoffMeta)
	invalidateChildLinks()
	invalidateThreads()

	topResp2 := threadsResponse(false, false)
	topThreads2 := topResp2["threads"].([]ThreadV3)
	if len(topThreads2) != 1 || topThreads2[0].ID != sid(ToolCodex, parentRaw) {
		t.Fatalf("top-level threads after handoff subagent: %+v", topThreads2)
	}
	if len(topThreads2[0].Sessions) != 1 || topThreads2[0].Title != "Review agent monitor orchestration" {
		t.Fatalf("subagent merged into parent or overwrote title: sessions=%v title=%q", topThreads2[0].Sessions, topThreads2[0].Title)
	}
	if topThreads2[0].ChildCount != 2 {
		t.Fatalf("parent ChildCount = %d, want 2", topThreads2[0].ChildCount)
	}
}
