package main

import (
	"regexp"
	"strings"
	"sync"
)

// SpawnRef is an Agent/Task/Workflow call that launched a child agent.
type SpawnRef struct {
	Name   string `json:"name"`   // Agent | Task | Workflow
	Prompt string `json:"prompt"` // first line of the prompt/description passed
	Ts     int64  `json:"ts"`
}

// spawnStore holds each session's spawn calls (agentID → []SpawnRef), populated
// during the scan. Kept out of the Session/Upsert pipeline to avoid plumbing.
var spawnStore = struct {
	mu sync.RWMutex
	m  map[string][]SpawnRef
}{m: map[string][]SpawnRef{}}

func setSpawns(agentID string, spawns []SpawnRef) {
	spawnStore.mu.Lock()
	defer spawnStore.mu.Unlock()
	if len(spawns) == 0 {
		delete(spawnStore.m, agentID)
		return
	}
	spawnStore.m[agentID] = spawns
}

// Sessions whose transcript began with /clear — i.e. a continuation of the
// prior session in the same terminal. Captured during the scan.
var clearStore = struct {
	mu sync.RWMutex
	m  map[string]bool
}{m: map[string]bool{}}

func setStartedWithClear(agentID string, v bool) {
	clearStore.mu.Lock()
	defer clearStore.mu.Unlock()
	if v {
		clearStore.m[agentID] = true
	} else {
		delete(clearStore.m, agentID)
	}
}
func startedWithClear(agentID string) bool {
	clearStore.mu.RLock()
	defer clearStore.mu.RUnlock()
	return clearStore.m[agentID]
}

func normPrompt(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Join(strings.Fields(s), " ") // collapse whitespace
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

type SpawnChild struct {
	ID     string `json:"id"`
	Prompt string `json:"prompt"`
	Name   string `json:"name"`
}

// matchSpawns links spawn calls to child sessions by prompt prefix within a time window.
func matchSpawns(sessions []*Session) (map[string]string, map[string][]SpawnChild) {
	parentOf := map[string]string{}
	childrenOf := map[string][]SpawnChild{}

	spawnStore.mu.RLock()
	snapshot := make(map[string][]SpawnRef, len(spawnStore.m))
	for k, v := range spawnStore.m {
		snapshot[k] = v
	}
	spawnStore.mu.RUnlock()

	for _, parent := range sessions {
		spawns := snapshot[parent.ID]
		if len(spawns) == 0 {
			continue
		}
		for _, sp := range spawns {
			np := normPrompt(sp.Prompt)
			if len(np) < 8 {
				continue // too short to match reliably
			}
			var best *Session
			var bestDelta int64 = 1<<62 - 1
			for _, c := range sessions {
				if c.ID == parent.ID || parentOf[c.ID] != "" {
					continue
				}
				// child must start at/after the spawn (allow small skew) & within 30m
				d := c.StartedAt - sp.Ts
				if d < -60_000 || d > 30*60_000 {
					continue
				}
				nc := normPrompt(firstOf(c.FirstMessage, c.Title))
				if nc == "" || !(strings.HasPrefix(nc, np[:min(len(np), len(nc))]) || strings.HasPrefix(np, nc[:min(len(nc), len(np))])) {
					continue
				}
				ad := d
				if ad < 0 {
					ad = -ad
				}
				if ad < bestDelta {
					bestDelta, best = ad, c
				}
			}
			if best != nil {
				parentOf[best.ID] = parent.ID
				childrenOf[parent.ID] = append(childrenOf[parent.ID], SpawnChild{ID: best.ID, Prompt: sp.Prompt, Name: sp.Name})
			}
		}
	}

	// Include Codex forked/spawned subagents recorded via session_meta.
	byID := make(map[string]*Session, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}
	for _, c := range sessions {
		if c.Tool != ToolCodex || parentOf[c.ID] != "" {
			continue
		}
		p := codexSubagentParentOf(c.SessionID)
		if p == "" {
			continue
		}
		pid := sid(ToolCodex, p)
		if pid == c.ID || byID[pid] == nil {
			continue
		}
		parentOf[c.ID] = pid
		childrenOf[pid] = append(childrenOf[pid], SpawnChild{ID: c.ID, Name: codexSubagentLabel(c.SessionID)})
	}
	return parentOf, childrenOf
}

// Session chains link only on strong signals: a shared handoff plan file, or same-pane runs across /clear.

// A plan/prompt file the session's first prompt points at, e.g.
// "handoff_session_plan/RESUME_PROMPT.md" or a bare "E2E_QA_PROMPT.md".
var reHandoff = regexp.MustCompile(`(?i)(?:handoff_session_plan/|source of truth[:\s]+)?([A-Za-z0-9_-]*(?:PROMPT|HANDOFF|RESUME|PLAN|BRIEF)[A-Za-z0-9_-]*\.md)`)

const (
	chainRefHeadLen  = 64
	chainRefCacheMax = 8192
)

type chainRefEntry struct {
	msgLen  int
	msgHead string
	msgHash uint64
	title   string
	ref     string
}

var chainRefCache = struct {
	mu sync.RWMutex
	m  map[string]chainRefEntry
}{m: map[string]chainRefEntry{}}

func hasDotMD(s string) bool {
	for {
		i := strings.IndexByte(s, '.')
		if i < 0 || i+2 >= len(s) {
			return false
		}
		if (s[i+1]|0x20) == 'm' && (s[i+2]|0x20) == 'd' {
			return true
		}
		s = s[i+1:]
	}
}

func chainRefHash(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func matchChainRef(hay string) string {
	if !hasDotMD(hay) {
		return ""
	}
	if m := reHandoff.FindStringSubmatch(hay); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

// chainRef returns the normalized plan-file reference a session continues from, or "".
func chainRef(s *Session) string {
	if s == nil {
		return ""
	}
	hay := s.FirstMessage
	if hay == "" {
		hay = s.Title
	}
	if hay == "" {
		return ""
	}
	if s.ID == "" {
		return matchChainRef(hay)
	}
	msgLen := len(s.FirstMessage)
	msgHead := s.FirstMessage[:min(msgLen, chainRefHeadLen)]
	var msgHash uint64
	if msgLen > chainRefHeadLen {
		msgHash = chainRefHash(s.FirstMessage)
	}
	chainRefCache.mu.RLock()
	e, ok := chainRefCache.m[s.ID]
	chainRefCache.mu.RUnlock()
	if ok && e.msgLen == msgLen && e.msgHead == msgHead && e.msgHash == msgHash && e.title == s.Title {
		return e.ref
	}
	ref := matchChainRef(hay)
	chainRefCache.mu.Lock()
	if len(chainRefCache.m) >= chainRefCacheMax {
		clear(chainRefCache.m)
	}
	chainRefCache.m[s.ID] = chainRefEntry{
		msgLen:  msgLen,
		msgHead: strings.Clone(msgHead),
		msgHash: msgHash,
		title:   strings.Clone(s.Title),
		ref:     ref,
	}
	chainRefCache.mu.Unlock()
	return ref
}

type Chain struct {
	ID       string   `json:"id"`       // stable key: "<cwd>::<ref>"
	Cwd      string   `json:"cwd"`      //
	Ref      string   `json:"ref"`      // the plan file the chain follows
	Sessions []string `json:"sessions"` // member ids, oldest → newest
}
