package main

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	joinChatA = "11111111-1111-1111-1111-111111111111"
	joinChatB = "22222222-2222-2222-2222-222222222222"
)

func resetCursorJoin(t *testing.T) {
	t.Helper()
	origResolve := cursorResolveAncestorsFn
	reset := func() {
		cursorAgentMu.Lock()
		cursorAgentSession, cursorAgentChat, cursorAgentPrint = map[int]string{}, map[int]string{}, map[int]bool{}
		cursorAgentMu.Unlock()
		cursorHookPids.Lock()
		cursorHookPids.m = map[string]cursorHookPid{}
		cursorHookPids.Unlock()
		cursorResolveAncestorsFn = origResolve
	}
	reset()
	cursorResolveAncestorsFn = func(int) []int { return nil }
	t.Cleanup(reset)
}

func mkChat(t *testing.T, root, cwd, chat string) {
	t.Helper()
	sum := md5.Sum([]byte(cwd))
	if err := os.MkdirAll(filepath.Join(root, hex.EncodeToString(sum[:]), chat), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCursorJoinByResume(t *testing.T) {
	for _, cmd := range []string{"cursor-agent --resume " + joinChatA, "cursor-agent --resume=" + joinChatA} {
		resetCursorJoin(t)
		st := NewStore()
		procs := []cursorProc{{Pid: 10, Cmd: cmd, Cwd: "/w"}, {Pid: 11, Cmd: "cursor-agent", Cwd: "/w"}}
		cursorAgentApply(st, procs, nil, t.TempDir())
		row := st.Get(sid(ToolCursor, joinChatA))
		if row == nil || row.Pid != 10 || row.State != StateRunning {
			t.Fatalf("%s: chat row %+v", cmd, row)
		}
		if st.Get(sid(ToolCursorAgent, "pid-10")) != nil || st.Get(sid(ToolCursorAgent, "pid-11")) == nil {
			t.Fatalf("%s: pid-10 row must go, pid-11 row (no evidence) must stay", cmd)
		}
	}
}

func TestCursorJoinByHookAncestry(t *testing.T) {
	resetCursorJoin(t)
	st := NewStore()
	procs := []cursorProc{{Pid: 20, Cmd: "cursor-agent", Cwd: "/w"}, {Pid: 30, Cmd: "cursor-agent", Cwd: "/w"}}
	ppids := map[int]int{20: 1, 30: 1, 31: 30, 32: 31}
	noteCursorHookPid(joinChatB, "32")
	cursorAgentApply(st, procs, ppids, t.TempDir())
	row := st.Get(sid(ToolCursor, joinChatB))
	if row == nil || row.Pid != 30 {
		t.Fatalf("chat row %+v", row)
	}
	if st.Get(sid(ToolCursorAgent, "pid-20")) == nil || st.Get(sid(ToolCursorAgent, "pid-30")) != nil {
		t.Fatal("only the process the hook runs under is joined")
	}
}

func TestCursorJoinTwoProcessesNoEvidence(t *testing.T) {
	resetCursorJoin(t)
	st := NewStore()
	root := t.TempDir()
	mkChat(t, root, "/w", joinChatA)
	procs := []cursorProc{{Pid: 40, Cmd: "cursor-agent", Cwd: "/w", Started: 1}, {Pid: 41, Cmd: "cursor-agent", Cwd: "/w", Started: 1}}
	cursorAgentApply(st, procs, nil, root)
	if st.Get(sid(ToolCursorAgent, "pid-40")) == nil || st.Get(sid(ToolCursorAgent, "pid-41")) == nil || st.Get(sid(ToolCursor, joinChatA)) != nil {
		t.Fatal("two processes in one folder without evidence must stay two pid rows")
	}
}

func TestCursorJoinFallbackAndExit(t *testing.T) {
	resetCursorJoin(t)
	st := NewStore()
	root := t.TempDir()
	proc := []cursorProc{{Pid: 50, Cmd: "cursor-agent", Cwd: "/w", Started: time.Now().Add(-time.Minute).UnixMilli()}}
	cursorAgentApply(st, proc, nil, root)
	if st.Get(sid(ToolCursorAgent, "pid-50")) == nil {
		t.Fatal("no chat yet: pid row")
	}
	mkChat(t, root, "/w", joinChatA)
	cursorAgentApply(st, proc, nil, root)
	row := st.Get(sid(ToolCursor, joinChatA))
	if row == nil || row.Pid != 50 || st.Get(sid(ToolCursorAgent, "pid-50")) != nil {
		t.Fatalf("fallback join: %+v", row)
	}
	cursorAgentApply(st, nil, nil, root)
	row = st.Get(sid(ToolCursor, joinChatA))
	if row.Pid != 0 || row.State != StateCompleted {
		t.Fatalf("after exit: pid %d state %s", row.Pid, row.State)
	}
}

func TestCursorJoinConcurrentHooksShortLivedShell(t *testing.T) {
	resetCursorJoin(t)
	st := NewStore()
	// Simulate /bin/sh wrapper pids (9001, 9002) that exist during the hook call and exit before ps runs.
	anc := map[int][]int{
		9001: {9001, 26316, 100},
		9002: {9002, 26317, 100},
	}
	cursorResolveAncestorsFn = func(pid int) []int { return anc[pid] }
	noteCursorHookPid(joinChatA, "9001")
	noteCursorHookPid(joinChatB, "9002")

	procs := []cursorProc{
		{Pid: 26316, Cmd: "/Users/u/.local/bin/cursor-agent /v/index.js -p --workspace /w review A", Cwd: "/w"},
		{Pid: 26317, Cmd: "/Users/u/.local/bin/cursor-agent /v/index.js -p --workspace /w review B", Cwd: "/w"},
	}
	// Dead wrapper pids 9001/9002 are absent from ppids when cursorAgentScan runs later.
	ppids := map[int]int{26316: 100, 26317: 100}
	cursorAgentApply(st, procs, ppids, t.TempDir())

	rowA := st.Get(sid(ToolCursor, joinChatA))
	rowB := st.Get(sid(ToolCursor, joinChatB))
	if rowA == nil || rowA.Pid != 26316 || rowA.State != StateRunning {
		t.Fatalf("chatA = %+v, want pid 26316 running", rowA)
	}
	if rowB == nil || rowB.Pid != 26317 || rowB.State != StateRunning {
		t.Fatalf("chatB = %+v, want pid 26317 running", rowB)
	}
	if st.Get(sid(ToolCursorAgent, "pid-26316")) != nil || st.Get(sid(ToolCursorAgent, "pid-26317")) != nil {
		t.Fatal("joined concurrent cursor-agent processes must not leave pid rows behind")
	}
}

func TestCursorJoinByOpenStoreDBFDAndWorkspace(t *testing.T) {
	resetCursorJoin(t)
	st := NewStore()
	root := t.TempDir()
	sum := md5.Sum([]byte("/Users/u/review2"))
	hash := hex.EncodeToString(sum[:])
	mkChat(t, root, "/Users/u/review2", joinChatA)
	mkChat(t, root, "/Users/u/review2", joinChatB)

	lsofOut := "p26316\nfcwd\nn/Users/u/review2\nf14\nn" + filepath.Join(root, hash, joinChatA, "store.db") + "\n" +
		"p26317\nfcwd\nn/Users/u/review2\nf15\nn" + filepath.Join(root, hash, joinChatB, "store.db-wal") + "\n"
	cwds, openChats := parseLsofCwdAndChats(lsofOut, root)
	if cwds[26316] != "/Users/u/review2" || len(openChats[26316]) != 1 || openChats[26316][0] != joinChatA {
		t.Fatalf("parseLsofCwdAndChats 26316 = cwd:%q chats:%v", cwds[26316], openChats[26316])
	}
	if len(openChats[26317]) != 1 || openChats[26317][0] != joinChatB {
		t.Fatalf("parseLsofCwdAndChats 26317 = %v", openChats[26317])
	}

	procs := []cursorProc{
		{Pid: 26316, Cmd: "cursor-agent -p --workspace /Users/u/review2 review", Cwd: cwds[26316], OpenChats: openChats[26316]},
		{Pid: 26317, Cmd: "cursor-agent -p --workspace /Users/u/review2 review", Cwd: cwds[26317], OpenChats: openChats[26317]},
	}
	cursorAgentApply(st, procs, nil, root)
	if got := st.Get(sid(ToolCursor, joinChatA)); got == nil || got.Pid != 26316 {
		t.Fatalf("chatA = %+v", got)
	}
	if got := st.Get(sid(ToolCursor, joinChatB)); got == nil || got.Pid != 26317 {
		t.Fatalf("chatB = %+v", got)
	}
}

func TestCursorJoinFallbackDoesNotStealCompletedOrOtherHookChat(t *testing.T) {
	resetCursorJoin(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	root := t.TempDir()
	mkChat(t, root, "/w", joinChatA)
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: joinChatA, State: StateCompleted, HasState: true})

	procs := []cursorProc{{Pid: 70, Cmd: "cursor-agent -p check", Cwd: "/w", Started: 1}}
	cursorAgentApply(st, procs, nil, root)
	if row := st.Get(sid(ToolCursor, joinChatA)); row.Pid != 0 {
		t.Fatalf("fallback stole already-completed chat: %+v", row)
	}

	// Hook ancestry tied to dead pid 60 must not be stolen by pid 70 either.
	mkChat(t, root, "/w", joinChatB)
	cursorResolveAncestorsFn = func(pid int) []int { return []int{pid, 60} }
	noteCursorHookPid(joinChatB, "6001")
	cursorAgentApply(st, procs, nil, root)
	if row := st.Get(sid(ToolCursor, joinChatB)); row != nil && row.Pid == 70 {
		t.Fatalf("fallback stole hook-owned chat: %+v", row)
	}
}

func TestCursorAgentTitleAndPrintModeStayRunning(t *testing.T) {
	resetCursorJoin(t)
	cmd := `/Users/rohit/.local/bin/cursor-agent --disable-sigusr1 --use-system-ca /Users/rohit/.local/share/cursor-agent/versions/2026.12.15/index.js -p --mode ask --trust --model gemini-4-neon-high --workspace /Users/rohit/residency-token-rotation/review2 --output-format text You are reviewing the FULL rotation logic. Is the "PREV=new first" proof sound? Check -v logs and Cursor.app too.`
	if !cursorAgentMatches(cmd) {
		t.Fatal("cursorAgentMatches rejected valid -p command whose prompt contains -v and Cursor.app")
	}
	if !cursorAgentMatches("/Users/rohit/.local/bin/cursor-agent -p status") {
		t.Fatal("cursorAgentMatches rejected valid -p single-word prompt 'status'")
	}
	title := cursorAgentTitle(cmd)
	if title == "PREV=new first" || !hasPrefix(title, "You are reviewing the FULL rotation logic.") {
		t.Fatalf("cursorAgentTitle = %q, want prompt start not quoted fragment", title)
	}
	secretTitle := cursorAgentTitle("/Users/rohit/.local/bin/cursor-agent --auth-token supersecretopaque -p review auth")
	if strings.Contains(secretTitle, "supersecretopaque") || strings.Contains(secretTitle, "<redacted>") || secretTitle != "review auth" {
		t.Fatalf("cursorAgentTitle leaked or mangled secret flag: %q", secretTitle)
	}

	// Prompt-embedded --resume UUID must not hijack Stage 1 chat selection.
	promptResumeCmd := "/Users/rohit/.local/bin/cursor-agent -p Explain why --resume " + joinChatB + " fails"
	if got := cursorResumeID(promptResumeCmd); got != "" {
		t.Fatalf("cursorResumeID(%q) = %q, want empty", promptResumeCmd, got)
	}

	// First join must preserve StateAwaitingPermission and PermissionMessage atomically (H1).
	st := NewStore()
	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: joinChatA,
		State: StateAwaitingPermission, HasState: true,
		PermissionMessage: "Allow shell command?", HasPerm: true,
	})
	procs := []cursorProc{{Pid: 88, Cmd: cmd, Cwd: "/Users/rohit/residency-token-rotation/review2", OpenChats: []string{joinChatA}}}
	cursorAgentApply(st, procs, nil, t.TempDir())
	if got := st.Get(sid(ToolCursor, joinChatA)); got == nil || got.Pid != 88 || got.State != StateAwaitingPermission || got.PermissionMessage != "Allow shell command?" {
		t.Fatalf("first join clobbered awaiting permission: %+v", got)
	}

	// Real Store.tick() age decay must NOT demote a live -p print process after 7 minutes of inactivity (H2).
	sevenMinAgo := time.Now().Add(-7 * time.Minute).UnixMilli()
	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: joinChatA, Pid: 88, HasPid: true,
		State: StateRunning, HasState: true, LastActivityAtOverride: sevenMinAgo,
	})
	st.tick()
	if got := st.Get(sid(ToolCursor, joinChatA)); got == nil || got.State != StateRunning {
		t.Fatalf("Store.tick() demoted live print-mode process during 7m think: %+v", got)
	}

	// Stage 2 must reject stale hook hints recorded before a reused PID started (M5).
	cursorHookPids.Lock()
	cursorHookPids.m[joinChatB] = cursorHookPid{
		ppid:      5001,
		ancestors: []int{5001, 99},
		at:        time.Now().Add(-2 * time.Minute),
	}
	cursorHookPids.Unlock()
	reused := []cursorProc{{Pid: 99, Cmd: "cursor-agent -p fresh run", Cwd: "/w", Started: time.Now().UnixMilli()}}
	if joined := cursorJoin(reused, nil, nil, t.TempDir()); joined[99] == joinChatB {
		t.Fatalf("Stage 2 matched reused PID 99 to older hook chat %s", joinChatB)
	}

	// Dead wrapper shell returning empty ancestry must NOT block Stage 3 from joining the sole workspace chat (M6).
	root := t.TempDir()
	mkChat(t, root, "/w2", joinChatB)
	cursorHookPids.Lock()
	delete(cursorHookPids.m, joinChatB)
	cursorHookPids.Unlock()
	cursorResolveAncestorsFn = func(int) []int { return nil }
	noteCursorHookPid(joinChatB, "7777")
	sole := []cursorProc{{Pid: 101, Cmd: "cursor-agent -p check", Cwd: "/w2", Started: 1}}
	if joined := cursorJoin(sole, nil, nil, root); joined[101] != joinChatB {
		t.Fatalf("Stage 3 rejected sole workspace chat after dead wrapper shell: %+v", joined)
	}
}

func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}
