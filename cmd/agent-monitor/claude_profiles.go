package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// claudeProfile is one Claude Code config dir: its own login, transcripts and settings.
type claudeProfile struct {
	Name string // "" for the dir a plain `claude` uses, else a short name such as "work"
	Dir  string
	Cfg  string // the .claude.json that holds this dir's login
}

// Projects is where this profile keeps its transcripts.
func (p claudeProfile) Projects() string { return filepath.Join(p.Dir, "projects") }

const (
	claudeProfileTTL  = 20 * time.Second
	claudeProfileMax  = 16
	claudeLearnedFile = "claude-dirs.json"
)

var claudeProfileCache struct {
	sync.Mutex
	key     string
	at      time.Time
	list    []claudeProfile
	learned []string
	loaded  string // the state dir the learned list was read from
}

var claudeProfileNameRe = regexp.MustCompile(`[^a-z0-9._-]+`)

// claudeHomeDir is the dir Claude Code uses when CLAUDE_CONFIG_DIR is not set; its login is ~/.claude.json.
func claudeHomeDir() string { return filepath.Join(homeDir(), ".claude") }

func claudeProfileName(dir string) string {
	n := strings.ToLower(strings.TrimLeft(filepath.Base(dir), "."))
	n = strings.TrimPrefix(strings.TrimPrefix(n, "claude-"), "claude_")
	n = strings.Trim(claudeProfileNameRe.ReplaceAllString(n, "-"), "-")
	if n == "" || n == "claude" {
		n = "main"
	}
	return n
}

func isClaudeDir(dir string) bool {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	return pathExists(filepath.Join(dir, "projects")) || pathExists(filepath.Join(dir, ".claude.json"))
}

func dirOwnedBySelf(dir string) bool {
	st, err := os.Stat(dir)
	return err == nil && fileOwnedBySelf(st)
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// discoverClaudeProfiles lists the default dir first, then ~/.claude-*, the dirs in extra, and the learned dirs.
func discoverClaudeProfiles(home, def, extra string, learned []string) []claudeProfile {
	homeDefault := filepath.Join(home, ".claude")
	if def == "" {
		def = homeDefault
	}
	cfgOf := func(dir string) string {
		if filepath.Clean(dir) == homeDefault {
			if p := filepath.Join(home, ".claude.json"); pathExists(p) || !pathExists(filepath.Join(dir, ".claude.json")) {
				return p
			}
		}
		return filepath.Join(dir, ".claude.json")
	}
	out := []claudeProfile{{Dir: filepath.Clean(def), Cfg: cfgOf(def)}}
	seen := map[string]bool{realPath(def): true}
	names := map[string]bool{"": true}
	cands := []string{homeDefault}
	globbed, _ := filepath.Glob(filepath.Join(home, ".claude-*"))
	sort.Strings(globbed)
	cands = append(cands, globbed...)
	cands = append(cands, filepath.SplitList(extra)...)
	cands = append(cands, learned...)
	for _, d := range cands {
		if d == "" || !filepath.IsAbs(d) || len(out) >= claudeProfileMax {
			continue
		}
		d = filepath.Clean(d)
		if rp := realPath(d); seen[rp] || !isClaudeDir(d) {
			continue
		} else {
			seen[rp] = true
		}
		name := claudeProfileName(d)
		for i := 2; names[name]; i++ {
			name = claudeProfileName(d) + "-" + string(rune('0'+i%10))
		}
		names[name] = true
		out = append(out, claudeProfile{Name: name, Dir: d, Cfg: cfgOf(d)})
	}
	return out
}

// claudeProfiles is every Claude config dir on this machine, the default first.
func claudeProfiles() []claudeProfile {
	c := &claudeProfileCache
	c.Lock()
	defer c.Unlock()
	return claudeProfilesLocked()
}

func claudeProfilesLocked() []claudeProfile {
	c := &claudeProfileCache
	if sd := stateDir(); c.loaded != sd {
		c.loaded, c.learned = sd, nil
		if b, err := os.ReadFile(filepath.Join(sd, claudeLearnedFile)); err == nil {
			_ = json.Unmarshal(b, &c.learned)
		}
		c.key = ""
	}
	key := homeDir() + "\x00" + os.Getenv("CLAUDE_CONFIG_DIR") + "\x00" + os.Getenv("AGENT_MONITOR_CLAUDE_DIRS")
	if c.key == key && c.list != nil && time.Since(c.at) < claudeProfileTTL {
		return c.list
	}
	c.list = discoverClaudeProfiles(homeDir(), claudeConfigDir(), os.Getenv("AGENT_MONITOR_CLAUDE_DIRS"), c.learned)
	c.key, c.at = key, time.Now()
	return c.list
}

// claudeProjectRoots lists each transcript root once, even when two profiles link to one dir.
func claudeProjectRoots() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range claudeProfiles() {
		root := p.Projects()
		if rp := realPath(root); !seen[rp] && pathExists(root) {
			seen[rp] = true
			out = append(out, root)
		}
	}
	return out
}

// claudeProfileOfPath finds the profile whose dir holds path.
func claudeProfileOfPath(path string) (claudeProfile, bool) {
	if path == "" {
		return claudeProfile{}, false
	}
	best, ok := claudeProfile{}, false
	for _, p := range claudeProfiles() {
		if strings.HasPrefix(path, p.Dir+string(filepath.Separator)) && len(p.Dir) > len(best.Dir) {
			best, ok = p, true
		}
	}
	return best, ok
}

func claudeProfileByName(name string) (claudeProfile, bool) {
	for _, p := range claudeProfiles() {
		if p.Name == name {
			return p, true
		}
	}
	return claudeProfile{}, false
}

// claudeTranscriptsOf returns the transcript files of one session id in every profile.
func claudeTranscriptsOf(native string) []string {
	if native == "" || strings.ContainsAny(native, `/\*?[`) {
		return nil
	}
	var out []string
	for _, root := range claudeProjectRoots() {
		m, _ := filepath.Glob(filepath.Join(root, "*", native+".jsonl"))
		out = append(out, m...)
	}
	return out
}

// claudeDirOfNative is the config dir that owns a session; "" when no transcript exists yet.
func claudeDirOfNative(native string) string {
	for _, f := range claudeTranscriptsOf(native) {
		if p, ok := claudeProfileOfPath(f); ok {
			return p.Dir
		}
	}
	return ""
}

var claudeTranscriptPathRe = regexp.MustCompile(`^(/.+)/projects/[^/]+/[0-9a-fA-F-]{36}\.jsonl$`)

// learnClaudeDir records the config dir of a transcript outside the known profiles, so a CLAUDE_CONFIG_DIR anywhere is found.
func learnClaudeDir(transcript string) {
	if transcript == "" {
		return
	}
	if _, ok := claudeProfileOfPath(transcript); ok {
		return
	}
	m := claudeTranscriptPathRe.FindStringSubmatch(filepath.Clean(transcript))
	if m == nil || !isClaudeDir(m[1]) || !dirOwnedBySelf(m[1]) {
		return
	}
	c := &claudeProfileCache
	c.Lock()
	defer c.Unlock()
	claudeProfilesLocked()
	for _, d := range c.learned {
		if d == m[1] {
			return
		}
	}
	if len(c.learned) >= claudeProfileMax {
		c.learned = c.learned[1:]
	}
	c.learned = append(c.learned, m[1])
	c.key = ""
	if b, err := json.Marshal(c.learned); err == nil {
		_ = os.MkdirAll(c.loaded, 0o700)
		_ = os.WriteFile(filepath.Join(c.loaded, claudeLearnedFile), b, 0o600)
	}
}

// claudeSpawnEnv returns env with CLAUDE_CONFIG_DIR set for dir; the home default must run with the variable unset.
func claudeSpawnEnv(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			out = append(out, kv)
		}
	}
	if filepath.Clean(dir) != claudeHomeDir() || !pathExists(filepath.Join(homeDir(), ".claude.json")) {
		out = append(out, "CLAUDE_CONFIG_DIR="+dir)
	}
	return out
}

// claudeShellPrefix is claudeSpawnEnv for a shell command line.
func claudeShellPrefix(dir string) string {
	if dir == "" {
		return ""
	}
	for _, kv := range claudeSpawnEnv(nil, dir) {
		return kv[:len("CLAUDE_CONFIG_DIR=")] + shellQuote(kv[len("CLAUDE_CONFIG_DIR="):]) + " "
	}
	return "unset CLAUDE_CONFIG_DIR; "
}

// claudeDirForProfile resolves a profile name from a request; "" names the default.
func claudeDirForProfile(name string) (string, bool) {
	if name == "" {
		return "", true
	}
	p, ok := claudeProfileByName(name)
	return p.Dir, ok
}

type claudeLogin struct {
	mod   time.Time
	at    time.Time
	label string
}

var claudeLogins sync.Map // cfg path -> *claudeLogin

// claudeAccountLabel is "r•••@example.com · Org" for a profile; the full address never leaves the daemon.
func claudeAccountLabel(p claudeProfile) string {
	now := time.Now()
	if v, ok := claudeLogins.Load(p.Cfg); ok {
		if l := v.(*claudeLogin); now.Sub(l.at) < time.Minute {
			return l.label
		}
	}
	st, err := os.Stat(p.Cfg)
	if err != nil {
		return ""
	}
	if v, ok := claudeLogins.Load(p.Cfg); ok {
		if l := v.(*claudeLogin); l.mod.Equal(st.ModTime()) {
			claudeLogins.Store(p.Cfg, &claudeLogin{mod: l.mod, at: now, label: l.label})
			return l.label
		}
	}
	var cfg struct {
		OauthAccount *struct {
			EmailAddress     string `json:"emailAddress"`
			OrganizationName string `json:"organizationName"`
		} `json:"oauthAccount"`
	}
	label := ""
	if b, err := os.ReadFile(p.Cfg); err == nil && json.Unmarshal(b, &cfg) == nil && cfg.OauthAccount != nil {
		var parts []string
		for _, s := range []string{maskEmail(cfg.OauthAccount.EmailAddress), cfg.OauthAccount.OrganizationName} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		label = strings.Join(parts, " · ")
	}
	claudeLogins.Store(p.Cfg, &claudeLogin{mod: st.ModTime(), at: now, label: label})
	return label
}

// claudeSessionProfile gives a session's profile name and account label from its transcript path.
func claudeSessionProfile(transcript string) (name, account string) {
	p, ok := claudeProfileOfPath(transcript)
	if !ok {
		return "", ""
	}
	if p.Name == "" && len(claudeProfiles()) < 2 {
		return "", "" // one login on this machine: nothing to tell apart
	}
	return p.Name, claudeAccountLabel(p)
}

type claudeProfileRow struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Account string `json:"account,omitempty"`
	Default bool   `json:"default,omitempty"`
	Hooks   bool   `json:"hooks"`
	// Statusline is true when this login's status line runs the collector, so its usage reading is live.
	Statusline bool          `json:"statusline"`
	Models     []claudeModel `json:"models"`
	ModelsNote string        `json:"modelsNote"`
}

func claudeProfileRows() []claudeProfileRow {
	rows := []claudeProfileRow{}
	for i, p := range claudeProfiles() {
		b, _ := os.ReadFile(filepath.Join(p.Dir, "settings.json"))
		rows = append(rows, claudeProfileRow{Name: p.Name, Dir: p.Dir, Account: claudeAccountLabel(p), Default: i == 0,
			Hooks: strings.Contains(string(b), "claude-hook.sh"), Statusline: strings.Contains(string(b), statuslineCmd),
			Models: claudeModelsCached(p), ModelsNote: claudeModelsNote})
	}
	return rows
}

func claudeProfileRoutes(mux *http.ServeMux) {
	modelProbeRoutes(mux)
	mux.HandleFunc("GET /api/claude/profiles", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"profiles": claudeProfileRows()})
	})
}

type claudeProfileWatchHandle struct {
	stop chan struct{}
	wg   sync.WaitGroup
}

var (
	claudeProfileWatchMu sync.Mutex
	claudeProfileWatch   *claudeProfileWatchHandle
)

func stopClaudeProfileWatch() {
	claudeProfileWatchMu.Lock()
	h := claudeProfileWatch
	claudeProfileWatch = nil
	claudeProfileWatchMu.Unlock()
	if h != nil {
		close(h.stop)
		h.wg.Wait()
	}
}

// startClaudeProfileWatch finds new transcripts in every profile; a profile without hooks reports nothing by itself.
func startClaudeProfileWatch(s *Store, every time.Duration) {
	stopClaudeProfileWatch()
	h := &claudeProfileWatchHandle{stop: make(chan struct{})}
	h.wg.Add(2)
	claudeProfileWatchMu.Lock()
	claudeProfileWatch = h
	claudeProfileWatchMu.Unlock()

	go func() {
		defer h.wg.Done()
		syncClaudeSessionPanes()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				syncClaudeSessionPanes()
			}
		}
	}()
	go func() {
		defer h.wg.Done()
		dirMod := map[string]time.Time{}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				for _, root := range claudeProjectRoots() {
					entries, err := os.ReadDir(root)
					if err != nil {
						continue
					}
					for _, e := range entries {
						if !e.IsDir() {
							continue
						}
						dir := filepath.Join(root, e.Name())
						info, err := e.Info()
						if err != nil || info.ModTime().Equal(dirMod[dir]) {
							continue
						}
						dirMod[dir] = info.ModTime()
						scanClaudeProject(s, dir, e.Name(), time.Now().Add(-48*time.Hour).UnixMilli(), true)
					}
				}
			}
		}
	}()
}

// claudeSessionFile is <config dir>/sessions/<pid>.json, which Claude Code writes for each running process.
type claudeSessionFile struct {
	Pid       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Kind      string `json:"kind"`
	Tmux      string `json:"tmux"` // "session:@window.%pane"
}

// syncClaudeSessionPanes registers the tmux pane of each running Claude session that no hook or wrapper registered.
func syncClaudeSessionPanes() {
	regStore := paneRegistry
	if regStore == nil {
		return
	}
	for _, p := range claudeProfiles() {
		files, _ := filepath.Glob(filepath.Join(p.Dir, "sessions", "*.json"))
		for _, f := range files {
			var sf claudeSessionFile
			if b, err := os.ReadFile(f); err != nil || json.Unmarshal(b, &sf) != nil {
				continue
			}
			if reg := claudePaneOfSessionFile(sf); reg != nil && hostForSession(reg.AgentID) == nil {
				old := regStore.Get(reg.AgentID)
				switch {
				case old == nil || (old.Source == reg.Source && (old.PaneID != reg.PaneID || old.Pid != reg.Pid)):
					regStore.Register(reg)
				case old.AgentID == reg.AgentID && old.PaneID == reg.PaneID && old.Pid == 0:
					regStore.SetPid(reg.AgentID, reg.Pid) // a hook gives no pid, and the pane command can read as a shell
				}
			}
		}
	}
}

func claudePaneOfSessionFile(sf claudeSessionFile) *PaneRegistration {
	i := strings.LastIndex(sf.Tmux, ".%")
	if sf.Kind != "interactive" || sf.SessionID == "" || i < 0 || sf.Pid <= 0 || !pidAlive(sf.Pid) {
		return nil
	}
	return &PaneRegistration{AgentID: sid(ToolClaude, sf.SessionID), Tool: ToolClaude, SessionID: sf.SessionID, PaneID: sf.Tmux[i+1:],
		Cwd: sf.Cwd, Pid: sf.Pid, Source: "session-file"}
}
