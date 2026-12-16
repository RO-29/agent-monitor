package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// viewedIDs lists the thread and session ids some device shows now.
func viewedIDs(now time.Time) []string {
	viewing.Lock()
	defer viewing.Unlock()
	seen := map[string]bool{}
	var out []string
	for k, v := range viewing.by {
		if now.After(v.until) {
			delete(viewing.by, k)
			continue
		}
		for _, id := range v.ids {
			// "@<machine>:<id>" is a thread on a peer; startPeerThreadRelay follows it.
			if id != "" && !seen[id] && !isDrivenID(id) && !strings.HasPrefix(id, "@") {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func jsonSig(v any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha1.Sum(b))
}

func statDBAndWAL(dbPath string) string {
	if dbPath == "" {
		return ""
	}
	var b strings.Builder
	for _, f := range []string{dbPath, dbPath + "-wal"} {
		if fi, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "%s=%d:%d;", filepath.Base(f), fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// opencodeStorageWatchSig hashes mtimes and sizes across OpenCode's message/, part/, and session/ files.
func opencodeStorageWatchSig(msgDir string) string {
	clean := filepath.Clean(msgDir)
	sessionID := filepath.Base(clean)
	parent := filepath.Dir(clean)
	if filepath.Base(parent) != "message" || sessionID == "" {
		return ""
	}
	storageRoot := filepath.Dir(parent)
	partRoot := filepath.Join(storageRoot, "part")
	sessionRoot := filepath.Join(storageRoot, "session")
	if !pathExists(partRoot) && !pathExists(sessionRoot) && !strings.HasPrefix(sessionID, "ses_") {
		return ""
	}

	h := sha1.New()
	if fi, err := os.Stat(partRoot); err == nil {
		fmt.Fprintf(h, "proot=%d;", fi.ModTime().UnixNano())
	}
	if msgs, err := os.ReadDir(clean); err == nil {
		for _, m := range msgs {
			name := m.Name()
			if fi, err := m.Info(); err == nil {
				fmt.Fprintf(h, "m:%s=%d:%d;", name, fi.Size(), fi.ModTime().UnixNano())
			}
			if !strings.HasSuffix(name, ".json") {
				continue
			}
			msgID := strings.TrimSuffix(name, ".json")
			partDir := filepath.Join(partRoot, msgID)
			if pfi, err := os.Stat(partDir); err == nil {
				fmt.Fprintf(h, "pd:%s=%d;", msgID, pfi.ModTime().UnixNano())
				if parts, err := os.ReadDir(partDir); err == nil {
					for _, pe := range parts {
						if fi, err := pe.Info(); err == nil {
							fmt.Fprintf(h, "p:%s/%s=%d:%d;", msgID, pe.Name(), fi.Size(), fi.ModTime().UnixNano())
						}
					}
				}
			}
		}
	}
	if projs, err := os.ReadDir(sessionRoot); err == nil {
		sesFile := sessionID + ".json"
		for _, proj := range projs {
			if !proj.IsDir() {
				continue
			}
			if fi, err := os.Stat(filepath.Join(sessionRoot, proj.Name(), sesFile)); err == nil {
				fmt.Fprintf(h, "s:%s/%s=%d:%d;", proj.Name(), sesFile, fi.Size(), fi.ModTime().UnixNano())
			}
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// threadParts returns one signature per part of an open watched thread: its transcript, terminal queue and question.
func threadParts(id string) map[string]string {
	out := map[string]string{}
	if p := transcriptOfSession(id); p != "" {
		if composerID, ok := strings.CutPrefix(p, cursorDeskPrefix); ok {
			if st := cursorDesktopItemsStamp(composerID); st != "" {
				out["items"] = st
			}
		} else if _, ok := opencodeDBSessionID(p); ok || strings.HasPrefix(p, "opencode-db:") {
			if sig := statDBAndWAL(opencodeDBPath()); sig != "" {
				out["items"] = sig
			}
		} else if dbPath, _, ok := hermesParseTranscript(p); ok {
			if sig := statDBAndWAL(dbPath); sig != "" {
				out["items"] = sig
			}
		} else if rest, ok := strings.CutPrefix(p, "hermes:"); ok {
			dbPath := hermesDBPath()
			if i := strings.LastIndexByte(rest, '#'); i > 0 {
				dbPath = rest[:i]
			}
			if sig := statDBAndWAL(dbPath); sig != "" {
				out["items"] = sig
			}
		} else if st, err := os.Stat(p); err == nil {
			sig := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
			if st.IsDir() {
				for _, f := range []string{"store.db", "store.db-wal"} {
					if fi, err := os.Stat(filepath.Join(p, f)); err == nil {
						sig += fmt.Sprintf(";%s=%d:%d", f, fi.Size(), fi.ModTime().UnixNano())
					}
				}
				if ocSig := opencodeStorageWatchSig(p); ocSig != "" {
					sig += ";oc=" + ocSig
				}
			}
			out["items"] = sig
		}
	}
	if cv, _, err := cliQueueView(id, false); err == nil && cv != nil {
		out["queue"] = jsonSig(struct {
			Items      []CLIQueueItem `json:"items"`
			Draft      string         `json:"draft"`
			Reachable  bool           `json:"reachable"`
			StatusLine []string       `json:"statusLine"`
		}{cv.Items, cv.Draft, cv.Reachable, cv.StatusLine})
	}
	if q, _, _, err := termQuestionFor(id); err == nil {
		out["question"] = jsonSig(q)
	}
	return out
}

// startThreadPush sends {kind:"thread", id, parts} when an open thread changes, so its page reads on change.
func startThreadPush() {
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		last := map[string]map[string]string{}
		for range t.C {
			if v3Listeners() == 0 && threadWaiterCount() == 0 {
				clear(last)
				continue
			}
			ids := viewedIDs(time.Now())
			next := map[string]map[string]string{}
			for _, id := range ids {
				now := threadParts(id)
				next[id] = now
				prev, had := last[id]
				if !had {
					continue
				}
				var parts []string
				for _, k := range []string{"items", "queue", "question"} {
					if now[k] != prev[k] {
						parts = append(parts, k)
					}
				}
				if len(parts) > 0 {
					publishV3Event(V3Event{"kind": "thread", "id": id, "parts": parts})
					wakeThreadWaiters(threadChange{ID: id, Parts: parts})
				}
			}
			last = next
		}
	}()
}

type threadChange struct {
	ID    string   `json:"id"`
	Parts []string `json:"parts"`
}

// threadWaiters: peers that wait in POST /api/thread-wait for a change to threads they show.
var threadWaiters = struct {
	sync.Mutex
	m map[chan threadChange]bool
}{m: map[chan threadChange]bool{}}

func threadWaiterCount() int {
	threadWaiters.Lock()
	defer threadWaiters.Unlock()
	return len(threadWaiters.m)
}

func wakeThreadWaiters(c threadChange) {
	threadWaiters.Lock()
	defer threadWaiters.Unlock()
	for ch := range threadWaiters.m {
		select {
		case ch <- c:
		default:
		}
	}
}

const threadWaitMax = 25 * time.Second

// serveThreadWait marks ids as shown for the caller, then answers with the first changes to them (or none after 25 s).
func serveThreadWait(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Client string   `json:"client"`
		IDs    []string `json:"ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil || len(in.IDs) == 0 {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "ids required"})
		return
	}
	setViewing("peer-"+bclip(in.Client, 40), in.IDs, time.Now())
	want := map[string]bool{}
	for _, id := range in.IDs {
		want[id] = true
	}
	ch := make(chan threadChange, 16)
	threadWaiters.Lock()
	threadWaiters.m[ch] = true
	threadWaiters.Unlock()
	defer func() {
		threadWaiters.Lock()
		delete(threadWaiters.m, ch)
		threadWaiters.Unlock()
	}()
	out := []threadChange{}
	timeout := time.NewTimer(threadWaitMax)
	defer timeout.Stop()
	var settle <-chan time.Time
	for {
		select {
		case c := <-ch:
			if want[c.ID] {
				out = append(out, c)
				if settle == nil {
					settle = time.After(300 * time.Millisecond)
				}
			}
			continue
		case <-settle:
		case <-timeout.C:
		case <-r.Context().Done():
			return
		}
		break
	}
	writeJSON(w, map[string]any{"changes": out})
}

// startPeerThreadRelay long-polls each peer for changes to its threads that a device here shows,
// and sends them on as {kind:"thread", id, machine, parts}.
func startPeerThreadRelay() {
	go func() {
		running := map[string]bool{}
		var mu sync.Mutex
		for {
			time.Sleep(time.Second)
			if v3Listeners() == 0 {
				continue
			}
			for name, ids := range peerViewedIDs(time.Now()) {
				mu.Lock()
				busy := running[name]
				running[name] = true
				mu.Unlock()
				if busy {
					continue
				}
				go func(name string, ids []string) {
					defer func() { mu.Lock(); delete(running, name); mu.Unlock() }()
					changes, err := peerThreadWait(name, ids)
					if err != nil {
						time.Sleep(10 * time.Second)
						return
					}
					for _, c := range changes {
						publishV3Event(V3Event{"kind": "thread", "id": c.ID, "machine": name, "parts": c.Parts})
					}
				}(name, ids)
			}
		}
	}()
}

// peerViewedIDs groups the "@<machine>:<id>" ids that devices here show, by peer.
func peerViewedIDs(now time.Time) map[string][]string {
	viewing.Lock()
	defer viewing.Unlock()
	out := map[string][]string{}
	seen := map[string]bool{}
	for _, v := range viewing.by {
		if now.After(v.until) {
			continue
		}
		for _, id := range v.ids {
			name, raw, ok := strings.Cut(strings.TrimPrefix(id, "@"), ":")
			if !strings.HasPrefix(id, "@") || !ok || name == "" || raw == "" || seen[id] || len(out[name]) >= 8 {
				continue
			}
			seen[id] = true
			out[name] = append(out[name], raw)
		}
	}
	return out
}

var peerWaitClient = &http.Client{Timeout: threadWaitMax + 10*time.Second}

func peerThreadWait(name string, ids []string) ([]threadChange, error) {
	p, ok := peerByName(name)
	if !ok {
		return nil, fmt.Errorf("no peer %s", name)
	}
	if _, err := peerURLAllowed(p.URL); err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	body, _ := json.Marshal(map[string]any{"client": host, "ids": ids})
	req, err := http.NewRequest(http.MethodPost, p.URL+"/api/thread-wait", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := peerWaitClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("peer %s: %s", name, resp.Status)
	}
	var out struct {
		Changes []threadChange `json:"changes"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	return out.Changes, err
}
