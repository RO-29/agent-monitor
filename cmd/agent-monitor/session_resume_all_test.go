package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func setupResumeTestEnv(t *testing.T, boot bootIdentity) (*SessionRestoreManager, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("AGENT_MONITOR_HOME", tmp)

	prevStore := store
	prevPR := paneRegistry
	prevHR := hostRegistry
	prevOrch := orchMgr
	prevSR := sessionRestore
	prevBootFn := bootIdentityFn
	prevClaudeLiveFn := claudeLiveSessionsFn
	prevOCFn := opencodeActiveFn
	prevPiFn := piActiveFn
	prevPS := psCommandsFn
	settings.mu.Lock()
	prevSettings := settings.v
	settings.v = Settings{EnrichModel: "haiku", DailyCapUSD: 2.0}
	settings.mu.Unlock()

	store = NewStore()
	paneRegistry = NewPaneRegistry()
	hostRegistry = NewHostRegistry(filepath.Join(tmp, "hosts.json"))
	orchMgr = nil
	bootIdentityFn = func() bootIdentity { return boot }
	claudeLiveSessionsFn = func() map[string]*sessionOwner { return nil }
	opencodeActiveFn = func(string) bool { return false }
	piActiveFn = func(string) bool { return false }
	psCommandsFn = func() string { return "" }

	srPath := filepath.Join(tmp, "session-restore.json")
	sr := NewSessionRestoreManager(srPath)
	sr.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		return &terminalStarted{Session: id, HostID: "host-" + id}, http.StatusOK, nil
	}
	sr.publishFn = func(*ResumeJob) {}
	sr.notifyFn = func(notifyEvent) {}
	sessionRestore = sr

	t.Cleanup(func() {
		store = prevStore
		paneRegistry = prevPR
		hostRegistry = prevHR
		orchMgr = prevOrch
		sessionRestore = prevSR
		bootIdentityFn = prevBootFn
		claudeLiveSessionsFn = prevClaudeLiveFn
		opencodeActiveFn = prevOCFn
		piActiveFn = prevPiFn
		psCommandsFn = prevPS
		settings.mu.Lock()
		settings.v = prevSettings
		settings.mu.Unlock()
	})
	return sr, srPath
}

func seedSession(s *Session) {
	store.LoadHistorical([]*Session{s})
}

func TestPermissionModeSanitize(t *testing.T) {
	cases := map[string]string{
		"acceptEdits":       "acceptEdits",
		"plan":              "plan",
		"auto":              "auto",
		"  plan  ":          "plan",
		"bypassPermissions": "",
		"dontAsk":           "",
		"manual":            "",
		"default":           "",
		"unknownMode":       "",
		"":                  "",
	}
	for in, want := range cases {
		if got := sanitizeResumePermissionMode(in); got != want {
			t.Errorf("sanitizeResumePermissionMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionRestoreSettingsDefaultsAndPersistence(t *testing.T) {
	setupResumeTestEnv(t, bootIdentity{BootID: "boot-1", BootSec: 1700000000})

	// Legacy settings.json without a "resume" block must default autoResumeOnReboot to true.
	if err := os.WriteFile(settingsPath(), []byte(`{"enrichModel":"haiku","dailyCapUsd":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loadSettings()
	got := getSettings()
	if !got.Resume.AutoResumeEnabled() {
		t.Fatalf("missing resume block: AutoResumeEnabled() = false, want true")
	}
	eff := effectiveResumeSettings(got.Resume)
	if !eff.AutoResumeEnabled() || eff.MaxSessions != 15 || eff.DelaySeconds() != 8 || eff.StaggerMs != 1500 {
		t.Fatalf("unexpected defaults: %+v", eff)
	}

	mux := http.NewServeMux()
	registerTraceRoutes(mux)

	// GET /api/settings returns normalized effective defaults.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/settings = %d", w.Code)
	}
	var resp struct {
		Resume ResumeSettings `json:"resume"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Resume.AutoResumeEnabled() || resp.Resume.MaxSessions != 15 || resp.Resume.DelaySeconds() != 8 {
		t.Fatalf("GET /api/settings resume = %+v", resp.Resume)
	}

	// Explicit false and delaySec=0 persist across reload.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"resume":{"autoResumeOnReboot":false,"maxSessions":20,"delaySec":0,"staggerMs":500}}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/settings valid = %d body=%s", w.Code, w.Body.String())
	}
	loadSettings()
	reloaded := getSettings()
	if reloaded.Resume.AutoResumeEnabled() {
		t.Fatalf("reloaded AutoResumeEnabled() = true, want false")
	}
	if reloaded.Resume.DelaySeconds() != 0 || reloaded.Resume.MaxSessions != 20 || reloaded.Resume.StaggerMs != 500 {
		t.Fatalf("reloaded resume = %+v", reloaded.Resume)
	}

	// Out-of-range values and malformed JSON return HTTP 400; oversized body returns HTTP 413.
	for _, body := range []string{
		`{"resume":{"maxSessions":51}}`,
		`{"resume":{"delaySec":121}}`,
		`{"resume":{"delaySec":-1}}`,
		`{"resume":{"staggerMs":100}}`,
		`{"resume":{"staggerMs":20000}}`,
		`{"resume":{}`,
		`{"resume":{}} trailing`,
	} {
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", body, w.Code)
		}
	}
	big := `{"enrichModel":"` + strings.Repeat("a", (1<<20)+10) + `"}`
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(big)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized POST /api/settings = %d, want 413", w.Code)
	}
}

func TestBootIdentityDetectionPromotionAndEmptyMiddleBoot(t *testing.T) {
	sr, srPath := setupResumeTestEnv(t, bootIdentity{BootID: "boot-A", BootSec: 1000})

	// First-ever startup: sets CurrentBootID, does not report reboot.
	if rebooted := sr.InitBoot(); rebooted {
		t.Fatalf("first run InitBoot() = true, want false")
	}
	sr.recordSnapshot([]ActiveSessionSnap{
		{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: "/tmp", Title: "one"},
	}, time.Unix(1050, 0))

	// Normal daemon restart on same boot: keeps Current, no LastBoot promotion.
	sr2 := NewSessionRestoreManager(srPath)
	if rebooted := sr2.InitBoot(); rebooted {
		t.Fatalf("same-boot InitBoot() = true, want false")
	}
	sr2.mu.Lock()
	if sr2.state.LastBoot != nil || len(sr2.state.Current) != 1 {
		t.Fatalf("same-boot state corrupted: lastBoot=%v current=%d", sr2.state.LastBoot, len(sr2.state.Current))
	}
	sr2.mu.Unlock()

	// Transient UUID lookup failure on the SAME boot (BootID empty, same BootSec) must NOT trigger a false reboot.
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "", BootSec: 1001} }
	srFallback := NewSessionRestoreManager(srPath)
	if rebooted := srFallback.InitBoot(); rebooted {
		t.Fatalf("transient missing UUID with same BootSec triggered false reboot")
	}
	srFallback.mu.Lock()
	if srFallback.state.LastBoot != nil || len(srFallback.state.Current) != 1 {
		t.Fatalf("fallback same-boot corrupted state: %+v", srFallback.state)
	}
	srFallback.mu.Unlock()

	// Seed a pre-boot pane registration and simulate a real Mac reboot (boot A -> boot B).
	paneRegistry.Register(&PaneRegistration{
		AgentID:      "claude:s1",
		PaneID:       "%9",
		RegisteredAt: 1050 * 1000,
		LastSeenAt:   1060 * 1000,
	})
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-B", BootSec: 2000} }
	sr3 := NewSessionRestoreManager(srPath)
	if rebooted := sr3.InitBoot(); !rebooted {
		t.Fatalf("new-boot InitBoot() = false, want true")
	}
	sr3.mu.Lock()
	if sr3.state.CurrentBootID != "boot-B" || len(sr3.state.Current) != 0 {
		t.Fatalf("reboot current state wrong: %+v", sr3.state)
	}
	if sr3.state.LastBoot == nil || sr3.state.LastBoot.BootID != "boot-A" || len(sr3.state.LastBoot.Sessions) != 1 {
		t.Fatalf("reboot LastBoot wrong: %+v", sr3.state.LastBoot)
	}
	sr3.mu.Unlock()
	if paneRegistry.Get("claude:s1") != nil {
		t.Fatalf("pre-boot pane registration was not cleared on reboot")
	}

	// Reboot again after an empty boot B (boot B -> boot C): LastBoot must clear, never resurrect boot A.
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-C", BootSec: 3000} }
	sr4 := NewSessionRestoreManager(srPath)
	if rebooted := sr4.InitBoot(); !rebooted {
		t.Fatalf("boot B -> boot C InitBoot() = false, want true")
	}
	sr4.mu.Lock()
	if sr4.state.LastBoot != nil {
		t.Fatalf("empty middle boot resurrected stale LastBoot: %+v", sr4.state.LastBoot)
	}
	sr4.mu.Unlock()
}

func TestSessionRestorePerSessionGracePartialShutdownAndFlush(t *testing.T) {
	sr, srPath := setupResumeTestEnv(t, bootIdentity{BootID: "boot-A", BootSec: 1000})
	sr.InitBoot()
	sr.emptyGrace = 60 * time.Second

	t0 := time.Unix(1100, 0)
	s1 := ActiveSessionSnap{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: "/tmp"}
	s2 := ActiveSessionSnap{AgentID: "codex:s2", Tool: ToolCodex, SessionID: "s2", Cwd: "/tmp"}
	s3 := ActiveSessionSnap{AgentID: "pi:s3", Tool: ToolPi, SessionID: "s3", Cwd: "/tmp"}
	sr.recordSnapshot([]ActiveSessionSnap{s1, s2, s3}, t0)

	// Partial shutdown teardown (3 -> 1 -> 0 within 60s) must keep all 3 entries intact on disk.
	sr.recordSnapshot([]ActiveSessionSnap{s1}, t0.Add(10*time.Second))
	sr.recordSnapshot(nil, t0.Add(25*time.Second))
	reloaded := NewSessionRestoreManager(srPath)
	if len(reloaded.state.Current) != 3 {
		t.Fatalf("partial teardown shrank snapshot: got %d, want 3", len(reloaded.state.Current))
	}

	// FlushOnShutdown with only 1 surviving session must merge, never drop the other 2.
	sr.collectFn = func(int64) []ActiveSessionSnap { return []ActiveSessionSnap{s1} }
	sr.FlushOnShutdown()
	reloaded = NewSessionRestoreManager(srPath)
	if len(reloaded.state.Current) != 3 {
		t.Fatalf("FlushOnShutdown dropped surviving entries: got %d, want 3", len(reloaded.state.Current))
	}

	// FlushOnShutdown with empty live list must NEVER clobber non-empty disk state.
	sr.collectFn = func(int64) []ActiveSessionSnap { return nil }
	sr.FlushOnShutdown()
	reloaded = NewSessionRestoreManager(srPath)
	if len(reloaded.state.Current) != 3 {
		t.Fatalf("FlushOnShutdown clobbered non-empty state: got %d", len(reloaded.state.Current))
	}

	// After 60 continuous seconds missing, s2 and s3 expire; s1 (refreshed during flush, missing at t+72s) expires after t+132s.
	sr.recordSnapshot(nil, t0.Add(72*time.Second))
	reloaded = NewSessionRestoreManager(srPath)
	if len(reloaded.state.Current) != 1 || reloaded.state.Current[0].AgentID != "claude:s1" {
		t.Fatalf("per-session grace mismatch at t+72s: got %+v", reloaded.state.Current)
	}
	sr.recordSnapshot(nil, t0.Add(135*time.Second))
	reloaded = NewSessionRestoreManager(srPath)
	if len(reloaded.state.Current) != 0 {
		t.Fatalf("expected empty commit after all sessions pass grace, got %d", len(reloaded.state.Current))
	}
}

func TestSessionRestoreReconcilePreBootStatesAndAtomicCAS(t *testing.T) {
	sr, _ := setupResumeTestEnv(t, bootIdentity{BootID: "boot-B", BootSec: 2000})
	sr.InitBoot()
	cwd := t.TempDir()

	seedSession(&Session{ID: "claude:pre-run", Tool: ToolClaude, SessionID: "pre-run", Cwd: cwd, State: StateRunning, Pid: 99999, LastActivityAt: 1500 * 1000})
	seedSession(&Session{ID: "codex:pre-idle", Tool: ToolCodex, SessionID: "pre-idle", Cwd: cwd, State: StateIdle, LastActivityAt: 1600 * 1000})
	seedSession(&Session{ID: "claude:desk", Tool: ToolClaude, SessionID: "desk", Cwd: cwd, Entrypoint: "claude-desktop", State: StateRunning, LastActivityAt: 1500 * 1000})
	seedSession(&Session{ID: "claude:post-run", Tool: ToolClaude, SessionID: "post-run", Cwd: cwd, State: StateRunning, LastActivityAt: 2500 * 1000})

	changed := reconcilePreBootStates(2000*1000, false)
	if changed != 2 {
		t.Fatalf("reconcilePreBootStates changed = %d, want 2", changed)
	}
	if store.Get("claude:pre-run").State != StateCompleted || store.Get("claude:pre-run").Pid != 0 || store.Get("codex:pre-idle").State != StateCompleted {
		t.Fatalf("pre-boot CLI sessions were not downgraded cleanly")
	}
	if store.Get("claude:desk").State != StateRunning {
		t.Fatalf("desktop session state should stay untouched")
	}
	if store.Get("claude:post-run").State != StateRunning {
		t.Fatalf("post-boot running session should stay untouched")
	}

	// CompareAndSetState refuses stale updates when LastActivityAt changed from a live hook.
	seedSession(&Session{ID: "claude:cas", Tool: ToolClaude, SessionID: "cas", Cwd: cwd, State: StateRunning, LastActivityAt: 2600 * 1000})
	if store.CompareAndSetState("claude:cas", StateRunning, 1500*1000, StateCompleted, true) {
		t.Fatalf("CompareAndSetState overwrote newer session activity")
	}
	if store.Get("claude:cas").State != StateRunning {
		t.Fatalf("CAS failed update mutated state")
	}
}

func TestSessionRestoreCrashLoopIdempotencyPersistGuardAndManualWait(t *testing.T) {
	sr, srPath := setupResumeTestEnv(t, bootIdentity{BootID: "boot-A", BootSec: 1000})
	cwd := t.TempDir()
	sr.InitBoot()
	sr.recordSnapshot([]ActiveSessionSnap{
		{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd, Title: "one"},
		{AgentID: "codex:s2", Tool: ToolCodex, SessionID: "s2", Cwd: cwd, Title: "two"},
	}, time.Unix(1050, 0))

	// Reboot to boot-B with zero delay and tiny stagger.
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-B", BootSec: 2000} }
	on := true
	zero := 0
	saveSettings(Settings{
		EnrichModel: "haiku",
		DailyCapUSD: 2.0,
		Resume: ResumeSettings{
			AutoResumeOnReboot: &on,
			MaxSessions:        15,
			DelaySec:           &zero,
			StaggerMs:          250,
		},
	})
	seedSession(&Session{ID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd, State: StateRunning, LastActivityAt: 1050 * 1000})
	seedSession(&Session{ID: "codex:s2", Tool: ToolCodex, SessionID: "s2", Cwd: cwd, State: StateIdle, LastActivityAt: 1040 * 1000})

	var mu sync.Mutex
	var resumed []string
	var persistedBeforeFirstSpawn bool
	fakeResume := func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		if prompt != "" || len(attachments) != 0 {
			t.Errorf("auto-resume injected prompt=%q attachments=%v", prompt, attachments)
		}
		mu.Lock()
		if len(resumed) == 0 {
			// Verify crash-loop guard is ALREADY persisted on disk before the first spawn completes.
			check := NewSessionRestoreManager(srPath)
			persistedBeforeFirstSpawn = check.state.AutoResumedBootID == "boot-B"
		}
		resumed = append(resumed, id)
		mu.Unlock()
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}

	sr2 := NewSessionRestoreManager(srPath)
	sr2.resumeFn = fakeResume
	sr2.publishFn = func(*ResumeJob) {}
	sr2.notifyFn = func(notifyEvent) {}
	sessionRestore = sr2
	if !sr2.InitBoot() {
		t.Fatalf("expected rebooted=true")
	}
	loadedCh := make(chan struct{})
	readyCh := make(chan struct{})
	close(loadedCh)
	close(readyCh)
	sr2.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
	sr2.WaitJob()

	mu.Lock()
	if !persistedBeforeFirstSpawn {
		t.Fatalf("AutoResumedBootID was not persisted BEFORE spawning")
	}
	if len(resumed) != 2 {
		t.Fatalf("boot auto-resume launched %d sessions, want 2 (%v)", len(resumed), resumed)
	}
	mu.Unlock()

	// Simulating a daemon crash & restart on boot-B must NOT re-spawn.
	sr3 := NewSessionRestoreManager(srPath)
	sr3.resumeFn = fakeResume
	sr3.publishFn = func(*ResumeJob) {}
	sr3.notifyFn = func(notifyEvent) {}
	sessionRestore = sr3
	sr3.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
	sr3.WaitJob()
	mu.Lock()
	if len(resumed) != 2 {
		t.Fatalf("second bootRestoreLoop on same boot spawned duplicates: %v", resumed)
	}
	mu.Unlock()

	// Unwritable state file path must refuse boot auto-resume (crash-loop guard cannot persist).
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-D", BootSec: 4000} }
	badPath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badPath, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	srBad := NewSessionRestoreManager(filepath.Join(badPath, "session-restore.json"))
	srBad.resumeFn = fakeResume
	srBad.publishFn = func(*ResumeJob) {}
	srBad.notifyFn = func(notifyEvent) {}
	srBad.state = SessionRestoreState{
		CurrentBootID:  "boot-D",
		CurrentBootSec: 4000,
		LastBoot: &BootSnapshot{
			BootID:   "boot-B",
			Sessions: []ActiveSessionSnap{{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd}},
		},
	}
	sessionRestore = srBad
	srBad.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
	srBad.WaitJob()
	mu.Lock()
	if len(resumed) != 2 {
		t.Fatalf("unwritable state path still spawned boot auto-resume: %v", resumed)
	}
	mu.Unlock()

	// Verify AGENT_MONITOR_NO_RESUME=1 disables auto-resume on next boot.
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-C", BootSec: 3000} }
	t.Setenv("AGENT_MONITOR_NO_RESUME", "1")
	sr3.recordSnapshot([]ActiveSessionSnap{{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd}}, time.Unix(2500, 0))
	sr4 := NewSessionRestoreManager(srPath)
	sr4.resumeFn = fakeResume
	sr4.publishFn = func(*ResumeJob) {}
	sr4.notifyFn = func(notifyEvent) {}
	sessionRestore = sr4
	sr4.InitBoot()
	sr4.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
	sr4.WaitJob()
	mu.Lock()
	if len(resumed) != 2 {
		t.Fatalf("AGENT_MONITOR_NO_RESUME=1 still spawned: %v", resumed)
	}
	mu.Unlock()
}

func TestSessionRestoreBootWaitsForActiveManualJob(t *testing.T) {
	sr, srPath := setupResumeTestEnv(t, bootIdentity{BootID: "boot-A", BootSec: 1000})
	cwd := t.TempDir()
	sr.InitBoot()
	sr.recordSnapshot([]ActiveSessionSnap{
		{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd, Title: "one"},
		{AgentID: "codex:s2", Tool: ToolCodex, SessionID: "s2", Cwd: cwd, Title: "two"},
	}, time.Unix(1050, 0))

	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "boot-B", BootSec: 2000} }
	on := true
	zero := 0
	saveSettings(Settings{
		EnrichModel: "haiku",
		DailyCapUSD: 2.0,
		Resume: ResumeSettings{
			AutoResumeOnReboot: &on,
			MaxSessions:        15,
			DelaySec:           &zero,
			StaggerMs:          250,
		},
	})
	seedSession(&Session{ID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd, State: StateCompleted, LastActivityAt: 1050 * 1000})
	seedSession(&Session{ID: "codex:s2", Tool: ToolCodex, SessionID: "s2", Cwd: cwd, State: StateCompleted, LastActivityAt: 1040 * 1000})

	sr2 := NewSessionRestoreManager(srPath)
	sr2.publishFn = func(*ResumeJob) {}
	sr2.notifyFn = func(notifyEvent) {}
	sessionRestore = sr2
	sr2.InitBoot()

	manualEntered := make(chan struct{})
	releaseManual := make(chan struct{})
	var mu sync.Mutex
	var resumed []string
	sr2.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		if id == "claude:s1" {
			close(manualEntered)
			<-releaseManual
			// Mark s1 live so boot restore skips s1 and launches s2.
			store.CompareAndSetState("claude:s1", StateCompleted, 1050*1000, StateRunning, false)
		}
		mu.Lock()
		resumed = append(resumed, id)
		mu.Unlock()
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}

	if _, _, err := sr2.StartManualJob(resumeAllRequest{SessionIDs: []string{"claude:s1"}}, "user"); err != nil {
		t.Fatal(err)
	}
	<-manualEntered

	loadedCh := make(chan struct{})
	readyCh := make(chan struct{})
	close(loadedCh)
	close(readyCh)
	bootDone := make(chan struct{})
	go func() {
		sr2.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
		close(bootDone)
	}()

	time.Sleep(40 * time.Millisecond)
	close(releaseManual)
	<-bootDone
	sr2.WaitJob()

	mu.Lock()
	defer mu.Unlock()
	if len(resumed) != 2 || resumed[0] != "claude:s1" || resumed[1] != "codex:s2" {
		t.Fatalf("boot restore after active manual job launched %v, want [claude:s1 codex:s2]", resumed)
	}
}

func TestResumeAllCLIFilteringAndThreadDedup(t *testing.T) {
	sr, _ := setupResumeTestEnv(t, bootIdentity{BootID: "boot-B", BootSec: 2000})
	sr.InitBoot()
	cwd := t.TempDir()
	nowMs := time.Now().UnixMilli()

	// Eligible terminal CLI sessions.
	seedSession(&Session{ID: "claude:c-cli", Tool: ToolClaude, SessionID: "c-cli", Cwd: cwd, State: StateCompleted, Title: "Claude CLI", LastActivityAt: nowMs - 60_000})
	seedSession(&Session{ID: "codex:x-cli", Tool: ToolCodex, SessionID: "x-cli", Cwd: cwd, State: StateCompleted, Title: "Codex CLI", LastActivityAt: nowMs - 50_000})
	seedSession(&Session{ID: "opencode:o-cli", Tool: ToolOpencode, SessionID: "o-cli", Cwd: cwd, State: StateCompleted, Title: "OpenCode CLI", LastActivityAt: nowMs - 40_000})
	seedSession(&Session{ID: "pi:p-cli", Tool: ToolPi, SessionID: "p-cli", Cwd: cwd, State: StateCompleted, Title: "Pi CLI", LastActivityAt: nowMs - 30_000})

	// Excluded desktop / internal / unjoined / missing-cwd / running sessions.
	seedSession(&Session{ID: "claude:local_desk", Tool: ToolClaude, SessionID: "local_desk", Cwd: cwd, Entrypoint: "claude-desktop", State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "claude:local_01abc", Tool: ToolClaude, SessionID: "local_01abc", Cwd: cwd, State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "codex:x-desk", Tool: ToolCodex, SessionID: "x-desk", Cwd: cwd, Entrypoint: "codex-desktop", State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "cursor:cu-desk", Tool: ToolCursor, SessionID: "cu-desk", Cwd: cwd, TranscriptPath: cursorDeskPrefix + "abc", State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "codex:x-mem", Tool: ToolCodex, SessionID: "x-mem", Cwd: filepath.Join(homeDir(), ".codex", "memories"), State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "cursor-agent:pid-999", Tool: ToolCursorAgent, SessionID: "pid-999", Cwd: cwd, State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "claude:missing-dir", Tool: ToolClaude, SessionID: "missing-dir", Cwd: filepath.Join(cwd, "does-not-exist"), State: StateCompleted, LastActivityAt: nowMs - 20_000})
	seedSession(&Session{ID: "claude:already-live", Tool: ToolClaude, SessionID: "already-live", Cwd: cwd, State: StateRunning, LastActivityAt: nowMs - 10_000})

	res := sr.Candidates("recent", 24)
	eligibleIDs := map[string]bool{}
	ineligibleReason := map[string]string{}
	for _, c := range res.Candidates {
		if c.Eligible {
			eligibleIDs[c.AgentID] = true
		} else {
			ineligibleReason[c.AgentID] = c.Reason
		}
	}
	for _, want := range []string{"claude:c-cli", "codex:x-cli", "opencode:o-cli", "pi:p-cli"} {
		if !eligibleIDs[want] {
			t.Errorf("expected %s to be eligible; candidates=%+v", want, res.Candidates)
		}
	}
	for _, excluded := range []string{"claude:local_desk", "claude:local_01abc", "codex:x-desk", "cursor:cu-desk", "codex:x-mem", "cursor-agent:pid-999"} {
		if eligibleIDs[excluded] {
			t.Errorf("excluded session %s was marked eligible", excluded)
		}
	}
	if ineligibleReason["claude:missing-dir"] != "cwd-missing" {
		t.Errorf("missing-dir reason = %q, want cwd-missing", ineligibleReason["claude:missing-dir"])
	}
	if ineligibleReason["claude:already-live"] != "already-running" {
		t.Errorf("already-live reason = %q, want already-running", ineligibleReason["claude:already-live"])
	}

	// Verify explicit desktop / unsupported session IDs are skipped in StartManualJob too.
	job, _, err := sr.StartManualJob(resumeAllRequest{
		SessionIDs: []string{"claude:local_desk", "codex:x-desk", "cursor:cu-desk", "claude:missing-dir"},
	}, "test")
	if err != nil {
		t.Fatalf("StartManualJob explicit ineligible: %v", err)
	}
	sr.WaitJob()
	if job.Started != 0 || job.Skipped != 4 {
		t.Fatalf("expected 0 started and 4 skipped, got started=%d skipped=%d items=%+v", job.Started, job.Skipped, job.Items)
	}
}

func TestResumeAllBatchRunnerCapStaggerCancelErrorIsolationAnd409(t *testing.T) {
	sr, _ := setupResumeTestEnv(t, bootIdentity{BootID: "boot-B", BootSec: 2000})
	sr.InitBoot()
	cwd := t.TempDir()
	nowMs := time.Now().UnixMilli()

	// Configure tiny stagger for fast deterministic tests.
	on := true
	zero := 0
	saveSettings(Settings{
		EnrichModel: "haiku",
		DailyCapUSD: 2.0,
		Resume: ResumeSettings{
			AutoResumeOnReboot: &on,
			MaxSessions:        3,
			DelaySec:           &zero,
			StaggerMs:          250,
		},
	})

	for i, id := range []string{"s1", "s2", "s3", "s4", "s5"} {
		seedSession(&Session{
			ID:             "claude:" + id,
			Tool:           ToolClaude,
			SessionID:      id,
			Cwd:            cwd,
			State:          StateCompleted,
			Title:          "Session " + id,
			LastActivityAt: nowMs - int64((i+1)*1000),
		})
	}

	var mu sync.Mutex
	var launched []string
	var launchAt []time.Time
	sr.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		mu.Lock()
		launched = append(launched, id)
		launchAt = append(launchAt, time.Now())
		mu.Unlock()
		if id == "claude:s2" {
			return nil, http.StatusInternalServerError, errors.New("tmux launch boom")
		}
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}

	mux := http.NewServeMux()
	registerResumeAllRoutes(mux)

	// Cap at 3 of 5 eligible; s2 fails while s1 and s3 succeed.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v3/resume/all", strings.NewReader(`{"scope":"recent","hours":24,"maxSessions":3}`)))
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v3/resume/all = %d body=%s", w.Code, w.Body.String())
	}
	sr.WaitJob()

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/resume/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/resume/status = %d", w.Code)
	}
	var stResp struct {
		Job *ResumeJob `json:"job"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stResp); err != nil || stResp.Job == nil {
		t.Fatalf("decode status: %v body=%s", err, w.Body.String())
	}
	if stResp.Job.Truncated != 2 || stResp.Job.Started != 2 || stResp.Job.Failed != 1 {
		t.Fatalf("unexpected batch result: %+v", stResp.Job)
	}
	mu.Lock()
	if len(launched) != 3 {
		t.Fatalf("launched = %v, want 3", launched)
	}
	// Stagger between s1 (started) and s2 must be >= 200ms (configured 250ms).
	if launchAt[1].Sub(launchAt[0]) < 200*time.Millisecond {
		t.Errorf("stagger too short: %v", launchAt[1].Sub(launchAt[0]))
	}
	mu.Unlock()

	// Concurrent 409 Conflict + mid-batch cancel.
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	sr.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		if id == "claude:s1" {
			close(firstEntered)
			<-releaseFirst
		}
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/api/v3/resume/all", strings.NewReader(`{"sessionIds":["claude:s1","claude:s2","claude:s3"]}`)))
	if w1.Code != http.StatusAccepted {
		t.Fatalf("first concurrent start = %d", w1.Code)
	}
	<-firstEntered

	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/api/v3/resume/all", strings.NewReader(`{"scope":"recent"}`)))
	if w2.Code != http.StatusConflict {
		t.Fatalf("second concurrent start = %d, want 409", w2.Code)
	}

	// Cancel while s1 is in flight: s2 and s3 must be cancelled without failing s1.
	wc := httptest.NewRecorder()
	mux.ServeHTTP(wc, httptest.NewRequest(http.MethodPost, "/api/v3/resume/cancel", nil))
	if wc.Code != http.StatusOK {
		t.Fatalf("POST /api/v3/resume/cancel = %d", wc.Code)
	}
	close(releaseFirst)
	sr.WaitJob()

	jobSnap, _ := sr.Status()
	if jobSnap == nil || jobSnap.Status != "cancelled" || jobSnap.Started != 1 || jobSnap.Cancelled != 2 {
		t.Fatalf("cancel result wrong: %+v", jobSnap)
	}

	// Dismiss banner persists for current boot.
	sr.mu.Lock()
	sr.state.LastBoot = &BootSnapshot{
		BootID:   "boot-A",
		BootSec:  1000,
		Sessions: []ActiveSessionSnap{{AgentID: "claude:s1", Tool: ToolClaude, SessionID: "s1", Cwd: cwd}},
	}
	sr.mu.Unlock()
	wd := httptest.NewRecorder()
	mux.ServeHTTP(wd, httptest.NewRequest(http.MethodPost, "/api/v3/resume/dismiss-banner", nil))
	if wd.Code != http.StatusOK {
		t.Fatalf("dismiss-banner = %d", wd.Code)
	}
	candResp := sr.Candidates("", 24)
	if !candResp.Boot.BannerDismissed {
		t.Fatalf("expected BannerDismissed=true after dismiss-banner")
	}

	// Verify exact JSON schema keys consumed by Web and iOS clients.
	rawCand, err := json.Marshal(candResp)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(rawCand, &m); err != nil {
		t.Fatal(err)
	}
	bootObj := m["boot"].(map[string]any)
	countsObj := m["counts"].(map[string]any)
	for _, k := range []string{"currentBootId", "lastBootCount", "unresumedLastBoot", "hasUnresumedLastBoot", "autoResumedThisBoot", "bannerDismissed"} {
		if _, ok := bootObj[k]; !ok {
			t.Errorf("missing boot JSON key %q in %v", k, bootObj)
		}
	}
	for _, k := range []string{"lastBootTotal", "lastBootEligible", "recentTotal", "recentEligible"} {
		if _, ok := countsObj[k]; !ok {
			t.Errorf("missing counts JSON key %q in %v", k, countsObj)
		}
	}
	rawJob, err := json.Marshal(jobSnap)
	if err != nil {
		t.Fatal(err)
	}
	var jm map[string]any
	if err := json.Unmarshal(rawJob, &jm); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "status", "startedAt", "total", "started", "skipped", "failed", "cancelled", "items"} {
		if _, ok := jm[k]; !ok {
			t.Errorf("missing job JSON key %q in %v", k, jm)
		}
	}
}

func TestResumeAllThreadDedupRaceBioGateAndLockFreeCallbacks(t *testing.T) {
	sr, _ := setupResumeTestEnv(t, bootIdentity{BootID: "boot-B", BootSec: 2000})
	sr.InitBoot()
	cwd := t.TempDir()
	nowMs := time.Now().UnixMilli()

	// Two sessions in the same thread: newest wins even when explicit sessionIds pass [old, new].
	seedSession(&Session{ID: "claude:old", Tool: ToolClaude, SessionID: "old", Cwd: cwd, State: StateCompleted, LastActivityAt: nowMs - 120_000})
	seedSession(&Session{ID: "claude:new", Tool: ToolClaude, SessionID: "new", Cwd: cwd, State: StateCompleted, LastActivityAt: nowMs - 10_000})
	sr.mu.Lock()
	sr.state.LastBoot = &BootSnapshot{
		BootID:  "boot-A",
		BootSec: 1000,
		Sessions: []ActiveSessionSnap{
			{AgentID: "claude:old", Tool: ToolClaude, SessionID: "old", ThreadID: "t-shared", Cwd: cwd, LastActivityAt: nowMs - 120_000},
			{AgentID: "claude:new", Tool: ToolClaude, SessionID: "new", ThreadID: "t-shared", Cwd: cwd, LastActivityAt: nowMs - 10_000},
		},
	}
	sr.mu.Unlock()
	res := sr.Candidates("last-boot", 24)
	if len(res.Candidates) != 1 || res.Candidates[0].AgentID != "claude:new" {
		t.Fatalf("thread dedup failed: got %+v", res.Candidates)
	}

	var explicitLaunched []string
	sr.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		explicitLaunched = append(explicitLaunched, id)
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	if _, _, err := sr.StartManualJob(resumeAllRequest{
		Scope:      "last-boot",
		SessionIDs: []string{"claude:old", "claude:new"},
	}, "test"); err != nil {
		t.Fatal(err)
	}
	sr.WaitJob()
	if len(explicitLaunched) != 1 || explicitLaunched[0] != "claude:new" {
		t.Fatalf("explicit oldest-first sessionIds launched %v, want [claude:new]", explicitLaunched)
	}

	// onChange callbacks must run after releasing mutexes (calling List inside callback must not deadlock).
	prFired := 0
	paneRegistry.SetOnChange(func() {
		_ = paneRegistry.List()
		prFired++
	})
	paneRegistry.Register(&PaneRegistration{AgentID: "claude:pre", PaneID: "%1", RegisteredAt: 1000, LastSeenAt: 1500})
	paneRegistry.Register(&PaneRegistration{AgentID: "claude:post", PaneID: "%2", RegisteredAt: 2500, LastSeenAt: 2600})
	if removed := paneRegistry.ClearBeforeBoot(2000, false); removed != 1 {
		t.Fatalf("ClearBeforeBoot removed = %d, want 1", removed)
	}
	if paneRegistry.Get("claude:pre") != nil || paneRegistry.Get("claude:post") == nil {
		t.Fatalf("ClearBeforeBoot did not keep post-boot pane")
	}
	if prFired < 3 {
		t.Fatalf("paneRegistry onChange fired %d times, want >= 3", prFired)
	}

	// Concurrent paneRegistry.Touch + CollectAndRecord must be race-free under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			paneRegistry.Touch("claude:post")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			sr.CollectAndRecord()
		}
	}()
	wg.Wait()

	// HostRegistry onChange + ClearBeforeBoot with a real temp unix socket (short path for macOS sun_path limit).
	sockDir, err := os.MkdirTemp("/tmp", "amh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "amh-test1234.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	hrFired := 0
	hostRegistry.SetOnChange(func() {
		_ = hostRegistry.List()
		hrFired++
	})
	if _, err := hostRegistry.Register(hostRegistration{
		HostID: "amh-test1234",
		Pid:    os.Getpid(),
		Agent:  "claude",
		Cwd:    cwd,
		Socket: sockPath,
	}); err != nil {
		t.Fatalf("hostRegistry.Register failed: %v", err)
	}
	hostRegistry.Remove("amh-test1234")
	if hrFired < 2 {
		t.Fatalf("hostRegistry onChange fired %d times, want >= 2", hrFired)
	}

	// Biometric gate covers POST /api/v3/resume/all, not GET /api/v3/resume/candidates.
	needPost, _, _ := bioPolicy(httptest.NewRequest(http.MethodPost, "/api/v3/resume/all", nil), LevelControl)
	if !needPost {
		t.Fatalf("POST /api/v3/resume/all must require biometric signature when enrolled")
	}
	needGet, _, _ := bioPolicy(httptest.NewRequest(http.MethodGet, "/api/v3/resume/candidates", nil), LevelView)
	if needGet {
		t.Fatalf("GET /api/v3/resume/candidates must not require biometric signature")
	}
	h, tok := accessHarness(t)
	k, pub := newBioKey(t)
	d := deviceStore.Lookup(tok["phone"])
	if _, err := deviceStore.SetBioKey(d.ID, pub); err != nil {
		t.Fatal(err)
	}
	const path, body = "/api/v3/resume/all", `{"scope":"recent"}`
	w := httptest.NewRecorder()
	h.ServeHTTP(w, bioReq(http.MethodPost, path, body, tok["phone"]))
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("unsigned POST /api/v3/resume/all = %d, want 428", w.Code)
	}
	signed := bioReq(http.MethodPost, path, body, tok["phone"])
	signBio(t, signed, k, body, time.Now())
	w = httptest.NewRecorder()
	h.ServeHTTP(w, signed)
	if w.Code != http.StatusOK {
		t.Fatalf("signed POST /api/v3/resume/all = %d, want 200", w.Code)
	}
}

func TestFirstRebootAfterInstallWithEmptyPreviousBootID(t *testing.T) {
	setupResumeTestEnv(t, bootIdentity{BootID: "BOOT-NEW-01", BootSec: 1700001000})
	delay := 0
	settings.mu.Lock()
	settings.v.Resume = ResumeSettings{DelaySec: &delay}
	settings.mu.Unlock()

	cwd := t.TempDir()
	seedSession(&Session{ID: "claude:first-boot", Tool: ToolClaude, SessionID: "first-boot", Cwd: cwd, State: StateCompleted, LastActivityAt: 1700000000000})
	stateFile := filepath.Join(t.TempDir(), "session-restore.json")

	// Pre-reboot snapshot has saved current sessions with empty boot ids (saved before feature/boot id existed).
	seed := `{
  "version": 1,
  "currentBootId": "",
  "currentBootSec": 0,
  "currentUpdatedAt": 1700000000000,
  "current": [
    {"agentId": "claude:first-boot", "tool": "claude", "sessionId": "first-boot", "cwd": "` + cwd + `", "lastActivityAt": 1700000000000}
  ]
}`
	if err := os.WriteFile(stateFile, []byte(seed), 0600); err != nil {
		t.Fatal(err)
	}

	sr := NewSessionRestoreManager(stateFile)
	if !sr.InitBoot() {
		t.Fatalf("InitBoot() with empty prev boot and pre-boot saved sessions = false, want true")
	}

	var resumed []string
	sr.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		resumed = append(resumed, id)
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	sr.notifyFn = func(notifyEvent) {}

	loadedCh := make(chan struct{})
	readyCh := make(chan struct{})
	close(loadedCh)
	close(readyCh)
	sr.bootRestoreLoop(context.Background(), loadedCh, readyCh, true)
	if len(resumed) != 1 || resumed[0] != "claude:first-boot" {
		t.Fatalf("first-reboot auto-resume = %v, want [claude:first-boot]", resumed)
	}
}

func TestBootRestoreSurvivesEarlyDaemonRestart(t *testing.T) {
	setupResumeTestEnv(t, bootIdentity{BootID: "BOOT-1", BootSec: 1700000000})
	delay := 0
	settings.mu.Lock()
	settings.v.Resume = ResumeSettings{DelaySec: &delay}
	settings.mu.Unlock()

	cwd := t.TempDir()
	seedSession(&Session{ID: "codex:c1", Tool: ToolCodex, SessionID: "c1", Cwd: cwd, State: StateCompleted, LastActivityAt: 1700000050000})
	stateFile := filepath.Join(t.TempDir(), "session-restore.json")

	sr1 := NewSessionRestoreManager(stateFile)
	sr1.InitBoot()
	sr1.mu.Lock()
	sr1.state.Current = []ActiveSessionSnap{
		{AgentID: "codex:c1", Tool: ToolCodex, SessionID: "c1", Cwd: cwd, LastActivityAt: 1700000050000},
	}
	sr1.state.CurrentUpdatedAt = 1700000050000
	if err := sr1.persistLocked(); err != nil {
		t.Fatal(err)
	}
	sr1.mu.Unlock()

	// Run 1 after reboot detects reboot, persists LastBoot + PendingBootRestoreBootID, then crashes before readyCh closes.
	bootIdentityFn = func() bootIdentity {
		return bootIdentity{BootID: "BOOT-2", BootSec: 1700001000}
	}
	srBootCrash := NewSessionRestoreManager(stateFile)
	if !srBootCrash.InitBoot() {
		t.Fatalf("Run 1 InitBoot() = false, want true")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	loadedCh := make(chan struct{})
	readyCh := make(chan struct{})
	close(loadedCh)
	srBootCrash.bootRestoreLoop(ctx, loadedCh, readyCh, true)

	// LaunchAgent starts Run 2 on the SAME boot (rebooted=false). It must still execute pending auto-resume once.
	srRestart := NewSessionRestoreManager(stateFile)
	if srRestart.InitBoot() {
		t.Fatalf("Run 2 InitBoot() = true, want false on same boot")
	}
	var resumed []string
	srRestart.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		resumed = append(resumed, id)
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	srRestart.notifyFn = func(notifyEvent) {}
	close(readyCh)
	srRestart.bootRestoreLoop(context.Background(), loadedCh, readyCh, false)
	if len(resumed) != 1 || resumed[0] != "codex:c1" {
		t.Fatalf("Run 2 after early crash resumed %v, want [codex:c1]", resumed)
	}

	// Run 3 on the same boot must NOT duplicate.
	srThird := NewSessionRestoreManager(stateFile)
	srThird.InitBoot()
	var resumed3 []string
	srThird.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		resumed3 = append(resumed3, id)
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	srThird.bootRestoreLoop(context.Background(), loadedCh, readyCh, false)
	if len(resumed3) != 0 {
		t.Fatalf("Run 3 duplicated boot auto-resume: %v", resumed3)
	}
}

func TestListenWithRetryRecoversTransientBindError(t *testing.T) {
	attempts := 0
	realLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = realLn.Close()

	ln, err := listenWithRetry(context.Background(), "100.68.125.93:0", func(network, addr string) (net.Listener, error) {
		attempts++
		if attempts < 3 {
			return nil, &net.OpError{Op: "listen", Net: network, Err: syscall.EADDRNOTAVAIL}
		}
		return net.Listen(network, "127.0.0.1:0")
	}, time.Millisecond, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("listenWithRetry failed: %v", err)
	}
	_ = ln.Close()
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestBootGuardSecMigrationAndSnapshotPersistRetry(t *testing.T) {
	setupResumeTestEnv(t, bootIdentity{BootID: "", BootSec: 1700005000})
	delay := 0
	settings.mu.Lock()
	settings.v.Resume = ResumeSettings{DelaySec: &delay}
	settings.mu.Unlock()

	cwd := t.TempDir()
	seedSession(&Session{ID: "claude:mig-1", Tool: ToolClaude, SessionID: "mig-1", Cwd: cwd, State: StateCompleted, LastActivityAt: 1700004000000})
	stateDir := t.TempDir()
	stateFile := filepath.Join(stateDir, "session-restore.json")

	// Pre-boot snapshot before reboot with sec-only boot detection on run 1.
	if err := os.WriteFile(stateFile, []byte(`{"version":1,"currentBootId":"OLD","currentBootSec":1700000000,"currentUpdatedAt":1700004000000,"current":[{"agentId":"claude:mig-1","tool":"claude","sessionId":"mig-1","cwd":"`+cwd+`","lastActivityAt":1700004000000}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sr1 := NewSessionRestoreManager(stateFile)
	if !sr1.InitBoot() {
		t.Fatal("expected reboot with sec fallback")
	}
	sr1.mu.Lock()
	if sr1.state.PendingBootRestoreBootID != "sec:1700005000" {
		t.Fatalf("pending = %q, want sec:1700005000", sr1.state.PendingBootRestoreBootID)
	}
	sr1.mu.Unlock()

	// Run 2 on the same boot discovers the UUID later: InitBoot must migrate pending guard and bootRestoreLoop must run.
	bootIdentityFn = func() bootIdentity { return bootIdentity{BootID: "BOOT-UUID-5", BootSec: 1700005000} }
	sr2 := NewSessionRestoreManager(stateFile)
	if sr2.InitBoot() {
		t.Fatal("same boot should not re-trigger InitBoot reboot")
	}
	var resumed []string
	sr2.resumeFn = func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error) {
		resumed = append(resumed, id)
		return &terminalStarted{Session: id, HostID: "h-" + id}, http.StatusOK, nil
	}
	sr2.notifyFn = func(notifyEvent) {}
	loadedCh, readyCh := make(chan struct{}), make(chan struct{})
	close(loadedCh)
	close(readyCh)
	sr2.bootRestoreLoop(context.Background(), loadedCh, readyCh, false)
	if len(resumed) != 1 || resumed[0] != "claude:mig-1" {
		t.Fatalf("UUID-migrated boot restore = %v, want [claude:mig-1]", resumed)
	}

	// Failed snapshot persist must mark snapshotDirty and retry on the next collection even if unchanged.
	badFile := filepath.Join(t.TempDir(), "not-a-dir")
	_ = os.WriteFile(badFile, []byte("x"), 0o600)
	srDirty := NewSessionRestoreManager(filepath.Join(badFile, "session-restore.json"))
	srDirty.recordSnapshot([]ActiveSessionSnap{{AgentID: "claude:d1", Tool: ToolClaude, SessionID: "d1", Cwd: cwd, LastActivityAt: 1700005100000}}, time.UnixMilli(1700005100000))
	srDirty.mu.Lock()
	if !srDirty.snapshotDirty {
		t.Fatal("expected snapshotDirty=true when persistLocked failed")
	}
	srDirty.mu.Unlock()
	srDirty.path = filepath.Join(t.TempDir(), "recovered.json")
	srDirty.recordSnapshot([]ActiveSessionSnap{{AgentID: "claude:d1", Tool: ToolClaude, SessionID: "d1", Cwd: cwd, LastActivityAt: 1700005100000}}, time.UnixMilli(1700005130000))
	srDirty.mu.Lock()
	if srDirty.snapshotDirty {
		t.Fatal("expected snapshotDirty=false after retry persist succeeded")
	}
	srDirty.mu.Unlock()
	if _, err := os.Stat(srDirty.path); err != nil {
		t.Fatalf("expected recovered snapshot file on disk: %v", err)
	}
}
