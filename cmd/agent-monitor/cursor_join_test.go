package main

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	joinChatA = "11111111-1111-1111-1111-111111111111"
	joinChatB = "22222222-2222-2222-2222-222222222222"
)

func resetCursorJoin(t *testing.T) {
	t.Helper()
	reset := func() {
		cursorAgentMu.Lock()
		cursorAgentSession, cursorAgentChat = map[int]string{}, map[int]string{}
		cursorAgentMu.Unlock()
		cursorHookPids.Lock()
		cursorHookPids.m = map[string]cursorHookPid{}
		cursorHookPids.Unlock()
	}
	reset()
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
