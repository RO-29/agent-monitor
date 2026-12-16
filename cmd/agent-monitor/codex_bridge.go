package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	codexBridgeBundledRealBin    = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex"
	codexBridgeIDPrefix          = "am-bridge-"
	codexBridgeDefaultRPCTimeout = 30 * time.Second
	codexBridgeMaxTrackedEntries = 512
	codexBridgeSubBufSize        = 64
	codexBridgeReaderBufSize     = 256 * 1024
)

var codexBridgeInstanceSeq atomic.Int64

// CodexBridgeMetadata is written beside each live bridge socket for discovery.
type CodexBridgeMetadata struct {
	PID        int      `json:"pid"`
	SocketPath string   `json:"socketPath"`
	StartedAt  int64    `json:"startedAt"`
	RealBin    string   `json:"realBin"`
	Args       []string `json:"args,omitempty"`
	MetaPath   string   `json:"-"`
}

// CodexBridgePendingApproval tracks a server-initiated approval request waiting on Desktop or agent-monitor.
type CodexBridgePendingApproval struct {
	Key       string          `json:"key"`
	RequestID json.RawMessage `json:"requestId"`
	Method    string          `json:"method"`
	ThreadID  string          `json:"threadId,omitempty"`
	TurnID    string          `json:"turnId,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	CreatedAt int64           `json:"createdAt"`
}

// CodexBridgeStatus summarizes live state observed by a running codex-bridge instance.
type CodexBridgeStatus struct {
	PID              int                          `json:"pid"`
	ChildPID         int                          `json:"childPid,omitempty"`
	SocketPath       string                       `json:"socketPath"`
	RealBin          string                       `json:"realBin"`
	StartedAt        int64                        `json:"startedAt"`
	ThreadID         string                       `json:"threadId,omitempty"`
	ActiveTurnID     string                       `json:"activeTurnId,omitempty"`
	PendingApprovals []CodexBridgePendingApproval `json:"pendingApprovals"`
}

// CodexBridgeRPCError mirrors a JSON-RPC error object returned by codex app-server.
type CodexBridgeRPCError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *CodexBridgeRPCError) Error() string {
	return fmt.Sprintf("codex bridge rpc error (%d): %s", e.Code, e.Message)
}

// CodexBridgeControlRequest is one NDJSON command sent to the bridge Unix control socket.
type CodexBridgeControlRequest struct {
	Action    string          `json:"action"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	RequestID json.RawMessage `json:"requestId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Decision  string          `json:"decision,omitempty"`
	Allow     *bool           `json:"allow,omitempty"`
	TimeoutMs int             `json:"timeoutMs,omitempty"`
}

// CodexBridgeControlResponse is the NDJSON reply returned by the bridge Unix control socket.
type CodexBridgeControlResponse struct {
	OK       bool                 `json:"ok"`
	Error    string               `json:"error,omitempty"`
	Status   *CodexBridgeStatus   `json:"status,omitempty"`
	Result   json.RawMessage      `json:"result,omitempty"`
	RPCError *CodexBridgeRPCError `json:"rpcError,omitempty"`
}

// CodexBridgeEvent is streamed to `subscribe` clients on observed notifications and approvals.
type CodexBridgeEvent struct {
	Type      string          `json:"type"`
	Method    string          `json:"method,omitempty"`
	RequestID json.RawMessage `json:"requestId,omitempty"`
	ThreadID  string          `json:"threadId,omitempty"`
	TurnID    string          `json:"turnId,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Timestamp int64           `json:"timestamp"`
}

type codexBridgeEnvelope struct {
	ID     json.RawMessage      `json:"id,omitempty"`
	Method string               `json:"method,omitempty"`
	Params json.RawMessage      `json:"params,omitempty"`
	Result json.RawMessage      `json:"result,omitempty"`
	Error  *CodexBridgeRPCError `json:"error,omitempty"`
}

type codexBridgeRPCResult struct {
	result json.RawMessage
	rpcErr *CodexBridgeRPCError
	err    error
}

type codexBridgeWriteReq struct {
	line  []byte
	close bool
	errCh chan error
}

type codexBridgeParentReq struct {
	method string
	seq    int64
}

type codexBridgeRuntime struct {
	pid        int
	childPID   int
	nonce      string
	realBin    string
	args       []string
	startedAt  int64
	socketPath string
	metaPath   string

	childStdin          io.WriteCloser
	childStdinCloseOnce sync.Once
	childWriteCh        chan codexBridgeWriteReq
	childWriteDone      chan struct{}
	parentStdoutMu      sync.Mutex
	parentStdout        io.Writer

	nextRPCSeq atomic.Int64

	mu                 sync.Mutex
	threadID           string
	activeTurnID       string
	pendingRPC         map[string]chan codexBridgeRPCResult
	injectedIDs        map[string]int64
	injectedSeq        int64
	parentReqMethod    map[string]codexBridgeParentReq
	parentReqSeq       int64
	pendingApprovals   map[string]*CodexBridgePendingApproval
	resolvingApprovals map[string]bool
	resolvedByBridge   map[string]int64
	subscribers        map[int64]chan CodexBridgeEvent
	ctrlConns          map[net.Conn]struct{}
	nextSubID          int64
	closed             bool
	done               chan struct{}
}

func codexBridgeDir() string {
	if v := strings.TrimSpace(os.Getenv("AM_CODEX_BRIDGE_DIR")); v != "" {
		return v
	}
	return filepath.Join(stateDir(), "codex-bridge")
}

func codexBridgeResolveRealBin() (string, error) {
	if ov := strings.TrimSpace(os.Getenv("AM_CODEX_REAL_BIN")); ov != "" {
		if !isExecutableFile(ov) {
			return "", fmt.Errorf("AM_CODEX_REAL_BIN is not executable: %s", ov)
		}
		return ov, nil
	}
	candidates := []string{codexBridgeBundledRealBin}
	if bundle := codexDesktopBundlePath(); bundle != "" {
		candidates = append(candidates, filepath.Join(bundle, "Contents", "Resources", "codex-cli", "CodexCLI.app", "Contents", "MacOS", "codex"))
	}
	selfPath, _ := os.Executable()
	var selfInfo os.FileInfo
	if selfPath != "" {
		selfInfo, _ = os.Stat(selfPath)
	}
	for _, cand := range candidates {
		if !isExecutableFile(cand) {
			continue
		}
		if selfInfo != nil {
			if ci, err := os.Stat(cand); err == nil && os.SameFile(selfInfo, ci) {
				continue
			}
		}
		return cand, nil
	}
	return "", errors.New("real codex binary not found; set AM_CODEX_REAL_BIN")
}

// codexBridgeCleanEnv strips CODEX_CLI_PATH from env so spawning the real codex binary never recurses.
func codexBridgeCleanEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "CODEX_CLI_PATH=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// RunCodexBridgeCLI transparently multiplexes stdio NDJSON JSON-RPC between ChatGPT.app and codex.
func RunCodexBridgeCLI(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	realBin, err := codexBridgeResolveRealBin()
	if err != nil {
		return err
	}

	dir := codexBridgeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create codex bridge dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)

	pid := os.Getpid()
	sockPath, metaPath, ln, err := codexBridgeOpenSocket(dir, pid)
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(metaPath)
	}()

	startedAt := time.Now().UnixMilli()
	meta := CodexBridgeMetadata{
		PID:        pid,
		SocketPath: sockPath,
		StartedAt:  startedAt,
		RealBin:    realBin,
		Args:       append([]string(nil), args...),
	}
	if err := codexBridgeWriteMetadata(metaPath, meta); err != nil {
		return err
	}

	cmd := exec.Command(realBin, args...)
	cmd.Env = codexBridgeCleanEnv(os.Environ())
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second

	childStdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("child stdin pipe: %w", err)
	}
	childStdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = childStdin.Close()
		return fmt.Errorf("child stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = childStdin.Close()
		return fmt.Errorf("start real codex binary: %w", err)
	}

	var nonceBuf [4]byte
	_, _ = rand.Read(nonceBuf[:])
	rt := &codexBridgeRuntime{
		pid:                pid,
		childPID:           cmd.Process.Pid,
		nonce:              hex.EncodeToString(nonceBuf[:]),
		realBin:            realBin,
		args:               append([]string(nil), args...),
		startedAt:          startedAt,
		socketPath:         sockPath,
		metaPath:           metaPath,
		childStdin:         childStdin,
		childWriteCh:       make(chan codexBridgeWriteReq, 256),
		childWriteDone:     make(chan struct{}),
		parentStdout:       stdout,
		pendingRPC:         map[string]chan codexBridgeRPCResult{},
		injectedIDs:        map[string]int64{},
		parentReqMethod:    map[string]codexBridgeParentReq{},
		pendingApprovals:   map[string]*CodexBridgePendingApproval{},
		resolvingApprovals: map[string]bool{},
		resolvedByBridge:   map[string]int64{},
		subscribers:        map[int64]chan CodexBridgeEvent{},
		ctrlConns:          map[net.Conn]struct{}{},
		done:               make(chan struct{}),
	}

	var ctrlWG sync.WaitGroup
	ctrlWG.Add(1)
	go func() {
		defer ctrlWG.Done()
		rt.serveControl(ln, &ctrlWG)
	}()

	go rt.pumpChildStdin()
	go rt.pumpParentStdin(ctx, stdin)

	childExited := make(chan struct{})
	var waitErr error
	go func() {
		rt.pumpChildStdout(childStdout)
		waitErr = cmd.Wait()
		close(childExited)
	}()

	var retErr error
	select {
	case <-childExited:
		retErr = waitErr
	case <-ctx.Done():
		rt.closeChildStdin()
		codexBridgeKillChild(cmd, childExited, 500*time.Millisecond, 1500*time.Millisecond)
		<-childExited
		retErr = ctx.Err()
	}

	rt.shutdown()
	_ = ln.Close()
	ctrlWG.Wait()
	return retErr
}

func codexBridgeKillChild(cmd *exec.Cmd, done <-chan struct{}, grace, term time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	select {
	case <-done:
		return
	case <-time.After(grace):
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(term):
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

func codexBridgeOpenSocket(dir string, pid int) (sockPath, metaPath string, ln net.Listener, err error) {
	baseSock := filepath.Join(dir, strconv.Itoa(pid)+".sock")
	baseMeta := filepath.Join(dir, strconv.Itoa(pid)+".json")
	if _, statErr := os.Lstat(baseSock); statErr == nil {
		if c, dialErr := net.DialTimeout("unix", baseSock, 100*time.Millisecond); dialErr == nil {
			_ = c.Close()
			seq := codexBridgeInstanceSeq.Add(1)
			baseSock = filepath.Join(dir, fmt.Sprintf("%d-%d.sock", pid, seq))
			baseMeta = filepath.Join(dir, fmt.Sprintf("%d-%d.json", pid, seq))
		} else {
			_ = os.Remove(baseSock)
			_ = os.Remove(baseMeta)
		}
	}
	ln, err = net.Listen("unix", baseSock)
	if err != nil {
		return "", "", nil, fmt.Errorf("listen codex bridge socket: %w", err)
	}
	if err := os.Chmod(baseSock, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(baseSock)
		return "", "", nil, fmt.Errorf("chmod codex bridge socket: %w", err)
	}
	return baseSock, baseMeta, ln, nil
}

func codexBridgeWriteMetadata(path string, meta CodexBridgeMetadata) error {
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (rt *codexBridgeRuntime) shutdown() {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
	rt.closed = true
	for id, ch := range rt.pendingRPC {
		delete(rt.pendingRPC, id)
		select {
		case ch <- codexBridgeRPCResult{err: errors.New("codex bridge exited")}:
		default:
		}
	}
	for id, sub := range rt.subscribers {
		delete(rt.subscribers, id)
		close(sub)
	}
	conns := make([]net.Conn, 0, len(rt.ctrlConns))
	for c := range rt.ctrlConns {
		conns = append(conns, c)
		delete(rt.ctrlConns, c)
	}
	close(rt.done)
	rt.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	rt.closeChildStdin()
}

func (rt *codexBridgeRuntime) closeChildStdin() {
	rt.childStdinCloseOnce.Do(func() {
		if rt.childStdin != nil {
			_ = rt.childStdin.Close()
		}
	})
}

func (rt *codexBridgeRuntime) pumpChildStdin() {
	defer close(rt.childWriteDone)
	for {
		select {
		case req := <-rt.childWriteCh:
			if req.close {
				rt.closeChildStdin()
				if req.errCh != nil {
					req.errCh <- nil
				}
				return
			}
			_, err := rt.childStdin.Write(req.line)
			if req.errCh != nil {
				req.errCh <- err
			}
			if err != nil {
				return
			}
		case <-rt.done:
			return
		}
	}
}

func (rt *codexBridgeRuntime) writeChildLine(ctx context.Context, line []byte) error {
	if len(line) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if line[len(line)-1] != '\n' {
		buf := make([]byte, len(line)+1)
		copy(buf, line)
		buf[len(line)] = '\n'
		line = buf
	}
	req := codexBridgeWriteReq{line: line, errCh: make(chan error, 1)}
	select {
	case rt.childWriteCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-rt.done:
		return errors.New("codex bridge exited")
	case <-rt.childWriteDone:
		return errors.New("codex bridge child stdin closed")
	}
	select {
	case err := <-req.errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-rt.done:
		return errors.New("codex bridge exited")
	case <-rt.childWriteDone:
		return errors.New("codex bridge child stdin closed")
	}
}

func (rt *codexBridgeRuntime) writeParentLine(line []byte) error {
	if len(line) == 0 {
		return nil
	}
	if line[len(line)-1] != '\n' {
		buf := make([]byte, len(line)+1)
		copy(buf, line)
		buf[len(line)] = '\n'
		line = buf
	}
	rt.parentStdoutMu.Lock()
	defer rt.parentStdoutMu.Unlock()
	_, err := rt.parentStdout.Write(line)
	return err
}

func (rt *codexBridgeRuntime) pumpParentStdin(ctx context.Context, r io.Reader) {
	br := bufio.NewReaderSize(r, codexBridgeReaderBufSize)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if rt.handleParentLine(line) {
				if werr := rt.writeChildLine(ctx, line); werr != nil {
					return
				}
			}
		}
		if err != nil {
			req := codexBridgeWriteReq{close: true, errCh: make(chan error, 1)}
			select {
			case rt.childWriteCh <- req:
				select {
				case <-req.errCh:
				case <-ctx.Done():
					rt.closeChildStdin()
				case <-rt.done:
					rt.closeChildStdin()
				case <-rt.childWriteDone:
				}
			default:
				rt.closeChildStdin()
			}
			return
		}
	}
}

// handleParentLine inspects a parent->child line and returns false if it should be dropped.
func (rt *codexBridgeRuntime) handleParentLine(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true
	}
	var env codexBridgeEnvelope
	if json.Unmarshal(trimmed, &env) != nil {
		return true
	}
	hasID := codexBridgeHasID(env.ID)

	// Parent replying to a server-initiated approval request.
	if env.Method == "" && hasID {
		key := codexBridgeIDKey(env.ID)
		var drop bool
		var resolved *CodexBridgePendingApproval
		rt.mu.Lock()
		if _, already := rt.resolvedByBridge[key]; already {
			drop = true
		} else if pa, ok := rt.pendingApprovals[key]; ok {
			delete(rt.pendingApprovals, key)
			resolved = pa
		}
		rt.mu.Unlock()
		if resolved != nil {
			rt.broadcast(CodexBridgeEvent{
				Type:      "approval_resolved",
				Method:    resolved.Method,
				RequestID: codexHookCloneRaw(resolved.RequestID),
				ThreadID:  resolved.ThreadID,
				TurnID:    resolved.TurnID,
				Timestamp: time.Now().UnixMilli(),
			})
		}
		return !drop
	}

	// Parent sending a request or notification.
	if env.Method != "" {
		tid, turnID := codexBridgeExtractThreadTurn(env.Params)
		rt.mu.Lock()
		if tid != "" {
			rt.threadID = tid
		}
		if turnID != "" && env.Method != "turn/interrupt" {
			rt.activeTurnID = turnID
		}
		if hasID {
			key := codexBridgeIDKey(env.ID)
			if len(rt.parentReqMethod) >= codexBridgeMaxTrackedEntries {
				var oldKey string
				var oldSeq int64
				for k, v := range rt.parentReqMethod {
					if oldKey == "" || v.seq < oldSeq {
						oldKey, oldSeq = k, v.seq
					}
				}
				if oldKey != "" {
					delete(rt.parentReqMethod, oldKey)
				}
			}
			rt.parentReqSeq++
			rt.parentReqMethod[key] = codexBridgeParentReq{method: env.Method, seq: rt.parentReqSeq}
		}
		rt.mu.Unlock()
	}
	return true
}

func (rt *codexBridgeRuntime) pumpChildStdout(r io.Reader) {
	br := bufio.NewReaderSize(r, codexBridgeReaderBufSize)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if rt.handleChildLine(line) {
				_ = rt.writeParentLine(line)
			}
		}
		if err != nil {
			return
		}
	}
}

// handleChildLine routes injected RPC responses and observes approvals/state; returns false when suppressed from parent.
func (rt *codexBridgeRuntime) handleChildLine(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true
	}
	var env codexBridgeEnvelope
	if json.Unmarshal(trimmed, &env) != nil {
		return true
	}
	hasID := codexBridgeHasID(env.ID)

	// Child response to a request.
	if env.Method == "" && hasID {
		if strID, ok := codexBridgeStringID(env.ID); ok {
			rt.mu.Lock()
			ch, hasPending := rt.pendingRPC[strID]
			_, hasInjected := rt.injectedIDs[strID]
			if hasPending || hasInjected {
				delete(rt.pendingRPC, strID)
				delete(rt.injectedIDs, strID)
			}
			rt.mu.Unlock()
			if hasPending || hasInjected {
				rt.observeResponseResult(env.Result)
				if ch != nil {
					ch <- codexBridgeRPCResult{
						result: codexHookCloneRaw(env.Result),
						rpcErr: env.Error,
					}
				}
				// Never leak bridge-injected response IDs to ChatGPT.app.
				return false
			}
		}
		key := codexBridgeIDKey(env.ID)
		rt.mu.Lock()
		method := rt.parentReqMethod[key].method
		delete(rt.parentReqMethod, key)
		rt.mu.Unlock()
		if method == "thread/start" || method == "thread/resume" || method == "turn/start" || method == "thread/queue/start" {
			rt.observeResponseResult(env.Result)
		}
		return true
	}

	// Child server-initiated request (for example item/commandExecution/requestApproval).
	if env.Method != "" && hasID {
		tid, turnID := codexBridgeExtractThreadTurn(env.Params)
		if codexBridgeIsApprovalMethod(env.Method) {
			key := codexBridgeIDKey(env.ID)
			nowMs := time.Now().UnixMilli()
			rt.mu.Lock()
			if tid != "" {
				rt.threadID = tid
			} else {
				tid = rt.threadID
			}
			if turnID != "" {
				rt.activeTurnID = turnID
			} else {
				turnID = rt.activeTurnID
			}
			if len(rt.pendingApprovals) >= codexBridgeMaxTrackedEntries {
				rt.evictOldestApprovalLocked()
			}
			rt.pendingApprovals[key] = &CodexBridgePendingApproval{
				Key:       key,
				RequestID: codexHookCloneRaw(env.ID),
				Method:    env.Method,
				ThreadID:  tid,
				TurnID:    turnID,
				Params:    codexHookCloneRaw(env.Params),
				CreatedAt: nowMs,
			}
			rt.mu.Unlock()
			rt.broadcast(CodexBridgeEvent{
				Type:      "approval_request",
				Method:    env.Method,
				RequestID: codexHookCloneRaw(env.ID),
				ThreadID:  tid,
				TurnID:    turnID,
				Params:    codexHookCloneRaw(env.Params),
				Timestamp: nowMs,
			})
		}
		return true
	}

	// Child notification.
	if env.Method != "" {
		tid, turnID := codexBridgeExtractThreadTurn(env.Params)
		nowMs := time.Now().UnixMilli()
		var resolvedEvent *CodexBridgeEvent
		rt.mu.Lock()
		if tid != "" {
			rt.threadID = tid
		}
		switch env.Method {
		case "turn/started":
			if turnID != "" {
				rt.activeTurnID = turnID
			}
		case "turn/completed":
			if turnID == "" || rt.activeTurnID == turnID {
				rt.activeTurnID = ""
			}
		case "serverRequest/resolved":
			if reqID := codexBridgeExtractRequestID(env.Params); codexBridgeHasID(reqID) {
				key := codexBridgeIDKey(reqID)
				if pa, ok := rt.pendingApprovals[key]; ok {
					delete(rt.pendingApprovals, key)
					resolvedEvent = &CodexBridgeEvent{
						Type:      "approval_resolved",
						Method:    pa.Method,
						RequestID: codexHookCloneRaw(pa.RequestID),
						ThreadID:  firstOf(tid, pa.ThreadID),
						TurnID:    firstOf(turnID, pa.TurnID),
						Timestamp: nowMs,
					}
				}
			}
		default:
			if turnID != "" && rt.activeTurnID == "" {
				rt.activeTurnID = turnID
			}
		}
		curThread, curTurn := rt.threadID, rt.activeTurnID
		rt.mu.Unlock()

		if resolvedEvent != nil {
			rt.broadcast(*resolvedEvent)
		}
		rt.broadcast(CodexBridgeEvent{
			Type:      "notification",
			Method:    env.Method,
			ThreadID:  firstOf(tid, curThread),
			TurnID:    firstOf(turnID, curTurn),
			Params:    codexHookCloneRaw(env.Params),
			Timestamp: nowMs,
		})
	}
	return true
}

func (rt *codexBridgeRuntime) observeResponseResult(raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	tid, turnID := codexBridgeExtractThreadTurn(raw)
	if tid == "" && turnID == "" {
		return
	}
	rt.mu.Lock()
	if tid != "" {
		rt.threadID = tid
	}
	if turnID != "" {
		rt.activeTurnID = turnID
	}
	rt.mu.Unlock()
}

func (rt *codexBridgeRuntime) evictOldestApprovalLocked() {
	var oldestKey string
	var oldestAt int64
	for k, v := range rt.pendingApprovals {
		if oldestKey == "" || v.CreatedAt < oldestAt {
			oldestKey, oldestAt = k, v.CreatedAt
		}
	}
	if oldestKey != "" {
		delete(rt.pendingApprovals, oldestKey)
	}
}

func (rt *codexBridgeRuntime) markResolvedByBridgeLocked(key string, nowMs int64) {
	if len(rt.resolvedByBridge) >= codexBridgeMaxTrackedEntries {
		var oldestKey string
		var oldestAt int64
		for k, ts := range rt.resolvedByBridge {
			if oldestKey == "" || ts < oldestAt {
				oldestKey, oldestAt = k, ts
			}
		}
		if oldestKey != "" {
			delete(rt.resolvedByBridge, oldestKey)
		}
	}
	rt.resolvedByBridge[key] = nowMs
}

func (rt *codexBridgeRuntime) broadcast(ev CodexBridgeEvent) {
	rt.mu.Lock()
	for _, ch := range rt.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	rt.mu.Unlock()
}

func (rt *codexBridgeRuntime) statusSnapshot() *CodexBridgeStatus {
	rt.mu.Lock()
	pending := make([]CodexBridgePendingApproval, 0, len(rt.pendingApprovals))
	for _, pa := range rt.pendingApprovals {
		cp := *pa
		cp.RequestID = codexHookCloneRaw(cp.RequestID)
		cp.Params = codexHookCloneRaw(cp.Params)
		pending = append(pending, cp)
	}
	st := &CodexBridgeStatus{
		PID:              rt.pid,
		ChildPID:         rt.childPID,
		SocketPath:       rt.socketPath,
		RealBin:          rt.realBin,
		StartedAt:        rt.startedAt,
		ThreadID:         rt.threadID,
		ActiveTurnID:     rt.activeTurnID,
		PendingApprovals: pending,
	}
	rt.mu.Unlock()
	sort.Slice(st.PendingApprovals, func(i, j int) bool {
		if st.PendingApprovals[i].CreatedAt != st.PendingApprovals[j].CreatedAt {
			return st.PendingApprovals[i].CreatedAt < st.PendingApprovals[j].CreatedAt
		}
		return st.PendingApprovals[i].Key < st.PendingApprovals[j].Key
	})
	return st
}

func (rt *codexBridgeRuntime) injectRPC(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, *CodexBridgeRPCError, error) {
	method = strings.TrimSpace(method)
	if method == "" {
		return nil, nil, errors.New("method is required")
	}
	seq := rt.nextRPCSeq.Add(1)
	mappedID := fmt.Sprintf("%s%d-%s-%d", codexBridgeIDPrefix, rt.pid, rt.nonce, seq)
	ch := make(chan codexBridgeRPCResult, 1)

	var paramsVal any = map[string]any{}
	if trimmed := bytes.TrimSpace(params); len(trimmed) > 0 && string(trimmed) != "null" {
		paramsVal = json.RawMessage(trimmed)
	}
	reqLine, err := json.Marshal(map[string]any{
		"id":     mappedID,
		"method": method,
		"params": paramsVal,
	})
	if err != nil {
		return nil, nil, err
	}

	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return nil, nil, errors.New("codex bridge is closed")
	}
	if len(rt.injectedIDs) >= codexBridgeMaxTrackedEntries {
		var oldKey string
		var oldSeq int64
		for k, s := range rt.injectedIDs {
			if oldKey == "" || s < oldSeq {
				oldKey, oldSeq = k, s
			}
		}
		if oldKey != "" {
			delete(rt.injectedIDs, oldKey)
		}
	}
	rt.injectedSeq++
	rt.injectedIDs[mappedID] = rt.injectedSeq
	rt.pendingRPC[mappedID] = ch
	rt.mu.Unlock()

	defer func() {
		rt.mu.Lock()
		delete(rt.pendingRPC, mappedID)
		rt.mu.Unlock()
	}()

	if err := rt.writeChildLine(ctx, reqLine); err != nil {
		return nil, nil, fmt.Errorf("write rpc to codex: %w", err)
	}

	select {
	case res := <-ch:
		return res.result, res.rpcErr, res.err
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-rt.done:
		return nil, nil, errors.New("codex bridge exited")
	}
}

func (rt *codexBridgeRuntime) resolveApproval(ctx context.Context, req CodexBridgeControlRequest) error {
	if !codexBridgeHasID(req.RequestID) {
		return errors.New("requestId is required")
	}
	resultVal, err := codexBridgeBuildApprovalResult(req)
	if err != nil {
		return err
	}
	var (
		matchedKey string
		reqID      json.RawMessage
		method     string
		turnID     string
		threadID   string
	)
	nowMs := time.Now().UnixMilli()

	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return errors.New("codex bridge is closed")
	}
	var pa *CodexBridgePendingApproval
	for _, cand := range codexBridgeCandidateKeys(req.RequestID) {
		if found, ok := rt.pendingApprovals[cand]; ok {
			pa = found
			matchedKey = cand
			break
		}
	}
	if pa == nil {
		rt.mu.Unlock()
		return errors.New("pending approval request not found")
	}
	if rt.resolvingApprovals[matchedKey] {
		rt.mu.Unlock()
		return errors.New("approval resolution already in progress")
	}
	rt.resolvingApprovals[matchedKey] = true
	reqID = codexHookCloneRaw(pa.RequestID)
	method = pa.Method
	turnID = pa.TurnID
	threadID = firstOf(pa.ThreadID, rt.threadID)
	rt.mu.Unlock()

	respLine, err := json.Marshal(map[string]any{
		"id":     reqID,
		"result": resultVal,
	})
	if err != nil {
		rt.mu.Lock()
		delete(rt.resolvingApprovals, matchedKey)
		rt.mu.Unlock()
		return err
	}
	if err := rt.writeChildLine(ctx, respLine); err != nil {
		rt.mu.Lock()
		delete(rt.resolvingApprovals, matchedKey)
		rt.mu.Unlock()
		return fmt.Errorf("write approval response to codex: %w", err)
	}

	rt.mu.Lock()
	delete(rt.resolvingApprovals, matchedKey)
	delete(rt.pendingApprovals, matchedKey)
	rt.markResolvedByBridgeLocked(matchedKey, nowMs)
	rt.mu.Unlock()

	// Dismiss ChatGPT.app's pending approval card using Codex's serverRequest/resolved notification.
	resolvedParams := map[string]any{"requestId": reqID}
	if threadID != "" {
		resolvedParams["threadId"] = threadID
	}
	notifLine, err := json.Marshal(map[string]any{
		"method": "serverRequest/resolved",
		"params": resolvedParams,
	})
	if err == nil {
		_ = rt.writeParentLine(notifLine)
	}

	rt.broadcast(CodexBridgeEvent{
		Type:      "approval_resolved",
		Method:    method,
		RequestID: reqID,
		ThreadID:  threadID,
		TurnID:    turnID,
		Timestamp: nowMs,
	})
	return nil
}

func codexBridgeBuildApprovalResult(req CodexBridgeControlRequest) (any, error) {
	if trimmed := bytes.TrimSpace(req.Result); len(trimmed) > 0 && string(trimmed) != "null" {
		return json.RawMessage(trimmed), nil
	}
	if dec := strings.TrimSpace(req.Decision); dec != "" {
		return map[string]any{"decision": dec}, nil
	}
	if req.Allow != nil {
		if *req.Allow {
			return map[string]any{"decision": "accept"}, nil
		}
		return map[string]any{"decision": "decline"}, nil
	}
	return nil, errors.New("result, decision, or allow is required")
}

func (rt *codexBridgeRuntime) serveControl(ln net.Listener, wg *sync.WaitGroup) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			_ = conn.Close()
			return
		}
		rt.ctrlConns[conn] = struct{}{}
		rt.mu.Unlock()
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() {
				rt.mu.Lock()
				delete(rt.ctrlConns, c)
				rt.mu.Unlock()
				_ = c.Close()
			}()
			rt.handleControlConn(c)
		}(conn)
	}
}

func (rt *codexBridgeRuntime) handleControlConn(conn net.Conn) {
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req CodexBridgeControlRequest
			if jerr := json.Unmarshal(bytes.TrimSpace(line), &req); jerr != nil {
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				_ = codexBridgeWriteJSONLine(conn, CodexBridgeControlResponse{OK: false, Error: "invalid json: " + jerr.Error()})
			} else if req.Action == "subscribe" {
				_ = conn.SetReadDeadline(time.Time{})
				_ = conn.SetWriteDeadline(time.Time{})
				rt.handleSubscribeConn(conn)
				return
			} else {
				resp := rt.dispatchControlRequest(req)
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if werr := codexBridgeWriteJSONLine(conn, resp); werr != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (rt *codexBridgeRuntime) dispatchControlRequest(req CodexBridgeControlRequest) CodexBridgeControlResponse {
	switch strings.TrimSpace(req.Action) {
	case "status":
		return CodexBridgeControlResponse{OK: true, Status: rt.statusSnapshot()}
	case "rpc":
		timeout := codexBridgeDefaultRPCTimeout
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		res, rpcErr, err := rt.injectRPC(ctx, req.Method, req.Params)
		if err != nil {
			return CodexBridgeControlResponse{OK: false, Error: err.Error()}
		}
		if rpcErr != nil {
			return CodexBridgeControlResponse{OK: false, Error: rpcErr.Error(), RPCError: rpcErr}
		}
		return CodexBridgeControlResponse{OK: true, Result: res}
	case "resolve_approval":
		timeout := codexBridgeDefaultRPCTimeout
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := rt.resolveApproval(ctx, req); err != nil {
			return CodexBridgeControlResponse{OK: false, Error: err.Error()}
		}
		return CodexBridgeControlResponse{OK: true}
	default:
		return CodexBridgeControlResponse{OK: false, Error: "unknown action: " + req.Action}
	}
}

func (rt *codexBridgeRuntime) handleSubscribeConn(conn net.Conn) {
	ch := make(chan CodexBridgeEvent, codexBridgeSubBufSize)
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		_ = codexBridgeWriteJSONLine(conn, CodexBridgeControlResponse{OK: false, Error: "codex bridge is closed"})
		return
	}
	rt.nextSubID++
	subID := rt.nextSubID
	rt.subscribers[subID] = ch
	rt.mu.Unlock()

	defer func() {
		rt.mu.Lock()
		delete(rt.subscribers, subID)
		rt.mu.Unlock()
	}()

	if err := codexBridgeWriteJSONLine(conn, CodexBridgeControlResponse{OK: true}); err != nil {
		return
	}
	// Detect peer disconnect promptly while streaming events.
	peerClosed := make(chan struct{})
	go func() {
		defer close(peerClosed)
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := codexBridgeWriteJSONLine(conn, ev); err != nil {
				return
			}
		case <-peerClosed:
			return
		case <-rt.done:
			return
		}
	}
}

// ── Bridge discovery and client ──

// DiscoverCodexBridges returns metadata for all live codex-bridge sockets in bridgeDir.
func DiscoverCodexBridges(bridgeDir string) ([]CodexBridgeMetadata, error) {
	dir := strings.TrimSpace(bridgeDir)
	if dir == "" {
		dir = codexBridgeDir()
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}

	matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []CodexBridgeMetadata
	for _, p := range matches {
		meta, ok := codexBridgeReadMetadata(p)
		if ok {
			out = append(out, meta)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt > out[j].StartedAt
		}
		return out[i].PID > out[j].PID
	})
	return out, nil
}

func codexBridgeReadMetadata(path string) (CodexBridgeMetadata, bool) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || !codexBridgeOwnedByCurrentUser(fi) {
		return CodexBridgeMetadata{}, false
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return CodexBridgeMetadata{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return CodexBridgeMetadata{}, false
	}
	var meta CodexBridgeMetadata
	if json.Unmarshal(raw, &meta) != nil {
		return CodexBridgeMetadata{}, false
	}
	if meta.PID <= 0 || !codexBridgePIDAlive(meta.PID) {
		return CodexBridgeMetadata{}, false
	}
	meta.SocketPath = strings.TrimSpace(meta.SocketPath)
	if meta.SocketPath == "" {
		return CodexBridgeMetadata{}, false
	}
	sfi, err := os.Lstat(meta.SocketPath)
	if err != nil || sfi.Mode()&os.ModeSymlink != 0 || sfi.Mode()&os.ModeSocket == 0 || !codexBridgeOwnedByCurrentUser(sfi) {
		return CodexBridgeMetadata{}, false
	}
	if sfi.Mode().Perm()&0o077 != 0 {
		return CodexBridgeMetadata{}, false
	}
	meta.MetaPath = path
	return meta, true
}

func codexBridgePIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func codexBridgeOwnedByCurrentUser(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st != nil && st.Uid == uint32(os.Getuid())
}

// CodexBridgeClient communicates with one live codex-bridge Unix control socket.
type CodexBridgeClient struct {
	SocketPath string
}

// NewCodexBridgeClient creates a client bound to a codex-bridge Unix socket path.
func NewCodexBridgeClient(socketPath string) *CodexBridgeClient {
	return &CodexBridgeClient{SocketPath: strings.TrimSpace(socketPath)}
}

func (c *CodexBridgeClient) do(ctx context.Context, req CodexBridgeControlRequest) (*CodexBridgeControlResponse, error) {
	if c == nil || c.SocketPath == "" {
		return nil, errors.New("codex bridge socket path is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		if req.TimeoutMs == 0 {
			if rem := time.Until(dl); rem > 0 {
				req.TimeoutMs = int(rem.Milliseconds())
			}
		}
	} else {
		_ = conn.SetDeadline(time.Now().Add(codexBridgeDefaultRPCTimeout))
	}

	if err := codexBridgeWriteJSONLine(conn, req); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	line, err := br.ReadBytes('\n')
	if err != nil && len(bytes.TrimSpace(line)) == 0 {
		return nil, err
	}
	var resp CodexBridgeControlResponse
	if err := json.Unmarshal(bytes.TrimSpace(line), &resp); err != nil {
		return nil, fmt.Errorf("invalid bridge control response: %w", err)
	}
	if !resp.OK {
		if resp.RPCError != nil {
			return &resp, resp.RPCError
		}
		return &resp, errors.New(firstOf(resp.Error, "codex bridge request failed"))
	}
	return &resp, nil
}

// Status queries the bridge for observed threadId, activeTurnId, and pending approvals.
func (c *CodexBridgeClient) Status(ctx context.Context) (*CodexBridgeStatus, error) {
	resp, err := c.do(ctx, CodexBridgeControlRequest{Action: "status"})
	if err != nil {
		return nil, err
	}
	if resp.Status == nil {
		return nil, errors.New("bridge returned empty status")
	}
	return resp.Status, nil
}

// RPC sends an injected JSON-RPC request through the bridge and returns its correlated result.
func (c *CodexBridgeClient) RPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		rawParams = b
	}
	resp, err := c.do(ctx, CodexBridgeControlRequest{
		Action: "rpc",
		Method: method,
		Params: rawParams,
	})
	if err != nil {
		return nil, err
	}
	return resp.Result, nil
}

// Steer injects turn/steer for the active Codex turn, filling observed IDs from Status when empty.
func (c *CodexBridgeClient) Steer(ctx context.Context, threadID, expectedTurnID, text string) (json.RawMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("steer text is required")
	}
	threadID = strings.TrimSpace(threadID)
	expectedTurnID = strings.TrimSpace(expectedTurnID)
	if threadID == "" || expectedTurnID == "" {
		st, err := c.Status(ctx)
		if err != nil {
			return nil, err
		}
		if threadID == "" {
			threadID = st.ThreadID
		}
		if expectedTurnID == "" {
			expectedTurnID = st.ActiveTurnID
		}
	}
	if threadID == "" || expectedTurnID == "" {
		return nil, errors.New("threadId and active turnId are required for turn/steer")
	}
	return c.RPC(ctx, "turn/steer", map[string]any{
		"threadId":       threadID,
		"expectedTurnId": expectedTurnID,
		"input":          []any{map[string]any{"type": "text", "text": text}},
	})
}

// Interrupt injects turn/interrupt for the active Codex turn, filling observed IDs from Status when empty.
func (c *CodexBridgeClient) Interrupt(ctx context.Context, threadID, turnID string) (json.RawMessage, error) {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		st, err := c.Status(ctx)
		if err != nil {
			return nil, err
		}
		if threadID == "" {
			threadID = st.ThreadID
		}
		if turnID == "" {
			turnID = st.ActiveTurnID
		}
	}
	if threadID == "" || turnID == "" {
		return nil, errors.New("threadId and active turnId are required for turn/interrupt")
	}
	return c.RPC(ctx, "turn/interrupt", map[string]any{
		"threadId": threadID,
		"turnId":   turnID,
	})
}

// ResolveApproval replies to a pending server-initiated approval request and notifies Desktop.
func (c *CodexBridgeClient) ResolveApproval(ctx context.Context, requestID json.RawMessage, result any) error {
	if !codexBridgeHasID(requestID) {
		return errors.New("requestId is required")
	}
	rawRes, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, CodexBridgeControlRequest{
		Action:    "resolve_approval",
		RequestID: requestID,
		Result:    rawRes,
	})
	return err
}

// Subscribe opens a streaming connection for observed bridge notifications and approval events.
func (c *CodexBridgeClient) Subscribe(ctx context.Context) (<-chan CodexBridgeEvent, func(), error) {
	if c == nil || c.SocketPath == "" {
		return nil, nil, errors.New("codex bridge socket path is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, nil, err
	}
	if err := codexBridgeWriteJSONLine(conn, CodexBridgeControlRequest{Action: "subscribe"}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	ackLine, err := br.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	var ack CodexBridgeControlResponse
	if err := json.Unmarshal(bytes.TrimSpace(ackLine), &ack); err != nil || !ack.OK {
		_ = conn.Close()
		return nil, nil, errors.New(firstOf(ack.Error, "subscribe rejected"))
	}

	events := make(chan CodexBridgeEvent, codexBridgeSubBufSize)
	var closeOnce sync.Once
	cancel := func() {
		closeOnce.Do(func() { _ = conn.Close() })
	}
	go func() {
		<-ctx.Done()
		cancel()
	}()
	go func() {
		defer close(events)
		defer cancel()
		for {
			line, rerr := br.ReadBytes('\n')
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var ev CodexBridgeEvent
				if json.Unmarshal(trimmed, &ev) == nil {
					select {
					case events <- ev:
					case <-ctx.Done():
						return
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	return events, cancel, nil
}

// ── Wire helpers ──

func codexBridgeWriteJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

func codexBridgeHasID(id json.RawMessage) bool {
	trimmed := bytes.TrimSpace(id)
	return len(trimmed) > 0 && string(trimmed) != "null"
}

func codexBridgeStringID(id json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(id, &s) == nil {
		return s, true
	}
	return "", false
}

func codexBridgeIDKey(id json.RawMessage) string {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return "s:" + s
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if dec.Decode(&num) == nil {
		return "n:" + num.String()
	}
	return "r:" + string(trimmed)
}

func codexBridgeCandidateKeys(id json.RawMessage) []string {
	primary := codexBridgeIDKey(id)
	out := []string{primary}
	if s, ok := codexBridgeStringID(id); ok {
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			out = append(out, "n:"+s)
		}
	} else if strings.HasPrefix(primary, "n:") {
		out = append(out, "s:"+strings.TrimPrefix(primary, "n:"))
	}
	return out
}

func codexBridgeIsApprovalMethod(method string) bool {
	return strings.Contains(strings.ToLower(method), "requestapproval")
}

func codexBridgeExtractThreadTurn(raw json.RawMessage) (threadID, turnID string) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", ""
	}
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Thread   *struct {
			ID string `json:"id"`
		} `json:"thread"`
		Turn *struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return "", ""
	}
	threadID = strings.TrimSpace(p.ThreadID)
	if threadID == "" && p.Thread != nil {
		threadID = strings.TrimSpace(p.Thread.ID)
	}
	turnID = strings.TrimSpace(p.TurnID)
	if turnID == "" && p.Turn != nil {
		turnID = strings.TrimSpace(p.Turn.ID)
	}
	return threadID, turnID
}

func codexBridgeExtractRequestID(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return p.RequestID
}
