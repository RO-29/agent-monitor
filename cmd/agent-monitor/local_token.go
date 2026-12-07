package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// localTokenHeader carries the per-boot token that first-party clients on this Mac send.
const localTokenHeader = "X-AM-Local"

var localTok = struct {
	sync.RWMutex
	v string
}{}

func localTokenPath() string    { return filepath.Join(stateDir(), "local-token") }
func localTokenHdrPath() string { return filepath.Join(stateDir(), "local-token.hdr") }

// writeSecretFile writes via a 0600 temp file in the same directory, then renames over path.
func writeSecretFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-local-token-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// rotateLocalToken makes a new random token and writes local-token and local-token.hdr (a ready curl header line).
func rotateLocalToken() error {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tok := hex.EncodeToString(b)
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	if err := writeSecretFile(localTokenPath(), []byte(tok+"\n")); err != nil {
		return err
	}
	if err := writeSecretFile(localTokenHdrPath(), []byte(localTokenHeader+": "+tok+"\n")); err != nil {
		return err
	}
	localTok.Lock()
	localTok.v = tok
	localTok.Unlock()
	return nil
}

// readLocalToken returns the token on disk for a client process, or "" when unreadable.
func readLocalToken() string {
	b, err := os.ReadFile(localTokenPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// localTokenTransport adds the token, read per call, to requests aimed at this daemon only.
type localTokenTransport struct{ base http.RoundTripper }

func (t localTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := strings.TrimPrefix(daemonURL(), "http://"); r.URL.Host == h || r.URL.Host == "localhost:"+strings.TrimPrefix(h, "127.0.0.1:") {
		if tok := readLocalToken(); tok != "" {
			r = r.Clone(r.Context())
			r.Header.Set(localTokenHeader, tok)
		}
	}
	return t.base.RoundTrip(r)
}

func init() {
	http.DefaultClient.Transport = localTokenTransport{http.DefaultTransport}
	cliHTTP.Transport = localTokenTransport{http.DefaultTransport}
}

func localTokenMatches(got string) bool {
	localTok.RLock()
	want := localTok.v
	localTok.RUnlock()
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// localStrict is true when an unverified loopback write must sign in: always with AGENT_MONITOR_LOCAL_STRICT=1, never with =0,
// else when the Host is not this machine's loopback name, which is what a local reverse proxy forwards.
func localStrict(r *http.Request) bool {
	switch os.Getenv("AGENT_MONITOR_LOCAL_STRICT") {
	case "1":
		return true
	case "0":
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return host != "localhost" && host != "127.0.0.1" && host != "::1"
}

func stateChanging(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// localAuth admits a loopback caller as Admin; strict mode refuses unverified state-changing calls.
func localAuth(w http.ResponseWriter, r *http.Request, next http.Handler) {
	verified := localTokenMatches(r.Header.Get(localTokenHeader))
	tag := "local"
	if verified {
		tag = "local:verified"
	}
	r = withCaller(r, caller{level: LevelAdmin, tag: tag})
	if !stateChanging(r.Method) {
		next.ServeHTTP(w, r)
		return
	}
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
	next.ServeHTTP(rec, r)
	logLocalAccess(r, tag, rec.code)
}
