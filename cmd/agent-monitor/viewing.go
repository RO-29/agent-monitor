package main

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// viewing: the threads that a web tab or the iPhone shows on screen now; each report lapses after 45 s.
var viewing = struct {
	sync.Mutex
	by map[string]viewReport
}{by: map[string]viewReport{}}

type viewReport struct {
	ids   []string
	until time.Time
}

const viewTTL = 45 * time.Second

func setViewing(client string, ids []string, now time.Time) {
	viewing.Lock()
	if len(ids) == 0 {
		delete(viewing.by, client)
		viewing.Unlock()
		return
	}
	if len(ids) > 8 {
		ids = ids[:8]
	}
	viewing.by[client] = viewReport{ids: ids, until: now.Add(viewTTL)}
	viewing.Unlock()
	for _, id := range ids {
		if p := directTranscriptOfSession(id); p != "" {
			WakeTail(p)
		}
		if store != nil {
			if s := store.Get(id); s != nil && s.Tool == ToolClaude && s.TranscriptPath != "" && !claudeTailed(s.SessionID) {
				ensureClaudeTail(store, s.TranscriptPath, s.SessionID, s.Cwd)
			}
		}
	}
	wakeThreadPush()
}

// threadOnScreen is true when some device shows this thread or session now.
func threadOnScreen(id string, now time.Time) bool {
	if id == "" {
		return false
	}
	viewing.Lock()
	if len(viewing.by) == 0 {
		viewing.Unlock()
		return false
	}
	var buf [8]string
	active := buf[:0]
	for k, v := range viewing.by {
		if now.After(v.until) {
			delete(viewing.by, k)
			continue
		}
		for _, x := range v.ids {
			if x == id {
				viewing.Unlock()
				return true
			}
			active = append(active, x)
		}
	}
	viewing.Unlock()
	if len(active) == 0 {
		return false
	}
	root := cachedThreadOf()[id]
	if root == "" || root == id {
		return false
	}
	for _, x := range active {
		if x == root {
			return true
		}
	}
	return false
}

func registerViewingRoute(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/thread-wait", serveThreadWait)
	mux.HandleFunc("POST /api/viewing", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Client string   `json:"client"`
			IDs    []string `json:"ids"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b) != nil || b.Client == "" || len(b.Client) > 80 {
			writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "send {client, ids}"})
			return
		}
		setViewing(b.Client, b.IDs, time.Now())
		writeJSON(w, map[string]any{"ok": true})
	})
}
