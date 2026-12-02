package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const tailscaleFixture = `{"BackendState":"Running","Self":{"DNSName":"mac.example.ts.net.","TailscaleIPs":["fd7a:115c:a1e0::1","100.64.0.1"]}}`

func TestParseTailscaleStatus(t *testing.T) {
	s, err := parseTailscaleStatus([]byte(tailscaleFixture))
	if err != nil || s.DNSName != "mac.example.ts.net" || s.IP != "100.64.0.1" {
		t.Fatalf("got %+v, %v", s, err)
	}
	out := formatTailscalePair(s, 4821)
	for _, w := range []string{"AGENT_MONITOR_BIND=100.64.0.1", "AGENT_MONITOR_ALLOWED_HOSTS=mac.example.ts.net", "AGENT_MONITOR_PAIR_BASE=http://mac.example.ts.net:4821"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in %s", w, out)
		}
	}
	if _, err := parseTailscaleStatus([]byte(`{"BackendState":"NeedsLogin","Self":{}}`)); err == nil {
		t.Error("stopped backend accepted")
	}
	if _, err := parseTailscaleStatus([]byte(`nope`)); err == nil {
		t.Error("bad json accepted")
	}
}

func TestBuildSetup(t *testing.T) {
	base := []doctorCheck{{Name: "tmux found", OK: true, Required: true}, {Name: "daemon reachable", OK: false, Required: true, Fix: "start"}}
	r := buildSetup(base, 2, 0)
	if r.Ready || r.Paired || len(r.Checks) != 4 {
		t.Fatalf("unexpected %+v", r)
	}
	r = buildSetup(base[:1], 1, 1)
	if !r.Ready || !r.Paired || !r.Checks[1].OK || !r.Checks[2].OK {
		t.Fatalf("unexpected %+v", r)
	}
	if r = buildSetup(base[:1], 0, 1); r.Ready {
		t.Fatal("ready with zero sessions")
	}
}

func TestSetupRouteShape(t *testing.T) {
	mux := http.NewServeMux()
	registerSetupRoute(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/setup", nil))
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	for _, k := range []string{`"checks"`, `"sessions"`, `"paired"`, `"ready"`, "first session seen", "phone paired"} {
		if !strings.Contains(body, k) {
			t.Errorf("missing %s in %s", k, body)
		}
	}
	if strings.Contains(body, "token") {
		t.Errorf("response mentions a token: %s", body)
	}
}
