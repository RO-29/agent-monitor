package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ActiveSessionSnap captures one live terminal CLI session for post-reboot restore.
type ActiveSessionSnap struct {
	AgentID        string `json:"agentId"`
	Tool           Tool   `json:"tool"`
	SessionID      string `json:"sessionId"`
	ThreadID       string `json:"threadId,omitempty"`
	Cwd            string `json:"cwd"`
	Title          string `json:"title,omitempty"`
	Branch         string `json:"branch,omitempty"`
	Model          string `json:"model,omitempty"`
	Profile        string `json:"profile,omitempty"`
	Source         string `json:"source"`
	LastActivityAt int64  `json:"lastActivityAt"`
	CapturedAt     int64  `json:"capturedAt"`
}

// BootSnapshot stores the live terminal CLI sessions captured before the previous Mac reboot.
type BootSnapshot struct {
	BootID             string              `json:"bootId"`
	BootSec            int64               `json:"bootSec"`
	CapturedAt         int64               `json:"capturedAt"`
	DetectedAt         int64               `json:"detectedAt"`
	DismissedForBootID string              `json:"dismissedForBootId,omitempty"`
	Sessions           []ActiveSessionSnap `json:"sessions"`
}

type ResumeItemStatus string

const (
	ResumeItemQueued    ResumeItemStatus = "queued"
	ResumeItemStarting  ResumeItemStatus = "starting"
	ResumeItemStarted   ResumeItemStatus = "started"
	ResumeItemSkipped   ResumeItemStatus = "skipped"
	ResumeItemFailed    ResumeItemStatus = "failed"
	ResumeItemCancelled ResumeItemStatus = "cancelled"
)

type ResumeJobItem struct {
	Readiness string           `json:"readiness,omitempty"`
	AgentID   string           `json:"agentId"`
	Tool      Tool             `json:"tool"`
	SessionID string           `json:"sessionId"`
	ThreadID  string           `json:"threadId,omitempty"`
	Title     string           `json:"title,omitempty"`
	Cwd       string           `json:"cwd"`
	Status    ResumeItemStatus `json:"status"`
	Reason    string           `json:"reason,omitempty"`
	Error     string           `json:"error,omitempty"`
	HostID    string           `json:"hostId,omitempty"`
	Tmux      string           `json:"tmux,omitempty"`
	Attach    string           `json:"attach,omitempty"`
	StartedAt int64            `json:"startedAt,omitempty"`
	EndedAt   int64            `json:"endedAt,omitempty"`
}

type ResumeJob struct {
	ID          string          `json:"id"`
	Trigger     string          `json:"trigger"`
	Scope       string          `json:"scope"`
	Status      string          `json:"status"`
	StartedAt   int64           `json:"startedAt"`
	FinishedAt  int64           `json:"finishedAt,omitempty"`
	Total       int             `json:"total"`
	Queued      int             `json:"queued"`
	Starting    int             `json:"starting"`
	Started     int             `json:"started"`
	Skipped     int             `json:"skipped"`
	Failed      int             `json:"failed"`
	Cancelled   int             `json:"cancelled"`
	MaxSessions int             `json:"maxSessions"`
	Truncated   int             `json:"truncated,omitempty"`
	Items       []ResumeJobItem `json:"items"`
}

type SessionRestoreState struct {
	Version                  int                 `json:"version"`
	CurrentBootID            string              `json:"currentBootId"`
	CurrentBootSec           int64               `json:"currentBootSec"`
	CurrentUpdatedAt         int64               `json:"currentUpdatedAt"`
	Current                  []ActiveSessionSnap `json:"current"`
	LastBoot                 *BootSnapshot       `json:"lastBoot,omitempty"`
	PendingBootRestoreBootID string              `json:"pendingBootRestoreBootId,omitempty"`
	AutoResumedBootID        string              `json:"autoResumedBootId,omitempty"`
	AutoResumedAt            int64               `json:"autoResumedAt,omitempty"`
	LastRun                  *ResumeJob          `json:"lastRun,omitempty"`
	LastBootRun              *ResumeJob          `json:"lastBootRun,omitempty"`
}

type ResumeCandidate struct {
	AgentID        string `json:"agentId"`
	Tool           Tool   `json:"tool"`
	SessionID      string `json:"sessionId"`
	ThreadID       string `json:"threadId,omitempty"`
	Title          string `json:"title"`
	Cwd            string `json:"cwd"`
	Repo           string `json:"repo"`
	Branch         string `json:"branch,omitempty"`
	Model          string `json:"model,omitempty"`
	LastActivityAt int64  `json:"lastActivityAt"`
	Source         string `json:"source"`
	Eligible       bool   `json:"eligible"`
	Reason         string `json:"reason,omitempty"`
}

type ResumeBootInfo struct {
	CurrentBootID        string `json:"currentBootId"`
	CurrentBootSec       int64  `json:"currentBootSec"`
	LastBootID           string `json:"lastBootId,omitempty"`
	LastBootCapturedAt   int64  `json:"lastBootCapturedAt,omitempty"`
	LastBootDetectedAt   int64  `json:"lastBootDetectedAt,omitempty"`
	LastBootCount        int    `json:"lastBootCount"`
	UnresumedLastBoot    int    `json:"unresumedLastBoot"`
	HasUnresumedLastBoot bool   `json:"hasUnresumedLastBoot"`
	BannerDismissed      bool   `json:"bannerDismissed"`
	AutoResumedThisBoot  bool   `json:"autoResumedThisBoot"`
	AutoResumedAt        int64  `json:"autoResumedAt,omitempty"`
}

type ResumeCounts struct {
	LastBootTotal    int `json:"lastBootTotal"`
	LastBootEligible int `json:"lastBootEligible"`
	RecentTotal      int `json:"recentTotal"`
	RecentEligible   int `json:"recentEligible"`
}

type ResumeCandidatesResponse struct {
	DefaultScope string            `json:"defaultScope"`
	Scope        string            `json:"scope"`
	Hours        int               `json:"hours"`
	Boot         ResumeBootInfo    `json:"boot"`
	Settings     ResumeSettings    `json:"settings"`
	Counts       ResumeCounts      `json:"counts"`
	Candidates   []ResumeCandidate `json:"candidates"`
	ActiveJob    *ResumeJob        `json:"activeJob,omitempty"`
	LastBootRun  *ResumeJob        `json:"lastBootRun,omitempty"`
}

type resumeAllRequest struct {
	Scope       string   `json:"scope"`
	SessionIDs  []string `json:"sessionIds"`
	Hours       int      `json:"hours"`
	MaxSessions int      `json:"maxSessions"`
}

// Package hooks swapped by tests for deterministic boot, live-process, and launch behavior.
var (
	bootIdentityFn       = systemBootIdentity
	claudeLiveSessionsFn = claudeLiveSessions
	opencodeActiveFn     = opencodeWatchedActive
	piActiveFn           = func(id string) bool { return piExt != nil && piExt.Active(id) }
	sessionRestoreMu     sync.Mutex
	sessionRestore       *SessionRestoreManager
)

const sessionRestoreSchemaVersion = 1

var (
	errResumeJobRunning = errors.New("a resume batch is already running")
	errBootGuardPersist = errors.New("persist boot restore guard")
)

type SessionRestoreManager struct {
	path             string
	pollInterval     time.Duration
	debounceInterval time.Duration
	emptyGrace       time.Duration
	nowFn            func() time.Time
	collectFn        func(nowMs int64) []ActiveSessionSnap
	resumeFn         func(id, prompt string, attachments []string, origin ...string) (*terminalStarted, int, error)
	publishFn        func(job *ResumeJob)
	notifyFn         func(ev notifyEvent)

	mu                 sync.Mutex
	state              SessionRestoreState
	missingSince       map[string]time.Time
	initPersistFailed  bool
	persistBlockedErr  error
	persistBlockedPath string
	snapshotDirty      bool
	activeJob          *ResumeJob
	activeCancel       context.CancelFunc
	activeDone         chan struct{}
	baseCtx            context.Context
	changeCh           chan struct{}
	started            bool
}

func NewSessionRestoreManager(path string) *SessionRestoreManager {
	sr := &SessionRestoreManager{
		path:             path,
		pollInterval:     30 * time.Second,
		debounceInterval: 3 * time.Second,
		emptyGrace:       60 * time.Second,
		nowFn:            time.Now,
		collectFn:        collectLiveCLISessions,
		resumeFn:         resumeSession,
		publishFn: func(job *ResumeJob) {
			if job != nil {
				publishV3("resume-all", "resume", job)
			}
		},
		notifyFn: func(ev notifyEvent) {
			if orchMgr != nil {
				orchMgr.notify(ev)
			}
		},
		state:        SessionRestoreState{Version: 1, Current: []ActiveSessionSnap{}},
		missingSince: map[string]time.Time{},
		baseCtx:      context.Background(),
		changeCh:     make(chan struct{}, 1),
	}
	sr.loadFromDisk()
	return sr
}

func ensureSessionRestore() *SessionRestoreManager {
	sessionRestoreMu.Lock()
	defer sessionRestoreMu.Unlock()
	if sessionRestore == nil {
		sessionRestore = NewSessionRestoreManager(filepath.Join(stateDir(), "session-restore.json"))
		sessionRestore.InitBoot()
	}
	return sessionRestore
}

func (sr *SessionRestoreManager) loadFromDisk() {
	if sr.path == "" {
		return
	}
	raw, err := os.ReadFile(sr.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		log.Printf("session-restore: read %s failed: %v", sr.path, err)
		sr.mu.Lock()
		sr.persistBlockedErr = fmt.Errorf("read session-restore state: %w", err)
		sr.persistBlockedPath = sr.path
		sr.mu.Unlock()
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		badPath := sr.path + ".bad"
		rerr := os.Rename(sr.path, badPath)
		sr.mu.Lock()
		if rerr != nil {
			sr.persistBlockedErr = fmt.Errorf("empty session-restore state (rename failed: %w)", rerr)
		} else {
			sr.persistBlockedErr = fmt.Errorf("empty session-restore state moved to %s", badPath)
		}
		sr.persistBlockedPath = sr.path
		sr.mu.Unlock()
		return
	}
	// Decode version first so a future schema with changed field shapes is never renamed as corrupt.
	var hdr struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &hdr); err == nil && hdr.Version > sessionRestoreSchemaVersion {
		log.Printf("session-restore: unsupported future schema version %d (max %d); refusing overwrite", hdr.Version, sessionRestoreSchemaVersion)
		sr.mu.Lock()
		sr.persistBlockedErr = fmt.Errorf("unsupported session-restore schema version %d", hdr.Version)
		sr.persistBlockedPath = sr.path
		sr.mu.Unlock()
		return
	}
	var st SessionRestoreState
	if err := json.Unmarshal(raw, &st); err != nil {
		badPath := sr.path + ".bad"
		rerr := os.Rename(sr.path, badPath)
		log.Printf("session-restore: corrupt %s moved to %s (rename err=%v): %v", sr.path, badPath, rerr, err)
		sr.mu.Lock()
		if rerr != nil {
			sr.persistBlockedErr = fmt.Errorf("corrupt session-restore state (rename failed: %w)", rerr)
		} else {
			sr.persistBlockedErr = fmt.Errorf("session-restore state was corrupt and moved to %s", badPath)
		}
		sr.persistBlockedPath = sr.path
		sr.mu.Unlock()
		return
	}
	if st.Version > sessionRestoreSchemaVersion {
		log.Printf("session-restore: unsupported future schema version %d (max %d); refusing overwrite", st.Version, sessionRestoreSchemaVersion)
		sr.mu.Lock()
		sr.persistBlockedErr = fmt.Errorf("unsupported session-restore schema version %d", st.Version)
		sr.persistBlockedPath = sr.path
		sr.mu.Unlock()
		return
	}
	if st.Version == 0 {
		st.Version = sessionRestoreSchemaVersion
	}
	if st.Current == nil {
		st.Current = []ActiveSessionSnap{}
	}
	sr.mu.Lock()
	sr.state = st
	sr.mu.Unlock()
}

func (sr *SessionRestoreManager) persistLocked() error {
	if sr.persistBlockedErr != nil && sr.persistBlockedPath == sr.path {
		return sr.persistBlockedErr
	}
	if sr.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(sr.path), 0o755); err != nil {
		log.Printf("session-restore: mkdir failed: %v", err)
		return err
	}
	if err := writeFileAtomic(sr.path, sr.state); err != nil {
		log.Printf("session-restore: write failed: %v", err)
		return err
	}
	return nil
}

// compareBoot decides reboot status without mixing UUID and boottime formats.
func compareBoot(prevID string, prevSec int64, cur bootIdentity) (rebooted bool, certain bool) {
	if prevID != "" && cur.BootID != "" {
		return prevID != cur.BootID, true
	}
	if prevSec > 0 && cur.BootSec > 0 {
		diff := cur.BootSec - prevSec
		if diff < 0 {
			diff = -diff
		}
		return diff > 5, true
	}
	return false, false
}

// NotifyChange triggers a debounced live snapshot check without holding any lock.
func (sr *SessionRestoreManager) NotifyChange() {
	if sr == nil {
		return
	}
	select {
	case sr.changeCh <- struct{}{}:
	default:
	}
}

func bootGuardKey(bootID string, bootSec int64) string {
	if bootID != "" {
		return bootID
	}
	if bootSec > 0 {
		return fmt.Sprintf("sec:%d", bootSec)
	}
	return ""
}

func bootGuardMatches(saved, bootID string, bootSec int64) bool {
	if saved == "" {
		return false
	}
	if bootID != "" && saved == bootID {
		return true
	}
	return bootSec > 0 && saved == fmt.Sprintf("sec:%d", bootSec)
}

// InitBoot detects a real Mac reboot versus a normal daemon restart and promotes lastBoot atomically.
func (sr *SessionRestoreManager) InitBoot() bool {
	boot := bootIdentityFn()
	if boot.BootSec == 0 {
		time.Sleep(50 * time.Millisecond)
		if retry := bootIdentityFn(); retry.BootSec > 0 || (boot.BootID == "" && retry.BootID != "") {
			if retry.BootID != "" {
				boot.BootID = retry.BootID
			}
			if retry.BootSec > 0 {
				boot.BootSec = retry.BootSec
			}
		}
	}
	nowMs := sr.nowFn().UnixMilli()

	sr.mu.Lock()
	prevBootID := sr.state.CurrentBootID
	prevBootSec := sr.state.CurrentBootSec
	rebooted, _ := compareBoot(prevBootID, prevBootSec, boot)
	// Treat pre-upgrade snapshots with empty boot ids as a reboot when saved before this boot started.
	if !rebooted && prevBootID == "" && prevBootSec == 0 && len(sr.state.Current) > 0 && (boot.BootID != "" || boot.BootSec > 0) {
		if sr.state.CurrentUpdatedAt == 0 || boot.BootSec == 0 || sr.state.CurrentUpdatedAt < boot.BootSec*1000 {
			rebooted = true
		}
	}
	if rebooted {
		// Always replace LastBoot on a confirmed reboot so an empty boot never resurrects an older boot.
		if len(sr.state.Current) > 0 {
			sr.state.LastBoot = &BootSnapshot{
				BootID:     prevBootID,
				BootSec:    prevBootSec,
				CapturedAt: sr.state.CurrentUpdatedAt,
				DetectedAt: nowMs,
				Sessions:   cloneSnaps(sr.state.Current),
			}
		} else {
			sr.state.LastBoot = nil
		}
		sr.state.CurrentBootID = boot.BootID
		sr.state.CurrentBootSec = boot.BootSec
		sr.state.CurrentUpdatedAt = 0
		sr.state.Current = []ActiveSessionSnap{}
		sr.state.PendingBootRestoreBootID = bootGuardKey(boot.BootID, boot.BootSec)
		sr.missingSince = map[string]time.Time{}
		sr.initPersistFailed = sr.persistLocked() != nil
	} else {
		changed := false
		if sr.state.CurrentBootID == "" && boot.BootID != "" {
			sr.state.CurrentBootID = boot.BootID
			changed = true
		}
		if sr.state.CurrentBootSec == 0 && boot.BootSec > 0 {
			sr.state.CurrentBootSec = boot.BootSec
			changed = true
		}
		if canonical := bootGuardKey(sr.state.CurrentBootID, sr.state.CurrentBootSec); canonical != "" {
			if bootGuardMatches(sr.state.PendingBootRestoreBootID, sr.state.CurrentBootID, sr.state.CurrentBootSec) && sr.state.PendingBootRestoreBootID != canonical {
				sr.state.PendingBootRestoreBootID = canonical
				changed = true
			}
			if bootGuardMatches(sr.state.AutoResumedBootID, sr.state.CurrentBootID, sr.state.CurrentBootSec) && sr.state.AutoResumedBootID != canonical {
				sr.state.AutoResumedBootID = canonical
				changed = true
			}
		}
		if sr.state.Version == 0 {
			sr.state.Version = 1
			changed = true
		}
		if changed {
			if sr.persistLocked() != nil {
				sr.initPersistFailed = true
			}
		}
	}
	sr.mu.Unlock()

	if rebooted {
		clearAll := boot.BootSec <= 0
		bootMs := boot.BootSec * 1000
		if paneRegistry != nil {
			if dropped := paneRegistry.ClearBeforeBoot(bootMs, clearAll); dropped > 0 {
				log.Printf("session-restore: cleared %d pre-boot pane registration(s)", dropped)
			}
		}
		if hostRegistry != nil {
			if dropped := hostRegistry.ClearBeforeBoot(bootMs, clearAll); dropped > 0 {
				log.Printf("session-restore: cleared %d pre-boot host registration(s)", dropped)
			}
		}
		log.Printf("session-restore: detected Mac reboot (%s/%d -> %s/%d)", prevBootID, prevBootSec, boot.BootID, boot.BootSec)
	}
	return rebooted
}

// Start wires registry listeners, shutdown flush, periodic snapshot collection, and boot restore.
func (sr *SessionRestoreManager) Start(ctx context.Context, loadedCh, readyCh <-chan struct{}, rebooted bool) {
	sr.mu.Lock()
	if sr.started {
		sr.mu.Unlock()
		return
	}
	sr.started = true
	if ctx != nil {
		sr.baseCtx = ctx
	}
	sr.mu.Unlock()

	if paneRegistry != nil {
		paneRegistry.SetOnChange(sr.NotifyChange)
	}
	if hostRegistry != nil {
		hostRegistry.SetOnChange(sr.NotifyChange)
	}
	onShutdown(sr.FlushOnShutdown)

	go sr.collectorLoop(ctx, loadedCh)
	go sr.bootRestoreLoop(ctx, loadedCh, readyCh, rebooted)
}

func (sr *SessionRestoreManager) collectorLoop(ctx context.Context, loadedCh <-chan struct{}) {
	if loadedCh != nil {
		select {
		case <-ctx.Done():
			return
		case <-loadedCh:
		}
	}
	sr.CollectAndRecord()

	tick := time.NewTicker(sr.pollInterval)
	defer tick.Stop()
	var debounce *time.Timer
	var debounceCh <-chan time.Time
	stopDebounce := func() {
		if debounce != nil {
			if !debounce.Stop() {
				select {
				case <-debounce.C:
				default:
				}
			}
			debounce = nil
			debounceCh = nil
		}
	}
	defer stopDebounce()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sr.changeCh:
			if debounce == nil {
				debounce = time.NewTimer(sr.debounceInterval)
				debounceCh = debounce.C
			} else {
				if !debounce.Stop() {
					select {
					case <-debounce.C:
					default:
					}
				}
				debounce.Reset(sr.debounceInterval)
			}
		case <-debounceCh:
			debounce = nil
			debounceCh = nil
			sr.CollectAndRecord()
		case <-tick.C:
			sr.CollectAndRecord()
		}
	}
}

func (sr *SessionRestoreManager) CollectAndRecord() {
	now := sr.nowFn()
	snaps := sr.collectFn(now.UnixMilli())
	sr.recordSnapshot(snaps, now)
}

// recordSnapshot applies a per-session removal grace window so partial or full shutdown teardown preserves state.
func (sr *SessionRestoreManager) recordSnapshot(snaps []ActiveSessionSnap, now time.Time) {
	nowMs := now.UnixMilli()
	sr.mu.Lock()
	defer sr.mu.Unlock()

	if sr.missingSince == nil {
		sr.missingSince = map[string]time.Time{}
	}
	liveByID := make(map[string]ActiveSessionSnap, len(snaps))
	for _, s := range snaps {
		liveByID[s.AgentID] = s
		delete(sr.missingSince, s.AgentID)
	}

	merged := make([]ActiveSessionSnap, 0, len(snaps)+len(sr.state.Current))
	for _, s := range snaps {
		merged = append(merged, s)
	}
	for _, prev := range sr.state.Current {
		if _, alive := liveByID[prev.AgentID]; alive {
			continue
		}
		since, ok := sr.missingSince[prev.AgentID]
		if !ok || since.IsZero() {
			sr.missingSince[prev.AgentID] = now
			merged = append(merged, prev)
			continue
		}
		if now.Sub(since) < sr.emptyGrace {
			merged = append(merged, prev)
			continue
		}
		delete(sr.missingSince, prev.AgentID)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].LastActivityAt != merged[j].LastActivityAt {
			return merged[i].LastActivityAt > merged[j].LastActivityAt
		}
		return merged[i].AgentID < merged[j].AgentID
	})

	changed := !snapsEqual(sr.state.Current, merged)
	periodicRefresh := len(merged) > 0 && (sr.state.CurrentUpdatedAt == 0 || nowMs-sr.state.CurrentUpdatedAt >= 5*60*1000)
	sr.state.Current = merged
	if changed || periodicRefresh || sr.snapshotDirty {
		prevUpdated := sr.state.CurrentUpdatedAt
		if len(merged) > 0 || changed {
			sr.state.CurrentUpdatedAt = nowMs
		}
		if sr.persistLocked() != nil {
			if !changed {
				sr.state.CurrentUpdatedAt = prevUpdated
			}
			sr.snapshotDirty = true
		} else {
			sr.snapshotDirty = false
		}
	}
}

// FlushOnShutdown merges live sessions into Current and never drops saved sessions during shutdown teardown.
func (sr *SessionRestoreManager) FlushOnShutdown() {
	now := sr.nowFn()
	snaps := sr.collectFn(now.UnixMilli())
	if len(snaps) == 0 {
		return
	}
	sr.mu.Lock()
	byID := make(map[string]ActiveSessionSnap, len(sr.state.Current)+len(snaps))
	for _, prev := range sr.state.Current {
		byID[prev.AgentID] = prev
	}
	for _, s := range snaps {
		byID[s.AgentID] = s
		delete(sr.missingSince, s.AgentID)
	}
	merged := make([]ActiveSessionSnap, 0, len(byID))
	for _, s := range byID {
		merged = append(merged, s)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].LastActivityAt != merged[j].LastActivityAt {
			return merged[i].LastActivityAt > merged[j].LastActivityAt
		}
		return merged[i].AgentID < merged[j].AgentID
	})
	sr.state.Current = merged
	sr.state.CurrentUpdatedAt = now.UnixMilli()
	_ = sr.persistLocked()
	sr.mu.Unlock()
}

func (sr *SessionRestoreManager) clearPendingBootRestore(bootID string, bootSec int64) {
	if bootID == "" && bootSec <= 0 {
		return
	}
	sr.mu.Lock()
	if bootGuardMatches(sr.state.PendingBootRestoreBootID, bootID, bootSec) {
		sr.state.PendingBootRestoreBootID = ""
		_ = sr.persistLocked()
	}
	sr.mu.Unlock()
}

func (sr *SessionRestoreManager) bootRestoreLoop(ctx context.Context, loadedCh, readyCh <-chan struct{}, rebooted bool) {
	sr.mu.Lock()
	pending := bootGuardMatches(sr.state.PendingBootRestoreBootID, sr.state.CurrentBootID, sr.state.CurrentBootSec)
	sr.mu.Unlock()
	if !rebooted && !pending {
		return
	}
	if loadedCh != nil {
		select {
		case <-ctx.Done():
			return
		case <-loadedCh:
		}
	}
	if readyCh != nil {
		select {
		case <-ctx.Done():
			return
		case <-readyCh:
		}
	}

	sr.mu.Lock()
	bootID := sr.state.CurrentBootID
	bootSec := sr.state.CurrentBootSec
	initFailed := sr.initPersistFailed
	sr.mu.Unlock()

	if n := reconcilePreBootStates(bootSec*1000, bootSec <= 0); n > 0 {
		log.Printf("session-restore: reconciled %d pre-boot active session(s) to completed", n)
	}
	if initFailed {
		log.Printf("session-restore: boot auto-resume skipped because boot state persistence failed")
		return
	}
	guardKey := bootGuardKey(bootID, bootSec)
	if guardKey == "" {
		return
	}
	eff := effectiveResumeSettings(getSettings().Resume)
	if !eff.AutoResumeEnabled() || os.Getenv("AGENT_MONITOR_NO_RESUME") == "1" {
		sr.clearPendingBootRestore(bootID, bootSec)
		return
	}

	sr.mu.Lock()
	alreadyDone := bootGuardMatches(sr.state.AutoResumedBootID, bootID, bootSec)
	hasSessions := sr.state.LastBoot != nil && len(sr.state.LastBoot.Sessions) > 0
	sr.mu.Unlock()
	if alreadyDone || !hasSessions {
		sr.clearPendingBootRestore(bootID, bootSec)
		return
	}

	if d := eff.DelaySeconds(); d > 0 {
		timer := time.NewTimer(time.Duration(d) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	// Wait for any in-flight manual batch and re-check settings before starting the boot job.
	var job *ResumeJob
	var startedAsync bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return
		}
		sr.WaitJob()
		eff = effectiveResumeSettings(getSettings().Resume)
		if !eff.AutoResumeEnabled() || os.Getenv("AGENT_MONITOR_NO_RESUME") == "1" {
			sr.clearPendingBootRestore(bootID, bootSec)
			return
		}
		job, startedAsync, err = sr.startJob(ctx, "boot", resumeAllRequest{
			Scope:       "last-boot",
			MaxSessions: eff.MaxSessions,
		}, eff.StaggerMs, "Mac restart", guardKey)
		if errors.Is(err, errResumeJobRunning) {
			continue
		}
		break
	}
	if err != nil {
		log.Printf("session-restore: boot auto-resume skipped: %v", err)
		if ctx.Err() == nil && !errors.Is(err, errBootGuardPersist) {
			sr.clearPendingBootRestore(bootID, bootSec)
		}
		return
	}
	if startedAsync {
		sr.WaitJob()
		sr.mu.Lock()
		if sr.state.LastBootRun != nil {
			job = cloneJob(sr.state.LastBootRun)
		}
		sr.mu.Unlock()
	}
	sr.clearPendingBootRestore(bootID, bootSec)
	if job == nil || job.Total == 0 {
		return
	}
	kind := "finished"
	if job.Failed > 0 && job.Started == 0 {
		kind = "error"
	}
	sr.notifyFn(notifyEvent{
		Kind:  kind,
		Title: fmt.Sprintf("Restored %d of %d sessions after restart", job.Started, job.Total),
		Body:  fmt.Sprintf("Started %d, skipped %d, failed %d.", job.Started, job.Skipped, job.Failed),
	})
}

// liveOwnershipIndex caches process/host/pane/live-file ownership once per candidate build or reconciliation.
type liveOwnershipIndex struct {
	hosts       map[string]bool
	panes       map[string]bool
	claudeLive  map[string]bool
	resumeProcs map[string]bool
}

func newLiveOwnershipIndex() *liveOwnershipIndex {
	idx := &liveOwnershipIndex{
		hosts:       map[string]bool{},
		panes:       map[string]bool{},
		claudeLive:  map[string]bool{},
		resumeProcs: map[string]bool{},
	}
	movedPids := map[int]string{}
	if hostRegistry != nil {
		for _, h := range hostRegistry.List() {
			if h.SessionID == "" {
				continue
			}
			idx.hosts[h.SessionID] = true
			if t := normalizeHostTool(Tool(h.Agent)); t != "" {
				idx.hosts[sid(t, h.SessionID)] = true
			}
			if h.AgentPid > 0 {
				movedPids[h.AgentPid] = h.SessionID
			}
		}
	}
	if paneRegistry != nil {
		for _, reg := range paneRegistry.List() {
			if reg == nil {
				continue
			}
			if reg.Pid > 0 && !pidAlive(reg.Pid) {
				continue
			}
			idx.panes[reg.AgentID] = true
			if reg.SessionID != "" {
				idx.panes[reg.SessionID] = true
			}
		}
	}
	for raw := range claudeLiveSessionsFn() {
		if raw != "" {
			idx.claudeLive[raw] = true
		}
	}
	for _, line := range strings.Split(psCommandsFn(), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || slices.Contains(f, "--fork-session") {
			continue
		}
		base := filepath.Base(f[1])
		var tool Tool
		switch base {
		case "claude":
			tool = ToolClaude
		case "codex":
			tool = ToolCodex
		default:
			if !isClaudeDesktopCmd(f[1]) {
				continue
			}
			tool = ToolClaude
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid <= 0 || !ownerPidAliveFn(pid) {
			continue
		}
		for i := 2; i < len(f); i++ {
			var raw string
			switch {
			case strings.HasPrefix(f[i], "--resume="):
				raw = strings.TrimPrefix(f[i], "--resume=")
			case strings.HasPrefix(f[i], "--session-id="):
				raw = strings.TrimPrefix(f[i], "--session-id=")
			case i+1 < len(f) && (f[i] == "--resume" || f[i] == "-r" || f[i] == "--session-id" || (tool == ToolCodex && f[i] == "resume")):
				raw = f[i+1]
			}
			if raw == "" || strings.HasPrefix(raw, "-") {
				continue
			}
			if cur, ok := movedPids[pid]; ok && cur != raw {
				continue
			}
			idx.resumeProcs[sid(tool, raw)] = true
			break
		}
	}
	return idx
}

func (idx *liveOwnershipIndex) hasOwner(s *Session, trustPane bool) bool {
	if s == nil {
		return false
	}
	if idx.hosts[s.ID] || idx.hosts[s.SessionID] {
		return true
	}
	if trustPane && (idx.panes[s.ID] || idx.panes[s.SessionID]) {
		return true
	}
	if s.Tool == ToolClaude && idx.claudeLive[s.SessionID] {
		return true
	}
	if idx.resumeProcs[s.ID] {
		return true
	}
	if s.Tool == ToolOpencode && opencodeActiveFn(s.ID) {
		return true
	}
	if s.Tool == ToolPi && piActiveFn(s.ID) {
		return true
	}
	return orchDrivenLive(s)
}

func (idx *liveOwnershipIndex) isRunning(s *Session) bool {
	if s == nil {
		return false
	}
	switch s.State {
	case StateRunning, StateAwaitingInput, StateAwaitingPermission, StateIdle:
		return true
	}
	return idx.hasOwner(s, false)
}

// reconcilePreBootStates downgrades dead pre-boot CLI sessions atomically so live hooks are never clobbered.
func reconcilePreBootStates(bootMs int64, clearAll bool) int {
	if store == nil || (bootMs <= 0 && !clearAll) {
		return 0
	}
	idx := newLiveOwnershipIndex()
	reconciled := 0
	for _, s := range store.All() {
		if s == nil || isDesktopSession(s) || !isCLITool(s) {
			continue
		}
		switch s.State {
		case StateRunning, StateAwaitingInput, StateAwaitingPermission, StateIdle:
		default:
			continue
		}
		if !clearAll {
			activity := s.LastActivityAt
			if activity == 0 {
				activity = s.StartedAt
			}
			if activity == 0 || activity >= bootMs {
				continue
			}
		}
		// Never trust saved s.Pid across a reboot because the OS can reuse PIDs for unrelated processes.
		if idx.hasOwner(s, true) {
			continue
		}
		if store.CompareAndSetState(s.ID, s.State, s.LastActivityAt, StateCompleted, true) {
			reconciled++
		}
	}
	return reconciled
}

func isCLITool(s *Session) bool {
	if s == nil {
		return false
	}
	if s.Tool == ToolCursorAgent || strings.HasPrefix(s.SessionID, "pid-") {
		return false
	}
	return lifecycleAgent(s)
}

func isDesktopSession(s *Session) bool {
	if s == nil {
		return false
	}
	switch s.Tool {
	case ToolClaude:
		return s.Entrypoint == "claude-desktop" ||
			s.Entrypoint == "local-agent" ||
			isClaudeDesktopID(s.ID, s.SessionID, s.SessionID) ||
			isClaudeDesktopSession(s.ID)
	case ToolCodex:
		return s.Entrypoint == "codex-desktop"
	case ToolCursor:
		return strings.HasPrefix(s.TranscriptPath, cursorDeskPrefix) ||
			strings.HasPrefix(s.TranscriptPath, cursorHostPrefix) ||
			strings.HasPrefix(s.TranscriptPath, "cursor-desk://") ||
			strings.Contains(s.TranscriptPath, "state.vscdb") ||
			s.Entrypoint == "cursor-desktop" ||
			s.Entrypoint == "grok-build"
	}
	return false
}

func orchDrivenLive(s *Session) bool {
	if s == nil {
		return false
	}
	if orchMgr != nil && orchMgr.DrivenLive(s.SessionID) {
		return true
	}
	if drivenSessionFn != nil && drivenSessionFn(s.SessionID) {
		return true
	}
	if d := orchDrivenFor([]string{s.ID}); d != "" && orchMgr != nil && orchMgr.procAlive(d) {
		return true
	}
	return false
}

func hasLiveOwner(s *Session) bool {
	if s == nil {
		return false
	}
	if hostForSession(s.ID) != nil {
		return true
	}
	if pid := agentPidOf(s.ID); pid > 0 && pidAlive(pid) {
		return true
	}
	if liveSessionOwner(s.ID) != nil {
		return true
	}
	if s.Tool == ToolOpencode && opencodeActiveFn(s.ID) {
		return true
	}
	if s.Tool == ToolPi && piActiveFn(s.ID) {
		return true
	}
	if orchDrivenLive(s) {
		return true
	}
	return false
}

func sessionCurrentlyRunning(s *Session) bool {
	if s == nil {
		return false
	}
	switch s.State {
	case StateRunning, StateAwaitingInput, StateAwaitingPermission, StateIdle:
		return true
	}
	return hasLiveOwner(s)
}

func codexSubagentSet() map[string]bool {
	out := map[string]bool{}
	codexLinks.mu.Lock()
	for id := range codexLinks.subagents {
		if id != "" {
			out[id] = true
		}
	}
	for _, list := range codexLinks.children {
		for _, c := range list {
			if c.SessionID != "" {
				out[c.SessionID] = true
			}
		}
	}
	codexLinks.mu.Unlock()
	return out
}

// cliSessionEligibility checks strict terminal CLI scope and returns a reason code when excluded.
func cliSessionEligibility(s *Session, spawnParents map[string]string, codexSubs map[string]bool) string {
	if s == nil || s.SessionID == "" {
		return "not-found"
	}
	if isDesktopSession(s) {
		return "desktop-session"
	}
	if s.Tool == ToolCursorAgent || strings.HasPrefix(s.SessionID, "pid-") {
		return "unsupported-tool"
	}
	if codexInternalCwd(s.Tool, s.Cwd) {
		return "internal-session"
	}
	if cursorEcho(s) || !lifecycleAgent(s) {
		return "unsupported-tool"
	}
	if orchDrivenLive(s) {
		return "driven-thread"
	}
	if (s.Tool == ToolOpencode && opencodeParentOf(s.ID) != "") || spawnParents[s.ID] != "" || (s.Tool == ToolCodex && codexSubs[s.SessionID]) {
		return "subagent"
	}
	return ""
}

func sourcePriority(src string) int {
	switch src {
	case "host":
		return 5
	case "pane":
		return 4
	case "claude-live":
		return 3
	case "opencode":
		return 2
	case "pi":
		return 1
	}
	return 0
}

func firstOfTool(vals ...Tool) Tool {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func lookupStoreSession(byID map[string]*Session, byRaw map[string]*Session, tool Tool, rawID string) *Session {
	if s := byID[sid(tool, rawID)]; s != nil {
		return s
	}
	if s := byRaw[rawID]; s != nil && (tool == "" || normalizeHostTool(s.Tool) == normalizeHostTool(tool)) {
		return s
	}
	return nil
}

// collectLiveCLISessions gathers active terminal CLI sessions from hosts, live tmux panes, and watchers.
func collectLiveCLISessions(nowMs int64) []ActiveSessionSnap {
	var all []*Session
	if store != nil {
		all = store.All()
	}
	byID := make(map[string]*Session, len(all))
	byRaw := make(map[string]*Session, len(all))
	for _, s := range all {
		if s == nil {
			continue
		}
		byID[s.ID] = s
		if prev := byRaw[s.SessionID]; prev == nil || s.LastActivityAt > prev.LastActivityAt {
			byRaw[s.SessionID] = s
		}
	}
	_, threadOf := computeThreads(all, panesBySession())
	spawnParents, _ := matchSpawns(all)
	codexSubs := codexSubagentSet()

	byAgent := map[string]ActiveSessionSnap{}
	addLive := func(tool Tool, rawID, cwd, src string, ts int64) {
		rawID = strings.TrimSpace(rawID)
		if rawID == "" {
			return
		}
		tool = normalizeHostTool(tool)
		if tool != "" {
			tool = canonicalPaneTool(tool, rawID)
		}
		s := lookupStoreSession(byID, byRaw, tool, rawID)
		var candidate *Session
		if s != nil {
			cp := *s
			if cp.Cwd == "" {
				cp.Cwd = cwd
			}
			candidate = &cp
		} else {
			if tool == "" {
				return
			}
			candidate = &Session{
				ID:             sid(tool, rawID),
				Tool:           tool,
				SessionID:      rawID,
				Cwd:            cwd,
				LastActivityAt: ts,
			}
		}
		if candidate.Cwd == "" {
			return
		}
		if reason := cliSessionEligibility(candidate, spawnParents, codexSubs); reason != "" {
			return
		}
		act := candidate.LastActivityAt
		if ts > act {
			act = ts
		}
		if act == 0 {
			act = nowMs
		}
		snap := ActiveSessionSnap{
			AgentID:        candidate.ID,
			Tool:           candidate.Tool,
			SessionID:      candidate.SessionID,
			ThreadID:       threadOf[candidate.ID],
			Cwd:            filepath.Clean(candidate.Cwd),
			Title:          firstOf(candidate.Title, candidate.FirstMessage),
			Branch:         candidate.Branch,
			Model:          candidate.Model,
			Profile:        candidate.Profile,
			Source:         src,
			LastActivityAt: act,
			CapturedAt:     nowMs,
		}
		if prev, ok := byAgent[snap.AgentID]; ok {
			if sourcePriority(prev.Source) > sourcePriority(snap.Source) {
				snap.Source = prev.Source
			}
			if prev.LastActivityAt > snap.LastActivityAt {
				snap.LastActivityAt = prev.LastActivityAt
			}
			if snap.Title == "" {
				snap.Title = prev.Title
			}
		}
		byAgent[snap.AgentID] = snap
	}

	if hostRegistry != nil {
		for _, h := range hostRegistry.List() {
			if h.SessionID == "" {
				continue
			}
			t := firstOfTool(h.Tool, toolFromAgentName(h.Agent))
			addLive(t, h.SessionID, h.Cwd, "host", h.LastSeenAt)
		}
	}

	if paneRegistry != nil {
		if panes, err := listPanesFn(); err == nil && len(panes) > 0 {
			livePanes := make(map[string]TmuxPane, len(panes))
			for _, p := range panes {
				livePanes[p.PaneID] = p
			}
			for _, reg := range paneRegistry.List() {
				if reg == nil || reg.SessionID == "" {
					continue
				}
				p, ok := livePanes[reg.PaneID]
				if !ok {
					continue
				}
				alive := p.CurrentCommand != "" && !shellCommands[p.CurrentCommand]
				if reg.Pid > 0 {
					alive = pidAlive(reg.Pid)
				}
				if !alive {
					continue
				}
				addLive(reg.Tool, reg.SessionID, firstOf(reg.Cwd, p.CurrentPath), "pane", max(reg.LastSeenAt, reg.RegisteredAt))
			}
		}
	}

	for rawID, o := range claudeLiveSessionsFn() {
		if o == nil || o.Kind == "claude-desktop" || o.Entrypoint == "claude-desktop" || o.Entrypoint == "local-agent" {
			continue
		}
		if isClaudeDesktopSession(sid(ToolClaude, rawID)) {
			continue
		}
		addLive(ToolClaude, rawID, "", "claude-live", nowMs)
	}

	for _, s := range all {
		if s == nil {
			continue
		}
		if s.Tool == ToolOpencode && opencodeActiveFn(s.ID) {
			addLive(s.Tool, s.SessionID, s.Cwd, "opencode", s.LastActivityAt)
		} else if s.Tool == ToolPi && piActiveFn(s.ID) {
			addLive(s.Tool, s.SessionID, s.Cwd, "pi", s.LastActivityAt)
		}
	}

	// Deduplicate by raw SessionID first, then by ThreadID keeping the newest session per thread.
	byRawSnap := map[string]ActiveSessionSnap{}
	for _, snap := range byAgent {
		prev, ok := byRawSnap[snap.SessionID]
		if !ok || snap.LastActivityAt > prev.LastActivityAt ||
			(snap.LastActivityAt == prev.LastActivityAt && sourcePriority(snap.Source) > sourcePriority(prev.Source)) {
			byRawSnap[snap.SessionID] = snap
		}
	}

	byThread := map[string]ActiveSessionSnap{}
	var unthreaded []ActiveSessionSnap
	for _, snap := range byRawSnap {
		if snap.ThreadID == "" {
			unthreaded = append(unthreaded, snap)
			continue
		}
		prev, ok := byThread[snap.ThreadID]
		if !ok || snap.LastActivityAt > prev.LastActivityAt ||
			(snap.LastActivityAt == prev.LastActivityAt && snap.AgentID < prev.AgentID) {
			byThread[snap.ThreadID] = snap
		}
	}

	out := make([]ActiveSessionSnap, 0, len(byThread)+len(unthreaded))
	for _, snap := range byThread {
		out = append(out, snap)
	}
	out = append(out, unthreaded...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastActivityAt != out[j].LastActivityAt {
			return out[i].LastActivityAt > out[j].LastActivityAt
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out
}

func snapsEqual(a, b []ActiveSessionSnap) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AgentID != b[i].AgentID ||
			a[i].Tool != b[i].Tool ||
			a[i].SessionID != b[i].SessionID ||
			a[i].ThreadID != b[i].ThreadID ||
			a[i].Cwd != b[i].Cwd ||
			a[i].Title != b[i].Title ||
			a[i].Branch != b[i].Branch ||
			a[i].Model != b[i].Model ||
			a[i].Profile != b[i].Profile ||
			a[i].Source != b[i].Source {
			return false
		}
	}
	return true
}

func cloneSnaps(in []ActiveSessionSnap) []ActiveSessionSnap {
	if len(in) == 0 {
		return []ActiveSessionSnap{}
	}
	out := make([]ActiveSessionSnap, len(in))
	copy(out, in)
	return out
}

func cloneJob(in *ResumeJob) *ResumeJob {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Items = make([]ResumeJobItem, len(in.Items))
	copy(cp.Items, in.Items)
	return &cp
}

func (sr *SessionRestoreManager) evaluateCandidate(s *Session, fallback *ActiveSessionSnap, source string, threadOf, spawnParents map[string]string, codexSubs map[string]bool, liveIdx *liveOwnershipIndex) ResumeCandidate {
	var cand ResumeCandidate
	cand.Source = source
	if s != nil {
		cand.AgentID = s.ID
		cand.Tool = s.Tool
		cand.SessionID = s.SessionID
		tid := threadOf[s.ID]
		// Keep a persisted multi-session thread link when the live store currently sees only a singleton.
		if (tid == "" || tid == s.ID) && fallback != nil && fallback.ThreadID != "" {
			tid = fallback.ThreadID
		}
		cand.ThreadID = tid
		cand.Title = firstOf(s.Title, s.FirstMessage, filepath.Base(s.Cwd), s.SessionID)
		cand.Cwd = s.Cwd
		cand.Repo = filepath.Base(s.Cwd)
		cand.Branch = s.Branch
		cand.Model = s.Model
		cand.LastActivityAt = s.LastActivityAt
	} else if fallback != nil {
		cand.AgentID = fallback.AgentID
		cand.Tool = fallback.Tool
		cand.SessionID = fallback.SessionID
		cand.ThreadID = fallback.ThreadID
		cand.Title = firstOf(fallback.Title, filepath.Base(fallback.Cwd), fallback.SessionID)
		cand.Cwd = fallback.Cwd
		cand.Repo = filepath.Base(fallback.Cwd)
		cand.Branch = fallback.Branch
		cand.Model = fallback.Model
		cand.LastActivityAt = fallback.LastActivityAt
	}
	if s == nil {
		cand.Eligible = false
		cand.Reason = "not-found"
		return cand
	}
	if reason := cliSessionEligibility(s, spawnParents, codexSubs); reason != "" {
		cand.Eligible = false
		cand.Reason = reason
		return cand
	}
	if startingResumeFor(s.ID) {
		cand.Eligible = false
		cand.Reason = "starting"
		return cand
	}
	running := false
	if liveIdx != nil {
		running = liveIdx.isRunning(s)
	} else {
		running = sessionCurrentlyRunning(s)
	}
	if running {
		cand.Eligible = false
		cand.Reason = "already-running"
		return cand
	}
	if st, err := os.Stat(s.Cwd); s.Cwd == "" || err != nil || !st.IsDir() {
		cand.Eligible = false
		cand.Reason = "cwd-missing"
		return cand
	}
	cand.Eligible = true
	return cand
}

func dedupeCandidatesByThread(in []ResumeCandidate) []ResumeCandidate {
	byAgent := map[string]ResumeCandidate{}
	for _, c := range in {
		if prev, ok := byAgent[c.AgentID]; !ok || c.LastActivityAt > prev.LastActivityAt {
			byAgent[c.AgentID] = c
		}
	}
	byThread := map[string]ResumeCandidate{}
	var out []ResumeCandidate
	for _, c := range byAgent {
		if c.ThreadID == "" {
			out = append(out, c)
			continue
		}
		prev, ok := byThread[c.ThreadID]
		if !ok || c.LastActivityAt > prev.LastActivityAt ||
			(c.LastActivityAt == prev.LastActivityAt && c.AgentID < prev.AgentID) {
			byThread[c.ThreadID] = c
		}
	}
	for _, c := range byThread {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Eligible != out[j].Eligible {
			return out[i].Eligible
		}
		if out[i].LastActivityAt != out[j].LastActivityAt {
			return out[i].LastActivityAt > out[j].LastActivityAt
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out
}

func countEligible(cands []ResumeCandidate) int {
	n := 0
	for _, c := range cands {
		if c.Eligible {
			n++
		}
	}
	return n
}

func (sr *SessionRestoreManager) buildCandidateSets(hours int) (lastBootCands, recentCands []ResumeCandidate, bootInfo ResumeBootInfo, activeJob, lastBootRun *ResumeJob) {
	if hours < 1 {
		hours = 24
	} else if hours > 168 {
		hours = 168
	}
	nowMs := sr.nowFn().UnixMilli()
	cutoff := nowMs - int64(hours)*3600_000

	sr.mu.Lock()
	curBootID := sr.state.CurrentBootID
	curBootSec := sr.state.CurrentBootSec
	autoBootID := sr.state.AutoResumedBootID
	autoAt := sr.state.AutoResumedAt
	var lb *BootSnapshot
	if sr.state.LastBoot != nil {
		cp := *sr.state.LastBoot
		cp.Sessions = cloneSnaps(sr.state.LastBoot.Sessions)
		lb = &cp
	}
	if sr.activeJob != nil {
		activeJob = cloneJob(sr.activeJob)
	}
	if sr.state.LastBootRun != nil {
		lastBootRun = cloneJob(sr.state.LastBootRun)
	}
	sr.mu.Unlock()

	var all []*Session
	if store != nil {
		all = store.All()
	}
	byID := make(map[string]*Session, len(all))
	byRaw := make(map[string]*Session, len(all))
	for _, s := range all {
		if s == nil {
			continue
		}
		byID[s.ID] = s
		if prev := byRaw[s.SessionID]; prev == nil || s.LastActivityAt > prev.LastActivityAt {
			byRaw[s.SessionID] = s
		}
	}
	_, threadOf := computeThreads(all, panesBySession())
	spawnParents, _ := matchSpawns(all)
	codexSubs := codexSubagentSet()
	liveIdx := newLiveOwnershipIndex()

	// Track threads that already have a live CLI member using one O(1) ownership scan.
	liveThreads := map[string]bool{}
	for _, s := range all {
		if s == nil {
			continue
		}
		if tid := threadOf[s.ID]; tid != "" && liveIdx.isRunning(s) {
			liveThreads[tid] = true
		}
	}

	if lb != nil {
		rawLB := make([]ResumeCandidate, 0, len(lb.Sessions))
		for i := range lb.Sessions {
			snap := &lb.Sessions[i]
			s := lookupStoreSession(byID, byRaw, snap.Tool, snap.SessionID)
			cand := sr.evaluateCandidate(s, snap, "last-boot", threadOf, spawnParents, codexSubs, liveIdx)
			if cand.Eligible && cand.ThreadID != "" && liveThreads[cand.ThreadID] {
				cand.Eligible = false
				cand.Reason = "already-running"
			}
			rawLB = append(rawLB, cand)
		}
		lastBootCands = dedupeCandidatesByThread(rawLB)
	} else {
		lastBootCands = []ResumeCandidate{}
	}

	rawRecent := make([]ResumeCandidate, 0, len(all))
	for _, s := range all {
		if s == nil {
			continue
		}
		if s.LastActivityAt < cutoff {
			continue
		}
		if reason := cliSessionEligibility(s, spawnParents, codexSubs); reason != "" {
			continue
		}
		cand := sr.evaluateCandidate(s, nil, "recent", threadOf, spawnParents, codexSubs, liveIdx)
		if cand.Eligible && cand.ThreadID != "" && liveThreads[cand.ThreadID] {
			cand.Eligible = false
			cand.Reason = "already-running"
		}
		rawRecent = append(rawRecent, cand)
	}
	recentCands = dedupeCandidatesByThread(rawRecent)

	lbEligible := countEligible(lastBootCands)
	bootInfo = ResumeBootInfo{
		CurrentBootID:        curBootID,
		CurrentBootSec:       curBootSec,
		UnresumedLastBoot:    lbEligible,
		HasUnresumedLastBoot: lb != nil && len(lb.Sessions) > 0 && lbEligible > 0,
		AutoResumedThisBoot:  bootGuardMatches(autoBootID, curBootID, curBootSec),
		AutoResumedAt:        autoAt,
	}
	if lb != nil {
		bootInfo.LastBootID = lb.BootID
		bootInfo.LastBootCapturedAt = lb.CapturedAt
		bootInfo.LastBootDetectedAt = lb.DetectedAt
		bootInfo.LastBootCount = len(lb.Sessions)
		bootInfo.BannerDismissed = curBootID != "" && lb.DismissedForBootID == curBootID
	}
	return lastBootCands, recentCands, bootInfo, activeJob, lastBootRun
}

func (sr *SessionRestoreManager) Candidates(scope string, hours int) ResumeCandidatesResponse {
	if hours < 1 {
		hours = 24
	} else if hours > 168 {
		hours = 168
	}
	lbCands, recCands, bootInfo, activeJob, lastBootRun := sr.buildCandidateSets(hours)
	defaultScope := "recent"
	if bootInfo.HasUnresumedLastBoot {
		defaultScope = "last-boot"
	}
	if scope != "last-boot" && scope != "recent" {
		scope = defaultScope
	}
	chosen := recCands
	if scope == "last-boot" {
		chosen = lbCands
	}
	if chosen == nil {
		chosen = []ResumeCandidate{}
	}
	return ResumeCandidatesResponse{
		DefaultScope: defaultScope,
		Scope:        scope,
		Hours:        hours,
		Boot:         bootInfo,
		Settings:     effectiveResumeSettings(getSettings().Resume),
		Counts: ResumeCounts{
			LastBootTotal:    len(lbCands),
			LastBootEligible: countEligible(lbCands),
			RecentTotal:      len(recCands),
			RecentEligible:   countEligible(recCands),
		},
		Candidates:  chosen,
		ActiveJob:   activeJob,
		LastBootRun: lastBootRun,
	}
}

func (sr *SessionRestoreManager) Status() (job *ResumeJob, lastBootRun *ResumeJob) {
	sr.mu.Lock()

	if sr.activeJob != nil {
		job = cloneJob(sr.activeJob)
	} else if sr.state.LastRun != nil {
		job = cloneJob(sr.state.LastRun)
	}
	if sr.state.LastBootRun != nil {
		lastBootRun = cloneJob(sr.state.LastBootRun)
	}
	sr.mu.Unlock()
	refreshResumeReadiness(job)
	refreshResumeReadiness(lastBootRun)
	return job, lastBootRun
}

func (sr *SessionRestoreManager) DismissBanner() string {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	bootID := sr.state.CurrentBootID
	if sr.state.LastBoot != nil && bootID != "" {
		sr.state.LastBoot.DismissedForBootID = bootID
		_ = sr.persistLocked()
	}
	return bootID
}

func (sr *SessionRestoreManager) StartManualJob(req resumeAllRequest, origin string) (*ResumeJob, bool, error) {
	eff := effectiveResumeSettings(getSettings().Resume)
	sr.mu.Lock()
	base := sr.baseCtx
	sr.mu.Unlock()
	if base == nil {
		base = context.Background()
	}
	return sr.startJob(base, "manual", req, eff.StaggerMs, origin, "")
}

// startJob validates candidates, caps maxSessions, persists any boot guard, and launches the stagger runner.
func (sr *SessionRestoreManager) startJob(parentCtx context.Context, trigger string, req resumeAllRequest, staggerMs int, origin, bootGuardKey string) (*ResumeJob, bool, error) {
	sr.mu.Lock()
	if sr.activeJob != nil {
		active := cloneJob(sr.activeJob)
		sr.mu.Unlock()
		return active, false, errResumeJobRunning
	}
	if bootGuardKey != "" && sr.state.AutoResumedBootID == bootGuardKey {
		sr.mu.Unlock()
		return nil, false, nil
	}
	sr.mu.Unlock()

	eff := effectiveResumeSettings(getSettings().Resume)
	maxSess := eff.MaxSessions
	if req.MaxSessions > 0 {
		maxSess = req.MaxSessions
		if maxSess < minResumeMaxSessions {
			maxSess = minResumeMaxSessions
		} else if maxSess > maxResumeMaxSessions {
			maxSess = maxResumeMaxSessions
		}
	}
	hours := req.Hours
	if hours < 1 {
		hours = 24
	} else if hours > 168 {
		hours = 168
	}

	var all []*Session
	if store != nil {
		all = store.All()
	}
	_, threadOf := computeThreads(all, panesBySession())
	spawnParents, _ := matchSpawns(all)
	codexSubs := codexSubagentSet()
	liveIdx := newLiveOwnershipIndex()

	scope := req.Scope
	items := []ResumeJobItem{}
	var eligibleList []ResumeJobItem

	if len(req.SessionIDs) > 0 {
		if scope == "" {
			scope = "explicit"
		}
		liveThreads := map[string]bool{}
		for _, s := range all {
			if s == nil {
				continue
			}
			if tid := threadOf[s.ID]; tid != "" && liveIdx.isRunning(s) {
				liveThreads[tid] = true
			}
		}
		lastBootByID := map[string]ActiveSessionSnap{}
		sr.mu.Lock()
		if sr.state.LastBoot != nil {
			for _, sn := range sr.state.LastBoot.Sessions {
				lastBootByID[sn.AgentID] = sn
			}
		}
		sr.mu.Unlock()
		seen := map[string]bool{}
		rawCands := make([]ResumeCandidate, 0, len(req.SessionIDs))
		for _, raw := range req.SessionIDs {
			id := strings.TrimSpace(raw)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			var s *Session
			if store != nil {
				s = store.Get(id)
			}
			fb, hasFB := lastBootByID[id]
			if !hasFB {
				ftool, fraw := splitAgentID(id)
				fb = ActiveSessionSnap{AgentID: id, Tool: ftool, SessionID: fraw}
			}
			cand := sr.evaluateCandidate(s, &fb, scope, threadOf, spawnParents, codexSubs, liveIdx)
			if cand.Eligible && cand.ThreadID != "" && liveThreads[cand.ThreadID] {
				cand.Eligible = false
				cand.Reason = "already-running"
			}
			rawCands = append(rawCands, cand)
		}
		// Deduplicate explicit selections by thread so the newest session wins regardless of request order.
		deduped := dedupeCandidatesByThread(rawCands)
		for _, cand := range deduped {
			it := ResumeJobItem{
				AgentID:   cand.AgentID,
				Tool:      cand.Tool,
				SessionID: cand.SessionID,
				ThreadID:  cand.ThreadID,
				Title:     cand.Title,
				Cwd:       cand.Cwd,
			}
			if cand.Eligible {
				it.Status = ResumeItemQueued
				eligibleList = append(eligibleList, it)
			} else {
				it.Status = ResumeItemSkipped
				it.Reason = cand.Reason
				items = append(items, it)
			}
		}
	} else {
		lbCands, recCands, bootInfo, _, _ := sr.buildCandidateSets(hours)
		if scope != "last-boot" && scope != "recent" {
			if bootInfo.HasUnresumedLastBoot {
				scope = "last-boot"
			} else {
				scope = "recent"
			}
		}
		src := recCands
		if scope == "last-boot" {
			src = lbCands
		}
		for _, cand := range src {
			if !cand.Eligible {
				continue
			}
			eligibleList = append(eligibleList, ResumeJobItem{
				AgentID:   cand.AgentID,
				Tool:      cand.Tool,
				SessionID: cand.SessionID,
				ThreadID:  cand.ThreadID,
				Title:     cand.Title,
				Cwd:       cand.Cwd,
				Status:    ResumeItemQueued,
			})
		}
	}

	truncated := 0
	if len(eligibleList) > maxSess {
		truncated = len(eligibleList) - maxSess
		eligibleList = eligibleList[:maxSess]
	}
	items = append(eligibleList, items...)
	if items == nil {
		items = []ResumeJobItem{}
	}

	nowMs := sr.nowFn().UnixMilli()
	job := &ResumeJob{
		ID:          "res_" + randHex(6),
		Trigger:     trigger,
		Scope:       scope,
		Status:      "running",
		StartedAt:   nowMs,
		MaxSessions: maxSess,
		Truncated:   truncated,
		Items:       items,
	}
	recountJob(job)

	if job.Queued == 0 {
		job.Status = "done"
		job.FinishedAt = nowMs
		sr.mu.Lock()
		if bootGuardKey != "" {
			sr.state.AutoResumedBootID = bootGuardKey
			sr.state.AutoResumedAt = nowMs
		}
		sr.state.LastRun = cloneJob(job)
		if trigger == "boot" {
			sr.state.LastBootRun = cloneJob(job)
		}
		_ = sr.persistLocked()
		sr.mu.Unlock()
		return cloneJob(job), false, nil
	}

	jobCtx, cancel := context.WithCancel(parentCtx)
	doneCh := make(chan struct{})

	sr.mu.Lock()
	if sr.activeJob != nil {
		active := cloneJob(sr.activeJob)
		sr.mu.Unlock()
		cancel()
		return active, false, errResumeJobRunning
	}
	if bootGuardKey != "" {
		if sr.state.AutoResumedBootID == bootGuardKey {
			sr.mu.Unlock()
			cancel()
			return nil, false, nil
		}
		prevGuardID := sr.state.AutoResumedBootID
		prevGuardAt := sr.state.AutoResumedAt
		sr.state.AutoResumedBootID = bootGuardKey
		sr.state.AutoResumedAt = nowMs
		// Require a durable atomic write of the boot guard before launching any session.
		if err := sr.persistLocked(); err != nil {
			sr.state.AutoResumedBootID = prevGuardID
			sr.state.AutoResumedAt = prevGuardAt
			sr.mu.Unlock()
			cancel()
			return nil, false, fmt.Errorf("%w: %v", errBootGuardPersist, err)
		}
	}
	sr.activeJob = job
	sr.activeCancel = cancel
	sr.activeDone = doneCh
	initialSnap := cloneJob(job)
	sr.mu.Unlock()

	sr.publishFn(initialSnap)
	go sr.runJob(jobCtx, job.ID, time.Duration(staggerMs)*time.Millisecond, origin, doneCh)
	return initialSnap, true, nil
}

func (sr *SessionRestoreManager) runJob(jobCtx context.Context, jobID string, stagger time.Duration, origin string, doneCh chan struct{}) {
	defer close(doneCh)
	defer func() {
		sr.finishJob(jobID, jobCtx.Err() != nil)
	}()

	sr.mu.Lock()
	itemCount := 0
	if sr.activeJob != nil && sr.activeJob.ID == jobID {
		itemCount = len(sr.activeJob.Items)
	}
	sr.mu.Unlock()

	startedCount := 0
	for i := 0; i < itemCount; i++ {
		sr.mu.Lock()
		if sr.activeJob == nil || sr.activeJob.ID != jobID || i >= len(sr.activeJob.Items) {
			sr.mu.Unlock()
			return
		}
		item := sr.activeJob.Items[i]
		sr.mu.Unlock()

		if item.Status != ResumeItemQueued {
			continue
		}
		if jobCtx.Err() != nil {
			sr.markQueuedCancelled(jobID)
			return
		}
		if startedCount > 0 && stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-jobCtx.Done():
				timer.Stop()
				sr.markQueuedCancelled(jobID)
				return
			case <-timer.C:
			}
		}

		// Transition to starting only if still queued (CancelJob may have marked it cancelled).
		if !sr.claimItemStarting(jobID, i) {
			continue
		}

		if skipReason := sr.recheckBeforeLaunch(item.AgentID, item.ThreadID); skipReason != "" {
			sr.updateJobItem(jobID, i, func(it *ResumeJobItem) {
				it.Status = ResumeItemSkipped
				it.Reason = skipReason
				it.EndedAt = sr.nowFn().UnixMilli()
			})
			continue
		}

		started, code, err := sr.resumeFn(item.AgentID, "", nil, origin)
		if err != nil {
			st, reason := classifyResumeError(code, err)
			sr.updateJobItem(jobID, i, func(it *ResumeJobItem) {
				it.Status = st
				it.Reason = reason
				it.Error = err.Error()
				it.EndedAt = sr.nowFn().UnixMilli()
			})
			continue
		}
		startedCount++
		sr.updateJobItem(jobID, i, func(it *ResumeJobItem) {
			it.Status = ResumeItemStarted
			it.Readiness = "launched"
			if started != nil {
				it.HostID = started.HostID
				it.Tmux = started.Session
				it.Attach = started.Attach
			}
			it.EndedAt = sr.nowFn().UnixMilli()
		})
	}
}

func (sr *SessionRestoreManager) claimItemStarting(jobID string, idx int) bool {
	sr.mu.Lock()
	if sr.activeJob == nil || sr.activeJob.ID != jobID || idx >= len(sr.activeJob.Items) {
		sr.mu.Unlock()
		return false
	}
	if sr.activeJob.Items[idx].Status != ResumeItemQueued {
		sr.mu.Unlock()
		return false
	}
	sr.activeJob.Items[idx].Status = ResumeItemStarting
	sr.activeJob.Items[idx].StartedAt = sr.nowFn().UnixMilli()
	recountJob(sr.activeJob)
	snap := cloneJob(sr.activeJob)
	sr.mu.Unlock()
	sr.publishFn(snap)
	return true
}

func (sr *SessionRestoreManager) updateJobItem(jobID string, idx int, fn func(*ResumeJobItem)) {
	sr.mu.Lock()
	if sr.activeJob == nil || sr.activeJob.ID != jobID || idx >= len(sr.activeJob.Items) {
		sr.mu.Unlock()
		return
	}
	fn(&sr.activeJob.Items[idx])
	recountJob(sr.activeJob)
	snap := cloneJob(sr.activeJob)
	sr.mu.Unlock()
	sr.publishFn(snap)
}

func (sr *SessionRestoreManager) markQueuedCancelled(jobID string) {
	nowMs := sr.nowFn().UnixMilli()
	sr.mu.Lock()
	if sr.activeJob == nil || sr.activeJob.ID != jobID {
		sr.mu.Unlock()
		return
	}
	changed := false
	for i := range sr.activeJob.Items {
		if sr.activeJob.Items[i].Status == ResumeItemQueued {
			sr.activeJob.Items[i].Status = ResumeItemCancelled
			sr.activeJob.Items[i].Reason = "cancelled"
			sr.activeJob.Items[i].EndedAt = nowMs
			changed = true
		}
	}
	if sr.activeJob.Status != "cancelled" {
		sr.activeJob.Status = "cancelled"
		changed = true
	}
	recountJob(sr.activeJob)
	var snap *ResumeJob
	if changed {
		snap = cloneJob(sr.activeJob)
	}
	sr.mu.Unlock()
	if snap != nil {
		sr.publishFn(snap)
	}
}

func (sr *SessionRestoreManager) finishJob(jobID string, cancelled bool) {
	nowMs := sr.nowFn().UnixMilli()
	sr.mu.Lock()
	if sr.activeJob == nil || sr.activeJob.ID != jobID {
		sr.mu.Unlock()
		return
	}
	for i := range sr.activeJob.Items {
		if sr.activeJob.Items[i].Status == ResumeItemQueued {
			sr.activeJob.Items[i].Status = ResumeItemCancelled
			sr.activeJob.Items[i].Reason = "cancelled"
			sr.activeJob.Items[i].EndedAt = nowMs
		}
	}
	if cancelled || sr.activeJob.Status == "cancelled" {
		sr.activeJob.Status = "cancelled"
	} else {
		sr.activeJob.Status = "done"
	}
	sr.activeJob.FinishedAt = nowMs
	recountJob(sr.activeJob)
	finalSnap := cloneJob(sr.activeJob)
	sr.state.LastRun = cloneJob(sr.activeJob)
	if sr.activeJob.Trigger == "boot" {
		sr.state.LastBootRun = cloneJob(sr.activeJob)
	}
	cancel := sr.activeCancel
	sr.activeJob = nil
	sr.activeCancel = nil
	sr.activeDone = nil
	_ = sr.persistLocked()
	sr.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	sr.publishFn(finalSnap)
}

// CancelJob cancels queued items without stopping sessions that have already started.
func (sr *SessionRestoreManager) CancelJob() *ResumeJob {
	nowMs := sr.nowFn().UnixMilli()
	sr.mu.Lock()
	if sr.activeJob == nil {
		last := cloneJob(sr.state.LastRun)
		sr.mu.Unlock()
		return last
	}
	cancel := sr.activeCancel
	sr.activeJob.Status = "cancelled"
	for i := range sr.activeJob.Items {
		if sr.activeJob.Items[i].Status == ResumeItemQueued {
			sr.activeJob.Items[i].Status = ResumeItemCancelled
			sr.activeJob.Items[i].Reason = "cancelled"
			sr.activeJob.Items[i].EndedAt = nowMs
		}
	}
	recountJob(sr.activeJob)
	snap := cloneJob(sr.activeJob)
	sr.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	sr.publishFn(snap)
	return snap
}

// WaitJob blocks until the active resume batch completes; used by boot restore and tests.
func (sr *SessionRestoreManager) WaitJob() {
	sr.mu.Lock()
	ch := sr.activeDone
	sr.mu.Unlock()
	if ch != nil {
		<-ch
	}
}

func (sr *SessionRestoreManager) recheckBeforeLaunch(agentID, itemThreadID string) string {
	if store == nil {
		return "not-found"
	}
	s := store.Get(agentID)
	if s == nil {
		return "not-found"
	}
	all := store.All()
	_, threadOf := computeThreads(all, panesBySession())
	spawnParents, _ := matchSpawns(all)
	codexSubs := codexSubagentSet()
	if reason := cliSessionEligibility(s, spawnParents, codexSubs); reason != "" {
		return reason
	}
	if startingResumeFor(s.ID) {
		return "starting"
	}
	if sessionCurrentlyRunning(s) {
		return "already-running"
	}
	// Also skip if another session in the same thread became active during the stagger window.
	targetThread := threadOf[s.ID]
	if (targetThread == "" || targetThread == s.ID) && itemThreadID != "" {
		targetThread = itemThreadID
	}
	if targetThread != "" {
		liveIdx := newLiveOwnershipIndex()
		for _, other := range all {
			if other == nil || other.ID == s.ID {
				continue
			}
			if threadOf[other.ID] == targetThread && (startingResumeFor(other.ID) || liveIdx.isRunning(other)) {
				return "already-running"
			}
		}
	}
	if st, err := os.Stat(s.Cwd); s.Cwd == "" || err != nil || !st.IsDir() {
		return "cwd-missing"
	}
	return ""
}

func classifyResumeError(code int, err error) (ResumeItemStatus, string) {
	msg := strings.ToLower(err.Error())
	if code == http.StatusConflict {
		switch {
		case strings.Contains(msg, "folder no longer exists"):
			return ResumeItemSkipped, "cwd-missing"
		case strings.Contains(msg, "is starting"):
			return ResumeItemSkipped, "starting"
		case strings.Contains(msg, "agent-monitor thread"):
			return ResumeItemSkipped, "driven-thread"
		case strings.Contains(msg, "already runs"), strings.Contains(msg, "still runs"), strings.Contains(msg, "looks active"):
			return ResumeItemSkipped, "already-running"
		}
	}
	return ResumeItemFailed, "launch-failed"
}

func recountJob(j *ResumeJob) {
	j.Total = len(j.Items)
	j.Queued, j.Starting, j.Started, j.Skipped, j.Failed, j.Cancelled = 0, 0, 0, 0, 0, 0
	for _, it := range j.Items {
		switch it.Status {
		case ResumeItemQueued:
			j.Queued++
		case ResumeItemStarting:
			j.Starting++
		case ResumeItemStarted:
			j.Started++
		case ResumeItemSkipped:
			j.Skipped++
		case ResumeItemFailed:
			j.Failed++
		case ResumeItemCancelled:
			j.Cancelled++
		}
	}
}

func registerResumeAllRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v3/resume/candidates", func(w http.ResponseWriter, r *http.Request) {
		sr := ensureSessionRestore()
		scope := strings.TrimSpace(r.URL.Query().Get("scope"))
		hours := qInt(r.URL.Query().Get("hours"), 24)
		writeJSON(w, sr.Candidates(scope, hours))
	})

	mux.HandleFunc("POST /api/v3/resume/all", func(w http.ResponseWriter, r *http.Request) {
		sr := ensureSessionRestore()
		var req resumeAllRequest
		if code, err := decodeStrictJSON(w, r, &req, 1<<20, true); err != nil {
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		job, async, err := sr.StartManualJob(req, requestOrigin(r))
		if errors.Is(err, errResumeJobRunning) {
			writeJSONStatus(w, http.StatusConflict, map[string]any{"error": err.Error(), "job": job})
			return
		}
		if err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		code := http.StatusOK
		if async {
			code = http.StatusAccepted
		}
		writeJSONStatus(w, code, job)
	})

	mux.HandleFunc("GET /api/v3/resume/status", func(w http.ResponseWriter, r *http.Request) {
		sr := ensureSessionRestore()
		job, lastBootRun := sr.Status()
		writeJSON(w, map[string]any{"job": job, "lastBootRun": lastBootRun})
	})

	mux.HandleFunc("POST /api/v3/resume/cancel", func(w http.ResponseWriter, r *http.Request) {
		sr := ensureSessionRestore()
		job := sr.CancelJob()
		if job == nil {
			writeJSON(w, map[string]any{"ok": true, "job": nil})
			return
		}
		writeJSON(w, job)
	})

	mux.HandleFunc("POST /api/v3/resume/dismiss-banner", func(w http.ResponseWriter, r *http.Request) {
		sr := ensureSessionRestore()
		bootID := sr.DismissBanner()
		writeJSON(w, map[string]any{"ok": true, "dismissedForBootId": bootID})
	})
}
