package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"errors"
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

func itemStampForPath(p string) string {
	if p == "" {
		return ""
	}
	if composerID, ok := strings.CutPrefix(p, cursorDeskPrefix); ok {
		return cursorDesktopItemsStamp(composerID)
	}
	if hostID, ok := strings.CutPrefix(p, cursorHostPrefix); ok {
		return cursorHostItemsStamp(hostID)
	}
	if _, ok := opencodeDBSessionID(p); ok || strings.HasPrefix(p, "opencode-db:") {
		return statDBAndWAL(opencodeDBPath())
	}
	if dbPath, _, ok := hermesParseTranscript(p); ok {
		return statDBAndWAL(dbPath)
	}
	if rest, ok := strings.CutPrefix(p, "hermes:"); ok {
		dbPath := hermesDBPath()
		if i := strings.LastIndexByte(rest, '#'); i > 0 {
			dbPath = rest[:i]
		}
		return statDBAndWAL(dbPath)
	}
	st, err := os.Stat(p)
	if err != nil {
		return ""
	}
	sig := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
	if st.IsDir() {
		for _, f := range []string{"store.db", "store.db-wal"} {
			if fi, err := os.Stat(filepath.Join(p, f)); err == nil {
				sig += fmt.Sprintf(";%s=%d:%d", f, fi.Size(), fi.ModTime().UnixNano())
			}
		}
		if lp := cursorLivePromptStamp(filepath.Base(p)); lp != "" {
			sig += lp
		}
		if ocSig := opencodeStorageWatchSig(p); ocSig != "" {
			sig += ";oc=" + ocSig
		}
	} else if isCursorTranscript(p) {
		if lp := cursorLivePromptStamp(cursorTranscriptSessionID(p)); lp != "" {
			sig += lp
		}
	}
	return sig
}

var subagentsStampCache = struct {
	mu sync.Mutex
	m  map[string]struct {
		at  time.Time
		sig string
	}
}{m: map[string]struct {
	at  time.Time
	sig string
}{}}

const subagentsStampTTL = 900 * time.Millisecond

// claudeSubagentsStamp detects growing Claude subagent transcripts or metadata changes.
func claudeSubagentsStamp(transcriptPath string) string {
	return claudeSubagentsStampWithTTL(transcriptPath, subagentsStampTTL)
}

func claudeSubagentsStampWithTTL(transcriptPath string, ttl time.Duration) string {
	if !strings.HasSuffix(transcriptPath, ".jsonl") {
		return ""
	}
	dir := filepath.Join(filepath.Dir(transcriptPath), strings.TrimSuffix(filepath.Base(transcriptPath), ".jsonl"), "subagents")
	now := time.Now()
	if ttl > 0 {
		subagentsStampCache.mu.Lock()
		if ent, ok := subagentsStampCache.m[dir]; ok && now.Sub(ent.at) < ttl {
			subagentsStampCache.mu.Unlock()
			return ent.sig
		}
		subagentsStampCache.mu.Unlock()
	}
	ents, err := os.ReadDir(dir)
	sig := ""
	if err == nil && len(ents) > 0 {
		h := sha1.New()
		count := 0
		for _, e := range ents {
			name := e.Name()
			if !strings.HasPrefix(name, "agent-") || (!strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".meta.json")) {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			fmt.Fprintf(h, "%s=%d:%d;", name, fi.Size(), fi.ModTime().UnixNano())
			count++
		}
		if count > 0 {
			sig = fmt.Sprintf("%x", h.Sum(nil))[:16]
		}
	}
	subagentsStampCache.mu.Lock()
	if len(subagentsStampCache.m) > 512 {
		clear(subagentsStampCache.m)
	}
	subagentsStampCache.m[dir] = struct {
		at  time.Time
		sig string
	}{at: now, sig: sig}
	subagentsStampCache.mu.Unlock()
	return sig
}

// threadParts returns one signature per part of an open watched thread: its transcript, terminal queue, question and children.
func threadParts(id string) map[string]string {
	out := map[string]string{}
	var members []string
	if store != nil {
		members = threadMembers(id)
	}
	if len(members) > 1 {
		seen := map[string]bool{}
		var sigs []string
		var childSigs []string
		for _, mid := range members {
			if p := directTranscriptOfSession(mid); p != "" {
				if st := itemStampForPath(p); st != "" && !seen[mid] {
					seen[mid] = true
					sigs = append(sigs, mid+"="+st)
				}
				if cs := claudeSubagentsStamp(p); cs != "" {
					childSigs = append(childSigs, mid+"="+cs)
				}
			}
		}
		if len(sigs) > 0 {
			out["items"] = strings.Join(sigs, "|")
		}
		if len(childSigs) > 0 {
			out["children"] = strings.Join(childSigs, "|")
		}
	} else {
		p := transcriptOfSession(id)
		if st := itemStampForPath(p); st != "" {
			out["items"] = st
		} else if raw, ok := strings.CutPrefix(id, string(ToolCursor)+":"); ok {
			if lp := cursorLivePromptStamp(raw); lp != "" {
				out["items"] = "live" + lp
			}
		}
		if cs := claudeSubagentsStamp(p); cs != "" {
			out["children"] = cs
		}
	}
	if cv, _, err := cliQueueView(id, false); (err == nil || errors.Is(err, errCLINotSupported)) && cv != nil {
		out["queue"] = jsonSig(struct {
			Items          []CLIQueueItem `json:"items"`
			Draft          string         `json:"draft"`
			Reachable      bool           `json:"reachable"`
			StatusLine     []string       `json:"statusLine"`
			Activity       string         `json:"activity"`
			ActivityDetail []string       `json:"activityDetail"`
		}{cv.Items, cv.Draft, cv.Reachable, cv.StatusLine, cv.Activity, cv.ActivityDetail})
	}
	if q, _, _, err := termQuestionFor(id); err == nil {
		out["question"] = jsonSig(q)
	}
	return out
}

const (
	threadPushFastInterval = 250 * time.Millisecond
	threadPushIdleInterval = time.Second
	threadPushWakeMinGap   = 120 * time.Millisecond
)

var threadPushWakeCh = make(chan struct{}, 1)

func anyViewingNow() bool {
	viewing.Lock()
	n := len(viewing.by)
	viewing.Unlock()
	return n > 0
}

// wakeThreadPush requests an out-of-band threadParts check when at least one client is viewing a thread.
func wakeThreadPush() {
	if !anyViewingNow() {
		return
	}
	select {
	case threadPushWakeCh <- struct{}{}:
	default:
	}
}

func anyViewedRunning(ids []string) bool {
	if store == nil {
		return false
	}
	for _, id := range ids {
		if s := store.Get(id); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) {
			return true
		}
		for _, mid := range threadMembers(id) {
			if ms := store.Get(mid); ms != nil && (ms.State == StateRunning || ms.State == StateAwaitingPermission) {
				return true
			}
		}
	}
	return false
}

func checkThreadPush(last map[string]map[string]string) (map[string]map[string]string, bool) {
	if v3Listeners() == 0 && threadWaiterCount() == 0 {
		clear(last)
		return last, false
	}
	ids := viewedIDs(time.Now())
	if len(ids) == 0 {
		clear(last)
		return last, false
	}
	next := map[string]map[string]string{}
	for _, id := range ids {
		now := threadParts(id)
		next[id] = now
		prev, had := last[id]
		if !had {
			var initParts []string
			for _, k := range []string{"items", "queue", "question", "children"} {
				if now[k] != "" {
					initParts = append(initParts, k)
				}
			}
			if len(initParts) > 0 {
				publishV3Event(V3Event{"kind": "thread", "id": id, "parts": initParts})
				wakeThreadWaiters(threadChange{ID: id, Parts: initParts})
			}
			continue
		}
		var parts []string
		for _, k := range []string{"items", "queue", "question", "children"} {
			if now[k] != prev[k] {
				parts = append(parts, k)
			}
		}
		if len(parts) > 0 {
			publishV3Event(V3Event{"kind": "thread", "id": id, "parts": parts})
			wakeThreadWaiters(threadChange{ID: id, Parts: parts})
		}
	}
	return next, anyViewedRunning(ids)
}

// startThreadPush sends {kind:"thread", id, parts} when an open thread changes, so its page reads on change.
func startThreadPush() {
	go func() {
		last := map[string]map[string]string{}
		tk := time.NewTimer(threadPushIdleInterval)
		defer tk.Stop()
		var wakeTimer *time.Timer
		var wakeTimerC <-chan time.Time
		lastRun := time.Time{}
		run := func() {
			lastRun = time.Now()
			var running bool
			last, running = checkThreadPush(last)
			interval := threadPushIdleInterval
			if running {
				interval = threadPushFastInterval
			}
			if !tk.Stop() {
				select {
				case <-tk.C:
				default:
				}
			}
			tk.Reset(interval)
		}
		for {
			select {
			case <-tk.C:
				if wakeTimer != nil {
					if !wakeTimer.Stop() {
						select {
						case <-wakeTimerC:
						default:
						}
					}
					wakeTimer, wakeTimerC = nil, nil
				}
				run()
			case <-wakeTimerC:
				wakeTimer, wakeTimerC = nil, nil
				run()
			case <-threadPushWakeCh:
				since := time.Since(lastRun)
				if since >= threadPushWakeMinGap {
					if wakeTimer != nil {
						if !wakeTimer.Stop() {
							select {
							case <-wakeTimerC:
							default:
							}
						}
						wakeTimer, wakeTimerC = nil, nil
					}
					run()
				} else if wakeTimer == nil {
					wakeTimer = time.NewTimer(threadPushWakeMinGap - since)
					wakeTimerC = wakeTimer.C
				}
			}
		}
	}()
}

type threadChange struct {
	ID    string   `json:"id"`
	Parts []string `json:"parts"`
	Seq   int64    `json:"seq,omitempty"`
}

const threadWaitRecentCap = 256

var threadWaitGen = randHex(6)

// threadWaiters: peers that wait in POST /api/thread-wait for a change to threads they show.
var threadWaiters = struct {
	sync.Mutex
	m      map[chan struct{}]bool
	seq    int64
	recent []threadChange
}{m: map[chan struct{}]bool{}}

func threadWaiterCount() int {
	threadWaiters.Lock()
	defer threadWaiters.Unlock()
	return len(threadWaiters.m)
}

func wakeThreadWaiters(c threadChange) {
	threadWaiters.Lock()
	defer threadWaiters.Unlock()
	threadWaiters.seq++
	c.Seq = threadWaiters.seq
	threadWaiters.recent = append(threadWaiters.recent, c)
	if len(threadWaiters.recent) > threadWaitRecentCap {
		threadWaiters.recent = append([]threadChange(nil), threadWaiters.recent[len(threadWaiters.recent)-threadWaitRecentCap:]...)
	}
	for ch := range threadWaiters.m {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

const threadWaitMax = 25 * time.Second

// drainThreadChangesLocked returns retained changes for want after cursor, or reset=true if history overflowed.
func drainThreadChangesLocked(cursor int64, want map[string]bool) (changes []threadChange, nextSeq int64, reset bool) {
	nextSeq = threadWaiters.seq
	if cursor > 0 && len(threadWaiters.recent) > 0 && cursor < threadWaiters.recent[0].Seq-1 {
		return nil, nextSeq, true
	}
	if cursor > threadWaiters.seq {
		return nil, nextSeq, true
	}
	for _, c := range threadWaiters.recent {
		if c.Seq > cursor && want[c.ID] {
			changes = append(changes, c)
		}
	}
	return changes, nextSeq, false
}

// serveThreadWait marks ids as shown for the caller, then answers with changes after in.After (or none after 25 s).
func serveThreadWait(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Client string   `json:"client"`
		IDs    []string `json:"ids"`
		After  int64    `json:"after"`
		Gen    string   `json:"gen"`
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
	out := []threadChange{}
	sigCh := make(chan struct{}, 1)
	threadWaiters.Lock()
	if in.Gen != "" && in.Gen != threadWaitGen {
		curSeq := threadWaiters.seq
		threadWaiters.Unlock()
		writeJSON(w, map[string]any{"changes": out, "seq": curSeq, "gen": threadWaitGen, "reset": true})
		return
	}
	cursor := threadWaiters.seq
	if in.After > 0 {
		replayed, curSeq, reset := drainThreadChangesLocked(in.After, want)
		if reset {
			threadWaiters.Unlock()
			writeJSON(w, map[string]any{"changes": out, "seq": curSeq, "gen": threadWaitGen, "reset": true})
			return
		}
		if len(replayed) > 0 {
			threadWaiters.Unlock()
			writeJSON(w, map[string]any{"changes": replayed, "seq": curSeq, "gen": threadWaitGen})
			return
		}
		cursor = curSeq
	}
	threadWaiters.m[sigCh] = true
	threadWaiters.Unlock()
	defer func() {
		threadWaiters.Lock()
		delete(threadWaiters.m, sigCh)
		threadWaiters.Unlock()
	}()
	timeout := time.NewTimer(threadWaitMax)
	defer timeout.Stop()
	var settle <-chan time.Time
	reset := false
	for {
		select {
		case <-sigCh:
			threadWaiters.Lock()
			got, nextSeq, overflow := drainThreadChangesLocked(cursor, want)
			cursor = nextSeq
			threadWaiters.Unlock()
			if overflow {
				reset = true
				break
			}
			if len(got) > 0 {
				out = append(out, got...)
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
	resp := map[string]any{"changes": out, "seq": cursor, "gen": threadWaitGen}
	if reset {
		resp["reset"] = true
	}
	writeJSON(w, resp)
}

// startPeerThreadRelay long-polls each peer for changes to its threads that a device here shows,
// and sends them on as {kind:"thread", id, machine, parts}.
func startPeerThreadRelay() {
	go func() {
		running := map[string]bool{}
		peerSeq := map[string]int64{}
		peerGen := map[string]string{}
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
				after := peerSeq[name]
				gen := peerGen[name]
				mu.Unlock()
				if busy {
					continue
				}
				go func(name string, ids []string, after int64, gen string) {
					defer func() { mu.Lock(); delete(running, name); mu.Unlock() }()
					changes, seq, newGen, reset, err := peerThreadWait(name, ids, after, gen)
					if err != nil {
						time.Sleep(10 * time.Second)
						return
					}
					mu.Lock()
					if newGen != "" && newGen != peerGen[name] {
						peerGen[name] = newGen
						peerSeq[name] = seq
					} else if seq > peerSeq[name] || reset {
						peerSeq[name] = seq
					}
					mu.Unlock()
					if reset {
						for _, id := range ids {
							publishV3Event(V3Event{"kind": "thread", "id": id, "machine": name, "parts": []string{"items", "queue", "question", "children"}})
						}
						return
					}
					for _, c := range changes {
						publishV3Event(V3Event{"kind": "thread", "id": c.ID, "machine": name, "parts": c.Parts})
					}
				}(name, ids, after, gen)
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

func peerThreadWait(name string, ids []string, after int64, gen string) ([]threadChange, int64, string, bool, error) {
	p, ok := peerByName(name)
	if !ok {
		return nil, 0, "", false, fmt.Errorf("no peer %s", name)
	}
	u, ips, err := peerURLAllowedIPs(p.URL)
	if err != nil {
		return nil, 0, "", false, err
	}
	host, _ := os.Hostname()
	payload := map[string]any{"client": host, "ids": ids}
	if after > 0 {
		payload["after"] = after
	}
	if gen != "" {
		payload["gen"] = gen
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, u.String()+"/api/thread-wait", bytes.NewReader(body))
	if err != nil {
		return nil, 0, "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Content-Type", "application/json")
	c, tr := peerHTTPClientForIPs(u, ips, threadWaitMax+10*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, "", false, fmt.Errorf("peer %s: %s", name, resp.Status)
	}
	var out struct {
		Changes []threadChange `json:"changes"`
		Seq     int64          `json:"seq"`
		Gen     string         `json:"gen"`
		Reset   bool           `json:"reset"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	return out.Changes, out.Seq, out.Gen, out.Reset, err
}
