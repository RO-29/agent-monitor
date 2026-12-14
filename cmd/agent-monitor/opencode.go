package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	opencodeScanAge    = 365 * 24 * time.Hour // first listing only
	opencodeTickAge    = 7 * 24 * time.Hour
	opencodeJSONMax    = 4 << 20
	opencodeWatchedTTL = 24 * time.Hour
	opencodeReaggEvery = 10 * time.Second
)

// readJSONCapped reads a JSON file, skipping one over opencodeJSONMax.
func readJSONCapped(fp string) ([]byte, error) {
	st, err := os.Stat(fp)
	if err != nil {
		return nil, err
	}
	if st.Size() > opencodeJSONMax {
		return nil, errors.New("file too large")
	}
	return os.ReadFile(fp)
}

type opencodeSession struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Title     string `json:"title"`
	Time      struct {
		Created int64 `json:"created"`
		Updated int64 `json:"updated"`
	} `json:"time"`
}

var (
	opencodeWatchedMu sync.Mutex
	opencodeWatched   = map[string]time.Time{} // watch key -> last seen
)

func startOpencodeAdapter(s *Store) {
	startOpencodeHTTPAdapter(s)
	if startOpencodeDBAdapter(s) {
		return
	}
	root := filepath.Join(homeDir(), ".local", "share", "opencode", "storage")
	sessionRoot := filepath.Join(root, "session")
	messageRoot := filepath.Join(root, "message")
	partRoot := filepath.Join(root, "part")
	if !pathExists(sessionRoot) {
		return
	}

	first := true
	scan := func() {
		age := opencodeTickAge
		if first {
			age, first = opencodeScanAge, false
		}
		cutoff := time.Now().Add(-age).UnixMilli()
		projects, err := os.ReadDir(sessionRoot)
		if err != nil {
			return
		}
		for _, proj := range projects {
			if !proj.IsDir() {
				continue
			}
			projPath := filepath.Join(sessionRoot, proj.Name())
			files, err := os.ReadDir(projPath)
			if err != nil {
				continue
			}
			for _, f := range files {
				name := f.Name()
				if !strings.HasPrefix(name, "ses_") || !strings.HasSuffix(name, ".json") {
					continue
				}
				fp := filepath.Join(projPath, name)
				st, err := os.Stat(fp)
				if err != nil || st.ModTime().UnixMilli() < cutoff {
					continue
				}
				opencodeSeed(s, fp)
			}
		}
	}

	scan()
	// Polling avoids an fsnotify dependency; each tick only looks at sessions touched in the last 7 days.
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for range t.C {
			scan()
			opencodePrune()
			opencodeScanMessages(s, messageRoot)
			opencodeScanParts(s, messageRoot, partRoot)
		}
	}()
}

var (
	opencodeSeededMu sync.Mutex
	opencodeSeeded   = map[string]time.Time{} // session-file path -> last seen
)

func opencodeSeed(s *Store, fp string) {
	// Skip re-seeding the same session on every periodic scan — that's what
	// generated the 80 "seed" events the user saw in the timeline.
	opencodeSeededMu.Lock()
	_, done := opencodeSeeded[fp]
	opencodeSeeded[fp] = time.Now()
	if done {
		opencodeSeededMu.Unlock()
		return
	}
	opencodeSeededMu.Unlock()

	data, err := readJSONCapped(fp)
	if err != nil {
		return
	}
	var rec opencodeSession
	if err := json.Unmarshal(data, &rec); err != nil || rec.ID == "" {
		return
	}
	ageMs := time.Now().UnixMilli() - rec.Time.Updated
	state := ClassifyAge(ageMs)
	msgDir, partRoot := opencodeStoragePaths(rec.ID)
	in := UpsertInput{
		Tool: ToolOpencode, SessionID: rec.ID,
		Cwd: rec.Directory, HasCwd: true,
		State: state, HasState: true,
		EventKind: "seed", EventText: rec.Title,
		LastActivityAtOverride: rec.Time.Updated,
		StartedAtOverride:      rec.Time.Created,
		TranscriptPath:         msgDir, HasTranscript: true,
	}
	if rec.Title != "" && !opencodeDefaultTitle(rec.Title) {
		in.Title, in.HasTitle = rec.Title, true
	}
	// Pull the rich aggregate (token totals, tool histogram, files, message
	// count, first/last message) from the message + part files on disk.
	if agg, err := scanOpencodeStorage(rec.ID, msgDir, partRoot, nil, 0); err == nil {
		t := agg.Tokens
		in.Tokens = &t
		in.ToolUsageDelta = agg.ToolUsage
		opencodeAggNote(rec.ID, agg.ToolUsage)
		if agg.FirstMessage != "" {
			in.FirstMessage, in.HasFirst = agg.FirstMessage, true
		}
		if agg.LastMessage != "" {
			in.Message, in.HasMessage = agg.LastMessage, true
		}
		if agg.Model != "" {
			in.Model, in.HasModel = agg.Model, true
		}
		in.FilesTouchedSet, in.HasFiles = len(agg.Files), true
		in.MessageCountSet, in.HasMessageCount = agg.MessageCount, true
	}
	s.Upsert(in)
}

// opencodeScanMessages bumps a session whenever a new msg_*.json appears.
func opencodeScanMessages(s *Store, messageRoot string) {
	if !pathExists(messageRoot) {
		return
	}
	dirs, err := os.ReadDir(messageRoot)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-30 * time.Second)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		sessionID := d.Name()
		if di, err := d.Info(); err != nil || time.Since(di.ModTime()) > opencodeTickAge {
			continue
		}
		dir := filepath.Join(messageRoot, sessionID)
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if !strings.HasPrefix(f.Name(), "msg_") || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			fp := filepath.Join(dir, f.Name())
			st, err := os.Stat(fp)
			if err != nil || st.ModTime().Before(cutoff) {
				continue
			}
			key := "msg:" + fp
			opencodeWatchedMu.Lock()
			_, seen := opencodeWatched[key]
			opencodeWatched[key] = time.Now()
			opencodeWatchedMu.Unlock()
			if seen {
				continue
			}
			data, err := readJSONCapped(fp)
			if err != nil {
				continue
			}
			var rec struct {
				Role string `json:"role"`
			}
			if err := json.Unmarshal(data, &rec); err != nil {
				continue
			}
			kind := "assistant_message"
			if rec.Role == "user" {
				kind = "user_message"
			} else if rec.Role != "assistant" {
				continue
			}
			s.Upsert(UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				State: StateRunning, HasState: true,
				EventKind: kind, EventText: "",
			})
			opencodeReaggregate(s, sessionID)
		}
	}
}

type opencodeAggState struct {
	at    time.Time
	tools map[string]int
}

var (
	opencodeAggMu sync.Mutex
	opencodeAgg   = map[string]*opencodeAggState{}
)

func opencodeAggNote(id string, tools map[string]int) {
	opencodeAggMu.Lock()
	defer opencodeAggMu.Unlock()
	opencodeAgg[id] = &opencodeAggState{at: time.Now(), tools: tools}
}

// opencodeReaggregate refreshes a session's totals after a new message, at most once per opencodeReaggEvery.
func opencodeReaggregate(s *Store, id string) {
	opencodeAggMu.Lock()
	st := opencodeAgg[id]
	if st != nil && time.Since(st.at) < opencodeReaggEvery {
		opencodeAggMu.Unlock()
		return
	}
	var prev map[string]int
	if st != nil {
		prev = st.tools
	}
	opencodeAgg[id] = &opencodeAggState{at: time.Now(), tools: prev}
	opencodeAggMu.Unlock()

	msgDir, partRoot := opencodeStoragePaths(id)
	agg, err := scanOpencodeStorage(id, msgDir, partRoot, nil, 0)
	if err != nil {
		return
	}
	delta := map[string]int{}
	for k, v := range agg.ToolUsage {
		if d := v - prev[k]; d > 0 {
			delta[k] = d
		}
	}
	opencodeAggNote(id, agg.ToolUsage)
	t := agg.Tokens
	in := UpsertInput{
		Tool: ToolOpencode, SessionID: id,
		Tokens: &t, ToolUsageDelta: delta,
		FilesTouchedSet: len(agg.Files), HasFiles: true,
		MessageCountSet: agg.MessageCount, HasMessageCount: true,
	}
	if agg.Model != "" {
		in.Model, in.HasModel = agg.Model, true
	}
	s.Upsert(in)
}

// opencodePrune drops watch keys and aggregate state not seen for opencodeWatchedTTL.
func opencodePrune() {
	cut := time.Now().Add(-opencodeWatchedTTL)
	opencodeWatchedMu.Lock()
	for k, at := range opencodeWatched {
		if at.Before(cut) {
			delete(opencodeWatched, k)
		}
	}
	opencodeWatchedMu.Unlock()
	opencodeAggMu.Lock()
	for k, st := range opencodeAgg {
		if st.at.Before(cut) {
			delete(opencodeAgg, k)
		}
	}
	opencodeAggMu.Unlock()
	opencodeSeededMu.Lock()
	for fp, at := range opencodeSeeded {
		if at.Before(cut) {
			delete(opencodeSeeded, fp)
		}
	}
	opencodeSeededMu.Unlock()
}

// opencodeScanParts: when a new part lands, the parent message id tells us
// which session is active. We map message id back to session by checking which
// message subdir contains the parent message file.
func opencodeScanParts(s *Store, messageRoot, partRoot string) {
	if !pathExists(partRoot) {
		return
	}
	cutoff := time.Now().Add(-30 * time.Second)
	msgDirs, err := os.ReadDir(partRoot)
	if err != nil {
		return
	}
	for _, md := range msgDirs {
		if !md.IsDir() {
			continue
		}
		messageID := md.Name()
		partDir := filepath.Join(partRoot, messageID)
		files, err := os.ReadDir(partDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			fp := filepath.Join(partDir, f.Name())
			st, err := os.Stat(fp)
			if err != nil || st.ModTime().Before(cutoff) {
				continue
			}
			key := "part:" + fp
			opencodeWatchedMu.Lock()
			_, seen := opencodeWatched[key]
			opencodeWatched[key] = time.Now()
			opencodeWatchedMu.Unlock()
			if seen {
				continue
			}
			sessionID := opencodeFindSessionForMessage(messageRoot, messageID)
			if sessionID == "" {
				continue
			}
			s.Upsert(UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				State: StateRunning, HasState: true,
				EventKind: "part", EventText: "",
			})
		}
	}
}

func opencodeFindSessionForMessage(messageRoot, messageID string) string {
	dirs, err := os.ReadDir(messageRoot)
	if err != nil {
		return ""
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		if pathExists(filepath.Join(messageRoot, d.Name(), messageID+".json")) {
			return d.Name()
		}
	}
	return ""
}

var opencodeDefaultTitleRe = regexp.MustCompile(`^New session - \d{4}-\d\d-\d\dT`)

// opencodeDefaultTitle reports OpenCode's placeholder title, so the first prompt names the session instead.
func opencodeDefaultTitle(t string) bool { return opencodeDefaultTitleRe.MatchString(t) }
