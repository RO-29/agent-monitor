package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.Getenv("HOME")
}

// ensureToolEnv fixes launchd/detached starts: PATH has no tmux, and with no
// UTF-8 locale tmux prints tabs in -F output as "_", which breaks parsing.
func ensureToolEnv() {
	if os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" && os.Getenv("LANG") == "" {
		_ = os.Setenv("LC_CTYPE", "UTF-8")
	}
	path := os.Getenv("PATH")
	have := map[string]bool{}
	for _, d := range strings.Split(path, ":") {
		have[d] = true
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !have[d] && pathExists(d) {
			path += ":" + d
		}
	}
	_ = os.Setenv("PATH", path)
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func dirExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func expandTilde(p string) string {
	if p == "~" {
		return homeDir()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(homeDir(), p[2:])
	}
	return p
}

// sameDir compares two directory paths by OS file identity (handles symlinks and case-insensitive FS).
func sameDir(a, b string) bool {
	a = expandTilde(strings.TrimSpace(a))
	b = expandTilde(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if stA, errA := os.Stat(a); errA == nil {
		if stB, errB := os.Stat(b); errB == nil {
			return os.SameFile(stA, stB)
		}
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// validateExistingDir expands ~, validates an existing directory, and resolves symlink-parent ".." safely.
func validateExistingDir(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", orchBadRequest("cwd must be an absolute path")
	}
	cand := raw
	if !dirExists(cand) {
		cand = strings.TrimSpace(raw)
	}
	cand = expandTilde(cand)
	if !filepath.IsAbs(cand) {
		return "", orchBadRequest("cwd must be an absolute path")
	}
	st, err := os.Stat(cand)
	if err != nil || !st.IsDir() {
		return "", orchBadRequest("cwd does not exist: " + filepath.Clean(cand))
	}
	clean := filepath.Clean(cand)
	if stClean, err := os.Stat(clean); err == nil && os.SameFile(st, stClean) {
		return clean, nil
	}
	if real, err := filepath.EvalSymlinks(cand); err == nil && dirExists(real) {
		return filepath.Clean(real), nil
	}
	return "", orchBadRequest("cwd does not exist: " + clean)
}

// nearestExistingDir walks up from p to find the closest existing directory, falling back to homeDir.
func nearestExistingDir(p string) string {
	c := expandTilde(strings.TrimSpace(p))
	if c != "" && filepath.IsAbs(c) {
		cur := filepath.Dir(filepath.Clean(c))
		for cur != "" && cur != "/" && cur != "." {
			if dirExists(cur) {
				return cur
			}
			next := filepath.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	if h := homeDir(); dirExists(h) {
		return h
	}
	return "/"
}

// clipString cuts s to at most n bytes without splitting a UTF-8 sequence.
func clipString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	// Clone so the clip does not pin the whole source string in memory.
	return strings.Clone(s[:n])
}

// encodeDashSegment mirrors Claude's and Cursor's project-dir encoding for one path component.
func encodeDashSegment(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// fallbackDashRemainder converts an unmatched encoded suffix into path segments without creating "//".
func fallbackDashRemainder(base, rem string) string {
	if rem == "" {
		return base
	}
	var segs []string
	var cur strings.Builder
	for i := 0; i < len(rem); i++ {
		ch := rem[i]
		if ch == '-' {
			if cur.Len() == 0 || i == len(rem)-1 {
				cur.WriteByte('-')
			} else if cur.String() != "-" {
				segs = append(segs, cur.String())
				cur.Reset()
			}
		} else {
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		if cur.String() != "-" || len(segs) == 0 {
			segs = append(segs, cur.String())
		} else {
			segs[len(segs)-1] += "-"
		}
	}
	if len(segs) == 0 {
		// Never collapse a non-empty unmatched suffix (e.g. "---") back onto the existing parent.
		return filepath.Join(base, rem)
	}
	return filepath.Join(append([]string{base}, segs...)...)
}

// decodePathFromDashEncoded reverses Claude's and Cursor's dash-encoded project dir name using disk entries.
func decodePathFromDashEncoded(dir string, hasLeadingDash bool) string {
	if hasLeadingDash {
		if !strings.HasPrefix(dir, "-") {
			return dir
		}
		dir = dir[1:]
		if dir == "" {
			return "/"
		}
	} else if dir == "" {
		return ""
	}
	type cand struct {
		name string
		enc  string
	}
	bestBase, bestRem := "/", dir
	budget := 64
	var walk func(cur, rem string) (string, bool)
	walk = func(cur, rem string) (string, bool) {
		if rem == "" {
			return cur, true
		}
		if len(rem) < len(bestRem) {
			bestBase, bestRem = cur, rem
		}
		if budget <= 0 {
			return "", false
		}
		budget--
		entries, err := os.ReadDir(cur)
		if err != nil {
			return "", false
		}
		var matches []cand
		for _, e := range entries {
			name := e.Name()
			enc := encodeDashSegment(name)
			if len(enc) == 0 || len(enc) > len(rem) || !strings.HasPrefix(rem, enc) {
				continue
			}
			// A separator "-" must be followed by at least one byte; a trailing "-" belongs to the segment.
			if len(rem) > len(enc) && (len(rem) == len(enc)+1 || rem[len(enc)] != '-') {
				continue
			}
			if !e.IsDir() && (e.Type()&os.ModeSymlink == 0 || !dirExists(filepath.Join(cur, name))) {
				continue
			}
			matches = append(matches, cand{name: name, enc: enc})
		}
		sort.Slice(matches, func(i, j int) bool {
			if len(matches[i].enc) != len(matches[j].enc) {
				return len(matches[i].enc) > len(matches[j].enc)
			}
			exactI, exactJ := matches[i].name == matches[i].enc, matches[j].name == matches[j].enc
			if exactI != exactJ {
				return exactI
			}
			return matches[i].name < matches[j].name
		})
		for _, m := range matches {
			nextCur := filepath.Join(cur, m.name)
			nextRem := ""
			if len(rem) > len(m.enc) {
				nextRem = rem[len(m.enc)+1:]
			}
			if got, ok := walk(nextCur, nextRem); ok {
				return got, true
			}
		}
		return "", false
	}
	if full, ok := walk("/", dir); ok {
		return full
	}
	return fallbackDashRemainder(bestBase, bestRem)
}

// stateDir holds the daemon's files; AGENT_MONITOR_HOME moves it so a second daemon never touches the live one.
func stateDir() string {
	if v := os.Getenv("AGENT_MONITOR_HOME"); v != "" {
		return v
	}
	return homeDir() + "/.agent-monitor"
}
