package main

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cursor-agent is a CLI without persistent session storage. Detect it via
// process scan and surface live processes as sessions; remove them when the
// process exits.

var (
	cursorAgentMu      sync.Mutex
	cursorAgentSession = map[int]string{} // pid -> id of its pid-N row
	cursorAgentChat    = map[int]string{} // pid -> chat id it was joined to
)

func startCursorAgentAdapter(s *Store) {
	tick := func() { cursorAgentScan(s) }
	tick()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for range t.C {
			tick()
		}
	}()
}

func cursorAgentScan(s *Store) {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,etime=,command=").Output()
	if err != nil {
		return
	}
	var procs []cursorProc
	ppids := map[int]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		if e1 != nil || e2 != nil {
			continue
		}
		ppids[pid] = ppid
		cmd := f[3]
		if i := strings.Index(line, f[3]); i >= 0 {
			cmd = strings.TrimSpace(line[i:])
		}
		if !cursorAgentMatches(cmd) {
			continue
		}
		procs = append(procs, cursorProc{Pid: pid, Cmd: cmd, Cwd: procCwd(pid),
			Started: time.Now().Add(-parseEtime(f[2])).UnixMilli()})
	}
	cursorAgentApply(s, procs, ppids, filepath.Join(homeDir(), ".cursor", "chats"))
}

// cursorAgentApply upserts a row per process; a process joined to its chat (see cursorJoin) shows on the chat row instead.
func cursorAgentApply(s *Store, procs []cursorProc, ppids map[int]int, chatsRoot string) {
	live := map[int]bool{}
	for _, p := range procs {
		live[p.Pid] = true
	}
	cursorAgentMu.Lock()
	defer cursorAgentMu.Unlock()
	joined := cursorJoin(procs, ppids, cursorAgentChat, chatsRoot)
	for _, p := range procs {
		pid := p.Pid
		if chat := joined[pid]; chat != "" {
			cursorAgentChat[pid] = chat
			if rowID, ok := cursorAgentSession[pid]; ok {
				s.Remove(ToolCursorAgent, rowID)
				delete(cursorAgentSession, pid)
			}
			row := s.Get(sid(ToolCursor, chat))
			if row == nil || row.Pid != pid {
				in := UpsertInput{Tool: ToolCursor, SessionID: chat, Pid: pid, HasPid: true,
					State: StateRunning, HasState: true, EventKind: "process-join"}
				if row == nil {
					in.Cwd, in.HasCwd = p.Cwd, true
				}
				s.Upsert(in)
			}
			continue
		}
		sessionID, ok := cursorAgentSession[pid]
		if !ok {
			sessionID = "pid-" + strconv.Itoa(pid)
			cursorAgentSession[pid] = sessionID
		}
		s.Upsert(UpsertInput{
			Tool: ToolCursorAgent, SessionID: sessionID,
			Cwd: p.Cwd, HasCwd: true,
			Pid: pid, HasPid: true,
			State: StateRunning, HasState: true,
			Title: cursorAgentTitle(p.Cmd), HasTitle: true,
			EventKind: "process-tick", EventText: redactCmdSecrets(p.Cmd),
		})
	}
	for pid, rowID := range cursorAgentSession {
		if !live[pid] {
			s.SetState(ToolCursorAgent, rowID, StateCompleted, "process exited")
			delete(cursorAgentSession, pid)
		}
	}
	for pid, chat := range cursorAgentChat {
		if live[pid] {
			continue
		}
		if row := s.Get(sid(ToolCursor, chat)); row != nil && row.Pid == pid {
			s.Upsert(UpsertInput{Tool: ToolCursor, SessionID: chat, Pid: 0, HasPid: true,
				State: StateCompleted, HasState: true, EventKind: "process-exit"})
		}
		delete(cursorAgentChat, pid)
	}
}

// cursorAgentMatches is true only for a cursor-agent CLI run, excluding workers and helper subcommands.
func cursorAgentMatches(cmd string) bool {
	if strings.Contains(cmd, "anysphere.cursor-agent-worker") ||
		strings.Contains(cmd, "Cursor.app") ||
		strings.Contains(cmd, "Grok Build.app") {
		return false
	}
	f := strings.Fields(cmd)
	if len(f) == 0 || filepath.Base(f[0]) != "cursor-agent" {
		return false
	}
	var pos []string
	printMode := false
	skipNext := false
	for _, a := range f[1:] {
		if skipNext {
			skipNext = false
			continue
		}
		switch a {
		case "--version", "-v", "-V", "--help", "-h":
			return false
		case "-p", "--print":
			printMode = true
			continue
		case "--mode", "--model", "--api-key", "--resume", "--workspace", "--output-format", "-C", "--cwd":
			skipNext = true
			continue
		}
		if !strings.HasPrefix(a, "-") && !strings.HasSuffix(a, ".js") {
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 {
		return true
	}
	// Helper subcommands take extra args, so filter them whenever not running a -p prompt.
	if !printMode {
		switch pos[0] {
		case "acp", "worker-server", "mcp", "install-shell-integration", "uninstall-shell-integration", "create-chat",
			"persist", "cloud", "automations", "env", "plugin", "team", "bedrock", "worker", "sandbox", "repo", "local-worker", "dev":
			return false
		}
	}
	// ps drops quotes, so a prompt like "update the README" also starts with a word: only a lone word is a command.
	if len(pos) == 1 {
		switch pos[0] {
		case "acp", "worker-server", "status", "whoami", "login", "logout", "update", "upgrade", "ls", "mcp", "about", "models",
			"install-shell-integration", "uninstall-shell-integration", "create-chat",
			"persist", "cloud", "automations", "env", "plugin", "team", "bedrock", "worker", "sandbox", "repo", "local-worker", "dev":
			return false
		}
	}
	return true
}

var (
	cmdSecretFlag  = regexp.MustCompile(`(?i)^--?[a-z0-9_-]*(key|token|secret|password|passwd|auth|cookie)[a-z0-9_-]*$`)
	cmdSecretValue = regexp.MustCompile(`\b(crsr|sk|ghp|gho|xox[abp])[_-][A-Za-z0-9_-]{8,}`)
)

// redactCmdSecrets hides the value of any secret-looking flag and any known token in a command line.
func redactCmdSecrets(cmd string) string {
	f := strings.Fields(cmd)
	for i := 0; i < len(f); i++ {
		if k, _, ok := strings.Cut(f[i], "="); ok && cmdSecretFlag.MatchString(k) {
			f[i] = k + "=<redacted>"
		} else if cmdSecretFlag.MatchString(f[i]) && i+1 < len(f) {
			f[i+1] = "<redacted>"
			i++
		}
	}
	return cmdSecretValue.ReplaceAllString(strings.Join(f, " "), "<redacted>")
}

func cursorAgentTitle(cmd string) string {
	// Take the prompt argument if present (last quoted string), else binary name.
	cmd = strings.TrimSpace(cmd)
	if idx := strings.LastIndexByte(cmd, '"'); idx > 0 {
		// crude: pick the trailing quoted segment if the command has one
		start := strings.LastIndexByte(cmd[:idx], '"')
		if start >= 0 && start < idx {
			return cmd[start+1 : idx]
		}
	}
	return "cursor-agent"
}

// procCwd uses lsof to read a process's working directory. Slow-ish (~30ms)
// but only invoked when a new pid is seen, and cursor-agent processes are
// rare so the cost is bounded.
func procCwd(pid int) string {
	out, err := exec.Command("lsof", "-a", "-d", "cwd", "-Fn", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n") {
			return strings.TrimPrefix(line, "n")
		}
	}
	return ""
}
