package main

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"os"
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
			if id != "" && !seen[id] && !isDrivenID(id) {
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

// threadParts returns one signature per part of an open watched thread: its transcript, terminal queue and question.
func threadParts(id string) map[string]string {
	out := map[string]string{}
	if p := transcriptOfSession(id); p != "" {
		if st, err := os.Stat(p); err == nil {
			out["items"] = fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
		}
	}
	if cv, _, err := cliQueueView(id, false); err == nil && cv != nil {
		out["queue"] = jsonSig(cv)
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
			if v3Listeners() == 0 {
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
				}
			}
			last = next
		}
	}()
}
