package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type probeRecord struct {
	Status string `json:"status"` // verified, denied, limited, error
	At     int64  `json:"at"`
	Note   string `json:"note,omitempty"`
}

var (
	probeMu       sync.Mutex
	probeBusy     = map[string]bool{}
	probeCooldown = 30 * time.Second
	probeRun      = runProbeCmd // tests replace it
)

func probeFile() string { return filepath.Join(stateDir(), "models-learned.json") }

func probeKey(agent, login, model string) string { return agent + "|" + login + "|" + model }

func loadProbes() map[string]probeRecord {
	m := map[string]probeRecord{}
	if b, err := os.ReadFile(probeFile()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func saveProbe(key string, r probeRecord) {
	probeMu.Lock()
	defer probeMu.Unlock()
	m := loadProbes()
	m[key] = r
	if b, err := json.MarshalIndent(m, "", "  "); err == nil {
		_ = os.MkdirAll(stateDir(), 0o755)
		_ = os.WriteFile(probeFile(), b, 0o600)
	}
}

var (
	probeDeniedText  = []string{"issue with the selected model", "may not exist or you may not have access", "unrecognized_model", "model_not_found", "unknown model", "invalid model", "not have access to the model"}
	probeLimitedText = []string{"usage limit", "rate limit", "rate_limit", "limit reached", "too many requests", "overloaded", "quota", "429"}
)

// classifyProbe turns the result of one probe call into verified, denied, limited or error.
func classifyProbe(exit int, out string, timedOut bool) (status, note string) {
	low := strings.ToLower(out)
	note = clipString(strings.TrimSpace(firstLine(strings.TrimSpace(out))), 160)
	switch {
	case timedOut:
		return "error", "timed out"
	case exit == 0 && !containsAny(low, probeLimitedText):
		return "verified", ""
	case containsAny(low, probeDeniedText):
		return "denied", note
	case containsAny(low, probeLimitedText):
		return "limited", note
	}
	return "error", note
}

func containsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

func runProbeCmd(bin string, args, env []string, dir string, timeout time.Duration) (int, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = dir, env
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ctx.Err() != nil {
		return -1, buf.String(), true
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), buf.String(), false
		}
		return -1, err.Error(), false
	}
	return 0, buf.String(), false
}

type probeRequest struct {
	Agent   string `json:"agent"`
	Profile string `json:"profile"`
	Model   string `json:"model"`
}

type probeError struct {
	code int
	msg  string
}

func (e *probeError) Error() string { return e.msg }

// probeModel runs one minimal Claude call with a model under a login and stores the result.
func probeModel(in probeRequest) (map[string]any, error) {
	if in.Agent != "claude" {
		return nil, &probeError{400, "probe is available for claude only"}
	}
	if !claudeModelOK(in.Model) {
		return nil, &probeError{400, "model has characters that are not allowed"}
	}
	var prof *claudeProfile
	for _, p := range claudeProfiles() {
		if p.Name == in.Profile || (in.Profile == "default" && p.Name == "") {
			p := p
			prof = &p
			break
		}
	}
	if prof == nil {
		return nil, &probeError{400, "unknown profile"}
	}
	login := prof.Name
	if login == "" {
		login = "default"
	}
	key := probeKey(in.Agent, login, in.Model)
	probeMu.Lock()
	if probeBusy[in.Agent+"|"+login] {
		probeMu.Unlock()
		return nil, &probeError{429, "a probe is already running for this login"}
	}
	if r, ok := loadProbes()[key]; ok && time.Since(time.UnixMilli(r.At)) < probeCooldown {
		probeMu.Unlock()
		return nil, &probeError{429, "this model was checked a moment ago; try again later"}
	}
	probeBusy[in.Agent+"|"+login] = true
	probeMu.Unlock()
	defer func() { probeMu.Lock(); delete(probeBusy, in.Agent+"|"+login); probeMu.Unlock() }()

	dir, err := os.MkdirTemp("", "am-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	bin := claudeBinary()
	env := binPathEnv(os.Environ(), bin)
	if env == nil {
		env = os.Environ()
	}
	if prof.Name != "" {
		env = append(append([]string{}, env...), "CLAUDE_CONFIG_DIR="+prof.Dir)
	}
	exit, out, timedOut := probeRun(bin, []string{"-p", "Reply with ok", "--model", in.Model, "--tools", "", "--max-turns", "1", "--no-session-persistence", "--output-format", "text"}, env, dir, 60*time.Second)
	st, note := classifyProbe(exit, out, timedOut)
	rec := probeRecord{Status: st, At: time.Now().UnixMilli(), Note: note}
	saveProbe(key, rec)
	claudeModelCache.Delete(prof.Dir)
	return map[string]any{"agent": in.Agent, "profile": login, "model": in.Model, "status": st, "at": rec.At, "note": note}, nil
}

func modelProbeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/models/probe", func(w http.ResponseWriter, r *http.Request) {
		var in probeRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
			writeJSONStatus(w, 400, map[string]string{"error": "bad request body"})
			return
		}
		res, err := probeModel(in)
		if err != nil {
			code := 500
			if pe, ok := err.(*probeError); ok {
				code = pe.code
			}
			writeJSONStatus(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, res)
	})
}
