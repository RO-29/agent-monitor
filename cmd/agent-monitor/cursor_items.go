package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Cursor CLI chats: meta names the newest root blob, whose protobuf field 1 lists message blob ids in order;
// each message blob is JSON in the Vercel AI SDK shape (role + content parts).

type cursorMsg struct {
	Role            string          `json:"role"`
	Content         json.RawMessage `json:"content"`
	ProviderOptions *struct {
		Cursor *struct {
			RequestID string `json:"requestId"`
		} `json:"cursor"`
	} `json:"providerOptions"`
}

type cursorPart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
}

var (
	reCursorTime = regexp.MustCompile(`<timestamp>([^<]+)</timestamp>`)
	reCursorWS   = regexp.MustCompile(`Workspace Path: ([^\\"]+)`) // raw JSON: stop at \n or the closing quote
)

var cursorIDReplacer = strings.NewReplacer("\n", "_", "\r", "_")

func sanitizeCursorID(id string) string {
	return cursorIDReplacer.Replace(id)
}

func cursorTagInner(s, tag string) string {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	start := strings.Index(s, openPrefix)
	if start < 0 {
		return ""
	}
	after := start + len(openPrefix)
	if after >= len(s) || (s[after] != '>' && s[after] != ' ' && s[after] != '\n' && s[after] != '\t') {
		return ""
	}
	gt := strings.IndexByte(s[after:], '>')
	if gt < 0 {
		return ""
	}
	body := s[after+gt+1:]
	if end := strings.Index(body, closeTag); end >= 0 {
		return strings.TrimSpace(body[:end])
	}
	return strings.TrimSpace(body)
}

func stripXMLBlock(s, tag string) string {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	for {
		start := strings.Index(s, openPrefix)
		if start < 0 {
			return s
		}
		after := start + len(openPrefix)
		if after >= len(s) || (s[after] != '>' && s[after] != ' ' && s[after] != '\n' && s[after] != '\t') {
			gt := strings.IndexByte(s[start:], '>')
			if gt < 0 {
				return s
			}
			return s[:start+gt+1] + stripXMLBlock(s[start+gt+1:], tag)
		}
		gt := strings.IndexByte(s[after:], '>')
		if gt < 0 {
			return s[:start]
		}
		end := strings.Index(s[after+gt+1:], closeTag)
		if end < 0 {
			return strings.TrimSpace(s[:start])
		}
		s = s[:start] + s[after+gt+1+end+len(closeTag):]
	}
}

func isNumberedImageLine(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(s) && s[i] == '.' && (s[i+1] == ' ' || s[i+1] == '\t')
}

func cursorImageNote(raw string) string {
	inner := cursorTagInner(raw, "image_files")
	if inner == "" {
		return ""
	}
	n := strings.Count(inner, "<image_file>") + strings.Count(inner, "<image_file ")
	if n == 0 {
		numbered := 0
		nonEmpty := 0
		for _, ln := range strings.Split(inner, "\n") {
			t := strings.TrimSpace(ln)
			if t == "" {
				continue
			}
			nonEmpty++
			if isNumberedImageLine(t) {
				numbered++
			}
		}
		if numbered > 0 {
			n = numbered
		} else {
			n = nonEmpty
		}
	}
	if n <= 1 {
		return "[1 image attached]"
	}
	return fmt.Sprintf("[%d images attached]", n)
}

var cursorStripTags = []string{
	"timestamp", "message_address", "system_reminder", "system-reminder", "user_info", "attached_files", "image_files",
	"rules", "agent_skills", "dynamic_tool_catalog", "available_subagent_types", "available_subagent_models",
	"agent_transcripts", "system_communication", "system-communication",
}

// cleanCursorUserText strips Cursor XML wrappers, condenses system notifications, and keeps plain user turns.
func cleanCursorUserText(raw string) (text string, isSystemNotice bool) {
	imgNote := cursorImageNote(raw)
	if start := strings.Index(raw, "<user_query>"); start >= 0 {
		inner := raw[start+len("<user_query>"):]
		if end := strings.LastIndex(inner, "</user_query>"); end >= 0 {
			inner = inner[:end]
		}
		text = strings.TrimSpace(inner)
		if isCursorSubagentFollowUp(text) {
			if strings.Contains(raw, "<system_notification>") || strings.Contains(raw, "<system_notification ") {
				return cleanCursorSystemNotification(raw), true
			}
			return "[Subagent follow-up] " + clipString(strings.TrimSpace(firstLine(text)), 240), true
		}
		if imgNote != "" {
			if text == "" {
				text = imgNote
			} else {
				text += "\n" + imgNote
			}
		}
		return text, false
	}
	if strings.Contains(raw, "<system_notification>") || strings.Contains(raw, "<system_notification ") {
		return cleanCursorSystemNotification(raw), true
	}
	s := raw
	for _, tag := range cursorStripTags {
		s = stripXMLBlock(s, tag)
	}
	text = strings.TrimSpace(s)
	if isCursorSubagentFollowUp(text) {
		first := strings.TrimSpace(firstLine(text))
		return "[Subagent follow-up] " + clipString(first, 240), true
	}
	if imgNote != "" {
		if text == "" {
			text = imgNote
		} else {
			text += "\n" + imgNote
		}
	}
	return text, false
}

func cleanCursorSystemNotification(raw string) string {
	blk := cursorTagInner(raw, "system_notification")
	summary := strings.Join(strings.Fields(cursorTagInner(blk, "user_visible_high_level_summary")), " ")
	title := strings.Join(strings.Fields(cursorTagInner(blk, "title")), " ")
	status := strings.Join(strings.Fields(cursorTagInner(blk, "status")), " ")
	label := "Subagent completed"
	if status != "" && !strings.EqualFold(status, "completed") {
		label = "Subagent " + strings.ToLower(status)
	}
	body := summary
	if body == "" {
		body = title
	} else if title != "" && !strings.Contains(strings.ToLower(body), strings.ToLower(title)) {
		body = title + ": " + body
	}
	if body != "" {
		return "[" + label + "] " + clipString(body, 600)
	}
	return "[" + label + "]"
}

func isCursorSubagentFollowUp(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	return strings.Contains(low, "perform any necessary follow-up actions in response to the subagent completion above") ||
		strings.Contains(low, "briefly inform the user about the task result and perform any follow-up actions")
}

// splitCursorThinking extracts standalone <think> envelopes outside code fences without corrupting literal code/prose.
func splitCursorThinking(raw string) (thinking []string, text string) {
	if !strings.Contains(raw, "<think>") {
		return nil, strings.TrimSpace(raw)
	}
	lines := strings.Split(raw, "\n")
	var out []string
	var thinkBuf []string
	inThink := false
	fenceChar := byte(0)
	fenceLen := 0
	flushThink := func() {
		if t := strings.TrimSpace(strings.Join(thinkBuf, "\n")); t != "" {
			thinking = append(thinking, t)
		}
		thinkBuf = nil
		inThink = false
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inThink {
			if fenceChar == 0 {
				if (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) && len(trimmed) >= 3 {
					ch := trimmed[0]
					n := 0
					for n < len(trimmed) && trimmed[n] == ch {
						n++
					}
					if n >= 3 {
						fenceChar, fenceLen = ch, n
					}
					out = append(out, line)
					continue
				}
			} else {
				n := 0
				for n < len(trimmed) && trimmed[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					fenceChar, fenceLen = 0, 0
				}
				out = append(out, line)
				continue
			}
			// Only treat <think> at line start outside fences as a reasoning envelope.
			if strings.HasPrefix(trimmed, "<think>") {
				rest := trimmed[len("<think>"):]
				if end := strings.Index(rest, "</think>"); end >= 0 {
					if t := strings.TrimSpace(rest[:end]); t != "" {
						thinking = append(thinking, t)
					}
					if after := strings.TrimSpace(rest[end+len("</think>"):]); after != "" {
						out = append(out, after)
					}
					continue
				}
				inThink = true
				if rest != "" {
					thinkBuf = append(thinkBuf, rest)
				}
				continue
			}
			out = append(out, line)
			continue
		}
		if end := strings.Index(line, "</think>"); end >= 0 {
			if before := line[:end]; strings.TrimSpace(before) != "" {
				thinkBuf = append(thinkBuf, before)
			}
			flushThink()
			if after := strings.TrimSpace(line[end+len("</think>"):]); after != "" {
				out = append(out, after)
			}
			continue
		}
		thinkBuf = append(thinkBuf, line)
	}
	if inThink {
		flushThink()
	}
	return thinking, strings.TrimSpace(strings.Join(out, "\n"))
}

var cursorItemCache = struct {
	mu sync.Mutex
	m  map[string]cursorParsed
}{m: map[string]cursorParsed{}}

type cursorParsed struct {
	stamp string
	items []*OItem
	runs  []*ORun
	cwd   string // "Workspace Path" from Cursor's context message
}

// cursorItemsFor reads a Cursor chat dir into items and runs; the parse is cached until store.db or its WAL changes.
func cursorItemsFor(threadID, chatDir string) ([]*OItem, []*ORun, error) {
	storeDB := chatDir + "/store.db"
	stamp := ""
	for _, p := range []string{storeDB, storeDB + "-wal"} {
		if st, err := os.Stat(p); err == nil {
			stamp += fmt.Sprintf("%d/%d;", st.Size(), st.ModTime().UnixNano())
		}
	}
	if stamp == "" {
		return nil, nil, os.ErrNotExist
	}
	cacheKey := threadID + "\x00" + chatDir
	cursorItemCache.mu.Lock()
	if c, ok := cursorItemCache.m[cacheKey]; ok && c.stamp == stamp {
		items, runs := c.items, c.runs
		cursorItemCache.mu.Unlock()
		return items, runs, nil
	}
	cursorItemCache.mu.Unlock()

	rootHex, _, _, createdAt := cursorReadMetaFields(storeDB)
	blobs := cursorLoadAllBlobs(storeDB)
	root, ok := blobs[rootHex]
	if !ok {
		return nil, nil, fmt.Errorf("cursor chat has no root blob")
	}
	order := cursorOrder(root)
	items, runs := cursorBuild(threadID, order, blobs, createdAt)

	cursorItemCache.mu.Lock()
	if len(cursorItemCache.m) > 32 {
		for k := range cursorItemCache.m {
			delete(cursorItemCache.m, k)
			if len(cursorItemCache.m) <= 16 {
				break
			}
		}
	}
	cursorItemCache.m[cacheKey] = cursorParsed{stamp: stamp, items: items, runs: runs, cwd: cursorWorkspace(order, blobs)}
	cursorItemCache.mu.Unlock()
	return items, runs, nil
}

// cursorRefItems reads a Cursor thread from its transcript path: desktop, host sqlite, agent transcript or store.db chat dir.
func cursorRefItems(ref watchedRef) ([]*OItem, []*ORun, error) {
	if id, ok := strings.CutPrefix(ref.Path, cursorDeskPrefix); ok {
		return cursorDesktopItems(ref.ID, id)
	}
	if id, ok := strings.CutPrefix(ref.Path, cursorHostPrefix); ok {
		return cursorHostItems(ref.ID, id)
	}
	if isCursorTranscript(ref.Path) {
		return cursorTranscriptItems(ref.ID, ref.Path)
	}
	return cursorItemsFor(ref.ID, ref.Path)
}

// cursorWorkspace finds the "Workspace Path:" line Cursor puts in its first context message.
func cursorWorkspace(order []string, blobs map[string][]byte) string {
	for _, id := range order[:min(len(order), 4)] {
		if m := reCursorWS.FindSubmatch(blobs[id]); m != nil {
			return strings.TrimSpace(string(m[1]))
		}
	}
	return ""
}

// cursorChatCwd is the chat's workspace folder from its messages ("" when unknown).
func cursorChatCwd(chatDir string) string {
	if _, _, err := cursorItemsFor("", chatDir); err != nil {
		return ""
	}
	cursorItemCache.mu.Lock()
	defer cursorItemCache.mu.Unlock()
	return cursorItemCache.m["\x00"+chatDir].cwd
}

// cursorOrder returns the 32-byte ids in the root blob's field 1, in order.
func cursorOrder(buf []byte) []string {
	var out []string
	for i := 0; i < len(buf); {
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			break
		}
		i += n
		switch tag & 7 {
		case 0:
			_, n := binary.Uvarint(buf[i:])
			if n <= 0 {
				return out
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			l, n := binary.Uvarint(buf[i:])
			if n <= 0 || i+n+int(l) > len(buf) {
				return out
			}
			i += n
			if tag>>3 == 1 && l == 32 {
				out = append(out, hex.EncodeToString(buf[i:i+32]))
			}
			i += int(l)
		default:
			return out
		}
	}
	return out
}

func cursorBuild(threadID string, order []string, blobs map[string][]byte, createdAt int64) ([]*OItem, []*ORun) {
	var items []*OItem
	var runs []*ORun
	var run *ORun
	tools := map[string]*OItem{}
	seenIDs := map[string]int{}
	ts := createdAt
	add := func(id string, it *OItem) {
		baseID := sanitizeCursorID(threadID + "@" + id)
		n := seenIDs[baseID]
		seenIDs[baseID] = n + 1
		if n > 0 {
			baseID = fmt.Sprintf("%s.%d", baseID, n+1)
		}
		it.ID, it.ThreadID, it.StartedAt = baseID, threadID, ts
		if run != nil {
			it.RunID = run.ID
		}
		items = append(items, it)
	}
	closeStarted := func(endTs int64) {
		if run == nil {
			return
		}
		for k := len(items) - 1; k >= 0 && items[k].RunID == run.ID; k-- {
			if items[k].Status == "started" {
				items[k].Status, items[k].EndedAt = "completed", endTs
			}
		}
	}
	for _, bid := range order {
		raw := blobs[strings.ToUpper(bid)]
		if raw == nil {
			raw = blobs[bid]
		}
		var m cursorMsg
		if raw == nil || json.Unmarshal(raw, &m) != nil || m.Role == "" {
			continue
		}
		parts := cursorParts(m.Content)
		short := bid[:12]
		switch m.Role {
		case "user":
			var rawText string
			for _, p := range parts {
				if p.Type == "text" {
					rawText += p.Text
				}
			}
			if t := reCursorTime.FindStringSubmatch(rawText); t != nil {
				if at := parseCursorTime(t[1]); at > 0 {
					ts = at
				}
			}
			text, isSystemNotice := cleanCursorUserText(rawText)
			if text == "" {
				continue
			}
			if isSystemNotice {
				add(short+".n", &OItem{Kind: "other", Command: "notice", Status: "completed", Text: text, EndedAt: ts})
				continue
			}
			closeStarted(ts)
			if run != nil && run.Status == "running" {
				run.Status, run.EndedAt = "completed", ts
			}
			turnID := ""
			if m.ProviderOptions != nil && m.ProviderOptions.Cursor != nil {
				turnID = strings.TrimSpace(m.ProviderOptions.Cursor.RequestID)
			}
			run = &ORun{ID: sanitizeCursorID(threadID + "@" + short), ThreadID: threadID, Index: len(runs), TurnID: turnID, Prompt: text, Status: "running", StartedAt: ts}
			runs = append(runs, run)
			add(short+".0", &OItem{Kind: "user", Status: "completed", Text: text, EndedAt: ts})
		case "assistant":
			for i, p := range parts {
				id := fmt.Sprintf("%s.%d", short, i)
				switch p.Type {
				case "text":
					thinks, text := splitCursorThinking(p.Text)
					for ti, t := range thinks {
						tid := id + "r"
						if ti > 0 {
							tid = fmt.Sprintf("%sr%d", id, ti)
						}
						add(tid, &OItem{Kind: "reasoning", Status: "completed", Text: t})
					}
					if text != "" {
						add(id, &OItem{Kind: "agent", Status: "completed", Text: text})
					}
				case "reasoning":
					if t := strings.TrimSpace(p.Text); t != "" {
						add(id, &OItem{Kind: "reasoning", Status: "completed", Text: t})
					}
				case "tool-call":
					it := cursorToolItem(p)
					add(id, it)
					if p.ToolCallID != "" {
						tools[p.ToolCallID] = it
					}
				}
			}
		case "tool":
			for _, p := range parts {
				if it := tools[p.ToolCallID]; it != nil && p.Type == "tool-result" {
					it.Output, it.Status, it.EndedAt = clipString(cursorResultText(p.Result), 8192), "completed", ts
					if it.Kind == "fileChange" && len(it.Files) > 0 && it.Files[0].Add == 0 && it.Files[0].Del == 0 {
						it.Files[0].Add, it.Files[0].Del = cursorDiffCounts(p.Result)
					}
				}
			}
		}
	}
	active := false
	if s := sessionFor(threadID); s != nil && (s.State == StateRunning || s.State == StateAwaitingPermission) {
		active = true
	}
	if run != nil && run.Status == "running" && !active {
		closeStarted(ts)
		run.Status, run.EndedAt = "completed", ts
	}
	return items, runs
}

func cursorParts(c json.RawMessage) []cursorPart {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return []cursorPart{{Type: "text", Text: s}}
	}
	var ps []cursorPart
	_ = json.Unmarshal(c, &ps)
	return ps
}

// cursorUnwrapJSON unwraps a JSON-encoded JSON string (used by Cursor toolFormerData.params and result).
func cursorUnwrapJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		t := strings.TrimSpace(s)
		if (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Valid([]byte(t)) {
			return json.RawMessage(t)
		}
	}
	return raw
}

// cursorMergeToolArgs merges rawArgs and params (unwrapping stringified JSON objects).
func cursorMergeToolArgs(rawArgs string, params json.RawMessage) json.RawMessage {
	merged := map[string]any{}
	var pMap map[string]any
	if p := cursorUnwrapJSON(params); len(p) > 0 && json.Unmarshal(p, &pMap) == nil {
		for k, v := range pMap {
			merged[k] = v
		}
	}
	var rMap map[string]any
	if trimmed := strings.TrimSpace(rawArgs); trimmed != "" {
		r := cursorUnwrapJSON(json.RawMessage(trimmed))
		if json.Unmarshal(r, &rMap) == nil {
			for k, v := range rMap {
				merged[k] = v
			}
		}
	}
	if len(merged) == 0 {
		if trimmed := strings.TrimSpace(rawArgs); trimmed != "" && json.Valid([]byte(trimmed)) {
			return json.RawMessage(trimmed)
		}
		return cursorUnwrapJSON(params)
	}
	b, _ := json.Marshal(merged)
	return b
}

// countUnifiedDiffLines counts added and removed lines in a unified diff string.
func countUnifiedDiffLines(s string) (add, del int) {
	for _, ln := range strings.Split(s, "\n") {
		if strings.HasPrefix(ln, "+++") || strings.HasPrefix(ln, "---") ||
			strings.HasPrefix(ln, "@@") || strings.HasPrefix(ln, "diff ") ||
			strings.HasPrefix(ln, "index ") || strings.HasPrefix(ln, `\ `) {
			continue
		}
		if strings.HasPrefix(ln, "+") {
			add++
		} else if strings.HasPrefix(ln, "-") {
			del++
		}
	}
	return add, del
}

func cursorIntField(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		}
	}
	return 0, false
}

func cursorDiffCountsFromObj(obj map[string]any) (add, del int) {
	if obj == nil {
		return 0, 0
	}
	if a, okA := cursorIntField(obj, "addedLines", "linesAdded", "additions", "added"); okA {
		d, _ := cursorIntField(obj, "removedLines", "linesRemoved", "deletions", "removed", "deleted")
		if a > 0 || d > 0 {
			return a, d
		}
	}
	for _, k := range []string{"diffString", "fileDiff", "patch"} {
		if ds, ok := obj[k].(string); ok && ds != "" {
			if a, d := countUnifiedDiffLines(ds); a > 0 || d > 0 {
				return a, d
			}
		}
	}
	if chunks, ok := obj["chunks"].([]any); ok {
		var ta, td int
		for _, ch := range chunks {
			cm, _ := ch.(map[string]any)
			if cm == nil {
				continue
			}
			if ds, _ := cm["diffString"].(string); ds != "" {
				a, d := countUnifiedDiffLines(ds)
				ta += a
				td += d
			}
		}
		if ta > 0 || td > 0 {
			return ta, td
		}
	}
	if mod, okM := obj["modified"].([]any); okM {
		orig, _ := obj["original"].([]any)
		var ms, os []string
		for _, x := range mod {
			if s, ok := x.(string); ok {
				ms = append(ms, s)
			}
		}
		for _, x := range orig {
			if s, ok := x.(string); ok {
				os = append(os, s)
			}
		}
		if len(ms) > 0 || len(os) > 0 {
			return lineDiffCounts(strings.Join(os, "\n"), strings.Join(ms, "\n"))
		}
	}
	for _, k := range []string{"precomputedDiff", "diff"} {
		switch sub := obj[k].(type) {
		case string:
			if a, d := countUnifiedDiffLines(sub); a > 0 || d > 0 {
				return a, d
			}
		case map[string]any:
			if a, d := cursorDiffCountsFromObj(sub); a > 0 || d > 0 {
				return a, d
			}
		}
	}
	oldS := firstOf(str(obj["old_string"]), str(obj["oldString"]))
	newS := firstOf(str(obj["new_string"]), str(obj["newString"]))
	if oldS != "" || newS != "" {
		return lineDiffCounts(oldS, newS)
	}
	return 0, 0
}

// cursorDiffCounts extracts file diff line additions and deletions from Cursor tool JSON payloads.
func cursorDiffCounts(sources ...json.RawMessage) (add, del int) {
	for _, raw := range sources {
		if len(raw) == 0 {
			continue
		}
		u := cursorUnwrapJSON(raw)
		var obj map[string]any
		if json.Unmarshal(u, &obj) == nil && obj != nil {
			if a, d := cursorDiffCountsFromObj(obj); a > 0 || d > 0 {
				return a, d
			}
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			if a, d := countUnifiedDiffLines(s); a > 0 || d > 0 {
				return a, d
			}
		}
	}
	return 0, 0
}

func cursorReadPlanSnippet(planURI string) (title, overview string) {
	p := strings.TrimSpace(planURI)
	if p == "" {
		return "", ""
	}
	if strings.HasPrefix(p, "file://") {
		if u, err := url.Parse(p); err == nil && u.Path != "" {
			p = u.Path
		}
	}
	f, err := os.Open(p)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 4096))
	var lines []string
	for _, ln := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || t == "---" {
			continue
		}
		if title == "" && strings.HasPrefix(t, "#") {
			title = strings.TrimSpace(strings.TrimLeft(t, "#"))
			continue
		}
		lines = append(lines, t)
		if len(lines) >= 4 {
			break
		}
	}
	return clipString(title, 120), clipString(strings.Join(lines, " "), 240)
}

// cursorFormatAskQuestion formats ask_question arguments into a concise prompt summary and match hint.
func cursorFormatAskQuestion(args map[string]any) (string, string) {
	if len(args) == 0 {
		return "Cursor asks a question in this chat.", ""
	}
	var lines []string
	firstHint := ""
	if title := strings.TrimSpace(str(args["title"])); title != "" {
		lines = append(lines, "Question: "+clipString(title, 160))
		firstHint = clipString(title, 120)
	}
	if qs, ok := args["questions"].([]any); ok {
		for _, item := range qs {
			qm, _ := item.(map[string]any)
			if qm == nil {
				continue
			}
			prompt := strings.TrimSpace(firstOf(str(qm["prompt"]), str(qm["question"]), str(qm["text"])))
			if prompt != "" {
				if firstHint == "" {
					firstHint = clipString(prompt, 120)
				}
				prefix := "Q: "
				if len(lines) == 0 {
					prefix = "Question: "
				}
				multi := false
				for _, mk := range []string{"allow_multiple", "allowMultiple", "multiSelect", "multi_select"} {
					if b, ok := qm[mk].(bool); ok && b {
						multi = true
						break
					}
				}
				if multi {
					lines = append(lines, prefix+clipString(prompt, 200)+" (multiple)")
				} else {
					lines = append(lines, prefix+clipString(prompt, 200))
				}
			}
			if opts, ok := qm["options"].([]any); ok && len(opts) > 0 {
				var labels []string
				for _, o := range opts {
					om, _ := o.(map[string]any)
					if om == nil {
						continue
					}
					if l := strings.TrimSpace(firstOf(str(om["label"]), str(om["text"]), str(om["title"]))); l != "" {
						labels = append(labels, clipString(l, 60))
					}
				}
				if len(labels) > 0 {
					lines = append(lines, "Options: "+clipString(strings.Join(labels, ", "), 240))
				}
			}
			if len(lines) >= 6 {
				break
			}
		}
	}
	if len(lines) == 0 {
		if q := strings.TrimSpace(firstOf(str(args["prompt"]), str(args["question"]))); q != "" {
			return "Question: " + clipString(q, 240), clipString(q, 120)
		}
		return "Cursor asks a question in this chat.", ""
	}
	return strings.Join(lines, "\n"), firstHint
}

// cursorFormatCreatePlan formats create_plan arguments and optional planUri into a readable summary.
func cursorFormatCreatePlan(args map[string]any, planURI string) (string, string) {
	title := strings.TrimSpace(firstOf(str(args["name"]), str(args["title"])))
	overview := strings.TrimSpace(firstOf(str(args["overview"]), str(args["summary"])))
	uri := strings.TrimSpace(firstOf(planURI, str(args["planUri"]), str(args["plan_uri"]), str(args["uri"]), str(args["file_path"])))
	if (title == "" || overview == "") && uri != "" {
		ft, fo := cursorReadPlanSnippet(uri)
		if title == "" {
			title = ft
		}
		if overview == "" {
			overview = fo
		}
	}
	if overview == "" {
		if plan := strings.TrimSpace(str(args["plan"])); plan != "" {
			overview = clipString(strings.Join(strings.Fields(plan), " "), 240)
		}
	}
	hint := firstOf(clipString(title, 120), clipString(uri, 120))
	var lines []string
	if title != "" {
		lines = append(lines, "Plan: "+clipString(title, 180))
	} else {
		lines = append(lines, "Review plan")
	}
	if overview != "" {
		lines = append(lines, clipString(overview, 260))
	}
	if uri != "" {
		lines = append(lines, clipString(uri, 200))
	}
	return strings.Join(lines, "\n"), hint
}

// cursorFormatSwitchMode formats switch_mode arguments into a readable summary and hint.
func cursorFormatSwitchMode(args map[string]any) (string, string) {
	mode := strings.TrimSpace(firstOf(str(args["target_mode_id"]), str(args["targetModeId"]), str(args["targetMode"]), str(args["mode"])))
	why := strings.TrimSpace(firstOf(str(args["explanation"]), str(args["reason"])))
	head := "Switch mode"
	if mode != "" {
		head = "Switch mode to " + mode
	}
	if why != "" {
		return head + ": " + clipString(why, 220), firstOf(mode, head)
	}
	return head, firstOf(mode, head)
}

// cursorToolItem shows MCP, shell, file, and other Cursor tool calls with their main argument.
func cursorToolItem(p cursorPart) *OItem {
	rawArgs := cursorUnwrapJSON(p.Args)
	var args map[string]any
	_ = json.Unmarshal(rawArgs, &args)
	detail := ""
	for _, k := range []string{"relativeWorkspacePath", "target_file", "targetFile", "path", "file_path", "filePath", "effectiveUri",
		"target_directory", "targetDirectory", "query", "pattern", "globPattern", "searchTerm", "url", "command"} {
		if v, _ := args[k].(string); v != "" {
			detail = v
			break
		}
	}
	l := strings.ToLower(p.ToolName)
	if strings.HasPrefix(l, "mcp-") || strings.HasPrefix(l, "mcp__") {
		mcpName := p.ToolName
		if strings.HasPrefix(l, "mcp-") {
			rest := p.ToolName[4:]
			if idx := strings.LastIndex(rest, "-"); idx > 0 {
				mcpName = "mcp__" + rest[:idx] + "__" + rest[idx+1:]
			}
		}
		return &OItem{Kind: "mcp", Status: "started", Command: mcpName, Text: firstOf(detail, mcpName)}
	}
	if cmd, _ := args["command"].(string); cmd != "" {
		it := &OItem{Kind: "command", Status: "started", Text: p.ToolName, Command: cmd}
		if cwd, _ := args["cwd"].(string); cwd != "" {
			it.Cwd = cwd
		}
		return it
	}
	kind := cursorToolKind(p.ToolName)
	if kind == "fileChange" {
		if path := cursorEditPath(rawArgs); path != "" {
			fk := "update"
			if cursorIsDelete(p.ToolName) {
				fk = "delete"
			}
			add, del := cursorDiffCounts(rawArgs)
			return &OItem{Kind: "fileChange", Status: "started", Text: p.ToolName + " " + path, Files: []OFile{{Path: path, Kind: fk, Add: add, Del: del}}}
		}
		kind = "other"
	}
	switch l {
	case "ask_question", "askquestion":
		msg, _ := cursorFormatAskQuestion(args)
		return &OItem{Kind: "other", Status: "started", Command: "AskQuestion", Text: msg}
	case "create_plan", "createplan":
		msg, _ := cursorFormatCreatePlan(args, "")
		return &OItem{Kind: "plan", Status: "started", Command: "CreatePlan", Text: msg}
	case "switch_mode", "switchmode":
		msg, _ := cursorFormatSwitchMode(args)
		return &OItem{Kind: "other", Status: "started", Command: "SwitchMode", Text: msg}
	case "mcp_auth", "mcpauth":
		srv := firstOf(str(args["server"]), str(args["serverName"]), str(args["mcpServerName"]), str(args["url"]))
		return &OItem{Kind: "mcp", Status: "started", Command: "McpAuth", Text: firstOf("Sign in to MCP "+srv, "McpAuth")}
	case "connect_scm", "connectscm":
		prov := firstOf(str(args["provider"]), str(args["repo"]), str(args["url"]))
		return &OItem{Kind: "other", Status: "started", Command: "ConnectSCM", Text: firstOf("Connect SCM "+prov, "ConnectSCM")}
	case "computer_use", "computeruse":
		act := firstOf(str(args["action"]), str(args["app"]), detail)
		return &OItem{Kind: "other", Status: "started", Command: "ComputerUse", Text: firstOf(act, p.ToolName)}
	case "generate_image", "generateimage":
		desc := firstOf(str(args["description"]), str(args["prompt"]), str(args["filename"]), detail)
		return &OItem{Kind: "other", Status: "started", Command: "GenerateImage", Text: firstOf(desc, p.ToolName)}
	case "read_file", "read_file_v2", "read":
		return &OItem{Kind: "other", Status: "started", Command: "Read", Text: firstOf(detail, p.ToolName)}
	case "ripgrep_raw_search", "grep_search", "grep", "codebase_search":
		return &OItem{Kind: "other", Status: "started", Command: "Grep", Text: firstOf(detail, p.ToolName)}
	case "glob_file_search", "file_search", "glob", "list_dir", "list_dir_v2":
		return &OItem{Kind: "other", Status: "started", Command: "Glob", Text: firstOf(detail, p.ToolName)}
	case "web_search", "web_fetch", "fetch_url":
		return &OItem{Kind: "web", Status: "started", Command: p.ToolName, Text: firstOf(detail, p.ToolName)}
	case "task", "task_v2", "subagent":
		return &OItem{Kind: "other", Status: "started", Command: "Task", Text: firstOf(detail, p.ToolName)}
	}
	text := p.ToolName
	if detail != "" {
		text += " " + detail
	}
	return &OItem{Kind: kind, Status: "started", Text: text}
}

// cursorToolKind is the one classifier for CLI chats, desktop chats and agent transcripts.
func cursorToolKind(name string) string {
	l := strings.ToLower(name)
	switch l {
	case "strreplace", "str_replace", "applypatch", "apply_patch":
		return "fileChange"
	}
	if cursorIsDelete(name) || strings.Contains(l, "edit") || strings.Contains(l, "write") {
		return "fileChange"
	}
	return "other"
}

func cursorIsDelete(name string) bool {
	l := strings.ToLower(name)
	return l == "delete" || l == "deletefile" || l == "delete_file"
}

func cursorResultText(r json.RawMessage) string {
	unwrapped := cursorUnwrapJSON(r)
	var obj map[string]any
	if json.Unmarshal(unwrapped, &obj) == nil {
		out := ""
		for _, k := range []string{"output", "stdout", "result", "content"} {
			if s, _ := obj[k].(string); s != "" {
				out = s
				break
			}
		}
		if errOut, _ := obj["stderr"].(string); errOut != "" {
			if out == "" {
				return errOut
			}
			if !strings.Contains(out, errOut) {
				if !strings.HasSuffix(out, "\n") {
					out += "\n"
				}
				return out + errOut
			}
		}
		if out != "" {
			return out
		}
	}
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	return string(r)
}

// parseCursorTime reads "Wednesday, Nov 18, 2026, 11:55 AM (UTC+5:30)" as epoch ms.
func parseCursorTime(s string) int64 {
	s = strings.TrimSpace(s)
	loc := time.Local
	if i := strings.Index(s, "(UTC"); i > 0 {
		off := strings.TrimSuffix(s[i+4:], ")")
		s = strings.TrimSpace(s[:i])
		sign := 1
		if strings.HasPrefix(off, "-") {
			sign = -1
		}
		off = strings.TrimLeft(off, "+-")
		h, m := 0, 0
		_, _ = fmt.Sscanf(off, "%d:%d", &h, &m)
		loc = time.FixedZone("cursor", sign*(h*3600+m*60))
	}
	t, err := time.ParseInLocation("Monday, Jan 2, 2006, 3:04 PM", s, loc)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// cursorChatCursor is a change marker for the client's after= polling (masked to 53 bits for exact JS safe integers).
func cursorChatCursor(items []*OItem, runs []*ORun) int64 {
	h := sha256.New()
	for _, r := range runs {
		fmt.Fprintf(h, "r|%s|%s|%d|%s\n", r.ID, r.Status, r.EndedAt, r.TurnID)
	}
	for _, it := range items {
		fmt.Fprintf(h, "i|%s|%s|%s|%s\n", it.ID, it.Status, it.Text, it.Output)
	}
	b := h.Sum(nil)
	return int64(binary.BigEndian.Uint64(b[:8]) & ((1 << 53) - 1))
}

// cursorDetailMessages turns parsed Cursor items into the user and assistant messages of the session detail view.
func cursorDetailMessages(items []*OItem) []DetailMsg {
	out := []DetailMsg{}
	for _, it := range items {
		switch it.Kind {
		case "user":
			out = append(out, DetailMsg{Ts: it.StartedAt, Role: "user", Text: clipString(it.Text, 6000)})
		case "agent":
			out = append(out, DetailMsg{Ts: it.StartedAt, Role: "assistant", Text: clipString(it.Text, 6000)})
		case "command", "fileChange", "other":
			if n := len(out); n > 0 && out[n-1].Role == "assistant" {
				out[n-1].ToolCount++
			}
		}
	}
	return out
}
