package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// No time cap on codex scan — the user wants full history. We track which
// rollout files we've already parsed in codexTailing so the periodic re-scan
// only opens new files. Scanning all 74-ish rollouts at startup costs ~few
// hundred ms for typical sizes; subsequent ticks are nearly free.
const (
	codexScanAge  = 365 * 24 * time.Hour
	codexTailAge  = 24 * time.Hour
	codexIdleDrop = 2 * time.Hour
)

var (
	codexMu          sync.Mutex
	codexTailing     = map[string]func(){}                          // file path -> closer
	codexSeeded      = map[string]int64{}                           // file path -> last seeded mtime (ns)
	codexTailMod     = map[string]time.Time{}                       // file path -> last seen mtime
	codexSessionMeta = map[string]struct{ SessionID, Cwd string }{} // file path -> meta
	codexApprovalRe  = regexp.MustCompile(`(?i)approval|approve|permission`)
)

func startCodexAdapter(s *Store) {
	root := filepath.Join(homeDir(), ".codex", "sessions")
	if !pathExists(root) {
		return
	}
	scan := func() {
		now := time.Now()
		cutoff := now.Add(-codexScanAge)
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() {
				return nil
			}
			name := info.Name()
			if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
				return nil
			}
			mod := info.ModTime()
			if mod.Before(cutoff) {
				return nil
			}
			codexSyncFile(s, path, mod, now)
			return nil
		})
		codexPruneIdle(now)
		codexApplyTitles(s)
	}
	scan()
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for range t.C {
			scan()
		}
	}()
}

// codexSyncFile seeds historical rollouts once and tails only active or newly-updated ones.
func codexSyncFile(s *Store, fp string, mod, now time.Time) {
	modNs := mod.UnixNano()
	codexMu.Lock()
	if _, live := codexTailing[fp]; live {
		codexTailMod[fp] = mod
		codexMu.Unlock()
		return
	}
	prevNs, seen := codexSeeded[fp]
	if seen && prevNs == modNs {
		codexMu.Unlock()
		return
	}
	codexSeeded[fp] = modNs
	wantTail := now.Sub(mod) <= codexTailAge || seen
	if wantTail {
		codexTailing[fp] = nil
		codexTailMod[fp] = mod
	}
	codexMu.Unlock()

	codexReadSessionMeta(s, fp)
	if !wantTail {
		return
	}
	closer := TailFile(fp, func(line string) { codexHandleLine(s, fp, line) })
	codexMu.Lock()
	codexTailing[fp] = closer
	codexMu.Unlock()
}

func codexPruneIdle(now time.Time) {
	codexMu.Lock()
	var stop []func()
	for fp, closer := range codexTailing {
		if closer == nil {
			continue
		}
		if mod, ok := codexTailMod[fp]; ok && now.Sub(mod) > codexIdleDrop {
			stop = append(stop, closer)
			delete(codexTailing, fp)
			delete(codexTailMod, fp)
		}
	}
	codexMu.Unlock()
	for _, fn := range stop {
		fn()
	}
}

func codexReadSessionMeta(s *Store, fp string) {
	// Rollout files have session_meta as the first line. Read just that line so
	// we know sessionId + cwd before tailing for new events.
	f, err := os.Open(fp)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	if sc.Scan() {
		codexHandleLine(s, fp, sc.Text())
	}
}

func codexHandleLine(s *Store, fp, line string) {
	var j map[string]any
	if err := json.Unmarshal([]byte(line), &j); err != nil {
		return
	}

	if j["type"] == "session_meta" {
		payload, _ := j["payload"].(map[string]any)
		if payload == nil {
			return
		}
		sessionID, _ := payload["id"].(string)
		cwd, _ := payload["cwd"].(string)
		if sessionID == "" {
			return
		}
		// Ignore copied parent session_meta lines that appear later in forked subagent rollouts.
		codexMu.Lock()
		if prev, ok := codexSessionMeta[fp]; ok && prev.SessionID != "" && prev.SessionID != sessionID {
			codexMu.Unlock()
			return
		}
		codexSessionMeta[fp] = struct{ SessionID, Cwd string }{sessionID, cwd}
		codexMu.Unlock()
		// Record parent_thread_id links (continuations + subagent spawns) so
		// threads and traces can use them before any trace is built.
		codexRecordLinks(sessionID, fp, payload, parseTimestamp(j["timestamp"]))
		// Classify state by the rollout file's mtime — otherwise every old
		// rollout we tail at startup gets seeded as "running" (since the
		// session_meta line triggers an upsert and decay only kicks in after
		// 5 minutes). Without this, three-month-old rollouts appear live.
		state := StateCompleted
		var startedAt int64
		if st, err := os.Stat(fp); err == nil {
			ageMs := time.Since(st.ModTime()).Milliseconds()
			state = ClassifyAge(ageMs)
			startedAt = st.ModTime().UnixMilli()
		}
		// session_meta carries the real start time; the file mtime is the END.
		metaTs := parseTimestamp(j["timestamp"])
		if metaTs == 0 {
			metaTs = parseTimestamp(payload["timestamp"])
		}
		in := UpsertInput{
			Tool: ToolCodex, SessionID: sessionID,
			Cwd: cwd, HasCwd: true,
			State: state, HasState: true,
			EventKind: "session_meta", EventText: "started in " + cwd,
			TranscriptPath: fp, HasTranscript: true,
		}
		if orig, _ := payload["originator"].(string); strings.Contains(strings.ToLower(orig), "desktop") {
			in.Entrypoint = "codex-desktop"
			in.HasEntrypoint = true
		} else if src, _ := payload["source"].(string); strings.EqualFold(src, "desktop") {
			in.Entrypoint = "codex-desktop"
			in.HasEntrypoint = true
		}
		// Hooks report the live state; a rollout first read after Stop must not reopen the session.
		if ex := s.Get(sid(ToolCodex, sessionID)); ex != nil && len(ex.RecentEvents) > 0 {
			in.HasState = false
		}
		if startedAt > 0 {
			in.StartedAtOverride = startedAt
			in.LastActivityAtOverride = startedAt
		}
		if metaTs > 0 {
			in.StartedAtOverride = metaTs
		}
		// Pull aggregates (token totals, tool histogram, files, first/last
		// message, title-fallback) from the rollout the same way we do for
		// Claude transcripts. A restart resumes from the saved position.
		if agg, err := seeds.codexSeed(fp); err == nil {
			t := agg.Tokens
			in.Tokens = &t
			in.ToolUsageDelta = agg.ToolUsage
			if agg.FirstMessage != "" {
				in.FirstMessage, in.HasFirst = agg.FirstMessage, true
			}
			if agg.LastMessage != "" {
				in.Message, in.HasMessage = agg.LastMessage, true
			}
			if agg.Mode != "" {
				in.Mode, in.HasMode = agg.Mode, true
			}
			if agg.Model != "" {
				in.Model, in.HasModel = agg.Model, true
			}
			in.FilesTouchedSet, in.HasFiles = len(agg.Files), true
			in.MessageCountSet, in.HasMessageCount = agg.MessageCount, true
		}
		codexTitleInput(s, &in)
		if in.Title == "" {
			if lbl := codexSubagentLabel(sessionID); lbl != "" {
				in.Title, in.HasTitle = lbl, true
			}
		}
		s.Upsert(in)
		return
	}

	codexMu.Lock()
	meta, ok := codexSessionMeta[fp]
	codexMu.Unlock()
	if !ok {
		return
	}

	base := UpsertInput{
		Tool: ToolCodex, SessionID: meta.SessionID,
		Cwd: meta.Cwd, HasCwd: true,
	}

	payload, _ := j["payload"].(map[string]any)
	innerType, _ := j["type"].(string)
	if payload != nil {
		if t, ok := payload["type"].(string); ok && t != "" {
			innerType = t
		}
	}

	// turn_context carries the model + approval policy — codex doesn't emit it
	// as an event_msg, so capture it here so the session shows which model it's
	// on (like Claude sessions do).
	if j["type"] == "turn_context" && payload != nil {
		in := base
		changed := false
		if m, ok := payload["model"].(string); ok && m != "" {
			in.Model, in.HasModel = m, true
			changed = true
		}
		if ap, ok := payload["approval_policy"].(string); ok && ap != "" {
			in.Mode, in.HasMode = ap, true
			changed = true
		}
		if changed {
			s.Upsert(in)
		}
		return
	}

	if j["type"] == "event_msg" && payload != nil {
		pType, _ := payload["type"].(string)
		// token_count → refresh aggregate tokens. Codex emits this every
		// turn, so live token totals stay current.
		if pType == "token_count" {
			if info, _ := payload["info"].(map[string]any); info != nil {
				if tot, _ := info["total_token_usage"].(map[string]any); tot != nil {
					var t TokenUsage
					if v, ok := tot["input_tokens"].(float64); ok {
						t.Input = int64(v)
					}
					if v, ok := tot["output_tokens"].(float64); ok {
						t.Output = int64(v)
					}
					if v, ok := tot["cached_input_tokens"].(float64); ok {
						t.CacheRead = int64(v)
					}
					in := base
					in.Tokens = &t
					in.EventKind, in.EventText = "token_count", ""
					s.Upsert(in)
					return
				}
			}
		}
		switch pType {
		case "task_started":
			in := base
			in.State, in.HasState = StateRunning, true
			in.EventKind, in.EventText = "task_started", ""
			s.Upsert(in)
			return
		case "task_complete":
			last, _ := payload["last_agent_message"].(string)
			last = clipString(last, 240)
			in := base
			in.State, in.HasState = StateAwaitingInput, true
			in.Message, in.HasMessage = last, true
			in.EventKind, in.EventText = "task_complete", last
			s.Upsert(in)
			return
		case "turn_aborted":
			reason, _ := payload["reason"].(string)
			if reason == "" {
				reason, _ = payload["message"].(string)
			}
			in := base
			in.State, in.HasState = StateAwaitingInput, true
			in.EventKind, in.EventText = "turn_aborted", clipString(reason, 240)
			s.Upsert(in)
			return
		case "user_message":
			txt, _ := payload["message"].(string)
			in := base
			in.State, in.HasState = StateRunning, true
			in.EventKind, in.EventText = "user_message", clipString(txt, 200)
			s.Upsert(in)
			return
		}
		if codexApprovalRe.MatchString(pType) {
			perm := ""
			if v, ok := payload["command"].(string); ok {
				perm = v
			} else if v, ok := payload["message"].(string); ok {
				perm = v
			} else {
				perm = pType
			}
			if b, err := json.Marshal(payload); err == nil {
				in := base
				in.State, in.HasState = StateAwaitingPermission, true
				in.PermissionMessage, in.HasPerm = perm, true
				in.EventKind, in.EventText = pType, clipString(string(b), 300)
				s.Upsert(in)
				return
			}
		}
	}

	// Heartbeat: any other line means the session is making progress.
	text := ""
	if payload != nil {
		if v, ok := payload["message"].(string); ok {
			text = clipString(v, 200)
		} else if v, ok := payload["text"].(string); ok {
			text = clipString(v, 200)
		}
	}
	in := base
	in.State, in.HasState = StateRunning, true
	if prev := s.Get(sid(ToolCodex, meta.SessionID)); prev != nil {
		switch prev.State {
		case StateAwaitingInput, StateAwaitingPermission, StateCompleted, StateAbandoned:
			in.HasState = false
			in.LastActivityAtOverride = prev.LastActivityAt
		}
	}
	in.EventKind, in.EventText = innerType, text
	s.Upsert(in)
}
