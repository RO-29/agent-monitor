package main

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"weak"
)

// ── v4 thread fields ──

type Shipped struct {
	Kind  string `json:"kind"` // commit | pr | push | page | merge
	Label string `json:"label"`
	Ref   string `json:"ref,omitempty"`
	Ts    int64  `json:"ts"`
}

type V4Fields struct {
	Display      string    `json:"display"`
	Repo         string    `json:"repo"`
	OutcomeLine  string    `json:"outcomeLine,omitempty"`
	Shipped      []Shipped `json:"shipped,omitempty"`
	ErrorsOpen   int       `json:"errorsOpen"`
	NoTranscript bool      `json:"noTranscript,omitempty"`
	Activity     []int     `json:"activity,omitempty"`
	ActivityErr  []int     `json:"activityErr,omitempty"`
	StackID      string    `json:"stackId,omitempty"`
}

type Stack struct {
	ID        string   `json:"id"`
	Parent    string   `json:"parent"`
	Agent     string   `json:"agent"`
	Kind      string   `json:"kind"`
	Label     string   `json:"label"`
	Repo      string   `json:"repo"`
	Total     int      `json:"total"`
	Running   int      `json:"running"`
	Waiting   int      `json:"waiting"`
	Done      int      `json:"done"`
	Failed    int      `json:"failed"`
	Abandoned int      `json:"abandoned"`
	Findings  int      `json:"findings"`
	LastAt    int64    `json:"lastAt"`
	Members   []string `json:"members"`
}

const (
	bucketMs    = 5 * 60_000
	maxShipped  = 12
	activityLen = 12
)

const thCacheTTL = 30 * time.Second

type thCall struct {
	done chan struct{}
	st   *Store
	seq  uint64
	ver  uint64
	full map[string]any
	top  map[string]any
}

var thCache = struct {
	sync.Mutex
	m      map[[2]bool]thCached
	flight map[bool]*thCall
}{m: map[[2]bool]thCached{}, flight: map[bool]*thCall{}}

var (
	thCacheVer        atomic.Uint64
	thCacheBuilds     atomic.Int64      // test hook: counts full threadsResponse builds
	threadsResponseFn = threadsResponse // test hook; guarded by thCache.Mutex
	thFlightWaitHook  func()            // test hook; guarded by thCache.Mutex
)

type thCached struct {
	at  time.Time
	st  *Store
	seq uint64
	ver uint64
	res map[string]any
}

func isCodexSubagentThread(t ThreadV3) bool {
	if len(t.Sessions) == 0 {
		return false
	}
	for _, id := range t.Sessions {
		if !strings.HasPrefix(id, "codex:") || !codexIsSubagent(strings.TrimPrefix(id, "codex:")) {
			return false
		}
	}
	return true
}

// filterTopThreadsResponse derives the all=false payload from an all=true build.
func filterTopThreadsResponse(full map[string]any) map[string]any {
	allOut, _ := full["threads"].([]ThreadV3)
	top := make([]ThreadV3, 0, len(allOut))
	for _, t := range allOut {
		if t.ParentThread == "" && !isCodexSubagentThread(t) {
			top = append(top, t)
		}
	}
	return map[string]any{
		"threads":  top,
		"threadOf": full["threadOf"],
		"stacks":   full["stacks"],
	}
}

// cachedThreadsResponse shares one build among clients: each web tab and the iPhone poll every few seconds.
func cachedThreadsResponse(all, driven bool) map[string]any {
	k := [2]bool{all, driven}
	for {
		st := store
		seq := st.ThreadsSeq()
		ver := thCacheVer.Load()
		thCache.Lock()
		if c, ok := thCache.m[k]; ok && c.st == st && c.seq == seq && c.ver == ver && time.Since(c.at) < thCacheTTL {
			thCache.Unlock()
			return c.res
		}
		if in := thCache.flight[driven]; in != nil {
			waitHook := thFlightWaitHook
			thCache.Unlock()
			if waitHook != nil {
				waitHook()
			}
			<-in.done
			if in.st == st && in.seq == seq && in.ver == ver && in.full != nil {
				if all {
					return in.full
				}
				return in.top
			}
			continue
		}
		buildFn := threadsResponseFn
		call := &thCall{done: make(chan struct{}), st: st, seq: seq, ver: ver}
		thCache.flight[driven] = call
		thCache.Unlock()

		func() {
			defer func() {
				thCache.Lock()
				if thCache.flight[driven] == call {
					delete(thCache.flight, driven)
				}
				thCache.Unlock()
				close(call.done)
			}()
			thCacheBuilds.Add(1)
			full := buildFn(true, driven)
			top := filterTopThreadsResponse(full)
			now := time.Now()
			call.full = full
			call.top = top
			thCache.Lock()
			thCache.m[[2]bool{true, driven}] = thCached{at: now, st: st, seq: seq, ver: ver, res: full}
			thCache.m[[2]bool{false, driven}] = thCached{at: now, st: st, seq: seq, ver: ver, res: top}
			thCache.Unlock()
		}()
		if all {
			return call.full
		}
		return call.top
	}
}

// invalidateThreads makes the next list read build fresh, after a change the user waits to see.
func invalidateThreads() {
	thCacheVer.Add(1)
	thCache.Lock()
	clear(thCache.m)
	thCache.Unlock()
}

func threadsResponse(all, driven bool) map[string]any {
	v := loadThreads()
	out := threadsV3All(v)
	if !driven {
		out = withoutDriven(out)
	}
	now := time.Now().UnixMilli()
	out = append(out, drivenRowsV3(now)...)
	stacks := enrichV4(out, v, now)
	if !all {
		top := out[:0:0]
		for _, t := range out {
			if t.ParentThread == "" && !isCodexSubagentThread(t) {
				top = append(top, t)
			}
		}
		out = top
	}
	return map[string]any{"threads": out, "threadOf": v.threadOf, "stacks": stacks}
}

const staleErrorsAge = 7 * 24 * time.Hour

// staleSettled is true for an abandoned or completed thread with no activity for a week: its errors no longer count as open.
func staleSettled(t *ThreadV3, now int64) bool {
	return (t.State == StateAbandoned || t.State == StateCompleted) && now-t.LastAt > staleErrorsAge.Milliseconds()
}

// enrichV4 fills the v4 fields on every thread and returns the stacks among them.
func enrichV4(out []ThreadV3, v *threadView, now int64) []Stack {
	hourAgo := alignUp(now) - activityLen*bucketMs
	for i := range out {
		t := &out[i]
		t.Repo = repoBase(t.Cwd)
		if ut := store.userTitle(t.Sessions); ut != "" {
			t.Title, t.Display = ut, ut
		} else {
			t.Display = memo("d\x00"+t.Title+"\x00"+t.Repo+"\x00"+firstPromptOf(v, t.Sessions), func(k string) string {
				f := strings.SplitN(k, "\x00", 4)
				return displayTitle(f[1], f[2], f[3])
			})
		}
		t.OutcomeLine = memo("o\x00"+firstOf(t.LastOutcome, t.LastPoint), func(k string) string { return outcomeLine(k[2:]) })
		if n := len(t.Sessions); n > 0 && t.Profile == "" {
			if s := v.byID[t.Sessions[n-1]]; s != nil {
				t.Profile, t.Account = s.Profile, s.Account
			}
		}
		t.NoTranscript = threadNoTranscript(t.Sessions, v.byID)
		if t.Kind == "driven" {
			t.ErrorsOpen = t.Errors
			continue
		}
		var ships []Shipped
		traceErrs, open := 0, 0
		active := t.LastAt >= hourAgo
		if active {
			t.Activity, t.ActivityErr = make([]int, activityLen), make([]int, activityLen)
		}
		for _, sid := range t.Sessions {
			d := derivedForOpt(sid, false)
			if d == nil {
				continue
			}
			ships = append(ships, d.shipped...)
			traceErrs += d.errors
			open += d.errorsOpen
			if s := v.byID[sid]; active && s != nil && s.LastActivityAt >= hourAgo {
				addActivityMarks(d.calls, hourAgo, t.Activity, t.ActivityErr)
			}
		}
		// Errors from sessions without a cached trace count as open.
		t.ErrorsOpen = max(open+t.Errors-traceErrs, open, 0)
		if staleSettled(t, now) {
			t.ErrorsOpen = 0
		}
		t.Shipped = mergeShipped(ships)
	}
	items := make([]stackItem, 0)
	for _, t := range out {
		if t.ParentThread == "" {
			continue
		}
		agent := threadAgent(v, t.Sessions)
		if t.Kind == "driven" && len(t.Tools) > 0 {
			agent = t.Tools[0]
		}
		items = append(items, stackItem{ID: t.ID, Parent: t.ParentThread, Agent: agent, ChildKind: t.ChildKind,
			Display: t.Display, Repo: t.Repo, Outcome: firstOf(t.LastOutcome, t.LastPoint), State: t.State,
			Waiting: t.Attention, ErrorsOpen: t.ErrorsOpen, LastAt: t.LastAt, StartedAt: t.StartedAt})
	}
	stacks, of := computeStacks(items)
	for i := range out {
		out[i].StackID = of[out[i].ID]
	}
	return stacks
}

var memoCache = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// memo caches pure string derivations; the map is dropped when it grows past 20k keys.
func memo(key string, f func(string) string) string {
	memoCache.Lock()
	v, ok := memoCache.m[key]
	memoCache.Unlock()
	if ok {
		return v
	}
	v = f(key)
	memoCache.Lock()
	if len(memoCache.m) > 20_000 {
		for k := range memoCache.m {
			delete(memoCache.m, k)
			if len(memoCache.m) <= 10_000 {
				break
			}
		}
	}
	memoCache.m[key] = v
	memoCache.Unlock()
	return v
}

func threadAgent(v *threadView, sessions []string) string {
	if len(sessions) == 0 {
		return "claude"
	}
	return agentOf(v.byID[sessions[0]])
}

func firstPromptOf(v *threadView, sessions []string) string {
	for _, sid := range sessions {
		if s := v.byID[sid]; s != nil {
			if p := claudePromptText(s.FirstMessage); p != "" {
				return p
			}
		}
	}
	return ""
}

func alignUp(ts int64) int64 {
	return (ts + bucketMs - 1) / bucketMs * bucketMs
}

func addActivity(spans []Span, from int64, calls, errs []int) {
	addActivityMarks(callMarks(spans), from, calls, errs)
}

func addActivityMarks(marks []callMark, from int64, calls, errs []int) {
	for _, m := range marks {
		if m.ts < from {
			continue
		}
		i := int((m.ts - from) / bucketMs)
		if i >= len(calls) {
			continue
		}
		calls[i]++
		if m.err {
			errs[i]++
		}
	}
}

// callMark is a tool or agent span reduced to what activity and error rates read.
type callMark struct {
	ts  int64
	err bool
}

func callMarks(spans []Span) []callMark {
	var out []callMark
	for _, sp := range spans {
		if sp.Kind == "tool" || sp.Kind == "agent" {
			out = append(out, callMark{ts: sp.Ts, err: sp.Err})
		}
	}
	return out
}

type segCost struct {
	from, to int64
	usd      float64
}

// ── per-session derived values, cached per trace snapshot ──

// sessDerived outlives an evicted trace, so list views keep their values without a reparse.
type sessDerived struct {
	src        weak.Pointer[SessionTrace] // the trace it was derived from
	shipped    []Shipped
	errors     int
	errorsOpen int
	calls      []callMark
	segs       []segCost
	work       []workSpan // the last hours of non-user spans, for the Now bars without a trace
}

type workSpan struct {
	ts, dur int64
	err     bool
}

var derivedCache = struct {
	sync.Mutex
	m map[string]*sessDerived
}{m: map[string]*sessDerived{}}

// peekTrace returns the cached trace without touching the transcript file.
func peekTrace(id string) *SessionTrace {
	traceCache.mu.Lock()
	defer traceCache.mu.Unlock()
	if e := traceCache.m[id]; e != nil {
		return e.trace
	}
	return nil
}

func derivedThreadsEqual(a, b *sessDerived) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.errors == b.errors &&
		a.errorsOpen == b.errorsOpen &&
		slices.Equal(a.shipped, b.shipped) &&
		slices.Equal(a.calls, b.calls)
}

// derivedFor returns values derived from the newest trace built for id, also after that trace left the cache.
func derivedFor(id string) *sessDerived {
	return derivedForOpt(id, true)
}

func derivedForOpt(id string, invalidate bool) *sessDerived {
	tr := peekTrace(id)
	derivedCache.Lock()
	d := derivedCache.m[id]
	derivedCache.Unlock()
	if tr == nil || d != nil && d.src == weak.Make(tr) {
		return d
	}
	return deriveTraceOpt(id, tr, invalidate)
}

func deriveTrace(id string, tr *SessionTrace) *sessDerived {
	return deriveTraceOpt(id, tr, true)
}

func deriveTraceOpt(id string, tr *SessionTrace, invalidate bool) *sessDerived {
	d := &sessDerived{src: weak.Make(tr), shipped: traceShipped(tr), calls: callMarks(tr.Spans), work: workSpansOf(tr, time.Now().UnixMilli()-nowWindowMs-3600_000)}
	d.errors, d.errorsOpen = countErrors(tr.Spans)
	for _, seg := range tr.Segments {
		d.segs = append(d.segs, segCost{from: seg.FromTs, to: seg.ToTs, usd: seg.UsdEst})
	}
	derivedCache.Lock()
	prev := derivedCache.m[id]
	derivedCache.m[id] = d
	derivedCache.Unlock()
	if invalidate && !derivedThreadsEqual(prev, d) {
		invalidateThreads()
	}
	return d
}

func workSpansOf(tr *SessionTrace, from int64) []workSpan {
	var out []workSpan
	for _, sp := range tr.Spans {
		if sp.Kind != "user" && sp.Ts+max(sp.Dur, 30_000) >= from {
			out = append(out, workSpan{sp.Ts, sp.Dur, sp.Err})
		}
	}
	return out
}

// nowWorkSpans reads the Now bars from the derived record; a miss builds once and keeps no trace copy.
func nowWorkSpans(s *Session) []workSpan {
	cachedSummary(s) // schedules a refresh when the transcript grew
	if d := derivedFor(s.ID); d != nil {
		return d.work
	}
	viewed := traceViewed(s.ID)
	var tr *SessionTrace
	if viewed || keepClaudeParser(s, time.Now()) {
		tr = traceFor(s, false)
	} else {
		tr = traceOneShot(s, nil)
	}
	if tr == nil {
		return nil
	}
	d := deriveTrace(s.ID, tr)
	return d.work
}

// countErrors returns all failed tool calls and those not followed by a success of the same tool in the same turn.
func countErrors(spans []Span) (total, open int) {
	type key struct{ parent, name string }
	lastOK := map[key]int64{}
	for _, sp := range spans {
		if (sp.Kind == "tool" || sp.Kind == "agent") && !sp.Err {
			k := key{sp.Parent, sp.Name}
			if t, ok := lastOK[k]; !ok || sp.Ts > t {
				lastOK[k] = sp.Ts
			}
		}
	}
	for _, sp := range spans {
		if !sp.Err || sp.Kind != "tool" && sp.Kind != "agent" {
			continue
		}
		total++
		if t, ok := lastOK[key{sp.Parent, sp.Name}]; !ok || t <= sp.Ts {
			open++
		}
	}
	return total, open
}

var reShipHint = regexp.MustCompile(`git|gh\s|host\.sh|doc\.sh|publish\.sh`)

func traceShipped(tr *SessionTrace) []Shipped {
	var out []Shipped
	for _, sp := range tr.Spans {
		if sp.Fam != "bash" {
			continue
		}
		io := tr.io.get(sp.ID)
		if !reShipHint.MatchString(io.Args) && !reShipHint.MatchString(sp.Res) {
			continue
		}
		cmd := commandFromArgs(io.Args)
		if cmd == "" {
			cmd = sp.Res
		}
		out = append(out, extractShipped(cmd, io.Result, sp.Err, sp.Ts)...)
	}
	for _, o := range tr.Outputs {
		switch o.Kind {
		case "pr":
			out = append(out, Shipped{Kind: "pr", Label: o.Label, Ref: o.Ref, Ts: o.Ts})
		case "artifact":
			out = append(out, Shipped{Kind: "page", Label: o.Label, Ref: o.Ref, Ts: o.Ts})
		}
	}
	return out
}

// commandFromArgs reads the shell command from Claude ({"command":"..."}) or Codex ({"cmd"|"command": str|[]}) args.
func commandFromArgs(args string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(args), &obj) != nil {
		return ""
	}
	v, ok := obj["command"]
	if !ok {
		v = obj["cmd"]
	}
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if s, ok := p.(string); ok {
				parts = append(parts, s)
			}
		}
		if n := len(parts); n >= 3 && (parts[n-2] == "-lc" || parts[n-2] == "-c") {
			return parts[n-1]
		}
		return strings.Join(parts, " ")
	}
	return ""
}

func shipKey(s Shipped) string {
	switch {
	case s.Kind == "pr" && s.Ref != "":
		return "pr|" + s.Ref
	case s.Kind == "commit" && s.Ref != "":
		return "commit|" + s.Ref
	}
	return s.Kind + "|" + s.Label
}

// mergeShipped dedupes (first sighting wins) and returns newest first, at most maxShipped.
func mergeShipped(in []Shipped) []Shipped {
	if len(in) == 0 {
		return nil
	}
	sort.SliceStable(in, func(i, j int) bool { return in[i].Ts < in[j].Ts })
	seen := map[string]bool{}
	out := make([]Shipped, 0, len(in))
	for _, s := range in {
		k := shipKey(s)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if len(out) > maxShipped {
		out = out[:maxShipped]
	}
	return out
}

// ── stacks ──

type stackItem struct {
	ID, Parent, Agent, ChildKind, Display, Repo, Outcome string
	State                                                State
	Waiting                                              bool
	ErrorsOpen                                           int
	LastAt, StartedAt                                    int64
}

var (
	reFindings   = regexp.MustCompile(`(?i)\b(findings?|defects?|p[12]|issues?)\b`)
	reNoFindings = regexp.MustCompile(`(?i)\bno (findings|defects|issues|problems)\b|\bclean\b`)
)

func verbClass(display string) string {
	f := strings.Fields(strings.ToLower(display))
	if len(f) == 0 {
		return "other"
	}
	w := strings.TrimFunc(f[0], func(r rune) bool { return !unicode.IsLetter(r) })
	switch {
	case strings.HasPrefix(w, "review"), strings.HasPrefix(w, "audit"):
		return "review"
	case strings.HasPrefix(w, "fix"), strings.HasPrefix(w, "repair"), strings.HasPrefix(w, "patch"):
		return "fix"
	case strings.HasPrefix(w, "test"), strings.HasPrefix(w, "verify"):
		return "test"
	}
	return "other"
}

func hasFindings(outcome string) bool {
	return reFindings.MatchString(outcome) && !reNoFindings.MatchString(outcome)
}

func stackLabel(n int, agent, kind, childKind string) string {
	noun := map[string]string{"review": "reviews", "fix": "fixes", "test": "test runs"}[kind]
	if noun == "" {
		noun = "runs"
		if childKind == "subagent" {
			noun = "subagents"
		}
	}
	name := agent
	if r, sz := utf8.DecodeRuneInString(agent); sz > 0 {
		name = string(unicode.ToUpper(r)) + agent[sz:]
	}
	return strconv.Itoa(n) + " " + name + " " + noun
}

// computeStacks groups children of one parent with the same agent and verb class (2 or more).
func computeStacks(items []stackItem) ([]Stack, map[string]string) {
	groups := map[string][]stackItem{}
	var order []string
	for _, it := range items {
		k := it.Parent + "|" + it.Agent + "|" + verbClass(it.Display)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], it)
	}
	stacks := []Stack{}
	of := map[string]string{}
	for _, k := range order {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		sort.Slice(g, func(i, j int) bool { return g[i].StartedAt < g[j].StartedAt })
		kind := verbClass(g[0].Display)
		st := Stack{ID: "stack:" + g[0].Parent + ":" + g[0].Agent + ":" + kind, Parent: g[0].Parent, Agent: g[0].Agent, Kind: kind,
			Label: stackLabel(len(g), g[0].Agent, kind, g[0].ChildKind), Repo: g[0].Repo, Total: len(g), Members: make([]string, 0, len(g))}
		for _, it := range g {
			st.Members = append(st.Members, it.ID)
			of[it.ID] = st.ID
			st.LastAt = max(st.LastAt, it.LastAt)
			switch {
			case it.Waiting || it.State == StateAwaitingPermission || it.State == StateAwaitingInput:
				st.Waiting++
			case it.State == StateRunning:
				st.Running++
			case it.State == StateAbandoned:
				st.Abandoned++
			case it.ErrorsOpen > 0:
				st.Failed++
			default:
				st.Done++
			}
			if hasFindings(it.Outcome) {
				st.Findings++
			}
		}
		stacks = append(stacks, st)
	}
	sort.SliceStable(stacks, func(i, j int) bool { return stacks[i].LastAt > stacks[j].LastAt })
	return stacks, of
}

// ── timeline helpers ──

type DensityBucket struct {
	From   int64 `json:"from"`
	To     int64 `json:"to"`
	Calls  int   `json:"calls"`
	Errors int   `json:"errors"`
}

type LaneStack struct {
	Total   int `json:"total"`
	Done    int `json:"done"`
	Running int `json:"running"`
	Failed  int `json:"failed"`
}

// densityOf counts tool calls per 5-minute bucket in [from, to], keeping buckets with calls.
func densityOf(spans []Span, from, to int64) []DensityBucket {
	m := map[int64]*DensityBucket{}
	for _, sp := range spans {
		if sp.Kind != "tool" && sp.Kind != "agent" || sp.Ts < from || sp.Ts > to {
			continue
		}
		b := sp.Ts / bucketMs * bucketMs
		d := m[b]
		if d == nil {
			d = &DensityBucket{From: b, To: b + bucketMs}
			m[b] = d
		}
		d.Calls++
		if sp.Err {
			d.Errors++
		}
	}
	return sortedDensity(m)
}

func sortedDensity(m map[int64]*DensityBucket) []DensityBucket {
	out := make([]DensityBucket, 0, len(m))
	for _, d := range m {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

func sumDensity(in []DensityBucket) []DensityBucket {
	m := map[int64]*DensityBucket{}
	for _, d := range in {
		if e := m[d.From]; e != nil {
			e.Calls += d.Calls
			e.Errors += d.Errors
		} else {
			c := d
			m[d.From] = &c
		}
	}
	return sortedDensity(m)
}

// unionBars merges overlapping bars of the same kind.
func unionBars(in []TimelineBar) []TimelineBar {
	sort.SliceStable(in, func(i, j int) bool {
		if in[i].Kind != in[j].Kind {
			return in[i].Kind < in[j].Kind
		}
		return in[i].From < in[j].From
	})
	var out []TimelineBar
	for _, b := range in {
		if n := len(out); n > 0 && out[n-1].Kind == b.Kind && b.From <= out[n-1].To {
			out[n-1].To = max(out[n-1].To, b.To)
			continue
		}
		out = append(out, b)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

// collapseStacks replaces the lanes of stack members with one lane per stack.
func collapseStacks(lanes []TimelineLane, stacks []Stack) []TimelineLane {
	of := map[string]*Stack{}
	for i := range stacks {
		for _, m := range stacks[i].Members {
			of[m] = &stacks[i]
		}
	}
	out := make([]TimelineLane, 0, len(lanes))
	at := map[string]int{}
	for _, l := range lanes {
		st := of[l.ThreadID]
		if st == nil {
			out = append(out, l)
			continue
		}
		j, ok := at[st.ID]
		if !ok {
			state := StateCompleted
			switch {
			case st.Waiting > 0:
				state = StateAwaitingInput
			case st.Running > 0:
				state = StateRunning
			}
			j = len(out)
			at[st.ID] = j
			out = append(out, TimelineLane{ThreadID: st.ID, Kind: "stack", Title: st.Label, Display: st.Label, Agent: st.Agent, State: state,
				Parent: st.Parent, ChildKind: l.ChildKind, StartTurnTs: l.StartTurnTs, Members: st.Members,
				Stack: &LaneStack{Total: st.Total, Done: st.Done, Running: st.Running, Failed: st.Failed}})
		}
		agg := &out[j]
		agg.Errors += l.Errors
		agg.Bars = append(agg.Bars, l.Bars...)
		agg.Density = append(agg.Density, l.Density...)
	}
	for _, j := range at {
		out[j].Bars = unionBars(out[j].Bars)
		out[j].Density = sumDensity(out[j].Density)
	}
	return out
}

// ── /api/v3/now ──

type NowBar struct {
	From int64  `json:"from"`
	To   int64  `json:"to"`
	Kind string `json:"kind"` // work | wait | error
}

type NowLane struct {
	ThreadID string   `json:"threadId"`
	DrivenID string   `json:"drivenId,omitempty"`
	Display  string   `json:"display"`
	Agent    string   `json:"agent"`
	Bars     []NowBar `json:"bars"`
}

type NowResponse struct {
	NeedsYou      int       `json:"needsYou"`
	Running       int       `json:"running"`
	DoneToday     int       `json:"doneToday"`
	SpendToday    float64   `json:"spendToday"`
	ErrorsPerHour int       `json:"errorsPerHour"`
	Lanes         []NowLane `json:"lanes"`
	From          int64     `json:"from"`
	To            int64     `json:"to"`
}

const nowWindowMs = 3 * 3600_000

func buildNow(now int64) NowResponse {
	v := loadThreads()
	all := append(withoutDriven(threadsV3All(v)), drivenRowsV3(now)...)
	t0 := time.UnixMilli(now)
	today := time.Date(t0.Year(), t0.Month(), t0.Day(), 0, 0, 0, 0, time.Local).UnixMilli()
	res := NowResponse{From: now - nowWindowMs, To: now, Lanes: []NowLane{}}
	var recent []*ThreadV3
	for i := range all {
		t := &all[i]
		switch {
		case t.Attention:
			res.NeedsYou++
		case t.State == StateRunning:
			res.Running++
		case t.ParentThread == "" && t.LastAt >= today && t.State != StateAbandoned:
			res.DoneToday++
		}
		if t.ParentThread == "" && t.LastAt >= res.From {
			recent = append(recent, t)
		}
	}
	for _, s := range v.byID {
		if s.LastActivityAt < today {
			continue
		}
		d := derivedFor(s.ID)
		if d == nil {
			continue
		}
		for _, seg := range d.segs {
			span := seg.to - seg.from
			switch {
			case seg.to < today:
			case span <= 0 || seg.from >= today:
				res.SpendToday += seg.usd
			default:
				res.SpendToday += seg.usd * float64(seg.to-today) / float64(span)
			}
		}
		if s.LastActivityAt >= now-3600_000 {
			for _, c := range d.calls {
				if c.err && c.ts >= now-3600_000 {
					res.ErrorsPerHour++
				}
			}
		}
	}
	res.SpendToday += drivenNowSpend(v, today)
	res.SpendToday = float64(int64(res.SpendToday*100+0.5)) / 100
	dl, _ := drivenLanes(res.From, now, now)
	dbars := map[string][]TimelineBar{}
	for _, l := range dl {
		dbars[l.ThreadID] = l.Bars
	}
	sort.Slice(recent, func(i, j int) bool { return recent[i].LastAt > recent[j].LastAt })
	for _, t := range recent {
		if len(res.Lanes) == 8 {
			break
		}
		if t.Kind == "driven" {
			lane := NowLane{ThreadID: t.ID, DrivenID: t.ID, Display: t.Display, Agent: t.Tools[0], Bars: []NowBar{}}
			if lane.Display == "" {
				lane.Display = t.Title
			}
			for _, b := range dbars[t.ID] {
				lane.Bars = append(lane.Bars, NowBar{From: b.From, To: min(b.To, now), Kind: b.Kind})
			}
			res.Lanes = append(res.Lanes, lane)
			continue
		}
		lane := NowLane{ThreadID: t.ID, Display: displayTitle(t.Title, repoBase(t.Cwd), firstPromptOf(v, t.Sessions)), Agent: threadAgent(v, t.Sessions), Bars: []NowBar{}}
		for _, sid := range t.Sessions {
			s := v.byID[sid]
			if s == nil || s.LastActivityAt < res.From {
				continue
			}
			for _, b := range workBarsOf(nowWorkSpans(s), agentOf(s), res.From, now) {
				if b.Kind != "idle" {
					lane.Bars = append(lane.Bars, NowBar{From: b.From, To: min(b.To, now), Kind: b.Kind})
				}
			}
			if waitIntervalsFn != nil {
				for _, iv := range waitIntervalsFn(sid, res.From, now) {
					lane.Bars = append(lane.Bars, NowBar{From: iv[0], To: iv[1], Kind: "wait"})
				}
			}
		}
		sort.Slice(lane.Bars, func(i, j int) bool { return lane.Bars[i].From < lane.Bars[j].From })
		res.Lanes = append(res.Lanes, lane)
	}
	res.NeedsYou = len(needsYou()) // the one list every surface counts
	return res
}
