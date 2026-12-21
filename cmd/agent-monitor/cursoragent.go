package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cursor-agent CLI processes join their ~/.cursor/chats session when evidence exists,
// or surface as pid rows until joined or exited.

var (
	cursorAgentMu      sync.Mutex
	cursorAgentSession = map[int]string{} // pid -> id of its pid-N row
	cursorAgentChat    = map[int]string{} // pid -> chat id it was joined to
	cursorAgentPrint   = map[int]bool{}   // pid -> true when launched in -p / --print mode
	cursorAgentWakeCh  = make(chan struct{}, 1)
)

func cursorAgentHasUnjoined() bool {
	cursorAgentMu.Lock()
	n := len(cursorAgentSession)
	cursorAgentMu.Unlock()
	return n > 0
}

func cursorAgentIsRunningPrintPid(pid int) bool {
	if pid <= 0 {
		return false
	}
	cursorAgentMu.Lock()
	ok := cursorAgentPrint[pid]
	cursorAgentMu.Unlock()
	return ok
}

func cursorAgentPrintSnapshot() map[string]bool {
	cursorAgentMu.Lock()
	defer cursorAgentMu.Unlock()
	if len(cursorAgentPrint) == 0 {
		return nil
	}
	out := make(map[string]bool, len(cursorAgentPrint))
	for pid := range cursorAgentPrint {
		if chat := cursorAgentChat[pid]; chat != "" {
			out[chat] = true
		}
	}
	return out
}

func wakeCursorAgentScan() {
	select {
	case cursorAgentWakeCh <- struct{}{}:
	default:
	}
}

func startCursorAgentAdapter(s *Store) {
	tick := func() { cursorAgentScan(s) }
	tick()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				tick()
			case <-cursorAgentWakeCh:
				tick()
			}
		}
	}()
}

func cursorAgentScan(s *Store) {
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,etime=,command=").Output()
	if err != nil {
		return
	}
	chatsRoot := filepath.Join(homeDir(), ".cursor", "chats")
	var procs []cursorProc
	var pids []int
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
		printMode, _, ws, _, _ := parseCursorAgentCmd(cmd)
		pids = append(pids, pid)
		procs = append(procs, cursorProc{
			Pid:       pid,
			Cmd:       cmd,
			Workspace: ws,
			PrintMode: printMode,
			Started:   time.Now().Add(-parseEtime(f[2])).UnixMilli(),
		})
	}
	if len(pids) > 0 {
		cwds, openChats := procCwdAndOpenChats(pids, chatsRoot)
		for i := range procs {
			p := &procs[i]
			p.Cwd = cwds[p.Pid]
			if p.Workspace != "" && !filepath.IsAbs(p.Workspace) && p.Cwd != "" {
				p.Workspace = filepath.Clean(filepath.Join(p.Cwd, p.Workspace))
			}
			p.OpenChats = openChats[p.Pid]
		}
	}
	cursorAgentApply(s, procs, ppids, chatsRoot)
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
		if !p.PrintMode || p.Workspace == "" {
			pm, _, wsFlag, _, _ := parseCursorAgentCmd(p.Cmd)
			if !p.PrintMode {
				p.PrintMode = pm
			}
			if p.Workspace == "" {
				p.Workspace = wsFlag
			}
		}
		ws := cursorProcWorkspace(p)
		if chat := joined[pid]; chat != "" {
			cursorAgentChat[pid] = chat
			if p.PrintMode {
				cursorAgentPrint[pid] = true
			} else {
				delete(cursorAgentPrint, pid)
			}
			if rowID, ok := cursorAgentSession[pid]; ok {
				s.Remove(ToolCursorAgent, rowID)
				delete(cursorAgentSession, pid)
			}
			row := s.Get(sid(ToolCursor, chat))
			if row == nil || row.Pid != pid {
				in := UpsertInput{
					Tool: ToolCursor, SessionID: chat, Pid: pid, HasPid: true,
					State: StateRunning, HasState: true, PreserveAwaitingPermission: true,
					EventKind: "process-join",
				}
				if row == nil || row.Cwd == "" {
					in.Cwd, in.HasCwd = ws, ws != ""
				}
				if row == nil || row.Title == "" || row.Title == "New Agent" {
					if title := cursorAgentTitle(p.Cmd); title != "" && title != "cursor-agent" {
						in.Title, in.HasTitle = title, true
					}
				}
				s.Upsert(in)
			} else if p.PrintMode && row.State != StateRunning && row.State != StateAwaitingPermission && row.State != StateCompleted {
				s.Upsert(UpsertInput{
					Tool: ToolCursor, SessionID: chat, Pid: pid, HasPid: true,
					State: StateRunning, HasState: true, PreserveAwaitingPermission: true, PreserveCompleted: true,
					EventKind: "process-tick",
				})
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
			Cwd: ws, HasCwd: ws != "",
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
			delete(cursorAgentPrint, pid)
		}
	}
	for pid, chat := range cursorAgentChat {
		if live[pid] {
			continue
		}
		if row := s.Get(sid(ToolCursor, chat)); row != nil && row.Pid == pid {
			s.Upsert(UpsertInput{
				Tool: ToolCursor, SessionID: chat, Pid: 0, HasPid: true,
				State: StateCompleted, HasState: true, EventKind: "process-exit",
			})
		}
		delete(cursorAgentChat, pid)
		delete(cursorAgentPrint, pid)
	}
}

var cursorAgentValueFlags = map[string]bool{
	"--mode":           true,
	"--model":          true,
	"--api-key":        true,
	"--resume":         true,
	"--new-session-id": true,
	"--workspace":      true,
	"--output-format":  true,
	"-C":               true,
	"--cwd":            true,
	"--max-turns":      true,
	"--endpoint":       true,
	"--config":         true,
	"--header":         true,
	"--sandbox":        true,
}

func parseCursorAgentCmd(cmd string) (printMode, infoFlag bool, workspace, resumeID string, pos []string) {
	f := strings.Fields(cmd)
	if len(f) <= 1 {
		return false, false, "", "", nil
	}
	skipNext := ""
	endOpts := false
	for _, a := range f[1:] {
		if skipNext != "" {
			v := strings.Trim(a, `"'`)
			switch skipNext {
			case "--workspace", "-C", "--cwd":
				workspace = v
			case "--resume", "--new-session-id":
				if resumeID == "" && terminalResumePattern.MatchString(v) {
					resumeID = v
				}
			}
			skipNext = ""
			continue
		}
		if endOpts || len(pos) > 0 {
			pos = append(pos, a)
			continue
		}
		if a == "--" {
			endOpts = true
			continue
		}
		switch a {
		case "--version", "-v", "-V", "--help", "-h":
			infoFlag = true
			continue
		case "-p", "--print":
			printMode = true
			continue
		}
		if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(k, "-") {
			v = strings.Trim(v, `"'`)
			switch k {
			case "--workspace", "-C", "--cwd":
				workspace = v
			case "--resume", "--new-session-id":
				if resumeID == "" && terminalResumePattern.MatchString(v) {
					resumeID = v
				}
			}
			continue
		}
		if cursorAgentValueFlags[a] || cmdSecretFlag.MatchString(a) {
			skipNext = a
			continue
		}
		if strings.HasPrefix(a, "-") || strings.HasSuffix(a, ".js") {
			continue
		}
		pos = append(pos, a)
	}
	return printMode, infoFlag, workspace, resumeID, pos
}

func isBlockedCursorAgentPath(s string) bool {
	return strings.Contains(s, "anysphere.cursor-agent-worker") ||
		strings.Contains(s, "Cursor.app") ||
		strings.Contains(s, "Grok Build.app")
}

// cursorAgentMatches is true only for a cursor-agent CLI run, excluding workers and helper subcommands.
func cursorAgentMatches(cmd string) bool {
	f := strings.Fields(cmd)
	if len(f) == 0 || filepath.Base(f[0]) != "cursor-agent" || isBlockedCursorAgentPath(f[0]) {
		return false
	}
	for _, a := range f[1:] {
		if strings.HasSuffix(a, ".js") {
			if isBlockedCursorAgentPath(a) {
				return false
			}
			continue
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
	}
	printMode, infoFlag, _, _, pos := parseCursorAgentCmd(cmd)
	if infoFlag {
		return false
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
	// ps drops quotes, so a prompt like "update the README" also starts with a word: only a lone non-print word is a subcommand.
	if !printMode && len(pos) == 1 {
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
	// Redact secret flags before parsing so unrecognized secret-bearing flags never leak values into titles.
	_, _, _, _, pos := parseCursorAgentCmd(redactCmdSecrets(cmd))
	if len(pos) > 0 {
		prompt := strings.TrimSpace(strings.Join(pos, " "))
		if title := clipString(cursorPromptTitle(prompt), 80); title != "" {
			return title
		}
	}
	return "cursor-agent"
}

// extractCursorChatIDFromOpenPath returns the non-subagent chat UUID for an open store.db/WAL path under chatsRoot.
func extractCursorChatIDFromOpenPath(path string, chatRoots []string) string {
	clean := filepath.Clean(path)
	for _, root := range chatRoots {
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(root, clean)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) < 3 {
			continue
		}
		hash, chatID, file := parts[0], parts[1], parts[2]
		if len(hash) != 32 || !terminalResumePattern.MatchString(chatID) {
			continue
		}
		if file != "store.db" && file != "store.db-wal" && file != "store.db-shm" {
			continue
		}
		chatDir := filepath.Join(root, hash, chatID)
		if cursorIsSubagentChat(chatDir, filepath.Join(chatDir, "store.db")) {
			return ""
		}
		return chatID
	}
	return ""
}

// parseLsofCwdAndChats parses `lsof -Fn` output for per-pid cwd and open ~/.cursor/chats store.db UUIDs.
func parseLsofCwdAndChats(out string, chatsRoot string) (map[int]string, map[int][]string) {
	cwds := map[int]string{}
	openChats := map[int][]string{}
	seenChat := map[int]map[string]bool{}
	roots := []string{filepath.Clean(chatsRoot)}
	if eval, err := filepath.EvalSymlinks(chatsRoot); err == nil && eval != "" && eval != roots[0] {
		roots = append(roots, filepath.Clean(eval))
	}
	curPid := 0
	curFD := ""
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			pid, err := strconv.Atoi(strings.TrimSpace(line[1:]))
			if err == nil {
				curPid = pid
				curFD = ""
			}
		case 'f':
			curFD = strings.TrimSpace(line[1:])
		case 'n':
			if curPid <= 0 {
				continue
			}
			name := line[1:]
			if curFD == "cwd" {
				cwds[curPid] = name
			} else if chatID := extractCursorChatIDFromOpenPath(name, roots); chatID != "" {
				if seenChat[curPid] == nil {
					seenChat[curPid] = map[string]bool{}
				}
				if !seenChat[curPid][chatID] {
					seenChat[curPid][chatID] = true
					openChats[curPid] = append(openChats[curPid], chatID)
				}
			}
		}
	}
	return cwds, openChats
}

// procCwdAndOpenChats runs one lsof pass for all live cursor-agent pids to get both cwd and open store.db paths.
func procCwdAndOpenChats(pids []int, chatsRoot string) (map[int]string, map[int][]string) {
	if len(pids) == 0 {
		return map[int]string{}, map[int][]string{}
	}
	ps := make([]string, 0, len(pids))
	for _, p := range pids {
		ps = append(ps, strconv.Itoa(p))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-Fn", "-p", strings.Join(ps, ",")).Output()
	if err != nil && len(out) == 0 {
		return map[int]string{}, map[int][]string{}
	}
	return parseLsofCwdAndChats(string(out), chatsRoot)
}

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
