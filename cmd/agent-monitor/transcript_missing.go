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
	ttl := missingTTL + time.Duration(len(path)%20)*time.Second
	missingCache.mu.Lock()
	if e, ok := missingCache.m[path]; ok && now.Sub(e.at) < ttl {
		missingCache.mu.Unlock()
		return e.gone
	}
	missingCache.mu.Unlock()

	_, err := os.Stat(path)
	gone := os.IsNotExist(err)

	missingCache.mu.Lock()
	if len(missingCache.m) >= missingMaxMap {
		cut := now.Add(-missingTTL / 2)
		for k, v := range missingCache.m {
			if v.at.Before(cut) || len(missingCache.m) > missingMaxMap/2 {
				delete(missingCache.m, k)
			}
			if len(missingCache.m) <= missingMaxMap/2 {
				break
			}
		}
	}
	missingCache.m[path] = missingEntry{gone: gone, at: now}
	missingCache.mu.Unlock()
	return gone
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
