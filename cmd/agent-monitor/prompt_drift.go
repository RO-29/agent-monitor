package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	driftQuiet    = 20 * time.Second
	driftRingSize = 50
	driftTitle    = "This agent may be waiting, but agent-monitor cannot read its prompt"
)

// DriftEvent is one screen that looks like a prompt while no detector matched it.
type DriftEvent struct {
	At           int64    `json:"at"` // unix millis
	Session      string   `json:"session"`
	Agent        string   `json:"agent"`
	AgentVersion string   `json:"agentVersion,omitempty"`
	Hash         string   `json:"hash"`
	Bottom       []string `json:"bottom"` // bottom 12 lines, token-like runs redacted
	cwd, title   string
}

type driftPane struct {
	hash     string
	since    time.Time
	reported map[string]bool
}

var drift = struct {
	sync.Mutex
	ring   []DriftEvent
	panes  map[string]*driftPane
	active map[string]DriftEvent
}{panes: map[string]*driftPane{}, active: map[string]DriftEvent{}}

var driftAlive = pidAlive

var (
	reDriftCue    = regexp.MustCompile(`(?i)\(y/n\)|\[y/n\]|\b(allow|deny|continue)\b|↑↓|↑/↓|\b(enter|esc)\b`)
	reDriftNum    = regexp.MustCompile(`^\s*[❯>›]?\s*[0-9]+[.)]\s+\S`)
	reDriftNoise  = regexp.MustCompile(`(?i)interrupt|shortcuts`)
	reDriftToken  = regexp.MustCompile(`[A-Za-z0-9+/=_\-]{32,}|\b[0-9a-fA-F]{24,}\b`)
	reDriftVerNum = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+)\b`)
)

// looksLikePrompt reports a prompt-like cue in the bottom 12 lines.
func looksLikePrompt(bottom []string) bool {
	prevNum := false
	for _, ln := range bottom {
		t := strings.TrimSpace(ln)
		num := reDriftNum.MatchString(ln)
		if num && prevNum {
			return true
		}
		prevNum = num
		if t == "" || isBoxRule(t) || reDriftNoise.MatchString(t) {
			continue
		}
		if strings.HasSuffix(t, "?") || reDriftCue.MatchString(t) {
			return true
		}
	}
	return false
}

// promptDetected is true when any existing detector reads the screen.
func promptDetected(content string) bool {
	return promptOrMenuOpen(content) || parsedPromptOpen(content) || reOtherPrompt.MatchString(lastLines(content, 12))
}

// observePromptDrift records a drift event once per pane and screen hash after the screen sat still for driftQuiet.
func observePromptDrift(sess *Session, content string, now time.Time) {
	sum := sha256.Sum256([]byte(strings.TrimRight(content, " \n")))
	hash := hex.EncodeToString(sum[:6])
	drift.Lock()
	defer drift.Unlock()
	p := drift.panes[sess.ID]
	if p == nil {
		p = &driftPane{reported: map[string]bool{}}
		drift.panes[sess.ID] = p
	}
	if p.hash != hash {
		p.hash, p.since = hash, now
		delete(drift.active, sess.ID)
		return
	}
	if now.Sub(p.since) < driftQuiet || p.reported[hash] || sess.State == StateAwaitingPermission || sessionEnded(sess.ID) || !driftAlive(sess.Pid) {
		return
	}
	bottom := strings.Split(lastLines(content, 12), "\n")
	if !looksLikePrompt(bottom) || promptDetected(content) {
		return
	}
	if len(p.reported) > 64 {
		p.reported = map[string]bool{}
	}
	p.reported[hash] = true
	for i := range bottom {
		bottom[i] = reDriftToken.ReplaceAllString(bottom[i], "[redacted]")
	}
	ev := DriftEvent{At: now.UnixMilli(), Session: sess.ID, Agent: string(sess.Tool), Hash: hash, Bottom: bottom,
		cwd: sess.Cwd, title: firstOf(sess.Title, firstLine(sess.FirstMessage))}
	if m := reDriftVerNum.FindStringSubmatch(content); m != nil {
		ev.AgentVersion = m[1]
	}
	drift.ring = append(drift.ring, ev)
	if len(drift.ring) > driftRingSize {
		drift.ring = drift.ring[len(drift.ring)-driftRingSize:]
	}
	drift.active[sess.ID] = ev
}

func driftEvents() []DriftEvent {
	drift.Lock()
	defer drift.Unlock()
	return append([]DriftEvent{}, drift.ring...)
}

// needsYouDrift lists open drift events as unanswerable "prompt" items, which every surface already draws with Open terminal.
func needsYouDrift() []NeedsYouItem {
	drift.Lock()
	defer drift.Unlock()
	var out []NeedsYouItem
	for id, ev := range drift.active {
		out = append(out, NeedsYouItem{Kind: "prompt", Key: "ud:" + id + ":" + ev.Hash, SessionID: id, Agent: ev.Agent, Cwd: ev.cwd,
			Title: driftTitle, At: ev.At, Message: clip(strings.Join(ev.Bottom, "\n"), 600),
			Why: "agent-monitor cannot read this prompt; answer it in the terminal"})
	}
	return out
}

// GET /api/prompt-drift: {events} for bug reports.
func registerPromptDriftRoute(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/prompt-drift", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"events": driftEvents()})
	})
}
