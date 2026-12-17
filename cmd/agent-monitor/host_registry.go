package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// HostInfo is one live session host as the daemon knows it.
type HostInfo struct {
	HostID       string `json:"hostId"`
	Pid          int    `json:"pid"`
	AgentPid     int    `json:"agentPid"`
	Agent        string `json:"agent"`
	Cwd          string `json:"cwd"`
	Tty          string `json:"tty,omitempty"`
	TmuxPane     string `json:"tmuxPane,omitempty"`
	Socket       string `json:"socket,omitempty"`
	Tool         Tool   `json:"tool,omitempty"`
	SessionID    string `json:"sessionId,omitempty"`
	AgentID      string `json:"agentId,omitempty"`
	RegisteredAt int64  `json:"registeredAt"`
	LastSeenAt   int64  `json:"lastSeenAt"`
	// Set on a copy while the host has no session yet; never persisted.
	Prompt     *hostPrompt `json:"prompt,omitempty"`
	ScreenTail []string    `json:"screenTail,omitempty"`
}

type hostLink struct {
	Tool      Tool
	SessionID string
}

type HostRegistry struct {
	mu         sync.Mutex
	hosts      map[string]*HostInfo
	pending    map[string]hostLink // links that arrived before their host registered
	path       string
	paneLookup func(paneID string) *PaneRegistration
	onChange   func()
}

// SetOnChange registers a callback invoked after the host lock is released on state changes.
func (hr *HostRegistry) SetOnChange(fn func()) {
	hr.mu.Lock()
	hr.onChange = fn
	hr.mu.Unlock()
}

// ClearBeforeBoot removes host entries from before the current boot so recycled PIDs cannot fake ownership.
func (hr *HostRegistry) ClearBeforeBoot(bootMs int64, clearAll bool) int {
	if bootMs <= 0 && !clearAll {
		return 0
	}
	var removed int
	var onCh func()
	hr.mu.Lock()
	for id, h := range hr.hosts {
		if clearAll || h.RegisteredAt < bootMs {
			delete(hr.hosts, id)
			removed++
		}
	}
	if removed > 0 {
		onCh = hr.onChange
		hr.persistLocked()
	}
	hr.mu.Unlock()
	if onCh != nil {
		onCh()
	}
	return removed
}

var hostRegistry *HostRegistry

// procParentComm returns a pid's parent and command base name; tests swap it.
var procParentComm = func(pid int) (int, string, bool) {
	out, err := exec.Command("ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, "", false
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) < 2 {
		return 0, "", false
	}
	ppid, err := strconv.Atoi(f[0])
	if err != nil {
		return 0, "", false
	}
	return ppid, filepath.Base(strings.Join(f[1:], " ")), true
}

func NewHostRegistry(path string) *HostRegistry {
	hr := &HostRegistry{hosts: map[string]*HostInfo{}, pending: map[string]hostLink{}, path: path}
	if body, err := os.ReadFile(path); err == nil {
		var saved []*HostInfo
		if json.Unmarshal(body, &saved) == nil {
			for _, h := range saved {
				if h != nil && hostIDPattern.MatchString(h.HostID) && pidAlive(h.Pid) {
					hr.hosts[h.HostID] = h
				}
			}
		}
	}
	return hr
}

func (hr *HostRegistry) persistLocked() {
	if hr.path == "" {
		return
	}
	list := make([]*HostInfo, 0, len(hr.hosts))
	for _, h := range hr.hosts {
		list = append(list, h)
	}
	body, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := hr.path + ".tmp"
	if os.WriteFile(tmp, body, 0o600) == nil {
		_ = os.Rename(tmp, hr.path)
	}
}

// validHostSocket accepts only <dir>/<hostId>.sock that is a unix socket owned by this user.
func validHostSocket(id, sock string) bool {
	if !filepath.IsAbs(sock) || filepath.Base(sock) != id+".sock" {
		return false
	}
	st, err := os.Lstat(sock)
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return false
	}
	return fileOwnedBySelf(st)
}

func (hr *HostRegistry) Register(in hostRegistration) (*HostInfo, error) {
	if !hostIDPattern.MatchString(in.HostID) {
		return nil, errors.New("bad hostId")
	}
	if in.Pid <= 0 {
		return nil, errors.New("pid required")
	}
	if !validHostSocket(in.HostID, in.Socket) {
		return nil, errors.New("socket must be <dir>/<hostId>.sock, a unix socket owned by this user")
	}
	now := time.Now().UnixMilli()
	hr.mu.Lock()
	h := hr.hosts[in.HostID]
	changed := h == nil
	if h == nil {
		h = &HostInfo{HostID: in.HostID, RegisteredAt: now}
		hr.hosts[in.HostID] = h
	}
	changed = changed || h.Pid != in.Pid || h.AgentPid != in.AgentPid || h.Agent != in.Agent || h.Cwd != in.Cwd ||
		h.Tty != in.Tty || h.TmuxPane != in.TmuxPane || h.Socket != in.Socket
	h.Pid, h.AgentPid, h.Agent, h.Cwd, h.Tty, h.TmuxPane, h.Socket = in.Pid, in.AgentPid, in.Agent, in.Cwd, in.Tty, in.TmuxPane, in.Socket
	if h.Tool == "" {
		h.Tool = toolFromAgentName(in.Agent)
	}
	h.LastSeenAt = now
	if l, ok := hr.pending[in.HostID]; ok {
		delete(hr.pending, in.HostID)
		hr.linkLocked(h, l.Tool, l.SessionID)
		changed = true
	}
	// A heartbeat with no change does not rewrite the file.
	var onCh func()
	if changed {
		onCh = hr.onChange
		hr.persistLocked()
	}
	needPaneLink := h.SessionID == "" && h.TmuxPane != ""
	tmuxPane := h.TmuxPane
	c := *h
	hr.mu.Unlock()
	if onCh != nil {
		onCh()
	}
	if needPaneLink {
		if reg := hr.lookupPane(tmuxPane); reg != nil && !codexInternalCwd(reg.Tool, reg.Cwd) {
			if hr.linkByPane(reg.PaneID, reg.Tool, reg.SessionID, reg.Cwd, nil) {
				if updated := hr.Get(in.HostID); updated != nil {
					return updated, nil
				}
			}
		}
	}
	return &c, nil
}

func (hr *HostRegistry) lookupPane(paneID string) *PaneRegistration {
	if paneID == "" {
		return nil
	}
	if hr.paneLookup != nil {
		return hr.paneLookup(paneID)
	}
	if hr == hostRegistry && paneRegistry != nil {
		return paneRegistry.ByPane(paneID)
	}
	return nil
}

func (hr *HostRegistry) Remove(id string) {
	hr.mu.Lock()
	_, existed := hr.hosts[id]
	delete(hr.hosts, id)
	delete(hr.pending, id)
	var onCh func()
	if existed {
		onCh = hr.onChange
	}
	hr.persistLocked()
	hr.mu.Unlock()
	if onCh != nil {
		onCh()
	}
}

// aliveLocked drops a host whose process is gone.
func (hr *HostRegistry) aliveLocked(h *HostInfo) bool {
	if pidAlive(h.Pid) && (h.AgentPid <= 0 || pidAlive(h.AgentPid)) {
		return true
	}
	delete(hr.hosts, h.HostID)
	hr.persistLocked()
	return false
}

func (hr *HostRegistry) Get(id string) *HostInfo {
	hr.mu.Lock()
	defer hr.mu.Unlock()
	h := hr.hosts[id]
	if h == nil || !hr.aliveLocked(h) {
		return nil
	}
	c := *h
	return &c
}

func (hr *HostRegistry) List() []HostInfo {
	hr.mu.Lock()
	defer hr.mu.Unlock()
	out := make([]HostInfo, 0, len(hr.hosts))
	for _, h := range hr.hosts {
		if hr.aliveLocked(h) {
			out = append(out, *h)
		}
	}
	return out
}

// ForSession returns the live host whose current session is agentID (any tool prefix).
func (hr *HostRegistry) ForSession(agentID string) *HostInfo {
	_, raw := splitAgentID(agentID)
	if raw == "" {
		return nil
	}
	hr.mu.Lock()
	defer hr.mu.Unlock()
	var best *HostInfo
	for _, h := range hr.hosts {
		if h.SessionID == raw && (best == nil || h.LastSeenAt > best.LastSeenAt) {
			best = h
		}
	}
	if best == nil || !hr.aliveLocked(best) {
		return nil
	}
	c := *best
	return &c
}

func (hr *HostRegistry) linkLocked(h *HostInfo, tool Tool, sessionID string) {
	h.Tool, h.SessionID, h.AgentID = tool, sessionID, string(tool)+":"+sessionID
	if o, ok := hostOrigins.Load(h.HostID); ok && store != nil {
		go store.SetOrigin(tool, sessionID, o.(string))
	}
	for _, o := range hr.hosts {
		if o != h && o.SessionID == sessionID {
			o.SessionID, o.AgentID = "", ""
		}
	}
	c := *h
	c.Socket = ""
	go publishV3("host", "host", c)
}

// LinkFromHook links a hook's session to the host named by AM_HOST_ID. ppid is the process that ran
// the hook; a nested agent that inherited AM_HOST_ID is refused.
func (hr *HostRegistry) LinkFromHook(hostID string, tool Tool, sessionID string, ppid int) bool {
	if !hostIDPattern.MatchString(hostID) || sessionID == "" {
		return false
	}
	tool = canonicalPaneTool(tool, sessionID)
	hr.mu.Lock()
	h := hr.hosts[hostID]
	if h == nil {
		hr.pending[hostID] = hostLink{Tool: tool, SessionID: sessionID}
		hr.mu.Unlock()
		return false
	}
	agentPid, current := h.AgentPid, h.SessionID
	hr.mu.Unlock()
	if current != sessionID {
		if ppid > 0 && agentPid > 0 {
			if !hookFromAgent(agentPid, ppid) {
				return false
			}
		} else if current != "" {
			return false
		}
	}
	hr.mu.Lock()
	if h = hr.hosts[hostID]; h == nil {
		hr.mu.Unlock()
		return false
	}
	h.LastSeenAt = time.Now().UnixMilli()
	var onCh func()
	if h.SessionID != sessionID || h.Tool != tool {
		hr.linkLocked(h, tool, sessionID)
		hr.persistLocked()
		onCh = hr.onChange
	}
	hr.mu.Unlock()
	if onCh != nil {
		onCh()
	}
	return true
}

func normalizeHostTool(t Tool) Tool {
	if t == "" {
		return ""
	}
	t = toolFromAgentName(strings.ToLower(filepath.Base(string(t))))
	if t == ToolCursorAgent {
		return ToolCursor
	}
	return t
}

func hostMatchesTool(h *HostInfo, tool Tool) bool {
	if h == nil || tool == "" {
		return false
	}
	want := normalizeHostTool(tool)
	if h.Agent != "" {
		return normalizeHostTool(Tool(h.Agent)) == want
	}
	return normalizeHostTool(h.Tool) == want
}

// LinkByPane links a session to the live host in paneID when its tool matches and no live session holds it.
func (hr *HostRegistry) LinkByPane(paneID string, tool Tool, sessionID string) bool {
	return hr.linkByPane(paneID, tool, sessionID, "", nil)
}

func (hr *HostRegistry) linkByPane(paneID string, tool Tool, sessionID, cwd string, evictedOnPane []string) bool {
	if hr == nil || paneID == "" || sessionID == "" || tool == "" {
		return false
	}
	tool = canonicalPaneTool(tool, sessionID)
	if codexInternalCwd(tool, cwd) {
		return false
	}
	if store != nil {
		if s := store.Get(sid(tool, sessionID)); s != nil && codexInternalCwd(tool, s.Cwd) {
			return false
		}
	}
	hr.mu.Lock()
	var best *HostInfo
	for _, h := range hr.hosts {
		if h.TmuxPane != paneID || !hr.aliveLocked(h) || !hostMatchesTool(h, tool) {
			continue
		}
		if best == nil || h.LastSeenAt > best.LastSeenAt || (h.LastSeenAt == best.LastSeenAt && h.RegisteredAt > best.RegisteredAt) {
			best = h
		}
	}
	if best == nil {
		hr.mu.Unlock()
		return false
	}
	now := time.Now().UnixMilli()
	if best.SessionID == sessionID && best.Tool == tool {
		best.LastSeenAt = now
		hr.mu.Unlock()
		return true
	}
	// Never steal a session that another live host already owns.
	for _, o := range hr.hosts {
		if o != best && o.SessionID == sessionID && hr.aliveLocked(o) {
			hr.mu.Unlock()
			return false
		}
	}
	if best.SessionID != "" && best.SessionID != sessionID {
		replaced := false
		for _, old := range evictedOnPane {
			if old == best.SessionID {
				replaced = true
				break
			}
		}
		if !replaced {
			hr.mu.Unlock()
			return false
		}
	}
	best.LastSeenAt = now
	hr.linkLocked(best, tool, sessionID)
	hr.persistLocked()
	onCh := hr.onChange
	hr.mu.Unlock()
	if onCh != nil {
		onCh()
	}
	return true
}

// backfillHostPaneLinks links unlinked live hosts to existing pane registrations at startup.
func backfillHostPaneLinks(hr *HostRegistry, pr *PaneRegistry) int {
	if hr == nil || pr == nil {
		return 0
	}
	byPane := make(map[string]*PaneRegistration)
	for _, reg := range pr.List() {
		if reg == nil || reg.PaneID == "" || reg.SessionID == "" || codexInternalCwd(reg.Tool, reg.Cwd) {
			continue
		}
		if prev := byPane[reg.PaneID]; prev == nil || reg.RegisteredAt > prev.RegisteredAt {
			byPane[reg.PaneID] = reg
		}
	}
	linked := 0
	for _, h := range hr.List() {
		if h.SessionID != "" || h.TmuxPane == "" {
			continue
		}
		reg := byPane[h.TmuxPane]
		if reg == nil {
			continue
		}
		if hr.linkByPane(reg.PaneID, reg.Tool, reg.SessionID, reg.Cwd, nil) {
			linked++
		}
	}
	return linked
}

// hookFromAgent is true when agentPid is within four parents of ppid and no process between them runs the agent's program.
func hookFromAgent(agentPid, ppid int) bool {
	_, agentComm, _ := procParentComm(agentPid)
	p := ppid
	for i := 0; i < 5; i++ {
		if p == agentPid {
			return true
		}
		if p <= 1 {
			return false
		}
		parent, comm, ok := procParentComm(p)
		if !ok {
			return false
		}
		if agentComm != "" && comm == agentComm {
			return false
		}
		p = parent
	}
	return false
}

// ── host client ──

var (
	errHostUnreachable = errors.New("session host not reachable")
	hostDialTimeout    = 2 * time.Second
	hostEnterDelay     = 60 * time.Millisecond
)

func hostCall(h *HostInfo, req hostRequest) (hostResponse, error) {
	return hostCallWithin(h, req, hostDialTimeout, 10*time.Second)
}

// hostCallWithin is hostCall with its own dial timeout and total deadline.
func hostCallWithin(h *HostInfo, req hostRequest, dial, total time.Duration) (hostResponse, error) {
	var resp hostResponse
	if h == nil || h.Socket == "" {
		return resp, errHostUnreachable
	}
	c, err := net.DialTimeout("unix", h.Socket, dial)
	if err != nil {
		return resp, fmt.Errorf("%w: %v", errHostUnreachable, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(total))
	body, _ := json.Marshal(req)
	if _, err := c.Write(append(body, '\n')); err != nil {
		return resp, fmt.Errorf("%w: %v", errHostUnreachable, err)
	}
	r := bufio.NewReaderSize(c, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return resp, err
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return resp, err
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

func hostSendText(h *HostInfo, text string, enter bool) error {
	paste := asPaste(text)
	if paste && h.Agent == "claude" {
		paste = false
		err := typeAsKeys(text, func(t string) error { _, err := hostCall(h, hostRequest{Op: "input", Data: t}); return err },
			func(k []string) error { return hostSendKeys(h, k) })
		if err != nil {
			return err
		}
		text = ""
		time.Sleep(hostEnterDelay)
	}
	if paste {
		text = "\x1b[200~" + text + "\x1b[201~" // one bracketed paste, as a terminal sends it
	}
	if text != "" {
		if _, err := hostCall(h, hostRequest{Op: "input", Data: text}); err != nil {
			return err
		}
	}
	if enter {
		isCodex := hostMatchesTool(h, ToolCodex)
		if text != "" {
			if isCodex {
				time.Sleep(cliCodexEnterPause)
			} else {
				time.Sleep(hostEnterDelay)
			}
		}
		if paste && !isCodex {
			time.Sleep(pasteSettle)
		}
		_, err := hostCall(h, hostRequest{Op: "keys", Keys: []string{"Enter"}})
		return err
	}
	return nil
}

func hostSendKeys(h *HostInfo, keys []string) error {
	_, err := hostCall(h, hostRequest{Op: "keys", Keys: keys})
	return err
}

// hostScreen returns the last lines of the host's rendered output; 0 means the visible rows.
func hostScreen(h *HostInfo, lines int) (string, error) {
	if lines <= 0 {
		if r, err := hostCall(h, hostRequest{Op: "size"}); err == nil && r.Rows > 0 {
			lines = r.Rows
		}
	}
	r, err := hostCall(h, hostRequest{Op: "screen", Lines: lines})
	if err != nil {
		return "", err
	}
	return r.Text, nil
}

// ── terminal targets: a host first, then a tmux pane ──

const hostTargetPrefix = "host:"

func hostTarget(id string) string { return hostTargetPrefix + id }

var (
	tmuxSendTextFn = SendToTmuxPane
	tmuxSendKeysFn = SendKeysToTmuxPane
	tmuxCaptureFn  = CapturePane
)

func hostForSession(agentID string) *HostInfo {
	if hostRegistry == nil || agentID == "" {
		return nil
	}
	if id, ok := strings.CutPrefix(agentID, hostTargetPrefix); ok { // a host with no session yet
		return hostRegistry.Get(id)
	}
	return hostRegistry.ForSession(agentID)
}

func targetHost(target string) (*HostInfo, bool, error) {
	id, ok := strings.CutPrefix(target, hostTargetPrefix)
	if !ok {
		return nil, false, nil
	}
	if hostRegistry == nil {
		return nil, true, errHostUnreachable
	}
	h := hostRegistry.Get(id)
	if h == nil {
		return nil, true, errHostUnreachable
	}
	return h, true, nil
}

// termWrites holds one lock per terminal: a message typed in parts must not interleave with other keys.
var termWrites sync.Map

func termLockKey(target string) string {
	if h, isHost, _ := targetHost(target); isHost && h != nil && h.TmuxPane != "" {
		return "pane:" + h.TmuxPane
	}
	if strings.HasPrefix(target, "%") {
		return "pane:" + target
	}
	return target
}

func termWriteLock(target string) func() {
	m, _ := termWrites.LoadOrStore(termLockKey(target), &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// targetText types text into a target ("host:<id>" or a tmux pane id), then Enter when asked.
func targetText(target, text string, enter bool) error {
	defer termWriteLock(target)()
	return targetTextUnlocked(target, text, enter)
}

func targetTextUnlocked(target, text string, enter bool) error {
	if h, isHost, err := targetHost(target); isHost {
		if err != nil {
			return err
		}
		return hostSendText(h, text, enter)
	}
	return tmuxSendTextFn(target, text, enter)
}

func targetKeys(target string, keys []string) error {
	defer termWriteLock(target)()
	return targetKeysUnlocked(target, keys)
}

func targetKeysUnlocked(target string, keys []string) error {
	if h, isHost, err := targetHost(target); isHost {
		if err != nil {
			return err
		}
		return hostSendKeys(h, keys)
	}
	return tmuxSendKeysFn(target, keys)
}

// sendCodexTargetText types text, waits out Codex's paste-burst window, then presses Enter under one lock.
func sendCodexTargetText(target, text string) error {
	fallbackPane := ""
	if h, isHost, _ := targetHost(target); isHost && h != nil && h.TmuxPane != "" {
		fallbackPane = h.TmuxPane
	}
	defer termWriteLock(target)()
	if err := targetTextUnlocked(target, text, false); err != nil {
		return err
	}
	time.Sleep(cliCodexEnterPause)
	err := targetKeysUnlocked(target, []string{"Enter"})
	if err == nil {
		return nil
	}
	// Text already landed: finish with Enter via tmux if available, never replay text via fallback.
	if errors.Is(err, errHostUnreachable) {
		if fallbackPane != "" {
			if terr := tmuxSendKeysFn(fallbackPane, []string{"Enter"}); terr == nil {
				return nil
			}
		}
		return fmt.Errorf("text sent, Enter failed: %v", err)
	}
	return err
}

// targetCapture reads the screen; a host always answers plain text.
func targetCapture(target string, lines int, plain bool) (string, error) {
	if h, isHost, err := targetHost(target); isHost {
		if err != nil {
			return "", err
		}
		// The helper's screen copy handles a subset of escapes and can lose rows; tmux, when the host runs in it, does not.
		if h.TmuxPane != "" {
			if s, err := tmuxCaptureFn(h.TmuxPane, lines, plain); err == nil && strings.TrimSpace(s) != "" {
				return s, nil
			}
		}
		return hostScreen(h, lines)
	}
	return tmuxCaptureFn(target, lines, plain)
}

// termRoute is how a session's terminal is reached.
type termRoute struct {
	Target      string
	HostID      string
	PaneID      string
	SessionName string
	Command     string
	Alive       bool // the agent still runs in the pane; only routes that type refuse a dead one
}

// resolveTmuxRoute finds the registered live tmux pane of a session.
func resolveTmuxRoute(agentID string) (*termRoute, int, error) {
	var reg *PaneRegistration
	if paneRegistry != nil {
		reg = paneRegistry.Get(agentID)
	}
	if reg == nil {
		return nil, http.StatusNotFound, errors.New("no session host or tmux pane registered: launch the agent via `agent-monitor run` or the SessionStart hook")
	}
	panes, err := listPanesFn()
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}
	for _, p := range panes {
		if p.PaneID == reg.PaneID {
			// The same rule as WatchedPane.Sendable: typing into a pane whose agent ended runs the text in the shell.
			alive := p.CurrentCommand != "" && !shellCommands[p.CurrentCommand]
			if reg.Pid > 0 {
				alive = pidAlive(reg.Pid)
			}
			paneRegistry.Touch(agentID)
			return &termRoute{Target: p.PaneID, PaneID: p.PaneID, SessionName: p.SessionName, Command: p.CurrentCommand, Alive: alive}, 0, nil
		}
	}
	return nil, http.StatusGone, errors.New("registered pane no longer exists in tmux: re-launch the agent or DELETE /api/pane/registration to forget")
}

// withTerminal runs fn on the session's host, or on its tmux pane when it has no host or the host is unreachable.
var errDeadPane = errors.New("the agent in this pane has ended; agent-monitor will not type into the shell")

// withTerminal runs fn on a session's terminal to type into it; a pane whose agent ended is refused.
func withTerminal(agentID string, fn func(target string) error) (*termRoute, int, error) {
	return withTerminalAt(agentID, true, fn)
}

// readTerminal runs fn to read the terminal, also after its agent ended.
func readTerminal(agentID string, fn func(target string) error) (*termRoute, int, error) {
	return withTerminalAt(agentID, false, fn)
}

func withTerminalAt(agentID string, write bool, fn func(target string) error) (*termRoute, int, error) {
	if h := hostForSession(agentID); h != nil {
		rt := &termRoute{Target: hostTargetPrefix + h.HostID, HostID: h.HostID, PaneID: h.TmuxPane, Command: h.Agent}
		err := fn(rt.Target)
		if err == nil {
			return rt, 0, nil
		}
		if !errors.Is(err, errHostUnreachable) {
			return rt, http.StatusBadGateway, err
		}
		if prt, _, perr := resolveTmuxRoute(agentID); perr == nil && (prt.Alive || !write) {
			if err := fn(prt.Target); err != nil {
				return prt, http.StatusInternalServerError, err
			}
			return prt, 0, nil
		}
		return rt, http.StatusBadGateway, err
	}
	rt, code, err := resolveTmuxRoute(agentID)
	if err != nil {
		return nil, code, err
	}
	if write && !rt.Alive {
		return rt, statusRefused, errDeadPane
	}
	if err := fn(rt.Target); err != nil {
		return rt, http.StatusInternalServerError, err
	}
	return rt, 0, nil
}

// ── routes ──

func registerHostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/hosts", func(w http.ResponseWriter, r *http.Request) {
		list := []HostInfo{}
		if hostRegistry != nil {
			list = hostRegistry.List()
			pruneHostPromptState(list)
		}
		withStartStates(list)
		local := localCaller(r)
		for i := range list {
			if !local {
				list[i].Socket = ""
			}
		}
		writeJSON(w, map[string]any{"hosts": list})
	})
	mux.HandleFunc("GET /api/hosts/{id}", func(w http.ResponseWriter, r *http.Request) {
		var h *HostInfo
		if hostRegistry != nil {
			h = hostRegistry.Get(r.PathValue("id"))
		}
		if h == nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "host not found"})
			return
		}
		withStartState(h)
		if !localCaller(r) {
			h.Socket = ""
		}
		writeJSON(w, h)
	})
	mux.HandleFunc("POST /api/hosts/{id}/answer", serveHostAnswer)
	mux.HandleFunc("POST /api/hosts", func(w http.ResponseWriter, r *http.Request) {
		if !localCaller(r) || hostRegistry == nil {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "hosts register from this machine only"})
			return
		}
		var in hostRegistration
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		h, err := hostRegistry.Register(in)
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "hostId": h.HostID})
	})
	mux.HandleFunc("DELETE /api/hosts/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !localCaller(r) || hostRegistry == nil {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "local callers only"})
			return
		}
		hostRegistry.Remove(r.PathValue("id"))
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/orch/terminal", serveOrchTerminal)
	registerTargetRoutes(mux)
}

// tmuxNewSessionFn starts a detached tmux session; tests swap it.
var tmuxNewSessionFn = func(name, cwd, command string) error {
	out, err := exec.Command("tmux", "new-session", "-d", "-s", tmuxLit(name), "-c", tmuxLit(cwd), tmuxLit(command)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmux new-session: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

var (
	agentMonitorExe   = os.Executable
	hostReadyTimeout  = 90 * time.Second // Claude with many MCP servers can take a minute to start
	hostTypedWithin   = 5 * time.Second
	hostReadyPoll     = 250 * time.Millisecond
	hostReadyQuietFor = 800 * time.Millisecond
	// A first-run menu holds the first prompt this long at most; the alert goes out after the short delay.
	hostMenuMaxWait     = 30 * time.Minute
	hostMenuNotifyAfter = 10 * time.Second
)

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startMenuOn is the first-run menu on an unlinked host's screen, nil when none shows.
func startMenuOn(h *HostInfo) *hostPrompt {
	if h == nil || h.AgentID != "" || recentlyAnswered(h.HostID) {
		return nil
	}
	v, err := cachedHostView(h)
	if err != nil || !v.fresh() {
		return nil
	}
	return detectStartPrompt(v.screen, hostAgentName(h))
}

// startMenuWatch notifies once when a first-run menu waits for an answer, and says while one shows.
type startMenuWatch struct {
	hostID   string
	since    time.Time
	notified bool
}

func (w *startMenuWatch) showing(h *HostInfo) bool {
	p := startMenuOn(h)
	if p == nil {
		w.since = time.Time{}
		return false
	}
	if w.since.IsZero() {
		w.since = time.Now()
	}
	if !w.notified && time.Since(w.since) >= hostMenuNotifyAfter {
		w.notified = true
		// Answered already, or a device shows the resumed thread with this menu on it: no alert.
		if recentlyAnswered(w.hostID) || threadOnScreen(resumedThread(w.hostID), time.Now()) {
			return true
		}
		title := firstOf(p.Title, p.Text)
		orchMgr.notify(notifyEvent{Kind: "needs-you", Title: firstOf(hostAgentName(h), "The agent") + " asks a question before it starts",
			Body: clipString(title, 160) + ". Answer it on the new thread screen or in its terminal."})
	}
	return true
}

// watchStartMenu notifies about a first-run menu on a host that has no first prompt to type.
func watchStartMenu(hostID string) {
	w := &startMenuWatch{hostID: hostID}
	for end := time.Now().Add(hostMenuMaxWait); time.Now().Before(end); time.Sleep(hostReadyPoll * 4) {
		var h *HostInfo
		if hostRegistry != nil {
			h = hostRegistry.Get(hostID)
		}
		if h != nil && h.AgentID != "" {
			return
		}
		w.showing(h)
	}
}

// typeWhenReady waits for the host to register and its output to go quiet, then submits the prompt.
// A first-run menu on screen extends the wait (up to hostMenuMaxWait), so the prompt waits for the answer.
func typeWhenReady(hostID, prompt string) error {
	start := time.Now()
	deadline := start.Add(hostReadyTimeout)
	w := &startMenuWatch{hostID: hostID}
	for time.Now().Before(deadline) {
		var h *HostInfo
		if hostRegistry != nil {
			h = hostRegistry.Get(hostID)
		}
		if h != nil && w.showing(h) {
			deadline = minTime(time.Now().Add(hostReadyTimeout), start.Add(hostMenuMaxWait))
			time.Sleep(hostReadyPoll)
			continue
		}
		if h != nil {
			if p, err := hostCall(h, hostRequest{Op: "ping"}); err == nil && p.OutBytes > 0 && time.Duration(p.IdleMs)*time.Millisecond >= hostReadyQuietFor {
				if done, err := typeFirstPrompt(h, prompt); done || err != nil {
					return err
				}
			}
		}
		time.Sleep(hostReadyPoll)
	}
	return errors.New("the agent did not show its input box")
}

// typeFirstPrompt types once the agent draws its input box, and presses Enter only when the box shows the
// prompt; false means the box is not drawn yet. It never types twice: without proof it reports an error.
func typeFirstPrompt(h *HostInfo, prompt string) (bool, error) {
	isCodex := hostMatchesTool(h, ToolCodex)
	isClaude := hostMatchesTool(h, ToolClaude)
	checked := isClaude || isCodex
	matchesPrompt := func(b string) bool {
		if isCodex {
			return codexDraftMatchesPrompt(b, prompt)
		}
		return promptInBox(b, prompt)
	}
	box := func() (string, bool, bool) {
		scr, err := targetCapture(hostTarget(h.HostID), 0, true)
		if err != nil {
			return "", false, false
		}
		if isCodex {
			text, drawn := codexComposerState(scr)
			return text, drawn, true
		}
		text := cliInputBox(scr)
		return text, text != "", true
	}
	typed := false
	if checked {
		b, drawn, ok := box()
		if !ok || !drawn {
			return false, nil
		}
		typed = matchesPrompt(b) // typed before a menu covered the box
	}
	if !typed {
		if asPaste(prompt) && isClaude {
			if err := typeAsKeys(prompt, func(t string) error { _, err := hostCall(h, hostRequest{Op: "input", Data: t}); return err },
				func(k []string) error { return hostSendKeys(h, k) }); err != nil {
				return false, err
			}
		} else {
			data := prompt
			if asPaste(prompt) {
				data = "\x1b[200~" + prompt + "\x1b[201~"
			}
			if _, err := hostCall(h, hostRequest{Op: "input", Data: data}); err != nil {
				return false, err
			}
		}
	}
	if checked {
		landed, covered := typed, false
		for end := time.Now().Add(hostTypedWithin); !landed && time.Now().Before(end); {
			time.Sleep(hostReadyPoll)
			b, drawn, ok := box()
			landed, covered = ok && matchesPrompt(b), ok && !drawn
		}
		if !landed && covered && isCodex {
			return false, nil // a menu hides the box; the next try types again or sends what it kept
		}
		if !landed {
			return true, errors.New("the prompt was typed but the input box does not show it; check the terminal before sending it again")
		}
	}
	if isCodex {
		time.Sleep(cliCodexEnterPause)
	} else {
		time.Sleep(hostEnterDelay)
	}
	if err := hostSendKeys(h, []string{"Enter"}); err != nil || !isCodex {
		return true, err
	}
	// Codex can take an Enter that follows fast input as a new line; one more Enter sends the prompt.
	for try := 0; ; try++ {
		sent, sawPrompt := false, false
		for end := time.Now().Add(hostTypedWithin); !sent && time.Now().Before(end); {
			time.Sleep(hostReadyPoll)
			b, drawn, ok := box()
			if !ok {
				continue
			}
			if drawn && matchesPrompt(b) {
				sawPrompt = true
				continue
			}
			sent = true
		}
		if sent {
			return true, nil
		}
		if !sawPrompt {
			return true, errors.New("could not read the terminal to confirm Codex sent the prompt")
		}
		if try == 1 {
			return true, errors.New("the prompt is in the input box but Codex did not send it; press Enter in the terminal")
		}
		if err := hostSendKeys(h, []string{"Enter"}); err != nil {
			return true, err
		}
	}
}

// codexDraftMatchesPrompt checks whether Codex's composer still holds prompt and not an unrelated draft.
func codexDraftMatchesPrompt(box, prompt string) bool {
	got := strings.Join(strings.Fields(box), " ")
	want := strings.Join(strings.Fields(prompt), " ")
	if got == "" || want == "" {
		return false
	}
	if asPaste(prompt) && (strings.Contains(got, "[Pasted text") || strings.Contains(got, "[Pasted Content")) {
		return true
	}
	r := []rune(want)
	if len(r) < 16 {
		return got == want
	}
	return strings.HasPrefix(got, string(r[:16])) || strings.HasSuffix(got, string(r[len(r)-16:]))
}

// promptInBox is true when the input box shows the start or the end of the prompt (a long prompt scrolls
// its start above "↑ N more"), or its marker for pasted text.
func promptInBox(box, prompt string) bool {
	if strings.Contains(box, "[Pasted text") || strings.Contains(box, "[Pasted Content") {
		return true
	}
	want := strings.Join(strings.Fields(prompt), " ")
	got := strings.Join(strings.Fields(box), " ")
	if want == "" {
		return false
	}
	r := []rune(want)
	return strings.Contains(got, clipRunes(want, 16)) || strings.Contains(got, string(r[max(0, len(r)-16):]))
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

func fileOwnedBySelf(st os.FileInfo) bool {
	s, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(s.Uid) == os.Getuid()
}
