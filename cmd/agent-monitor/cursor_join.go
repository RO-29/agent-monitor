package main

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cursorProc struct {
	Pid     int
	Cmd     string
	Cwd     string
	Started int64 // unix ms
}

type cursorHookPid struct {
	ppid int
	at   time.Time
}

var cursorHookPids = struct {
	sync.Mutex
	m map[string]cursorHookPid
}{m: map[string]cursorHookPid{}}

// noteCursorHookPid keeps the hook's parent pid for a chat; the process tree ties it to a cursor-agent pid.
func noteCursorHookPid(chat, ppid string) {
	n, err := strconv.Atoi(ppid)
	if chat == "" || err != nil || n <= 1 {
		return
	}
	cursorHookPids.Lock()
	defer cursorHookPids.Unlock()
	for k, v := range cursorHookPids.m {
		if time.Since(v.at) > 6*time.Hour {
			delete(cursorHookPids.m, k)
		}
	}
	cursorHookPids.m[chat] = cursorHookPid{n, time.Now()}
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

// cursorResumeID reads the chat id from --resume <id>, --resume=<id> or --new-session-id.
func cursorResumeID(cmd string) string {
	f := strings.Fields(cmd)
	for i, a := range f {
		for _, flag := range []string{"--resume", "--new-session-id"} {
			v := ""
			if rest, ok := strings.CutPrefix(a, flag+"="); ok {
				v = rest
			} else if a == flag && i+1 < len(f) {
				v = f[i+1]
			}
			if v != "" && terminalResumePattern.MatchString(v) {
				return v
			}
		}
	}
	return ""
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

// cursorJoin maps a cursor-agent pid to its chat id: command line first, then the hook's parent pid,
// then the one chat created in the folder since a lone process started. Without evidence a pid stays unjoined.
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
	cursorHookPids.Lock()
	hints := map[string]int{}
	for c, h := range cursorHookPids.m {
		hints[c] = h.ppid
	}
	cursorHookPids.Unlock()
	for _, p := range procs {
		if out[p.Pid] != "" {
			continue
		}
		var match []string
		for c, h := range hints {
			if !claimed[c] && cursorIsAncestor(ppids, p.Pid, h) {
				match = append(match, c)
			}
		}
		if len(match) == 1 {
			claim(p.Pid, match[0])
		}
	}
	perCwd := map[string]int{}
	for _, p := range procs {
		perCwd[p.Cwd]++
	}
	for _, p := range procs {
		if out[p.Pid] == "" && p.Cwd != "" && perCwd[p.Cwd] == 1 {
			claim(p.Pid, newestChatSince(chatsRoot, p.Cwd, p.Started))
		}
	}
	return out
}

func newestChatSince(chatsRoot, cwd string, startedMs int64) string {
	sum := md5.Sum([]byte(cwd))
	entries, err := os.ReadDir(filepath.Join(chatsRoot, hex.EncodeToString(sum[:])))
	if err != nil {
		return ""
	}
	best, bestAt := "", int64(0)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.IsDir() || !terminalResumePattern.MatchString(e.Name()) {
			continue
		}
		at := info.ModTime().UnixMilli()
		if at < startedMs || at <= bestAt {
			continue
		}
		// A subagent chat is newer than its parent and is not a thread.
		if dir := filepath.Join(chatsRoot, hex.EncodeToString(sum[:]), e.Name()); cursorIsSubagentChat(dir, filepath.Join(dir, "store.db")) {
			continue
		}
		best, bestAt = e.Name(), at
	}
	return best
}
