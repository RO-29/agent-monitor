package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cursorProc struct {
	Pid       int
	Cmd       string
	Cwd       string
	Workspace string
	OpenChats []string
	PrintMode bool
	Started   int64 // unix ms
}

type cursorHookPid struct {
	ppid      int
	ancestors []int
	at        time.Time
}

func (h cursorHookPid) hasAncestor(pid int) bool {
	if pid <= 1 {
		return false
	}
	if h.ppid == pid {
		return true
	}
	for _, a := range h.ancestors {
		if a == pid {
			return true
		}
	}
	return false
}

var cursorHookPids = struct {
	sync.Mutex
	m map[string]cursorHookPid
}{m: map[string]cursorHookPid{}}

// cursorResolveAncestorsFn is swapped by tests.
var cursorResolveAncestorsFn = resolveProcessAncestors

// resolveProcessAncestors walks parent pids from one bounded ps snapshot while the hook shell is alive.
func resolveProcessAncestors(pid int) []int {
	if pid <= 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	ppids := make(map[int]int, 512)
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		p, e1 := strconv.Atoi(f[0])
		pp, e2 := strconv.Atoi(f[1])
		if e1 == nil && e2 == nil {
			ppids[p] = pp
		}
	}
	if _, alive := ppids[pid]; !alive {
		return nil
	}
	out := []int{pid}
	seen := map[int]bool{pid: true}
	cur := pid
	for i := 0; i < 12 && cur > 1; i++ {
		next := ppids[cur]
		if next <= 1 || seen[next] {
			break
		}
		seen[next] = true
		out = append(out, next)
		cur = next
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// noteCursorHookPid records the hook's parent pid and live ancestor chain to join concurrent cursor-agent pids.
func noteCursorHookPid(chat, ppid string) {
	n, err := strconv.Atoi(strings.TrimSpace(ppid))
	if chat == "" || err != nil || n <= 1 {
		return
	}
	var cachedAnc []int
	cursorHookPids.Lock()
	if prev, ok := cursorHookPids.m[chat]; ok && prev.ppid == n && len(prev.ancestors) >= 2 && time.Since(prev.at) < 30*time.Second {
		cachedAnc = prev.ancestors
	}
	cursorHookPids.Unlock()

	ancestors := cachedAnc
	if len(ancestors) == 0 && cursorResolveAncestorsFn != nil {
		ancestors = cursorResolveAncestorsFn(n)
	}
	cursorHookPids.Lock()
	for k, v := range cursorHookPids.m {
		if time.Since(v.at) > 6*time.Hour {
			delete(cursorHookPids.m, k)
		}
	}
	// Preserve a stronger recent ancestor chain if this hook's wrapper shell exited before ps ran.
	if len(ancestors) < 2 {
		if prev, ok := cursorHookPids.m[chat]; ok && len(prev.ancestors) >= 2 && time.Since(prev.at) < 10*time.Minute {
			ancestors = prev.ancestors
		} else {
			ancestors = nil
		}
	}
	cursorHookPids.m[chat] = cursorHookPid{ppid: n, ancestors: ancestors, at: time.Now()}
	cursorHookPids.Unlock()
	if cursorAgentHasUnjoined() {
		wakeCursorAgentScan()
	}
}

func parseEtime(s string) time.Duration {
	var d, sec int
	if i := strings.IndexByte(s, '-'); i > 0 {
		d, _ = strconv.Atoi(s[:i])
		s = s[i+1:]
	}
	for _, part := range strings.Split(s, ":") {
		n, _ := strconv.Atoi(part)
		sec = sec*60 + n
	}
	return time.Duration(d*86400+sec) * time.Second
}

// cursorResumeID reads the chat id from --resume or --new-session-id before prompt arguments start.
func cursorResumeID(cmd string) string {
	_, _, _, resumeID, _ := parseCursorAgentCmd(cmd)
	return resumeID
}

func cursorIsAncestor(ppids map[int]int, anc, pid int) bool {
	for i := 0; i < 64 && pid > 1; i++ {
		if pid == anc {
			return true
		}
		pid = ppids[pid]
	}
	return false
}

func cursorProcWorkspace(p cursorProc) string {
	if p.Workspace != "" {
		return p.Workspace
	}
	return p.Cwd
}

// cursorJoin maps a cursor-agent pid to its chat id: CLI flags, open store.db FD, hook ancestry, then lone workspace chat.
func cursorJoin(procs []cursorProc, ppids map[int]int, known map[int]string, chatsRoot string) map[int]string {
	out := map[int]string{}
	claimed := map[string]bool{}
	for _, c := range known {
		claimed[c] = true
	}
	claim := func(pid int, chat string) {
		if chat != "" && !claimed[chat] {
			out[pid], claimed[chat] = chat, true
		}
	}
	for _, p := range procs {
		if c := known[p.Pid]; c != "" {
			out[p.Pid] = c
		}
	}
	for _, p := range procs {
		if out[p.Pid] == "" {
			claim(p.Pid, cursorResumeID(p.Cmd))
		}
	}
	openOwners := map[string]int{}
	for _, p := range procs {
		seenOpen := map[string]bool{}
		for _, c := range p.OpenChats {
			if c != "" && !seenOpen[c] {
				seenOpen[c] = true
				openOwners[c]++
			}
		}
	}
	for _, p := range procs {
		if out[p.Pid] != "" || len(p.OpenChats) == 0 {
			continue
		}
		var cand []string
		for _, c := range p.OpenChats {
			if c == "" || claimed[c] || openOwners[c] != 1 {
				continue
			}
			cand = append(cand, c)
		}
		if len(cand) == 1 {
			claim(p.Pid, cand[0])
		}
	}
	cursorHookPids.Lock()
	hints := make(map[string]cursorHookPid, len(cursorHookPids.m))
	for c, h := range cursorHookPids.m {
		if time.Since(h.at) > 6*time.Hour {
			delete(cursorHookPids.m, c)
			continue
		}
		hints[c] = h
	}
	cursorHookPids.Unlock()
	hookMatchesProc := func(h cursorHookPid, p cursorProc) bool {
		// Reject hints recorded before this process started so macOS PID reuse cannot hijack an old chat.
		if p.Started > 0 && h.at.UnixMilli()+5_000 < p.Started {
			return false
		}
		return h.hasAncestor(p.Pid) || cursorIsAncestor(ppids, p.Pid, h.ppid)
	}
	for _, p := range procs {
		if out[p.Pid] != "" {
			continue
		}
		var match []string
		for c, h := range hints {
			if !claimed[c] && hookMatchesProc(h, p) {
				match = append(match, c)
			}
		}
		if len(match) == 1 {
			claim(p.Pid, match[0])
		}
	}
	perWs := map[string]int{}
	for _, p := range procs {
		ws := cursorProcWorkspace(p)
		if ws != "" {
			perWs[ws]++
		}
	}
	for _, p := range procs {
		ws := cursorProcWorkspace(p)
		if out[p.Pid] != "" || ws == "" || perWs[ws] != 1 {
			continue
		}
		skip := func(chat string) bool {
			if claimed[chat] {
				return true
			}
			// Never steal a chat whose confirmed live ancestor chain belongs to another process.
			if h, ok := hints[chat]; ok && len(h.ancestors) >= 2 && (p.Started == 0 || h.at.UnixMilli()+5_000 >= p.Started) && !hookMatchesProc(h, p) {
				return true
			}
			if store != nil {
				if row := store.Get(sid(ToolCursor, chat)); row != nil && row.State == StateCompleted && row.Pid == 0 {
					return true
				}
			}
			return false
		}
		chat := newestChatSinceFiltered(chatsRoot, ws, p.Started, skip)
		if chat == "" && p.Cwd != "" && p.Cwd != ws {
			chat = newestChatSinceFiltered(chatsRoot, p.Cwd, p.Started, skip)
		}
		claim(p.Pid, chat)
	}
	return out
}

func newestChatSince(chatsRoot, cwd string, startedMs int64) string {
	return newestChatSinceFiltered(chatsRoot, cwd, startedMs, nil)
}

func newestChatSinceFiltered(chatsRoot, cwd string, startedMs int64, skip func(string) bool) string {
	dirs := []string{cwd}
	if eval, err := filepath.EvalSymlinks(cwd); err == nil && eval != "" && eval != cwd {
		dirs = append(dirs, eval)
	}
	best, bestAt := "", int64(0)
	for _, candidateCwd := range dirs {
		sum := md5.Sum([]byte(candidateCwd))
		wsDir := filepath.Join(chatsRoot, hex.EncodeToString(sum[:]))
		entries, err := os.ReadDir(wsDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || !terminalResumePattern.MatchString(e.Name()) {
				continue
			}
			if skip != nil && skip(e.Name()) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			at := info.ModTime().UnixMilli()
			if at < startedMs || at <= bestAt {
				continue
			}
			// A subagent chat is newer than its parent and is not a thread.
			if dir := filepath.Join(wsDir, e.Name()); cursorIsSubagentChat(dir, filepath.Join(dir, "store.db")) {
				continue
			}
			best, bestAt = e.Name(), at
		}
	}
	return best
}
