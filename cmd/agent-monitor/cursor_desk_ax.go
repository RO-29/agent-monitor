package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

// Loopback op bridge for AgentMonitor.app (desk/CursorAX.swift): drives Cursor Glass via macOS Accessibility.

type deskAXOp struct {
	ID           string            `json:"id"`
	Op           string            `json:"op"` // send | accept | reject | open | stop | stop-subagent | stop-all-subagents | resume | rejectWithReason | answerQuestion | queueAction
	ComposerID   string            `json:"composerId,omitempty"`
	TargetTabID  string            `json:"targetTabId,omitempty"`
	Title        string            `json:"title,omitempty"`
	Text         string            `json:"text,omitempty"`
	Match        []string          `json:"match,omitempty"`
	RequireMatch bool              `json:"requireMatch,omitempty"`
	Mode         string            `json:"mode,omitempty"`
	Action       string            `json:"action,omitempty"`
	Index        *int              `json:"index,omitempty"`
	Reason       string            `json:"reason,omitempty"`
	Answers      map[string]string `json:"answers,omitempty"`
	DeliveryMode string            `json:"deliveryMode,omitempty"`
	SubagentID   string            `json:"subagentId,omitempty"`
	SubagentName string            `json:"subagentName,omitempty"`
}

type deskAXClient struct {
	axTrusted     bool
	cursorRunning bool
	screenLocked  bool
	proto         int
	seen          time.Time
	ops           []deskAXOp
	wake          chan struct{}
}

type deskAXResult struct {
	ok   bool
	err  string
	data json.RawMessage
}

var deskAX = struct {
	sync.Mutex
	clients map[string]*deskAXClient
	waiters map[string]chan deskAXResult
}{clients: map[string]*deskAXClient{}, waiters: map[string]chan deskAXResult{}}

const deskAXLive = 60 * time.Second

func deskAXStatus(now time.Time) (connected, axTrusted, cursorRunning, ready bool) {
	deskAX.Lock()
	defer deskAX.Unlock()
	for id, c := range deskAX.clients {
		age := now.Sub(c.seen)
		if age > 10*time.Minute {
			delete(deskAX.clients, id)
			continue
		}
		if age <= deskAXLive {
			connected = true
			if c.axTrusted {
				axTrusted = true
			}
			if c.cursorRunning {
				cursorRunning = true
			}
			if c.axTrusted && c.cursorRunning && !c.screenLocked {
				ready = true
			}
		}
	}
	return connected, axTrusted, cursorRunning, ready
}

func deskAXReady(now time.Time) bool {
	_, _, _, ready := deskAXStatus(now)
	return ready
}

func removeDeskAXOpLocked(c *deskAXClient, id string) {
	if c == nil || len(c.ops) == 0 {
		return
	}
	out := c.ops[:0]
	for _, op := range c.ops {
		if op.ID != id {
			out = append(out, op)
		}
	}
	c.ops = out
}

func logDeskAXFailure(req deskAXOp, started time.Time, err error) {
	if err == nil {
		return
	}
	log.Printf("desk-ax fail: op=%s chat=%s subagent=%s targetTab=%s requireMatch=%t elapsedMs=%d err=%q",
		req.Op, req.ComposerID, req.SubagentID, req.TargetTabID, req.RequireMatch, time.Since(started).Milliseconds(), err.Error())
}

func deskAXCallOp(req deskAXOp, wait time.Duration) (json.RawMessage, error) {
	started := time.Now()
	id := "dax_" + newApprovalID()[3:]
	req.ID = id
	ch := make(chan deskAXResult, 4)
	now := time.Now()
	deskAX.Lock()
	var target *deskAXClient
	anyReady := false
	for _, c := range deskAX.clients {
		if now.Sub(c.seen) > deskAXLive || !c.axTrusted || !c.cursorRunning || c.screenLocked {
			continue
		}
		anyReady = true
		if req.RequireMatch && c.proto < 2 {
			continue
		}
		if target == nil || c.proto > target.proto || (c.proto == target.proto && c.seen.After(target.seen)) {
			target = c
		}
	}
	if target == nil {
		deskAX.Unlock()
		var err error
		if req.RequireMatch && anyReady {
			err = errors.New("multiple Cursor prompts are open in this chat; update AgentMonitor.app or answer in Cursor")
		} else {
			err = errors.New("AgentMonitor.app Accessibility bridge is not ready; open AgentMonitor.app and allow Accessibility in System Settings")
		}
		logDeskAXFailure(req, started, err)
		return nil, err
	}
	target.ops = append(target.ops, req)
	select {
	case target.wake <- struct{}{}:
	default:
	}
	deskAX.waiters[id] = ch
	deskAX.Unlock()

	defer func() {
		deskAX.Lock()
		delete(deskAX.waiters, id)
		removeDeskAXOpLocked(target, id)
		deskAX.Unlock()
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-ch:
		if r.ok {
			return r.data, nil
		}
		err := errors.New(firstOf(r.err, "AgentMonitor.app could not drive Cursor"))
		logDeskAXFailure(req, started, err)
		return nil, err
	case <-timer.C:
		err := errors.New("AgentMonitor.app did not answer in time")
		logDeskAXFailure(req, started, err)
		return nil, err
	}
}

func deskAXCall(op, composerID, title, text string, wait time.Duration) (json.RawMessage, error) {
	return deskAXCallOp(deskAXOp{Op: op, ComposerID: composerID, Title: title, Text: text}, wait)
}

func deskAXRun(op, composerID, title, text string, wait time.Duration) error {
	_, err := deskAXCall(op, composerID, title, text, wait)
	return err
}

func deskAXRunOp(op deskAXOp, wait time.Duration) error {
	_, err := deskAXCallOp(op, wait)
	return err
}

func deskAXRunApproval(op, composerID, title string, match []string, requireMatch bool, wait time.Duration) error {
	return deskAXRunOp(deskAXOp{
		Op: op, ComposerID: composerID, Title: title, Match: match, RequireMatch: requireMatch,
	}, wait)
}

func registerCursorDeskAXRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/desk/bridge/poll", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			AppID         string `json:"appId"`
			AXTrusted     bool   `json:"axTrusted"`
			CursorRunning bool   `json:"cursorRunning"`
			ScreenLocked  bool   `json:"screenLocked"`
			Proto         int    `json:"proto"`
			Wait          int    `json:"wait"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.AppID == "" || len(in.AppID) > 80 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "appId required"})
			return
		}
		take := func() (*deskAXClient, []deskAXOp, bool) {
			now := time.Now()
			deskAX.Lock()
			prevReady := false
			for _, ex := range deskAX.clients {
				if now.Sub(ex.seen) <= deskAXLive && ex.axTrusted && ex.cursorRunning && !ex.screenLocked {
					prevReady = true
					break
				}
			}
			c := deskAX.clients[in.AppID]
			if c == nil {
				c = &deskAXClient{wake: make(chan struct{}, 1)}
				deskAX.clients[in.AppID] = c
			}
			c.screenLocked = in.ScreenLocked
			c.axTrusted, c.cursorRunning, c.proto, c.seen = in.AXTrusted, in.CursorRunning, in.Proto, now
			nextReady := false
			for _, ex := range deskAX.clients {
				if now.Sub(ex.seen) <= deskAXLive && ex.axTrusted && ex.cursorRunning && !ex.screenLocked {
					nextReady = true
					break
				}
			}
			ops := c.ops
			c.ops = nil
			select {
			case <-c.wake:
			default:
			}
			deskAX.Unlock()
			return c, ops, prevReady != nextReady
		}
		c, ops, changed := take()
		if changed {
			publishV3("needs-you", "", nil)
		}
		if len(ops) == 0 {
			wait := time.Duration(min(max(in.Wait, 0), 25)) * time.Second
			select {
			case <-c.wake:
			case <-time.After(wait):
			case <-r.Context().Done():
				return
			}
			_, ops, changed = take()
			if changed {
				publishV3("needs-you", "", nil)
			}
		}
		if ops == nil {
			ops = []deskAXOp{}
		}
		writeJSON(w, map[string]any{"ops": ops})
	})
	mux.HandleFunc("POST /api/desk/bridge/result", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID    string          `json:"id"`
			OK    bool            `json:"ok"`
			Error string          `json:"error"`
			Data  json.RawMessage `json:"data,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		deskAX.Lock()
		ch := deskAX.waiters[in.ID]
		deskAX.Unlock()
		if ch != nil {
			select {
			case ch <- deskAXResult{ok: in.OK, err: cleanTitle(in.Error), data: in.Data}:
			default:
			}
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/desk/bridge/status", func(w http.ResponseWriter, r *http.Request) {
		conn, ax, running, ready := deskAXStatus(time.Now())
		writeJSON(w, map[string]any{"connected": conn, "axTrusted": ax, "cursorRunning": running, "ready": ready})
	})
	mux.HandleFunc("GET /api/desk/bridge/inspect", func(w http.ResponseWriter, r *http.Request) {
		data, err := deskAXCall("inspect", r.URL.Query().Get("composerId"), r.URL.Query().Get("title"), "", 10*time.Second)
		if err != nil {
			writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if len(data) == 0 {
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
