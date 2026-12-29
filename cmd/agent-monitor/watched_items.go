package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Watched items: index turn offsets once, parse only the turns a client asks for, resume as the file grows.

const (
	watchedPageTurns = 40
	watchedPageItems = 1200 // a page also stops at this many items, so one long session does not send thousands at once
	watchedTailMax   = 160  // trim the live tail back to watchedPageTurns*2 past this
	watchedCacheMax  = 64
	watchedIdleTTL   = 5 * time.Minute
	watchedIndexTTL  = 2 * time.Hour // keep tiny turn-offset indexes longer than parsed tails
	codexDupWindowMs = 30_000
	watchedHeadLen   = 4096
)

// watchedLineMax skips a transcript line longer than this; the offset still moves past it.
var watchedLineMax = 8 << 20

// skippedLine is what forEachLine passes for a line over watchedLineMax.
var skippedLine = []byte{}

type wItem struct {
	it  *OItem
	mod int64 // offset of the line that last changed it
	off int64 // offset of the line that created it
	bg  *wBg  // a ! command Claude Code moved to the background
}

type wTurn struct {
	off       int64
	run       *ORun
	runMod    int64
	items     []*wItem
	tok       TokenUsage
	msgTok    map[string]TokenUsage // claude: message id -> usage already counted
	seenTools map[string]bool       // claude: tool_use ids already emitted via call-started or tool_use
	model     string
	lastTs    int64
	queuedTs  int64 // monotonic floor set by mid-turn queued_command messages
	user      *wItem
	cmd       bool // opened by a prompt slash command whose expanded prompt may follow
	bang      bool // opened by a ! command; the agent may answer it
}

type wIndex struct {
	off     int64
	starts  []int64
	lastKey string
	lastTs  int64
	cmd     bool // the last start is a prompt slash command; its expansion is not a new turn
	idle    bool // claude: the last turn ended, so a ! command opens a turn of its own
}

type wParser struct {
	tool    Tool
	thread  string
	from    int64
	off     int64
	ix      *wIndex
	si      int
	turns   []*wTurn
	cur     *wTurn
	pending map[string]*wItem
	bang    *wItem // last ! command whose output may come on a later line
	slash   *wItem // last local slash command, whose output comes on a later line
	review  *wItem // codex /review waiting for its result
	bgs     []*wItem
	bgByID  map[string]*wItem
	errs    map[string]*wItem // error text to its first item; repeats count there
	cwd     string
	model   string
	dup     map[string]int64 // agent/reasoning text key -> ts, for codex's doubled records
	prevTot *TokenUsage
	lastCmp int64
	repl    replLinks
}

type wSession struct {
	mu      sync.Mutex
	ref     watchedRef
	fi      os.FileInfo
	ix      *wIndex
	tail    *wParser
	lastUse time.Time
	head    [sha256.Size]byte // hash of the first headLen bytes, to see a rewrite in place
	headLen int
	mark    [sha256.Size]byte // hash of the bytes just before markOff, the indexed end
	markOff int64
}

var watchedCache = struct {
	mu sync.Mutex
	m  map[string]*wSession
}{m: map[string]*wSession{}}

// WatchedItems is the GET /api/session/{id}/items answer.
type WatchedItems struct {
	ID      string   `json:"id"`
	Agent   Tool     `json:"agent"`
	Items   []*OItem `json:"items"`
	Runs    []*ORun  `json:"runs"`
	Cursor  int64    `json:"cursor"`
	More    bool     `json:"more"`
	Earlier *int64   `json:"earlier,omitempty"`
	Reset   bool     `json:"reset,omitempty"`
	Missing bool     `json:"missing,omitempty"` // the transcript file was deleted
}

func serveWatchedItems(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	after, before := int64(-1), int64(-1)
	for k, dst := range map[string]*int64{"after": &after, "before": &before} {
		if v := q.Get(k); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": k + " must be a byte offset"})
				return
			}
			*dst = n
		}
	}
	ref := resolveWatched(id)
	if !ref.Resolved {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no transcript for session"})
		return
	}
	if ref.Path == "" {
		items, runs := []*OItem{}, []*ORun{}
		var cur int64
		if ref.Tool == ToolCursor && ref.RawID != "" {
			if li, lr := applyCursorLivePrompts(ref.ID, ref.RawID, nil, nil); len(li) > 0 {
				items, runs, cur = li, lr, cursorChatCursor(li, lr)
			}
		}
		res := &WatchedItems{ID: ref.ID, Agent: ref.Tool, Items: items, Runs: runs, Cursor: cur}
		if after >= 0 && after == res.Cursor {
			res.Items, res.Runs = []*OItem{}, []*ORun{}
		} else if after >= 0 {
			res.Reset = true
		}
		writeJSON(w, res)
		return
	}
	if ref.Tool == ToolCursor {
		read := func() ([]*OItem, []*ORun, error) { return cursorItemsFor(ref.ID, ref.Path) }
		liveID := ref.RawID
		if id, ok := strings.CutPrefix(ref.Path, cursorDeskPrefix); ok {
			liveID = id
			read = func() ([]*OItem, []*ORun, error) { return cursorDesktopItems(ref.ID, id) }
		} else if id, ok := strings.CutPrefix(ref.Path, cursorHostPrefix); ok {
			liveID = id
			read = func() ([]*OItem, []*ORun, error) {
				items, runs, err := cursorHostItems(ref.ID, id)
				if err != nil {
					if fb := firstOf(cursorSubTranscript(id), cursorSubagentJSONL(id)); fb != "" {
						if fi, fr, ferr := cursorTranscriptItems(ref.ID, fb); ferr == nil {
							return fi, fr, nil
						}
					}
				}
				return items, runs, err
			}
		} else if isCursorTranscript(ref.Path) {
			if sidFromPath := cursorTranscriptSessionID(ref.Path); sidFromPath != "" {
				liveID = sidFromPath
			}
			read = func() ([]*OItem, []*ORun, error) { return cursorTranscriptItems(ref.ID, ref.Path) }
		}
		items, runs, err := read()
		if errors.Is(err, fs.ErrNotExist) { // a new chat has no file yet
			items, runs, err = nil, nil, nil
		}
		if err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		// Apply uncommitted in-flight prompts only at the presentation boundary, never inside committed readers.
		items, runs = applyCursorLivePrompts(ref.ID, liveID, items, runs)
		res := &WatchedItems{ID: ref.ID, Agent: ToolCursor, Items: items, Runs: runs, Cursor: cursorChatCursor(items, runs)}
		if after >= 0 && after == res.Cursor {
			res.Items, res.Runs = []*OItem{}, []*ORun{}
		} else if after >= 0 {
			res.Reset = true
		}
		if res.Items == nil {
			res.Items = []*OItem{}
		}
		if res.Runs == nil {
			res.Runs = []*ORun{}
		}
		writeJSON(w, res)
		return
	}
	if ref.Tool == ToolOpencode {
		serveOpencodeItems(w, ref, after)
		return
	}
	if ref.Tool == ToolHermes {
		serveHermesItems(w, ref, after)
		return
	}
	if ref.Tool == ToolPi {
		servePiItems(w, ref, after)
		return
	}
	if isExtraTool(ref.Tool) {
		serveExtraAgentItems(w, ref, after)
		return
	}
	if ref.Tool != ToolClaude && ref.Tool != ToolCodex {
		writeJSONStatus(w, http.StatusNotImplemented, map[string]any{"error": "chat items are not read for " + string(ref.Tool) + " yet"})
		return
	}
	res, err := watchedItemsFor(ref, after, before)
	if errors.Is(err, fs.ErrNotExist) { // a new session writes its transcript with the first prompt
		writeJSON(w, &WatchedItems{ID: ref.ID, Agent: ref.Tool, Items: []*OItem{}, Runs: []*ORun{}, Missing: store != nil && sessionTranscriptMissing(store.Get(ref.ID))})
		return
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, res)
}

func servePiItems(w http.ResponseWriter, ref watchedRef, after int64) {
	items, runs, err := piItemsFor(ref.ID, ref.Path)
	if errors.Is(err, fs.ErrNotExist) {
		items, runs, err = nil, nil, nil
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res := &WatchedItems{ID: ref.ID, Agent: ToolPi, Items: items, Runs: runs, Cursor: cursorChatCursor(items, runs)}
	if after >= 0 && after == res.Cursor {
		items, runs = nil, nil
	} else if after >= 0 {
		res.Reset = true
	}
	if items == nil {
		items = []*OItem{}
	}
	if runs == nil {
		runs = []*ORun{}
	}
	res.Items, res.Runs = items, runs
	writeJSON(w, res)
}

func watchedSessionFor(ref watchedRef) *wSession {
	watchedCache.mu.Lock()
	defer watchedCache.mu.Unlock()
	s := watchedCache.m[ref.ID]
	if s == nil || s.ref.Path != ref.Path {
		s = &wSession{ref: ref}
		watchedCache.m[ref.ID] = s
	}
	s.lastUse = time.Now()
	if len(watchedCache.m) > watchedCacheMax {
		var oldK string
		var old time.Time
		for k, v := range watchedCache.m {
			if v != s && (oldK == "" || v.lastUse.Before(old)) {
				oldK, old = k, v.lastUse
			}
		}
		delete(watchedCache.m, oldK)
	}
	return s
}

// evictIdleWatched drops heavy tails after watchedIdleTTL, keeping tiny turn indexes until watchedIndexTTL.
func evictIdleWatched(now time.Time) int {
	n := 0
	var trim []*wSession
	watchedCache.mu.Lock()
	for k, v := range watchedCache.m {
		age := now.Sub(v.lastUse)
		if age > watchedIndexTTL {
			delete(watchedCache.m, k)
			n++
		} else if age > watchedIdleTTL {
			trim = append(trim, v)
		}
	}
	watchedCache.mu.Unlock()
	for _, v := range trim {
		v.mu.Lock()
		if now.Sub(v.lastUse) > watchedIdleTTL && v.tail != nil {
			v.tail = nil
			n++
		}
		v.mu.Unlock()
	}
	subTranscripts.mu.Lock()
	for k, v := range subTranscripts.m {
		if now.Sub(v.lastUse) > watchedIdleTTL {
			delete(subTranscripts.m, k)
			n++
		}
	}
	subTranscripts.mu.Unlock()
	watchedFilesCache.mu.Lock()
	for k, v := range watchedFilesCache.m {
		if now.Sub(v.lastUse) > watchedIndexTTL {
			delete(watchedFilesCache.m, k)
			n++
		}
	}
	watchedFilesCache.mu.Unlock()
	return n
}

// watchedItemsFor answers one request. after<0 and before<0 is the first page.
func watchedItemsFor(ref watchedRef, after, before int64) (*WatchedItems, error) {
	s := watchedSessionFor(ref)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ref.Model != "" {
		s.ref.Model = ref.Model
	}
	f, err := os.Open(ref.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	reset := false
	head := make([]byte, min(st.Size(), watchedHeadLen))
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, int64(len(head))), head); err != nil {
		return nil, err
	}
	rewritten := s.fi != nil && (st.ModTime().Before(s.fi.ModTime()) || len(head) < s.headLen ||
		sha256.Sum256(head[:s.headLen]) != s.head)
	if !rewritten && s.ix != nil && s.markOff > 0 && st.Size() >= s.markOff {
		if h, err := hashBefore(f, s.markOff); err != nil || h != s.mark {
			rewritten = true
		}
	}
	if s.ix == nil || s.fi == nil || !os.SameFile(s.fi, st) || st.Size() < s.ix.off || rewritten {
		reset = s.ix != nil
		s.ix, s.tail = &wIndex{}, nil
	}
	s.fi, s.head, s.headLen = st, sha256.Sum256(head), len(head)
	if err := s.ix.scan(f, ref.Tool, st.Size()); err != nil {
		return nil, err
	}
	if h, err := hashBefore(f, s.ix.off); err == nil {
		s.mark, s.markOff = h, s.ix.off
	}
	out := &WatchedItems{ID: ref.ID, Agent: ref.Tool, Items: []*OItem{}, Runs: []*ORun{}}
	starts := s.ix.starts

	if before >= 0 {
		k := sort.Search(len(starts), func(i int) bool { return starts[i] >= before })
		out.Cursor = before
		if k == 0 {
			return out, nil
		}
		end := s.ix.off // end of the turn that holds before
		if k < len(starts) {
			end = starts[k]
		}
		var p *wParser
		var first int
		var pageFrom int64
		// Grow the window turn by turn until the budget is full, so a short page does not parse 40 turns.
		for w := 2; ; w *= 2 {
			first = max(0, k-min(w, watchedPageTurns))
			p = s.newParser(starts[first])
			if err := p.advance(f, before); err != nil {
				return nil, err
			}
			pageFrom = p.budgetFrom(starts[first], before)
			if first == 0 || pageFrom > starts[first] || w >= watchedPageTurns {
				break
			}
		}
		if err := p.finishPending(f, pageFrom, before, end); err != nil {
			return nil, err
		}
		p.refreshBg()
		p.collect(out, -1, pageFrom, before)
		if first > 0 || pageFrom > starts[first] {
			out.More, out.Earlier = true, &pageFrom
		}
		return out, nil
	}

	if after > s.ix.off || reset {
		reset, after = true, -1
	}
	first := max(0, len(starts)-watchedPageTurns)
	from := int64(0)
	if len(starts) > 0 {
		from = starts[first]
	}
	need := from
	if after >= 0 {
		// Incremental polls only need the turn holding the cursor to stay materialised.
		k := sort.Search(len(starts), func(i int) bool { return starts[i] > after })
		need = 0
		if k > 0 {
			need = starts[k-1]
		}
	}
	if s.tail == nil || s.tail.from > need {
		s.tail = s.newParser(min(from, need))
	}
	if err := s.tail.advance(f, s.ix.off); err != nil {
		return nil, err
	}
	s.tail.refreshBg()
	out.Cursor, out.Reset = s.tail.off, reset
	if after >= 0 {
		s.tail.collect(out, after, -1, -1)
	} else {
		pageFrom := s.tail.budgetFrom(from, -1)
		s.tail.collect(out, -1, pageFrom, -1)
		if first > 0 || pageFrom > from {
			out.More, out.Earlier = true, &pageFrom
		}
	}
	s.tail.trim()
	return out, nil
}

func (s *wSession) newParser(from int64) *wParser {
	p := &wParser{tool: s.ref.Tool, thread: s.ref.ID, from: from, off: from, ix: s.ix, pending: map[string]*wItem{},
		cwd: s.ref.Cwd, model: s.ref.Model, dup: map[string]int64{}, bgByID: map[string]*wItem{}}
	return p
}

// hashBefore hashes up to watchedHeadLen bytes that end at off.
func hashBefore(f *os.File, off int64) ([sha256.Size]byte, error) {
	n := min(off, watchedHeadLen)
	b := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(f, off-n, n), b); err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(b), nil
}

// forEachLine calls fn for every complete line in [from, to) and returns the offset after the last one.
func forEachLine(f *os.File, from, to int64, fn func(off int64, line []byte)) (int64, error) {
	if to <= from {
		return from, nil
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, err
	}
	r := bufio.NewReaderSize(io.LimitReader(f, to-from), int(min(max(to-from, 4096), 1<<20)))
	off := from
	var big []byte
	long := 0 // bytes of a line over watchedLineMax, which is dropped as it is read
	for {
		chunk, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if long > 0 || len(big)+len(chunk) > watchedLineMax {
				long += len(big) + len(chunk)
				big = nil
			} else {
				big = append(big, chunk...)
			}
			continue
		}
		if err != nil {
			return off, nil // a partial last line waits for its newline
		}
		if long > 0 || len(big)+len(chunk) > watchedLineMax {
			fn(off, skippedLine)
			off += int64(long + len(big) + len(chunk))
			long, big = 0, nil
			continue
		}
		line := chunk
		if big != nil {
			line = append(big, chunk...)
			big = nil
		}
		fn(off, line)
		off += int64(len(line))
	}
}

// ── index ──

func (ix *wIndex) scan(f *os.File, tool Tool, size int64) error {
	end, err := forEachLine(f, ix.off, size, func(off int64, line []byte) {
		ix.scanLine(tool, off, line)
	})
	ix.off = end
	return err
}

// scanLine updates the turn index for one line and reports whether off opened a new turn.
func (ix *wIndex) scanLine(tool Tool, off int64, line []byte) bool {
	if len(line) == 0 {
		return false
	}
	var text string
	var ts int64
	if tool == ToolClaude {
		switch claudeRecordKind(line) {
		case claudeKindAsst:
			ix.cmd = false
			if bytes.Contains(line, bEndTurn) {
				ix.idle = true
			}
			return false
		case claudeKindSys:
			if bytes.Contains(line, bTurnDuration) {
				ix.idle = true
			}
			return false
		case claudeKindUser:
			if bytes.Contains(line, bToolResult) {
				if bytes.Contains(line, bInterrupted) && claudeInterruptLine(line) {
					ix.idle = true
				}
				return false
			}
			if bytes.Contains(line, bIsMeta) {
				if _, _, ok := claudeWakeupLine(line); ok {
					ix.cmd = false
					ix.starts = append(ix.starts, off)
					ix.idle = false
					return true
				}
				if _, _, _, ok := claudePeerLine(line); ok {
					ix.cmd = false
					ix.starts = append(ix.starts, off)
					ix.idle = false
					return true
				}
				return false
			}
			if bytes.Contains(line, bInterrupted) && claudeInterruptLine(line) {
				ix.idle = true
			}
			var raw string
			raw, ts = claudeUserLine(line)
			text = claudePromptText(raw)
			c, _, isCmd := claudeSlashLine(line)
			switch {
			case text == "" && (ix.idle || len(ix.starts) == 0) && strings.HasPrefix(strings.TrimSpace(raw), "<bash-input>"):
				text = "!" // a ! command after the turn ended: the agent answers it in a turn of its own
			case isCmd:
				ix.cmd = c.Prompt
				if !c.Prompt && len(ix.starts) > 0 {
					text = "" // a local command is an item of the current turn
				} else {
					text = firstOf(text, c.line())
				}
			case text != "" && ix.cmd:
				ix.cmd, text = false, ""
			}
		default:
			if len(ix.starts) == 0 && claudeQueuedStartsTurn(line) {
				ix.cmd = false
				ix.starts = append(ix.starts, off)
				ix.idle = false
				return true
			}
			return false
		}
	} else {
		text, ts = codexPromptLine(line)
		if text == "" && len(ix.starts) == 0 {
			if cmd, _, ok := codexUserShellLine(line); ok {
				text = "!" + cmd
			}
		}
		if text != "" {
			key := dupKey(text)
			if key == ix.lastKey && abs64(ts-ix.lastTs) < codexDupWindowMs {
				return false
			}
			ix.lastKey, ix.lastTs = key, ts
		}
	}
	if text != "" {
		ix.starts = append(ix.starts, off)
		if text != "!" {
			ix.idle = false
		}
		return true
	}
	return false
}

const (
	claudeKindOther uint8 = iota
	claudeKindUser
	claudeKindAsst
	claudeKindSys
)

// claudeRecordKind classifies a Claude JSONL line by top-level type without decoding JSON.
func claudeRecordKind(line []byte) uint8 {
	if bytes.HasPrefix(line, bPrefixType) {
		rest := line[len(bPrefixType):]
		switch {
		case bytes.HasPrefix(rest, bValUser):
			return claudeKindUser
		case bytes.HasPrefix(rest, bValAsst):
			return claudeKindAsst
		case bytes.HasPrefix(rest, bValSys):
			return claudeKindSys
		default:
			return claudeKindOther
		}
	}
	if len(line) <= 1024 {
		return matchClaudeKind(line)
	}
	if k := matchClaudeKind(line[:512]); k != claudeKindOther {
		return k
	}
	if k := matchClaudeKind(line[len(line)-512:]); k != claudeKindOther {
		return k
	}
	return matchClaudeKind(line[480 : len(line)-480])
}

func matchClaudeKind(b []byte) uint8 {
	switch {
	case bytes.Contains(b, bClaudeUser):
		return claudeKindUser
	case bytes.Contains(b, bClaudeAsst):
		return claudeKindAsst
	case bytes.Contains(b, bClaudeSys):
		return claudeKindSys
	default:
		return claudeKindOther
	}
}

func dupKey(s string) string { return clipString(strings.Join(strings.Fields(s), " "), 200) }

var (
	bClaudeUser    = []byte(`"type":"user"`)
	bClaudeAsst    = []byte(`"type":"assistant"`)
	bClaudeSys     = []byte(`"type":"system"`)
	bPrefixType    = []byte(`{"type":"`)
	bValUser       = []byte(`user"`)
	bValAsst       = []byte(`assistant"`)
	bValSys        = []byte(`system"`)
	bWakeupSource  = []byte(`"wakeupSource"`)
	bToolResult    = []byte(`"type":"tool_result"`)
	bIsMeta        = []byte(`"isMeta":true`)
	bIsSidechain   = []byte(`"isSidechain":true`)
	bIsCompactSum  = []byte(`"isCompactSummary":true`)
	bCodexUserMsg  = []byte(`"user_message"`)
	bCodexUserItem = []byte(`"UserMessage"`)
	bCodexUserRole = []byte(`"role":"user"`)
	bCodexReview   = []byte(`"entered_review_mode"`)
	bEndTurn       = []byte(`"stop_reason":"end_turn"`)
	bTurnDuration  = []byte(`"subtype":"turn_duration"`)
	bInterrupted   = []byte(`[Request interrupted`)
)

// claudeWakeupLine returns the display prompt and timestamp for a scheduled-task or wakeup user line.
func claudeWakeupLine(line []byte) (string, int64, bool) {
	if !bytes.Contains(line, bWakeupSource) || !bytes.Contains(line, bClaudeUser) || !bytes.Contains(line, bIsMeta) || bytes.Contains(line, bIsSidechain) {
		return "", 0, false
	}
	var j struct {
		Type         string `json:"type"`
		Timestamp    string `json:"timestamp"`
		IsMeta       bool   `json:"isMeta"`
		WakeupSource string `json:"wakeupSource"`
		IsSidechain  bool   `json:"isSidechain"`
		Message      *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &j) != nil || j.Type != "user" || !j.IsMeta || j.IsSidechain || j.WakeupSource == "" || j.Message == nil {
		return "", 0, false
	}
	text, _ := claudeUserText(j.Message.Content)
	return wakeupLabel(j.WakeupSource, text), parseTimestamp(j.Timestamp), true
}

type wOrigin struct {
	Kind string `json:"kind"`
	From string `json:"from"`
	Name string `json:"name"`
	Body string `json:"body"`
}

var claudePeerHeaders = []string{
	"Another Claude session sent a message:\n",
	"Another Claude session sent a message while you were working:\n",
	"A peer session sent a message while you were working:\n",
}

var claudePeerFooters = []string{
	"\n\nThis came from another Claude session",
	"\n\nThat \"other Claude session\" is an agent working inside this same session",
}

var (
	bPeerLiteral  = []byte(`"peer"`)
	bUserLiteral  = []byte(`"user"`)
	bIsMetaKey    = []byte(`"isMeta"`)
	bQueuedCmdTag = []byte(`"queued_command"`)
)

// findXMLTagClose returns the index of '>' closing an opening tag, ignoring '>' inside quoted attributes.
func findXMLTagClose(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
		} else if c == '>' {
			return i
		}
	}
	return -1
}

// unwrapClaudePeerText extracts clean message text from peer metadata or a recognized wrapper envelope.
func unwrapClaudePeerText(raw string, origin *wOrigin) string {
	if origin != nil {
		if body := strings.TrimSpace(strings.ReplaceAll(origin.Body, "\r\n", "\n")); body != "" {
			return body
		}
	}
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.TrimLeft(s, " \t\n")
	hasHeader := false
	for _, h := range claudePeerHeaders {
		if cut, ok := strings.CutPrefix(s, h); ok {
			s = cut
			hasHeader = true
			break
		}
	}
	if hasHeader {
		for _, marker := range claudePeerFooters {
			if idx := strings.LastIndex(s, marker); idx >= 0 {
				s = s[:idx]
			}
		}
	}
	s = strings.TrimSpace(s)
	if hasHeader && (strings.HasPrefix(s, "This came from another Claude session") ||
		strings.HasPrefix(s, "That \"other Claude session\" is an agent working inside this same session")) {
		return ""
	}
	if hasHeader {
		for _, tag := range []string{"cross-session-message", "agent-message"} {
			open := "<" + tag
			closeTag := "</" + tag + ">"
			if strings.HasPrefix(s, open) && strings.HasSuffix(s, closeTag) && len(s) > len(open)+len(closeTag) {
				next := s[len(open)]
				if next == '>' || next == ' ' || next == '\t' || next == '\n' {
					if gt := findXMLTagClose(s); gt >= 0 && gt < len(s)-len(closeTag) {
						s = strings.TrimSpace(s[gt+1 : len(s)-len(closeTag)])
						break
					}
				}
			}
		}
	}
	return strings.TrimSpace(s)
}

// claudePeerLine extracts unwrapped text, sender, and timestamp from an isMeta peer user line.
func claudePeerLine(line []byte) (text, from string, ts int64, ok bool) {
	if !bytes.Contains(line, bPeerLiteral) || !bytes.Contains(line, bIsMetaKey) || !bytes.Contains(line, bUserLiteral) {
		return "", "", 0, false
	}
	if bytes.Contains(line, bIsSidechain) || bytes.Contains(line, bToolResult) {
		return "", "", 0, false
	}
	var j struct {
		Type        string   `json:"type"`
		Timestamp   string   `json:"timestamp"`
		IsMeta      bool     `json:"isMeta"`
		IsSidechain bool     `json:"isSidechain"`
		TurnOrigin  string   `json:"turnOrigin"`
		Origin      *wOrigin `json:"origin"`
		Message     *struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &j) != nil || j.Type != "user" || !j.IsMeta || j.IsSidechain || j.Message == nil {
		return "", "", 0, false
	}
	if j.Message.Role != "" && j.Message.Role != "user" {
		return "", "", 0, false
	}
	if (j.Origin == nil || j.Origin.Kind != "peer") && j.TurnOrigin != "peer" {
		return "", "", 0, false
	}
	raw, isResult := claudeUserText(j.Message.Content)
	if isResult {
		return "", "", 0, false
	}
	text = unwrapClaudePeerText(raw, j.Origin)
	if text == "" {
		return "", "", 0, false
	}
	if j.Origin != nil {
		from = firstOf(strings.TrimSpace(j.Origin.Name), strings.TrimSpace(j.Origin.From))
	}
	return text, from, parseTimestamp(j.Timestamp), true
}

// claudeQueuedStartsTurn reports whether a queued_command attachment opens a turn when no turn exists yet.
func claudeQueuedStartsTurn(line []byte) bool {
	if !bytes.Contains(line, bQueuedCmdTag) {
		return false
	}
	var j struct {
		Type       string `json:"type"`
		Attachment *struct {
			Type        string          `json:"type"`
			Prompt      json.RawMessage `json:"prompt"`
			CommandMode string          `json:"commandMode"`
			Origin      *wOrigin        `json:"origin"`
		} `json:"attachment"`
	}
	if json.Unmarshal(line, &j) != nil || j.Type != "attachment" || j.Attachment == nil || j.Attachment.Type != "queued_command" {
		return false
	}
	a := j.Attachment
	if (a.CommandMode != "" && a.CommandMode != "prompt") || (a.Origin != nil && a.Origin.Kind != "human" && a.Origin.Kind != "peer") {
		return false
	}
	text, isResult := claudeUserText(a.Prompt)
	if isResult {
		return false
	}
	if a.Origin != nil && a.Origin.Kind == "peer" {
		text = unwrapClaudePeerText(text, a.Origin)
	} else {
		text = strings.TrimSpace(text)
	}
	return text != "" && !(a.Origin == nil && strings.HasPrefix(text, "<"))
}

// claudeInterruptLine reports a user line with a text part that starts "[Request interrupted", as the parser reads it.
func claudeInterruptLine(line []byte) bool {
	if !bytes.Contains(line, bClaudeUser) {
		return false
	}
	var j wClaudeLine
	if json.Unmarshal(line, &j) != nil || j.Type != "user" || j.Message == nil || j.IsMeta || j.IsSidechain || j.IsCompactSummary {
		return false
	}
	var parts []wClaudePart
	if c := j.Message.Content; len(c) > 0 && c[0] == '"' {
		var s string
		_ = json.Unmarshal(c, &s)
		parts = []wClaudePart{{Type: "text", Text: s}}
	} else {
		_ = json.Unmarshal(c, &parts)
	}
	for _, pt := range parts {
		if pt.Type == "text" && strings.HasPrefix(strings.TrimSpace(pt.Text), "[Request interrupted") {
			return true
		}
	}
	return false
}

// claudePromptLine returns the prompt a line opens a turn with, or "". Escaped
// quotes inside strings never match the structural byte patterns.
func claudePromptLine(line []byte) (string, int64) {
	if raw, ts := claudeUserLine(line); raw != "" {
		return claudePromptText(raw), ts
	}
	if text, _, ts, ok := claudePeerLine(line); ok {
		return strings.TrimSpace(text), ts
	}
	return "", 0
}

// claudeUserLine returns the text a person typed on a user line, before prompt filtering.
func claudeUserLine(line []byte) (string, int64) {
	if !bytes.Contains(line, bClaudeUser) || bytes.Contains(line, bToolResult) || bytes.Contains(line, bIsMeta) ||
		bytes.Contains(line, bIsSidechain) || bytes.Contains(line, bIsCompactSum) {
		return "", 0
	}
	var j struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Message   struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &j) != nil || j.Type != "user" || j.Message.Role != "user" {
		return "", 0
	}
	text, isResult := claudeUserText(j.Message.Content)
	if isResult {
		return "", 0
	}
	return text, parseTimestamp(j.Timestamp)
}

// claudeUserText joins the text blocks of a user message.
func claudeUserText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", false
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, false
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var texts, real []string
	for _, p := range parts {
		switch p.Type {
		case "tool_result":
			return "", true
		case "text":
			texts = append(texts, p.Text)
			if !isReminderBlock(p.Text) {
				real = append(real, p.Text)
			}
		}
	}
	// Claude desktop puts a <system-reminder> part before the user's own text; keep the user's text.
	if len(real) > 0 {
		return strings.Join(real, "\n\n"), false
	}
	return strings.Join(texts, "\n\n"), false
}

func isReminderBlock(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasPrefix(t, "<system-reminder>") && strings.HasSuffix(t, "</system-reminder>")
}

type wCodexPayload struct {
	codexPayloadRec
	Model            string          `json:"model"`
	Info             json.RawMessage `json:"info"`
	Summary          json.RawMessage `json:"summary"`
	Text             string          `json:"text"`
	Reason           string          `json:"reason"`
	CompletedAtMs    int64           `json:"completed_at_ms"`
	Query            string          `json:"query"`
	Item             *wCodexItem     `json:"item"`
	LastAgentMessage string          `json:"last_agent_message"`
	UserFacingHint   string          `json:"user_facing_hint"`
	ReviewOutput     *struct {
		Findings    []json.RawMessage `json:"findings"`
		Correctness string            `json:"overall_correctness"`
		Explanation string            `json:"overall_explanation"`
	} `json:"review_output"`
	Goal *struct {
		Objective string `json:"objective"`
		Status    string `json:"status"`
		CreatedAt int64  `json:"createdAt"`
		UpdatedAt int64  `json:"updatedAt"`
	} `json:"goal"`
}

type wCodexItem struct {
	codexItemRec
	Status      string          `json:"status"`
	SummaryText []string        `json:"summary_text"`
	Kind        string          `json:"kind"`
	Query       string          `json:"query"`
	Action      json.RawMessage `json:"action"`
	AgentPath   string          `json:"agent_path"`
	Path        string          `json:"path"`
	Stderr      string          `json:"stderr"`
	Text        string          `json:"text"`
}

func codexPromptLine(line []byte) (string, int64) {
	if !bytes.Contains(line, bCodexUserMsg) && !bytes.Contains(line, bCodexUserItem) && !bytes.Contains(line, bCodexUserRole) && !bytes.Contains(line, bCodexReview) {
		return "", 0
	}
	var rec codexLineRec
	if json.Unmarshal(line, &rec) != nil || len(rec.Payload) == 0 || rec.Payload[0] != '{' {
		return "", 0
	}
	var p wCodexPayload
	if json.Unmarshal(rec.Payload, &p) != nil {
		return "", 0
	}
	return codexPromptOf(rec.Type, &p), parseTimestamp(rec.Timestamp)
}

func codexPromptOf(top string, p *wCodexPayload) string {
	var t string
	switch {
	case top == "event_msg" && p.Type == "user_message":
		t = p.Message
	case top == "event_msg" && p.Type == "item_completed" && p.Item != nil && p.Item.Type == "UserMessage":
		t = codexFlattenContent(rawToAny(p.Item.Content))
	case top == "response_item" && p.Type == "message" && p.Role == "user":
		t = codexFlattenContent(rawToAny(p.Content))
	case top == "event_msg" && p.Type == "entered_review_mode":
		return strings.TrimSpace("/review " + p.UserFacingHint)
	default:
		return ""
	}
	t = strings.TrimSpace(t)
	if codexLooksLikeSystemPrompt(t) || strings.HasPrefix(t, "<turn_aborted>") || strings.HasPrefix(t, "<subagent_notification>") {
		return ""
	}
	return t
}
