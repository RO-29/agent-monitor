package main

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	maxRedirectCmdLen      = 16 << 10
	maxRedirectTokens      = 1024
	maxRedirectVars        = 64
	maxRedirectPathLen     = 1024
	maxRedirectExpandTotal = 8192
)

var (
	reBgExitMarker = regexp.MustCompile(`^\[(?:exited with code -?\d+|killed)\]$`)
	reShellVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	bgHomeDir      = os.UserHomeDir
)

// bgOnlyExitMarker reports whether small primary output holds nothing beyond Claude Code's exit footer.
func bgOnlyExitMarker(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	for _, ln := range strings.Split(trimmed, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		if !reBgExitMarker.MatchString(ln) {
			return false
		}
	}
	return true
}

// bgTailSlice trims a partial leading line while preserving UTF-8 boundaries and single long lines.
func bgTailSlice(b []byte, off int64) string {
	if off > 0 && len(b) > 0 {
		if i := strings.IndexByte(string(b), '\n'); i >= 0 && i+1 < len(b) {
			b = b[i+1:]
		} else {
			for len(b) > 0 && b[0]&0xC0 == 0x80 {
				b = b[1:]
			}
		}
	}
	return strings.ReplaceAll(reANSI.ReplaceAllString(string(b), ""), "\x00", "")
}

type shTok struct {
	text         string
	op           bool
	quoted       bool
	singleQuoted bool
}

type shScope struct {
	dir  string
	vars map[string]string
}

type shHeredoc struct {
	delim    string
	stripTab bool
}

// bgRedirectTargets parses safe static stdout/stderr redirect paths from a shell command.
func bgRedirectTargets(cmd, cwd string) []string {
	if strings.TrimSpace(cmd) == "" || len(cmd) > maxRedirectCmdLen {
		return nil
	}
	dir := ""
	if cwd != "" && filepath.IsAbs(cwd) {
		dir = filepath.Clean(cwd)
	}
	vars := map[string]string{}
	var stack []shScope
	seen := map[string]bool{}
	var out []string
	expandLeft := maxRedirectExpandTotal

	toks, ok := tokenizeShellCommand(cmd)
	if !ok {
		return nil
	}
	var seg []shTok
	skipNext := false
	skipDepth := 0
	flush := func(nextOp string) {
		if len(seg) == 0 {
			if skipDepth == 0 && (nextOp == ";" || nextOp == "\n") {
				skipNext = false
			}
			return
		}
		if skipNext || skipDepth > 0 {
			seg = seg[:0]
			if skipDepth == 0 && (nextOp == ";" || nextOp == "\n") {
				skipNext = false
			}
			return
		}
		firstWord := ""
		if !seg[0].op {
			firstWord = seg[0].text
		}
		bgProcessSegment(seg, &dir, vars, seen, &out, &expandLeft)
		seg = seg[:0]
		skipNext = (nextOp == "&&" && firstWord == "false") || (nextOp == "||" && firstWord == "true")
	}
	for _, tok := range toks {
		if tok.op {
			switch tok.text {
			case "\n", ";", "&&", "||", "|", "&":
				flush(tok.text)
				continue
			case "(":
				flush("(")
				if skipNext || skipDepth > 0 {
					skipDepth++
					skipNext = false
				}
				stack = append(stack, shScope{dir: dir, vars: maps.Clone(vars)})
				continue
			case ")":
				flush(")")
				if skipDepth > 0 {
					skipDepth--
				}
				if len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					dir, vars = top.dir, top.vars
				}
				continue
			}
		}
		seg = append(seg, tok)
	}
	flush("")
	return out
}

func bgProcessSegment(seg []shTok, dir *string, vars map[string]string, seen map[string]bool, out *[]string, expandLeft *int) {
	if len(seg) == 0 || len(*out) >= 4 || *expandLeft <= 0 {
		return
	}
	first := seg[0].text
	if first == "[[" || first == "[" || first == "test" {
		return
	}
	hasHeredoc := false
	for _, t := range seg {
		if t.op && (t.text == "<<" || t.text == "<<-") {
			hasHeredoc = true
			break
		}
	}
	idx := 0
	for idx < len(seg) && !seg[idx].op {
		w := seg[idx].text
		if w == "export" || w == "local" || w == "readonly" {
			idx++
			continue
		}
		if k, v, ok := strings.Cut(w, "="); ok && reShellVarName.MatchString(k) {
			if exp, ok := expandShellLiteral(v, *dir, vars, seg[idx].singleQuoted, expandLeft); ok && len(vars) < maxRedirectVars {
				vars[k] = exp
			} else {
				delete(vars, k)
			}
			idx++
			continue
		}
		break
	}
	if idx < len(seg) && !seg[idx].op && seg[idx].text == "cd" {
		argIdx := idx + 1
		if argIdx < len(seg) && !seg[argIdx].op && seg[argIdx].text == "--" {
			argIdx++
		}
		if argIdx < len(seg) && !seg[argIdx].op && !strings.HasPrefix(seg[argIdx].text, "-") {
			if p, ok := resolveShellPath(seg[argIdx], *dir, vars, expandLeft); ok {
				*dir = p
			}
		}
	}
	if hasHeredoc {
		return
	}
	for i := 0; i < len(seg)-1; i++ {
		if !seg[i].op || !isOutRedirectOp(seg[i].text) {
			continue
		}
		nxt := seg[i+1]
		if nxt.op {
			continue
		}
		if seg[i].text == ">&" && isFDRef(nxt.text) {
			continue
		}
		p, ok := resolveShellPath(nxt, *dir, vars, expandLeft)
		if !ok || strings.HasPrefix(p, "/dev/") || seen[p] {
			continue
		}
		seen[p] = true
		*out = append(*out, p)
		if len(*out) >= 4 {
			return
		}
	}
}

func isOutRedirectOp(op string) bool {
	switch op {
	case ">", ">>", ">|", "1>", "1>>", "2>", "2>>", "&>", "&>>", ">&":
		return true
	}
	return false
}

func isFDRef(s string) bool {
	if s == "-" || s == "" {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func expandShellLiteral(raw, dir string, vars map[string]string, singleQuoted bool, budget *int) (string, bool) {
	if raw == "" || len(raw) > maxRedirectPathLen || *budget <= 0 || strings.ContainsAny(raw, "`*?[") {
		return "", false
	}
	if singleQuoted {
		if strings.ContainsRune(raw, '$') {
			return "", false
		}
		*budget -= len(raw)
		return raw, *budget >= 0
	}
	var b strings.Builder
	for i := 0; i < len(raw); {
		if raw[i] != '$' {
			if b.Len() >= maxRedirectPathLen || *budget <= 0 {
				return "", false
			}
			b.WriteByte(raw[i])
			*budget--
			i++
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		var name string
		next := i + 1
		if raw[next] == '{' {
			end := strings.IndexByte(raw[next+1:], '}')
			if end <= 0 {
				return "", false
			}
			name = raw[next+1 : next+1+end]
			next = next + 1 + end + 1
		} else {
			start := next
			for next < len(raw) && (raw[next] == '_' || (raw[next] >= 'A' && raw[next] <= 'Z') || (raw[next] >= 'a' && raw[next] <= 'z') || (next > start && raw[next] >= '0' && raw[next] <= '9')) {
				next++
			}
			name = raw[start:next]
		}
		if !reShellVarName.MatchString(name) {
			return "", false
		}
		var val string
		var ok bool
		switch name {
		case "PWD":
			val, ok = dir, dir != ""
		case "HOME":
			h, err := bgHomeDir()
			val, ok = h, err == nil && h != ""
		default:
			val, ok = vars[name]
		}
		if !ok || val == "" || b.Len()+len(val) > maxRedirectPathLen || len(val) > *budget {
			return "", false
		}
		b.WriteString(val)
		*budget -= len(val)
		i = next
	}
	res := b.String()
	if strings.ContainsAny(res, "$`*?[") {
		return "", false
	}
	return res, true
}

func resolveShellPath(tok shTok, dir string, vars map[string]string, budget *int) (string, bool) {
	exp, ok := expandShellLiteral(tok.text, dir, vars, tok.singleQuoted, budget)
	if !ok || exp == "" {
		return "", false
	}
	for i := 0; i < len(exp); i++ {
		if exp[i] < 0x20 || exp[i] == 0x7f {
			return "", false
		}
	}
	if !tok.quoted && (exp == "~" || strings.HasPrefix(exp, "~/")) {
		h, err := bgHomeDir()
		if err != nil || h == "" {
			return "", false
		}
		exp = filepath.Join(h, strings.TrimPrefix(exp, "~"))
	}
	if !filepath.IsAbs(exp) {
		if dir == "" {
			return "", false
		}
		exp = filepath.Join(dir, exp)
	}
	return filepath.Clean(exp), true
}

// tokenizeShellCommand lexes a shell command across lines while respecting quotes and heredoc bodies.
func tokenizeShellCommand(s string) ([]shTok, bool) {
	var toks []shTok
	var pending []shHeredoc
	n := len(s)
	i := 0
	for i < n {
		if len(toks) >= maxRedirectTokens {
			return nil, false
		}
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			toks = append(toks, shTok{text: "\n", op: true})
			i++
			for len(pending) > 0 && i < n {
				end := strings.IndexByte(s[i:], '\n')
				var line string
				if end < 0 {
					line = s[i:]
					i = n
				} else {
					line = s[i : i+end]
					i += end + 1
				}
				check := strings.TrimSuffix(line, "\r")
				if pending[0].stripTab {
					check = strings.TrimLeft(check, "\t")
				}
				if check == pending[0].delim {
					pending = pending[1:]
				}
			}
			continue
		}
		if c == '#' {
			if end := strings.IndexByte(s[i:], '\n'); end >= 0 {
				i += end
			} else {
				break
			}
			continue
		}
		if op, adv := matchShellOp(s[i:]); adv > 0 {
			toks = append(toks, shTok{text: op, op: true})
			i += adv
			if op == "<<" || op == "<<-" {
				for i < n && (s[i] == ' ' || s[i] == '\t') {
					i++
				}
				if delim, adv2 := readShellWord(s, i); adv2 > 0 {
					pending = append(pending, shHeredoc{delim: delim.text, stripTab: op == "<<-"})
					toks = append(toks, delim)
					i += adv2
				}
			}
			continue
		}
		tok, adv := readShellWord(s, i)
		if adv == 0 {
			i++
			continue
		}
		toks = append(toks, tok)
		i += adv
	}
	return toks, true
}

func readShellWord(s string, start int) (shTok, int) {
	var b strings.Builder
	quoted, singleQuoted, sawNonSingle := false, false, false
	i, n := start, len(s)
	for i < n {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '|' || c == '&' || c == '(' || c == ')' || c == '>' || c == '<' {
			break
		}
		if c == '\'' {
			quoted, singleQuoted = true, true
			i++
			for i < n && s[i] != '\'' {
				b.WriteByte(s[i])
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if c == '"' {
			quoted, sawNonSingle = true, true
			i++
			for i < n && s[i] != '"' {
				if s[i] == '\\' && i+1 < n && strings.ContainsRune(`$"\`+"`", rune(s[i+1])) {
					i++
				}
				b.WriteByte(s[i])
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		sawNonSingle = true
		if c == '\\' && i+1 < n {
			i++
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	if i == start {
		return shTok{}, 0
	}
	return shTok{text: b.String(), quoted: quoted, singleQuoted: singleQuoted && !sawNonSingle}, i - start
}

func matchShellOp(s string) (string, int) {
	// Recognize numeric FD redirects like 3> or 10>> so non-stdout/stderr FDs never parse as >.
	if len(s) >= 2 && s[0] >= '0' && s[0] <= '9' {
		j := 0
		for j < len(s) && j < 4 && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		if j < len(s) && (s[j] == '>' || s[j] == '<') {
			fd := s[:j]
			rest := s[j:]
			for _, sub := range []string{">>", ">|", ">&", "<&", "<>", ">", "<"} {
				if strings.HasPrefix(rest, sub) {
					if (fd == "1" || fd == "2") && (sub == ">" || sub == ">>" || sub == ">|") {
						if sub == ">|" {
							return ">|", j + len(sub)
						}
						return fd + sub, j + len(sub)
					}
					if (fd == "1" || fd == "2") && sub == ">&" {
						return ">&", j + len(sub)
					}
					return "fd" + sub, j + len(sub)
				}
			}
		}
	}
	for _, op := range []string{"<<-", "<<<", "&>>", "&&", "||", "<<", ">>", ">|", "&>", ">&", "<&", "<>", ";", "|", "&", "(", ")", ">", "<"} {
		if strings.HasPrefix(s, op) {
			return op, len(op)
		}
	}
	return "", 0
}

func bgSensitivePath(p string) bool {
	clean := filepath.Clean(p)
	if h, err := bgHomeDir(); err == nil && h != "" {
		for _, hr := range []string{h, func() string { e, _ := filepath.EvalSymlinks(h); return e }()} {
			if hr == "" {
				continue
			}
			if rel, err := filepath.Rel(filepath.Clean(hr), clean); err == nil {
				loRel := strings.ToLower(rel)
				if loRel == "library" || strings.HasPrefix(loRel, "library"+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		// Reject hidden files/dirs (.ssh, .aws, .env, .claude, .config, .git, .netrc, etc.).
		if strings.HasPrefix(part, ".") || strings.EqualFold(part, "keychains") {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	for _, sub := range []string{"id_rsa", "id_ed25519", "-creds", "_creds", "secret", "token", "password", "passwd", "private", "keychain", "cookie", "apikey", "api_key", "oauth"} {
		if strings.Contains(base, sub) {
			return true
		}
	}
	switch filepath.Ext(base) {
	case ".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx", ".sqlite", ".db":
		return true
	}
	return false
}

func bgSafeRedirectRoots() []string {
	var roots []string
	seen := map[string]bool{}
	add := func(r string) {
		if r == "" {
			return
		}
		if e, err := filepath.EvalSymlinks(r); err == nil {
			r = e
		}
		r = filepath.Clean(r)
		if !seen[r] {
			seen[r] = true
			roots = append(roots, r)
		}
	}
	if h, err := bgHomeDir(); err == nil {
		add(h)
	}
	for _, r := range bgTempRoots() {
		add(r)
	}
	return roots
}

// bgRedirectAllowed validates that p resolves strictly inside home or temp without sensitive path segments.
func bgRedirectAllowed(p string) (string, string, bool) {
	if !filepath.IsAbs(p) {
		return "", "", false
	}
	clean := filepath.Clean(p)
	if strings.HasPrefix(clean, "/dev/") || bgSensitivePath(clean) {
		return "", "", false
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(clean))
	if err != nil {
		return "", "", false
	}
	resolved := filepath.Join(dir, filepath.Base(clean))
	if bgSensitivePath(resolved) {
		return "", "", false
	}
	for _, root := range bgSafeRedirectRoots() {
		rel, err := filepath.Rel(root, resolved)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return root, rel, true
		}
	}
	return "", "", false
}

func bgDisplayPath(p, cwd string) string {
	if cwd != "" && filepath.IsAbs(cwd) {
		if rel, err := filepath.Rel(filepath.Clean(cwd), filepath.Clean(p)); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return filepath.Base(p)
}

func bgReadSafeTail(rootDir, relPath string, maxBytes, minModMs, maxModMs int64) (string, int64, bool) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", 0, false
	}
	defer root.Close()
	st, err := root.Lstat(relPath)
	if err != nil || !st.Mode().IsRegular() {
		return "", 0, false
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return "", 0, false
	}
	modMs := st.ModTime().UnixMilli()
	if minModMs > 0 && modMs < minModMs {
		return "", 0, false
	}
	if maxModMs > 0 && modMs > maxModMs {
		return "", 0, false
	}
	if st.Size() == 0 {
		return "", 0, true
	}
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil || !fst.Mode().IsRegular() || !os.SameFile(fst, st) {
		return "", 0, false
	}
	if sys, ok := fst.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return "", 0, false
	}
	off := max(0, fst.Size()-maxBytes)
	b := make([]byte, fst.Size()-off)
	nr, err := f.ReadAt(b, off)
	if err != nil && err != io.EOF {
		return "", 0, false
	}
	return bgTailSlice(b[:nr], off), fst.Size(), true
}

type bgRedirectResult struct {
	Text         string
	Size         int64
	Source       string
	RedirectedTo []string
}

// bgReadRedirects inspects safe redirected output files of a background command within its run window.
func bgReadRedirects(meta bgMeta, doneAt, budget int64) bgRedirectResult {
	targets := bgRedirectTargets(meta.Command, meta.Cwd)
	if len(targets) == 0 {
		return bgRedirectResult{}
	}
	type cand struct {
		root    string
		rel     string
		display string
	}
	var cands []cand
	var res bgRedirectResult
	for _, t := range targets {
		root, rel, ok := bgRedirectAllowed(t)
		if !ok {
			continue
		}
		disp := bgDisplayPath(t, meta.Cwd)
		cands = append(cands, cand{root: root, rel: rel, display: disp})
		res.RedirectedTo = append(res.RedirectedTo, disp)
	}
	if len(cands) == 0 {
		return res
	}
	minMod := int64(0)
	if meta.StartedAt > 0 {
		minMod = meta.StartedAt - 1000
	}
	maxMod := int64(0)
	if doneAt > 0 {
		maxMod = doneAt + 10_000
	}
	type part struct {
		display string
		text    string
		size    int64
	}
	var nonEmpty []part
	perFile := max(int64(4<<10), budget/int64(len(cands)))
	for _, c := range cands {
		txt, sz, ok := bgReadSafeTail(c.root, c.rel, perFile, minMod, maxMod)
		if ok && strings.TrimSpace(txt) != "" {
			nonEmpty = append(nonEmpty, part{display: c.display, text: txt, size: sz})
		}
	}
	if len(nonEmpty) == 0 {
		return res
	}
	if len(nonEmpty) == 1 {
		res.Text = nonEmpty[0].text
		res.Size = nonEmpty[0].size
		res.Source = nonEmpty[0].display
		return res
	}
	var b strings.Builder
	var sources []string
	for i, p := range nonEmpty {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("==> ")
		b.WriteString(p.display)
		b.WriteString(" <==\n")
		b.WriteString(strings.TrimRight(p.text, "\n"))
		b.WriteByte('\n')
		res.Size += p.size
		sources = append(sources, p.display)
	}
	res.Text = b.String()
	res.Source = strings.Join(sources, ", ")
	return res
}
