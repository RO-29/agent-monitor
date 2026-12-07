package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func localReq(method, token string) *http.Request {
	r := httptest.NewRequest(method, "/api/session/prompt/claude:x", strings.NewReader("{}"))
	r.RemoteAddr = "127.0.0.1:40000"
	r.Host = "localhost:7777"
	if token != "" {
		r.Header.Set(localTokenHeader, token)
	}
	return r
}

func localHandler() http.Handler {
	return authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
}

func TestLocalTokenFileModeAndRotation(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	first := readLocalToken()
	if len(first) != 64 {
		t.Fatalf("token length %d, want 64 hex chars", len(first))
	}
	for _, p := range []string{localTokenPath(), localTokenHdrPath()} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v mode %v", p, err, st)
		}
	}
	hdr, _ := os.ReadFile(localTokenHdrPath())
	if string(hdr) != localTokenHeader+": "+first+"\n" {
		t.Fatal("header file does not hold the full header line")
	}
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	if second := readLocalToken(); second == first || !localTokenMatches(second) || localTokenMatches(first) {
		t.Fatal("rotation must replace the token and drop the old one")
	}
}

func TestLocalStrictBlocksUnverifiedPost(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	t.Setenv("AGENT_MONITOR_LOCAL_STRICT", "1")
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	h := localHandler()
	for _, c := range []struct {
		method, tok string
		want        int
	}{
		{"POST", "", 401}, {"POST", "wrong", 401}, {"DELETE", "", 401},
		{"POST", readLocalToken(), 200}, {"GET", "", 200},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, localReq(c.method, c.tok))
		// 401 means "signed in like a remote device": any 4xx refusal is right.
		if (c.want == 401 && (w.Code < 400 || w.Code >= 500)) || (c.want != 401 && w.Code != c.want) {
			t.Errorf("%s token=%v: got %d want %d", c.method, c.tok != "", w.Code, c.want)
		}
	}
}

func TestLocalNonStrictAllowsAndLogs(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	t.Setenv("AGENT_MONITOR_LOCAL_STRICT", "")
	if err := rotateLocalToken(); err != nil {
		t.Fatal(err)
	}
	accessLog.Lock()
	accessLog.f = nil
	accessLog.Unlock()
	h := localHandler()
	for _, tok := range []string{"", readLocalToken()} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, localReq("POST", tok))
		if w.Code != 200 {
			t.Fatalf("non-strict POST got %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, localReq("GET", ""))
	accessLog.Lock()
	if accessLog.f != nil {
		accessLog.f.Close()
		accessLog.f = nil
	}
	accessLog.Unlock()
	b, _ := os.ReadFile(stateDir() + "/access.log")
	log := string(b)
	if strings.Count(log, `"caller":"local"`) != 1 || strings.Count(log, `"caller":"local:verified"`) != 1 || strings.Count(log, "\n") != 2 {
		t.Fatalf("want 2 lines (one per POST, no GET), got:\n%s", log)
	}
	if strings.Contains(log, readLocalToken()) {
		t.Fatal("the token must never reach the access log")
	}
}

func TestLocalWriteThroughProxyHostMustSignIn(t *testing.T) {
	t.Setenv("AGENT_MONITOR_LOCAL_STRICT", "")
	h := localHandler()
	r := localReq("POST", "")
	r.Host = "monitor.example.com"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code == 200 {
		t.Fatal("an unverified loopback write with a foreign Host was admitted")
	}
	r = localReq("GET", "")
	r.Host = "monitor.example.com"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("a loopback read got %d", w.Code)
	}
}
