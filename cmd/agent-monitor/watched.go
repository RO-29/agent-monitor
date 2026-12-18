package main

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// watchedRef identifies a watched (terminal) session, whatever prefix the caller used.
type watchedRef struct {
	ID       string // store id, e.g. claude:<uuid>
	Tool     Tool
	RawID    string
	Path     string // transcript
	Cwd      string
	Model    string
	Resolved bool
}

var watchedTools = []Tool{
	ToolClaude, ToolCodex, ToolCursor, ToolCursorAgent, ToolOpencode, ToolPi,
	ToolHermes, ToolGemini, ToolAmp, ToolGoose, ToolQwen, ToolKiro, ToolCrush, ToolGrok, ToolAider, ToolMuse,
}

// resolveWatched finds a session by store id or raw id: store first, then the
// transcript on disk, so a session that decayed out of the store still resolves.
func resolveWatched(id string) watchedRef {
	return resolveWatchedWithPrefer(id, "", false)
}

func resolveDiskForTool(t Tool, raws []string) (watchedRef, bool) {
	for _, r := range raws {
		if r == "" || strings.ContainsAny(r, "/*?[\\") {
			continue
		}
		switch t {
		case ToolClaude:
			if m := claudeTranscriptsOf(r); len(m) > 0 {
				return watchedRef{ID: sid(ToolClaude, r), Tool: ToolClaude, RawID: r, Path: m[0], Resolved: true}, true
			}
		case ToolCodex:
			if p := codexRolloutPath(r); p != "" {
				return watchedRef{ID: sid(ToolCodex, r), Tool: ToolCodex, RawID: r, Path: p, Resolved: true}, true
			}
		case ToolCursor, ToolCursorAgent, ToolGrok:
			if cursorHostSessionReadable(r) {
				return watchedRef{ID: sid(ToolCursor, r), Tool: ToolCursor, RawID: r, Path: cursorHostPrefix + r, Resolved: true}, true
			}
			if p := cursorSubTranscript(r); p != "" {
				return watchedRef{ID: sid(ToolCursor, r), Tool: ToolCursor, RawID: r, Path: p, Resolved: true}, true
			}
			if p := cursorSubagentJSONL(r); p != "" {
				return watchedRef{ID: sid(ToolCursor, r), Tool: ToolCursor, RawID: r, Path: p, Resolved: true}, true
			}
		}
	}
	return watchedRef{}, false
}

func resolveStoreForTool(t Tool, raws []string) (watchedRef, bool) {
	if store == nil {
		return watchedRef{}, false
	}
	for _, r := range raws {
		if s := store.Get(sid(t, r)); s != nil {
			return watchedRef{ID: s.ID, Tool: s.Tool, RawID: s.SessionID, Path: s.TranscriptPath, Cwd: s.Cwd, Model: s.Model, Resolved: true}, true
		}
	}
	return watchedRef{}, false
}

func resolveWatchedWithPrefer(id string, prefer Tool, strictClaimed bool) watchedRef {
	claimed, raw := splitAgentID(id)
	raws := []string{raw}
	if low := strings.ToLower(raw); low != "" && low != raw {
		raws = append(raws, low)
	}
	// Check claimed or preferred tool across store and disk before other tools.
	primary := claimed
	if primary == "" {
		primary = prefer
	}
	if primary != "" {
		if ref, ok := resolveStoreForTool(primary, raws); ok {
			return ref
		}
		if ref, ok := resolveDiskForTool(primary, raws); ok {
			return ref
		}
		if claimed != "" && strictClaimed {
			return watchedRef{ID: id, Tool: claimed, RawID: raw}
		}
	}
	if store != nil {
		if s := store.Get(id); s != nil {
			return watchedRef{ID: s.ID, Tool: s.Tool, RawID: s.SessionID, Path: s.TranscriptPath, Cwd: s.Cwd, Model: s.Model, Resolved: true}
		}
		for _, t := range watchedTools {
			if t == primary {
				continue
			}
			if ref, ok := resolveStoreForTool(t, raws); ok {
				return ref
			}
		}
	}
	for _, t := range []Tool{ToolClaude, ToolCodex, ToolCursor} {
		if t == primary {
			continue
		}
		if ref, ok := resolveDiskForTool(t, raws); ok {
			return ref
		}
	}
	return watchedRef{ID: id, Tool: claimed, RawID: raw}
}

func parseWatchedTool(s string) Tool {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, t := range watchedTools {
		if string(t) == s {
			return t
		}
	}
	return ""
}

// serveSessionResolve resolves a raw UUID or session id to its canonical Agent Monitor thread/session id.
func serveSessionResolve(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	prefer := parseWatchedTool(r.URL.Query().Get("prefer"))
	ref := resolveWatchedWithPrefer(id, prefer, true)
	if ref.Resolved {
		threadID := ref.ID
		title := ""
		cwd := ref.Cwd
		if store != nil {
			if of := cachedThreadOf(); of[ref.ID] != "" {
				threadID = of[ref.ID]
			}
			if s := store.Get(ref.ID); s != nil {
				title = firstOf(s.Title, s.FirstMessage)
				cwd = firstOf(s.Cwd, cwd)
			}
		}
		if ref.Tool == ToolCursor && strings.HasPrefix(ref.Path, cursorHostPrefix) {
			if title == "" {
				if _, hostTitle, ok := cursorHostSessionParent(ref.RawID); ok && hostTitle != "" {
					title = hostTitle
				}
			}
			if title == "" || cwd == "" {
				if dir := cursorHostSessionDir(ref.RawID); dir != "" {
					if dm, ok := readCursorHostDiskMeta(dir); ok {
						if title == "" {
							title = strings.TrimSpace(dm.Title)
						}
						if cwd == "" && len(dm.WorkspacePaths) > 0 {
							cwd = strings.TrimSpace(dm.WorkspacePaths[0])
						}
					}
				}
			}
			if title == "" {
				title = cursorHostFirstPrompt(ref.ID, ref.RawID)
			}
		} else if title == "" && ref.Tool == ToolCursor && ref.Path != "" {
			title = cursorTranscriptFirstPrompt(ref.Path)
		}
		writeJSON(w, map[string]any{
			"resolved": true,
			"id":       ref.ID,
			"threadId": threadID,
			"agent":    string(ref.Tool),
			"title":    title,
			"cwd":      cwd,
		})
		return
	}
	if orchMgr != nil && orchMgr.store != nil {
		if th, err := orchMgr.store.Thread(id); err == nil && th != nil {
			writeJSON(w, map[string]any{
				"resolved": true,
				"id":       th.ID,
				"threadId": th.ID,
				"agent":    th.Agent,
				"title":    th.Title,
				"cwd":      th.Cwd,
			})
			return
		}
	}
	writeJSONStatus(w, http.StatusNotFound, map[string]any{"resolved": false, "error": "session not found"})
}

// listPanesFn is swapped by tests.
var listPanesFn = listTmuxPanesCached

var panesCache struct {
	sync.Mutex
	at    time.Time
	panes []TmuxPane
	err   error
}

// listTmuxPanesCached serves the 1 s tickers: one tmux fork a second, not one for each viewed thread. Callers must not change the slice.
func listTmuxPanesCached() ([]TmuxPane, error) {
	panesCache.Lock()
	defer panesCache.Unlock()
	if time.Since(panesCache.at) > time.Second {
		panesCache.panes, panesCache.err = listTmuxPanes()
		panesCache.at = time.Now()
	}
	return panesCache.panes, panesCache.err
}

var shellCommands = map[string]bool{"zsh": true, "-zsh": true, "bash": true, "-bash": true, "sh": true, "fish": true, "login": true, "tmux": true}

// WatchedPane is the GET /api/session/{id}/pane answer.
type WatchedPane struct {
	Registered bool   `json:"registered"`
	Sendable   bool   `json:"sendable"`
	Live       bool   `json:"live"`
	AgentID    string `json:"agentId,omitempty"`
	Agent      Tool   `json:"agent,omitempty"`
	PaneID     string `json:"paneId,omitempty"`
	TmuxTarget string `json:"tmuxTarget,omitempty"`
	Pid        int    `json:"pid,omitempty"`
	Command    string `json:"command,omitempty"`
	HostID     string `json:"hostId,omitempty"`
}

// Target is where input goes: the session host when there is one, else the tmux pane.
func (p WatchedPane) Target() string {
	if p.HostID != "" {
		return hostTargetPrefix + p.HostID
	}
	return p.PaneID
}

func watchedPane(id string) WatchedPane {
	var out WatchedPane
	if h := hostForSession(id); h != nil {
		out = WatchedPane{Registered: true, Sendable: true, Live: true, AgentID: id, Agent: h.Tool, HostID: h.HostID, PaneID: h.TmuxPane, Pid: h.AgentPid, Command: h.Agent}
		if ref := resolveWatched(id); ref.Resolved {
			out.AgentID = ref.ID
		}
		return out
	}
	var reg *PaneRegistration
	if paneRegistry != nil {
		reg = paneRegistry.Get(id)
		// Cursor CLI registers its pane through the Claude Code hook before its chat folder exists.
		if raw, ok := strings.CutPrefix(id, string(ToolCursor)+":"); reg == nil && ok {
			reg = paneRegistry.Get(sid(ToolClaude, raw))
		}
	}
	if reg == nil {
		ref := resolveWatched(id)
		out.Agent = ref.Tool
		if ref.Resolved {
			out.AgentID = ref.ID
		}
		return out
	}
	out.Registered, out.AgentID, out.Agent, out.PaneID, out.Pid = true, reg.AgentID, reg.Tool, reg.PaneID, reg.Pid
	panes, err := listPanesFn()
	if err != nil {
		return out
	}
	for _, p := range panes {
		if p.PaneID != reg.PaneID {
			continue
		}
		out.Live, out.Command = true, p.CurrentCommand
		out.TmuxTarget = p.SessionName + ":" + p.WindowID + "." + p.PaneID
		if out.Pid == 0 {
			out.Pid = p.PanePID
		}
		// Hook registrations carry no pid; then a non-shell foreground command means the agent still runs.
		if reg.Pid > 0 {
			out.Sendable = pidAlive(reg.Pid)
		} else {
			out.Sendable = p.CurrentCommand != "" && !shellCommands[p.CurrentCommand]
		}
	}
	return out
}

// watchedSessionRoute serves /api/session/{id}/pane, /items, /commands, /children, /question, /answer and /cli-queue; false for any other path.
func watchedSessionRoute(w http.ResponseWriter, r *http.Request, path string) bool {
	if strings.Contains(path, "/cli-queue") && serveCLIQueue(w, r, path) {
		return true
	}
	if strings.Contains(path, "/children") && childrenRoute(w, r, path) {
		return true
	}
	switch {
	case strings.HasSuffix(path, "/place"):
		writeJSON(w, sessionPlace(strings.TrimSuffix(path, "/place")))
	case strings.HasSuffix(path, "/resolve"):
		serveSessionResolve(w, r, strings.TrimSuffix(path, "/resolve"))
	case strings.HasSuffix(path, "/term"):
		serveAgentTerm(w, r, strings.TrimSuffix(path, "/term"))
	case strings.HasSuffix(path, "/pane"):
		writeJSON(w, watchedPane(strings.TrimSuffix(path, "/pane")))
	case strings.HasSuffix(path, "/commands"):
		serveSessionCommands(w, r, strings.TrimSuffix(path, "/commands"))
	case strings.HasSuffix(path, "/files"):
		serveWatchedFiles(w, strings.TrimSuffix(path, "/files"))
	case strings.HasSuffix(path, "/items"):
		serveWatchedItems(w, r, strings.TrimSuffix(path, "/items"))
	case strings.HasSuffix(path, "/question"):
		serveTermQuestion(w, strings.TrimSuffix(path, "/question"))
	case strings.HasSuffix(path, "/answer"):
		serveTermAnswer(w, r, strings.TrimSuffix(path, "/answer"))
	case strings.HasSuffix(path, "/capabilities"):
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		cap, ok := computeThreadCapabilities(strings.TrimSuffix(path, "/capabilities"))
		if !ok {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "thread not found"})
			return true
		}
		writeJSON(w, cap)
	default:
		return false
	}
	return true
}
