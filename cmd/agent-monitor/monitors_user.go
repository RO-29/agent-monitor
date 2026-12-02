package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// UserMonitor is one user-defined monitor. Params by kind: spend {usd, windowMin},
// stuck {minutes}, errors {count, windowMin}, idle-agent {minutes}.
type UserMonitor struct {
	ID         string             `json:"id"`
	Name       string             `json:"name"`
	Kind       string             `json:"kind"`
	Params     map[string]float64 `json:"params"`
	Enabled    bool               `json:"enabled"`
	MutedUntil int64              `json:"mutedUntil,omitempty"`
}

type MonitorResult struct {
	At      int64  `json:"at"`
	State   string `json:"state"` // ok | firing
	Message string `json:"message"`
}

// monitorEnv is the data the kinds read; tests replace it with fakes.
type monitorEnv struct {
	sessions   func() []*Session
	spendSince func(since int64) float64
	errorSpans func(since int64) int
	threads    func() []OThread
	notify     func(kind, title, body string)
}

type monitorRT struct {
	hist     []MonitorResult
	firing   bool
	notified bool
}

type userMonitorStore struct {
	mu   sync.Mutex
	dir  string
	list []UserMonitor
	rt   map[string]*monitorRT
}

var userMonitors *userMonitorStore
var userMonitorsOnce sync.Once

func newUserMonitorStore(dir string) *userMonitorStore {
	s := &userMonitorStore{dir: dir, rt: map[string]*monitorRT{}}
	if b, err := os.ReadFile(filepath.Join(dir, "monitors-user.json")); err == nil {
		_ = json.Unmarshal(b, &s.list)
	}
	return s
}

func (s *userMonitorStore) saveLocked() {
	_ = writeFileAtomic(filepath.Join(s.dir, "monitors-user.json"), s.list)
}

func validateUserMonitor(m *UserMonitor) error {
	if m.Name == "" {
		return fmt.Errorf("name required")
	}
	if len(m.Name) > 80 {
		return fmt.Errorf("name too long")
	}
	need := map[string][]string{
		"spend": {"usd", "windowMin"}, "stuck": {"minutes"},
		"errors": {"count", "windowMin"}, "idle-agent": {"minutes"},
	}[m.Kind]
	if need == nil {
		return fmt.Errorf("kind must be spend, stuck, errors or idle-agent")
	}
	for _, k := range need {
		if m.Params[k] <= 0 {
			return fmt.Errorf("param %s must be above 0", k)
		}
	}
	return nil
}

func (s *userMonitorStore) put(m UserMonitor) (UserMonitor, error) {
	if err := validateUserMonitor(&m); err != nil {
		return m, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		m.ID = "um-" + hex.EncodeToString(b)
		s.list = append(s.list, m)
	} else {
		found := false
		for i := range s.list {
			if s.list[i].ID == m.ID {
				s.list[i], found = m, true
			}
		}
		if !found {
			return m, fmt.Errorf("no such monitor")
		}
	}
	s.saveLocked()
	return m, nil
}

func (s *userMonitorStore) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.list {
		if s.list[i].ID == id {
			s.list = append(s.list[:i], s.list[i+1:]...)
			delete(s.rt, id)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *userMonitorStore) mute(id string, until int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.list {
		if s.list[i].ID == id {
			s.list[i].MutedUntil = until
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *userMonitorStore) get(id string) (UserMonitor, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.list {
		if m.ID == id {
			return m, true
		}
	}
	return UserMonitor{}, false
}

// evalUserMonitor returns whether the monitor fires and a message for the result.
func evalUserMonitor(m UserMonitor, env monitorEnv, now int64) (bool, string) {
	min := func(k string) int64 { return int64(m.Params[k] * 60_000) }
	switch m.Kind {
	case "spend":
		total := env.spendSince(now - min("windowMin"))
		msg := fmt.Sprintf("$%.2f spent in %d min (limit $%.2f)", total, int(m.Params["windowMin"]), m.Params["usd"])
		return total > m.Params["usd"], msg
	case "stuck":
		var worst int64
		var title string
		for _, s := range env.sessions() {
			if s.State != StateAwaitingInput && s.State != StateAwaitingPermission {
				continue
			}
			if age := now - s.LastActivityAt; age > min("minutes") && age > worst {
				worst, title = age, s.ID
			}
		}
		if worst > 0 {
			return true, fmt.Sprintf("session %s waiting %s", title, humanDur(worst))
		}
		return false, fmt.Sprintf("no session waiting over %d min", int(m.Params["minutes"]))
	case "errors":
		n := env.errorSpans(now - min("windowMin"))
		msg := fmt.Sprintf("%d error spans in %d min (limit %d)", n, int(m.Params["windowMin"]), int(m.Params["count"]))
		return float64(n) > m.Params["count"], msg
	case "idle-agent":
		var worst int64
		var title string
		for _, th := range env.threads() {
			if th.Status != "running" {
				continue
			}
			if age := now - th.UpdatedAt; age > min("minutes") && age > worst {
				worst, title = age, th.Title
			}
		}
		if worst > 0 {
			return true, fmt.Sprintf("%s running, no event for %s", clipString(title, 60), humanDur(worst))
		}
		return false, fmt.Sprintf("no running thread quiet over %d min", int(m.Params["minutes"]))
	}
	return false, "unknown kind"
}

// run evaluates one monitor, appends to history (last 50) and notifies once per firing episode.
func (s *userMonitorStore) run(m UserMonitor, env monitorEnv, now int64) MonitorResult {
	firing, msg := evalUserMonitor(m, env, now)
	res := MonitorResult{At: now, State: "ok", Message: msg}
	if firing {
		res.State = "firing"
	}
	s.mu.Lock()
	rt := s.rt[m.ID]
	if rt == nil {
		rt = &monitorRT{}
		s.rt[m.ID] = rt
	}
	rt.hist = append(rt.hist, res)
	if len(rt.hist) > 50 {
		rt.hist = rt.hist[len(rt.hist)-50:]
	}
	rt.firing = firing
	send := firing && !rt.notified && m.Enabled && m.MutedUntil <= now
	if send {
		rt.notified = true
	}
	if !firing {
		rt.notified = false
	}
	s.mu.Unlock()
	if send && env.notify != nil {
		kind := "error"
		if m.Kind == "spend" {
			kind = "spend"
		}
		env.notify(kind, "Monitor firing: "+m.Name, msg)
	}
	return res
}

// tick evaluates every enabled monitor; disabled ones keep their history and are skipped.
func (s *userMonitorStore) tick(env monitorEnv, now int64) {
	s.mu.Lock()
	list := append([]UserMonitor(nil), s.list...)
	s.mu.Unlock()
	for _, m := range list {
		if m.Enabled {
			s.run(m, env, now)
		}
	}
}

type userMonitorView struct {
	UserMonitor
	Builtin   bool            `json:"builtin"`
	State     string          `json:"state"` // ok | warn | alert | firing | muted | disabled
	Last      *MonitorResult  `json:"last,omitempty"`
	History   []MonitorResult `json:"history"`
	Condition string          `json:"condition,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	Link      string          `json:"link,omitempty"`
}

func (s *userMonitorStore) views(now int64) []userMonitorView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]userMonitorView, 0, len(s.list))
	for _, m := range s.list {
		v := userMonitorView{UserMonitor: m, State: "ok", History: []MonitorResult{}}
		if rt := s.rt[m.ID]; rt != nil && len(rt.hist) > 0 {
			v.History = append(v.History, rt.hist...)
			last := rt.hist[len(rt.hist)-1]
			v.Last = &last
			v.State = last.State
		}
		switch {
		case !m.Enabled:
			v.State = "disabled"
		case m.MutedUntil > now:
			v.State = "muted"
		}
		out = append(out, v)
	}
	return out
}

func liveMonitorEnv() monitorEnv {
	return monitorEnv{
		sessions: func() []*Session { return store.All() },
		spendSince: func(since int64) float64 {
			if orchMgr == nil {
				return 0
			}
			th, runs := orchMgr.budgetData()
			cfg := orchMgr.spendSettings()
			var sum float64
			for i := range runs {
				if t := th[runs[i].ThreadID]; t != nil && runs[i].StartedAt >= since {
					sum += runCost(t, &runs[i], cfg)
				}
			}
			return sum
		},
		errorSpans: func(since int64) int {
			if searchIx == nil {
				return 0
			}
			var n int
			_ = searchIx.r.QueryRow(`SELECT COUNT(*) FROM spans WHERE err = 1 AND ts >= ?`, since).Scan(&n)
			return n
		},
		threads: func() []OThread {
			if orchMgr == nil {
				return nil
			}
			th, _ := orchMgr.budgetData()
			out := make([]OThread, 0, len(th))
			for _, t := range th {
				out = append(out, *t)
			}
			return out
		},
		notify: func(kind, title, body string) {
			orchMgr.notify(notifyEvent{Kind: kind, Title: title, Body: body})
		},
	}
}

// tickUserMonitors is called from the 30 s ops loop.
func tickUserMonitors(now int64) {
	if userMonitors != nil {
		userMonitors.tick(liveMonitorEnv(), now)
	}
}

func registerUserMonitorRoutes(mux *http.ServeMux) {
	userMonitorsOnce.Do(func() { userMonitors = newUserMonitorStore(stateDir()) })
	bad := func(w http.ResponseWriter, code int, msg string) {
		writeJSONStatus(w, code, map[string]any{"error": msg})
	}
	mux.HandleFunc("GET /api/monitors/user", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UnixMilli()
		out := []userMonitorView{}
		for _, b := range currentMonitors() {
			st := b.State
			out = append(out, userMonitorView{
				UserMonitor: UserMonitor{ID: b.ID, Name: b.Name, Enabled: true}, Builtin: true, State: st,
				Condition: b.Condition, Detail: b.Detail, Link: b.Link, History: []MonitorResult{},
			})
		}
		writeJSON(w, map[string]any{"monitors": append(out, userMonitors.views(now)...)})
	})
	mux.HandleFunc("POST /api/monitors/user", func(w http.ResponseWriter, r *http.Request) {
		var m UserMonitor
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&m); err != nil {
			bad(w, http.StatusBadRequest, "bad json")
			return
		}
		nm, err := userMonitors.put(m)
		if err != nil {
			bad(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, nm)
	})
	mux.HandleFunc("DELETE /api/monitors/user/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !userMonitors.remove(r.PathValue("id")) {
			bad(w, http.StatusNotFound, "no such monitor")
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/monitors/user/{id}/test", func(w http.ResponseWriter, r *http.Request) {
		m, ok := userMonitors.get(r.PathValue("id"))
		if !ok {
			bad(w, http.StatusNotFound, "no such monitor")
			return
		}
		writeJSON(w, userMonitors.run(m, liveMonitorEnv(), time.Now().UnixMilli()))
	})
	mux.HandleFunc("POST /api/monitors/user/{id}/mute", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Minutes float64 `json:"minutes"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil || body.Minutes < 0 || body.Minutes > 7*24*60 {
			bad(w, http.StatusBadRequest, "minutes must be 0 to 10080")
			return
		}
		until := int64(0)
		if body.Minutes > 0 {
			until = time.Now().UnixMilli() + int64(body.Minutes*60_000)
		}
		if !userMonitors.mute(r.PathValue("id"), until) {
			bad(w, http.StatusNotFound, "no such monitor")
			return
		}
		writeJSON(w, map[string]any{"ok": true, "mutedUntil": until})
	})
}
