package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	peerMaxRequestBytes  = 1 << 20
	peerMaxResponseBytes = 16 << 20
)

// Peer is another machine whose daemon granted this one access; the token is that machine's grant.
type Peer struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Token   string `json:"token,omitempty"`
	Level   string `json:"level"`
	AddedAt int64  `json:"addedAt"`
}

var peerStore = struct {
	sync.Mutex
	peers      []Peer
	read       bool
	corruptErr error
}{}

func peersPath() string { return filepath.Join(stateDir(), "peers.json") }

func loadPeersLocked() {
	if peerStore.read {
		return
	}
	peerStore.read = true
	peerStore.corruptErr = nil
	b, err := os.ReadFile(peersPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		peerStore.corruptErr = fmt.Errorf("read peers.json: %w", err)
		return
	}
	if len(bytes.TrimSpace(b)) == 0 {
		badPath := peersPath() + ".bad"
		rerr := os.Rename(peersPath(), badPath)
		peerStore.peers = nil
		if rerr != nil {
			peerStore.corruptErr = fmt.Errorf("peers.json was empty (rename failed: %w)", rerr)
		} else {
			peerStore.corruptErr = fmt.Errorf("peers.json was empty and moved to %s", badPath)
		}
		return
	}
	if err := json.Unmarshal(b, &peerStore.peers); err != nil {
		badPath := peersPath() + ".bad"
		rerr := os.Rename(peersPath(), badPath)
		log.Printf("peers: corrupt %s moved to %s (rename err=%v): %v", peersPath(), badPath, rerr, err)
		peerStore.peers = nil
		if rerr != nil {
			peerStore.corruptErr = fmt.Errorf("peers.json was corrupt (rename failed: %w)", rerr)
		} else {
			peerStore.corruptErr = fmt.Errorf("peers.json was corrupt and moved to %s", badPath)
		}
	}
}

func savePeersListLocked(peers []Peer) error {
	if peerStore.corruptErr != nil {
		return peerStore.corruptErr
	}
	b, _ := json.MarshalIndent(peers, "", "  ")
	tmp := peersPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, peersPath())
}

func savePeersLocked() error {
	return savePeersListLocked(peerStore.peers)
}

func peerByName(name string) (Peer, bool) {
	peerStore.Lock()
	defer peerStore.Unlock()
	loadPeersLocked()
	for _, p := range peerStore.peers {
		if p.Name == name {
			return p, true
		}
	}
	return Peer{}, false
}

// peerLoopbackOK lets tests reach an in-process peer; it is never set outside tests.
var peerLoopbackOK bool

var peerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,40}$`)

// peerURLAllowedIPs validates a peer URL and returns all resolved IPs to dial directly.
func peerURLAllowedIPs(raw string) (*url.URL, []net.IP, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.User != nil || u.RawQuery != "" {
		return nil, nil, errors.New("give the peer as http://<tailscale-ip>:7777")
	}
	ips, err := net.LookupIP(u.Hostname())
	if err != nil || len(ips) == 0 {
		return nil, nil, fmt.Errorf("cannot resolve %s", u.Hostname())
	}
	own := map[string]bool{}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				own[n.IP.String()] = true
			}
		}
	}
	for _, ip := range ips {
		if peerLoopbackOK && ip.IsLoopback() {
			continue
		}
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || own[ip.String()] {
			return nil, nil, fmt.Errorf("%s is this machine or a local address", ip)
		}
	}
	return u, ips, nil
}

// peerURLAllowed refuses loopback, link-local, unspecified, or local machine addresses.
func peerURLAllowed(raw string) (*url.URL, error) {
	u, _, err := peerURLAllowedIPs(raw)
	return u, err
}

// peerHTTPClientForIPs dials only the validated IPs in order to prevent DNS rebinding while preserving dual-stack fallback.
func peerHTTPClientForIPs(u *url.URL, ips []net.IP, timeout time.Duration) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{Timeout: min(timeout, 5*time.Second)}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				if u.Scheme == "https" {
					port = "443"
				} else {
					port = "80"
				}
			}
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("no validated peer IP")
			}
			return nil, lastErr
		},
	}
	if u.Scheme == "https" {
		tr.TLSClientConfig = &tls.Config{ServerName: u.Hostname()}
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: peerClient.CheckRedirect,
	}, tr
}

// peerClient never follows redirects: a peer answers itself or not at all.
var peerClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// claimPeer trades a machine pairing code from the peer for that peer's grant token.
func claimPeer(rawURL, code, name string) (Peer, error) {
	peerStore.Lock()
	loadPeersLocked()
	corruptErr := peerStore.corruptErr
	peerStore.Unlock()
	if corruptErr != nil {
		return Peer{}, corruptErr
	}
	u, ips, err := peerURLAllowedIPs(rawURL)
	if err != nil {
		return Peer{}, err
	}
	body, _ := json.Marshal(map[string]string{"code": strings.TrimSpace(code)})
	c, tr := peerHTTPClientForIPs(u, ips, peerClient.Timeout)
	defer tr.CloseIdleConnections()
	resp, err := c.Post(u.String()+"/api/devices/session", "application/json", bytes.NewReader(body))
	if err != nil {
		return Peer{}, fmt.Errorf("cannot reach %s: %v", u.Host, err)
	}
	defer resp.Body.Close()
	var out struct {
		Token  string `json:"token"`
		Error  string `json:"error"`
		Device struct {
			Name  string `json:"name"`
			Kind  string `json:"kind"`
			Level string `json:"level"`
		} `json:"device"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		return Peer{}, fmt.Errorf("the peer refused the code: %s", firstOf(out.Error, resp.Status))
	}
	if out.Device.Kind != "machine" || !strings.HasPrefix(out.Token, deviceTokenPrefix) {
		return Peer{}, errors.New("that code is not a machine pairing code; create one under Machines on the other machine")
	}
	if name == "" {
		name = u.Hostname()
	}
	if !peerNameRe.MatchString(name) {
		return Peer{}, errors.New("name: letters, digits, dot, dash or underscore, up to 41 characters")
	}
	p := Peer{Name: name, URL: u.String(), Token: out.Token, Level: out.Device.Level, AddedAt: time.Now().UnixMilli()}
	peerStore.Lock()
	defer peerStore.Unlock()
	loadPeersLocked()
	next := make([]Peer, 0, len(peerStore.peers)+1)
	for _, o := range peerStore.peers {
		if o.Name != name {
			next = append(next, o)
		}
	}
	next = append(next, p)
	if err := savePeersListLocked(next); err != nil {
		return Peer{}, err
	}
	peerStore.peers = next
	return p, nil
}

// peerRoutes are the only peer routes the proxy passes on; the peer still checks its own grant level.
var peerRoutes = []struct {
	method string
	re     *regexp.Regexp
}{
	{"GET", regexp.MustCompile(`^(needs-you|sessions|health|usage/limits|v3/threads|orch/threads|bg/running|bg/output)$`)},
	{"GET", regexp.MustCompile(`^session/[A-Za-z0-9:._-]{1,120}/(items|place|cli-queue|children|question|resolve)$`)},
	{"GET", regexp.MustCompile(`^session/[A-Za-z0-9:._-]{1,120}/children/[A-Za-z0-9:._-]{1,120}/items$`)},
	{"GET", regexp.MustCompile(`^(thread|session)/[A-Za-z0-9:._-]{1,120}/capabilities$`)},
	{"GET", regexp.MustCompile(`^(queue|orch/threads)/[A-Za-z0-9:._-]{1,120}$`)},
	{"GET", regexp.MustCompile(`^orch/threads/[A-Za-z0-9:._-]{1,120}/messages$`)},
	{"POST", regexp.MustCompile(`^approvals/([A-Za-z0-9_-]{1,80}|codex-hook:[A-Za-z0-9_-]{1,80}|codex-bridge:[1-9][0-9]{0,9}:(s:[A-Za-z0-9_.-]{1,128}|n:-?[0-9]{1,20})|cursor-daemon:[A-Za-z0-9_-]{1,128}:[A-Za-z0-9_.-]{1,128})/decide$`)},
	{"POST", regexp.MustCompile(`^session/prompt/[A-Za-z0-9:._-]{1,120}$`)},
	{"POST", regexp.MustCompile(`^session/resume/[A-Za-z0-9:._-]{1,120}$`)},
	{"POST", regexp.MustCompile(`^session/[A-Za-z0-9:._-]{1,120}/(answer|cli-queue/send|cli-queue/clear-draft)$`)},
	{"POST", regexp.MustCompile(`^queue/[A-Za-z0-9:._-]{1,120}$`)},
	{"POST", regexp.MustCompile(`^orch/continue(/preview)?$`)},
	{"POST", regexp.MustCompile(`^bg/stop$`)},
	{"POST", regexp.MustCompile(`^orch/threads/[A-Za-z0-9:._-]{1,120}/interrupt$`)},
}

func peerRouteAllowed(method, rest string) bool {
	for _, r := range peerRoutes {
		if r.method == method && r.re.MatchString(rest) {
			return true
		}
	}
	return false
}

// servePeerProxy passes one allowed request to a peer with this machine's grant token. The request is
// built from scratch: no cookie, header or credential of the caller goes to the peer, and only JSON
// comes back.
func servePeerProxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/m/")
	name, rest, ok := strings.Cut(rest, "/api/")
	if !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "use /api/m/<peer>/api/<route>"})
		return
	}
	p, found := peerByName(name)
	if !found {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no such peer"})
		return
	}
	if slices.ContainsFunc(strings.Split(rest, "/"), func(seg string) bool { return seg == "." || seg == ".." }) || !peerRouteAllowed(r.Method, rest) {
		writeJSONStatus(w, http.StatusForbidden, map[string]any{
			"error": "agent-monitor does not pass this route to other machines",
			"code":  "route_not_proxied",
		})
		return
	}
	u, ips, err := peerURLAllowedIPs(p.URL)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var body io.Reader
	if r.Method == http.MethodPost {
		if r.ContentLength > peerMaxRequestBytes {
			writeJSONStatus(w, http.StatusRequestEntityTooLarge, map[string]any{
				"error": "request body exceeds 1 MiB limit",
				"code":  "payload_too_large",
			})
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, peerMaxRequestBytes+1))
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad body"})
			return
		}
		if len(b) > peerMaxRequestBytes {
			writeJSONStatus(w, http.StatusRequestEntityTooLarge, map[string]any{
				"error": "request body exceeds 1 MiB limit",
				"code":  "payload_too_large",
			})
			return
		}
		body = bytes.NewReader(b)
	}
	target := u.String() + "/api/" + rest
	if q := r.URL.Query(); len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Accept", "application/json")
	if g := r.Header.Get("X-Agent-Generation"); g != "" {
		req.Header.Set("X-Agent-Generation", g)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c, tr := peerHTTPClientForIPs(u, ips, peerClient.Timeout)
	defer tr.CloseIdleConnections()
	resp, err := c.Do(req)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "peer unreachable: " + err.Error(), "peer": p.Name})
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			msg := strings.TrimSpace(string(raw))
			code := "peer_not_found"
			if resp.StatusCode == http.StatusMethodNotAllowed {
				code = "peer_method_not_allowed"
			} else if resp.StatusCode == http.StatusNotImplemented {
				code = "peer_not_implemented"
			}
			writeJSONStatus(w, resp.StatusCode, map[string]any{
				"error": firstOf(msg, http.StatusText(resp.StatusCode)),
				"code":  code,
				"peer":  p.Name,
			})
			return
		}
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "the peer answered with " + firstOf(ct, "no content type"), "peer": p.Name})
		return
	}
	if resp.ContentLength > peerMaxResponseBytes {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{
			"error": "peer response exceeds 16 MiB limit",
			"code":  "peer_response_too_large",
			"peer":  p.Name,
		})
		return
	}
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, peerMaxResponseBytes+1))
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": "peer response read failed: " + err.Error(), "peer": p.Name})
		return
	}
	if len(respBody) > peerMaxResponseBytes {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{
			"error": "peer response exceeds 16 MiB limit",
			"code":  "peer_response_too_large",
			"peer":  p.Name,
		})
		return
	}
	if !json.Valid(respBody) {
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{
			"error": "peer returned invalid JSON",
			"code":  "peer_invalid_json",
			"peer":  p.Name,
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// peerHealth is what a peer's /api/health says about it and about this machine's grant there.
type peerHealth struct {
	Status     string
	Level      string
	Machine    string
	APIVersion int
	Features   []string
}

// peerStatus asks each peer for its health with a short timeout; it never fails the list.
func peerStatus(ps []Peer) map[string]peerHealth {
	out := map[string]peerHealth{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			h := peerHealth{Status: "offline", Level: p.Level}
			u, ips, err := peerURLAllowedIPs(p.URL)
			if err != nil {
				mu.Lock()
				out[p.Name] = h
				mu.Unlock()
				return
			}
			req, _ := http.NewRequest(http.MethodGet, u.String()+"/api/health", nil)
			req.Header.Set("Authorization", "Bearer "+p.Token)
			c, tr := peerHTTPClientForIPs(u, ips, 3*time.Second)
			defer tr.CloseIdleConnections()
			if resp, err := c.Do(req); err == nil {
				switch resp.StatusCode {
				case http.StatusOK:
					h.Status = "online"
					var b struct {
						Level      string   `json:"level"`
						Machine    string   `json:"machine"`
						APIVersion int      `json:"apiVersion"`
						Features   []string `json:"features"`
					}
					if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&b) == nil {
						if b.Level == "view" || b.Level == "control" {
							h.Level = b.Level // the grant as the peer sees it now
						}
						h.Machine = b.Machine
						h.APIVersion = b.APIVersion
						h.Features = b.Features
					}
				case http.StatusUnauthorized:
					h.Status = "revoked"
				default:
					h.Status = "error " + resp.Status
				}
				resp.Body.Close()
			}
			mu.Lock()
			out[p.Name] = h
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}

func registerPeerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/peers", func(w http.ResponseWriter, r *http.Request) {
		peerStore.Lock()
		loadPeersLocked()
		ps := append([]Peer(nil), peerStore.peers...)
		peerStore.Unlock()
		st := peerStatus(ps)
		out := []map[string]any{}
		for _, p := range ps {
			h := st[p.Name]
			entry := map[string]any{"name": p.Name, "url": p.URL, "level": h.Level, "addedAt": p.AddedAt, "status": h.Status, "machine": h.Machine}
			if h.APIVersion > 0 {
				entry["apiVersion"] = h.APIVersion
			}
			if len(h.Features) > 0 {
				entry["features"] = h.Features
			}
			out = append(out, entry)
		}
		sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
		writeJSON(w, map[string]any{"peers": out})
	})
	mux.HandleFunc("POST /api/peers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL  string `json:"url"`
			Code string `json:"code"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		p, err := claimPeer(in.URL, in.Code, in.Name)
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]any{"ok": true, "peer": map[string]any{"name": p.Name, "url": p.URL, "level": p.Level}})
	})
	mux.HandleFunc("DELETE /api/peers/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		peerStore.Lock()
		defer peerStore.Unlock()
		loadPeersLocked()
		kept, found := peerStore.peers[:0], false
		for _, p := range peerStore.peers {
			if p.Name == name {
				found = true
				continue
			}
			kept = append(kept, p)
		}
		if !found {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no such peer"})
			return
		}
		peerStore.peers = kept
		if err := savePeersLocked(); err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/m/", servePeerProxy)
}
