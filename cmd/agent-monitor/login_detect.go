package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// LoginFlow is a terminal that waits for the person: a CLI sign-in, a password prompt, or an interactive run.
type LoginFlow struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // device, callback, paste, password, run
	CLI       string `json:"cli,omitempty"`
	URL       string `json:"url,omitempty"`
	Code      string `json:"code,omitempty"`
	Port      int    `json:"port,omitempty"`
	NeedEnter bool   `json:"needEnter,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Screen    string `json:"screen,omitempty"` // a run's last lines
	SessionID string `json:"sessionId,omitempty"`
	RunID     string `json:"runId,omitempty"`
	Command   string `json:"command,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Title     string `json:"title,omitempty"`
	At        int64  `json:"at"`
	target    string
}

var (
	reLoginURL    = regexp.MustCompile(`https?://[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]+`)
	reURLTail     = regexp.MustCompile(`^[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]+$`)
	reLineLead    = regexp.MustCompile(`^[\s│┃|⎿>•●*]+`)
	rePassword    = regexp.MustCompile(`(?i)^(\[sudo\] )?(.{0,80}?\s)?(password|passphrase|passcode|pin)( for [^:]{1,160})?( \([^)]{0,60}\))?:\s*$`)
	reDeviceCode  = regexp.MustCompile(`\b([A-Z0-9]{4,5}-[A-Z0-9]{4,5})\b`)
	reCodeWord    = regexp.MustCompile(`[Cc][Oo][Dd][Ee][^A-Za-z0-9%]{1,6}([A-Z0-9]{6,12})\b`)
	rePastePrompt = regexp.MustCompile(`(?i)(paste|enter|type)\s+(the\s+|your\s+)?(authori[sz]ation\s+|verification\s+|auth\s+|one-time\s+)?code|code here`)
	reLoginDone   = regexp.MustCompile(`(?i)(success|logged in|login complete|authenticated as|authentication complete|you are now|signed in|\berror\b|failed|denied|expired\b|timed out|cancel+ed|"tenantId")`)
	rePressEnter  = regexp.MustCompile(`(?i)press enter to open`)
	reDevicePage  = regexp.MustCompile(`(?i)device|activate|login|connect|verify|signin|oauth|auth`)
)

// detectLogin reads a screen; nil means nothing on it waits for the person.
func detectLogin(screen string) *LoginFlow {
	raw := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	lines := make([]string, len(raw))
	for i, l := range raw {
		lines[i] = strings.TrimRight(reLineLead.ReplaceAllString(reANSI.ReplaceAllString(l, ""), ""), " \t\r")
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] == "" {
			continue
		}
		if rePassword.MatchString(lines[i]) {
			return &LoginFlow{Kind: "password", Prompt: lines[i]}
		}
		break
	}
	urls := joinedURLs(lines)
	for k := len(urls) - 1; k >= 0; k-- {
		u := urls[k]
		after := strings.Join(lines[u.end+1:], "\n")
		if reLoginDone.MatchString(after) {
			return nil // the newest sign-in on screen has already ended
		}
		pu, err := url.Parse(u.url)
		if err != nil || pu.Host == "" {
			continue
		}
		q := pu.Query()
		cli := loginCLI(pu.Hostname(), u.url)
		if port := localPort(q.Get("redirect_uri")); port > 0 {
			return &LoginFlow{Kind: "callback", URL: u.url, Port: port, CLI: cli}
		}
		near := strings.Join(lines[max(0, u.start-8):min(len(lines), u.end+5)], "\n")
		if code := deviceCode(near, reDevicePage.MatchString(pu.Host+pu.Path)); code != "" {
			return &LoginFlow{Kind: "device", URL: u.url, Code: code, CLI: cli, NeedEnter: rePressEnter.MatchString(after + "\n" + near)}
		}
		if (q.Get("response_type") == "code" || q.Get("client_id") != "") && rePastePrompt.MatchString(after+"\n"+near) {
			return &LoginFlow{Kind: "paste", URL: u.url, CLI: cli}
		}
	}
	return nil
}

type screenURL struct {
	url        string
	start, end int
}

// joinedURLs puts back a URL the terminal wrapped onto several lines.
func joinedURLs(lines []string) []screenURL {
	var out []screenURL
	for i := 0; i < len(lines); i++ {
		locs := reLoginURL.FindAllStringIndex(lines[i], -1)
		for n, loc := range locs {
			u, end := lines[i][loc[0]:loc[1]], i
			if n == len(locs)-1 && loc[1] == len(lines[i]) && len(lines[i]) >= 40 {
				for end+1 < len(lines) {
					next := strings.TrimSpace(lines[end+1])
					if next == "" || !reURLTail.MatchString(next) {
						break
					}
					u += next
					end++
				}
			}
			out = append(out, screenURL{url: strings.TrimRight(u, ".,;)'\""), start: i, end: end})
			if end > i {
				i = end
				break
			}
		}
	}
	return out
}

func localPort(redirect string) int {
	ru, err := url.Parse(redirect)
	if err != nil || ru.Scheme != "http" || !isLoopbackName(ru.Hostname()) {
		return 0
	}
	p, err := strconv.Atoi(ru.Port())
	if err != nil || p <= 0 || p > 65535 {
		return 0
	}
	return p
}

func isLoopbackName(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func deviceCode(near string, devicePage bool) string {
	prev := false
	for _, ln := range strings.Split(near, "\n") {
		ln = reLoginURL.ReplaceAllString(ln, " ")
		has := strings.Contains(strings.ToLower(ln), "code")
		if !has && !prev {
			continue
		}
		prev = has
		if m := reDeviceCode.FindStringSubmatch(ln); m != nil {
			return m[1]
		}
		if m := reCodeWord.FindStringSubmatch(ln); devicePage && m != nil && strings.ContainsAny(m[1], "0123456789") && strings.ContainsAny(m[1], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return m[1]
		}
	}
	return ""
}

func loginCLI(host, full string) string {
	switch {
	case strings.HasSuffix(host, "cloudflare.com"):
		return "wrangler"
	case strings.Contains(full, "firebase"):
		return "firebase"
	case strings.HasSuffix(host, "google.com"):
		return "gcloud"
	case strings.HasSuffix(host, "github.com"):
		return "gh"
	case strings.HasSuffix(host, "mongodb.com"):
		return "atlas"
	case strings.Contains(host, "microsoft") || strings.Contains(host, "microsoftonline"):
		return "az"
	case strings.Contains(host, "anthropic.com") || strings.Contains(host, "claude.ai"):
		return "claude"
	case strings.Contains(host, "openai.com"):
		return "codex"
	}
	return ""
}

func loginID(target string, f *LoginFlow) string {
	h := sha256.Sum256([]byte(target + "\x00" + f.Kind + "\x00" + f.URL + "\x00" + f.Code + "\x00" + f.Prompt + "\x00" + f.RunID))
	return "lg_" + hex.EncodeToString(h[:6])
}
