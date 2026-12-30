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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Direct Unix-socket client for Cursor's desktopBridge and probe for agent-host-daemon.

var errNoCursorDesktopBridge = errors.New("no active Cursor desktopBridge descriptor")

var cursorAppBundleCandidates = []string{
	"/Applications/Grok Build.app",
	"/Applications/Cursor.app",
}

type cursorDesktopBridgeDescriptor struct {
	ProtocolVersion int    `json:"protocolVersion"`
	PID             int    `json:"pid"`
	SocketPath      string `json:"socketPath"`
	Token           string `json:"token"`
	AppName         string `json:"appName"`
	AppVersion      string `json:"appVersion"`
	UserDataDir     string `json:"userDataDir"`
	CreatedAt       int64  `json:"createdAt"`
	Path            string `json:"-"`
}

type cursorBridgeThread struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Source        string `json:"source"`
	Status        string `json:"status"`
	LastUpdatedAt int64  `json:"lastUpdatedAt"`
	WindowID      int    `json:"windowId"`
}

type cursorBridgeSendResult struct {
	Status      string `json:"status"`
	ThreadID    string `json:"threadId,omitempty"`
	WindowID    int    `json:"windowId,omitempty"`
	ThreadTitle string `json:"threadTitle,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Message     string `json:"message,omitempty"`
}

type cursorAgentHostDaemonInfo struct {
	SocketPath string         `json:"socketPath"`
	MetaPath   string         `json:"metaPath,omitempty"`
	PID        int            `json:"pid,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

func cursorDesktopBridgeDir() string {
	if v := strings.TrimSpace(os.Getenv("CURSOR_DESKTOP_BRIDGE_DIR")); v != "" {
		return v
	}
	return filepath.Join(homeDir(), ".cursor", "desktop-bridge")
}

// cursorBridgePIDAlive verifies a descriptor PID is live and owned by the current user.
func cursorBridgePIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func cursorOwnedByCurrentUser(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st != nil && st.Uid == uint32(os.Getuid())
}

func cursorBridgeDirTrusted(dir string, requirePrivate bool) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !cursorOwnedByCurrentUser(fi) {
		return false
	}
	if requirePrivate {
		return fi.Mode().Perm()&0o077 == 0
	}
	return fi.Mode().Perm()&0o022 == 0
}

func cursorBridgeSocketTrusted(socketPath string) bool {
	raw := strings.TrimSpace(socketPath)
	if raw == "" {
		return false
	}
	p := filepath.Clean(raw)
	if !filepath.IsAbs(p) || !cursorBridgeDirTrusted(filepath.Dir(p), true) {
		return false
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	return cursorOwnedByCurrentUser(fi)
}

func cursorBridgeAppSupported(appName string) bool {
	s := strings.ToLower(strings.TrimSpace(appName))
	if s == "" {
		return true
	}
	return s == "cursor" || strings.HasPrefix(s, "cursor ") ||
		s == "grok build" || strings.HasPrefix(s, "grok build ")
}

func readCursorBridgeDescriptor(path string) (cursorDesktopBridgeDescriptor, bool) {
	rawPath := strings.TrimSpace(path)
	if rawPath == "" {
		return cursorDesktopBridgeDescriptor{}, false
	}
	cleanPath := filepath.Clean(rawPath)
	if !cursorBridgeDirTrusted(filepath.Dir(cleanPath), false) {
		return cursorDesktopBridgeDescriptor{}, false
	}
	fi, err := os.Lstat(cleanPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return cursorDesktopBridgeDescriptor{}, false
	}
	if !cursorOwnedByCurrentUser(fi) || fi.Mode().Perm()&0o022 != 0 {
		return cursorDesktopBridgeDescriptor{}, false
	}
	f, err := os.OpenFile(cleanPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return cursorDesktopBridgeDescriptor{}, false
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil || !os.SameFile(fi, ffi) || !ffi.Mode().IsRegular() || !cursorOwnedByCurrentUser(ffi) || ffi.Mode().Perm()&0o022 != 0 {
		return cursorDesktopBridgeDescriptor{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil || len(raw) == 0 {
		return cursorDesktopBridgeDescriptor{}, false
	}
	var d cursorDesktopBridgeDescriptor
	if json.Unmarshal(raw, &d) != nil {
		return cursorDesktopBridgeDescriptor{}, false
	}
	if d.ProtocolVersion != 1 || !cursorBridgePIDAlive(d.PID) {
		return cursorDesktopBridgeDescriptor{}, false
	}
	d.SocketPath = strings.TrimSpace(d.SocketPath)
	d.Token = strings.TrimSpace(d.Token)
	if d.SocketPath == "" || d.Token == "" || !cursorBridgeAppSupported(d.AppName) {
		return cursorDesktopBridgeDescriptor{}, false
	}
	d.SocketPath = filepath.Clean(d.SocketPath)
	if !cursorBridgeSocketTrusted(d.SocketPath) {
		return cursorDesktopBridgeDescriptor{}, false
	}
	d.Path = cleanPath
	return d, true
}

func cursorDesktopBridgeDescriptors() []cursorDesktopBridgeDescriptor {
	matches, _ := filepath.Glob(filepath.Join(cursorDesktopBridgeDir(), "*.json"))
	var out []cursorDesktopBridgeDescriptor
	for _, p := range matches {
		if d, ok := readCursorBridgeDescriptor(p); ok {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func cursorUnixHTTPClient(socketPath string, timeout time.Duration) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialTimeout := min(timeout, 2*time.Second)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, tr
}

func cursorDesktopBridgePost(ctx context.Context, desc cursorDesktopBridgeDescriptor, payload any, out any) error {
	if !cursorBridgeSocketTrusted(desc.SocketPath) {
		return errors.New("desktopBridge socket failed trust checks")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+desc.Token)

	timeout := 10 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 {
			timeout = rem
		}
	}
	client, tr := cursorUnixHTTPClient(desc.SocketPath, timeout)
	defer tr.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var errObj struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(respBody, &errObj)
		msg := firstOf(errObj.Message, errObj.Error, strings.TrimSpace(string(respBody)))
		return fmt.Errorf("desktopBridge HTTP %d: %s", resp.StatusCode, clipString(msg, 200))
	}
	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("desktopBridge invalid json: %w", err)
		}
	}
	return nil
}

// cursorDesktopBridgeListThreads queries all active desktopBridge instances for open threads.
func cursorDesktopBridgeListThreads(ctx context.Context) ([]cursorBridgeThread, error) {
	descs := cursorDesktopBridgeDescriptors()
	if len(descs) == 0 {
		return nil, errNoCursorDesktopBridge
	}
	byID := map[string]cursorBridgeThread{}
	var order []string
	var lastErr error
	anyOK := false
	for _, d := range descs {
		var res struct {
			Threads []cursorBridgeThread `json:"threads"`
		}
		if err := cursorDesktopBridgePost(ctx, d, map[string]any{"type": "listThreads"}, &res); err != nil {
			lastErr = err
			continue
		}
		anyOK = true
		for _, th := range res.Threads {
			if th.ID == "" {
				continue
			}
			prev, exists := byID[th.ID]
			if !exists {
				order = append(order, th.ID)
				byID[th.ID] = th
			} else if th.LastUpdatedAt > prev.LastUpdatedAt {
				byID[th.ID] = th
			}
		}
	}
	if !anyOK && lastErr != nil {
		return nil, lastErr
	}
	out := make([]cursorBridgeThread, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nil
}

// cursorDesktopBridgeSend posts a sendMessage request directly over the desktopBridge Unix socket.
func cursorDesktopBridgeSend(ctx context.Context, threadID, text string, force bool) (cursorBridgeSendResult, error) {
	descs := cursorDesktopBridgeDescriptors()
	if len(descs) == 0 {
		return cursorBridgeSendResult{}, errNoCursorDesktopBridge
	}
	req := map[string]any{
		"type":     "sendMessage",
		"threadId": threadID,
		"text":     text,
		"force":    force,
	}
	owner := 0
	if len(descs) > 1 {
		owner = -1
		for i, d := range descs {
			var list struct {
				Threads []cursorBridgeThread `json:"threads"`
			}
			if err := cursorDesktopBridgePost(ctx, d, map[string]any{"type": "listThreads"}, &list); err != nil {
				return cursorBridgeSendResult{}, errors.New("could not verify the Cursor thread owner")
			}
			for _, th := range list.Threads {
				if th.ID == threadID {
					if owner >= 0 {
						return cursorBridgeSendResult{}, errors.New("multiple Cursor windows own this thread")
					}
					owner = i
					break
				}
			}
		}
		if owner < 0 {
			return cursorBridgeSendResult{Status: "unknown-thread"}, nil
		}
	}
	var res cursorBridgeSendResult
	if err := cursorDesktopBridgePost(ctx, descs[owner], req, &res); err != nil {
		return cursorBridgeSendResult{}, errors.New("Cursor delivery unknown. Check the thread before sending again")
	}
	return res, nil
}

// cursorInstalledAppBundles returns installed Cursor or Grok Build macOS app bundles.
func cursorInstalledAppBundles() []string {
	var out []string
	for _, p := range cursorAppBundleCandidates {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

// cursorDesktopAppBundlePath selects the active bridge app bundle or first installed bundle.
func cursorDesktopAppBundlePath() string {
	for _, d := range cursorDesktopBridgeDescriptors() {
		lower := strings.ToLower(strings.TrimSpace(d.AppName))
		if strings.HasPrefix(lower, "grok build") {
			if fi, err := os.Stat("/Applications/Grok Build.app"); err == nil && fi.IsDir() {
				return "/Applications/Grok Build.app"
			}
		}
		if strings.HasPrefix(lower, "cursor") {
			if fi, err := os.Stat("/Applications/Cursor.app"); err == nil && fi.IsDir() {
				return "/Applications/Cursor.app"
			}
		}
	}
	if bundles := cursorInstalledAppBundles(); len(bundles) > 0 {
		return bundles[0]
	}
	return ""
}

// cursorAgentHostDaemonSocket probes local agent-host-daemon Unix sockets and validates daemon.json metadata.
func cursorAgentHostDaemonSocket() (cursorAgentHostDaemonInfo, bool) {
	home := homeDir()
	dirs := []string{
		filepath.Join(home, ".grok", "agent-host-daemon"),
		filepath.Join(home, ".molten-glass"),
		filepath.Join(home, ".cursor-agents"),
	}
	for _, dir := range dirs {
		if !cursorBridgeDirTrusted(dir, false) {
			continue
		}
		sockPath := filepath.Join(dir, "daemon.sock")
		fi, err := os.Lstat(sockPath)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 || !cursorOwnedByCurrentUser(fi) {
			continue
		}
		info := cursorAgentHostDaemonInfo{SocketPath: sockPath}
		metaPath := filepath.Join(dir, "daemon.json")
		if mfi, err := os.Lstat(metaPath); err == nil {
			if mfi.Mode()&os.ModeSymlink != 0 || !mfi.Mode().IsRegular() || !cursorOwnedByCurrentUser(mfi) || mfi.Mode().Perm()&0o022 != 0 {
				continue
			}
			f, err := os.OpenFile(metaPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				continue
			}
			raw, rerr := io.ReadAll(io.LimitReader(f, 1<<20))
			_ = f.Close()
			if rerr == nil && len(raw) > 0 {
				var meta map[string]any
				if json.Unmarshal(raw, &meta) == nil {
					info.MetaPath = metaPath
					info.Metadata = meta
					if pf, ok := meta["pid"].(float64); ok && int(pf) > 0 {
						info.PID = int(pf)
						if !cursorBridgePIDAlive(info.PID) {
							continue
						}
					}
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			continue
		}
		conn, err := net.DialTimeout("unix", sockPath, 150*time.Millisecond)
		if err != nil {
			continue
		}
		_ = conn.Close()
		return info, true
	}
	return cursorAgentHostDaemonInfo{}, false
}

func cursorAgentHostDaemonAvailable() bool {
	_, ok := cursorAgentHostDaemonSocket()
	return ok
}

// cursorAgentHostRPC sends a unary Connect-RPC JSON POST over an agent-host-daemon Unix socket.
func cursorAgentHostRPC(ctx context.Context, socketPath, procedure string, reqBody any, respOut any) error {
	if strings.TrimSpace(socketPath) == "" {
		info, ok := cursorAgentHostDaemonSocket()
		if !ok {
			return errors.New("no active agent-host-daemon socket")
		}
		socketPath = info.SocketPath
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	if reqBody == nil {
		reqBody = map[string]any{}
	}
	service := cursorDaemonAgentHostService
	method := strings.TrimPrefix(strings.TrimSpace(procedure), "/")
	if idx := strings.LastIndexByte(method, '/'); idx > 0 {
		service = method[:idx]
		method = method[idx+1:]
	}
	client := NewCursorDaemonClient(socketPath,
		WithCursorDaemonProtocolMode(CursorDaemonProtocolAuto),
		WithCursorDaemonUnaryTimeout(10*time.Second),
	)
	defer client.Close()
	return client.CallUnaryService(ctx, service, method, reqBody, respOut)
}

func cursorAgentHostGetDaemonInfo(ctx context.Context, socketPath string) (map[string]any, error) {
	var out map[string]any
	err := cursorAgentHostRPC(ctx, socketPath, "agent.v1.AgentHostService/GetDaemonInfo", map[string]any{
		"expectedApiSchemaRevision": "1",
		"allowNewerSchema":          true,
		"desiredLocalLoopEnabled":   true,
	}, &out)
	var rpcErr *CursorDaemonRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == CursorDaemonCodeFailedPrecondition {
		out = nil
		err = cursorAgentHostRPC(ctx, socketPath, "agent.v1.AgentHostService/GetDaemonInfo", map[string]any{
			"expectedApiSchemaRevision": "1",
			"allowNewerSchema":          true,
			"desiredLocalLoopEnabled":   false,
		}, &out)
	}
	return out, err
}

func cursorAgentHostListSessions(ctx context.Context, socketPath string) (map[string]any, error) {
	var out map[string]any
	err := cursorAgentHostRPC(ctx, socketPath, "agent.v1.AgentHostService/ListSessions", map[string]any{
		"allWorkspaces":   true,
		"includeChildren": true,
	}, &out)
	return out, err
}
