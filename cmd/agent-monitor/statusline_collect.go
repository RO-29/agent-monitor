package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	statuslineCmd      = "statusline-collect" // `agent-monitor statusline-collect [--chain <command>]`
	statuslineChainMax = 3 * time.Second
	statuslineThrottle = 3 * time.Second
	statuslineSubdir   = "statusline"
)

var statuslineKeyRe = regexp.MustCompile(`[^a-z0-9._-]+`)

// statuslineKey names the per-login file of a Claude config dir; "" and the home default share "default".
func statuslineKey(home, dir string) string {
	def := filepath.Join(home, ".claude")
	if dir == "" || realPath(dir) == realPath(def) {
		return "default"
	}
	rp := realPath(dir)
	sum := sha1.Sum([]byte(rp))
	name := strings.Trim(statuslineKeyRe.ReplaceAllString(strings.ToLower(filepath.Base(rp)), "-"), "-.")
	if name == "" {
		name = "dir"
	}
	return name + "-" + hex.EncodeToString(sum[:3])
}

func statuslineFile(stateRoot, home, dir string) string {
	return filepath.Join(stateRoot, statuslineSubdir, statuslineKey(home, dir)+".json")
}

type slWindow struct {
	UsedPercentage *float64 `json:"used_percentage"`
	ResetsAt       float64  `json:"resets_at"`
}

// slSaved is the per-login file; updated_at and rate_limits match the third-party copy, so one reader serves both.
type slSaved struct {
	UpdatedAt   float64             `json:"updated_at"`
	ConfigDir   string              `json:"config_dir,omitempty"`
	SessionID   string              `json:"session_id,omitempty"`
	Model       string              `json:"model,omitempty"`
	ContextUsed *float64            `json:"context_used_percentage,omitempty"`
	RateLimits  map[string]slWindow `json:"rate_limits"`
}

// parseStatuslineInput reads the status line JSON Claude Code pipes in; every field is optional.
func parseStatuslineInput(b []byte) (in slSaved, display string, ok bool) {
	var raw struct {
		SessionID     string          `json:"session_id"`
		Model         json.RawMessage `json:"model"`
		ContextWindow struct {
			UsedPercentage *float64 `json:"used_percentage"`
		} `json:"context_window"`
		RateLimits map[string]json.RawMessage `json:"rate_limits"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return in, "", false
	}
	in.SessionID, in.ContextUsed = raw.SessionID, raw.ContextWindow.UsedPercentage
	var ms string
	var mo struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	}
	if json.Unmarshal(raw.Model, &ms) == nil {
		in.Model, display = ms, ms
	} else if json.Unmarshal(raw.Model, &mo) == nil {
		in.Model, display = mo.ID, mo.DisplayName
		if display == "" {
			display = mo.ID
		}
	}
	in.RateLimits = map[string]slWindow{}
	for _, k := range []string{"five_hour", "seven_day"} {
		var w slWindow
		if r, has := raw.RateLimits[k]; has && json.Unmarshal(r, &w) == nil && w.UsedPercentage != nil {
			in.RateLimits[k] = w
		}
	}
	return in, display, true
}

func statuslineCompact(in slSaved, display string) string {
	var parts []string
	if display != "" {
		parts = append(parts, display)
	}
	if in.ContextUsed != nil {
		parts = append(parts, fmt.Sprintf("ctx %.0f%%", *in.ContextUsed))
	}
	for _, s := range []struct{ k, l string }{{"five_hour", "5h"}, {"seven_day", "7d"}} {
		if w, ok := in.RateLimits[s.k]; ok {
			parts = append(parts, fmt.Sprintf("%s %.0f%%", s.l, *w.UsedPercentage))
		}
	}
	if len(parts) == 0 {
		return "agent-monitor: no status data"
	}
	return strings.Join(parts, " · ")
}

func writeStatuslineFile(path string, in slSaved) error {
	if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < statuslineThrottle {
		return nil
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".sl-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// runStatuslineCollect is the status line command: save the reading, print a line, never fail.
func runStatuslineCollect(args []string, stdin io.Reader, stdout io.Writer, now time.Time) int {
	chain := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--chain" {
			chain = args[i+1]
		}
	}
	payload, _ := io.ReadAll(io.LimitReader(stdin, 4<<20))
	in, display, ok := parseStatuslineInput(payload)
	if ok {
		in.UpdatedAt = float64(now.UnixMilli()) / 1000
		if in.SessionID != "" {
			recordStatuslineSession(stateDir(), in)
		}
		if len(in.RateLimits) > 0 {
			dir := os.Getenv("CLAUDE_CONFIG_DIR")
			in.ConfigDir = dir
			_ = writeStatuslineFile(statuslineFile(stateDir(), homeDir(), dir), in)
		}
	}
	if chain != "" {
		if out := runStatuslineChain(chain, payload); len(out) > 0 {
			_, _ = stdout.Write(out)
			return 0
		}
	}
	if !ok {
		in = slSaved{}
	}
	fmt.Fprintln(stdout, statuslineCompact(in, display))
	return 0
}

func runStatuslineChain(command string, payload []byte) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), statuslineChainMax)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.WaitDelay = 200 * time.Millisecond
	var out bytes.Buffer
	cmd.Stdout = &out
	_ = cmd.Run()
	return out.Bytes()
}

// statuslineDirHasCollector tells whether a config dir's settings.json already runs the collector.
func statuslineDirHasCollector(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	return err == nil && bytes.Contains(b, []byte(statuslineCmd))
}

// statusReading is one saved plan reading of a login and the file it came from.
type statusReading struct {
	at     int64 // ms
	path   string
	source string
	rl     map[string]slWindow
}

func readStatusFile(path, source string) *statusReading {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st slSaved
	if json.Unmarshal(b, &st) != nil {
		return nil
	}
	return &statusReading{at: int64(st.UpdatedAt * 1000), path: path, source: source, rl: st.RateLimits}
}

func newestStatus(rs ...*statusReading) *statusReading {
	var best *statusReading
	for _, r := range rs {
		if r != nil && (best == nil || r.at > best.at) {
			best = r
		}
	}
	return best
}

type statuslineSessionReading struct {
	SessionID      string   `json:"session_id,omitempty"`
	ContextUsedPct *float64 `json:"context_used_percentage,omitempty"`
	Model          string   `json:"model,omitempty"`
	UpdatedAt      float64  `json:"updated_at,omitempty"`
}

var statuslineSessions = struct {
	mu sync.Mutex
	m  map[string]statuslineSessionReading
}{m: map[string]statuslineSessionReading{}}

func statuslineSessionKey(sessionID string) string {
	sum := sha1.Sum([]byte(sessionID))
	return hex.EncodeToString(sum[:12])
}

func statuslineSessionFile(stateRoot, sessionID string) string {
	return filepath.Join(stateRoot, statuslineSubdir, "sessions", statuslineSessionKey(sessionID)+".json")
}

// recordStatuslineSession caches per-session context and model even when rate_limits is empty.
func recordStatuslineSession(stateRoot string, in slSaved) {
	sid := strings.TrimSpace(in.SessionID)
	if sid == "" || (in.ContextUsed == nil && strings.TrimSpace(in.Model) == "") {
		return
	}
	rec := statuslineSessionReading{
		SessionID: sid,
		Model:     strings.TrimSpace(in.Model),
		UpdatedAt: in.UpdatedAt,
	}
	if in.ContextUsed != nil {
		v := *in.ContextUsed
		rec.ContextUsedPct = &v
	}
	statuslineSessions.mu.Lock()
	if len(statuslineSessions.m) >= 512 {
		var oldestK string
		var oldestAt float64
		for k, v := range statuslineSessions.m {
			if oldestK == "" || v.UpdatedAt < oldestAt {
				oldestK, oldestAt = k, v.UpdatedAt
			}
		}
		if oldestK != "" {
			delete(statuslineSessions.m, oldestK)
		}
	}
	statuslineSessions.m[sid] = rec
	statuslineSessions.mu.Unlock()
	if stateRoot != "" {
		if b, err := json.Marshal(rec); err == nil {
			path := statuslineSessionFile(stateRoot, sid)
			if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
				_ = os.WriteFile(path, b, 0o600)
			}
		}
	}
}

func lookupStatuslineSession(sessionID string) (statuslineSessionReading, bool) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return statuslineSessionReading{}, false
	}
	statuslineSessions.mu.Lock()
	mem, hasMem := statuslineSessions.m[sid]
	statuslineSessions.mu.Unlock()
	var disk statuslineSessionReading
	hasDisk := false
	if b, err := os.ReadFile(statuslineSessionFile(stateDir(), sid)); err == nil {
		if json.Unmarshal(b, &disk) == nil && disk.SessionID == sid {
			hasDisk = true
		}
	}
	if hasMem && (!hasDisk || mem.UpdatedAt >= disk.UpdatedAt) {
		return mem, true
	}
	if hasDisk {
		return disk, true
	}
	return statuslineSessionReading{}, false
}
