package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ── titles and outcome lines ──

var (
	reMdLink    = regexp.MustCompile(`!?\[([^\]]*)\](\([^)]*\))?`)
	reMdEmph    = regexp.MustCompile("\\*\\*|__|`+|~~")
	reMdStar    = regexp.MustCompile(`(^|\s)[*_]([^*_\s][^*_]*)[*_]`)
	reSentence  = regexp.MustCompile(`[.!?;](\s|$)`)
	reLeadMark  = regexp.MustCompile(`^(\s*(#{1,6}|>|[-*+]|\d+[.)]|▎|▏|│)\s+)+`)
	reTrailRepo = regexp.MustCompile(`(?i)\s+(in|of|for|on) (this|the|our|my) (repository|repo|codebase|project|worktree)\b.*$`)
)

func repoBase(cwd string) string {
	cwd = strings.TrimRight(cwd, "/")
	switch {
	case cwd == "":
		return ""
	case cwd == strings.TrimRight(homeDir(), "/"):
		return "home"
	}
	return filepath.Base(cwd)
}

// stripMarkdown turns one line of markdown into plain text.
func stripMarkdown(s string) string {
	s = reLeadMark.ReplaceAllString(s, "")
	s = reMdLink.ReplaceAllString(s, "$1")
	s = reMdEmph.ReplaceAllString(s, "")
	s = reMdStar.ReplaceAllString(s, "$1$2")
	return strings.Join(strings.Fields(s), " ")
}

func junkTitle(t, repo string) bool {
	t = strings.TrimSpace(t)
	if t == "" || strings.EqualFold(t, repo) || t == "thread" {
		return true
	}
	for _, p := range []string{"**", "[", "#", "|", "<", "`", ">", "/", "~/", "./", "{"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	w := strings.Fields(t)[0]
	return strings.Contains(w, "/") && !strings.Contains(w, "://")
}

// displayTitle keeps a real title and otherwise derives one from the first prompt (also when the title is a copy of it).
func displayTitle(title, repo, prompt string) string {
	copied := title != "" && strings.HasPrefix(firstNonEmptyLine(prompt), strings.TrimSpace(title))
	if !copied && !junkTitle(title, repo) {
		return strings.TrimSpace(title)
	}
	if d := titleFromPrompt(prompt); d != "" {
		return d
	}
	if c := stripMarkdown(firstNonEmptyLine(title)); c != "" && !strings.EqualFold(c, repo) {
		return clipWords(c, 60)
	}
	return firstOf(repo, "Untitled")
}

var (
	boilerplate = []string{"please ", "hey, ", "hey ", "hi, ", "hi ", "ok, ", "ok ", "okay, ", "okay ", "now, ", "now ", "so ",
		"can you ", "could you ", "would you ", "will you ", "i want you to ", "i need you to ", "i'd like you to ", "go ahead and ",
		"in this repository, ", "in this repo, ", "in this repository ", "in this repo ", "your task is to ", "the task is to ", "task: "}
	reviewObjects = map[string]bool{"the": true, "this": true, "that": true, "my": true, "our": true, "a": true, "an": true, "these": true,
		"those": true, "last": true, "latest": true, "current": true, "recent": true, "pr": true, "commit": true, "diff": true, "branch": true}
)

func titleFromPrompt(p string) string {
	line := ""
	heading := ""
	for _, ln := range strings.Split(p, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "<") || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "---") {
			continue
		}
		if strings.HasPrefix(t, "#") {
			if heading == "" {
				heading = t
			}
			continue
		}
		line = t
		break
	}
	line = stripMarkdown(firstOf(line, heading))
	if line == "" {
		return ""
	}
	sentences := splitSentences(line)
	for len(sentences) > 1 && strings.HasPrefix(strings.ToLower(sentences[0]), "you are ") && !strings.HasPrefix(strings.ToLower(sentences[0]), "you are reviewing ") {
		sentences = sentences[1:]
	}
	s := sentences[0]
	for changed := true; changed; {
		changed = false
		low := strings.ToLower(s)
		for _, b := range boilerplate {
			if strings.HasPrefix(low, b) && len(s) > len(b) {
				s, changed = strings.TrimSpace(s[len(b):]), true
				break
			}
		}
	}
	low := strings.ToLower(s)
	for _, p := range []string{"you are reviewing ", "reviewing ", "review "} {
		if strings.HasPrefix(low, p) {
			obj := strings.TrimSpace(s[len(p):])
			if f := strings.Fields(obj); len(f) > 0 && (p != "review " || reviewObjects[strings.ToLower(f[0])]) {
				s = "review of " + obj
			}
			break
		}
	}
	s = reTrailRepo.ReplaceAllString(s, "")
	s = strings.TrimRight(strings.TrimSpace(s), ".,:;!?")
	if s == "" {
		return ""
	}
	r, n := utf8.DecodeRuneInString(s)
	return clipWords(string(unicode.ToUpper(r))+s[n:], 60)
}

func splitSentences(s string) []string {
	var out []string
	for {
		loc := reSentence.FindStringIndex(s)
		if loc == nil {
			break
		}
		if part := strings.TrimSpace(s[:loc[0]]); part != "" {
			out = append(out, part)
		}
		s = s[loc[1]:]
	}
	if t := strings.TrimSpace(s); t != "" {
		out = append(out, t)
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

// clipWords cuts s to at most n bytes at a word boundary, adding an ellipsis when cut.
func clipWords(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n-len("…")]
	if i := strings.LastIndexByte(cut, ' '); i > n/2 {
		cut = cut[:i]
	}
	for !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return strings.TrimRight(cut, " ,;:-") + "…"
}

// outcomeLine reduces a markdown reply to one plain sentence of at most 160 chars.
func outcomeLine(md string) string {
	var parts []string
	fence := false
	for _, ln := range strings.Split(md, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "```") {
			fence = !fence
			continue
		}
		if fence || t == "" || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "---") || strings.HasPrefix(t, "<") {
			continue
		}
		if t = stripMarkdown(t); t != "" {
			parts = append(parts, t)
		}
		if len(strings.Join(parts, " ")) > 200 {
			break
		}
	}
	text := strings.Join(parts, " ")
	if text == "" {
		return ""
	}
	out := ""
	for _, s := range splitSentences(text) {
		if out != "" {
			out += " "
		}
		out += strings.TrimRight(s, " ") + "."
		if len(out) >= 40 {
			break
		}
	}
	out = strings.ReplaceAll(out, "..", ".")
	return clipWords(out, 160)
}
