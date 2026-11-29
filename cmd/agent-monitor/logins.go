package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// loginStore holds the open login cards (one per terminal) and the interactive runs agents started.
type loginStore struct {
	mu        sync.Mutex
	flows     map[string]*LoginFlow // by target
	dismissed map[string]time.Time  // flow ids the person closed or finished
	runs      map[string]*loginRun
}

var logins = &loginStore{flows: map[string]*LoginFlow{}, dismissed: map[string]time.Time{}, runs: map[string]*loginRun{}}

func (s *loginStore) list() []LoginFlow {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]LoginFlow, 0, len(s.flows))
	for _, f := range s.flows {
		if _, gone := s.dismissed[f.ID]; !gone {
			out = append(out, *f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out
}

func (s *loginStore) byID(id string) *LoginFlow {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.flows {
		if f.ID == id {
			c := *f
			return &c
		}
	}
	return nil
}

// set records what a terminal shows now; it reports whether the card changed and whether it is new.
func (s *loginStore) set(target string, f *LoginFlow) (changed, fresh bool) {
	changed, fresh, _ = s.setScreen(target, f)
	return
}

// setScreen also reports a change of a run's screen only, which clients poll instead of hearing as an event.
func (s *loginStore) setScreen(target string, f *LoginFlow) (changed, fresh, screenOnly bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.flows[target]
	if f == nil {
		if old != nil {
			delete(s.flows, target)
			return true, false, false
		}
		return false, false, false
	}
	f.target = target
	f.ID = loginID(target, f)
	if _, gone := s.dismissed[f.ID]; gone {
		delete(s.flows, target)
		return old != nil, false, false
	}
	if old != nil && old.ID == f.ID {
		f.At = old.At
		if old.Screen == f.Screen {
			return false, false, false
		}
		s.flows[target] = f
		return true, false, true
	}
	f.At = time.Now().UnixMilli()
	s.flows[target] = f
	return true, true, false
}

func (s *loginStore) dismiss(id string) {
	s.mu.Lock()
	now := time.Now()
	for k, t := range s.dismissed {
		if now.Sub(t) > 6*time.Hour {
			delete(s.dismissed, k)
		}
	}
	s.dismissed[id] = now
	s.mu.Unlock()
	if notifier != nil {
		notifier.Resolve("login:" + id)
	}
	publishV3("login", "", nil)
}

// prune drops the cards of watched terminals that are gone; run cards end with their run.
func (s *loginStore) prune(live map[string]bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for t, f := range s.flows {
		if f.RunID == "" && !live[t] {
			delete(s.flows, t)
			changed = true
		}
	}
	return changed
}

// observe applies one screen of a watched terminal or a run.
func (s *loginStore) observe(target string, base LoginFlow, screen string) {
	f := detectLogin(screen)
	if f == nil && base.RunID != "" {
		f = &LoginFlow{Kind: "run"}
	}
	if f != nil {
		f.SessionID, f.RunID, f.Command, f.Reason, f.Agent, f.Cwd, f.Title = base.SessionID, base.RunID, base.Command, base.Reason, base.Agent, base.Cwd, base.Title
		if f.RunID != "" {
			f.Screen = lastNonEmpty(screen, 14)
		}
	}
	s.observeFlow(target, f)
}

func (s *loginStore) observeFlow(target string, f *LoginFlow) {
	changed, fresh, screenOnly := s.setScreen(target, f)
	if !changed || screenOnly {
		return
	}
	publishV3("login", "", nil)
	if fresh && f.Kind != "run" && notifier != nil {
		notifier.Emit(notifyEvent{Kind: "needs-you", Title: loginTitle(f), Body: firstOf(f.Prompt, f.Code, f.Command, f.Title), Keys: []string{"login:" + f.ID}})
	}
}

func loginTitle(f *LoginFlow) string {
	who := firstOf(f.CLI, f.Agent, filepath.Base(f.Cwd), "A terminal")
	switch f.Kind {
	case "password":
		return who + " asks for a password"
	case "run":
		return who + " waits for you in a terminal"
	}
	return who + " waits for you to sign in"
}

func lastNonEmpty(s string, n int) string {
	ls := strings.Split(strings.TrimRight(reANSI.ReplaceAllString(s, ""), "\n "), "\n")
	var out []string
	for i := len(ls) - 1; i >= 0 && len(out) < n; i-- {
		if t := strings.TrimRight(ls[i], " \t\r"); t != "" || len(out) > 0 {
			out = append(out, t)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return strings.Join(out, "\n")
}

// scanLoginScreens runs on the pane watcher's tick with the screens it already read.
func scanLoginScreens(wts []promptWatchTarget, screens map[string]string) {
	live := map[string]bool{}
	for _, wt := range wts {
		content, ok := screens[wt.target]
		if !ok {
			continue
		}
		live[wt.target] = true
		base := LoginFlow{SessionID: wt.agentID}
		if store != nil {
			if s := store.Get(wt.agentID); s != nil {
				base.Agent, base.Cwd, base.Title = string(s.Tool), s.Cwd, firstOf(s.Title, firstLine(s.FirstMessage))
			}
		}
		logins.observe(wt.target, base, content)
	}
	scanTaskOutputs(live, time.Now())
	if logins.prune(live) {
		publishV3("login", "", nil)
	}
}

// Claude Code writes a running command's output to <tmp>/claude-<uid>/<project>/<session>/tasks/<id>.output,
// but its screen shows only a line count, so a sign-in from "!" or the Bash tool is read from there.
var taskOutputGlob = func() string {
	return filepath.Join("/tmp", fmt.Sprintf("claude-%d", os.Getuid()), "*", "*", "tasks", "*.output")
}

const taskOutputFresh = 15 * time.Minute

var taskSeen = struct {
	sync.Mutex
	m map[string]string // path -> size/mtime read last
	f map[string]*LoginFlow
}{m: map[string]string{}, f: map[string]*LoginFlow{}}

func scanTaskOutputs(live map[string]bool, now time.Time) {
	paths, _ := filepath.Glob(taskOutputGlob())
	taskSeen.Lock()
	defer taskSeen.Unlock()
	seen := map[string]bool{}
	for _, p := range paths {
		if !strings.HasPrefix(filepath.Base(p), "b") {
			continue // "a…" files are subagent transcripts, not command output
		}
		st, err := os.Stat(p)
		if err != nil || now.Sub(st.ModTime()) > taskOutputFresh || st.Size() == 0 {
			continue
		}
		seen[p] = true
		stamp := fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
		if taskSeen.m[p] != stamp {
			taskSeen.m[p] = stamp
			taskSeen.f[p] = taskOutputFlow(p, st.Size())
		}
		f := taskSeen.f[p]
		if f == nil {
			continue
		}
		target := "file:" + p
		live[target] = true
		c := *f
		logins.observeFlow(target, &c)
	}
	for p := range taskSeen.m {
		if !seen[p] {
			delete(taskSeen.m, p)
			delete(taskSeen.f, p)
		}
	}
}

// taskOutputFlow reads the file's tail; only sign-ins finish without the terminal, so only those count.
func taskOutputFlow(path string, size int64) *LoginFlow {
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	const tail = 16 << 10
	if size > tail {
		_, _ = fh.Seek(size-tail, io.SeekStart)
	}
	b, _ := io.ReadAll(io.LimitReader(fh, tail))
	if size <= tail && bytes.HasPrefix(bytes.TrimSpace(b), []byte(`{"`)) {
		return nil
	}
	f := detectLogin(string(b))
	if f == nil || (f.Kind != "device" && f.Kind != "callback") {
		return nil
	}
	f.NeedEnter = false
	sessDir := filepath.Base(filepath.Dir(filepath.Dir(path)))
	if store != nil {
		if s := store.Get(sid(ToolClaude, sessDir)); s != nil {
			f.SessionID, f.Agent, f.Cwd, f.Title = s.ID, string(s.Tool), s.Cwd, firstOf(s.Title, firstLine(s.FirstMessage))
		}
	}
	return f
}

// ---- the localhost callback relay ----

var loginHTTP = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var reTags = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<[^>]+>`)

// relayCallback sends the browser's last redirect to the CLI that listens on this Mac.
func relayCallback(f *LoginFlow, raw string) (int, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || !isLoopbackName(u.Hostname()) {
		return 0, "", errors.New("paste the http://localhost address the browser opened after you signed in")
	}
	if p, _ := strconv.Atoi(u.Port()); p != f.Port {
		return 0, "", fmt.Errorf("that address is for port %s; this sign-in waits on port %d", firstOf(u.Port(), "80"), f.Port)
	}
	var lastErr error
	for _, h := range []string{u.Hostname(), "127.0.0.1", "::1"} {
		dst := *u
		dst.Host = net.JoinHostPort(h, u.Port())
		req, _ := http.NewRequestWithContext(context.Background(), "GET", dst.String(), nil)
		req.Host = u.Host
		resp, err := loginHTTP.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		txt := strings.Join(strings.Fields(reTags.ReplaceAllString(string(body), " ")), " ")
		if utf8.RuneCountInString(txt) > 300 {
			txt = string([]rune(txt)[:300]) + "…"
		}
		return resp.StatusCode, txt, nil
	}
	return 0, "", fmt.Errorf("the CLI on the Mac no longer listens on port %d: %v", f.Port, lastErr)
}

// typeSecret puts a value into a terminal through a tmux buffer, so it is never on a command line.
func typeSecret(target, val string) error {
	if _, isHost, _ := targetHost(target); isHost {
		return targetText(target, val, true)
	}
	defer termWriteLock(target)()
	buf := "am-sec-" + strings.TrimPrefix(target, "%")
	load := tmuxCmd("load-buffer", "-b", buf, "-")
	load.Stdin = strings.NewReader(val)
	if err := load.Run(); err != nil {
		return err
	}
	if err := tmuxCmd("paste-buffer", "-d", "-b", buf, "-t", target).Run(); err != nil {
		_ = tmuxCmd("delete-buffer", "-b", buf).Run()
		return err
	}
	time.Sleep(60 * time.Millisecond)
	return tmuxCmd("send-keys", "-t", target, "Enter").Run()
}

var loginKeys = map[string]bool{"Enter": true, "C-c": true, "y": true, "n": true, "Up": true, "Down": true, "Escape": true, "Tab": true}

func registerLoginRoutes(mux *http.ServeMux) {
	bad := func(w http.ResponseWriter, code int, msg string) {
		writeJSONStatus(w, code, map[string]any{"error": msg})
	}
	flowOf := func(w http.ResponseWriter, r *http.Request) *LoginFlow {
		f := logins.byID(r.PathValue("id"))
		if f == nil {
			bad(w, http.StatusNotFound, "this terminal no longer waits")
		}
		return f
	}
	mux.HandleFunc("GET /api/logins", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"logins": logins.list()})
	})
	mux.HandleFunc("POST /api/logins/{id}/callback", func(w http.ResponseWriter, r *http.Request) {
		f := flowOf(w, r)
		if f == nil {
			return
		}
		var in struct{ URL string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil || f.Kind != "callback" {
			bad(w, http.StatusBadRequest, "send {url} for a sign-in that waits for a localhost address")
			return
		}
		code, txt, err := relayCallback(f, in.URL)
		if err != nil {
			bad(w, http.StatusBadGateway, err.Error())
			return
		}
		if code < 400 {
			logins.dismiss(f.ID)
		}
		writeJSON(w, map[string]any{"ok": code < 400, "status": code, "text": txt})
	})
	mux.HandleFunc("POST /api/logins/{id}/type", func(w http.ResponseWriter, r *http.Request) {
		f := flowOf(w, r)
		if f == nil {
			return
		}
		var in struct {
			Text   string `json:"text"`
			Secret bool   `json:"secret"`
			Enter  *bool  `json:"enter"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil || in.Text == "" || utf8.RuneCountInString(in.Text) > 4000 {
			bad(w, http.StatusBadRequest, "send {text}, at most 4000 characters")
			return
		}
		if strings.HasPrefix(f.target, "file:") {
			bad(w, http.StatusConflict, "this command runs with no terminal; finish the sign-in in the browser")
			return
		}
		val := typedText(in.Text)
		in.Text = ""
		var err error
		switch {
		case f.Kind == "password" || (in.Secret && f.Kind == "run"):
			err = typeSecret(f.target, val)
		case f.Kind == "paste" || f.Kind == "run":
			err = targetText(f.target, val, in.Enter == nil || *in.Enter)
		default:
			err = errors.New("this card takes no typed text")
		}
		val = ""
		if err != nil {
			bad(w, http.StatusConflict, err.Error())
			return
		}
		if f.Kind != "run" {
			logins.dismiss(f.ID)
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/logins/{id}/key", func(w http.ResponseWriter, r *http.Request) {
		f := flowOf(w, r)
		if f == nil {
			return
		}
		var in struct{ Key string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in) != nil || !loginKeys[in.Key] {
			bad(w, http.StatusBadRequest, "key must be Enter, C-c, y, n, Up, Down, Escape or Tab")
			return
		}
		if strings.HasPrefix(f.target, "file:") {
			bad(w, http.StatusConflict, "this command runs with no terminal")
			return
		}
		if err := targetKeys(f.target, []string{in.Key}); err != nil {
			bad(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/logins/{id}/dismiss", func(w http.ResponseWriter, r *http.Request) {
		if f := flowOf(w, r); f != nil {
			logins.dismiss(f.ID)
			writeJSON(w, map[string]any{"ok": true})
		}
	})
	registerRunRoutes(mux, bad)
}

// ---- interactive runs: an agent's command in a real terminal that the person can answer from the phone ----

type loginRun struct {
	ID, Command, Cwd, Agent, Reason string
	session, pane                   string
	started                         time.Time
	done                            chan struct{}
	exit                            int
	output                          string
	state                           string // running, exited, timed_out
}

const runPrefix = "am-run-"

var runTimeoutMax = time.Hour

func killStaleRuns() {
	out, err := tmuxCmd("list-sessions", "-F", "#{session_name}").Output()
	if err != nil {
		return
	}
	for _, n := range strings.Fields(string(out)) {
		if strings.HasPrefix(n, runPrefix) {
			_ = tmuxCmd("kill-session", "-t", n).Run()
		}
	}
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// startRun opens a detached tmux session with a real TTY; the pane stays after exit so its status can be read.
func startRun(cmd, cwd, agent, reason string, timeout time.Duration) (*loginRun, error) {
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() || !filepath.IsAbs(cwd) {
		cwd, _ = os.UserHomeDir()
	}
	id := strconv.FormatInt(time.Now().UnixNano()%1e12, 36)
	run := &loginRun{ID: id, Command: cmd, Cwd: cwd, Agent: agent, Reason: reason, session: runPrefix + id, started: time.Now(), done: make(chan struct{}), state: "running"}
	out, err := tmuxCmd("new-session", "-d", "-s", run.session, "-x", "220", "-y", "50", "-c", cwd, "-P", "-F", "#{pane_id}", "sleep 86400").Output()
	if err != nil {
		return nil, fmt.Errorf("could not open a terminal: %v", err)
	}
	run.pane = strings.TrimSpace(string(out))
	shell := firstOf(os.Getenv("SHELL"), "/bin/zsh")
	err = tmuxCmd("set-option", "-t", run.session, "remain-on-exit", "on").Run()
	if err == nil {
		err = tmuxCmd("respawn-pane", "-k", "-t", run.pane, "-c", cwd, "env AM_RUN=1 "+shQuote(shell)+" -lc "+shQuote(cmd)).Run()
	}
	if err != nil {
		_ = tmuxCmd("kill-session", "-t", run.session).Run()
		return nil, fmt.Errorf("could not start the command: %v", err)
	}
	logins.mu.Lock()
	logins.runs[id] = run
	logins.mu.Unlock()
	go watchRun(run, timeout)
	return run, nil
}

func watchRun(run *loginRun, timeout time.Duration) {
	base := LoginFlow{RunID: run.ID, Command: run.Command, Reason: run.Reason, Agent: run.Agent, Cwd: run.Cwd, Title: run.Command}
	deadline := run.started.Add(timeout)
	notified := false
	lastScreen, sameSince := "", time.Now()
	for {
		time.Sleep(time.Second)
		st, err := tmuxCmd("display-message", "-p", "-t", run.pane, "#{pane_dead} #{pane_dead_status}").Output()
		dead, code := false, -1
		if err != nil {
			dead = true
		} else if f := strings.Fields(string(st)); len(f) > 0 && f[0] == "1" {
			dead = true
			if len(f) > 1 {
				code, _ = strconv.Atoi(f[1])
			}
		}
		screen, _ := tmuxCmd("capture-pane", "-p", "-J", "-t", run.pane, "-S", "-200").Output()
		if dead || time.Now().After(deadline) {
			state := "exited"
			if !dead {
				state = "timed_out"
				_ = tmuxCmd("send-keys", "-t", run.pane, "C-c").Run()
				time.Sleep(2 * time.Second)
			}
			finishRun(run, state, code, string(screen))
			return
		}
		logins.observe(run.pane, base, string(screen))
		if s := string(screen); s != lastScreen {
			lastScreen, sameSince = s, time.Now()
		} else if !notified && time.Since(run.started) > 6*time.Second && time.Since(sameSince) > 4*time.Second && notifier != nil {
			notified = true
			notifier.Emit(notifyEvent{Kind: "needs-you", Title: firstOf(run.Agent, "An agent") + " runs a command that may wait for you", Body: run.Command, Keys: []string{"run:" + run.ID}})
		}
	}
}

func finishRun(run *loginRun, state string, code int, screen string) {
	_ = tmuxCmd("kill-session", "-t", run.session).Run()
	logins.mu.Lock()
	run.state, run.exit, run.output = state, code, lastNonEmpty(screen, 60)
	if f := logins.flows[run.pane]; f != nil {
		delete(logins.flows, run.pane)
		if notifier != nil {
			notifier.Resolve("login:" + f.ID)
		}
	}
	close(run.done)
	logins.mu.Unlock()
	if notifier != nil {
		notifier.Resolve("run:" + run.ID)
	}
	publishV3("login", "", nil)
	time.AfterFunc(10*time.Minute, func() {
		logins.mu.Lock()
		delete(logins.runs, run.ID)
		logins.mu.Unlock()
	})
}

func registerRunRoutes(mux *http.ServeMux, bad func(http.ResponseWriter, int, string)) {
	mux.HandleFunc("POST /api/runs", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Command, Cwd, Agent, Reason string
			TimeoutSec                  int `json:"timeoutSec"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			bad(w, http.StatusBadRequest, "bad json")
			return
		}
		in.Command = strings.TrimSpace(in.Command)
		if in.Command == "" || utf8.RuneCountInString(in.Command) > 2000 || strings.ContainsAny(in.Command, "\x00") {
			bad(w, http.StatusBadRequest, "command is required (at most 2000 characters)")
			return
		}
		timeout := 15 * time.Minute
		if in.TimeoutSec > 0 {
			timeout = min(time.Duration(in.TimeoutSec)*time.Second, runTimeoutMax)
		}
		run, err := startRun(in.Command, in.Cwd, in.Agent, in.Reason, timeout)
		if err != nil {
			bad(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"id": run.ID, "timeoutSec": int(timeout.Seconds())})
	})
	// The person starts a command from a phone or browser; its card then works like an agent's run.
	mux.HandleFunc("POST /api/runs/start", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Command, Cwd string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
			bad(w, http.StatusBadRequest, "bad json")
			return
		}
		in.Command = strings.TrimSpace(in.Command)
		if in.Command == "" || utf8.RuneCountInString(in.Command) > 2000 || strings.ContainsAny(in.Command, "\x00") {
			bad(w, http.StatusBadRequest, "command is required (at most 2000 characters)")
			return
		}
		if strings.HasPrefix(in.Cwd, "~/") {
			home, _ := os.UserHomeDir()
			in.Cwd = filepath.Join(home, in.Cwd[2:])
		}
		name := "you"
		if d := callerDevice(r); d != nil && d.Name != "" {
			name = d.Name
		}
		run, err := startRun(in.Command, in.Cwd, name, "", runTimeoutMax)
		if err != nil {
			bad(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"id": run.ID})
	})
	mux.HandleFunc("GET /api/runs/{id}/await", func(w http.ResponseWriter, r *http.Request) {
		logins.mu.Lock()
		run := logins.runs[r.PathValue("id")]
		logins.mu.Unlock()
		if run == nil {
			bad(w, http.StatusNotFound, "no such run")
			return
		}
		wait := runTimeoutMax + time.Minute
		if v, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil && v > 0 {
			wait = time.Duration(v) * time.Second
		}
		select {
		case <-run.done:
		case <-time.After(wait):
		case <-r.Context().Done():
			return
		}
		logins.mu.Lock()
		defer logins.mu.Unlock()
		writeJSON(w, map[string]any{"state": run.state, "exit": run.exit, "output": run.output})
	})
}
