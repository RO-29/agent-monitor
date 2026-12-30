package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

// orchWatched is the watched session that Continue here takes over.
type orchWatched struct {
	Agent           string
	NativeID        string
	CLISessionID    string
	Cwd             string
	Title           string
	Model           string
	Live            bool
	Transcript      string
	SessionID       string
	Desktop         bool
	FromDriven      bool
	WorktreeRemoved bool
}

// lookupWatched resolves a watched v3 thread or session id to its newest session.
func lookupWatched(id string) (*orchWatched, error) {
	if raw, ok := strings.CutPrefix(id, "claude-desk:"); ok && raw != "" {
		w := &orchWatched{Agent: string(ToolClaude), NativeID: raw, SessionID: sid(ToolClaude, raw), Desktop: true}
		if store != nil {
			if s := store.Get(w.SessionID); s != nil {
				w.Cwd = s.Cwd
				w.Title = firstOf(s.Title, firstLine(s.FirstMessage))
				w.Model = s.Model
				w.Transcript = s.TranscriptPath
			}
		}
		if m := claudeDesktopMeta(raw); m != nil {
			w.Cwd = firstOf(w.Cwd, m.Cwd)
			w.Title = firstOf(w.Title, m.Title)
			w.Model = firstOf(w.Model, m.Model)
			w.CLISessionID = strings.TrimSpace(m.CLISessionID)
		}
		w.Cwd = repairClaudeCwd(w.Cwd, w.Transcript)
		if claudeDeskSessionRunning(raw) {
			w.Live = true
		}
		if w.Cwd == "" && w.Title == "" && w.Model == "" && claudeDesktopMeta(raw) == nil {
			return nil, errOrchNotFound
		}
		return w, nil
	}
	if store == nil {
		return nil, errOrchNotFound
	}
	v := loadThreads()
	t := v.thread(id)
	var sidStr string
	var s *Session
	var sessions []string
	var tCwd, tTitle, tModel string
	if t != nil && len(t.Sessions) > 0 {
		sidStr = t.Sessions[len(t.Sessions)-1]
		s = v.byID[sidStr]
		sessions = t.Sessions
		tCwd, tTitle, tModel = t.Cwd, t.Title, t.Model
	} else if direct := store.Get(id); direct != nil {
		sidStr = direct.ID
		s = direct
		sessions = []string{direct.ID}
		tCwd, tTitle, tModel = direct.Cwd, direct.Title, direct.Model
	} else {
		return nil, errOrchNotFound
	}
	agent, native, ok := strings.Cut(sidStr, ":")
	if !ok {
		return nil, orchBadRequest("invalid session id")
	}
	desktop := false
	switch Tool(agent) {
	case ToolClaude:
		desktop = isClaudeDesktopSession(sidStr)
	case ToolCodex:
	case ToolCursor:
		desktop = !cursorCLIChat(s)
	case ToolCursorAgent:
		agent = string(ToolCursor)
	default:
		if agent == "" {
			return nil, orchBadRequest("invalid session id")
		}
	}
	w := &orchWatched{Agent: agent, NativeID: native, SessionID: sidStr, Cwd: tCwd, Title: tTitle, Model: tModel, Desktop: desktop}
	if s != nil {
		w.Cwd = firstOf(s.Cwd, w.Cwd)
		w.Title = firstOf(tTitle, s.Title, firstLine(s.FirstMessage))
		w.Transcript = s.TranscriptPath
	}
	if Tool(agent) == ToolClaude && desktop {
		if m := claudeDesktopMeta(native); m != nil {
			w.CLISessionID = strings.TrimSpace(m.CLISessionID)
			w.Cwd = firstOf(w.Cwd, m.Cwd)
			w.Title = firstOf(w.Title, m.Title)
			w.Model = firstOf(w.Model, m.Model)
		}
		if claudeDeskSessionRunning(native) {
			w.Live = true
		}
	}
	if Tool(agent) == ToolClaude {
		w.Cwd = repairClaudeCwd(w.Cwd, w.Transcript)
	}
	for _, id2 := range sessions {
		if sessionLive(v.byID[id2], id2) {
			w.Live = true
		}
	}
	return w, nil
}

// errContinueInTerminal: a Code Mode session cannot run under -p, so it resumes in a terminal instead.
var errContinueInTerminal = errors.New("code mode session resumes in a terminal")

// transcriptCodeMode is true when Claude recorded the session as started in Code Mode.
func transcriptCodeMode(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 4<<20))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		if b := sc.Bytes(); bytes.Contains(b, []byte(`"type":"repl-mode"`)) {
			return bytes.Contains(b, []byte(`"replMode":true`))
		}
	}
	return false
}

var transcriptPermPattern = regexp.MustCompile(`"permissionMode":"(acceptEdits|plan|auto|default|manual|bypassPermissions|dontAsk)"`)

// transcriptPermissionMode is the last permission mode Claude recorded, for a resume flag; "" when none applies.
func transcriptPermissionMode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const tail = 2 << 20
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		_, _ = f.Seek(st.Size()-tail, io.SeekStart)
	}
	b, _ := io.ReadAll(io.LimitReader(f, tail))
	all := transcriptPermPattern.FindAllSubmatch(b, -1)
	if len(all) == 0 {
		return ""
	}
	switch m := string(all[len(all)-1][1]); m {
	case "acceptEdits", "plan", "auto", "bypassPermissions", "dontAsk", "manual":
		return m
	case "default":
		return "manual"
	}
	return ""
}

// sessionLive is true when a CLI process still owns the session: a live pid, a pane, or a recent active state.
func sessionLive(s *Session, storeID string) bool {
	if s != nil && s.Pid > 0 && pidAlive(s.Pid) {
		return true
	}
	if paneRegistry != nil {
		if reg := paneRegistry.Get(storeID); reg != nil && reg.PaneID != "" && (reg.Pid == 0 || pidAlive(reg.Pid)) {
			return true
		}
	}
	if s == nil {
		return false
	}
	switch s.State {
	case StateRunning, StateAwaitingPermission, StateAwaitingInput:
		return true
	}
	return false
}

type orchContinue struct {
	ExpectedPrompt *string `json:"expectedPrompt,omitempty"`
	SessionID      string  `json:"sessionId"`
	Cwd            string  `json:"cwd,omitempty"`
	Prompt         string  `json:"prompt,omitempty"`
	FollowUp       string  `json:"followUp,omitempty"`
	TargetAgent    string  `json:"targetAgent,omitempty"`
	Model          string  `json:"model,omitempty"`
	Mode           string  `json:"mode,omitempty"`
	PermissionMode string  `json:"permissionMode,omitempty"`
}

func (m *OrchManager) handoffSourceItems(w *orchWatched) []*OItem {
	if w.FromDriven && w.SessionID != "" {
		if det, err := m.store.ThreadDetail(w.SessionID); err == nil && det != nil {
			out := make([]*OItem, 0, len(det.Items))
			for i := range det.Items {
				it := det.Items[i]
				out = append(out, &it)
			}
			return out
		}
		return nil
	}
	switch {
	case w.Agent == string(ToolCursor) && w.Desktop:
		items, _, _ := cursorReadItems(firstOf(w.SessionID, sid(ToolCursor, w.NativeID)), firstOf(w.Transcript, cursorDeskPrefix+w.NativeID))
		return items
	case w.Agent == string(ToolCursor) && w.Transcript != "":
		items, _, _ := cursorTranscriptItems(firstOf(w.SessionID, sid(ToolCursor, w.NativeID)), w.Transcript)
		return items
	case w.Agent == string(ToolOpencode) && w.Transcript != "":
		items, _, _ := opencodeItemsFor(firstOf(w.SessionID, sid(ToolOpencode, w.NativeID)), w.Transcript)
		return items
	case w.Agent == string(ToolPi) && w.Transcript != "":
		items, _, _ := piItemsFor(firstOf(w.SessionID, sid(ToolPi, w.NativeID)), w.Transcript)
		return items
	default:
		ref := watchedRef{
			ID:       firstOf(w.SessionID, sid(Tool(w.Agent), w.NativeID)),
			Tool:     Tool(w.Agent),
			RawID:    w.NativeID,
			Path:     w.Transcript,
			Cwd:      w.Cwd,
			Model:    w.Model,
			Resolved: w.Transcript != "" || w.SessionID != "",
		}
		if wi, err := watchedItemsFor(ref, 0, 0); err == nil && wi != nil && len(wi.Items) > 0 {
			out := make([]*OItem, 0, len(wi.Items))
			for _, it := range wi.Items {
				if it != nil {
					out = append(out, it)
				}
			}
			return out
		}
		if store != nil && ref.ID != "" {
			if sess := store.Get(ref.ID); sess != nil {
				if det := buildSessionDetail(sess); det != nil && len(det.Messages) > 0 {
					var out []*OItem
					for _, msg := range det.Messages {
						kind := "agent"
						if msg.Role == "user" {
							kind = "user"
						}
						if strings.TrimSpace(msg.Text) != "" {
							out = append(out, &OItem{Kind: kind, Text: msg.Text})
						}
					}
					return out
				}
			}
		}
	}
	return nil
}

func handoffGitSummary(cwd string) (repo, branch string, changed []string) {
	if cwd == "" {
		return "", "", nil
	}
	root := gitTop(cwd)
	if root == "" {
		return "", "", nil
	}
	repo, branch = gitInfo(root)
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	out, err := git(ctx, root, "status", "--porcelain")
	if err != nil || out == "" {
		return repo, branch, nil
	}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		changed = append(changed, ln)
		if len(changed) >= 25 {
			break
		}
	}
	return repo, branch, changed
}

// buildCrossAgentHandoff builds a bounded prompt carrying recent turns, cwd, repo, and changed files.
func (m *OrchManager) buildCrossAgentHandoff(w *orchWatched, cwd, followUp string) string {
	const maxContextChars = 10000
	var b strings.Builder
	title := firstOf(strings.TrimSpace(w.Title), w.NativeID, w.SessionID)
	fmt.Fprintf(&b, "Continued from a %s session (%s).\n", firstOf(w.Agent, "previous"), title)
	if cwd != "" {
		fmt.Fprintf(&b, "Working directory: %s\n", cwd)
	}
	if w.Cwd != "" && (cwd == "" || !sameDir(w.Cwd, cwd)) {
		fmt.Fprintf(&b, "Original session directory: %s\n", w.Cwd)
	}
	if repo, branch, changed := handoffGitSummary(cwd); repo != "" || branch != "" || len(changed) > 0 {
		if repo != "" {
			fmt.Fprintf(&b, "Repository: %s", repo)
			if branch != "" {
				fmt.Fprintf(&b, " (branch: %s)", branch)
			}
			b.WriteByte('\n')
		}
		if len(changed) > 0 {
			b.WriteString("Changed files:\n")
			for _, f := range changed {
				b.WriteString("  " + f + "\n")
			}
		}
	}
	items := m.handoffSourceItems(w)
	type turn struct{ role, text string }
	var turns []turn
	for _, it := range items {
		if it == nil {
			continue
		}
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		switch it.Kind {
		case "user":
			turns = append(turns, turn{"User", clipString(text, 1200)})
		case "agent":
			turns = append(turns, turn{"Assistant", clipString(text, 1600)})
		}
	}
	if len(turns) > 12 {
		turns = turns[len(turns)-12:]
	}
	if len(turns) > 0 {
		var body strings.Builder
		for _, tr := range turns {
			line := fmt.Sprintf("[%s]: %s\n\n", tr.role, tr.text)
			if body.Len()+len(line) > maxContextChars {
				break
			}
			body.WriteString(line)
		}
		if body.Len() > 0 {
			b.WriteString("\nRecent conversation:\n")
			b.WriteString(strings.TrimSpace(body.String()))
			b.WriteString("\n")
		}
	}
	b.WriteString("\n")
	if strings.TrimSpace(followUp) != "" {
		b.WriteString(strings.TrimSpace(followUp))
	} else {
		b.WriteString("Review the context above, summarize the current status, and continue.")
	}
	return b.String()
}

type resolvedContinue struct {
	in             orchContinue
	w              *orchWatched
	cwd            string
	destAgent      string
	nativeResume   bool
	resumeNativeID string
	permMode       string
	approvalPolicy string
	sandbox        string
	userPrompt     string
}

// continueBypassParams maps trimmed bypass aliases onto the fields checked by denyNoApprovals.
func continueBypassParams(rawMode string) (policy, mode, sandbox string) {
	m := strings.TrimSpace(rawMode)
	switch strings.ToLower(m) {
	case "auto", "full-auto":
		return "never", "auto", ""
	case "never":
		return "never", m, ""
	case "bypasspermissions", "yolo":
		return "", "bypassPermissions", ""
	case "dontask":
		return "", "dontAsk", ""
	case "danger-full-access":
		return "", m, "danger-full-access"
	default:
		return "", m, ""
	}
}

func (m *OrchManager) resolveContinue(in orchContinue) (*resolvedContinue, error) {
	if strings.TrimSpace(in.SessionID) == "" {
		return nil, orchBadRequest("sessionId is required")
	}
	target := strings.TrimSpace(in.TargetAgent)
	if target == string(ToolCursorAgent) {
		target = string(ToolCursor)
	}
	permMode := firstOf(strings.TrimSpace(in.Mode), strings.TrimSpace(in.PermissionMode))
	userPrompt := firstOf(strings.TrimSpace(in.FollowUp), strings.TrimSpace(in.Prompt))

	w, err := m.watched(in.SessionID)
	if errors.Is(err, errOrchNotFound) {
		if src, terr := m.store.Thread(in.SessionID); terr == nil {
			srcCwd := src.Cwd
			wtRemoved := false
			if src.Worktree != nil {
				if src.Worktree.Removed {
					wtRemoved = true
				} else if src.Worktree.Path != "" {
					srcCwd = src.Worktree.Path
				}
			}
			w = &orchWatched{
				Agent:           src.Agent,
				NativeID:        src.NativeID,
				Cwd:             srcCwd,
				Title:           src.Title,
				Model:           src.Model,
				SessionID:       src.ID,
				Desktop:         true,
				FromDriven:      true,
				WorktreeRemoved: wtRemoved,
			}
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	if Tool(w.Agent) == ToolClaude {
		w.Cwd = repairClaudeCwd(w.Cwd, w.Transcript)
	}

	cwd := w.Cwd
	cwdChanged := false
	if strings.TrimSpace(in.Cwd) != "" {
		reqCwd, verr := validateExistingDir(in.Cwd)
		if verr != nil {
			return nil, verr
		}
		cwdChanged = w.Cwd == "" || w.WorktreeRemoved || !sameDir(reqCwd, w.Cwd)
		cwd = reqCwd
	} else if w.WorktreeRemoved {
		return nil, orchBadRequest("cwd does not exist: " + w.Cwd)
	}

	destAgent := firstOf(target, w.Agent)
	claudeDeskNative := w.Agent == string(ToolClaude) && w.Desktop && !w.FromDriven && !w.Live && w.CLISessionID != "" &&
		(target == "" || target == string(ToolClaude))
	// Changing working directory drops native --resume so the new thread receives a handoff prompt.
	nativeResume := !cwdChanged && (claudeDeskNative || ((target == "" || target == w.Agent) && !w.Desktop && !w.FromDriven &&
		(w.Agent == string(ToolClaude) || w.Agent == string(ToolCodex) || w.Agent == string(ToolCursor) ||
			w.Agent == string(ToolOpencode) || w.Agent == string(ToolPi))))
	resumeNativeID := w.NativeID
	if claudeDeskNative {
		resumeNativeID = w.CLISessionID
	}

	res := &resolvedContinue{
		in:             in,
		w:              w,
		cwd:            cwd,
		destAgent:      destAgent,
		nativeResume:   nativeResume,
		resumeNativeID: resumeNativeID,
		permMode:       permMode,
		userPrompt:     userPrompt,
	}
	if destAgent == "codex" && permMode != "" {
		ap, sb, _, pm, cerr := codexModeSettings(permMode)
		if cerr != nil {
			return nil, cerr
		}
		res.approvalPolicy = ap
		res.sandbox = sb
		res.permMode = pm
	}
	return res, nil
}

// Continue returns the driven thread for a watched session, creating it or synthesizing a cross-agent handoff.
func (m *OrchManager) Continue(in orchContinue) (*OThread, bool, error) {
	res, err := m.resolveContinue(in)
	if err != nil {
		return nil, false, err
	}
	return m.continueResolved(res)
}

func (m *OrchManager) continueResolved(res *resolvedContinue) (*OThread, bool, error) {
	in, w := res.in, res.w
	destAgent, permMode, userPrompt := res.destAgent, res.permMode, res.userPrompt

	if res.nativeResume && in.ExpectedPrompt != nil && *in.ExpectedPrompt != userPrompt {
		return nil, false, orchConflict("The resume prompt changed. Preview it again.")
	}
	if !res.nativeResume {
		cwd := firstOf(res.cwd, homeDir())
		create := orchCreate{
			Agent:          destAgent,
			Cwd:            cwd,
			Model:          in.Model,
			PermissionMode: permMode,
			ApprovalPolicy: res.approvalPolicy,
			Sandbox:        res.sandbox,
		}
		th, err := m.newThread(create, "")
		if err != nil {
			return nil, false, err
		}
		if destAgent == "codex" && create.PermissionMode != "" {
			th.PermissionMode = create.PermissionMode
		}
		handoff := m.buildCrossAgentHandoff(w, th.Cwd, userPrompt)
		if in.ExpectedPrompt != nil && *in.ExpectedPrompt != handoff {
			return nil, false, orchConflict("The context changed. Preview it again.")
		}
		th.Title = firstOf(orchTitle(w.Title), orchTitle(userPrompt))
		if err := m.insertThread(th); err != nil {
			return nil, false, err
		}

		if _, err := m.Send(th.ID, handoff); err != nil {
			return nil, true, err
		}
		out, err := m.store.Thread(th.ID)
		return out, true, err
	}

	// A Resume terminal that has not started its agent yet is not in the process scan.
	if startingResumeFor(in.SessionID) {
		return nil, false, orchConflict("live")
	}
	created := false
	nativeID := firstOf(res.resumeNativeID, w.NativeID)
	id := m.DrivenID(nativeID)
	if id == "" {
		if w.Live {
			return nil, false, orchConflict("live")
		}
		cwd, verr := validateExistingDir(res.cwd)
		if verr != nil {
			return nil, false, verr
		}
		res.cwd = cwd
		if w.Agent == string(ToolCursor) || (w.Agent == string(ToolClaude) && transcriptCodeMode(w.Transcript)) {
			return nil, false, errContinueInTerminal // Cursor chats resume only with cursor-agent --resume in a terminal
		}
		model := firstOf(in.Model, transcriptModel(w.Agent, w.Transcript))
		if model == "" && (w.Agent == "codex" || w.Agent == "claude") {
			model = w.Model
		}
		profile := ""
		if p, ok := claudeProfileOfPath(w.Transcript); ok && w.Agent == string(ToolClaude) {
			profile = p.Name
		}
		th, err := m.newThread(orchCreate{
			Agent:          destAgent,
			Cwd:            cwd,
			Model:          model,
			PermissionMode: permMode,
			ApprovalPolicy: res.approvalPolicy,
			Sandbox:        res.sandbox,
			Profile:        profile,
		}, nativeID)
		if err != nil {
			return nil, false, err
		}
		if destAgent == "codex" && permMode != "" {
			th.PermissionMode = permMode
		}
		th.Title = firstOf(orchTitle(w.Title), orchTitle(userPrompt))
		if err := m.insertThread(th); err != nil {
			return nil, false, err
		}
		id, created = th.ID, true
	}
	if userPrompt != "" {
		if _, err := m.Send(id, userPrompt); err != nil {
			return nil, created, err
		}
	}
	th, err := m.store.Thread(id)
	return th, created, err
}

func (m *OrchManager) continueRoute(mux *http.ServeMux) {
	handle := func(w http.ResponseWriter, r *http.Request) {
		var in orchContinue
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		rawMode := firstOf(strings.TrimSpace(in.Mode), strings.TrimSpace(in.PermissionMode))
		userPrompt := firstOf(strings.TrimSpace(in.FollowUp), strings.TrimSpace(in.Prompt))
		prePolicy, preMode, preSandbox := continueBypassParams(rawMode)
		if denyNoApprovals(w, r, prePolicy, preMode, preSandbox) || denyBang(w, r, userPrompt) {
			return
		}
		res, err := m.resolveContinue(in)
		if err != nil {
			if errors.Is(err, errOrchNotFound) {
				writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "session not found"})
				return
			}
			orchWriteErr(w, err)
			return
		}
		if denyNoApprovals(w, r, res.approvalPolicy, res.permMode, res.sandbox) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/preview") {
			prompt := res.userPrompt
			if !res.nativeResume {
				prompt = m.buildCrossAgentHandoff(res.w, firstOf(res.cwd, homeDir()), prompt)
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, map[string]any{"prompt": prompt, "nativeResume": res.nativeResume, "agent": res.destAgent, "source": in.SessionID})
			return
		}
		th, created, err := m.continueResolved(res)
		if errors.Is(err, errContinueInTerminal) {
			w2 := res.w
			if w2.Agent == string(ToolCursor) {
				started, code, rerr := resumeSession(sid(ToolCursor, w2.NativeID), res.userPrompt, nil)
				if rerr != nil {
					writeJSONStatus(w, code, map[string]any{"error": rerr.Error()})
					return
				}
				writeJSONStatus(w, http.StatusAccepted, map[string]any{"terminal": started})
				return
			}
			started, terr := startTerminal(terminalStart{Agent: "claude", Cwd: firstOf(res.cwd, w2.Cwd), Prompt: res.userPrompt, Model: in.Model, PermissionMode: res.permMode, Resume: w2.NativeID, CodeMode: true})
			if terr != nil {
				orchWriteErr(w, terr)
				return
			}
			writeJSONStatus(w, http.StatusAccepted, map[string]any{"terminal": started})
			return
		}
		if err != nil {
			if errors.Is(err, errOrchNotFound) {
				writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "session not found"})
				return
			}
			orchWriteErr(w, err)
			return
		}
		code := http.StatusOK
		if created {
			code = http.StatusCreated
		}
		writeJSONStatus(w, code, map[string]any{"thread": th})
	}
	mux.HandleFunc("POST /api/orch/continue", handle)
	mux.HandleFunc("POST /api/orch/continue/preview", handle)
}
