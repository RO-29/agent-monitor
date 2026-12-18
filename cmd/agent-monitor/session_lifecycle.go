package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	sessionEndWait    = 10 * time.Second
	sessionEndCtrlC   = 3 * time.Second
	sessionEndPoll    = 250 * time.Millisecond
	sessionInterrupt  = 600 * time.Millisecond
	errSessionNotLive = errors.New("this session has no running agent")
)

// agentPidOf is the pid of the agent that owns a session's terminal, or 0.
func agentPidOf(id string) int {
	if h := hostForSession(id); h != nil && h.AgentPid > 0 {
		return h.AgentPid
	}
	if paneRegistry != nil {
		if reg := paneRegistry.Get(id); reg != nil && reg.Pid > 0 {
			return reg.Pid
		}
	}
	if s := store.Get(id); s != nil {
		return s.Pid
	}
	return 0
}

func waitPidGone(pid int, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(sessionEndPoll) {
		if !pidAlive(pid) {
			return true
		}
	}
	return !pidAlive(pid)
}

// endSession stops a running turn, types /exit, and presses Ctrl-C twice if the agent is still there.
func endSession(id string) (bool, int, error) {
	s := store.Get(id)
	if s == nil {
		return false, http.StatusNotFound, errors.New("session not found")
	}
	if !lifecycleAgent(s) || isClaudeDesktopSession(id) {
		return false, http.StatusBadRequest, errors.New("only Claude Code, Codex, Cursor CLI, OpenCode and Pi sessions can be ended here")
	}
	defer cliLock(id)()
	pid := agentPidOf(id)
	_, code, err := withTerminal(id, func(t string) error {
		scr, err := targetCapture(t, 0, true)
		if err != nil {
			return err
		}
		if panePromptOpen(scr) {
			return errPromptOpen
		}
		// Read the colours too: a dim suggestion in the box is not a draft.
		if col, err := targetCapture(t, 0, false); err == nil {
			scr = dropDim(col)
		}
		if boxDraftFor(s.Tool, scr) {
			return errBoxDraft
		}
		if s.State == StateRunning {
			if err := targetKeys(t, []string{"Escape"}); err != nil {
				return err
			}
			time.Sleep(sessionInterrupt)
		}
		if s.Tool == ToolCodex {
			return sendCodexTargetText(t, "/exit")
		}
		return targetText(t, "/exit", true)
	})
	if errors.Is(err, errPromptOpen) || errors.Is(err, errBoxDraft) {
		return false, statusRefused, err
	}
	if err != nil {
		if code == 0 {
			code = http.StatusBadGateway
		}
		return false, code, err
	}
	if pid <= 0 {
		return false, http.StatusAccepted, nil // sent; no pid to watch
	}
	if waitPidGone(pid, sessionEndWait) {
		store.SetState(s.Tool, s.SessionID, StateCompleted, "ended from agent-monitor")
		return true, http.StatusOK, nil
	}
	_, _, _ = readTerminal(id, func(t string) error { return targetKeys(t, []string{"C-c", "C-c"}) })
	if waitPidGone(pid, sessionEndCtrlC) {
		store.SetState(s.Tool, s.SessionID, StateCompleted, "ended from agent-monitor")
		return true, http.StatusOK, nil
	}
	return false, http.StatusAccepted, nil
}

var (
	errPromptOpen = errors.New("a prompt is open in the terminal; answer or dismiss it first")
	errBoxDraft   = errors.New("the terminal's input box holds a draft; send or clear it first")
)

// boxDraft is true when Claude's input box holds typed text (not empty, not its "Try ..." placeholder).
func boxDraft(screen string) bool {
	return boxDraftFor(ToolClaude, screen)
}

func boxDraftFor(tool Tool, screen string) bool {
	return draftOfFor(tool, screen) != ""
}

// cursorCLIChat is a Cursor chat of the cursor-agent CLI; desktop chats (state.vscdb or Grok Build) cannot be resumed by it.
func cursorCLIChat(s *Session) bool {
	return s != nil && s.Tool == ToolCursor && s.Entrypoint != "grok-build" && !isCursorDesktopPath(s.TranscriptPath) && cursorChatExists(s.SessionID)
}

func lifecycleAgent(s *Session) bool {
	return s.Tool == ToolClaude || s.Tool == ToolCodex || s.Tool == ToolOpencode || s.Tool == ToolPi || cursorCLIChat(s)
}

// sanitizeResumePermissionMode keeps only Claude CLI permission modes accepted by terminalFlags.
func sanitizeResumePermissionMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case "acceptEdits", "plan", "auto":
		return strings.TrimSpace(mode)
	default:
		return ""
	}
}

// resumeSession starts a hosted terminal that resumes an ended CLI or idle Claude Desktop session.
func resumeSession(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
	s := store.Get(id)
	if s == nil {
		return nil, http.StatusNotFound, errors.New("session not found")
	}
	if !lifecycleAgent(s) {
		return nil, http.StatusBadRequest, errors.New("only Claude Code, Codex, Cursor CLI, OpenCode and Pi sessions can be resumed here")
	}
	resumeID := s.SessionID
	if isClaudeDesktopSession(id) {
		meta := claudeDesktopMeta(s.SessionID)
		if meta == nil || strings.TrimSpace(meta.CLISessionID) == "" {
			return nil, http.StatusBadRequest, errors.New("this Claude Desktop session has no CLI session id to resume")
		}
		if claudeDeskSessionRunning(s.SessionID) {
			return nil, http.StatusConflict, errors.New("this Claude Desktop session is still running")
		}
		resumeID = strings.TrimSpace(meta.CLISessionID)
	} else {
		switch s.State { // a session with no host or pane has no pid; its state is the only sign it runs
		case StateRunning, StateAwaitingInput, StateAwaitingPermission, StateIdle:
			return nil, http.StatusConflict, errors.New("this session looks active; exit it in its terminal or end it first")
		}
	}
	if s.Tool == ToolOpencode && opencodeWatchedActive(id) {
		return nil, http.StatusConflict, errors.New("this OpenCode session still runs over HTTP")
	}
	if pid := agentPidOf(id); (pid > 0 && pidAlive(pid)) || hostForSession(id) != nil {
		return nil, http.StatusConflict, errors.New("this session still runs in a terminal; open it there or end it first")
	}
	// Only a driven agent that runs now blocks; an idle or closed thread hands over to the terminal.
	if d := orchDrivenFor([]string{id}); d != "" && orchMgr.procAlive(d) {
		return nil, http.StatusConflict, errors.New("this session continues in an agent-monitor thread; open that thread")
	}
	if startingResumeFor(id) {
		return nil, http.StatusConflict, errors.New("a terminal for this session is starting; answer its question on this page or in that terminal")
	}
	if o := liveSessionOwner(id); o != nil {
		where := "another terminal"
		if o.Tmux != "" {
			where = "tmux session " + o.Tmux
		}
		return nil, http.StatusConflict, errors.New("this session already runs in " + where + "; open it there")
	}
	if st, err := os.Stat(s.Cwd); s.Cwd == "" || err != nil || !st.IsDir() {
		return nil, http.StatusConflict, errors.New("the session's folder no longer exists")
	}
	codeMode := s.Tool == ToolClaude && transcriptCodeMode(s.TranscriptPath)
	perm := ""
	if s.Tool == ToolClaude {
		perm = sanitizeResumePermissionMode(transcriptPermissionMode(s.TranscriptPath))
	}
	started, err := startTerminal(terminalStart{Agent: string(s.Tool), Cwd: s.Cwd, Prompt: prompt, Attachments: attachments, Resume: resumeID, PermissionMode: perm, CodeMode: codeMode, Origin: firstOf(origin...)})
	if err != nil {
		var bad errTerminalBadRequest
		if errors.As(err, &bad) {
			return nil, http.StatusBadRequest, err
		}
		return nil, http.StatusInternalServerError, err
	}
	hostResumes.Store(started.HostID, id)
	return started, http.StatusCreated, nil
}

func registerSessionLifecycleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/session/end/{id}", func(w http.ResponseWriter, r *http.Request) {
		ended, code, err := endSession(r.PathValue("id"))
		if err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		writeJSONStatus(w, code, map[string]any{"ok": true, "ended": ended})
	})
	mux.HandleFunc("POST /api/session/resume/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Prompt      string   `json:"prompt"`
			Attachments []string `json:"attachments"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
				return
			}
		}
		if denyBang(w, r, in.Prompt) {
			return
		}
		started, code, err := resumeSession(r.PathValue("id"), in.Prompt, in.Attachments, requestOrigin(r))
		if err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		writeJSONStatus(w, code, map[string]any{"ok": true, "terminal": started})
	})
}
