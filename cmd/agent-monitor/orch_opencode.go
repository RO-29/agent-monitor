package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Native OpenCode 1.1.44 orchestrator driver backed by `opencode serve --hostname 127.0.0.1 --port 0`.

var _ orchDriver = (*opencodeHTTPDriver)(nil)

var opencodeListenURLRe = regexp.MustCompile(`https?://(?:127\.0\.0\.1|localhost|\[::1\]):\d+`)

const (
	opencodeServeStartTimeout = 20 * time.Second
	opencodeHTTPReqTimeout    = 30 * time.Second
)

var (
	opencodeSSEReadyTimeout     = 2 * time.Second
	opencodeReplyBackoffs       = []time.Duration{150 * time.Millisecond, 400 * time.Millisecond}
	opencodeReconcileMinBackoff = 250 * time.Millisecond
	opencodeReconcileMaxBackoff = 5 * time.Second
)

type ocPartState struct {
	itemID  string
	kind    string
	msgID   string
	text    string
	output  string
	ended   bool
	tool    string
	command string
	files   []OFile
}

type ocMessageState struct {
	role      string
	inTokens  int64
	outTokens int64
	cachedIn  int64
	costUSD   float64
	errText   string
}

type ocSubagentState struct {
	sessionID string
	itemID    string
	title     string
	ended     bool
}

type ocPendingWait struct {
	cancel context.CancelFunc
}

type opencodeHTTPDriver struct {
	orchBase
	mu                sync.Mutex
	opMu              sync.Mutex // serializes server spawn and session init
	cmd               *exec.Cmd
	stderr            *tailBuffer
	baseURL           string
	username          string
	password          string
	client            *opencodeHTTPClient
	sessionID         string
	model             string
	agent             string
	readOnly          bool
	variant           string
	runID             string
	runCtx            context.Context
	runCancel         context.CancelFunc
	promptSent        bool
	steering          int
	steerEpoch        int
	deferredIdle      bool
	deferredIdleID    string
	deferredIdleEpoch int
	runUserCount      int
	closing           bool
	stopping          bool
	procDone          chan struct{}
	sseCancel         context.CancelFunc
	sseDone           chan struct{}
	abortTimer        *time.Timer
	lastActive        time.Time
	parts             map[string]*ocPartState
	messages          map[string]*ocMessageState
	priorMsgs         map[string]struct{}
	subagents         map[string]*ocSubagentState
	pendingPerms      map[string]*ocPendingWait
	pendingQuests     map[string]*ocPendingWait
	todos             []opencodeTodoItem
	vcsBranch         string
	sawOutput         bool
	errText           string
	aborted           bool

	// Test hooks: nil in production.
	externalURL  string
	externalUser string
	externalPass string
	spawnCmdFn   func(th *OThread, env []string) (*exec.Cmd, error)
}

func normalizeOpencodeMode(mode string, readOnly bool) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if readOnly {
		switch m {
		case "", "plan":
			return "plan", nil
		case "build", "manual", "acceptedits", "default":
			return "", orchBadRequest("read-only thread cannot switch to a writable mode")
		default:
			return "", orchBadRequest("permissionMode must be plan for a read-only OpenCode thread")
		}
	}
	switch m {
	case "", "build", "manual", "acceptedits", "default":
		return "build", nil
	case "plan":
		return "plan", nil
	default:
		return "", orchBadRequest("permissionMode must be build or plan for OpenCode")
	}
}

func newOpencodeHTTPDriver(base orchBase, th *OThread) *opencodeHTTPDriver {
	d := &opencodeHTTPDriver{
		orchBase:      base,
		parts:         map[string]*ocPartState{},
		messages:      map[string]*ocMessageState{},
		priorMsgs:     map[string]struct{}{},
		subagents:     map[string]*ocSubagentState{},
		pendingPerms:  map[string]*ocPendingWait{},
		pendingQuests: map[string]*ocPendingWait{},
	}
	if th != nil {
		d.sessionID = th.NativeID
		d.model = strings.TrimSpace(th.Model)
		d.readOnly = threadReadOnly(th)
		if norm, err := normalizeOpencodeMode(th.PermissionMode, d.readOnly); err == nil {
			d.agent = norm
		} else if d.readOnly {
			d.agent = "plan"
		} else {
			d.agent = "build"
		}
		d.variant = strings.TrimSpace(getStoredThreadEffort(th.ID))
	}
	return d
}

// SetServerForTest injects an httptest.Server URL and credentials without spawning opencode serve.
func (d *opencodeHTTPDriver) SetServerForTest(baseURL, username, password string) {
	d.mu.Lock()
	d.externalURL = strings.TrimRight(baseURL, "/")
	d.externalUser = username
	d.externalPass = password
	d.mu.Unlock()
}

func opencodeRandomPassword() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func opencodeSetEnv(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+val)
}

func parseOpencodeModel(spec string) *opencodeModelRef {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil
	}
	if prov, mod, ok := strings.Cut(spec, "/"); ok && prov != "" && mod != "" {
		return &opencodeModelRef{ProviderID: prov, ModelID: mod}
	}
	if prov, mod, ok := strings.Cut(spec, ":"); ok && prov != "" && mod != "" {
		return &opencodeModelRef{ProviderID: prov, ModelID: mod}
	}
	return nil
}

func (d *opencodeHTTPDriver) buildPromptParts(text string, imgs []orchImage) ([]opencodePromptPart, error) {
	pics, files := splitUploads(imgs)
	promptText := withFilePaths(text, files)
	parts := []opencodePromptPart{{Type: "text", Text: promptText}}
	for _, im := range pics {
		b64, err := imageBase64(im)
		if err != nil {
			return nil, err
		}
		mime := firstOf(im.Mime, "image/png")
		parts = append(parts, opencodePromptPart{
			Type:     "file",
			Mime:     mime,
			Filename: im.Name,
			URL:      "data:" + mime + ";base64," + b64,
		})
	}
	return parts, nil
}

func (d *opencodeHTTPDriver) isReadOnly() bool {
	if d.m != nil && d.m.store != nil {
		if th, err := d.m.store.Thread(d.id); err == nil && th != nil {
			return threadReadOnly(th)
		}
	}
	d.mu.Lock()
	ro := d.readOnly
	d.mu.Unlock()
	return ro
}

func (d *opencodeHTTPDriver) effectiveAgent() string {
	readOnly := d.isReadOnly()
	d.mu.Lock()
	agent := d.agent
	d.mu.Unlock()
	if readOnly {
		return "plan"
	}
	if norm, err := normalizeOpencodeMode(agent, false); err == nil {
		return norm
	}
	return "build"
}

func (d *opencodeHTTPDriver) buildPromptRequest(parts []opencodePromptPart) opencodePromptRequest {
	agent := d.effectiveAgent()
	d.mu.Lock()
	model, variant := d.model, d.variant
	d.mu.Unlock()
	return opencodePromptRequest{
		Parts:   parts,
		Model:   parseOpencodeModel(model),
		Agent:   agent,
		Variant: variant,
	}
}

func (d *opencodeHTTPDriver) send(text string, imgs []orchImage) (string, error) {
	parts, err := d.buildPromptParts(text, imgs)
	if err != nil {
		return "", err
	}
	for {
		d.mu.Lock()
		if d.closing {
			d.mu.Unlock()
			return "", orchConflict("thread is closed")
		}
		activeRun := d.runID
		aborted := d.aborted
		cl := d.client
		sid := d.sessionID
		runCtx := d.runCtx
		d.mu.Unlock()

		if activeRun != "" {
			if aborted {
				return "", orchConflict("thread is interrupting")
			}
			if cl == nil || sid == "" {
				ctx, cancel := context.WithTimeout(context.Background(), opencodeServeStartTimeout)
				cl, sid, err = d.ensureServer(ctx)
				cancel()
				if err != nil {
					return "", err
				}
			}
			d.mu.Lock()
			if d.closing {
				d.mu.Unlock()
				return "", orchConflict("thread is closed")
			}
			stillActive := d.runID == activeRun && !d.aborted && (d.runCtx == nil || d.runCtx.Err() == nil)
			if stillActive {
				if d.client != nil {
					cl = d.client
				}
				if d.sessionID != "" {
					sid = d.sessionID
				}
				runCtx = d.runCtx
				d.steering++
			}
			d.mu.Unlock()

			if stillActive {
				reqBase := context.Background()
				if runCtx != nil {
					reqBase = runCtx
				}
				ctx, cancel := context.WithTimeout(reqBase, opencodeHTTPReqTimeout)
				err := cl.PromptAsync(ctx, sid, d.buildPromptRequest(parts))
				cancel()
				if err == nil {
					d.mu.Lock()
					stillSame := d.runID == activeRun && !d.aborted && !d.closing
					if stillSame {
						d.runUserCount++
						d.steerEpoch++
					}
					d.mu.Unlock()
					if stillSame {
						d.addUserItem(activeRun, text, imgs)
					}
					d.mu.Lock()
					d.steering--
					flushIdle := false
					recheck := false
					recheckEpoch := d.steerEpoch
					if d.steering == 0 && d.deferredIdle && d.deferredIdleID == activeRun && d.runID == activeRun {
						d.deferredIdle = false
						d.deferredIdleID = ""
						if d.deferredIdleEpoch == d.steerEpoch {
							flushIdle = true
						} else {
							recheck = true
						}
					}
					closing := d.closing
					aborted := d.aborted
					d.mu.Unlock()
					if flushIdle {
						d.completeTurnFromSSE(activeRun)
					} else if recheck {
						go d.recheckIdleAfterSteer(cl, activeRun, sid, recheckEpoch)
					}
					if stillSame {
						return "steer", nil
					}
					if closing {
						return "", orchConflict("thread is closed")
					}
					if aborted {
						return "", orchConflict("thread is interrupting")
					}
					return "", orchConflict("run ended while steering")
				}

				d.mu.Lock()
				d.steering--
				flushIdle := d.steering == 0 && d.deferredIdle && d.deferredIdleID == activeRun && d.runID == activeRun && d.steerEpoch == d.deferredIdleEpoch
				recheckIdle := d.steering == 0 && d.deferredIdle && d.deferredIdleID == activeRun && d.runID == activeRun && d.steerEpoch > d.deferredIdleEpoch
				if flushIdle || recheckIdle {
					d.deferredIdle = false
					d.deferredIdleID = ""
				}
				recheckEpoch := d.steerEpoch
				runEnded := d.runID != activeRun
				aborted := d.aborted
				closing := d.closing
				d.mu.Unlock()

				if flushIdle {
					d.completeTurnFromSSE(activeRun)
				} else if recheckIdle {
					go d.recheckIdleAfterSteer(cl, activeRun, sid, recheckEpoch)
				}
				if closing {
					return "", orchConflict("thread is closed")
				}
				if errors.Is(err, context.Canceled) && runEnded && !aborted {
					continue
				}
				return "", err
			}
		}

		runID := orchID("or_")
		d.mu.Lock()
		if d.closing {
			d.mu.Unlock()
			return "", orchConflict("thread is closed")
		}
		if d.runID != "" {
			aborted = d.aborted
			d.mu.Unlock()
			if aborted {
				return "", orchConflict("thread is interrupting")
			}
			continue
		}
		if d.runCancel != nil {
			d.runCancel()
		}
		newRunCtx, newRunCancel := context.WithCancel(context.Background())
		d.runID = runID
		d.runCtx = newRunCtx
		d.runCancel = newRunCancel
		d.promptSent = false
		d.runUserCount = 1
		d.deferredIdle = false
		d.deferredIdleID = ""
		d.deferredIdleEpoch = 0
		d.parts = map[string]*ocPartState{}
		d.messages = map[string]*ocMessageState{}
		d.sawOutput = false
		d.errText = ""
		d.aborted = false
		d.lastActive = time.Now()
		d.mu.Unlock()

		if err := d.beginRun(runID, text, imgs); err != nil {
			d.mu.Lock()
			if d.runID == runID {
				d.runID = ""
				if d.runCancel != nil {
					d.runCancel()
					d.runCancel = nil
				}
				d.runCtx = nil
			}
			d.mu.Unlock()
			return "", err
		}
		go d.runTurn(runID, newRunCtx, parts)
		return "turn", nil
	}
}

// Steer sends a mid-turn steering prompt or starts a new turn when idle.
func (d *opencodeHTTPDriver) Steer(text string, imgs []orchImage) (string, error) {
	return d.send(text, imgs)
}

func (d *opencodeHTTPDriver) runTurn(runID string, runCtx context.Context, parts []opencodePromptPart) {
	startCtx, cancelStart := context.WithTimeout(runCtx, opencodeServeStartTimeout)
	cl, sid, err := d.ensureServer(startCtx)
	cancelStart()
	if err != nil {
		d.mu.Lock()
		mine := d.runID == runID
		interrupted := d.aborted || runCtx.Err() != nil
		if mine && !interrupted {
			d.runID = ""
			if d.runCancel != nil {
				d.runCancel()
				d.runCancel = nil
			}
			d.runCtx = nil
		}
		d.mu.Unlock()
		if mine {
			if interrupted {
				d.finishRun(runID, "interrupted", "")
			} else {
				d.writeRunFailure(runID, err.Error(), true)
			}
		}
		return
	}
	d.mu.Lock()
	mine := d.runID == runID
	canPrompt := mine && !d.aborted && runCtx.Err() == nil
	interrupted := d.aborted || runCtx.Err() != nil
	d.mu.Unlock()
	if !canPrompt {
		if mine && interrupted {
			d.finishRun(runID, "interrupted", "")
		}
		return
	}
	reqCtx, cancelReq := context.WithTimeout(runCtx, opencodeHTTPReqTimeout)
	err = cl.PromptAsync(reqCtx, sid, d.buildPromptRequest(parts))
	cancelReq()
	if err != nil {
		d.mu.Lock()
		interrupted = d.aborted || runCtx.Err() != nil
		d.mu.Unlock()
		if interrupted {
			d.finishRun(runID, "interrupted", "")
			return
		}
		d.finishRun(runID, "failed", "opencode prompt_async failed: "+err.Error())
		return
	}
	d.mu.Lock()
	if d.runID == runID {
		d.promptSent = true
	}
	d.mu.Unlock()
}

func (d *opencodeHTTPDriver) ensureServer(ctx context.Context) (*opencodeHTTPClient, string, error) {
	d.opMu.Lock()
	defer d.opMu.Unlock()

	d.mu.Lock()
	if d.closing || d.stopping {
		d.mu.Unlock()
		return nil, "", errOrchClosed
	}
	if d.client != nil && d.sessionID != "" && d.procAliveLocked() && d.sseAliveLocked() {
		cl, sid := d.client, d.sessionID
		d.mu.Unlock()
		return cl, sid, nil
	}
	cl := d.client
	reuseServer := cl != nil && d.procAliveLocked()
	sseAlive := d.sseAliveLocked()
	extURL, extUser, extPass := d.externalURL, d.externalUser, d.externalPass
	d.mu.Unlock()

	th, err := d.m.store.Thread(d.id)
	if err != nil {
		return nil, "", err
	}

	if !reuseServer {
		var baseURL, user, pass string
		if extURL != "" {
			baseURL, user, pass = extURL, extUser, extPass
		} else {
			baseURL, user, pass, err = d.spawnServe(ctx, th)
			if err != nil {
				return nil, "", err
			}
		}

		cl = newOpencodeHTTPClient(baseURL, &http.Client{Timeout: opencodeHTTPReqTimeout}).
			WithDirectory(th.Cwd).
			WithBasicAuth(user, pass)

		d.mu.Lock()
		if d.closing || d.stopping {
			d.mu.Unlock()
			return nil, "", errOrchClosed
		}
		d.baseURL, d.username, d.password = baseURL, user, pass
		d.client = cl
		d.mu.Unlock()

		if err := d.startSSE(ctx, cl); err != nil {
			d.mu.Lock()
			if d.client == cl {
				d.client = nil
			}
			var cmd *exec.Cmd
			if extURL == "" && d.cmd != nil {
				cmd = d.cmd
				d.cmd = nil
			}
			d.mu.Unlock()
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			return nil, "", err
		}
	} else if !sseAlive {
		if err := d.startSSE(ctx, cl); err != nil {
			return nil, "", err
		}
	}

	sid := strings.TrimSpace(th.NativeID)
	if sid != "" {
		if existing, getErr := cl.GetSession(ctx, sid); getErr == nil && existing != nil && existing.ID != "" {
			sid = existing.ID
			d.m.setNative(d.id, sid)
		} else {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			sid = ""
		}
	}
	if sid == "" {
		created, cErr := cl.CreateSession(ctx, "", th.Title)
		if cErr != nil {
			return nil, "", fmt.Errorf("opencode create session: %w", cErr)
		}
		if created == nil || created.ID == "" {
			return nil, "", errors.New("opencode create session returned empty id")
		}
		sid = created.ID
		d.m.setNative(d.id, sid)
		_ = d.m.store.write(func(t *orchTx) error {
			cur, err := t.thread(d.id)
			if err != nil {
				return err
			}
			cur.NativeID = sid
			d.putThreadTx(t, cur)
			return nil
		})
	}

	d.mu.Lock()
	d.sessionID = sid
	d.mu.Unlock()

	go d.refreshModels(cl)
	return cl, sid, nil
}

func (d *opencodeHTTPDriver) spawnServe(ctx context.Context, th *OThread) (string, string, string, error) {
	pass, err := opencodeRandomPassword()
	if err != nil {
		return "", "", "", fmt.Errorf("opencode server password: %w", err)
	}
	user := opencodeDefaultUsername

	env := os.Environ()
	bin := resolveBinary("opencode")
	env = binPathEnv(env, bin)
	env = append(env, "AGENT_MONITOR_DRIVEN="+d.id)
	env = append(env, d.m.orchProcEnv(th)...)
	env = opencodeSetEnv(env, "OPENCODE_SERVER_USERNAME", user)
	env = opencodeSetEnv(env, "OPENCODE_SERVER_PASSWORD", pass)

	var cmd *exec.Cmd
	if d.spawnCmdFn != nil {
		cmd, err = d.spawnCmdFn(th, env)
		if err != nil {
			return "", "", "", err
		}
	} else {
		cmd = exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", "0")
		cmd.Env = env
	}
	if cmd.Dir == "" {
		cmd.Dir = th.Cwd
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", "", fmt.Errorf("opencode stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", "", "", fmt.Errorf("opencode stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return "", "", "", fmt.Errorf("start opencode serve: %w", err)
	}

	tb := &tailBuffer{max: 8 << 10}
	procDone := make(chan struct{})
	urlCh := make(chan string, 1)
	var urlOnce sync.Once
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)

	scanPipe := func(r io.Reader) {
		defer pipeWG.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 16<<10), 512<<10)
		for sc.Scan() {
			line := sc.Text()
			_, _ = tb.Write([]byte(line + "\n"))
			if m := opencodeListenURLRe.FindString(line); m != "" {
				urlOnce.Do(func() { urlCh <- strings.TrimRight(m, "/") })
			}
		}
	}
	go scanPipe(stdout)
	go scanPipe(stderr)

	d.mu.Lock()
	closing := d.closing || d.stopping
	if !closing {
		d.cmd = cmd
		d.stderr = tb
		d.procDone = procDone
	}
	d.mu.Unlock()

	go func() {
		pipeWG.Wait()
		waitErr := cmd.Wait()
		close(procDone)
		d.onProcExit(cmd, tb, waitErr)
	}()

	if closing {
		_ = cmd.Process.Kill()
		return "", "", "", errOrchClosed
	}

	select {
	case u := <-urlCh:
		return u, user, pass, nil
	case <-procDone:
		tail := strings.TrimSpace(tb.lastLines(6))
		if tail == "" {
			tail = "opencode serve exited before reporting listen URL"
		}
		return "", "", "", errors.New(tail)
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return "", "", "", fmt.Errorf("timed out waiting for opencode serve listen URL: %s", strings.TrimSpace(tb.lastLines(4)))
	}
}

func (d *opencodeHTTPDriver) onProcExit(cmd *exec.Cmd, tb *tailBuffer, waitErr error) {
	d.mu.Lock()
	if d.cmd != cmd {
		d.mu.Unlock()
		return
	}
	d.cmd = nil
	closing, stopping := d.closing, d.stopping
	runID := d.runID
	d.runID = ""
	d.promptSent = false
	d.deferredIdle = false
	d.deferredIdleID = ""
	d.deferredIdleEpoch = 0
	runCancel := d.runCancel
	d.runCancel = nil
	d.runCtx = nil
	sseCancel := d.sseCancel
	d.sseCancel = nil
	d.cancelAllWaitsLocked()
	d.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}
	if sseCancel != nil {
		sseCancel()
	}
	if closing || stopping || d.m.stopping.Load() {
		return
	}
	summary := strings.TrimSpace(tb.lastLines(6))
	if summary == "" {
		if waitErr != nil {
			summary = "opencode serve exited: " + waitErr.Error()
		} else {
			summary = "opencode serve exited"
		}
	}
	d.writeExit(runID, summary, waitErr != nil || runID != "")
	d.m.noteProcEnd(d.id)
}

func (d *opencodeHTTPDriver) sseAliveLocked() bool {
	if d.sseDone == nil {
		return false
	}
	select {
	case <-d.sseDone:
		return false
	default:
		return true
	}
}

func (d *opencodeHTTPDriver) startSSE(ctx context.Context, cl *opencodeHTTPClient) error {
	d.mu.Lock()
	if d.sseCancel != nil {
		d.sseCancel()
	}
	sseCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.sseCancel = cancel
	d.sseDone = done
	d.mu.Unlock()

	ready := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(done)
		err := cl.streamGlobalEventsReady(
			sseCtx,
			func() { close(ready) },
			func() { go d.reconcileAfterSSEReconnect(cl) },
			d.handleSSEEvent,
		)
		if err != nil {
			errCh <- err
		}
	}()

	stopFailed := func() {
		cancel()
		d.mu.Lock()
		if d.sseDone == done {
			d.sseCancel = nil
			d.sseDone = nil
		}
		d.mu.Unlock()
		<-done
	}

	timeout := opencodeSSEReadyTimeout
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ready:
		return nil
	case <-done:
		d.mu.Lock()
		if d.sseDone == done {
			d.sseCancel = nil
			d.sseDone = nil
		}
		d.mu.Unlock()
		select {
		case err := <-errCh:
			return err
		default:
			return errors.New("opencode SSE stream exited before becoming ready")
		}
	case <-ctx.Done():
		stopFailed()
		return ctx.Err()
	case <-timer.C:
		stopFailed()
		select {
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("opencode SSE failed to connect: %w", err)
			}
		default:
		}
		return fmt.Errorf("timed out waiting for opencode SSE stream after %s", timeout)
	}
}

func (d *opencodeHTTPDriver) isTrackedSession(evSID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sessionID == "" || evSID == "" || evSID == d.sessionID {
		return true
	}
	return d.subagents[evSID] != nil
}

func (d *opencodeHTTPDriver) reconcileDescendants(runID, mainSID string, sessions []opencodeHTTPSessionInfo) {
	if mainSID == "" || len(sessions) == 0 {
		return
	}
	// Walk until fixed point so grandchildren are discovered regardless of order.
	for {
		added := false
		for _, s := range sessions {
			if s.ID == "" || s.ID == mainSID || s.ParentID == "" {
				continue
			}
			d.mu.Lock()
			_, already := d.subagents[s.ID]
			parentTracked := s.ParentID == mainSID || d.subagents[s.ParentID] != nil
			d.mu.Unlock()
			if already || !parentTracked {
				continue
			}
			d.handleSubagentSession(runID, s.ID, map[string]any{"id": s.ID, "parentID": s.ParentID, "title": s.Title})
			added = true
		}
		if !added {
			break
		}
	}
}

func (d *opencodeHTTPDriver) reconcileAfterSSEReconnect(cl *opencodeHTTPClient) {
	if cl == nil {
		return
	}
	d.mu.Lock()
	if d.closing || d.stopping || d.client != cl {
		d.mu.Unlock()
		return
	}
	mainSID := d.sessionID
	runID := d.runID
	promptSent := d.promptSent
	prevPerms := make(map[string]struct{}, len(d.pendingPerms))
	for id := range d.pendingPerms {
		prevPerms[id] = struct{}{}
	}
	prevQuests := make(map[string]struct{}, len(d.pendingQuests))
	for id := range d.pendingQuests {
		prevQuests[id] = struct{}{}
	}
	d.mu.Unlock()
	if mainSID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if sessions, err := cl.ListSessions(ctx); err == nil && len(sessions) > 0 {
		d.reconcileDescendants(runID, mainSID, sessions)
	}

	hasPendingApproval := false
	if perms, err := cl.ListPermissions(ctx); err == nil {
		livePerms := make(map[string]struct{}, len(perms))
		for _, p := range perms {
			if p.ID == "" || !d.isTrackedSession(p.SessionID) {
				continue
			}
			livePerms[p.ID] = struct{}{}
			hasPendingApproval = true
			d.handlePermissionAsked(runID, firstOf(p.SessionID, mainSID), ocPermissionToProps(p))
		}
		for id := range prevPerms {
			if _, ok := livePerms[id]; !ok {
				d.cancelPendingPerm(id)
			}
		}
	}

	if quests, err := cl.ListQuestions(ctx); err == nil {
		liveQuests := make(map[string]struct{}, len(quests))
		for _, q := range quests {
			if q.ID == "" || !d.isTrackedSession(q.SessionID) {
				continue
			}
			liveQuests[q.ID] = struct{}{}
			hasPendingApproval = true
			d.openQuestionApproval(runID, firstOf(q.SessionID, mainSID), q)
		}
		for id := range prevQuests {
			if _, ok := liveQuests[id]; !ok {
				d.cancelPendingQuestion(id)
			}
		}
	}

	info, getErr := cl.GetSession(ctx, mainSID)
	infoStatus := ""
	if getErr == nil && info != nil {
		infoStatus = info.statusType()
		if title := strings.TrimSpace(info.Title); title != "" && !opencodeDefaultTitle(title) {
			d.handleMainSessionUpdated(map[string]any{"info": map[string]any{"title": title}})
		}
	}
	statuses, statusErr := cl.SessionStatuses(ctx)

	if statusErr == nil && statuses != nil {
		d.mu.Lock()
		var activeSubs []string
		for sid, sub := range d.subagents {
			if !sub.ended {
				activeSubs = append(activeSubs, sid)
			}
		}
		d.mu.Unlock()
		for _, sid := range activeSubs {
			st, ok := statuses[sid]
			if !ok || strings.EqualFold(st.Type, "idle") {
				d.handleSubagentEvent(sid, opencodeSSEEvent{Type: "session.idle"})
			}
		}
	}

	if runID == "" || !promptSent || hasPendingApproval {
		return
	}
	d.mu.Lock()
	stillSameRun := d.runID == runID && d.promptSent
	anyWait := len(d.pendingPerms) > 0 || len(d.pendingQuests) > 0
	d.mu.Unlock()
	if !stillSameRun || anyWait {
		return
	}

	idle := false
	switch infoStatus {
	case "idle":
		idle = true
	case "busy", "running", "retry":
		idle = false
	default:
		if statusErr == nil && statuses != nil {
			if st, ok := statuses[mainSID]; ok {
				idle = strings.EqualFold(st.Type, "idle")
			} else if getErr == nil && info != nil {
				idle = true
			}
		}
	}
	if idle {
		d.replayMissedMessages(ctx, cl, runID, mainSID)
		d.completeTurnFromSSE(runID)
	}
}

func ocMessageError(raw any) string {
	if msg := ocExtractError(raw); msg != "" {
		return msg
	}
	switch v := raw.(type) {
	case nil:
		return ""
	case bool:
		if !v {
			return ""
		}
		return "OpenCode assistant error"
	case map[string]any:
		if len(v) == 0 {
			return ""
		}
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return "OpenCode assistant error"
	}
	return ""
}

func selectOpencodeRunMessages(msgs []opencodeHTTPMessage, priorMsgs, curMsgs map[string]struct{}, runUserCount int) []opencodeHTTPMessage {
	tail := make([]opencodeHTTPMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Info.ID != "" {
			if _, seen := priorMsgs[m.Info.ID]; seen {
				continue
			}
		}
		tail = append(tail, m)
	}
	if len(tail) == 0 {
		return nil
	}
	if runUserCount <= 0 {
		runUserCount = 1
	}
	// On resumed sessions with empty priorMsgs, anchor at the last runUserCount user turns.
	start := 0
	usersSeen := 0
	for i := len(tail) - 1; i >= 0; i-- {
		if strings.EqualFold(tail[i].Info.Role, "user") {
			usersSeen++
			if usersSeen == runUserCount {
				start = i
				break
			}
		}
	}
	for i := 0; i < start; i++ {
		if _, known := curMsgs[tail[i].Info.ID]; known {
			start = i
			break
		}
	}
	return tail[start:]
}

func (d *opencodeHTTPDriver) applyMessageInfo(runID string, info opencodeMessageInfo, setDriverErr bool) {
	msgID := strings.TrimSpace(info.ID)
	if msgID == "" {
		return
	}
	var inTok, outTok, cachedIn int64
	if info.Tokens != nil {
		inTok = int64(info.Tokens.Input)
		outTok = int64(info.Tokens.Output) + int64(info.Tokens.Reasoning)
		cachedIn = int64(info.Tokens.Cache.Read)
		inTok += cachedIn + int64(info.Tokens.Cache.Write)
	}
	errMsg := ocMessageError(info.Error)

	d.mu.Lock()
	if runID != "" && d.runID != runID {
		d.mu.Unlock()
		return
	}
	ms := d.messages[msgID]
	if ms == nil {
		ms = &ocMessageState{}
		d.messages[msgID] = ms
	}
	if info.Role != "" {
		ms.role = info.Role
	}
	if inTok > 0 || outTok > 0 || cachedIn > 0 {
		ms.inTokens, ms.outTokens, ms.cachedIn = inTok, outTok, cachedIn
	}
	if info.Cost > 0 {
		ms.costUSD = info.Cost
	}
	if errMsg != "" {
		ms.errText = errMsg
		if setDriverErr {
			d.errText = errMsg
		}
	}
	d.mu.Unlock()
}

func (d *opencodeHTTPDriver) hasPart(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.parts[key] != nil
}

func (d *opencodeHTTPDriver) replayMessagePart(runID, msgID string, p opencodeMessagePart) {
	partID := strings.TrimSpace(p.ID)
	partType := strings.TrimSpace(p.Type)
	if partID == "" || partType == "" {
		return
	}
	if p.MessageID != "" {
		msgID = p.MessageID
	}
	ended := p.Time.End > 0
	switch partType {
	case "text":
		if p.Text == "" && !d.hasPart(partID) {
			return
		}
		d.streamTextPart(runID, partID, msgID, "agent", p.Text, "", ended)
	case "reasoning":
		if p.Text == "" && !d.hasPart(partID) {
			return
		}
		d.streamTextPart(runID, partID, msgID, "reasoning", p.Text, "", ended)
	case "tool":
		partMap := map[string]any{
			"id":        partID,
			"messageID": msgID,
			"type":      "tool",
			"tool":      p.Tool,
			"callID":    p.CallID,
		}
		if p.State != nil {
			partMap["state"] = map[string]any{
				"status":   p.State.Status,
				"title":    p.State.Title,
				"input":    p.State.Input,
				"output":   p.State.Output,
				"error":    p.State.Error,
				"metadata": p.State.Metadata,
			}
		}
		d.handleToolPart(runID, partID, msgID, partMap)
	case "patch":
		if len(p.Files) == 0 {
			return
		}
		d.handlePatchPart(runID, partID, msgID, map[string]any{
			"id":        partID,
			"messageID": msgID,
			"type":      "patch",
			"files":     p.Files,
		})
	}
}

func (d *opencodeHTTPDriver) replayMissedMessages(ctx context.Context, cl *opencodeHTTPClient, runID, mainSID string) {
	if cl == nil || runID == "" || mainSID == "" {
		return
	}
	msgs, err := cl.ListMessages(ctx, mainSID)
	if err != nil || len(msgs) == 0 {
		return
	}
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	priorMsgs := make(map[string]struct{}, len(d.priorMsgs))
	for id := range d.priorMsgs {
		priorMsgs[id] = struct{}{}
	}
	curMsgs := make(map[string]struct{}, len(d.messages))
	for id := range d.messages {
		curMsgs[id] = struct{}{}
	}
	userCount := d.runUserCount
	d.mu.Unlock()

	selected := selectOpencodeRunMessages(msgs, priorMsgs, curMsgs, userCount)
	var lastAssistantErr string
	sawAssistant := false
	for _, m := range selected {
		d.applyMessageInfo(runID, m.Info, false)
		if strings.EqualFold(m.Info.Role, "user") {
			continue
		}
		if m.Info.Role == "" || strings.EqualFold(m.Info.Role, "assistant") {
			sawAssistant = true
			lastAssistantErr = ocMessageError(m.Info.Error)
		}
		for _, p := range m.Parts {
			d.replayMessagePart(runID, m.Info.ID, p)
		}
	}
	if sawAssistant && lastAssistantErr != "" {
		d.mu.Lock()
		if d.runID == runID {
			d.errText = lastAssistantErr
		}
		d.mu.Unlock()
	}
}

func (d *opencodeHTTPDriver) recheckIdleAfterSteer(cl *opencodeHTTPClient, runID, sid string, epoch int) {
	if cl == nil || sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, getErr := cl.GetSession(ctx, sid)
	infoStatus := ""
	if getErr == nil && info != nil {
		infoStatus = info.statusType()
	}
	statuses, statusErr := cl.SessionStatuses(ctx)
	idle := false
	switch infoStatus {
	case "idle":
		idle = true
	case "busy", "running", "retry":
		idle = false
	default:
		if statusErr == nil && statuses != nil {
			if st, ok := statuses[sid]; ok {
				idle = strings.EqualFold(st.Type, "idle")
			}
		}
	}
	if !idle {
		return
	}
	d.mu.Lock()
	stillMatch := d.runID == runID && d.steerEpoch == epoch && d.steering == 0 && !d.closing && !d.stopping
	d.mu.Unlock()
	if !stillMatch {
		return
	}
	d.replayMissedMessages(ctx, cl, runID, sid)
	d.completeTurnFromSSE(runID)
}

func (d *opencodeHTTPDriver) refreshModels(cl *opencodeHTTPClient) {
	if d.m == nil || d.m.agents == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pl, err := cl.ListProviders(ctx)
	if err != nil || pl == nil {
		return
	}
	connected := map[string]bool{}
	for _, id := range pl.Connected {
		connected[id] = true
	}
	var rows []any
	for _, prov := range pl.All {
		if len(connected) > 0 && !connected[prov.ID] {
			continue
		}
		var ids []string
		for mid := range prov.Models {
			ids = append(ids, mid)
		}
		sort.Strings(ids)
		for _, mid := range ids {
			m := prov.Models[mid]
			full := prov.ID + "/" + mid
			label := firstOf(m.Name, full)
			rows = append(rows, map[string]any{"id": full, "label": label, "provider": prov.ID})
		}
	}
	if len(rows) > 0 {
		d.m.agents.setModels("opencode", rows)
	}
}

func (d *opencodeHTTPDriver) handleSSEEvent(ev opencodeSSEEvent) {
	if ev.Type == "" || ev.Type == "server.connected" || ev.Type == "server.heartbeat" {
		return
	}
	evSID := ocEventSessionID(ev)
	var parentID string
	var sessInfo map[string]any
	if ev.Type == "session.created" || ev.Type == "session.updated" {
		sessInfo, _ = ev.Properties["info"].(map[string]any)
		parentID = ocPropStr(sessInfo, "parentID", "parentId")
	}

	d.mu.Lock()
	mainSID := d.sessionID
	runID := d.runID
	_, isSub := d.subagents[evSID]
	parentTracked := parentID != "" && ((mainSID != "" && parentID == mainSID) || d.subagents[parentID] != nil)
	d.lastActive = time.Now()
	d.mu.Unlock()

	if (ev.Type == "session.created" || ev.Type == "session.updated") && parentTracked && evSID != "" && evSID != mainSID {
		d.handleSubagentSession(runID, evSID, sessInfo)
		return
	}

	isTracked := (mainSID == "" || evSID == "" || evSID == mainSID) || isSub
	if !isTracked {
		return
	}

	// Route permissions and questions for main session and all descendants before subagent handling.
	switch ev.Type {
	case "permission.asked", "permission.updated":
		d.handlePermissionAsked(runID, firstOf(evSID, mainSID), ev.Properties)
		return
	case "permission.replied":
		d.cancelPendingPerm(ocPropStr(ev.Properties, "requestID", "permissionID", "id"))
		return
	case "question.asked":
		d.handleQuestionAsked(runID, firstOf(evSID, mainSID), ev.Properties)
		return
	case "question.replied", "question.rejected":
		d.cancelPendingQuestion(ocPropStr(ev.Properties, "requestID", "id"))
		return
	}

	if isSub && evSID != mainSID {
		d.handleSubagentEvent(evSID, ev)
		return
	}

	switch ev.Type {
	case "session.updated":
		d.handleMainSessionUpdated(ev.Properties)
	case "session.diff":
		d.handleSessionDiff(runID, ev.Properties)
	case "message.updated":
		d.handleMessageUpdated(ev.Properties)
	case "message.part.updated":
		d.handlePartUpdated(runID, ev.Properties)
	case "message.part.delta":
		d.handlePartDelta(runID, ev.Properties)
	case "session.status":
		status, _ := ev.Properties["status"].(map[string]any)
		if ocPropStr(status, "type") == "idle" && runID != "" {
			d.completeTurnFromSSE(runID)
		}
	case "session.idle":
		if runID != "" {
			d.completeTurnFromSSE(runID)
		}
	case "session.error":
		msg := firstOf(ocExtractError(ev.Properties["error"]), "OpenCode session error")
		if runID != "" {
			d.finishRun(runID, "failed", msg)
		}
	case "todo.updated":
		d.handleTodoUpdated(ev.Properties)
	case "session.compacted":
		d.handleSessionCompacted(runID, ev.Properties)
	case "vcs.branch.updated":
		d.handleVCSBranchUpdated(ev.Properties)
	}
}

func (d *opencodeHTTPDriver) handleTodoUpdated(props map[string]any) {
	raw, err := json.Marshal(props["todos"])
	if err == nil {
		var todos []opencodeTodoItem
		if json.Unmarshal(raw, &todos) == nil {
			d.mu.Lock()
			d.todos = todos
			d.mu.Unlock()
		}
	}
	publishV3("opencode", d.id, map[string]any{
		"event": "todo.updated",
		"todos": props["todos"],
	})
}

func (d *opencodeHTTPDriver) handleSessionCompacted(runID string, props map[string]any) {
	if runID != "" && d.m != nil && d.m.store != nil {
		now := time.Now().UnixMilli()
		it := &OItem{
			ID:        runID + ".compacted." + strconv.FormatInt(time.Now().UnixNano(), 36),
			ThreadID:  d.id,
			RunID:     runID,
			Kind:      "status",
			Status:    "completed",
			Text:      "Session compacted",
			StartedAt: now,
			EndedAt:   now,
		}
		_ = d.m.store.write(func(t *orchTx) error { return d.emitItem(t, it) })
	}
	publishV3("opencode", d.id, map[string]any{
		"event":      "session.compacted",
		"properties": props,
	})
}

func (d *opencodeHTTPDriver) handleVCSBranchUpdated(props map[string]any) {
	branch := strings.TrimSpace(ocPropStr(props, "branch"))
	if branch != "" {
		d.mu.Lock()
		d.vcsBranch = branch
		d.mu.Unlock()
	}
	publishV3("opencode", d.id, map[string]any{
		"event":  "vcs.branch.updated",
		"branch": branch,
	})
}

func (d *opencodeHTTPDriver) CachedTodos() []opencodeTodoItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]opencodeTodoItem(nil), d.todos...)
}

func (d *opencodeHTTPDriver) VCSBranch() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.vcsBranch
}

func (d *opencodeHTTPDriver) handleMainSessionUpdated(props map[string]any) {
	info, _ := props["info"].(map[string]any)
	title := strings.TrimSpace(ocPropStr(info, "title"))
	if title == "" || opencodeDefaultTitle(title) {
		return
	}
	_ = d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil || th.Title != "" {
			return nil
		}
		th.Title = title
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *opencodeHTTPDriver) handleSubagentSession(runID, childSID string, info map[string]any) {
	title := firstOf(strings.TrimSpace(ocPropStr(info, "title")), "Subagent "+childSID)
	d.mu.Lock()
	sub := d.subagents[childSID]
	if sub == nil {
		prefix := firstOf(runID, "sub")
		sub = &ocSubagentState{
			sessionID: childSID,
			itemID:    prefix + ".sub." + childSID,
			title:     title,
		}
		d.subagents[childSID] = sub
		d.mu.Unlock()
		now := time.Now().UnixMilli()
		it := &OItem{
			ID: sub.itemID, ThreadID: d.id, RunID: runID,
			Kind: "task", Status: "started",
			Command: title, Text: title, ChildID: childSID,
			StartedAt: now,
		}
		_ = d.m.store.write(func(t *orchTx) error {
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.started", map[string]any{"item": it})
			return nil
		})
		return
	}
	if title != "" && title != sub.title {
		sub.title = title
	}
	itemID := sub.itemID
	d.mu.Unlock()
	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(itemID)
		if err != nil {
			return nil
		}
		it.Command, it.Text = title, title
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.updated", map[string]any{"item": it})
		return nil
	})
}

func (d *opencodeHTTPDriver) handleSubagentEvent(childSID string, ev opencodeSSEEvent) {
	var finalStatus, errOut string
	switch ev.Type {
	case "session.idle":
		finalStatus = "completed"
	case "session.status":
		status, _ := ev.Properties["status"].(map[string]any)
		if ocPropStr(status, "type") == "idle" {
			finalStatus = "completed"
		}
	case "session.error":
		finalStatus = "failed"
		errOut = ocExtractError(ev.Properties["error"])
	default:
		return
	}
	if finalStatus == "" {
		return
	}
	d.mu.Lock()
	sub := d.subagents[childSID]
	if sub == nil || sub.ended {
		d.mu.Unlock()
		return
	}
	sub.ended = true
	itemID := sub.itemID
	d.mu.Unlock()

	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(itemID)
		if err != nil {
			return nil
		}
		it.Status = finalStatus
		if errOut != "" {
			it.Output = errOut
		}
		it.EndedAt = t.now
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

func (d *opencodeHTTPDriver) handleMessageUpdated(props map[string]any) {
	info, _ := props["info"].(map[string]any)
	msgID := ocPropStr(info, "id")
	if msgID == "" {
		return
	}
	role := ocPropStr(info, "role")
	var inTok, outTok, cachedIn int64
	if tok, ok := info["tokens"].(map[string]any); ok {
		inTok = ocFloatInt64(tok["input"])
		outTok = ocFloatInt64(tok["output"]) + ocFloatInt64(tok["reasoning"])
		if cache, ok := tok["cache"].(map[string]any); ok {
			cachedIn = ocFloatInt64(cache["read"])
			inTok += cachedIn + ocFloatInt64(cache["write"])
		}
	}
	var cost float64
	if c, ok := info["cost"].(float64); ok {
		cost = c
	}
	errMsg := ocExtractError(info["error"])

	d.mu.Lock()
	ms := d.messages[msgID]
	if ms == nil {
		ms = &ocMessageState{}
		d.messages[msgID] = ms
	}
	if role != "" {
		ms.role = role
	}
	if inTok > 0 || outTok > 0 || cachedIn > 0 {
		ms.inTokens, ms.outTokens, ms.cachedIn = inTok, outTok, cachedIn
	}
	if cost > 0 {
		ms.costUSD = cost
	}
	if errMsg != "" {
		ms.errText = errMsg
		d.errText = errMsg
	}
	d.mu.Unlock()
}

func ocFloatInt64(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

func ocAnyInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func (d *opencodeHTTPDriver) isUserMessage(msgID string) bool {
	if msgID == "" {
		return false
	}
	d.mu.Lock()
	ms := d.messages[msgID]
	d.mu.Unlock()
	return ms != nil && ms.role == "user"
}

func (d *opencodeHTTPDriver) handlePartDelta(runID string, props map[string]any) {
	if runID == "" {
		return
	}
	msgID := ocPropStr(props, "messageID", "messageId")
	if d.isUserMessage(msgID) {
		return
	}
	partID := ocPropStr(props, "partID", "partId", "id")
	delta := ocPropStr(props, "delta")
	if partID == "" || delta == "" {
		return
	}
	kind := "agent"
	field := ocPropStr(props, "field")
	if strings.Contains(strings.ToLower(field), "reason") || strings.Contains(strings.ToLower(field), "think") {
		kind = "reasoning"
	}
	d.streamTextPart(runID, partID, msgID, kind, "", delta, false)
}

func (d *opencodeHTTPDriver) handlePartUpdated(runID string, props map[string]any) {
	if runID == "" {
		return
	}
	part, _ := props["part"].(map[string]any)
	if part == nil {
		return
	}
	msgID := ocPropStr(part, "messageID", "messageId")
	if d.isUserMessage(msgID) {
		return
	}
	partID := ocPropStr(part, "id")
	partType := ocPropStr(part, "type")
	if partID == "" || partType == "" {
		return
	}
	delta := ocPropStr(props, "delta")
	ended := false
	if tm, ok := part["time"].(map[string]any); ok {
		if end, ok := tm["end"].(float64); ok && end > 0 {
			ended = true
		}
	}

	switch partType {
	case "text":
		d.streamTextPart(runID, partID, msgID, "agent", ocPropStr(part, "text"), delta, ended)
	case "reasoning":
		d.streamTextPart(runID, partID, msgID, "reasoning", ocPropStr(part, "text"), delta, ended)
	case "tool":
		d.handleToolPart(runID, partID, msgID, part)
	case "patch":
		d.handlePatchPart(runID, partID, msgID, part)
	}
}

func (d *opencodeHTTPDriver) streamTextPart(runID, partID, msgID, kind, fullText, delta string, ended bool) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	d.sawOutput = true
	ps := d.parts[partID]
	created := false
	if ps == nil {
		ps = &ocPartState{
			itemID: runID + "." + partID,
			kind:   kind,
			msgID:  msgID,
		}
		d.parts[partID] = ps
		created = true
	}
	itemID := ps.itemID
	var addDelta string
	replaceFull := false
	if delta != "" {
		addDelta = delta
		ps.text += delta
		if fullText != "" && len(fullText) > len(ps.text) && strings.HasPrefix(fullText, ps.text) {
			extra := fullText[len(ps.text):]
			addDelta += extra
			ps.text = fullText
		}
	} else if fullText != "" && fullText != ps.text {
		if strings.HasPrefix(fullText, ps.text) {
			addDelta = fullText[len(ps.text):]
			ps.text = fullText
		} else {
			ps.text = fullText
			replaceFull = true
		}
	}
	finalText := ps.text
	alreadyEnded := ps.ended
	if ended {
		ps.ended = true
	}
	d.mu.Unlock()

	if created {
		now := time.Now().UnixMilli()
		it := &OItem{
			ID: itemID, ThreadID: d.id, RunID: runID,
			Kind: kind, Status: "started",
			StartedAt: now,
		}
		_ = d.m.store.write(func(t *orchTx) error {
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.started", map[string]any{"item": it})
			return nil
		})
	}
	if addDelta != "" && !alreadyEnded {
		d.m.store.AppendDelta(d.id, itemID, "text", addDelta)
	}
	if replaceFull && !alreadyEnded {
		d.m.store.flushDeltas(itemID)
		_ = d.m.store.write(func(t *orchTx) error {
			it, err := t.item(itemID)
			if err != nil {
				return nil
			}
			it.Text = finalText
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.updated", map[string]any{"item": it})
			return nil
		})
	}
	if ended && !alreadyEnded {
		d.completeTextPart(itemID, finalText)
	}
}

func (d *opencodeHTTPDriver) completeTextPart(itemID, finalText string) {
	d.m.store.flushDeltas(itemID)
	_ = d.m.store.write(func(t *orchTx) error {
		it, err := t.item(itemID)
		if err != nil {
			return nil
		}
		if finalText != "" {
			it.Text = finalText
		}
		it.Status = "completed"
		it.EndedAt = t.now
		if err := t.putItem(it); err != nil {
			return err
		}
		t.emit(d.id, "item.completed", map[string]any{"item": it})
		return nil
	})
}

func ocToolKind(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "shell", "exec", "run":
		return "command"
	case "edit", "write", "patch", "apply_patch", "multiedit", "notebookedit":
		return "fileChange"
	case "task", "agent":
		return "task"
	default:
		return "tool"
	}
}

func ocToolSummary(tool, title string, input map[string]any) (string, []OFile) {
	cmd := firstOf(
		ocPropStr(input, "command", "cmd"),
		ocPropStr(input, "filePath", "file_path", "path", "filepath"),
		title,
		tool,
	)
	if tool != "" && cmd != tool && !strings.HasPrefix(strings.ToLower(cmd), strings.ToLower(tool)) {
		if ocToolKind(tool) != "command" {
			cmd = tool + " " + cmd
		}
	}
	var files []OFile
	if p := ocPropStr(input, "filePath", "file_path", "path", "filepath"); p != "" && ocToolKind(tool) == "fileChange" {
		oldStr := ocPropStr(input, "oldString", "old_string", "oldText")
		newStr := ocPropStr(input, "newString", "new_string", "newText", "content")
		add, del := ocLineDiffCounts(oldStr, newStr)
		kind := "modify"
		if strings.EqualFold(tool, "write") && oldStr == "" {
			kind = "add"
		}
		files = append(files, OFile{Path: p, Kind: kind, Add: add, Del: del})
	}
	return cmd, files
}

func ocLineDiffCounts(oldText, newText string) (add, del int) {
	if oldText == "" && newText == "" {
		return 0, 0
	}
	countLines := func(s string) int {
		if s == "" {
			return 0
		}
		return strings.Count(s, "\n") + 1
	}
	return countLines(newText), countLines(oldText)
}

func (d *opencodeHTTPDriver) handleToolPart(runID, partID, msgID string, part map[string]any) {
	toolName := ocPropStr(part, "tool")
	callID := firstOf(ocPropStr(part, "callID", "callId"), partID)
	state, _ := part["state"].(map[string]any)
	status := strings.ToLower(ocPropStr(state, "status"))
	input, _ := state["input"].(map[string]any)
	title := ocPropStr(state, "title")
	output := ocPropStr(state, "output")
	errStr := ocPropStr(state, "error")
	meta, _ := state["metadata"].(map[string]any)

	var exitCode *int
	if meta != nil {
		for _, k := range []string{"exit", "exitCode", "exit_code"} {
			if n, ok := ocAnyInt(meta[k]); ok {
				exitCode = &n
				break
			}
		}
	}

	kind := ocToolKind(toolName)
	cmd, files := ocToolSummary(toolName, title, input)

	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	d.sawOutput = true
	key := "tool:" + callID
	ps := d.parts[key]
	created := false
	if ps == nil {
		ps = &ocPartState{
			itemID:  runID + ".tool." + callID,
			kind:    kind,
			msgID:   msgID,
			tool:    toolName,
			command: cmd,
			files:   files,
		}
		d.parts[key] = ps
		created = true
	} else {
		if cmd != "" {
			ps.command = cmd
		}
		if len(files) > 0 {
			ps.files = files
		}
	}
	var outDelta string
	if output != "" && strings.HasPrefix(output, ps.output) && len(output) > len(ps.output) {
		outDelta = output[len(ps.output):]
		ps.output = output
	} else if output != "" {
		ps.output = output
	}
	itemID := ps.itemID
	alreadyEnded := ps.ended
	isTerminal := status == "completed" || status == "error"
	if isTerminal {
		ps.ended = true
	}
	finalCmd, finalFiles, finalOut := ps.command, ps.files, ps.output
	d.mu.Unlock()

	if created {
		now := time.Now().UnixMilli()
		it := &OItem{
			ID: itemID, ThreadID: d.id, RunID: runID,
			Kind: kind, Status: "started",
			Command: finalCmd, Files: finalFiles,
			StartedAt: now,
		}
		_ = d.m.store.write(func(t *orchTx) error {
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.started", map[string]any{"item": it})
			return nil
		})
	} else if !isTerminal && !alreadyEnded {
		if outDelta != "" {
			d.m.store.AppendDelta(d.id, itemID, "output", outDelta)
		}
		_ = d.m.store.write(func(t *orchTx) error {
			it, err := t.item(itemID)
			if err != nil {
				return nil
			}
			it.Command = finalCmd
			if len(finalFiles) > 0 {
				it.Files = finalFiles
			}
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.updated", map[string]any{"item": it})
			return nil
		})
	}

	if isTerminal && !alreadyEnded {
		d.m.store.flushDeltas(itemID)
		itemStatus := "completed"
		if status == "error" {
			itemStatus = "failed"
		}
		textOut := firstOf(finalOut, errStr)
		_ = d.m.store.write(func(t *orchTx) error {
			it, err := t.item(itemID)
			if err != nil {
				return nil
			}
			it.Status = itemStatus
			it.Command = finalCmd
			if len(finalFiles) > 0 {
				it.Files = finalFiles
			}
			if textOut != "" {
				it.Output = textOut
			}
			if exitCode != nil {
				it.ExitCode = exitCode
			}
			it.EndedAt = t.now
			if err := t.putItem(it); err != nil {
				return err
			}
			t.emit(d.id, "item.completed", map[string]any{"item": it})
			return nil
		})
	}
}

func (d *opencodeHTTPDriver) handlePatchPart(runID, partID, msgID string, part map[string]any) {
	rawFiles := ocPropStrSlice(part, "files")
	if len(rawFiles) == 0 {
		return
	}
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	key := "patch:" + partID
	if d.parts[key] != nil {
		d.mu.Unlock()
		return
	}
	d.sawOutput = true
	files := make([]OFile, 0, len(rawFiles))
	for _, f := range rawFiles {
		files = append(files, OFile{Path: f, Kind: "modify"})
	}
	d.parts[key] = &ocPartState{
		itemID: runID + ".patch." + partID,
		kind:   "fileChange",
		msgID:  msgID,
		files:  files,
		ended:  true,
	}
	d.mu.Unlock()
	now := time.Now().UnixMilli()
	it := &OItem{
		ID: runID + ".patch." + partID, ThreadID: d.id, RunID: runID,
		Kind: "fileChange", Status: "completed",
		Files: files, StartedAt: now, EndedAt: now,
	}
	_ = d.m.store.write(func(t *orchTx) error { return d.emitItem(t, it) })
}

func (d *opencodeHTTPDriver) handleSessionDiff(runID string, props map[string]any) {
	rawDiff, ok := props["diff"]
	if !ok || rawDiff == nil {
		return
	}
	b, err := json.Marshal(rawDiff)
	if err != nil {
		return
	}
	var diffs []opencodeFileDiff
	if json.Unmarshal(b, &diffs) != nil || len(diffs) == 0 {
		return
	}
	files := make([]OFile, 0, len(diffs))
	for _, df := range diffs {
		kind := "modify"
		if df.Before == "" && df.After != "" {
			kind = "add"
		} else if df.Before != "" && df.After == "" {
			kind = "delete"
		}
		files = append(files, OFile{Path: df.File, Kind: kind, Add: df.Additions, Del: df.Deletions})
	}
	prefix := firstOf(runID, "diff")
	now := time.Now().UnixMilli()
	it := &OItem{
		ID: prefix + ".diff", ThreadID: d.id, RunID: runID,
		Kind: "fileChange", Status: "completed",
		Files: files, StartedAt: now, EndedAt: now,
	}
	_ = d.m.store.write(func(t *orchTx) error { return d.emitItem(t, it) })
}

func ocPermissionToProps(p opencodeHTTPPermission) map[string]any {
	patterns := p.Patterns
	if len(patterns) == 0 && p.Pattern != "" {
		patterns = []string{p.Pattern}
	}
	props := map[string]any{
		"id":         p.ID,
		"sessionID":  p.SessionID,
		"permission": p.Permission,
		"title":      p.Title,
		"patterns":   patterns,
		"always":     p.Always,
	}
	if p.Metadata != nil {
		props["metadata"] = p.Metadata
	}
	if p.Tool != nil {
		props["tool"] = p.Tool
	}
	return props
}

func opencodeIsTransientErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var statusErr *opencodeHTTPStatusError
	if errors.As(err, &statusErr) {
		return statusErr.Status >= 500 ||
			statusErr.Status == http.StatusRequestTimeout ||
			statusErr.Status == http.StatusTooManyRequests
	}
	return true
}

func opencodeRetryReply(ctx context.Context, fn func(context.Context) error) error {
	var err error
	attempts := len(opencodeReplyBackoffs) + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = fn(reqCtx)
		cancel()
		if err == nil || ctx.Err() != nil || !opencodeIsTransientErr(err) {
			return err
		}
		if attempt < len(opencodeReplyBackoffs) {
			timer := time.NewTimer(opencodeReplyBackoffs[attempt])
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return err
}

func (d *opencodeHTTPDriver) emitErrorItem(runID, msg string) {
	now := time.Now().UnixMilli()
	it := &OItem{
		ID:        orchID(firstOf(runID, "oc") + ".err"),
		ThreadID:  d.id,
		RunID:     runID,
		Kind:      "error",
		Status:    "failed",
		Text:      msg,
		StartedAt: now,
		EndedAt:   now,
	}
	_ = d.m.store.write(func(t *orchTx) error { return d.emitItem(t, it) })
}

func (d *opencodeHTTPDriver) permissionStillPending(ctx context.Context, cl *opencodeHTTPClient, reqID string) (stillPending bool, known bool) {
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	perms, err := cl.ListPermissions(listCtx)
	if err != nil {
		return false, false
	}
	for _, p := range perms {
		if p.ID == reqID {
			return true, true
		}
	}
	return false, true
}

func (d *opencodeHTTPDriver) questionStillPending(ctx context.Context, cl *opencodeHTTPClient, reqID string) (stillPending bool, known bool) {
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	quests, err := cl.ListQuestions(listCtx)
	if err != nil {
		return false, false
	}
	for _, q := range quests {
		if q.ID == reqID {
			return true, true
		}
	}
	return false, true
}

func (d *opencodeHTTPDriver) startPendingReconcile(
	attemptCtx context.Context,
	onResolved func(),
	check func(context.Context) (stillPending bool, known bool),
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		backoff := opencodeReconcileMinBackoff
		if backoff <= 0 {
			backoff = 10 * time.Millisecond
		}
		maxBackoff := opencodeReconcileMaxBackoff
		if maxBackoff < backoff {
			maxBackoff = backoff
		}
		for {
			timer := time.NewTimer(backoff)
			select {
			case <-attemptCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			stillPending, known := check(attemptCtx)
			if attemptCtx.Err() != nil {
				return
			}
			if known {
				if !stillPending {
					onResolved()
				}
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()
	return done
}

func (d *opencodeHTTPDriver) handlePermissionAsked(runID, sessionID string, props map[string]any) {
	reqID := ocPropStr(props, "id", "requestID", "permissionID")
	if reqID == "" {
		return
	}
	d.mu.Lock()
	if _, dup := d.pendingPerms[reqID]; dup {
		d.mu.Unlock()
		return
	}
	permCtx, cancel := context.WithCancel(context.Background())
	wait := &ocPendingWait{cancel: cancel}
	d.pendingPerms[reqID] = wait
	cl := d.client
	if sessionID == "" {
		sessionID = d.sessionID
	}
	d.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			d.mu.Lock()
			if d.pendingPerms[reqID] == wait {
				delete(d.pendingPerms, reqID)
			}
			d.mu.Unlock()
		}()
		th, err := d.m.store.Thread(d.id)
		if err != nil || cl == nil {
			return
		}
		permName := firstOf(ocPropStr(props, "permission", "type"), "tool")
		patterns := ocPropStrSlice(props, "patterns")
		always := ocPropStrSlice(props, "always")
		meta, _ := props["metadata"].(map[string]any)
		baseInput := map[string]any{}
		for k, v := range meta {
			baseInput[k] = v
		}
		if len(patterns) > 0 {
			baseInput["patterns"] = patterns
			if _, hasCmd := baseInput["command"]; !hasCmd && ocToolKind(permName) == "command" {
				baseInput["command"] = patterns[0]
			}
			if _, hasPath := baseInput["path"]; !hasPath && ocToolKind(permName) == "fileChange" {
				baseInput["path"] = patterns[0]
			}
		}
		summary := firstOf(
			ocPropStr(props, "title"),
			ocPropStr(baseInput, "command", "path"),
			strings.Join(patterns, ", "),
			permName,
		)
		risk, reason := shownRisk("permission", permName, summary)
		alwaysOK := risk != "high" || len(always) > 0
		opts := []acpPermOption{
			{OptionID: "once", Name: "Allow once", Kind: "allow_once"},
		}
		if alwaysOK {
			opts = append(opts, acpPermOption{OptionID: "always", Name: "Always allow", Kind: "allow_always"})
		}
		opts = append(opts, acpPermOption{OptionID: "reject", Name: "Reject", Kind: "reject_once"})

		var toolCallID string
		if toolRef, ok := props["tool"].(map[string]any); ok {
			toolCallID = ocPropStr(toolRef, "callID")
		}
		itemID := ""
		if runID != "" && toolCallID != "" {
			itemID = runID + ".tool." + toolCallID
		}
		reqKind := "permissions"
		switch ocToolKind(permName) {
		case "command":
			reqKind = "command"
		case "fileChange":
			reqKind = "fileChange"
		}

		reopened := false
		needReconcile := false
		for {
			input := make(map[string]any, len(baseInput))
			for k, v := range baseInput {
				input[k] = v
			}
			a := &Approval{
				ID:          newApprovalID(),
				Agent:       "opencode",
				SessionID:   "opencode:" + sessionID,
				Cwd:         th.Cwd,
				Kind:        "permission",
				ToolName:    permName,
				Input:       input,
				Summary:     clipString(summary, 300),
				Risk:        risk,
				RiskReason:  reason,
				CreatedAt:   time.Now().UnixMilli(),
				State:       "pending",
				AlwaysOK:    alwaysOK,
				Options:     opts,
				ToolUseID:   toolCallID,
				noAutoAllow: reopened,
			}

			attemptCtx, cancelAttempt := context.WithCancel(permCtx)
			var recDone <-chan struct{}
			if needReconcile {
				recDone = d.startPendingReconcile(attemptCtx, cancel, func(ctx context.Context) (bool, bool) {
					return d.permissionStillPending(ctx, cl, reqID)
				})
			}
			dec, outcome := d.awaitApproval(attemptCtx, a, runID, itemID, reqKind, d.live)
			cancelAttempt()
			if recDone != nil {
				<-recDone
			}
			if outcome == "canceled" || permCtx.Err() != nil {
				return
			}
			reply := "reject"
			switch {
			case dec.OptionID == "always" || (dec.Behavior == "allow" && dec.Always):
				reply = "always"
			case dec.OptionID == "once" || dec.Behavior == "allow":
				reply = "once"
			}
			replyErr := opencodeRetryReply(permCtx, func(ctx context.Context) error {
				return cl.ReplyPermission(ctx, sessionID, reqID, reply, dec.Message)
			})
			if replyErr == nil || permCtx.Err() != nil {
				return
			}
			errMsg := fmt.Sprintf("opencode permission %s reply failed: %v", reqID, replyErr)
			log.Printf("orch: opencode %s: %s", d.id, errMsg)
			d.emitErrorItem(runID, errMsg)
			stillPending, known := d.permissionStillPending(permCtx, cl, reqID)
			if permCtx.Err() != nil {
				return
			}
			if known && !stillPending {
				return
			}
			if known && reopened && outcome != "decided" {
				return
			}
			if d.m.approvals == nil {
				return
			}
			reopened = true
			needReconcile = !known
		}
	}()
}

func (d *opencodeHTTPDriver) cancelPendingPerm(reqID string) {
	if reqID == "" {
		return
	}
	d.mu.Lock()
	wait := d.pendingPerms[reqID]
	delete(d.pendingPerms, reqID)
	d.mu.Unlock()
	if wait != nil {
		wait.cancel()
	}
}

func (d *opencodeHTTPDriver) handleQuestionAsked(runID, sessionID string, props map[string]any) {
	d.openQuestionApproval(runID, sessionID, decodeOpencodeQuestionEvent(props, sessionID))
}

func (d *opencodeHTTPDriver) openQuestionApproval(runID, sessionID string, q opencodeHTTPQuestion) {
	if q.ID == "" {
		return
	}
	if q.ToolCallID == "" && q.Tool != nil {
		q.ToolCallID = q.Tool.CallID
	}
	if q.ToolMessageID == "" && q.Tool != nil {
		q.ToolMessageID = q.Tool.MessageID
	}
	d.mu.Lock()
	if _, dup := d.pendingQuests[q.ID]; dup {
		d.mu.Unlock()
		return
	}
	qCtx, cancel := context.WithCancel(context.Background())
	wait := &ocPendingWait{cancel: cancel}
	d.pendingQuests[q.ID] = wait
	cl := d.client
	if sessionID == "" {
		sessionID = firstOf(q.SessionID, d.sessionID)
	}
	d.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			d.mu.Lock()
			if d.pendingQuests[q.ID] == wait {
				delete(d.pendingQuests, q.ID)
			}
			d.mu.Unlock()
		}()
		th, err := d.m.store.Thread(d.id)
		if err != nil || cl == nil {
			return
		}
		rawQs := make([]any, 0, len(q.Questions))
		for i, qi := range q.Questions {
			m := map[string]any{
				"id":          fmt.Sprintf("q%d", i),
				"question":    qi.Question,
				"header":      qi.Header,
				"multiSelect": qi.Multiple,
			}
			if qi.Custom != nil {
				m["isOther"] = *qi.Custom
			}
			if len(qi.Options) > 0 {
				opts := make([]any, 0, len(qi.Options))
				for _, opt := range qi.Options {
					opts = append(opts, map[string]any{"label": opt.Label, "description": opt.Description})
				}
				m["options"] = opts
			}
			rawQs = append(rawQs, m)
		}
		summary := "OpenCode question"
		if len(q.Questions) > 0 && q.Questions[0].Question != "" {
			summary = q.Questions[0].Question
		}

		reopened := false
		needReconcile := false
		for {
			a := &Approval{
				ID:          newApprovalID(),
				Agent:       "opencode",
				SessionID:   "opencode:" + sessionID,
				Cwd:         th.Cwd,
				Kind:        "question",
				ToolName:    "AskUserQuestion",
				Input:       map[string]any{"questions": rawQs},
				Summary:     clipString(summary, 300),
				Risk:        "low",
				Questions:   normalizeQuestions(rawQs),
				CreatedAt:   time.Now().UnixMilli(),
				State:       "pending",
				ToolUseID:   q.ToolCallID,
				noAutoAllow: reopened,
			}

			attemptCtx, cancelAttempt := context.WithCancel(qCtx)
			var recDone <-chan struct{}
			if needReconcile {
				recDone = d.startPendingReconcile(attemptCtx, cancel, func(ctx context.Context) (bool, bool) {
					return d.questionStillPending(ctx, cl, q.ID)
				})
			}
			dec, outcome := d.awaitApproval(attemptCtx, a, runID, "", "question", d.live)
			cancelAttempt()
			if recDone != nil {
				<-recDone
			}
			if outcome == "canceled" || qCtx.Err() != nil {
				return
			}
			var replyErr error
			action := "reject"
			if dec.Behavior == "allow" {
				action = "reply"
				answers := opencodeBuildQuestionAnswers(q.Questions, dec.Answers)
				replyErr = opencodeRetryReply(qCtx, func(ctx context.Context) error {
					return cl.ReplyQuestion(ctx, q.ID, answers)
				})
			} else {
				replyErr = opencodeRetryReply(qCtx, func(ctx context.Context) error {
					return cl.RejectQuestion(ctx, q.ID)
				})
			}
			if replyErr == nil || qCtx.Err() != nil {
				return
			}
			errMsg := fmt.Sprintf("opencode question %s %s failed: %v", q.ID, action, replyErr)
			log.Printf("orch: opencode %s: %s", d.id, errMsg)
			d.emitErrorItem(runID, errMsg)
			stillPending, known := d.questionStillPending(qCtx, cl, q.ID)
			if qCtx.Err() != nil {
				return
			}
			if known && !stillPending {
				return
			}
			if known && reopened && outcome != "decided" {
				return
			}
			if d.m.approvals == nil {
				return
			}
			reopened = true
			needReconcile = !known
		}
	}()
}

func (d *opencodeHTTPDriver) cancelPendingQuestion(reqID string) {
	if reqID == "" {
		return
	}
	d.mu.Lock()
	wait := d.pendingQuests[reqID]
	delete(d.pendingQuests, reqID)
	d.mu.Unlock()
	if wait != nil {
		wait.cancel()
	}
}

func opencodeBuildQuestionAnswers(qs []opencodeQuestionInfo, answers map[string]string) [][]string {
	out := make([][]string, len(qs))
	for i, q := range qs {
		val := firstOf(
			answers[q.Question],
			answers[q.Header],
			answers[fmt.Sprintf("q%d", i)],
			answers[strconv.Itoa(i)],
		)
		val = strings.TrimSpace(val)
		if val == "" {
			out[i] = []string{}
			continue
		}
		if q.Multiple {
			exact := false
			for _, opt := range q.Options {
				if opt.Label == val {
					exact = true
					break
				}
			}
			if !exact && (strings.Contains(val, ",") || strings.Contains(val, "\n")) {
				parts := strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == '\n' })
				var list []string
				for _, p := range parts {
					if s := strings.TrimSpace(p); s != "" {
						list = append(list, s)
					}
				}
				if len(list) > 0 {
					out[i] = list
					continue
				}
			}
		}
		out[i] = []string{val}
	}
	return out
}

func (d *opencodeHTTPDriver) completeTurnFromSSE(runID string) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	if d.steering > 0 && !d.aborted {
		d.deferredIdle = true
		d.deferredIdleID = runID
		d.deferredIdleEpoch = d.steerEpoch
		d.mu.Unlock()
		return
	}
	aborted := d.aborted
	errText := d.errText
	d.mu.Unlock()

	status := "completed"
	if aborted {
		status = "interrupted"
	} else if errText != "" {
		status = "failed"
	}
	d.finishRun(runID, status, errText)
}

func (d *opencodeHTTPDriver) finishRun(runID, status, errText string) {
	d.mu.Lock()
	if d.runID != runID {
		d.mu.Unlock()
		return
	}
	if status == "completed" && d.steering > 0 && !d.aborted {
		d.deferredIdle = true
		d.deferredIdleID = runID
		d.deferredIdleEpoch = d.steerEpoch
		d.mu.Unlock()
		return
	}
	d.runID = ""
	d.promptSent = false
	d.deferredIdle = false
	d.deferredIdleID = ""
	d.deferredIdleEpoch = 0
	runCancel := d.runCancel
	d.runCancel = nil
	d.runCtx = nil
	if d.abortTimer != nil {
		d.abortTimer.Stop()
		d.abortTimer = nil
	}
	var openParts []*ocPartState
	for _, ps := range d.parts {
		if ps != nil && ps.msgID != "" {
			d.priorMsgs[ps.msgID] = struct{}{}
		}
		if !ps.ended {
			ps.ended = true
			openParts = append(openParts, ps)
		}
	}
	var usage *OUsage
	var sum OUsage
	for id, ms := range d.messages {
		d.priorMsgs[id] = struct{}{}
		if ms.role != "" && ms.role != "assistant" {
			continue
		}
		sum.InTokens += ms.inTokens
		sum.OutTokens += ms.outTokens
		sum.CachedIn += ms.cachedIn
		sum.CostUSD += ms.costUSD
	}
	if sum.InTokens > 0 || sum.OutTokens > 0 || sum.CostUSD > 0 {
		usage = &sum
	}
	d.cancelAllWaitsLocked()
	d.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}

	for _, ps := range openParts {
		if ps.kind == "agent" || ps.kind == "reasoning" {
			d.completeTextPart(ps.itemID, ps.text)
		} else {
			d.m.store.flushDeltas(ps.itemID)
			itemStatus := "completed"
			if status == "failed" {
				itemStatus = "failed"
			} else if status == "interrupted" {
				itemStatus = "interrupted"
			}
			_ = d.m.store.write(func(t *orchTx) error {
				it, err := t.item(ps.itemID)
				if err != nil {
					return nil
				}
				it.Status = itemStatus
				it.EndedAt = t.now
				if err := t.putItem(it); err != nil {
					return err
				}
				t.emit(d.id, "item.completed", map[string]any{"item": it})
				return nil
			})
		}
	}
	d.writeRunEnd(runID, status, errText, usage)
}

func (d *opencodeHTTPDriver) cancelAllWaitsLocked() {
	for id, wait := range d.pendingPerms {
		wait.cancel()
		delete(d.pendingPerms, id)
	}
	for id, wait := range d.pendingQuests {
		wait.cancel()
		delete(d.pendingQuests, id)
	}
}

func (d *opencodeHTTPDriver) Interrupt() error { return d.interrupt() }

func (d *opencodeHTTPDriver) interrupt() error {
	d.mu.Lock()
	runID := d.runID
	cl := d.client
	sid := d.sessionID
	if runID == "" {
		d.mu.Unlock()
		return nil
	}
	d.aborted = true
	runCancel := d.runCancel
	d.runCancel = nil
	d.cancelAllWaitsLocked()
	if d.abortTimer != nil {
		d.abortTimer.Stop()
	}
	grace := 1500 * time.Millisecond
	if d.m != nil {
		grace = d.m.acpCancelGraceOr()
	}
	d.abortTimer = time.AfterFunc(grace, func() {
		d.finishRun(runID, "interrupted", "")
	})
	d.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}
	if cl != nil && sid != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cl.Abort(ctx, sid); err != nil {
			return err
		}
	}
	return nil
}

func (d *opencodeHTTPDriver) stopInternal(closing bool) (string, *exec.Cmd) {
	d.mu.Lock()
	if closing {
		d.closing = true
	} else {
		d.stopping = true
	}
	runID := d.runID
	d.runID = ""
	d.promptSent = false
	d.deferredIdle = false
	d.deferredIdleID = ""
	d.deferredIdleEpoch = 0
	runCancel := d.runCancel
	d.runCancel = nil
	d.runCtx = nil
	if d.abortTimer != nil {
		d.abortTimer.Stop()
		d.abortTimer = nil
	}
	cl, sid := d.client, d.sessionID
	cmd := d.cmd
	d.cmd = nil
	sseCancel := d.sseCancel
	d.sseCancel = nil
	d.cancelAllWaitsLocked()
	d.mu.Unlock()

	if runCancel != nil {
		runCancel()
	}
	if closing && cl != nil && sid != "" && runID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = cl.Abort(ctx, sid)
		cancel()
	}
	if sseCancel != nil {
		sseCancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return runID, cmd
}

func (d *opencodeHTTPDriver) close() {
	runID, _ := d.stopInternal(true)
	d.writeClosed(runID)
}

func (d *opencodeHTTPDriver) shutdown() {
	_, _ = d.stopInternal(false)
}

func (d *opencodeHTTPDriver) live() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closing && d.runID != ""
}

func (d *opencodeHTTPDriver) procAliveLocked() bool {
	if d.closing || d.stopping {
		return false
	}
	if d.externalURL != "" {
		return d.client != nil
	}
	if d.cmd == nil || d.procDone == nil {
		return false
	}
	select {
	case <-d.procDone:
		return false
	default:
		return true
	}
}

func (d *opencodeHTTPDriver) procAlive() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.procAliveLocked()
}

func (d *opencodeHTTPDriver) SetModel(model string) error {
	model = strings.TrimSpace(model)
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return orchConflict("thread is closed")
	}
	d.model = model
	d.mu.Unlock()
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.Model = model
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *opencodeHTTPDriver) setModel(model string) error { return d.SetModel(model) }

// SetMode sets the active OpenCode agent (e.g. build, plan).
func (d *opencodeHTTPDriver) SetMode(mode string) error {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return orchConflict("thread is closed")
	}
	d.mu.Unlock()

	readOnly := d.isReadOnly()
	norm, err := normalizeOpencodeMode(mode, readOnly)
	if err != nil {
		return err
	}

	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return orchConflict("thread is closed")
	}
	d.readOnly = readOnly
	d.agent = norm
	d.mu.Unlock()
	return d.m.store.write(func(t *orchTx) error {
		th, err := t.thread(d.id)
		if err != nil {
			return err
		}
		th.PermissionMode = norm
		d.putThreadTx(t, th)
		return nil
	})
}

func (d *opencodeHTTPDriver) setMode(mode string) error { return d.SetMode(mode) }

// SetEffort sets the OpenCode reasoning variant (e.g. low, medium, high, max).
func (d *opencodeHTTPDriver) SetEffort(effort string) error {
	effort = strings.ToLower(strings.TrimSpace(effort))
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return orchConflict("thread is closed")
	}
	d.variant = effort
	d.mu.Unlock()
	setStoredThreadEffort(d.id, effort)
	return nil
}

func (d *opencodeHTTPDriver) setEffort(effort string) error { return d.SetEffort(effort) }

func (d *opencodeHTTPDriver) Fork(ctx context.Context, messageID string) (*opencodeHTTPSessionInfo, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.Fork(ctx, sid, messageID)
}

func (d *opencodeHTTPDriver) Diff(ctx context.Context, messageID string) ([]opencodeFileDiff, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.Diff(ctx, sid, messageID)
}

func (d *opencodeHTTPDriver) Revert(ctx context.Context, messageID, partID string) (*opencodeHTTPSessionInfo, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.Revert(ctx, sid, opencodeRevertRequest{MessageID: messageID, PartID: partID})
}

func (d *opencodeHTTPDriver) Unrevert(ctx context.Context) (*opencodeHTTPSessionInfo, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.Unrevert(ctx, sid)
}

func resolveOpencodeSummarizeModel(ctx context.Context, cl *opencodeHTTPClient, sid, driverModel, providerID, modelID string) (string, string, error) {
	wantProvider := strings.TrimSpace(providerID)
	wantModel := strings.TrimSpace(modelID)
	if wantProvider != "" && wantModel != "" {
		return wantProvider, wantModel, nil
	}
	matches := func(p, m string) bool {
		if p == "" || m == "" {
			return false
		}
		if wantProvider != "" && p != wantProvider {
			return false
		}
		if wantModel != "" && m != wantModel {
			return false
		}
		return true
	}
	if ref := parseOpencodeModel(driverModel); ref != nil {
		if matches(ref.ProviderID, ref.ModelID) {
			return ref.ProviderID, ref.ModelID, nil
		}
	}
	// Infer from the latest matching session message before querying provider defaults.
	if msgs, err := cl.ListMessages(ctx, sid); err == nil {
		for i := len(msgs) - 1; i >= 0; i-- {
			info := msgs[i].Info
			p := strings.TrimSpace(info.ProviderID)
			m := strings.TrimSpace(info.ModelID)
			if info.Model != nil {
				if p == "" {
					p = strings.TrimSpace(info.Model.ProviderID)
				}
				if m == "" {
					m = strings.TrimSpace(info.Model.ModelID)
				}
			}
			if matches(p, m) {
				return p, m, nil
			}
		}
	}
	pickDefault := func(defaults map[string]string, providers []opencodeProviderInfo, connected []string) (string, string) {
		connSet := map[string]bool{}
		for _, c := range connected {
			connSet[c] = true
		}
		if wantProvider != "" {
			if m := strings.TrimSpace(defaults[wantProvider]); matches(wantProvider, m) {
				return wantProvider, m
			}
		}
		var keys []string
		for k := range defaults {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, p := range keys {
			if len(connSet) > 0 && !connSet[p] {
				continue
			}
			if m := strings.TrimSpace(defaults[p]); matches(p, m) {
				return p, m
			}
		}
		for _, p := range keys {
			if m := strings.TrimSpace(defaults[p]); matches(p, m) {
				return p, m
			}
		}
		for _, requireConn := range []bool{true, false} {
			if requireConn && len(connSet) == 0 {
				continue
			}
			for _, prov := range providers {
				if wantProvider != "" && prov.ID != wantProvider {
					continue
				}
				if requireConn && !connSet[prov.ID] {
					continue
				}
				if wantModel != "" {
					if _, ok := prov.Models[wantModel]; ok && matches(prov.ID, wantModel) {
						return prov.ID, wantModel
					}
					continue
				}
				var mids []string
				for mid := range prov.Models {
					mids = append(mids, mid)
				}
				sort.Strings(mids)
				if len(mids) > 0 && matches(prov.ID, mids[0]) {
					return prov.ID, mids[0]
				}
			}
		}
		return "", ""
	}
	if cfg, err := cl.ConfigProviders(ctx); err == nil && cfg != nil {
		if p, m := pickDefault(cfg.Default, cfg.Providers, nil); matches(p, m) {
			return p, m, nil
		}
	}
	if plist, err := cl.ListProviders(ctx); err == nil && plist != nil {
		if p, m := pickDefault(plist.Default, plist.All, plist.Connected); matches(p, m) {
			return p, m, nil
		}
	}
	return "", "", orchBadRequest("opencode summarize requires providerID and modelID; none resolved from session or providers")
}

func (d *opencodeHTTPDriver) Summarize(ctx context.Context, providerID, modelID string, auto bool) error {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	driverModel := d.model
	d.mu.Unlock()
	pID, mID, err := resolveOpencodeSummarizeModel(ctx, cl, sid, driverModel, providerID, modelID)
	if err != nil {
		return err
	}
	return cl.Summarize(ctx, sid, opencodeSummarizeRequest{ProviderID: pID, ModelID: mID, Auto: auto})
}

func (d *opencodeHTTPDriver) Shell(ctx context.Context, command string) (json.RawMessage, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	agent := d.effectiveAgent()
	d.mu.Lock()
	model := parseOpencodeModel(d.model)
	d.mu.Unlock()
	return cl.Shell(ctx, sid, opencodeShellRequest{Agent: agent, Command: command, Model: model})
}

func (d *opencodeHTTPDriver) Todo(ctx context.Context) ([]opencodeTodoItem, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	todos, err := cl.Todo(ctx, sid)
	if err == nil {
		d.mu.Lock()
		d.todos = append([]opencodeTodoItem(nil), todos...)
		d.mu.Unlock()
	}
	return todos, err
}

func (d *opencodeHTTPDriver) SessionChildren(ctx context.Context) ([]opencodeHTTPSessionInfo, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.SessionChildren(ctx, sid)
}

func (d *opencodeHTTPDriver) SendCommand(ctx context.Context, command, arguments string) (json.RawMessage, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	agent := d.effectiveAgent()
	d.mu.Lock()
	model, variant := d.model, d.variant
	d.mu.Unlock()
	return cl.SendCommand(ctx, sid, opencodeCommandRequest{
		Command:   command,
		Arguments: arguments,
		Agent:     agent,
		Model:     model,
		Variant:   variant,
	})
}

func (d *opencodeHTTPDriver) DeleteSession(ctx context.Context) error {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return err
	}
	return cl.DeleteSession(ctx, sid)
}

func (d *opencodeHTTPDriver) UpdateSession(ctx context.Context, title string) (*opencodeHTTPSessionInfo, error) {
	cl, sid, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.UpdateSession(ctx, sid, title)
}

func (d *opencodeHTTPDriver) GlobalHealth(ctx context.Context) (json.RawMessage, error) {
	cl, _, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.GlobalHealth(ctx)
}

func (d *opencodeHTTPDriver) TUIPublish(ctx context.Context, eventType string, properties map[string]any) error {
	cl, _, err := d.ensureServer(ctx)
	if err != nil {
		return err
	}
	return cl.TUIPublish(ctx, eventType, properties)
}

func (d *opencodeHTTPDriver) VCS(ctx context.Context) (json.RawMessage, error) {
	cl, _, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.VCS(ctx)
}

func (d *opencodeHTTPDriver) FileStatus(ctx context.Context) (json.RawMessage, error) {
	cl, _, err := d.ensureServer(ctx)
	if err != nil {
		return nil, err
	}
	return cl.FileStatus(ctx)
}
