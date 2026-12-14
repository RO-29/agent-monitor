package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errOpencodeHTTPNotActive = errors.New("opencode session has no active HTTP server")

type opencodeHTTPProc struct {
	Pid      int
	Cmd      string
	PortHint int
}

type opencodeHTTPSessionInfo struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
}

type opencodeSSEEvent struct {
	Type       string         `json:"type"`
	Directory  string         `json:"directory,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

type opencodeHTTPPermission struct {
	ID        string
	SessionID string
	Title     string
	Pattern   string
}

type opencodeHTTPClient struct {
	BaseURL string
	HTTP    *http.Client
}

func newOpencodeHTTPClient(baseURL string, httpClient *http.Client) *opencodeHTTPClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &opencodeHTTPClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: httpClient}
}

func (c *opencodeHTTPClient) Probe(ctx context.Context) ([]opencodeHTTPSessionInfo, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/session", nil)
	if err != nil {
		return nil, false
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var list []opencodeHTTPSessionInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&list); err != nil {
		return nil, false
	}
	return list, true
}

func (c *opencodeHTTPClient) SendPrompt(ctx context.Context, sessionID, text string) error {
	payload := map[string]any{
		"parts": []map[string]any{{"type": "text", "text": text}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := c.BaseURL + "/session/" + url.PathEscape(sessionID) + "/prompt_async"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("opencode prompt_async %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func normalizeOpencodePermReply(decision string) string {
	switch strings.ToLower(strings.TrimSpace(decision)) {
	case "always":
		return "always"
	case "deny", "reject", "no":
		return "reject"
	default:
		return "once"
	}
}

// ReplyPermission answers an OpenCode permission via the session endpoint, falling back to /permission/{id}/reply.
func (c *opencodeHTTPClient) ReplyPermission(ctx context.Context, sessionID, permissionID, decision, message string) error {
	reply := normalizeOpencodePermReply(decision)
	primaryBody, _ := json.Marshal(map[string]any{"response": reply})
	primaryURL := c.BaseURL + "/session/" + url.PathEscape(sessionID) + "/permissions/" + url.PathEscape(permissionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, primaryURL, bytes.NewReader(primaryBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		return fmt.Errorf("opencode permission reply %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	fbPayload := map[string]any{"reply": reply}
	if strings.TrimSpace(message) != "" {
		fbPayload["message"] = strings.TrimSpace(message)
	}
	fbRaw, _ := json.Marshal(fbPayload)
	fbURL := c.BaseURL + "/permission/" + url.PathEscape(permissionID) + "/reply"
	fbReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fbURL, bytes.NewReader(fbRaw))
	if err != nil {
		return err
	}
	fbReq.Header.Set("Content-Type", "application/json")
	fbResp, err := c.HTTP.Do(fbReq)
	if err != nil {
		return err
	}
	defer fbResp.Body.Close()
	if fbResp.StatusCode != http.StatusOK && fbResp.StatusCode != http.StatusAccepted && fbResp.StatusCode != http.StatusNoContent {
		fbBody, _ := io.ReadAll(io.LimitReader(fbResp.Body, 512))
		return fmt.Errorf("opencode permission reply fallback %d: %s", fbResp.StatusCode, strings.TrimSpace(string(fbBody)))
	}
	return nil
}

// StreamEvents reads OpenCode SSE frames from /event, falling back to /global/event on 404/405.
func (c *opencodeHTTPClient) StreamEvents(ctx context.Context, onEvent func(opencodeSSEEvent)) error {
	streamClient := &http.Client{Transport: c.HTTP.Transport}
	for i, path := range []string{"/event", "/global/event"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "text/event-stream")
		resp, err := streamClient.Do(req)
		if err != nil {
			return err
		}
		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && i == 0 {
			resp.Body.Close()
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("opencode SSE %s: status %d", path, resp.StatusCode)
		}
		return parseOpencodeSSE(ctx, resp.Body, onEvent)
	}
	return errors.New("opencode SSE endpoint not available")
}

// parseOpencodeSSE decodes both direct /event frames and wrapped /global/event frames.
func parseOpencodeSSE(ctx context.Context, r io.Reader, onEvent func(opencodeSSEEvent)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = nil
		if raw == "" {
			return
		}
		var env struct {
			Type       string         `json:"type"`
			Directory  string         `json:"directory"`
			Properties map[string]any `json:"properties"`
			Payload    *struct {
				Type       string         `json:"type"`
				Properties map[string]any `json:"properties"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(raw), &env) != nil {
			return
		}
		ev := opencodeSSEEvent{Type: env.Type, Directory: env.Directory, Properties: env.Properties}
		if ev.Type == "" && env.Payload != nil {
			ev.Type = env.Payload.Type
			ev.Properties = env.Payload.Properties
		}
		if ev.Type != "" && onEvent != nil {
			onEvent(ev)
		}
	}
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimPrefix(v, " "))
		}
	}
	flush()
	return sc.Err()
}

type opencodeHTTPServer struct {
	BaseURL  string
	Pid      int
	Client   *opencodeHTTPClient
	Cancel   context.CancelFunc
	Sessions map[string]bool
}

type opencodeHTTPManager struct {
	mu        sync.Mutex
	servers   map[string]*opencodeHTTPServer
	bySession map[string]*opencodeHTTPServer
	perms     map[string]opencodeHTTPPermission
	store     *Store
	http      *http.Client
}

func newOpencodeHTTPManager() *opencodeHTTPManager {
	return &opencodeHTTPManager{
		servers:   map[string]*opencodeHTTPServer{},
		bySession: map[string]*opencodeHTTPServer{},
		perms:     map[string]opencodeHTTPPermission{},
		http:      &http.Client{Timeout: 5 * time.Second},
	}
}

var (
	opencodeHTTP          = newOpencodeHTTPManager()
	opencodeListProcsFn   = listOpencodeHTTPProcs
	opencodeListenPortsFn = findLocalListenPorts
)

func opencodeRawID(id string) string {
	tool, raw := splitAgentID(id)
	if tool == ToolOpencode || tool == "" {
		return raw
	}
	return ""
}

func (m *opencodeHTTPManager) SetStore(s *Store) {
	m.mu.Lock()
	m.store = s
	m.mu.Unlock()
}

func (m *opencodeHTTPManager) Active(id string) bool {
	raw := opencodeRawID(id)
	if raw == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bySession[raw] != nil
}

func (m *opencodeHTTPManager) Send(id, text string) error {
	raw := opencodeRawID(id)
	if raw == "" {
		return errOpencodeHTTPNotActive
	}
	m.mu.Lock()
	srv := m.bySession[raw]
	m.mu.Unlock()
	if srv == nil {
		return errOpencodeHTTPNotActive
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Client.SendPrompt(ctx, raw, text)
}

func (m *opencodeHTTPManager) ReplyPermission(id, permissionID, decision, message string) error {
	raw := opencodeRawID(id)
	if raw == "" {
		return errOpencodeHTTPNotActive
	}
	m.mu.Lock()
	srv := m.bySession[raw]
	m.mu.Unlock()
	if srv == nil {
		return errOpencodeHTTPNotActive
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Client.ReplyPermission(ctx, raw, permissionID, decision, message)
}

func (m *opencodeHTTPManager) AttachServer(baseURL string, pid int, sessions []opencodeHTTPSessionInfo) *opencodeHTTPServer {
	baseURL = strings.TrimRight(baseURL, "/")
	m.mu.Lock()
	srv := m.servers[baseURL]
	started := false
	if srv == nil {
		ctx, cancel := context.WithCancel(context.Background())
		srv = &opencodeHTTPServer{
			BaseURL:  baseURL,
			Pid:      pid,
			Client:   newOpencodeHTTPClient(baseURL, m.http),
			Cancel:   cancel,
			Sessions: map[string]bool{},
		}
		m.servers[baseURL] = srv
		started = true
		go m.followServer(ctx, srv)
	}
	for _, s := range sessions {
		if s.ID == "" {
			continue
		}
		srv.Sessions[s.ID] = true
		m.bySession[s.ID] = srv
	}
	st := m.store
	m.mu.Unlock()
	if st != nil {
		for _, s := range sessions {
			if s.ID == "" {
				continue
			}
			in := UpsertInput{
				Tool: ToolOpencode, SessionID: s.ID,
				Cwd: s.Directory, HasCwd: s.Directory != "",
				Pid: pid, HasPid: pid > 0,
				EventKind: "http-discover",
			}
			if s.Title != "" && !opencodeDefaultTitle(s.Title) {
				in.Title, in.HasTitle = s.Title, true
			}
			st.Upsert(in)
		}
	}
	_ = started
	return srv
}

func (m *opencodeHTTPManager) DetachServer(baseURL string) {
	baseURL = strings.TrimRight(baseURL, "/")
	m.mu.Lock()
	srv, ok := m.servers[baseURL]
	if ok {
		delete(m.servers, baseURL)
		for sid := range srv.Sessions {
			if m.bySession[sid] == srv {
				delete(m.bySession, sid)
			}
		}
		if srv.Cancel != nil {
			srv.Cancel()
		}
	}
	m.mu.Unlock()
}

const (
	opencodeSSEMinBackoff  = 250 * time.Millisecond
	opencodeSSEMaxBackoff  = 5 * time.Second
	opencodeSSEMaxFailures = 3
)

func (m *opencodeHTTPManager) removeServerIfMatch(srv *opencodeHTTPServer) {
	m.mu.Lock()
	if m.servers[srv.BaseURL] == srv {
		delete(m.servers, srv.BaseURL)
		for sid := range srv.Sessions {
			if m.bySession[sid] == srv {
				delete(m.bySession, sid)
			}
		}
	}
	m.mu.Unlock()
}

func (m *opencodeHTTPManager) followServer(ctx context.Context, srv *opencodeHTTPServer) {
	defer m.removeServerIfMatch(srv)
	backoff := opencodeSSEMinBackoff
	consecErrs := 0
	for ctx.Err() == nil {
		gotEvent := false
		err := srv.Client.StreamEvents(ctx, func(ev opencodeSSEEvent) {
			gotEvent = true
			backoff = opencodeSSEMinBackoff
			consecErrs = 0
			m.HandleEvent(srv, ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			consecErrs = 0
		} else {
			consecErrs++
			if consecErrs >= opencodeSSEMaxFailures {
				probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				_, ok := srv.Client.Probe(probeCtx)
				cancel()
				if !ok {
					return
				}
			}
		}
		wait := backoff
		if !gotEvent {
			backoff = min(backoff*2, opencodeSSEMaxBackoff)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func ocPropStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func ocEventSessionID(ev opencodeSSEEvent) string {
	if s := ocPropStr(ev.Properties, "sessionID", "sessionId"); s != "" {
		return s
	}
	if info, ok := ev.Properties["info"].(map[string]any); ok {
		if s := ocPropStr(info, "sessionID", "sessionId"); s != "" {
			return s
		}
		if strings.HasPrefix(ev.Type, "session.") {
			if s := ocPropStr(info, "id"); s != "" {
				return s
			}
		}
	}
	if part, ok := ev.Properties["part"].(map[string]any); ok {
		if s := ocPropStr(part, "sessionID", "sessionId"); s != "" {
			return s
		}
	}
	return ""
}

func (m *opencodeHTTPManager) HandleEvent(srv *opencodeHTTPServer, ev opencodeSSEEvent) {
	sessionID := ocEventSessionID(ev)
	m.mu.Lock()
	if sessionID != "" && srv != nil {
		srv.Sessions[sessionID] = true
		m.bySession[sessionID] = srv
	}
	st := m.store
	m.mu.Unlock()

	if sessionID == "" {
		return
	}
	switch ev.Type {
	case "session.created", "session.updated":
		info, _ := ev.Properties["info"].(map[string]any)
		dir := firstOf(ocPropStr(info, "directory"), ev.Directory)
		title := ocPropStr(info, "title")
		if st != nil {
			in := UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				Cwd: dir, HasCwd: dir != "",
				EventKind: ev.Type,
			}
			if title != "" && !opencodeDefaultTitle(title) {
				in.Title, in.HasTitle = title, true
			}
			st.Upsert(in)
		}
	case "session.status":
		status, _ := ev.Properties["status"].(map[string]any)
		kind := ocPropStr(status, "type")
		if st != nil {
			switch kind {
			case "busy", "running", "retry":
				st.SetState(ToolOpencode, sessionID, StateRunning, "")
			case "idle":
				st.SetState(ToolOpencode, sessionID, StateAwaitingInput, "")
			}
		}
	case "session.idle":
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingInput, "")
		}
	case "message.updated", "message.part.updated":
		if st != nil {
			st.Upsert(UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				State: StateRunning, HasState: true,
				EventKind: "sse",
			})
		}
	case "permission.updated", "permission.asked":
		permID := ocPropStr(ev.Properties, "id", "permissionID", "requestID")
		title := firstOf(ocPropStr(ev.Properties, "title", "permission", "type"), "OpenCode permission required")
		if permID != "" {
			m.mu.Lock()
			m.perms[permID] = opencodeHTTPPermission{ID: permID, SessionID: sessionID, Title: title}
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingPermission, title)
		}
	case "permission.replied":
		permID := ocPropStr(ev.Properties, "permissionID", "requestID", "id")
		if permID != "" {
			m.mu.Lock()
			delete(m.perms, permID)
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateRunning, "")
		}
	}
}

func (m *opencodeHTTPManager) Scan() {
	procs := opencodeListProcsFn()
	live := map[string]bool{}
	for _, p := range procs {
		ports := opencodeListenPortsFn(p.Pid)
		if p.PortHint > 0 {
			has := false
			for _, pt := range ports {
				if pt == p.PortHint {
					has = true
					break
				}
			}
			if !has {
				ports = append(ports, p.PortHint)
			}
		}
		for _, port := range ports {
			baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
			if live[baseURL] {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			sessions, ok := newOpencodeHTTPClient(baseURL, m.http).Probe(ctx)
			cancel()
			if !ok {
				continue
			}
			live[baseURL] = true
			m.AttachServer(baseURL, p.Pid, sessions)
		}
	}
	m.mu.Lock()
	var stale []string
	for u := range m.servers {
		if !live[u] {
			stale = append(stale, u)
		}
	}
	m.mu.Unlock()
	for _, u := range stale {
		m.DetachServer(u)
	}
}

func parseOpencodeProcLine(line string) (opencodeHTTPProc, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return opencodeHTTPProc{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return opencodeHTTPProc{}, false
	}
	args := fields[1:]
	isOpencode := false
	for i := 0; i < min(len(args), 3); i++ {
		if filepath.Base(args[i]) == "opencode" {
			isOpencode = true
			break
		}
	}
	if !isOpencode {
		return opencodeHTTPProc{}, false
	}
	hasHTTPFlag := false
	portHint := 0
	for i, a := range args {
		switch {
		case a == "serve" || a == "web":
			hasHTTPFlag = true
		case a == "--port" && i+1 < len(args):
			hasHTTPFlag = true
			if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 && n <= 65535 {
				portHint = n
			}
		case strings.HasPrefix(a, "--port="):
			hasHTTPFlag = true
			if n, err := strconv.Atoi(strings.TrimPrefix(a, "--port=")); err == nil && n > 0 && n <= 65535 {
				portHint = n
			}
		}
	}
	if !hasHTTPFlag {
		return opencodeHTTPProc{}, false
	}
	return opencodeHTTPProc{Pid: pid, Cmd: strings.Join(args, " "), PortHint: portHint}, true
}

func listOpencodeHTTPProcs() []opencodeHTTPProc {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var res []opencodeHTTPProc
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := parseOpencodeProcLine(line); ok {
			res = append(res, p)
		}
	}
	return res
}

func parseListenPorts(lsofOut string) []int {
	seen := map[int]bool{}
	var ports []int
	for _, line := range strings.Split(lsofOut, "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		addr := strings.TrimPrefix(line, "n")
		idx := strings.LastIndexByte(addr, ':')
		if idx < 0 {
			continue
		}
		host := strings.TrimSpace(addr[:idx])
		if host != "127.0.0.1" && host != "[::1]" && host != "localhost" && host != "*" {
			continue
		}
		p, err := strconv.Atoi(strings.TrimSpace(addr[idx+1:]))
		if err != nil || p <= 0 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		ports = append(ports, p)
	}
	return ports
}

func findLocalListenPorts(pid int) []int {
	out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN", "-Fn").Output()
	if err != nil {
		return nil
	}
	return parseListenPorts(string(out))
}

func startOpencodeHTTPAdapter(s *Store) {
	opencodeHTTP.SetStore(s)
	go func() {
		opencodeHTTP.Scan()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for range t.C {
			opencodeHTTP.Scan()
		}
	}()
}
