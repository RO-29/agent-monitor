package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ── JSON-RPC over stdio (newline-delimited, no "jsonrpc" field, as codex app-server speaks it) ──

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("codex: %s (%d)", e.Message, e.Code) }

var (
	errCodexExited = errors.New("codex app-server exited")
	errOrchClosed  = errors.New("thread is closed")
)

type codexConn struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdoutR io.Closer
	wmu     sync.Mutex
	nextID  atomic.Int64
	pmu     sync.Mutex
	pending map[int64]chan rpcMsg
	done    chan struct{}
	exitErr error
	stderr  *tailBuffer
	// name labels exit messages; rpc2 adds "jsonrpc":"2.0" to every message (ACP).
	name string
	rpc2 bool
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

// lastLines returns up to n trailing non-empty lines.
func (t *tailBuffer) lastLines(n int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var keep []string
	lines := strings.Split(string(t.buf), "\n")
	for i := len(lines) - 1; i >= 0 && len(keep) < n; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			keep = append([]string{s}, keep...)
		}
	}
	return strings.Join(keep, "\n")
}

type codexHandlers struct {
	notify  func(c *codexConn, method string, params json.RawMessage)
	request func(c *codexConn, id json.RawMessage, method string, params json.RawMessage)
	exit    func(c *codexConn)
	trace   func(line []byte)
	// raw takes every stdout line for an agent that does not speak JSON-RPC (pi).
	raw func(c *codexConn, line []byte)
}

func startCodexConn(cmd *exec.Cmd, h codexHandlers) (*codexConn, error) {
	return startRPCConn(cmd, h, "codex app-server", false)
}

func startRPCConn(cmd *exec.Cmd, h codexHandlers, name string, rpc2 bool) (*codexConn, error) {
	c := &codexConn{cmd: cmd, pending: map[int64]chan rpcMsg{}, done: make(chan struct{}), stderr: &tailBuffer{max: 16 << 10}, name: name, rpc2: rpc2}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = c.stderr
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	// A grandchild that keeps stderr open must not keep Wait (and done) from returning.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c.stdin, c.stdoutR = stdin, stdout
	go func() {
		r := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				c.dispatch(line, h)
			}
			if err != nil {
				break
			}
		}
		c.exitErr = cmd.Wait()
		close(c.done)
		if h.exit != nil {
			h.exit(c)
		}
	}()
	return c, nil
}

func (c *codexConn) dispatch(line []byte, h codexHandlers) {
	if h.trace != nil {
		h.trace(line)
	}
	if h.raw != nil {
		h.raw(c, line)
		return
	}
	var m rpcMsg
	if err := json.Unmarshal(line, &m); err != nil {
		log.Printf("orch: bad line from %s: %.200s", c.name, line)
		return
	}
	hasID := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method != "" && hasID:
		if h.request != nil {
			h.request(c, m.ID, m.Method, m.Params)
		}
	case m.Method != "":
		if h.notify != nil {
			h.notify(c, m.Method, m.Params)
		}
	case hasID:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		c.pmu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.pmu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

func (c *codexConn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *codexConn) write(v any) error {
	if m, ok := v.(map[string]any); ok && c.rpc2 {
		m["jsonrpc"] = "2.0"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if !c.alive() {
		return errCodexExited
	}
	_, err = c.stdin.Write(b)
	return err
}

func (c *codexConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcMsg, 1)
	c.pmu.Lock()
	c.pending[id] = ch
	c.pmu.Unlock()
	defer func() {
		c.pmu.Lock()
		delete(c.pending, id)
		c.pmu.Unlock()
	}()
	if err := c.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, errCodexExited
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-c.done:
		return nil, errCodexExited
	case <-ctx.Done():
		return nil, fmt.Errorf("codex %s: %w", method, ctx.Err())
	}
}

func (c *codexConn) notify(method string, params any) error {
	m := map[string]any{"method": method}
	if params != nil {
		m["params"] = params
	}
	return c.write(m)
}

func (c *codexConn) respond(id json.RawMessage, result any) error {
	return c.write(map[string]any{"id": id, "result": result})
}

func (c *codexConn) respondError(id json.RawMessage, code int64, msg string) error {
	return c.write(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

// kill closes stdin, then terminates the process group if it does not leave on its own.
func (c *codexConn) kill() {
	killProc(c.stdin, &c.wmu, c.cmd, c.done, 1500*time.Millisecond, 2*time.Second)
}

// killFast is kill with short grace periods (daemon shutdown).
func (c *codexConn) killFast() {
	killProc(c.stdin, &c.wmu, c.cmd, c.done, 400*time.Millisecond, 400*time.Millisecond)
}

// killProc closes stdin, waits, sends SIGTERM to the process group, waits, then SIGKILL.
func killProc(stdin io.Closer, wmu *sync.Mutex, cmd *exec.Cmd, done <-chan struct{}, grace, term time.Duration) {
	wmu.Lock()
	_ = stdin.Close()
	wmu.Unlock()
	select {
	case <-done:
		return
	case <-time.After(grace):
	}
	if cmd == nil {
		return
	}
	if p := cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
		select {
		case <-done:
			return
		case <-time.After(term):
		}
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}

// reap stops the process without trusting stdout to reach EOF: a grandchild that escaped the process group
// can hold the pipe open. After capD it closes our end, so the reader and Wait finish (Wait has WaitDelay).
func (c *codexConn) reap(capD time.Duration) {
	go c.kill()
	select {
	case <-c.done:
		return
	case <-time.After(capD):
	}
	_ = c.stdoutR.Close()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
	}
}

func (c *codexConn) exitSummary() string {
	msg := c.name + " exited"
	if c.exitErr != nil {
		msg += ": " + c.exitErr.Error()
	}
	if tail := c.stderr.lastLines(8); tail != "" {
		msg += "\n" + tail
	}
	return msg
}
