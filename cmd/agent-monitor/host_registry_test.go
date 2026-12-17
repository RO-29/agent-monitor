package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ── daemon side ──

// withHostDaemon serves the host routes on a loopback test server and points daemonURL at it.
func withHostDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	prevHR, prevPR, prevStore := hostRegistry, paneRegistry, store
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	hostRegistry = NewHostRegistry(shortTempDir(t) + "/hosts.json")
	paneRegistry = NewPaneRegistry()
	store = nil
	stubPaneProbe(t, nil)
	mux := http.NewServeMux()
	registerHostRoutes(mux)
	srv := httptest.NewServer(mux)
	u, _ := url.Parse(srv.URL)
	t.Setenv("AGENT_MONITOR_PORT", u.Port())
	t.Cleanup(func() {
		srv.Close()
		hostRegistry, paneRegistry, store = prevHR, prevPR, prevStore
	})
	return srv
}

type tmuxSpy struct {
	mu    sync.Mutex
	calls []string
}

func stubTmux(t *testing.T, panes []TmuxPane) *tmuxSpy {
	t.Helper()
	spy := &tmuxSpy{}
	prevText, prevKeys, prevCap, prevList := tmuxSendTextFn, tmuxSendKeysFn, tmuxCaptureFn, listPanesFn
	tmuxSendTextFn = func(p, text string, enter bool) error {
		spy.mu.Lock()
		spy.calls = append(spy.calls, "text "+p+" "+text)
		spy.mu.Unlock()
		return nil
	}
	tmuxSendKeysFn = func(p string, keys []string) error {
		spy.mu.Lock()
		spy.calls = append(spy.calls, "keys "+p+" "+strings.Join(keys, ","))
		spy.mu.Unlock()
		return nil
	}
	tmuxCaptureFn = func(p string, lines int, plain bool) (string, error) {
		spy.mu.Lock()
		spy.calls = append(spy.calls, "capture "+p)
		spy.mu.Unlock()
		return "tmux screen", nil
	}
	listPanesFn = func() ([]TmuxPane, error) { return panes, nil }
	t.Cleanup(func() {
		tmuxSendTextFn, tmuxSendKeysFn, tmuxCaptureFn, listPanesFn = prevText, prevKeys, prevCap, prevList
	})
	return spy
}

func (s *tmuxSpy) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func waitHost(t *testing.T, id string) *HostInfo {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if h := hostRegistry.Get(id); h != nil {
			return h
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("host %s never registered", id)
	return nil
}

func TestHostRegistersAndSendPathsPreferHost(t *testing.T) {
	srv := withHostDaemon(t)
	spy := stubTmux(t, []TmuxPane{{PaneID: "%9", SessionName: "work", CurrentCommand: "claude"}})
	sess := "claude:" + testClaudeSID
	paneRegistry.Register(&PaneRegistration{AgentID: sess, Tool: ToolClaude, SessionID: testClaudeSID, PaneID: "%9", Source: "hook"})

	u := newUserTerm(t)
	h, done := startHost(t, hostOptions{
		Argv: fakeAgentArgv(), Env: fakeAgentEnv(), SockDir: shortTempDir(t),
		In: u.slave, Out: u.slave, TTY: u.slave, Register: postHostRegistration, Remove: deleteHostRegistration,
	})
	u.waitFor(t, "READY")
	info := waitHost(t, h.opt.HostID)

	// Before the hook links the session, the tmux pane is used.
	if _, _, err := withTerminal(sess, func(tg string) error { return targetText(tg, "to tmux", true) }); err != nil {
		t.Fatal(err)
	}
	if c := spy.Calls(); len(c) != 1 || c[0] != "text %9 to tmux" {
		t.Fatalf("tmux calls: %v", c)
	}

	if !hostRegistry.LinkFromHook(h.opt.HostID, ToolClaude, testClaudeSID, info.AgentPid) {
		t.Fatal("link refused")
	}
	rt, _, err := withTerminal(sess, func(tg string) error { return targetText(tg, "to host", true) })
	if err != nil || rt.HostID != h.opt.HostID {
		t.Fatalf("route %+v %v", rt, err)
	}
	u.waitFor(t, "GOT:to host")
	if _, _, err := withTerminal(sess, func(tg string) error { return targetKeys(tg, []string{"k", "Enter"}) }); err != nil {
		t.Fatal(err)
	}
	u.waitFor(t, "GOT:k")
	var screen string
	if _, _, err := withTerminal(sess, func(tg string) error {
		var err error
		screen, err = targetCapture(tg, 0, false)
		return err
	}); err != nil || !strings.Contains(screen, "GOT:to host") {
		t.Fatalf("capture %q %v", screen, err)
	}
	if c := spy.Calls(); len(c) != 1 {
		t.Fatalf("tmux used while a host serves the session: %v", c)
	}

	// The question and queue paths see the host as the target.
	wp := watchedPane(sess)
	if wp.HostID != h.opt.HostID || !wp.Sendable || wp.Target() != hostTargetPrefix+h.opt.HostID {
		t.Fatalf("watched pane %+v", wp)
	}
	if err := (targetKeySender{}).Text(wp.Target(), "from question\r"); err != nil {
		t.Fatal(err)
	}
	u.waitFor(t, "GOT:from question")
	if err := (paneQueueWatched{}).send(sess, "queued"); err != nil {
		t.Fatal(err)
	}
	u.waitFor(t, "GOT:queued")

	// Local callers see the socket; remote callers never do.
	for _, remote := range []bool{false, true} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/hosts", nil)
		if remote {
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body struct{ Hosts []HostInfo }
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if len(body.Hosts) != 1 || body.Hosts[0].SessionID != testClaudeSID {
			t.Fatalf("hosts: %+v", body.Hosts)
		}
		if remote == (body.Hosts[0].Socket != "") {
			t.Fatalf("remote=%v socket=%q", remote, body.Hosts[0].Socket)
		}
	}

	_, _ = u.master.Write([]byte("exit 0\r"))
	waitExit(t, done)
	deadline := time.Now().Add(5 * time.Second)
	for hostRegistry.Get(h.opt.HostID) != nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hostRegistry.Get(h.opt.HostID) != nil {
		t.Fatal("host still registered after exit")
	}
	// With the host gone, the pane takes over again.
	if _, _, err := withTerminal(sess, func(tg string) error { return targetKeys(tg, []string{"Enter"}) }); err != nil {
		t.Fatal(err)
	}
	if c := spy.Calls(); c[len(c)-1] != "keys %9 Enter" {
		t.Fatalf("tmux calls: %v", c)
	}
}

func TestHostRegisterRejectsBadSocket(t *testing.T) {
	withHostDaemon(t)
	if _, err := hostRegistry.Register(hostRegistration{HostID: "abcd1234", Pid: os.Getpid(), Socket: "/etc/passwd"}); err == nil {
		t.Fatal("non-socket accepted")
	}
	if _, err := hostRegistry.Register(hostRegistration{HostID: "../x", Pid: os.Getpid()}); err == nil {
		t.Fatal("bad id accepted")
	}
}

func TestHookLinkRefusesNestedAgent(t *testing.T) {
	prev := procParentComm
	// 100 host agent (claude) <- 101 sh <- hook; 200 nested claude <- 150 zsh <- 100.
	tree := map[int][2]string{101: {"100", "sh"}, 100: {"50", "claude"}, 200: {"150", "claude"}, 150: {"100", "zsh"}}
	procParentComm = func(pid int) (int, string, bool) {
		e, ok := tree[pid]
		if !ok {
			return 0, "", false
		}
		p, _ := strconv.Atoi(e[0])
		return p, e[1], true
	}
	t.Cleanup(func() { procParentComm = prev })
	if !hookFromAgent(100, 101) || !hookFromAgent(100, 100) {
		t.Fatal("direct hook refused")
	}
	if hookFromAgent(100, 200) {
		t.Fatal("nested agent accepted")
	}
	if hookFromAgent(100, 999) {
		t.Fatal("unrelated process accepted")
	}
}

func TestOrchTerminalStartsTmuxAndTypesPrompt(t *testing.T) {
	srv := withHostDaemon(t)
	prevNew, prevExe, prevQuiet := tmuxNewSessionFn, agentMonitorExe, hostReadyQuietFor
	hostReadyQuietFor = 100 * time.Millisecond
	agentMonitorExe = func() (string, error) { return "/opt/it's/agent-monitor", nil }
	t.Cleanup(func() { tmuxNewSessionFn, agentMonitorExe, hostReadyQuietFor = prevNew, prevExe, prevQuiet })

	u := newUserTerm(t)
	sockDir := shortTempDir(t)
	var gotName, gotCwd, gotCmd string
	done := make(chan runResult, 1)
	tmuxNewSessionFn = func(name, cwd, command string) error {
		gotName, gotCwd, gotCmd = name, cwd, command
		id := strings.TrimPrefix(strings.Fields(command)[0], "AM_HOST_ID_ASSIGN=")
		_, d := startHost(t, hostOptions{
			Argv: fakeAgentArgv(), Env: fakeAgentEnv(), HostID: id, SockDir: sockDir,
			In: u.slave, Out: u.slave, TTY: u.slave, Register: postHostRegistration, Remove: deleteHostRegistration,
		})
		go func() { done <- <-d }()
		return nil
	}
	cwd := t.TempDir()
	body := fmt.Sprintf(`{"agent":"claude","cwd":%q,"args":["--model","x y"],"prompt":"do the thing"}`, cwd)
	resp, err := http.Post(srv.URL+"/api/orch/terminal", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Session, HostID string
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != 200 || out.Session != "am-"+out.HostID[:8] || gotName != out.Session || gotCwd != cwd {
		t.Fatalf("status %d out %+v name %q cwd %q", resp.StatusCode, out, gotName, gotCwd)
	}
	want := "AM_HOST_ID_ASSIGN=" + out.HostID + ` exec '/opt/it'\''s/agent-monitor' run 'claude' '--model' 'x y'`
	if gotCmd != want {
		t.Fatalf("command\n got %s\nwant %s", gotCmd, want)
	}
	u.waitFor(t, "GOT:do the thing")
	_, _ = u.master.Write([]byte("exit 0\r"))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("host did not exit")
	}

	for _, bad := range []string{`{"agent":"bash","cwd":"/"}`, `{"agent":"claude","cwd":"relative"}`} {
		resp, _ := http.Post(srv.URL+"/api/orch/terminal", "application/json", strings.NewReader(bad))
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: status %d", bad, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/orch/terminal", strings.NewReader(fmt.Sprintf(`{"agent":"codex","cwd":%q,"args":["--yolo"]}`, cwd)))
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("remote args: status %d", resp.StatusCode)
	}
}

func makeTestHostSocket(t *testing.T, id string) string {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), id+".sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return sock
}

func TestLinkByPaneLinksCodexHostWhenHookRunsInSharedDaemon(t *testing.T) {
	withHostDaemon(t)
	prevProc := procParentComm
	// Shared managed daemon (900) descends from PID 1, not the TUI agentPid (500).
	tree := map[int][2]string{
		500: {"400", "codex"},
		900: {"1", "codex"},
		901: {"900", "sh"},
	}
	procParentComm = func(pid int) (int, string, bool) {
		e, ok := tree[pid]
		if !ok {
			return 0, "", false
		}
		p, _ := strconv.Atoi(e[0])
		return p, e[1], true
	}
	t.Cleanup(func() { procParentComm = prevProc })

	staleID := newHostID()
	hostID := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	}); err != nil {
		t.Fatal(err)
	}
	// Stale AM_HOST_ID or shared-daemon ppid fails LinkFromHook.
	if hostRegistry.LinkFromHook(staleID, ToolCodex, testCodexSID, 901) {
		t.Fatal("stale AM_HOST_ID should not link")
	}
	if hostRegistry.LinkFromHook(hostID, ToolCodex, testCodexSID, 901) {
		t.Fatal("unrelated managed-daemon ppid should not link")
	}
	if h := hostRegistry.Get(hostID); h == nil || h.AgentID != "" {
		t.Fatalf("host unexpectedly linked before pane register: %+v", h)
	}

	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, testCodexSID), Tool: ToolCodex, SessionID: testCodexSID, PaneID: "%58", Cwd: "/tmp/work", Source: "hook",
	})
	h := hostRegistry.Get(hostID)
	if h == nil || h.AgentID != "codex:"+testCodexSID || h.SessionID != testCodexSID || h.Tool != ToolCodex {
		t.Fatalf("host not linked by pane registration: %+v", h)
	}
}

func TestHostRegisterBackfillsExistingPaneRegistration(t *testing.T) {
	withHostDaemon(t)
	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, testCodexSID), Tool: ToolCodex, SessionID: testCodexSID, PaneID: "%58", Cwd: "/tmp/work", Source: "wrapper",
	})
	hostID := newHostID()
	h, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.AgentID != "codex:"+testCodexSID || h.SessionID != testCodexSID {
		t.Fatalf("Register did not backfill pane link: %+v", h)
	}
	got := hostRegistry.Get(hostID)
	if got == nil || got.AgentID != "codex:"+testCodexSID {
		t.Fatalf("persisted host missing backfilled link: %+v", got)
	}
}

func TestLinkByPaneIgnoresCodexInternalCwd(t *testing.T) {
	withHostDaemon(t)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	store = NewStore()
	memCwd := filepath.Join(home, ".codex", "memories")
	memSID := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542a1"
	store.Upsert(UpsertInput{Tool: ToolCodex, SessionID: memSID, Cwd: memCwd, HasCwd: true, State: StateRunning, HasState: true})

	hostID := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	}); err != nil {
		t.Fatal(err)
	}
	if hostRegistry.LinkByPane("%58", ToolCodex, memSID) {
		t.Fatal("LinkByPane linked codex internal session from store")
	}
	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, "01a282d9-0e3e-7c81-ad9c-d3c7b7b542a2"), Tool: ToolCodex, SessionID: "01a282d9-0e3e-7c81-ad9c-d3c7b7b542a2",
		PaneID: "%58", Cwd: memCwd, Source: "hook",
	})
	if h := hostRegistry.Get(hostID); h == nil || h.AgentID != "" {
		t.Fatalf("internal codex cwd linked host: %+v", h)
	}
}

func TestLinkByPaneIgnoresToolMismatch(t *testing.T) {
	withHostDaemon(t)
	hostID := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "claude", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	}); err != nil {
		t.Fatal(err)
	}
	if hostRegistry.LinkByPane("%58", ToolCodex, testCodexSID) {
		t.Fatal("codex session linked to claude host")
	}
	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, testCodexSID), Tool: ToolCodex, SessionID: testCodexSID, PaneID: "%58", Cwd: "/tmp/work", Source: "hook",
	})
	if h := hostRegistry.Get(hostID); h == nil || h.AgentID != "" {
		t.Fatalf("tool mismatch linked host: %+v", h)
	}
}

func TestLinkByPaneRespectsExistingLiveLinkUnlessReplaced(t *testing.T) {
	withHostDaemon(t)
	sid1 := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542b1"
	sid2 := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542b2"
	sid3 := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542b3"
	hostID := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	}); err != nil {
		t.Fatal(err)
	}
	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, sid1), Tool: ToolCodex, SessionID: sid1, PaneID: "%58", Cwd: "/tmp/work", Source: "hook",
	})
	if h := hostRegistry.Get(hostID); h == nil || h.SessionID != sid1 {
		t.Fatalf("initial link failed: %+v", h)
	}
	// Direct LinkByPane without pane eviction must not overwrite an existing live session.
	if hostRegistry.LinkByPane("%58", ToolCodex, sid2) {
		t.Fatal("LinkByPane overwrote live session without eviction")
	}
	if h := hostRegistry.Get(hostID); h == nil || h.SessionID != sid1 {
		t.Fatalf("host session changed unexpectedly: %+v", h)
	}
	// Registering a new session on the same pane evicts sid1 and updates the host.
	paneRegistry.Register(&PaneRegistration{
		AgentID: sid(ToolCodex, sid3), Tool: ToolCodex, SessionID: sid3, PaneID: "%58", Cwd: "/tmp/work", Source: "hook",
	})
	if h := hostRegistry.Get(hostID); h == nil || h.SessionID != sid3 || h.AgentID != "codex:"+sid3 {
		t.Fatalf("pane replacement did not update host: %+v", h)
	}
}

func TestBackfillHostPaneLinksAndPairAfterStartupMenu(t *testing.T) {
	withHostDaemon(t)
	// Startup backfill links unlinked live hosts without touching already-linked hosts.
	hr := NewHostRegistry(filepath.Join(shortTempDir(t), "hosts-backfill.json"))
	pr := NewPaneRegistry()
	h1 := newHostID()
	h2 := newHostID()
	if _, err := hr.Register(hostRegistration{
		HostID: h1, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/w1", TmuxPane: "%61", Socket: makeTestHostSocket(t, h1),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := hr.Register(hostRegistration{
		HostID: h2, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/w2", TmuxPane: "%62", Socket: makeTestHostSocket(t, h2),
	}); err != nil {
		t.Fatal(err)
	}
	hr.LinkByPane("%62", ToolCodex, "01a282d9-0e3e-7c81-ad9c-d3c7b7b542c1")
	pr.Register(&PaneRegistration{AgentID: sid(ToolCodex, testCodexSID), Tool: ToolCodex, SessionID: testCodexSID, PaneID: "%61", Cwd: "/tmp/w1", Source: "hook"})
	pr.Register(&PaneRegistration{AgentID: sid(ToolCodex, "01a282d9-0e3e-7c81-ad9c-d3c7b7b542c2"), Tool: ToolCodex, SessionID: "01a282d9-0e3e-7c81-ad9c-d3c7b7b542c2", PaneID: "%62", Cwd: "/tmp/w2", Source: "hook"})
	if n := backfillHostPaneLinks(hr, pr); n != 1 {
		t.Fatalf("backfill linked %d, want 1", n)
	}
	if got := hr.Get(h1); got == nil || got.AgentID != "codex:"+testCodexSID {
		t.Fatalf("h1 not backfilled: %+v", got)
	}
	if got := hr.Get(h2); got == nil || got.SessionID != "01a282d9-0e3e-7c81-ad9c-d3c7b7b542c1" {
		t.Fatalf("h2 overwritten by backfill: %+v", got)
	}

	// PairWithSession keeps pending announcements past 60s for startup menus and ignores already-registered sessions.
	oldSID := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d1"
	newSID := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d2"
	paneRegistry.Register(&PaneRegistration{AgentID: sid(ToolCodex, oldSID), Tool: ToolCodex, SessionID: oldSID, PaneID: "%40", Cwd: "/tmp/work", Source: "hook"})
	hNew := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hNew, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%63", Socket: makeTestHostSocket(t, hNew),
	}); err != nil {
		t.Fatal(err)
	}
	paneRegistry.AnnouncePending(pendingWrapper{Tool: ToolCodex, PaneID: "%63", Cwd: "/tmp/work", Pid: os.Getpid()})
	paneRegistry.mu.Lock()
	paneRegistry.pending[len(paneRegistry.pending)-1].CreatedAt = time.Now().Add(-90 * time.Second)
	paneRegistry.mu.Unlock()

	// An existing registered session in the same cwd must not steal the new pane's announcement.
	paneRegistry.PairWithSession(&Session{ID: sid(ToolCodex, oldSID), Tool: ToolCodex, SessionID: oldSID, Cwd: "/tmp/work", State: StateRunning})
	if r := paneRegistry.Get(sid(ToolCodex, oldSID)); r == nil || r.PaneID != "%40" {
		t.Fatalf("existing session stole pending pane: %+v", r)
	}
	// Once the startup menu clears at 90s, the new session pairs and links the host.
	paneRegistry.PairWithSession(&Session{ID: sid(ToolCodex, newSID), Tool: ToolCodex, SessionID: newSID, Cwd: "/tmp/work", State: StateRunning})
	if h := hostRegistry.Get(hNew); h == nil || h.AgentID != "codex:"+newSID {
		t.Fatalf("host not linked after PairWithSession at 90s: %+v", h)
	}
}

func TestPanePendingSliceCopyAndGuards(t *testing.T) {
	withHostDaemon(t)
	pr := paneRegistry
	// Two pending wrappers with different cwds: removing the first must keep its own pane and pid.
	pr.AnnouncePending(pendingWrapper{Tool: ToolCodex, PaneID: "%61", TmuxSocket: "/tmp/s1", Cwd: "/tmp/work-a", Pid: 1001})
	pr.AnnouncePending(pendingWrapper{Tool: ToolCodex, PaneID: "%62", TmuxSocket: "/tmp/s2", Cwd: "/tmp/work-b", Pid: 1002})

	sidOld := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d0"
	sidA := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d1"
	// An old unregistered idle session must not consume the new announcement.
	pr.PairWithSession(&Session{
		ID: sid(ToolCodex, sidOld), Tool: ToolCodex, SessionID: sidOld, Cwd: "/tmp/work-a",
		State: StateIdle, StartedAt: time.Now().Add(-10 * time.Minute).UnixMilli(),
	})
	if r := pr.Get(sid(ToolCodex, sidOld)); r != nil {
		t.Fatalf("old unregistered session claimed pending pane: %+v", r)
	}

	pr.PairWithSession(&Session{
		ID: sid(ToolCodex, sidA), Tool: ToolCodex, SessionID: sidA, Cwd: "/tmp/work-a",
		State: StateRunning, StartedAt: time.Now().UnixMilli(),
	})
	regA := pr.Get(sid(ToolCodex, sidA))
	if regA == nil || regA.PaneID != "%61" || regA.TmuxSocket != "/tmp/s1" || regA.Pid != 1001 {
		t.Fatalf("paired wrong wrapper fields: %+v", regA)
	}

	// Registering directly on %62 consumes %62's pending entry so another session cannot claim it.
	sidHook := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d2"
	sidLate := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542d3"
	pr.Register(&PaneRegistration{AgentID: sid(ToolCodex, sidHook), Tool: ToolCodex, SessionID: sidHook, PaneID: "%62", Cwd: "/tmp/work-b", Source: "hook"})
	pr.PairWithSession(&Session{
		ID: sid(ToolCodex, sidLate), Tool: ToolCodex, SessionID: sidLate, Cwd: "/tmp/work-b",
		State: StateRunning, StartedAt: time.Now().UnixMilli(),
	})
	if r := pr.Get(sid(ToolCodex, sidLate)); r != nil {
		t.Fatalf("late session claimed already-consumed pending pane: %+v", r)
	}
}

func TestConcurrentPaneRegistrationsKeepHostAndPaneInSync(t *testing.T) {
	withHostDaemon(t)
	sidA := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542e1"
	sidB := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542e2"
	sidC := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542e3"

	hostID := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: hostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/work", TmuxPane: "%58", Socket: makeTestHostSocket(t, hostID),
	}); err != nil {
		t.Fatal(err)
	}
	paneRegistry.Register(&PaneRegistration{AgentID: sid(ToolCodex, sidA), Tool: ToolCodex, SessionID: sidA, PaneID: "%58", Cwd: "/tmp/work", Source: "hook"})

	// Hold the per-pane link lock while B evicts A and C evicts B so reconciliation runs after both writes.
	unlock := paneRegistry.lockPaneLink("%58")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		paneRegistry.Register(&PaneRegistration{AgentID: sid(ToolCodex, sidB), Tool: ToolCodex, SessionID: sidB, PaneID: "%58", Cwd: "/tmp/work", Source: "hook", RegisteredAt: time.Now().UnixMilli() + 1})
	}()
	// Wait until B is stored in paneRegistry before C evicts B.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if r := paneRegistry.ByPane("%58"); r != nil && r.SessionID == sidB {
			break
		}
		time.Sleep(time.Millisecond)
	}
	go func() {
		defer wg.Done()
		paneRegistry.Register(&PaneRegistration{AgentID: sid(ToolCodex, sidC), Tool: ToolCodex, SessionID: sidC, PaneID: "%58", Cwd: "/tmp/work", Source: "hook", RegisteredAt: time.Now().UnixMilli() + 2})
	}()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if r := paneRegistry.ByPane("%58"); r != nil && r.SessionID == sidC {
			break
		}
		time.Sleep(time.Millisecond)
	}
	unlock()
	wg.Wait()

	if r := paneRegistry.ByPane("%58"); r == nil || r.SessionID != sidC {
		t.Fatalf("pane registry=%+v, want %s", r, sidC)
	}
	if h := hostRegistry.Get(hostID); h == nil || h.SessionID != sidC || h.AgentID != "codex:"+sidC {
		t.Fatalf("host diverged from pane registry: %+v, want %s", h, sidC)
	}
}

func TestBackfillDoesNotStealSessionFromLiveHost(t *testing.T) {
	withHostDaemon(t)
	sessID := "01a282d9-0e3e-7c81-ad9c-d3c7b7b542f1"
	h1 := newHostID()
	h2 := newHostID()
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: h1, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/w1", TmuxPane: "%71", Socket: makeTestHostSocket(t, h1),
	}); err != nil {
		t.Fatal(err)
	}
	if !hostRegistry.LinkByPane("%71", ToolCodex, sessID) {
		t.Fatal("failed to link h1")
	}
	// Stale pane registration points the same session at %72, where new unlinked host h2 starts.
	paneRegistry.Register(&PaneRegistration{AgentID: sid(ToolCodex, sessID), Tool: ToolCodex, SessionID: sessID, PaneID: "%72", Cwd: "/tmp/w2", Source: "hook"})
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: h2, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp/w2", TmuxPane: "%72", Socket: makeTestHostSocket(t, h2),
	}); err != nil {
		t.Fatal(err)
	}
	backfillHostPaneLinks(hostRegistry, paneRegistry)
	if got := hostRegistry.Get(h1); got == nil || got.SessionID != sessID {
		t.Fatalf("live host h1 lost session: %+v", got)
	}
	if got := hostRegistry.Get(h2); got == nil || got.SessionID != "" {
		t.Fatalf("h2 stole session from live host h1: %+v", got)
	}
}
