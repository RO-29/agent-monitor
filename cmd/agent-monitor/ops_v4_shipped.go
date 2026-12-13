package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ── shipped extraction from one shell command ──

var (
	reCommitLine = regexp.MustCompile(`(?m)^\[([^\]\s]+)(?: \(root-commit\))? ([0-9a-f]{7,40})\] (.+)$`)
	rePushRef    = regexp.MustCompile(`(?m)^\s*(?:[+*!=-]\s+)?(?:\[[^\]]+\]|[0-9a-f]{7,40}\.\.\.?[0-9a-f]{7,40})\s+(\S+)\s+->\s+(\S+)`)
	rePRURL      = regexp.MustCompile(`https://\S+/pull/(\d+)`)
	reURL        = regexp.MustCompile(`https?://[^\s"'<>)]+`)
	rePRNum      = regexp.MustCompile(`^#?(\d+)$`)
)

// extractShipped finds commits, PRs, merges, pushes and published pages in one command.
func extractShipped(cmd, result string, failed bool, ts int64) []Shipped {
	var out []Shipped
	for _, words := range splitCommands(cmd) {
		words = stripPrefixWords(words)
		if len(words) == 0 {
			continue
		}
		head := filepath.Base(words[0])
		if (head == "bash" || head == "sh" || head == "zsh") && len(words) > 1 {
			words, head = words[1:], filepath.Base(words[1])
		}
		switch head {
		case "git":
			sub, rest := gitSub(words[1:])
			switch sub {
			case "commit":
				if s, ok := commitShip(rest, result, failed, ts); ok {
					out = append(out, s)
				}
			case "push":
				if s, ok := pushShip(rest, result, failed, ts); ok {
					out = append(out, s)
				}
			}
		case "gh":
			if s, ok := ghShip(words[1:], result, failed, ts); ok {
				out = append(out, s)
			}
		case "host.sh", "doc.sh", "publish.sh":
			if s, ok := pageShip(words[1:], result, failed, ts); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func stripPrefixWords(w []string) []string {
	for len(w) > 0 {
		switch {
		case w[0] == "command" || w[0] == "sudo" || w[0] == "env" || w[0] == "time" || w[0] == "exec" || w[0] == "noglob":
			w = w[1:]
		case strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") && !strings.HasPrefix(w[0], "/"):
			w = w[1:]
		default:
			return w
		}
	}
	return w
}

// gitSub skips git's global options and returns the subcommand and its args.
func gitSub(w []string) (string, []string) {
	for i := 0; i < len(w); i++ {
		switch a := w[i]; {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a, w[i+1:]
		}
	}
	return "", nil
}

func commitShip(args []string, result string, failed bool, ts int64) (Shipped, bool) {
	m := reCommitLine.FindStringSubmatch(result)
	if failed && m == nil {
		return Shipped{}, false
	}
	if m == nil && (strings.Contains(result, "nothing to commit") || strings.Contains(result, "no changes added")) {
		return Shipped{}, false
	}
	subject := ""
	for i := 0; i < len(args) && subject == ""; i++ {
		a := args[i]
		switch {
		case a == "-m" || a == "--message" || (len(a) > 2 && a[0] == '-' && a[1] != '-' && strings.HasSuffix(a, "m")):
			if i+1 < len(args) {
				subject = messageSubject(args[i+1])
				i++
			}
		case strings.HasPrefix(a, "--message="):
			subject = messageSubject(strings.TrimPrefix(a, "--message="))
		case a == "-F" || a == "--file":
			if i+1 < len(args) && (args[i+1] == "-" || args[i+1] == "/dev/stdin") {
				for _, h := range args {
					if strings.HasPrefix(h, heredocMark) {
						subject = firstNonEmptyLine(strings.TrimPrefix(h, heredocMark))
					}
				}
			}
			i++
		}
	}
	s := Shipped{Kind: "commit", Ts: ts}
	if m != nil {
		s.Ref = m[2]
		if subject == "" {
			subject = strings.TrimSpace(m[3])
		}
	}
	s.Label = clipWords(firstOf(firstOf(subject, s.Ref), "untitled commit"), 120)
	return s, true
}

// messageSubject returns the first line of a -m value, reading a $(cat <<EOF ...) heredoc when present.
func messageSubject(v string) string {
	if strings.HasPrefix(v, heredocMark) {
		return firstNonEmptyLine(strings.TrimPrefix(v, heredocMark))
	}
	if strings.HasPrefix(v, "$(") {
		i := strings.Index(v, "<<")
		if i < 0 {
			return ""
		}
		d, end := heredocDelim(v, i+2)
		nl := strings.IndexByte(v[end:], '\n')
		if d == "" || nl < 0 {
			return ""
		}
		body, _ := heredocBody(v, end+nl+1, d)
		return firstNonEmptyLine(body)
	}
	return firstNonEmptyLine(v)
}

func positionals(args []string, valued map[string]bool) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, heredocMark):
		case a == ">" || a == ">>" || a == "<" || a == "2>" || a == "&>":
			i++
		case strings.ContainsAny(a, "<>"):
		case strings.HasPrefix(a, "-"):
			if valued[a] {
				i++
			}
		default:
			out = append(out, a)
		}
	}
	return out
}

func pushShip(args []string, result string, failed bool, ts int64) (Shipped, bool) {
	if failed {
		return Shipped{}, false
	}
	ref := rePushRef.FindStringSubmatch(result)
	if ref == nil && strings.Contains(result, "Everything up-to-date") {
		return Shipped{}, false
	}
	pos := positionals(args, map[string]bool{"-o": true, "--push-option": true, "--repo": true, "--receive-pack": true})
	remote, branch := "origin", ""
	if len(pos) > 0 {
		remote = pos[0]
	}
	if len(pos) > 1 {
		b := pos[1]
		if i := strings.LastIndexByte(b, ':'); i >= 0 {
			b = b[i+1:]
		}
		b = strings.TrimPrefix(strings.TrimPrefix(b, "+"), "refs/heads/")
		if b != "HEAD" {
			branch = b
		}
	}
	if branch == "" && ref != nil {
		branch = strings.TrimPrefix(ref[2], "refs/heads/")
	}
	label := remote
	if branch != "" {
		label = remote + "/" + branch
	}
	return Shipped{Kind: "push", Label: label, Ts: ts}, true
}

func ghShip(w []string, result string, failed bool, ts int64) (Shipped, bool) {
	for len(w) > 0 && strings.HasPrefix(w[0], "-") {
		if w[0] == "-R" || w[0] == "--repo" {
			w = w[1:]
		}
		w = w[1:]
	}
	if len(w) < 2 || w[0] != "pr" {
		return Shipped{}, false
	}
	url := rePRURL.FindStringSubmatch(result)
	if failed && url == nil {
		return Shipped{}, false
	}
	args := w[2:]
	switch w[1] {
	case "create":
		title := ""
		for i := 0; i < len(args); i++ {
			switch a := args[i]; {
			case (a == "--title" || a == "-t") && i+1 < len(args):
				title = args[i+1]
				i++
			case strings.HasPrefix(a, "--title="):
				title = strings.TrimPrefix(a, "--title=")
			}
		}
		s := Shipped{Kind: "pr", Ts: ts}
		if url != nil {
			s.Ref = url[0]
		}
		label := firstNonEmptyLine(title)
		if label == "" && url != nil {
			label = "PR #" + url[1]
		}
		s.Label = clipWords(firstOf(label, "pull request"), 120)
		return s, true
	case "merge":
		pos := positionals(args, map[string]bool{"-t": true, "--subject": true, "-b": true, "--body": true, "-F": true, "--body-file": true,
			"-A": true, "--author-email": true, "--match-head-commit": true, "-R": true, "--repo": true})
		s := Shipped{Kind: "merge", Label: "current PR", Ts: ts}
		if len(pos) > 0 {
			p := pos[0]
			switch {
			case rePRNum.MatchString(p):
				s.Label = "PR #" + strings.TrimPrefix(p, "#")
			case rePRURL.MatchString(p):
				s.Label, s.Ref = "PR #"+rePRURL.FindStringSubmatch(p)[1], p
			default:
				s.Label = p
			}
		}
		return s, true
	}
	return Shipped{}, false
}

func pageShip(args []string, result string, failed bool, ts int64) (Shipped, bool) {
	link := reURL.FindString(result)
	if failed && link == "" {
		return Shipped{}, false
	}
	slug := ""
	for i := 0; i < len(args); i++ {
		if (args[i] == "--slug") && i+1 < len(args) {
			slug = args[i+1]
		} else if strings.HasPrefix(args[i], "--slug=") {
			slug = strings.TrimPrefix(args[i], "--slug=")
		}
	}
	pos := positionals(args, map[string]bool{"--share": true, "--title": true, "--desc": true, "--description": true, "--icon": true, "--slug": true})
	switch {
	case slug != "":
	case len(pos) > 1:
		slug = pos[1]
	case len(pos) == 1:
		slug = strings.TrimSuffix(filepath.Base(pos[0]), filepath.Ext(pos[0]))
	default:
		return Shipped{}, false
	}
	return Shipped{Kind: "page", Label: slug, Ref: link, Ts: ts}, true
}

// ── a small shell tokenizer: quotes, $(...) and heredocs ──

const heredocMark = "\x00heredoc:"

// splitCommands splits a command line into simple commands at unquoted ; & | ( ) and newlines.
func splitCommands(s string) [][]string {
	var cmds [][]string
	var words []string
	var cur strings.Builder
	inWord := false
	pending := ""
	flushWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	flushCmd := func() {
		flushWord()
		if len(words) > 0 {
			cmds = append(cmds, words)
		}
		words = nil
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			if s[i+1] != '\n' {
				cur.WriteByte(s[i+1])
				inWord = true
			}
			i += 2
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				cur.WriteString(s[i+1:])
				i = len(s)
			} else {
				cur.WriteString(s[i+1 : i+1+j])
				i += j + 2
			}
			inWord = true
		case c == '"':
			end, txt := readDouble(s, i+1)
			cur.WriteString(txt)
			inWord = true
			i = end
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			end := skipSubst(s, i+2)
			cur.WriteString(s[i:end])
			inWord = true
			i = end
		case c == '<' && strings.HasPrefix(s[i:], "<<") && !strings.HasPrefix(s[i:], "<<<"):
			flushWord()
			pending, i = heredocDelim(s, i+2)
		case c == ' ' || c == '\t' || c == '\r':
			flushWord()
			i++
		case c == '\n':
			flushWord()
			i++
			if pending != "" {
				body, end := heredocBody(s, i, pending)
				words = append(words, heredocMark+body)
				pending, i = "", end
			}
			flushCmd()
		case c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			flushCmd()
			i++
		case c == '#' && !inWord:
			if j := strings.IndexByte(s[i:], '\n'); j < 0 {
				i = len(s)
			} else {
				i += j
			}
		default:
			cur.WriteByte(c)
			inWord = true
			i++
		}
	}
	flushCmd()
	return cmds
}

// readDouble reads a double-quoted string starting after the opening quote.
func readDouble(s string, i int) (int, string) {
	var b strings.Builder
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			switch s[i+1] {
			case '"', '\\', '$', '`':
				b.WriteByte(s[i+1])
			case '\n':
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i+1])
			}
			i += 2
		case c == '"':
			return i + 1, b.String()
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			end := skipSubst(s, i+2)
			b.WriteString(s[i:end])
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return i, b.String()
}

// skipSubst returns the index just past the ) that closes a $( opened before i.
func skipSubst(s string, i int) int {
	depth, pending := 1, ""
	for i < len(s) {
		switch c := s[i]; {
		case c == '\\':
			i += 2
		case c == '\'':
			if j := strings.IndexByte(s[i+1:], '\''); j < 0 {
				return len(s)
			} else {
				i += j + 2
			}
		case c == '"':
			i, _ = readDouble(s, i+1)
		case c == '<' && strings.HasPrefix(s[i:], "<<") && !strings.HasPrefix(s[i:], "<<<"):
			pending, i = heredocDelim(s, i+2)
		case c == '\n' && pending != "":
			_, i = heredocBody(s, i+1, pending)
			pending = ""
		case c == '(':
			depth++
			i++
		case c == ')':
			depth--
			i++
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return len(s)
}

func heredocDelim(s string, i int) (string, int) {
	if i < len(s) && s[i] == '-' {
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i < len(s) && (s[i] == '\'' || s[i] == '"') {
		q := s[i]
		if j := strings.IndexByte(s[i+1:], q); j >= 0 {
			return s[i+1 : i+1+j], i + j + 2
		}
	}
	j := i
	for j < len(s) && (s[j] == '_' || s[j] == '-' || s[j] < utf8.RuneSelf && (unicode.IsLetter(rune(s[j])) || unicode.IsDigit(rune(s[j])))) {
		j++
	}
	return s[i:j], j
}

// heredocBody reads lines from i up to the delimiter line; returns the body and the index of that line's end.
func heredocBody(s string, i int, delim string) (string, int) {
	start := i
	for i <= len(s) {
		end := strings.IndexByte(s[i:], '\n')
		line := s[i:]
		if end >= 0 {
			line = s[i : i+end]
		}
		if strings.TrimSpace(line) == delim {
			return s[start:i], i + len(line)
		}
		if end < 0 {
			break
		}
		i += end + 1
	}
	return s[start:], len(s)
}
