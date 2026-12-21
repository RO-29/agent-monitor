package main

import (
	"strings"
	"sync"
	"time"
)

const (
	// Decay only applies to sessions we've seen live. Old transcripts are
	// classified by age once at seed time and never re-decay.
	idleAfter      = 5 * time.Minute
	completedAfter = 60 * time.Minute
	maxRecent      = 80
)

type Listener func(ServerEvent)

type Store struct {
	mu             sync.Mutex
	sessions       map[string]*Session
	lastThreadsAct map[string]int64
	listeners      map[int]Listener
	nextID         int
	seq            uint64
	linkageSeq     uint64
	threadsSeq     uint64

	titlePath   string
	titles      map[string]string // titles the user set; see session_titles.go
	agentTitles map[string]string // the agent's own title of a renamed session
}

func NewStore() *Store {
	return &Store{
		sessions:       map[string]*Session{},
		lastThreadsAct: map[string]int64{},
		listeners:      map[int]Listener{},
		agentTitles:    map[string]string{},
	}
}

func sid(tool Tool, sessionID string) string {
	return string(tool) + ":" + sessionID
}

func (s *Store) Subscribe(l Listener) func() {
	o := &orderedListener{l: l, last: map[string]uint64{}}
	o.mu.Lock() // events that arrive before the snapshot wait in o.held
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	s.listeners[id] = o.deliver
	snap := make([]*Session, 0, len(s.sessions))
	for _, v := range s.sessions {
		snap = append(snap, v)
	}
	o.floor = s.seq
	s.mu.Unlock()
	o.l(eventWithPhase(ServerEvent{Kind: "snapshot", Sessions: slimSessions(snap)}))
	held := o.held
	o.held, o.ready = nil, true
	for _, e := range held {
		o.sendLocked(e)
	}
	o.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// orderedListener sends each session's events in store order; dispatch runs outside the store lock and can race.
type orderedListener struct {
	mu    sync.Mutex
	l     Listener
	ready bool
	floor uint64 // the snapshot already holds every event up to here
	held  []ServerEvent
	last  map[string]uint64
}

func (o *orderedListener) deliver(e ServerEvent) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.ready {
		o.held = append(o.held, e)
		return
	}
	o.sendLocked(e)
}

func (o *orderedListener) sendLocked(e ServerEvent) {
	if e.Seq != 0 {
		if e.Seq <= o.floor {
			return
		}
		k := e.ID
		if e.Session != nil {
			k = e.Session.ID
		}
		if k != "" {
			if e.Seq <= o.last[k] {
				return
			}
			o.last[k] = e.Seq
		}
	}
	o.l(e)
}

// slimSessions drops the recent events of sessions that ended or went quiet (most of a multi-MB list);
// live sessions keep them. The originals are not changed.
func slimSessions(in []*Session) []*Session {
	cut := time.Now().Add(-6 * time.Hour).UnixMilli()
	out := make([]*Session, len(in))
	for i, v := range in {
		if v.State == StateCompleted || v.State == StateAbandoned || v.LastActivityAt < cut {
			cp := *v
			cp.RecentEvents = []RecentEvent{}
			v = &cp
		}
		out[i] = v
	}
	return out
}

// Seq counts store changes; it moves on every broadcast.
func (s *Store) Seq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seq
}

// LinkageSeq counts membership and thread-linkage field changes.
func (s *Store) LinkageSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linkageSeq
}

// ThreadsSeq counts changes visible to /api/v3/threads, ignoring no-op heartbeat upserts.
func (s *Store) ThreadsSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.threadsSeq
}

func linkageChanged(prev, next *Session) bool {
	return prev == nil ||
		prev.Tool != next.Tool ||
		prev.Cwd != next.Cwd ||
		prev.FirstMessage != next.FirstMessage ||
		prev.Title != next.Title ||
		prev.TranscriptPath != next.TranscriptPath ||
		prev.StartedAt != next.StartedAt
}

func runningEventText(s *Session) string {
	if n := len(s.RecentEvents); n > 0 {
		return s.RecentEvents[n-1].Text
	}
	return s.LastMessage
}

func threadsChanged(prev, next *Session, lastAct int64) bool {
	if prev == nil || linkageChanged(prev, next) {
		return true
	}
	if prev.State != next.State ||
		prev.Pid != next.Pid ||
		prev.LastMessage != next.LastMessage ||
		prev.PermissionMessage != next.PermissionMessage ||
		prev.Model != next.Model ||
		prev.MessageCount != next.MessageCount ||
		prev.Tokens != next.Tokens ||
		prev.Profile != next.Profile ||
		prev.Account != next.Account {
		return true
	}
	if prev.State == StateRunning && runningEventText(prev) != runningEventText(next) && liveActivity(prev) != liveActivity(next) {
		return true
	}
	if next.LastActivityAt == lastAct {
		return false
	}
	// Bump on cumulative 60s drift, local midnight crossing, or waking past Done SettledAt.
	if lastAct == 0 || abs64(next.LastActivityAt-lastAct) >= 60_000 {
		return true
	}
	if startOfDay(time.UnixMilli(lastAct)) != startOfDay(time.UnixMilli(next.LastActivityAt)) {
		return true
	}
	if m := markOf(next.ID); m.SettledAt > 0 && (lastAct <= m.SettledAt) != (next.LastActivityAt <= m.SettledAt) {
		return true
	}
	return false
}

func (s *Store) Get(id string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.sessions[id]; ok {
		// Return a shallow copy so the caller can't mutate live state.
		cp := *v
		return &cp
	}
	return nil
}

func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *Store) All() []*Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Session, 0, len(s.sessions))
	for _, v := range s.sessions {
		cp := *v // a copy: published sessions are never changed in place
		out = append(out, &cp)
	}
	return out
}

// LoadHistorical merges persisted sessions into the store, skipping any id that
// is already present so a live scan/hook always wins over stale disk state.
// Returns how many were newly added. Used once at startup from SQLite.
func (s *Store) LoadHistorical(sessions []*Session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	added := 0
	for _, sess := range sessions {
		if sess == nil || sess.ID == "" {
			continue
		}
		if _, exists := s.sessions[sess.ID]; exists {
			continue
		}
		cp := *sess
		if t := s.titles[sess.ID]; t != "" {
			cp.Title = t
		}
		s.sessions[sess.ID] = &cp
		if s.lastThreadsAct == nil {
			s.lastThreadsAct = map[string]int64{}
		}
		s.lastThreadsAct[sess.ID] = cp.LastActivityAt
		added++
	}
	if added > 0 {
		s.linkageSeq++
		s.threadsSeq++
	}
	return added
}

func (s *Store) broadcastLocked(e ServerEvent) {
	// External callers (SetTitle) update session fields outside Upsert.
	s.linkageSeq++
	s.threadsSeq++
	if e.Session != nil {
		if s.lastThreadsAct == nil {
			s.lastThreadsAct = map[string]int64{}
		}
		s.lastThreadsAct[e.Session.ID] = e.Session.LastActivityAt
	}
	s.emitLocked(e)
}

func (s *Store) emitLocked(e ServerEvent) {
	s.seq++
	e.Seq = s.seq
	if len(s.listeners) == 0 {
		return
	}
	ls := make([]Listener, 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	// Release lock during dispatch and compute phase once for all subscribers.
	s.mu.Unlock()
	e = eventWithPhase(e)
	for _, l := range ls {
		func() {
			defer func() { _ = recover() }()
			l(e)
		}()
	}
	s.mu.Lock()
}

type UpsertInput struct {
	Tool                       Tool
	SessionID                  string
	Cwd                        string
	HasCwd                     bool
	Pid                        int
	HasPid                     bool
	State                      State
	HasState                   bool
	PreserveAwaitingPermission bool
	PreserveCompleted          bool
	Message                    string
	HasMessage                 bool
	PermissionMessage          string
	HasPerm                    bool
	EventKind                  string
	EventText                  string
	Title                      string
	HasTitle                   bool
	FirstMessage               string
	HasFirst                   bool
	Model                      string
	HasModel                   bool
	Branch                     string
	HasBranch                  bool
	Mode                       string
	HasMode                    bool
	Entrypoint                 string
	HasEntrypoint              bool
	StartedAtOverride          int64 // 0 = use existing or now
	LastActivityAtOverride     int64 // 0 = use existing or now (anchored to a file mtime when seeding from disk)
	IncrementMsg               bool
	MessageCountSet            int // absolute count to set (overrides existing)
	HasMessageCount            bool
	TranscriptPath             string
	HasTranscript              bool
	Tokens                     *TokenUsage // if set, replaces session tokens
	ToolUsageDelta             map[string]int
	SubagentDelta              int
	FilesTouchedSet            int // absolute count to set
	HasFiles                   bool
	BgTasksSet                 int
	HasBgTasks                 bool
	CLIQueued                  int
	HasCLIQueued               bool
}

func (s *Store) Upsert(in UpsertInput) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := sid(in.Tool, in.SessionID)
	now := time.Now().UnixMilli()
	prev := s.sessions[id]

	var events []RecentEvent
	if prev != nil {
		events = prev.RecentEvents
	}
	if in.EventKind != "" {
		txt, clipped := in.EventText, false
		if len(txt) > 400 {
			txt, clipped = txt[:400], true
		}
		// Ticks repeat one text: share the string with an earlier event, or copy a clip so it does not pin its source.
		shared := false
		for i := len(events) - 1; i >= max(0, len(events)-8); i-- {
			if events[i].Text == txt {
				txt, shared = events[i].Text, true
				break
			}
		}
		if clipped && !shared {
			txt = strings.Clone(txt)
		}
		// Copy before append so published sessions never share a mutated backing array.
		start := 0
		if len(events) >= maxRecent {
			start = len(events) - maxRecent + 1
		}
		nextEvents := make([]RecentEvent, len(events)-start, len(events)-start+1)
		copy(nextEvents, events[start:])
		events = append(nextEvents, RecentEvent{Ts: now, Kind: in.EventKind, Text: txt})
	}

	next := &Session{ID: id, Tool: in.Tool, SessionID: in.SessionID, RecentEvents: events}

	switch {
	case in.HasCwd:
		next.Cwd = in.Cwd
	case prev != nil:
		next.Cwd = prev.Cwd
	}
	switch {
	case in.HasPid:
		next.Pid = in.Pid
	case prev != nil:
		next.Pid = prev.Pid
	}
	hasState := in.HasState
	if hasState && prev != nil {
		if in.PreserveAwaitingPermission && prev.State == StateAwaitingPermission && in.State != StateAwaitingPermission {
			hasState = false
		}
		if in.PreserveCompleted && (prev.State == StateCompleted || prev.State == StateAbandoned) && in.State != prev.State {
			hasState = false
		}
	}
	switch {
	case hasState:
		next.State = in.State
	case prev != nil:
		next.State = prev.State
	default:
		next.State = StateRunning
	}
	switch {
	case in.StartedAtOverride > 0:
		next.StartedAt = in.StartedAtOverride
	case prev != nil:
		next.StartedAt = prev.StartedAt
	default:
		next.StartedAt = now
	}
	switch {
	case in.LastActivityAtOverride > 0:
		next.LastActivityAt = in.LastActivityAtOverride
	case hasState && (in.State == StateCompleted || in.State == StateAbandoned):
		if prev != nil {
			next.LastActivityAt = prev.LastActivityAt
		} else {
			next.LastActivityAt = now
		}
	default:
		next.LastActivityAt = now
	}
	switch {
	case in.HasMessage:
		next.LastMessage = in.Message
	case prev != nil:
		next.LastMessage = prev.LastMessage
	}
	// Permission message lifecycle:
	//   - entering awaiting-permission: take provided perm/message, fall back to prev
	//   - any other state transition: clear it
	//   - no state change: keep prev
	if hasState && in.State == StateAwaitingPermission {
		switch {
		case in.HasPerm:
			next.PermissionMessage = in.PermissionMessage
		case in.HasMessage:
			next.PermissionMessage = in.Message
		case prev != nil:
			next.PermissionMessage = prev.PermissionMessage
		}
	} else if hasState {
		next.PermissionMessage = ""
	} else if prev != nil {
		next.PermissionMessage = prev.PermissionMessage
	}

	switch {
	case in.HasTitle:
		next.Title = stripHeadingMark(in.Title)
	case prev != nil:
		next.Title = prev.Title
	}
	if t := s.titles[id]; t != "" {
		if in.HasTitle {
			s.agentTitles[id] = in.Title
		}
		next.Title = t
	}
	switch {
	case in.HasFirst:
		next.FirstMessage = in.FirstMessage
	case prev != nil:
		next.FirstMessage = prev.FirstMessage
	}
	switch {
	case in.HasModel:
		next.Model = in.Model
	case prev != nil:
		next.Model = prev.Model
	}
	switch {
	case in.HasBranch:
		next.Branch = in.Branch
	case prev != nil:
		next.Branch = prev.Branch
	}
	switch {
	case in.HasMode:
		next.Mode = in.Mode
	case prev != nil:
		next.Mode = prev.Mode
	}
	if prev != nil {
		next.Entrypoint, next.Places, next.Origin = prev.Entrypoint, prev.Places, prev.Origin
	}
	if in.HasEntrypoint && in.Entrypoint != "" {
		next.Entrypoint = in.Entrypoint
		if n := len(next.Places); n == 0 || next.Places[n-1] != in.Entrypoint {
			p := append(append([]string(nil), next.Places...), in.Entrypoint)
			next.Places = p[max(0, len(p)-8):]
		}
	}
	if prev != nil {
		next.MessageCount = prev.MessageCount
		next.Tokens = prev.Tokens
		next.ToolUsage = prev.ToolUsage
		next.SubagentCount = prev.SubagentCount
		next.FilesTouched = prev.FilesTouched
		next.BgTasksCount = prev.BgTasksCount
		next.TranscriptPath = prev.TranscriptPath
		next.CLIQueued = prev.CLIQueued
	}
	if in.IncrementMsg {
		next.MessageCount++
	}
	if in.HasMessageCount {
		next.MessageCount = in.MessageCountSet
	}
	if in.HasTranscript {
		// Keep cursordb:/cursorhost: when a hook reports .jsonl; allow cursorhost: to upgrade cursordb:.
		keep := false
		if in.Tool == ToolCursor && prev != nil {
			if isCursorDesktopPath(prev.TranscriptPath) && isCursorTranscript(in.TranscriptPath) {
				keep = true
			} else if strings.HasPrefix(prev.TranscriptPath, cursorHostPrefix) && strings.HasPrefix(in.TranscriptPath, cursorDeskPrefix) {
				keep = true
			}
		}
		if !keep {
			next.TranscriptPath = in.TranscriptPath
		}
	}
	if prev != nil && prev.TranscriptPath == next.TranscriptPath {
		next.Profile, next.Account = prev.Profile, prev.Account
	} else if next.Tool == ToolClaude && next.TranscriptPath != "" {
		next.Profile, next.Account = claudeSessionProfile(next.TranscriptPath)
	}
	if in.Tokens != nil {
		next.Tokens = *in.Tokens
	}
	if len(in.ToolUsageDelta) > 0 {
		tu := make(map[string]int, len(next.ToolUsage)+len(in.ToolUsageDelta)) // copy: published sessions share the old map
		for k, v := range next.ToolUsage {
			tu[k] = v
		}
		next.ToolUsage = tu
		for k, v := range in.ToolUsageDelta {
			next.ToolUsage[k] += v
		}
	}
	if in.SubagentDelta > 0 {
		next.SubagentCount += in.SubagentDelta
	}
	if in.HasFiles {
		next.FilesTouched = in.FilesTouchedSet
	}
	if in.HasBgTasks {
		next.BgTasksCount = in.BgTasksSet
	}
	if in.HasCLIQueued {
		next.CLIQueued = in.CLIQueued
	}

	if linkageChanged(prev, next) {
		s.linkageSeq++
	}
	if s.lastThreadsAct == nil {
		s.lastThreadsAct = map[string]int64{}
	}
	lastAct := s.lastThreadsAct[id]
	if prev != nil && lastAct == 0 && prev.LastActivityAt != 0 {
		lastAct = prev.LastActivityAt
		s.lastThreadsAct[id] = lastAct
	}
	if threadsChanged(prev, next, lastAct) {
		s.threadsSeq++
		s.lastThreadsAct[id] = next.LastActivityAt
	}
	s.sessions[id] = next
	s.emitLocked(ServerEvent{Kind: "upsert", Session: next})
	wakeThreadPush()
	return next
}

// Touch re-sends a session unchanged; an id that starts with "path:" names a transcript.
func (s *Store) Touch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path, ok := strings.CutPrefix(id, "path:"); ok {
		var best *Session
		for _, v := range s.sessions {
			if v.TranscriptPath == path && (best == nil || v.LastActivityAt > best.LastActivityAt) {
				best = v
			}
		}
		if best != nil {
			s.threadsSeq++
			if s.lastThreadsAct == nil {
				s.lastThreadsAct = map[string]int64{}
			}
			s.lastThreadsAct[best.ID] = best.LastActivityAt
			s.emitLocked(ServerEvent{Kind: "upsert", Session: best})
		}
		return
	}
	if v, ok := s.sessions[id]; ok {
		s.threadsSeq++
		if s.lastThreadsAct == nil {
			s.lastThreadsAct = map[string]int64{}
		}
		s.lastThreadsAct[id] = v.LastActivityAt
		s.emitLocked(ServerEvent{Kind: "upsert", Session: v})
	}
}

func (s *Store) Remove(tool Tool, sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := sid(tool, sessionID)
	if _, ok := s.sessions[id]; !ok {
		return
	}
	delete(s.sessions, id)
	delete(s.lastThreadsAct, id)
	s.linkageSeq++
	s.threadsSeq++
	s.emitLocked(ServerEvent{Kind: "remove", ID: id})
}

func (s *Store) SetState(tool Tool, sessionID string, state State, msg string) {
	kind := "state:" + string(state)
	s.mu.Lock()
	prev, ok := s.sessions[sid(tool, sessionID)]
	same := ok && prev.State == state && len(prev.RecentEvents) > 0 && prev.RecentEvents[len(prev.RecentEvents)-1].Kind == kind
	s.mu.Unlock()
	if !ok {
		return
	}
	if same && msg == "" {
		return
	}
	in := UpsertInput{
		Tool: tool, SessionID: sessionID,
		State: state, HasState: true,
		EventKind: kind, EventText: msg,
	}
	if msg != "" {
		in.Message = msg
		in.HasMessage = true
	}
	s.Upsert(in)
}

// CompareAndSetState updates a session state only if state and LastActivityAt still match the snapshot.
func (s *Store) CompareAndSetState(id string, wantState State, wantLastActivity int64, newState State, clearPid bool) bool {
	s.mu.Lock()
	v, ok := s.sessions[id]
	if !ok || v.State != wantState || v.LastActivityAt != wantLastActivity {
		s.mu.Unlock()
		return false
	}
	cp := *v
	cp.State = newState
	if clearPid {
		cp.Pid = 0
	}
	if wantState == StateAwaitingPermission {
		cp.PermissionMessage = ""
	}
	s.sessions[id] = &cp
	if s.lastThreadsAct == nil {
		s.lastThreadsAct = map[string]int64{}
	}
	s.lastThreadsAct[id] = cp.LastActivityAt
	s.seq++
	s.threadsSeq++
	ev := ServerEvent{Kind: "upsert", Session: &cp, Seq: s.seq}
	ls := make([]Listener, 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	s.mu.Unlock()
	for _, l := range ls {
		func() {
			defer func() { _ = recover() }()
			l(eventWithPhase(ev))
		}()
	}
	return true
}

// StartDecayLoop transitions running -> idle -> completed for sessions we've
// observed live. Awaiting/completed/abandoned are sticky terminal states.
// Sessions seeded from old transcripts are classified once at seed time
// (their state never decays further — being old isn't the same as being stuck).
func (s *Store) StartDecayLoop() {
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for range t.C {
			s.tick()
		}
	}()
}

func activePermissionBlockers() map[string]bool {
	out := map[string]bool{}
	for id, n := range pendingApprovalsBySession() {
		if n > 0 {
			out[id] = true
		}
	}
	for _, c := range cursorWaitingCached() {
		if !cursorIsDismissed(c.ID, cursorWaitFP(c)) {
			out[sid(ToolCursor, c.ID)] = true
			if c.SubagentID != "" {
				out[sid(ToolCursor, c.SubagentID)] = true
			}
		}
	}
	return out
}

func (s *Store) tick() {
	s.mu.Lock()
	now := time.Now().UnixMilli()
	needBlockers := false
	needWakelocks := false
	needClaudeLive := false
	for _, v := range s.sessions {
		dt := time.Duration(now-v.LastActivityAt) * time.Millisecond
		if v.State == StateAwaitingPermission && dt > completedAfter {
			needBlockers = true
		}
		if v.Tool == ToolCursor && (v.State == StateRunning || v.State == StateIdle) && dt > idleAfter {
			needWakelocks = true
		}
		if v.Tool == ToolClaude && (v.State == StateRunning || v.State == StateIdle) && dt > idleAfter {
			needClaudeLive = true
		}
	}
	s.mu.Unlock()

	var blockers map[string]bool
	if needBlockers {
		blockers = activePermissionBlockers()
	}
	var wakelocks map[string]int64
	var printChats map[string]bool
	if needWakelocks {
		wakelocks = cursorActiveWakelocks()
		printChats = cursorAgentPrintSnapshot()
	}
	if needClaudeLive {
		ensureClaudeLiveCacheFresh()
	}

	s.mu.Lock()
	now = time.Now().UnixMilli()
	var events []ServerEvent
	for k, v := range s.sessions {
		dt := time.Duration(now-v.LastActivityAt) * time.Millisecond
		var next State
		switch {
		case v.State == StateRunning && dt > idleAfter && !(toolCallOpen(v) && dt <= completedAfter):
			if v.Tool == ToolCursor && (wakelocks[v.SessionID] > 0 || printChats[v.SessionID]) {
				continue
			}
			if v.Tool == ToolClaude && claudeLiveBusy(v.SessionID) {
				continue
			}
			next = StateIdle
		case v.State == StateIdle && dt > completedAfter:
			if v.Tool == ToolCursor && (wakelocks[v.SessionID] > 0 || printChats[v.SessionID]) {
				continue
			}
			if v.Tool == ToolClaude && claudeLiveBusy(v.SessionID) {
				continue
			}
			next = StateCompleted
		case v.State == StateAwaitingPermission && dt > completedAfter:
			if blockers[k] || blockers[v.SessionID] {
				continue
			}
			next = StateCompleted
		case v.State == StateAwaitingInput && dt > completedAfter:
			next = StateCompleted
		default:
			continue
		}
		// Copy on write and collect events before unlocking so map iteration stays under s.mu.
		cp := *v
		cp.State = next
		if v.State == StateAwaitingPermission {
			cp.PermissionMessage = ""
		}
		s.sessions[k] = &cp
		if s.lastThreadsAct == nil {
			s.lastThreadsAct = map[string]int64{}
		}
		s.lastThreadsAct[k] = cp.LastActivityAt
		s.seq++
		s.threadsSeq++
		events = append(events, ServerEvent{Kind: "upsert", Session: &cp, Seq: s.seq})
	}
	if len(events) == 0 {
		s.mu.Unlock()
		return
	}
	ls := make([]Listener, 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	s.mu.Unlock()
	for _, e := range events {
		for _, l := range ls {
			func() {
				defer func() { _ = recover() }()
				l(e)
			}()
		}
	}
}

// ensureClaudeLiveCacheFresh refreshes ~/.claude/sessions synchronously when stale so tick() never decays on a cold cache.
func ensureClaudeLiveCacheFresh() {
	claudeLiveCache.mu.Lock()
	stale := time.Since(claudeLiveCache.updatedAt) > wave5CacheTTL
	claudeLiveCache.mu.Unlock()
	if stale {
		refreshClaudeLiveCache()
	}
}

// claudeLiveBusy reports whether ~/.claude/sessions marks this live Claude PID as busy.
func claudeLiveBusy(sessionID string) bool {
	live, ok := lookupClaudeLiveCached(sessionID, "")
	return ok && live.Status == "busy"
}

// toolCallOpen: the newest turn event is an open PreToolUse or JSONL tool_use, so a long tool still works.
func toolCallOpen(v *Session) bool {
	for i := len(v.RecentEvents) - 1; i >= 0; i-- {
		ev := v.RecentEvents[i]
		switch ev.Kind {
		case "PreToolUse":
			return true
		case "PostToolUse", "PostToolUseFailure", "Stop", "SubagentStop", "UserPromptSubmit", "Notification", "SessionEnd":
			return false
		case "assistant":
			if strings.HasPrefix(ev.Text, "→ ") {
				return true
			}
			if ev.Text != "" {
				return false
			}
		case "user":
			return false
		}
	}
	return false
}

// ClassifyAge returns the appropriate state for a session of the given age,
// based on time-since-last-activity. Used at seed time so old transcripts get
// a sensible state (idle / completed / abandoned) rather than transient ones
// like running / stuck.
func ClassifyAge(ageMs int64) State {
	switch {
	case ageMs < 30_000:
		return StateRunning
	case ageMs < int64(idleAfter/time.Millisecond):
		return StateIdle
	case ageMs < 24*60*60*1000:
		return StateCompleted
	default:
		return StateAbandoned
	}
}

// SetOrigin records who started a session through agent-monitor; an empty origin changes nothing.
func (s *Store) SetOrigin(tool Tool, sessionID, origin string) {
	if origin == "" || sessionID == "" {
		return
	}
	id := sid(tool, sessionID)
	for try := 0; try < 10; try++ { // the host can link before the session's first record reaches the store
		s.mu.Lock()
		sess := s.sessions[id]
		if sess != nil {
			cp := *sess
			cp.Origin = origin
			s.sessions[id] = &cp
		}
		s.mu.Unlock()
		if sess != nil {
			return
		}
		time.Sleep(time.Second)
	}
}
