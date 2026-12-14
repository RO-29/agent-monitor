package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// hostPrompt is a first-run question the agent shows before it starts a session.
type hostPrompt struct {
	Kind    string             `json:"kind"`
	Agent   string             `json:"agent"`
	Folder  string             `json:"folder,omitempty"`
	Title   string             `json:"title,omitempty"`
	Text    string             `json:"text"`
	Options []hostPromptOption `json:"options"`

	cursor int      // option index under the cursor, -1 when the screen shows none
	digits []int    // option numbers as drawn, 0 when unnumbered
	keys   []string // a key that picks the option at once (Cursor's "(y)"), "" when none
	row    bool     // options side by side (OpenCode); the selection shows only in colour
}

type hostPromptOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

const (
	hostScreenTailLines = 8
	// The trust header must sit in the last screenful, and the options start soon after it.
	hostPromptHeaderWindow = 24
	hostPromptOptionsGap   = 12
	// A host past these has done real work, so a dialog on its screen is not the first-run question.
	hostPromptMaxOutBytes = 64 << 10
	hostPromptMaxLines    = 40
)

var (
	hostViewDial  = 500 * time.Millisecond
	hostViewTotal = 2 * time.Second
	hostViewTTL   = time.Second
	hostViewMu    sync.Mutex
	hostViews     = map[string]hostViewEntry{}
)

var (
	trustHeaderMarkers = []struct{ agent, text string }{
		{"claude", "is this a project you created or one you trust"},
		{"claude", "do you trust the files in this folder"},
		{"codex", "trust this folder?"},
		{"codex", "do you trust the contents of this directory"},
		{"codex", "allow codex to work in this folder"},
		{"cursor", "workspace trust required"},
	}
	trustGenericHeader = regexp.MustCompile(`(?i)\btrust\b.*\b(folder|directory|project)\b|\b(folder|directory|project)\b.*\btrust`)
	promptCursorRunes  = "❯›>▶➜→"
	promptNumbered     = regexp.MustCompile(`^(\d{1,2})[.)]\s+`)
	promptFooter       = regexp.MustCompile(`(?i)enter (to )?(confirm|continue|select|submit)|esc to (cancel|exit)|press enter`)
	trustDenyWords     = regexp.MustCompile(`(?i)\b(exit|quit|cancel)\b|\bdo(n't|n’t| not) trust\b`)
	hostAnswerSettle   = 200 * time.Millisecond
	hostAnswerQuiet    = 4 * time.Second
	hostAnswerMu       sync.Mutex
	hostAnsweredAt     = map[string]time.Time{}
	hostAnswering      = map[string]struct{}{}
)

// promptLine is one screen row with borders blanked, its label and the label's column.
type promptLine struct {
	cursor bool
	num    int
	col    int
	label  string
}

// keysOrNil drops a key list in which no option names a key.
func keysOrNil(keys []string) []string {
	for _, k := range keys {
		if k != "" {
			return keys
		}
	}
	return nil
}

var reBracketKey = regexp.MustCompile(`^\[([A-Za-z0-9])\]\s+(\S.*)$`)

// splitBracketKey reads Cursor's "[a] Trust this workspace" row: the key that picks it and its label.
func splitBracketKey(label string) (string, string) {
	if m := reBracketKey.FindStringSubmatch(label); m != nil {
		return strings.ToLower(m[1]), m[2]
	}
	return "", label
}

func parsePromptLine(s string) (promptLine, bool) {
	rs := []rune(s)
	for i, r := range rs {
		if strings.ContainsRune("│┃║", r) {
			rs[i] = ' '
		}
	}
	i := 0
	for i < len(rs) && unicode.IsSpace(rs[i]) {
		i++
	}
	if i == len(rs) {
		return promptLine{}, false
	}
	var pl promptLine
	if strings.ContainsRune(promptCursorRunes, rs[i]) && i+1 < len(rs) && unicode.IsSpace(rs[i+1]) {
		pl.cursor = true
		i++
		for i < len(rs) && unicode.IsSpace(rs[i]) {
			i++
		}
	}
	rest := string(rs[i:])
	if m := promptNumbered.FindStringSubmatch(rest); m != nil {
		for _, c := range m[1] {
			pl.num = pl.num*10 + int(c-'0')
		}
		i += len([]rune(m[0]))
	}
	pl.col = i
	pl.label = strings.TrimSpace(string(rs[i:]))
	return pl, pl.label != ""
}

// joinWrapped joins a numbered option's wrapped lines (unnumbered, at or past its label column) onto it.
func joinWrapped(lines []string) []string {
	out := make([]string, 0, len(lines))
	col := -1 // label column of the last numbered option, -1 after any other line
	for _, ln := range lines {
		pl, ok := parsePromptLine(ln)
		if ok && col >= 0 && !pl.cursor && pl.num == 0 && pl.col >= col && !promptFooter.MatchString(pl.label) {
			out[len(out)-1] = strings.TrimRight(out[len(out)-1], " ") + " " + pl.label
			continue
		}
		col = -1
		if ok && pl.num > 0 {
			col = pl.col
		}
		out = append(out, ln)
	}
	return out
}

func classifyTrustOption(label string) string {
	l := strings.ToLower(label)
	switch {
	case trustDenyWords.MatchString(l):
		return "deny"
	case strings.Contains(l, "trust") || strings.HasPrefix(l, "yes") || strings.HasPrefix(l, "allow"):
		return "trust"
	}
	return ""
}

// detectTrustPrompt finds a folder trust dialog on a rendered screen; nil when none is visible.
func detectTrustPrompt(screen, agent string) *hostPrompt {
	lines := joinWrapped(strings.Split(strings.TrimRight(screen, "\n "), "\n"))
	from := max(0, len(lines)-hostPromptHeaderWindow)
	head, who := -1, ""
	for i := from; i < len(lines); i++ {
		low := strings.ToLower(lines[i])
		for _, m := range trustHeaderMarkers {
			if strings.Contains(low, m.text) {
				head, who = i, m.agent
				break
			}
		}
		if head >= 0 {
			break
		}
	}
	if head < 0 {
		for i := from; i < len(lines); i++ {
			if trustGenericHeader.MatchString(lines[i]) {
				head = i
				break
			}
		}
	}
	if head < 0 {
		return nil
	}
	if agent != "" {
		who = agent
	}
	// The option list is the cursor row plus its neighbours whose label starts in the same column.
	first, last, cur := -1, -1, -1
	for i := head; i < len(lines) && i <= head+hostPromptOptionsGap+9; i++ {
		if pl, ok := parsePromptLine(lines[i]); ok && pl.cursor {
			cur = i
			break
		}
	}
	at := func(i int) (promptLine, bool) { return parsePromptLine(lines[i]) }
	if cur >= 0 {
		pc, _ := at(cur)
		first, last = cur, cur
		for i := cur - 1; i > head; i-- {
			pl, ok := at(i)
			if !ok || pl.col != pc.col || pl.cursor {
				break
			}
			first = i
		}
		for i := cur + 1; i < len(lines); i++ {
			pl, ok := at(i)
			if !ok || pl.col != pc.col || pl.cursor || promptFooter.MatchString(pl.label) {
				break
			}
			last = i
		}
	} else {
		for i := head + 1; i < len(lines) && (first >= 0 || i <= head+hostPromptOptionsGap); i++ {
			pl, ok := at(i)
			if ok && pl.num > 0 {
				if first < 0 {
					first = i
				}
				last = i
			} else if first >= 0 {
				break
			}
		}
	}
	if first < 0 || last-first < 1 || first-head > hostPromptOptionsGap {
		return nil
	}
	p := &hostPrompt{Kind: "trust", Agent: who, cursor: -1}
	seen := map[string]bool{}
	for i := first; i <= last; i++ {
		pl, _ := at(i)
		key, label := splitBracketKey(pl.label)
		id := classifyTrustOption(label)
		if id == "" || seen[id] {
			id = "option" + strconv.Itoa(i-first+1)
		}
		seen[id] = true
		if pl.cursor {
			p.cursor = i - first
		}
		p.Options = append(p.Options, hostPromptOption{ID: id, Label: label})
		p.digits = append(p.digits, pl.num)
		p.keys = append(p.keys, key)
	}
	p.keys = keysOrNil(p.keys)
	if !seen["trust"] {
		return nil
	}
	var text []string
	for i := head; i < first; i++ {
		if t := strings.TrimSpace(strings.Trim(lines[i], "│┃║ ")); t != "" {
			text = append(text, t)
		}
	}
	p.Text = strings.Join(text, " ")
	return p
}

// detectStartPrompt finds any menu: trust, Claude login chooser, cursor/numbered menu, keyed choices, or row menu.
func detectStartPrompt(screen, agent string) *hostPrompt {
	if p := detectTrustPrompt(screen, agent); p != nil {
		return p
	}
	if p := detectLoginPrompt(screen, agent); p != nil {
		return p
	}
	if p := detectMenuPrompt(screen, agent); p != nil {
		return p
	}
	if p := detectKeyedMenu(screen, agent); p != nil {
		return p
	}
	return detectRowMenu(screen, agent)
}

// detectLoginPrompt finds Claude's "Select login method" chooser even when no footer is shown.
func detectLoginPrompt(screen, agent string) *hostPrompt {
	lines := joinWrapped(strings.Split(strings.TrimRight(screen, "\n "), "\n"))
	from := max(0, len(lines)-hostPromptHeaderWindow)
	head := -1
	for i := from; i < len(lines); i++ {
		if strings.Contains(strings.ToLower(lines[i]), "select login method") {
			head = i
			break
		}
	}
	if head < 0 {
		return nil
	}
	first, last := -1, -1
	for i := head + 1; i < len(lines) && (first >= 0 || i <= head+hostPromptOptionsGap); i++ {
		pl, ok := parsePromptLine(lines[i])
		if ok && (pl.num > 0 || pl.cursor) && !promptFooter.MatchString(pl.label) {
			if first < 0 {
				first = i
			}
			last = i
		} else if first >= 0 {
			break
		}
	}
	if first < 0 || last-first < 1 {
		return nil
	}
	p := &hostPrompt{Kind: "login", Agent: firstOf(agent, "claude"), Title: strings.TrimSpace(strings.Trim(lines[head], "│┃║ :")), cursor: -1}
	var sub []string
	for i := head + 1; i < first; i++ {
		if t := strings.TrimSpace(strings.Trim(lines[i], "│┃║ ")); t != "" {
			sub = append(sub, t)
		}
	}
	p.Text = strings.Join(sub, " ")
	for i := first; i <= last; i++ {
		pl, _ := parsePromptLine(lines[i])
		if pl.cursor {
			p.cursor = i - first
		}
		p.Options = append(p.Options, hostPromptOption{ID: "option" + strconv.Itoa(i-first+1), Label: pl.label})
		p.digits = append(p.digits, pl.num)
	}
	return p
}

var (
	reKeyHint  = regexp.MustCompile(`(?i)^(.*?\S)\s+\(((?:esc|enter|tab|shift\+tab|[a-z])(?:\s+or\s+(?:esc|enter|tab|shift\+tab|[a-z]))*)\)\s*$`)
	reRowFoot  = regexp.MustCompile(`(?i)\s{2,}(?:ctrl\+\S+|⇆|enter )`)
	reRowSplit = regexp.MustCompile(`\s{3,}`)
)

// hintKey maps a Cursor hint such as "esc or n" to the key that picks the option, preferring a letter.
func hintKey(hint string) string {
	parts := strings.Split(strings.ToLower(hint), " or ")
	for _, h := range parts {
		if len(h) == 1 {
			return h
		}
	}
	switch parts[0] {
	case "esc":
		return "Escape"
	case "tab":
		return "Tab"
	case "shift+tab":
		return "BTab"
	case "enter":
		return "Enter"
	}
	return ""
}

// menuText is the title and text above a menu, preserving any "⚠ Auto-review:" warning lines.
func menuText(lines []string, first, from, blocks int) (string, string) {
	var text []string
	q := -1
	for i := first - 1; i >= from && i >= first-8; i-- {
		t := strings.TrimSpace(strings.Trim(lines[i], "│┃║ "))
		if isBoxRule(t) {
			break
		}
		if t == "" {
			if q >= 0 && len(text) > 0 && text[0] != "" {
				if blocks--; blocks <= 0 {
					break
				}
				text = append([]string{""}, text...)
				q++
			}
			continue
		}
		text = append([]string{t}, text...)
		if q < 0 && strings.HasSuffix(t, "?") {
			q = 0
		} else if q >= 0 {
			q++
		}
	}
	var title, body string
	if len(text) > 0 {
		if q < 0 {
			title, body = text[0], strings.Join(text[1:], " ")
		} else {
			t := q // q counts the lines added above the question line
			var rest []string
			for k, x := range text {
				if k != t && x != "" {
					rest = append(rest, x)
				}
			}
			title, body = text[t], strings.Join(rest, " ")
		}
	}
	// Preserve any "⚠ Auto-review:" warning even if separated by a rule or blank lines.
	for i := from; i < first; i++ {
		t := strings.TrimSpace(strings.Trim(lines[i], "│┃║ "))
		if strings.Contains(t, "Auto-review:") && !strings.Contains(title, t) && !strings.Contains(body, t) {
			if body == "" {
				body = t
			} else {
				body = t + " " + body
			}
		}
	}
	return title, body
}

// detectKeyedMenu finds Cursor's choices: rows that end with their key, such as "→ Run (once) (y)".
func detectKeyedMenu(screen, agent string) *hostPrompt {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	from := max(0, len(lines)-hostPromptHeaderWindow)
	last := -1
	for i := len(lines) - 1; i >= from && i >= len(lines)-16; i-- {
		if reKeyHint.MatchString(strings.TrimSpace(lines[i])) {
			last = i
			break
		}
	}
	if last < 0 {
		return nil
	}
	first := last
	for first-1 >= from && reKeyHint.MatchString(strings.TrimSpace(lines[first-1])) {
		first--
	}
	if last-first < 1 {
		return nil
	}
	p := &hostPrompt{Kind: "menu", Agent: agent, cursor: -1}
	p.Title, p.Text = menuText(lines, first, from, 2)
	seenDeny, seenPropose := false, false
	for i := first; i <= last; i++ {
		pl, _ := parsePromptLine(lines[i])
		m := reKeyHint.FindStringSubmatch(pl.label)
		id := "option" + strconv.Itoa(i-first+1)
		lowLabel := strings.ToLower(m[1])
		if strings.Contains(lowLabel, "propose") {
			if !seenPropose {
				id, seenPropose = "propose", true
			}
		} else if !seenDeny && (strings.Contains(strings.ToLower(m[2]), "esc") || menuDenyLabel.MatchString(m[1]) || strings.HasPrefix(m[1], "Reject")) {
			id, seenDeny = "deny", true
		}
		if pl.cursor {
			p.cursor = i - first
		}
		p.Options = append(p.Options, hostPromptOption{ID: id, Label: m[1]})
		p.digits = append(p.digits, pl.num)
		p.keys = append(p.keys, hintKey(m[2]))
	}
	return p
}

// detectRowMenu finds OpenCode's permission choices: one row such as "Allow once   Allow always   Reject"
// followed on the same line by "⇆ select  enter confirm".
func detectRowMenu(screen, agent string) *hostPrompt {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	from := max(0, len(lines)-hostPromptHeaderWindow)
	for i := len(lines) - 1; i >= from; i-- {
		ln := strings.TrimSpace(strings.Trim(lines[i], "│┃║ "))
		low := strings.ToLower(ln)
		if !strings.Contains(low, "enter confirm") || !strings.Contains(low, "select") {
			continue
		}
		loc := reRowFoot.FindStringIndex(ln)
		if loc == nil {
			return nil
		}
		labels := reRowSplit.Split(strings.TrimSpace(ln[:loc[0]]), -1)
		if len(labels) < 2 {
			return nil
		}
		p := &hostPrompt{Kind: "menu", Agent: agent, cursor: -1, row: true}
		p.Title, p.Text = menuText(lines, i, from, 1)
		seen := false
		for k, l := range labels {
			id := "option" + strconv.Itoa(k+1)
			if !seen && (menuDenyLabel.MatchString(l) || strings.HasPrefix(l, "Reject")) {
				id, seen = "deny", true
			}
			p.Options = append(p.Options, hostPromptOption{ID: id, Label: l})
			p.digits = append(p.digits, 0)
		}
		return p
	}
	return nil
}

// rowSelected finds which option of a row menu is drawn on a different background, from a screen with colours.
func rowSelected(ansi string, p *hostPrompt) int {
	for _, ln := range strings.Split(ansi, "\n") {
		var plain strings.Builder
		var bgs []string
		bg := ""
		for i := 0; i < len(ln); {
			if m := reStatusANSI.FindStringIndex(ln[i:]); m != nil && m[0] == 0 {
				if seq := ln[i : i+m[1]]; strings.HasSuffix(seq, "m") && strings.HasPrefix(seq, "\x1b[") {
					bg = sgrBackground(seq[2:len(seq)-1], bg)
				}
				i += m[1]
				continue
			}
			r, n := utf8.DecodeRuneInString(ln[i:])
			plain.WriteRune(r)
			bgs = append(bgs, bg)
			i += n
		}
		text := plain.String()
		var at []string
		for _, o := range p.Options {
			k := strings.Index(text, o.Label)
			if k < 0 {
				break
			}
			at = append(at, bgs[utf8.RuneCountInString(text[:k])])
		}
		if len(at) != len(p.Options) || len(at) < 2 {
			continue
		}
		count := map[string]int{}
		for _, b := range at {
			count[b]++
		}
		for k, b := range at {
			if count[b] == 1 {
				return k
			}
		}
		return -1
	}
	return -1
}

// sgrBackground applies one SGR parameter list to the current background colour.
func sgrBackground(params, bg string) string {
	ps := strings.Split(params, ";")
	for i := 0; i < len(ps); i++ {
		switch v := ps[i]; {
		case v == "" || v == "0" || v == "49":
			bg = ""
		case v == "48" || v == "38":
			n := 2
			if i+1 < len(ps) && ps[i+1] == "2" {
				n = 4
			}
			if v == "48" {
				bg = strings.Join(ps[i:min(len(ps), i+1+n)], ";")
			}
			i += n
		case len(v) == 2 && v[0] == '4' && v[1] >= '0' && v[1] <= '7', len(v) == 3 && v[:2] == "10":
			bg = v
		}
	}
	return bg
}

var menuDenyLabel = regexp.MustCompile(`(?i)^(no\b|continue without|skip\b|don.t\b|do not\b)`)

// isBoxEdge is a horizontal rule or the rounded top or bottom edge of a dialog box.
func isBoxEdge(t string) bool {
	return isBoxRule(t) || strings.HasPrefix(t, "╭") || strings.HasPrefix(t, "╰")
}

// detectMenuPrompt finds a menu with a cursor row and an "Enter to confirm" or "Esc to cancel" footer,
// such as Claude's "New MCP server found" dialog. Its title is the first line above the options.
func detectMenuPrompt(screen, agent string) *hostPrompt {
	lines := joinWrapped(strings.Split(strings.TrimRight(screen, "\n "), "\n"))
	from := max(0, len(lines)-hostPromptHeaderWindow)
	foot := -1
	for i := len(lines) - 1; i >= from; i-- {
		if promptFooter.MatchString(lines[i]) {
			foot = i
			break
		}
	}
	if foot < 0 {
		return nil
	}
	cur := -1
	for i := foot - 1; i >= from && i >= foot-hostPromptOptionsGap; i-- {
		if pl, ok := parsePromptLine(lines[i]); ok && pl.cursor {
			cur = i
			break
		}
	}
	if cur < 0 {
		return detectNumberedMenu(lines, foot, from, agent)
	}
	pc, _ := parsePromptLine(lines[cur])
	first, last := cur, cur
	for i := cur - 1; i >= from; i-- {
		pl, ok := parsePromptLine(lines[i])
		if !ok || pl.col != pc.col || pl.cursor {
			break
		}
		first = i
	}
	for i := cur + 1; i < foot; i++ {
		pl, ok := parsePromptLine(lines[i])
		if !ok || pl.col != pc.col || pl.cursor || promptFooter.MatchString(pl.label) {
			break
		}
		last = i
	}
	if last-first < 1 {
		return nil
	}
	top := first - 1
	for top >= from && top >= first-hostPromptOptionsGap && !isBoxEdge(strings.TrimSpace(lines[top])) {
		top--
	}
	var text []string
	for i := top + 1; i < first; i++ {
		if t := strings.TrimSpace(strings.Trim(lines[i], "│┃║ ")); t != "" {
			text = append(text, t)
		}
	}
	if len(text) == 0 {
		return nil
	}
	p := &hostPrompt{Kind: "menu", Agent: agent, Title: text[0], Text: strings.Join(text[1:], " "), cursor: -1}
	if strings.Contains(strings.ToLower(text[0]), "mcp server") {
		p.Kind = "mcp"
	} else if strings.Contains(strings.ToLower(text[0]), "select login method") {
		p.Kind = "login"
	}
	seen := map[string]bool{}
	for i := first; i <= last; i++ {
		pl, _ := parsePromptLine(lines[i])
		key, label := splitBracketKey(pl.label)
		id := "option" + strconv.Itoa(i-first+1)
		lowLabel := strings.ToLower(label)
		if strings.Contains(lowLabel, "propose") && !seen["propose"] {
			id = "propose"
		} else if menuDenyLabel.MatchString(label) && !seen["deny"] {
			id = "deny"
		}
		seen[id] = true
		if pl.cursor {
			p.cursor = i - first
		}
		p.Options = append(p.Options, hostPromptOption{ID: id, Label: label})
		p.digits = append(p.digits, pl.num)
		p.keys = append(p.keys, key)
	}
	p.keys = keysOrNil(p.keys)
	return p
}

// detectNumberedMenu reads a menu with no cursor mark: numbered rows from 1 just above the footer (OpenCode questions).
func detectNumberedMenu(lines []string, foot, from int, agent string) *hostPrompt {
	last := foot - 1
	for last >= from && strings.TrimSpace(strings.Trim(lines[last], "│┃║ ")) == "" {
		last--
	}
	first := last
	for first >= from {
		pl, ok := parsePromptLine(lines[first])
		if !ok || pl.num == 0 {
			break
		}
		first--
	}
	first++
	if last-first < 1 {
		return nil
	}
	if pl, _ := parsePromptLine(lines[first]); pl.num != 1 {
		return nil
	}
	p := &hostPrompt{Kind: "menu", Agent: agent, cursor: -1}
	p.Title, p.Text = menuText(lines, first, from, 1)
	if p.Title == "" {
		return nil
	}
	seen := false
	for i := first; i <= last; i++ {
		pl, _ := parsePromptLine(lines[i])
		id := "option" + strconv.Itoa(i-first+1)
		if !seen && menuDenyLabel.MatchString(pl.label) {
			id, seen = "deny", true
		}
		p.Options = append(p.Options, hostPromptOption{ID: id, Label: pl.label})
		p.digits = append(p.digits, pl.num)
	}
	return p
}

func (p *hostPrompt) index(id string) int {
	for i, o := range p.Options {
		if o.ID == id {
			return i
		}
	}
	return -1
}

// screenTail is the last lines of a screen with trailing blank rows dropped.
func screenTail(screen string, n int) []string {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	return lines
}

func hostAgentName(h *HostInfo) string {
	if h.Tool != "" {
		return canonicalAgentName(string(h.Tool))
	}
	return canonicalAgentName(h.Agent)
}

func canonicalAgentName(s string) string {
	s = strings.ToLower(s)
	switch {
	case strings.Contains(s, "claude"):
		return "claude"
	case strings.Contains(s, "codex"):
		return "codex"
	case strings.Contains(s, "cursor"):
		return "cursor"
	}
	return ""
}

func recentlyAnswered(id string) bool {
	hostAnswerMu.Lock()
	defer hostAnswerMu.Unlock()
	t, ok := hostAnsweredAt[id]
	if ok && time.Since(t) >= hostAnswerQuiet {
		delete(hostAnsweredAt, id)
		return false
	}
	return ok
}

// hostView is one read of an unlinked host: its visible screen and, when a dialog shows, its output size.
type hostView struct {
	screen string // visible rows
	lines  int    // non-blank rows in the host's recent history
	out    int64  // bytes the agent printed since start, -1 when unknown
}

type hostViewEntry struct {
	at  time.Time
	v   hostView
	err error
}

// fresh reports whether the host is still at its first screen, so a trust dialog there is the startup one.
func (v hostView) fresh() bool {
	if v.out >= 0 {
		return v.out <= hostPromptMaxOutBytes
	}
	return v.lines <= hostPromptMaxLines
}

// readHostView takes one screen read (and a ping only when a dialog shows) with short timeouts.
func readHostView(h *HostInfo) (hostView, error) {
	r, err := hostCallWithin(h, hostRequest{Op: "screen"}, hostViewDial, hostViewTotal)
	if err != nil {
		return hostView{}, err
	}
	all := strings.Split(r.Text, "\n")
	v := hostView{out: -1}
	for _, l := range all {
		if strings.TrimSpace(l) != "" {
			v.lines++
		}
	}
	if r.Rows > 0 && len(all) > r.Rows {
		all = all[len(all)-r.Rows:]
	}
	v.screen = strings.Join(all, "\n")
	if detectStartPrompt(v.screen, hostAgentName(h)) != nil {
		if p, err := hostCallWithin(h, hostRequest{Op: "ping"}, hostViewDial, hostViewTotal); err == nil {
			v.out = p.OutBytes
		}
	}
	return v, nil
}

// cachedHostView serves host list requests from a read at most hostViewTTL old.
func cachedHostView(h *HostInfo) (hostView, error) {
	hostViewMu.Lock()
	e, ok := hostViews[h.HostID]
	hostViewMu.Unlock()
	if ok && time.Since(e.at) < hostViewTTL {
		return e.v, e.err
	}
	v, err := readHostView(h)
	hostViewMu.Lock()
	hostViews[h.HostID] = hostViewEntry{at: time.Now(), v: v, err: err}
	hostViewMu.Unlock()
	return v, err
}

// pruneHostPromptState drops answer marks and cached reads of hosts that are gone.
func pruneHostPromptState(live []HostInfo) {
	ids := make(map[string]bool, len(live))
	for _, h := range live {
		ids[h.HostID] = true
	}
	hostAnswerMu.Lock()
	for id := range hostAnsweredAt {
		if !ids[id] {
			delete(hostAnsweredAt, id)
		}
	}
	hostAnswerMu.Unlock()
	hostViewMu.Lock()
	for id := range hostViews {
		if !ids[id] {
			delete(hostViews, id)
		}
	}
	hostViewMu.Unlock()
}

// withStartState adds the startup prompt and screen tail to an unlinked host regardless of prior shell lines.
func withStartState(h *HostInfo) {
	if h == nil || h.AgentID != "" {
		return
	}
	v, err := cachedHostView(h)
	if err != nil {
		return
	}
	h.ScreenTail = screenTail(v.screen, hostScreenTailLines)
	if recentlyAnswered(h.HostID) {
		return
	}
	if p := detectStartPrompt(v.screen, hostAgentName(h)); p != nil {
		if p.Kind == "trust" && !v.fresh() {
			return
		}
		p.Folder = h.Cwd
		h.Prompt = p
	}
}

func withStartStates(list []HostInfo) {
	var wg sync.WaitGroup
	for i := range list {
		if list[i].AgentID != "" {
			continue
		}
		wg.Add(1)
		go func(h *HostInfo) {
			defer wg.Done()
			withStartState(h)
		}(&list[i])
	}
	wg.Wait()
}

var errNoHostPrompt = errors.New("no prompt on the host screen")

// hostAnswer says what an answer sent: the option confirmed, or none when Escape dismissed the dialog.
type hostAnswer struct {
	Option string
	Key    string
}

func currentHostPrompt(h *HostInfo) (*hostPrompt, error) {
	v, err := readHostView(h)
	if err != nil {
		return nil, err
	}
	if h.AgentID != "" && !v.fresh() {
		return nil, errNoHostPrompt
	}
	p := detectStartPrompt(v.screen, hostAgentName(h))
	if p != nil && p.Kind == "trust" && !v.fresh() {
		return nil, errNoHostPrompt
	}
	return p, nil
}

// answerHostPrompt moves the cursor to the chosen option, checks the screen, then confirms with Enter.
func answerHostPrompt(h *HostInfo, option string) (hostAnswer, error) {
	return answerHostPromptBy("local", h, option)
}

// answerHostPromptBy is answerHostPrompt for a named caller; the audit log records the device.
func answerHostPromptBy(device string, h *HostInfo, option string) (hostAnswer, error) {
	if h.AgentID != "" {
		return hostAnswer{}, errNoHostPrompt
	}
	p, err := currentHostPrompt(h)
	if err != nil {
		return hostAnswer{}, err
	}
	if p == nil {
		return hostAnswer{}, errNoHostPrompt
	}
	sent, err := answerMenu(p, option, func(k []string) error { return hostSendKeys(h, k) }, func() (*hostPrompt, error) {
		q, err := currentHostPrompt(h)
		if errors.Is(err, errNoHostPrompt) {
			return nil, nil
		}
		return q, err
	})
	if err != nil {
		return sent, err
	}
	logAnswer(hostTargetPrefix+h.HostID, device, answerKindOf(sent.Option), sent.Option, p.Text)
	return sent, markAnswered(h, nil)
}

// answerMenu picks option on menu p: a digit when no cursor shows, else arrows, a re-read that the cursor
// is on it, then Enter. "cancel" picks the deny option, or presses Escape. A failed send returns no Key.
func answerMenu(p *hostPrompt, option string, send func([]string) error, reread func() (*hostPrompt, error)) (hostAnswer, error) {
	if option == "cancel" {
		if p.index("deny") < 0 {
			if err := send([]string{"Escape"}); err != nil {
				return hostAnswer{}, err
			}
			return hostAnswer{Key: "Escape"}, nil
		}
		option = "deny"
	}
	target := p.index(option)
	if target < 0 {
		return hostAnswer{}, errTerminalBadRequest{"unknown option " + option}
	}
	done := hostAnswer{Option: option, Key: "Enter"}
	if target < len(p.keys) && p.keys[target] != "" {
		return hostAnswer{Option: option, Key: p.keys[target]}, send([]string{p.keys[target]})
	}
	if p.cursor < 0 {
		if p.row {
			return hostAnswer{}, errors.New("agent-monitor cannot see which choice is selected; answer it in the terminal")
		}
		if p.digits[target] == 0 {
			return hostAnswer{}, errors.New("the prompt shows no cursor and no option numbers")
		}
		// A digit picks at once in most menus; Enter follows only when the same menu still shows.
		if err := send([]string{string(rune('0' + p.digits[target]%10))}); err != nil {
			return hostAnswer{}, err
		}
		time.Sleep(hostAnswerSettle)
		if q, err := reread(); err == nil && q != nil && sameOptions(p, q) {
			if err := send([]string{"Enter"}); err != nil {
				return hostAnswer{}, err
			}
		}
		return done, nil
	}
	if d := target - p.cursor; d != 0 {
		key := "Down"
		if d < 0 {
			key, d = "Up", -d
		}
		if p.row {
			key = map[string]string{"Down": "Right", "Up": "Left"}[key]
		}
		keys := make([]string, d)
		for i := range keys {
			keys[i] = key
		}
		if err := send(keys); err != nil {
			return hostAnswer{}, err
		}
		time.Sleep(hostAnswerSettle)
		q, err := reread()
		if err != nil {
			return hostAnswer{}, err
		}
		if q == nil || q.cursor != target || len(q.Options) <= target || q.Options[target].Label != p.Options[target].Label {
			return hostAnswer{}, errors.New("the cursor did not reach the option; nothing was confirmed")
		}
	}
	if err := send([]string{"Enter"}); err != nil {
		return hostAnswer{}, err
	}
	return done, nil
}

func sameOptions(a, b *hostPrompt) bool {
	if len(a.Options) != len(b.Options) {
		return false
	}
	for i := range a.Options {
		if a.Options[i].Label != b.Options[i].Label {
			return false
		}
	}
	return true
}

func markAnswered(h *HostInfo, err error) error {
	hostViewMu.Lock()
	delete(hostViews, h.HostID)
	hostViewMu.Unlock()
	if err == nil {
		hostAnswerMu.Lock()
		hostAnsweredAt[h.HostID] = time.Now()
		hostAnswerMu.Unlock()
	}
	return err
}

func serveHostAnswer(w http.ResponseWriter, r *http.Request) {
	var h *HostInfo
	if hostRegistry != nil {
		h = hostRegistry.Get(r.PathValue("id"))
	}
	if h == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "host not found"})
		return
	}
	var in struct {
		Option string `json:"option"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || in.Option == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "option required"})
		return
	}
	hostAnswerMu.Lock()
	_, busy := hostAnswering[h.HostID]
	if !busy {
		hostAnswering[h.HostID] = struct{}{}
	}
	hostAnswerMu.Unlock()
	if busy {
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "an answer is already being sent"})
		return
	}
	defer func() {
		hostAnswerMu.Lock()
		delete(hostAnswering, h.HostID)
		hostAnswerMu.Unlock()
	}()
	sent, err := answerHostPromptBy(requestDeviceName(r), h, in.Option)
	switch {
	case err == nil:
		out := map[string]any{"ok": true, "key": sent.Key}
		if sent.Option != "" {
			out["option"] = sent.Option
		}
		writeJSON(w, out)
	case errors.Is(err, errNoHostPrompt):
		writeJSONStatus(w, http.StatusConflict, map[string]any{"error": err.Error()})
	case errors.As(err, new(errTerminalBadRequest)):
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	default:
		writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
	}
}
