package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	missingTTL    = time.Minute
	missingGrace  = 10 * time.Minute // a new session may not have written its file yet
	missingMaxMap = 20000
)

var missingCache = struct {
	mu sync.Mutex
	m  map[string]missingEntry
}{m: map[string]missingEntry{}}

type missingEntry struct {
	gone bool
	at   time.Time
}

// transcriptFileGone reports a file transcript that no longer exists; the answer is cached for missingTTL.
func transcriptFileGone(path string) bool {
	now := time.Now()
	missingCache.mu.Lock()
	defer missingCache.mu.Unlock()
	if e, ok := missingCache.m[path]; ok && now.Sub(e.at) < missingTTL {
		return e.gone
	}
	_, err := os.Stat(path)
	if len(missingCache.m) >= missingMaxMap {
		missingCache.m = map[string]missingEntry{}
	}
	e := missingEntry{gone: os.IsNotExist(err), at: now}
	missingCache.m[path] = e
	return e.gone
}

func hasFileTranscript(s *Session) bool {
	return s != nil && (s.Tool == ToolClaude || s.Tool == ToolCodex) && filepath.IsAbs(s.TranscriptPath)
}

// sessionTranscriptMissing is true for a settled Claude or Codex session whose transcript file was deleted.
func sessionTranscriptMissing(s *Session) bool {
	if !hasFileTranscript(s) || time.Since(time.UnixMilli(s.LastActivityAt)) < missingGrace {
		return false
	}
	return transcriptFileGone(s.TranscriptPath)
}

// threadNoTranscript is true when every session of the thread that has a file transcript lost it.
func threadNoTranscript(ids []string, byID map[string]*Session) bool {
	seen := false
	for _, id := range ids {
		s := byID[id]
		if !hasFileTranscript(s) {
			continue
		}
		if !sessionTranscriptMissing(s) {
			return false
		}
		seen = true
	}
	return seen
}

// stripHeadingMark drops a leading Markdown heading marker such as "## " from a title.
func stripHeadingMark(s string) string {
	t := strings.TrimSpace(s)
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n > 0 && n <= 6 && n < len(t) && (t[n] == ' ' || t[n] == '\t') {
		return strings.TrimSpace(t[n:])
	}
	return t
}
