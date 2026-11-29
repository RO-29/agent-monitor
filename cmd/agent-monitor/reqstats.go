package main

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// reqStats counts requests per route shape since the last reset, to find pages that ask too often.
var reqStats = struct {
	sync.Mutex
	since time.Time
	n     map[string]int
}{since: time.Now(), n: map[string]int{}}

var reIDSeg = regexp.MustCompile(`^(claude:|codex:|lg_|th_|orch:)?[0-9a-f-]{8,}$|^[0-9]+$|^[A-Za-z0-9_-]{20,}$`)

// routeShape replaces id-like path parts with *, so one route counts once whatever the id.
func routeShape(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		if strings.Contains(s, ":") || reIDSeg.MatchString(s) {
			parts[i] = "*"
		}
	}
	return strings.Join(parts, "/")
}

func countRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/debug/requests" {
			k := r.Method + " " + routeShape(r.URL.Path)
			reqStats.Lock()
			reqStats.n[k]++
			reqStats.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func handleReqStats(w http.ResponseWriter, r *http.Request) {
	reqStats.Lock()
	type row struct {
		Route string  `json:"route"`
		N     int     `json:"n"`
		PerM  float64 `json:"perMin"`
	}
	mins := max(time.Since(reqStats.since).Minutes(), 1.0/60)
	out := make([]row, 0, len(reqStats.n))
	for k, n := range reqStats.n {
		out = append(out, row{k, n, float64(n) / mins})
	}
	secs := int(time.Since(reqStats.since).Seconds())
	if r.URL.Query().Get("reset") == "1" {
		reqStats.since, reqStats.n = time.Now(), map[string]int{}
	}
	reqStats.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].N > out[j].N })
	writeJSON(w, map[string]any{"seconds": secs, "routes": out})
}
