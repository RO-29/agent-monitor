package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var codexTitles struct {
	sync.Mutex
	size    int64
	mtime   time.Time
	names   map[string]string
	applied map[string]string // session id -> name we last set
}

// parseCodexSessionIndex maps session id to thread_name; the last line per id wins.
func parseCodexSessionIndex(r io.Reader) map[string]string {
	out := map[string]string{}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if t := strings.TrimSpace(line); t != "" {
			var e struct {
				ID         string `json:"id"`
				ThreadName string `json:"thread_name"`
			}
			if json.Unmarshal([]byte(t), &e) == nil && e.ID != "" {
				if n := cleanTitle(e.ThreadName); n != "" {
					out[e.ID] = n
				}
			}
		}
		if err != nil {
			return out
		}
	}
}

// codexThreadNames returns the cached index, re-read only when size or mtime changes.
func codexThreadNames() map[string]string {
	p := filepath.Join(homeDir(), ".codex", "session_index.jsonl")
	st, err := os.Stat(p)
	codexTitles.Lock()
	defer codexTitles.Unlock()
	if err != nil {
		return codexTitles.names
	}
	if codexTitles.names != nil && st.Size() == codexTitles.size && st.ModTime().Equal(codexTitles.mtime) {
		return codexTitles.names
	}
	f, err := os.Open(p)
	if err != nil {
		return codexTitles.names
	}
	defer f.Close()
	codexTitles.names = parseCodexSessionIndex(f)
	codexTitles.size, codexTitles.mtime = st.Size(), st.ModTime()
	return codexTitles.names
}

// codexTitleInput sets Title on in when Codex has a name for the session; the store lets a user title win.
func codexTitleInput(s *Store, in *UpsertInput) {
	name := codexThreadNames()[in.SessionID]
	if name == "" {
		return
	}
	id := sid(ToolCodex, in.SessionID)
	s.mu.Lock()
	userSet := s.titles[id] != ""
	s.mu.Unlock()
	if ex := s.Get(id); ex != nil && ex.Title != "" && !userSet {
		codexTitles.Lock()
		own := codexTitles.applied[id] == ex.Title
		codexTitles.Unlock()
		if !own {
			return
		}
	}
	in.Title, in.HasTitle = name, true
	codexTitles.Lock()
	if codexTitles.applied == nil {
		codexTitles.applied = map[string]string{}
	}
	codexTitles.applied[id] = name
	codexTitles.Unlock()
}

// codexApplyTitles pushes new or renamed Codex names to existing sessions without bumping activity.
func codexApplyTitles(s *Store) {
	for sessionID, name := range codexThreadNames() {
		id := sid(ToolCodex, sessionID)
		ex := s.Get(id)
		if ex == nil {
			continue
		}
		codexTitles.Lock()
		last := codexTitles.applied[id]
		codexTitles.Unlock()
		s.mu.Lock()
		userSet := s.titles[id] != ""
		s.mu.Unlock()
		if last == name || (ex.Title != "" && ex.Title != last && !userSet) {
			continue
		}
		in := UpsertInput{Tool: ToolCodex, SessionID: sessionID, LastActivityAtOverride: ex.LastActivityAt}
		codexTitleInput(s, &in)
		if in.HasTitle {
			s.Upsert(in)
		}
	}
}
