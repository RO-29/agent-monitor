package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// ── settings ──────────────────────────────────────────────────────────────

type Settings struct {
	EnrichEnabled bool    `json:"enrichEnabled"` // run the LLM chapter pass automatically
	EnrichModel   string  `json:"enrichModel"`   // claude -p --model
	DailyCapUSD   float64 `json:"dailyCapUsd"`   // stop auto-enrichment past this estimate
	SpentTodayUSD float64 `json:"spentTodayUsd"`
	SpentDay      string  `json:"spentDay"`
	// RequireDeviceToken turns the password off for remote callers.
	RequireDeviceToken bool `json:"requireDeviceToken"`
	// AcpTurnTimeoutMin interrupts an ACP turn with no output for this long (0 = 20).
	AcpTurnTimeoutMin int `json:"acpTurnTimeoutMin"`
	// RemoteTerminal lets remote callers with a device token open browser terminals.
	RemoteTerminal bool `json:"remoteTerminal"`
	// Spend holds the driven spend limits.
	Spend SpendSettings `json:"spend"`
	// Notify holds the notification rules (events on/off, quiet hours, batch window).
	Notify NotifySettings `json:"notify"`
	// UploadMaxAgeHours deletes attached files older than this; 0 = 30 days, -1 = keep until the quota.
	UploadMaxAgeHours int `json:"uploadMaxAgeHours"`
	// InstallDir holds the agent-monitor binary and bin/ hooks that wiring writes into agent configs; empty means ~/agent-monitor.
	InstallDir string `json:"installDir,omitempty"`
	// Resume controls post-reboot auto-restore and manual "Resume all" batch limits.
	Resume ResumeSettings `json:"resume,omitempty"`
}

// ResumeSettings uses pointers for defaulted booleans and zero-capable ints so omitted JSON uses defaults.
type ResumeSettings struct {
	AutoResumeOnReboot *bool `json:"autoResumeOnReboot,omitempty"`
	MaxSessions        int   `json:"maxSessions,omitempty"`
	DelaySec           *int  `json:"delaySec,omitempty"`
	StaggerMs          int   `json:"staggerMs,omitempty"`
}

const (
	defaultResumeMaxSessions = 15
	minResumeMaxSessions     = 1
	maxResumeMaxSessions     = 50
	defaultResumeDelaySec    = 8
	maxResumeDelaySec        = 120
	defaultResumeStaggerMs   = 1500
	minResumeStaggerMs       = 250
	maxResumeStaggerMs       = 10000
)

func (r ResumeSettings) AutoResumeEnabled() bool {
	if r.AutoResumeOnReboot == nil {
		return true
	}
	return *r.AutoResumeOnReboot
}

func (r ResumeSettings) DelaySeconds() int {
	if r.DelaySec == nil {
		return defaultResumeDelaySec
	}
	if *r.DelaySec < 0 {
		return 0
	}
	if *r.DelaySec > maxResumeDelaySec {
		return maxResumeDelaySec
	}
	return *r.DelaySec
}

func effectiveResumeSettings(r ResumeSettings) ResumeSettings {
	on := r.AutoResumeEnabled()
	maxSess := r.MaxSessions
	if maxSess <= 0 {
		maxSess = defaultResumeMaxSessions
	} else if maxSess > maxResumeMaxSessions {
		maxSess = maxResumeMaxSessions
	}
	delay := r.DelaySeconds()
	stagger := r.StaggerMs
	if stagger <= 0 {
		stagger = defaultResumeStaggerMs
	} else if stagger < minResumeStaggerMs {
		stagger = minResumeStaggerMs
	} else if stagger > maxResumeStaggerMs {
		stagger = maxResumeStaggerMs
	}
	return ResumeSettings{
		AutoResumeOnReboot: &on,
		MaxSessions:        maxSess,
		DelaySec:           &delay,
		StaggerMs:          stagger,
	}
}

var settings = struct {
	mu sync.Mutex
	v  Settings
}{v: Settings{EnrichModel: "haiku", DailyCapUSD: 2.0}}

func settingsPath() string { return filepath.Join(stateDir(), "settings.json") }

func loadSettings() {
	settings.mu.Lock()
	defer settings.mu.Unlock()
	if raw, err := os.ReadFile(settingsPath()); err == nil {
		var s Settings
		if json.Unmarshal(raw, &s) == nil {
			if s.EnrichModel == "" {
				s.EnrichModel = "haiku"
			}
			if s.DailyCapUSD == 0 {
				s.DailyCapUSD = 2.0
			}
			settings.v = s
		}
	}
	if os.Getenv("AGENT_MONITOR_ENRICH") == "1" {
		settings.v.EnrichEnabled = true
	}
}

func getSettings() Settings {
	settings.mu.Lock()
	defer settings.mu.Unlock()
	return settings.v
}

func writeSettingsFileAtomic(s Settings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := settingsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func saveSettings(s Settings) {
	settings.mu.Lock()
	defer settings.mu.Unlock()
	settings.v = s
	_ = writeSettingsFileAtomic(s)
}

// updateSettings mutates and persists settings atomically under settings.mu.
func updateSettings(fn func(*Settings) (int, error)) (Settings, int, error) {
	settings.mu.Lock()
	defer settings.mu.Unlock()
	next := settings.v
	if code, err := fn(&next); err != nil {
		return settings.v, code, err
	}
	if err := writeSettingsFileAtomic(next); err != nil {
		return settings.v, http.StatusInternalServerError, err
	}
	settings.v = next
	return next, http.StatusOK, nil
}

func addSpent(usd float64) {
	settings.mu.Lock()
	day := time.Now().Format("2006-01-02")
	if settings.v.SpentDay != day {
		settings.v.SpentDay = day
		settings.v.SpentTodayUSD = 0
	}
	settings.v.SpentTodayUSD += usd
	raw, _ := json.MarshalIndent(settings.v, "", "  ")
	settings.mu.Unlock()
	_ = os.WriteFile(settingsPath(), raw, 0o600)
}

// ── summary cache (SQLite-backed) ─────────────────────────────────────────

var summaryCache = struct {
	mu sync.Mutex
	m  map[string]*summaryEntry
	db *SessionDB
}{m: map[string]*summaryEntry{}}

type summaryEntry struct {
	size, mtime   int64
	parserRev     uint64
	sum           *TraceSummary
	computedAt    time.Time
	computedState State
}

// traceSummaryGen bumps when trace parsing changes so cached SQLite summaries rebuild on restart.
const traceSummaryGen = "2"

func initTraceTables(db *SessionDB) {
	summaryCache.mu.Lock()
	summaryCache.db = db
	summaryCache.mu.Unlock()
	if db == nil {
		return
	}
	if _, err := db.db.Exec(`
		CREATE TABLE IF NOT EXISTS trace_summaries (
			id TEXT PRIMARY KEY, size INTEGER, mtime INTEGER, data TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS chapters (
			segment_id TEXT PRIMARY KEY, data TEXT NOT NULL, enriched_at INTEGER, model TEXT
		);
		CREATE TABLE IF NOT EXISTS trace_meta (
			k TEXT PRIMARY KEY, v TEXT NOT NULL
		);`); err != nil {
		log.Printf("trace: init tables failed: %v", err)
		return
	}
	var storedGen string
	_ = db.db.QueryRow(`SELECT v FROM trace_meta WHERE k='summary_gen'`).Scan(&storedGen)
	if storedGen != traceSummaryGen {
		tx, err := db.db.Begin()
		if err != nil {
			log.Printf("trace: summary gen migration begin failed: %v", err)
			return
		}
		if _, err := tx.Exec(`DELETE FROM trace_summaries`); err != nil {
			_ = tx.Rollback()
			log.Printf("trace: summary gen migration delete failed: %v", err)
			return
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO trace_meta(k, v) VALUES('summary_gen', ?)`, traceSummaryGen); err != nil {
			_ = tx.Rollback()
			log.Printf("trace: summary gen migration write failed: %v", err)
			return
		}
		if err := tx.Commit(); err != nil {
			log.Printf("trace: summary gen migration commit failed: %v", err)
			return
		}
		summaryCache.mu.Lock()
		summaryCache.m = map[string]*summaryEntry{}
		summaryCache.mu.Unlock()
		log.Printf("trace: summary gen %q -> %q; cleared cached summaries", storedGen, traceSummaryGen)
		return
	}
	rows, err := db.db.Query(`SELECT id, size, mtime, data FROM trace_summaries`)
	if err != nil {
		return
	}
	defer rows.Close()
	n := 0
	summaryCache.mu.Lock()
	for rows.Next() {
		var id, data string
		var size, mtime int64
		if rows.Scan(&id, &size, &mtime, &data) != nil {
			continue
		}
		var s TraceSummary
		if json.Unmarshal([]byte(data), &s) == nil {
			summaryCache.m[id] = &summaryEntry{size: size, mtime: mtime, sum: &s}
			n++
		}
	}
	summaryCache.mu.Unlock()
	log.Printf("trace: restored %d cached summaries", n)
}

func hasTraceParser(sess *Session) bool {
	return sess != nil && sess.TranscriptPath != "" && (sess.Tool == ToolClaude || sess.Tool == ToolCodex)
}

func summaryFresh(sess *Session, st os.FileInfo) (*TraceSummary, bool) {
	size, mtime := st.Size(), st.ModTime().UnixMilli()
	var curRev uint64
	if sess.Tool == ToolClaude {
		curRev = claudeParserRev(sess.ID)
	}
	summaryCache.mu.Lock()
	e := summaryCache.m[sess.ID]
	db := summaryCache.db
	summaryCache.mu.Unlock()
	if e != nil && e.size == size && e.mtime == mtime {
		if curRev != 0 && curRev != e.parserRev {
			return e.sum, false
		}
		return e.sum, true
	}
	if e == nil && db != nil {
		var dbSize, dbMtime int64
		var data string
		if db.db.QueryRow(`SELECT size, mtime, data FROM trace_summaries WHERE id=?`, sess.ID).Scan(&dbSize, &dbMtime, &data) == nil &&
			dbSize == size && dbMtime == mtime {
			var sum TraceSummary
			if json.Unmarshal([]byte(data), &sum) == nil {
				summaryCache.mu.Lock()
				summaryCache.m[sess.ID] = &summaryEntry{size: dbSize, mtime: dbMtime, sum: &sum}
				summaryCache.mu.Unlock()
				if curRev != 0 {
					return &sum, false
				}
				return &sum, true
			}
		}
	}
	if e != nil {
		return e.sum, false
	}
	return nil, false
}

func summaryEqual(a, b *TraceSummary) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Segments == b.Segments &&
		a.Compacts == b.Compacts &&
		a.Clears == b.Clears &&
		a.Spans == b.Spans &&
		a.Errors == b.Errors &&
		a.CostUSD == b.CostUSD &&
		a.CostEstimated == b.CostEstimated &&
		a.ContextUsed == b.ContextUsed &&
		a.ContextWindow == b.ContextWindow &&
		a.LastPoint == b.LastPoint &&
		a.LastOutcome == b.LastOutcome &&
		a.Learnings == b.Learnings &&
		a.Outputs == b.Outputs &&
		slices.Equal(a.SegWeights, b.SegWeights) &&
		slices.Equal(a.SegKinds, b.SegKinds)
}

// cachedSummary returns the stored summary at once and recomputes a stale or missing one in the background.
func cachedSummary(sess *Session) *TraceSummary {
	if !hasTraceParser(sess) {
		return nil
	}
	st, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		return nil
	}
	sum, fresh := summaryFresh(sess, st)
	if fresh && !claudeChildrenChanged(sess) {
		return sum
	}
	immediate := false
	summaryCache.mu.Lock()
	e := summaryCache.m[sess.ID]
	if e != nil && e.sum != nil && !e.computedAt.IsZero() && sess.State != StateRunning && e.computedState == StateRunning {
		immediate = true
	}
	summaryCache.mu.Unlock()
	scheduleSummary(sess, immediate)
	return sum
}

// summaryMinInterval caps how often one growing transcript is re-summarised.
const (
	summaryMinInterval        = 30 * time.Second
	summaryRunningMinInterval = 15 * time.Second
)

var summaryQueue = struct {
	mu               sync.Mutex
	pending          map[string]bool
	requeue          map[string]bool
	requeueImmediate map[string]bool
	requeueSess      map[string]*Session
	last             map[string]time.Time // last summary enqueue/finish per session
	trailing         map[string]bool      // a deferred refresh is armed
	ch               chan *Session
}{
	pending:          map[string]bool{},
	requeue:          map[string]bool{},
	requeueImmediate: map[string]bool{},
	requeueSess:      map[string]*Session{},
	last:             map[string]time.Time{},
	trailing:         map[string]bool{},
	ch:               make(chan *Session, 4096),
}

// summaryStore resolves the current *Session when a deferred refresh fires (guarded by summaryQueue.mu).
var (
	summaryStore       *Store
	summaryRefreshHook func(id string) // test hook; guarded by summaryQueue.mu
)

func scheduleSummary(sess *Session, immediate bool) {
	summaryQueue.mu.Lock()
	scheduleSummaryLocked(sess, immediate)
	summaryQueue.mu.Unlock()
}

func scheduleSummaryLocked(sess *Session, immediate bool) {
	if summaryQueue.pending[sess.ID] {
		summaryQueue.requeue[sess.ID] = true
		summaryQueue.requeueImmediate[sess.ID] = summaryQueue.requeueImmediate[sess.ID] || immediate
		summaryQueue.requeueSess[sess.ID] = sess
		return
	}
	if !immediate {
		minInterval := summaryMinInterval
		if sess.State == StateRunning {
			minInterval = summaryRunningMinInterval
		}
		if wait := minInterval - time.Since(summaryQueue.last[sess.ID]); wait > 0 {
			// Throttled: arm one trailing refresh so the final state still lands.
			if !summaryQueue.trailing[sess.ID] {
				summaryQueue.trailing[sess.ID] = true
				id := sess.ID
				time.AfterFunc(wait, func() {
					summaryQueue.mu.Lock()
					delete(summaryQueue.trailing, id)
					st := summaryStore
					summaryQueue.mu.Unlock()
					cur := sess
					if st != nil {
						if s := st.Get(id); s != nil {
							cur = s
						}
					}
					cachedSummary(cur)
				})
			}
			return
		}
	}
	summaryQueue.pending[sess.ID] = true
	summaryQueue.last[sess.ID] = time.Now()
	select {
	case summaryQueue.ch <- sess:
	default:
		delete(summaryQueue.pending, sess.ID)
		delete(summaryQueue.last, sess.ID)
	}
}

var summaryWorkersOnce sync.Once

func ensureSummaryWorker() {
	summaryWorkersOnce.Do(func() {
		go func() {
			for sess := range summaryQueue.ch {
				processSummaryItem(sess)
			}
		}()
	})
}

func processSummaryItem(sess *Session) {
	summaryQueue.mu.Lock()
	st := summaryStore
	summaryQueue.mu.Unlock()
	cur := sess
	if st != nil {
		if latest := st.Get(sess.ID); latest != nil {
			cur = latest
		}
	}
	refreshSummary(cur)
	summaryQueue.mu.Lock()
	summaryQueue.last[sess.ID] = time.Now()
	req := summaryQueue.requeue[sess.ID]
	reqImm := summaryQueue.requeueImmediate[sess.ID]
	reqSess := summaryQueue.requeueSess[sess.ID]
	delete(summaryQueue.requeue, sess.ID)
	delete(summaryQueue.requeueImmediate, sess.ID)
	delete(summaryQueue.requeueSess, sess.ID)
	st = summaryStore
	if !req {
		delete(summaryQueue.pending, sess.ID)
		summaryQueue.mu.Unlock()
		return
	}
	summaryQueue.mu.Unlock()

	next := reqSess
	if next == nil {
		next = cur
	}
	if st != nil {
		if latest := st.Get(sess.ID); latest != nil {
			next = latest
		}
	}
	if !reqImm && cur.State == StateRunning && next.State != StateRunning {
		reqImm = true
	}
	summaryQueue.mu.Lock()
	if summaryQueue.requeueImmediate[sess.ID] {
		reqImm = true
	}
	if rs := summaryQueue.requeueSess[sess.ID]; rs != nil {
		next = rs
	}
	delete(summaryQueue.requeue, sess.ID)
	delete(summaryQueue.requeueImmediate, sess.ID)
	delete(summaryQueue.requeueSess, sess.ID)
	delete(summaryQueue.pending, sess.ID)
	scheduleSummaryLocked(next, reqImm)
	summaryQueue.mu.Unlock()
}

// startSummaryWorkers computes trace summaries off the request path using one worker to cap heap pressure.
func startSummaryWorkers(s *Store) {
	summaryQueue.mu.Lock()
	summaryStore = s
	summaryQueue.mu.Unlock()
	ensureSummaryWorker()
	// Warm only sessions whose file size/mtime differs from trace_summaries.
	go func() {
		time.Sleep(3 * time.Second)
		for _, sess := range s.All() {
			if !hasTraceParser(sess) {
				continue
			}
			st, err := os.Stat(sess.TranscriptPath)
			if err != nil {
				continue
			}
			if _, fresh := summaryFresh(sess, st); fresh {
				continue
			}
			scheduleSummary(sess, false)
		}
	}()
}

func refreshSummary(sess *Session) {
	if !hasTraceParser(sess) {
		return
	}
	st, err := os.Stat(sess.TranscriptPath)
	if err != nil {
		return
	}
	if _, fresh := summaryFresh(sess, st); fresh && !claudeChildrenChanged(sess) {
		return
	}
	now := time.Now()
	viewed := traceViewed(sess.ID)
	keep := viewed || keepClaudeParser(sess, now)
	var preRev uint64
	if !keep && sess.Tool == ToolClaude {
		preRev = claudeParserRev(sess.ID)
	}
	var tr *SessionTrace
	if keep {
		tr = traceFor(sess, false)
	} else {
		// Cold historical sessions parse one-shot so they never evict live incremental parsers.
		tr = traceOneShot(sess, st)
	}
	if tr == nil {
		return
	}
	summaryQueue.mu.Lock()
	hook := summaryRefreshHook
	summaryQueue.mu.Unlock()
	if hook != nil {
		hook(sess.ID)
	}
	sum := summarizeTrace(tr)
	parserAbsent := false
	if !viewed && !keep {
		parserAbsent = dropTrace(sess.ID)
	}
	deriveTrace(sess.ID, tr)
	parserRev := tr.parserRev
	if parserAbsent {
		parserRev = 0
	} else if parserRev == 0 && sess.Tool == ToolClaude {
		curRev := claudeParserRev(sess.ID)
		if keep || (curRev != 0 && curRev == preRev) {
			parserRev = curRev
		}
	}
	size, mtime := st.Size(), st.ModTime().UnixMilli()
	if tr.srcSize > 0 {
		size, mtime = tr.srcSize, tr.srcMtime
	}
	doneAt := time.Now()
	summaryCache.mu.Lock()
	prev := summaryCache.m[sess.ID]
	summaryCache.m[sess.ID] = &summaryEntry{
		size: size, mtime: mtime, parserRev: parserRev, sum: sum,
		computedAt: doneAt, computedState: sess.State,
	}
	db := summaryCache.db
	summaryCache.mu.Unlock()
	summaryQueue.mu.Lock()
	summaryQueue.last[sess.ID] = doneAt
	summaryQueue.mu.Unlock()
	if prev == nil || !summaryEqual(prev.sum, sum) {
		invalidateThreads()
	}
	if db != nil {
		raw, _ := json.Marshal(sum)
		_, _ = db.db.Exec(`INSERT INTO trace_summaries(id,size,mtime,data) VALUES(?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET size=excluded.size, mtime=excluded.mtime, data=excluded.data`,
			sess.ID, size, mtime, string(raw))
	}
	// A new boundary appeared → tell clients, and enrich the closed segment.
	if prev != nil && prev.sum != nil && sum.Segments > prev.sum.Segments {
		traceBus.publish(TraceEvent{Kind: "segment", SessionID: sess.ID, Segments: sum.Segments})
		if getSettings().EnrichEnabled && len(tr.Segments) >= 2 {
			go enrichSegment(sess, tr, len(tr.Segments)-2, false)
		}
	}
	if prev == nil {
		traceBus.publish(TraceEvent{Kind: "segment", SessionID: sess.ID, Segments: sum.Segments})
	}
}

// ── trace event bus (WS) ──────────────────────────────────────────────────

type TraceEvent struct {
	Kind      string `json:"kind"` // segment | chapter | context
	SessionID string `json:"sessionId"`
	Segments  int    `json:"segments,omitempty"`
	Segment   int    `json:"segment,omitempty"`
}

type traceBusT struct {
	mu        sync.Mutex
	listeners map[int]func(TraceEvent)
	next      int
}

var traceBus = &traceBusT{listeners: map[int]func(TraceEvent){}}

func (b *traceBusT) subscribe(l func(TraceEvent)) func() {
	b.mu.Lock()
	id := b.next
	b.next++
	b.listeners[id] = l
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.listeners, id)
		b.mu.Unlock()
	}
}

func (b *traceBusT) publish(e TraceEvent) {
	b.mu.Lock()
	ls := make([]func(TraceEvent), 0, len(b.listeners))
	for _, l := range b.listeners {
		ls = append(ls, l)
	}
	b.mu.Unlock()
	for _, l := range ls {
		func() { defer func() { _ = recover() }(); l(e) }()
	}
}

// ── enrichment (claude -p, Haiku) ─────────────────────────────────────────

var enrichRunning = struct {
	mu sync.Mutex
	m  map[string]bool
}{m: map[string]bool{}}

func chapterKey(sessionID string, seg int) string { return fmt.Sprintf("%s#%d", sessionID, seg) }

// loadEnrichedChapter returns the stored LLM chapter for a segment, if any.
func loadEnrichedChapter(sessionID string, seg int) *Chapter {
	summaryCache.mu.Lock()
	db := summaryCache.db
	summaryCache.mu.Unlock()
	if db == nil {
		return nil
	}
	var data string
	if err := db.db.QueryRow(`SELECT data FROM chapters WHERE segment_id=?`, chapterKey(sessionID, seg)).Scan(&data); err != nil {
		return nil
	}
	var c Chapter
	if json.Unmarshal([]byte(data), &c) != nil {
		return nil
	}
	return &c
}

// enrichSegment asks a small model for the chapter card and stores it. force
// re-runs even when a card exists. Returns the chapter or an error string.
func enrichSegment(sess *Session, tr *SessionTrace, seg int, force bool) (*Chapter, string) {
	if tr == nil || seg < 0 || seg >= len(tr.Segments) {
		return nil, "segment out of range"
	}
	key := chapterKey(sess.ID, seg)
	enrichRunning.mu.Lock()
	if enrichRunning.m[key] {
		enrichRunning.mu.Unlock()
		return nil, "already running"
	}
	enrichRunning.m[key] = true
	enrichRunning.mu.Unlock()
	defer func() {
		enrichRunning.mu.Lock()
		delete(enrichRunning.m, key)
		enrichRunning.mu.Unlock()
	}()
	if !force {
		if c := loadEnrichedChapter(sess.ID, seg); c != nil {
			return c, ""
		}
	}
	st := getSettings()
	if !force && st.SpentDay == time.Now().Format("2006-01-02") && st.SpentTodayUSD >= st.DailyCapUSD {
		return nil, "daily cap reached"
	}
	if _, err := exec.LookPath("claude"); err != nil {
		return nil, "claude CLI not on PATH"
	}

	segment := tr.Segments[seg]
	det := segment.Chapter
	var b strings.Builder
	fmt.Fprintf(&b, "You summarise one segment of a coding-agent session for an observability dashboard.\n")
	fmt.Fprintf(&b, "Return ONLY a JSON object with keys: point (string, <=60 words: what the user wanted in this segment), intentChanges (array of {ts:number,text:string} — moments the goal changed, reuse the given ts), outcome (string, <=60 words: what was achieved), learnings (array of {source:\"correction\"|\"summary\",text:string,evidence:string} — facts that changed the plan, user corrections, rules stated by the user), open (array of strings — unfinished items).\n")
	fmt.Fprintf(&b, "Write in plain, short sentences. Do not invent facts. Do not include code.\n\n")
	fmt.Fprintf(&b, "SEGMENT %d of %d. Boundary: %s", seg+1, len(tr.Segments), segment.Boundary.Kind)
	if segment.Boundary.Summary != "" {
		fmt.Fprintf(&b, "\nCarried summary (from the agent's own compaction):\n%s\n", clipString(segment.Boundary.Summary, 6000))
	}
	if det != nil {
		fmt.Fprintf(&b, "\nDeterministic draft: %s\n", mustJSON(det))
	}
	fmt.Fprintf(&b, "\nTranscript of this segment (user prompts, assistant prose heads, tool names):\n")
	budget := 28000
	for _, sp := range tr.Spans {
		if sp.Seg != seg || budget <= 0 {
			continue
		}
		var line string
		switch sp.Kind {
		case "user":
			line = fmt.Sprintf("[%d] USER: %s\n", sp.Ts, sp.Text)
		case "turn":
			line = fmt.Sprintf("[%d] ASSISTANT (%s): %s\n", sp.Ts, fmtDurShort(sp.Dur), sp.Text)
		case "tool", "agent":
			e := ""
			if sp.Err {
				e = " ERROR"
			}
			line = fmt.Sprintf("  - %s %s%s\n", sp.Name, clipString(sp.Res, 100), e)
		}
		budget -= len(line)
		b.WriteString(line)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "-p", "--model", st.EnrichModel, "--output-format", "json", "--max-turns", "1")
	cmd.Stdin = strings.NewReader(b.String())
	// Strip the nested-session marker so `claude -p` runs even when the daemon
	// was started from inside a Claude Code shell; skip hooks for speed.
	procEnv := []string{"CLAUDE_CODE_DISABLE_HOOKS=1"}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CLAUDECODE=") || strings.HasPrefix(kv, "CLAUDE_CODE_ENTRYPOINT=") {
			continue
		}
		procEnv = append(procEnv, kv)
	}
	cmd.Env = procEnv
	cmd.Dir = homeDir()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Sprintf("claude -p failed: %v: %s", err, clipString(errb.String(), 400))
	}
	var env struct {
		Result       string  `json:"result"`
		TotalCostUSD float64 `json:"total_cost_usd"`
	}
	if json.Unmarshal(out.Bytes(), &env) != nil || env.Result == "" {
		return nil, "unexpected claude output: " + clipString(out.String(), 400)
	}
	addSpent(env.TotalCostUSD)
	txt := env.Result
	if m := regexp.MustCompile(`(?s)\{.*\}`).FindString(txt); m != "" {
		txt = m
	}
	var c Chapter
	if err := json.Unmarshal([]byte(txt), &c); err != nil {
		return nil, "model did not return JSON: " + clipString(txt, 300)
	}
	c.Source = "enriched"
	c.EnrichedAt = time.Now().UnixMilli()
	c.Model = st.EnrichModel
	if c.IntentChanges == nil {
		c.IntentChanges = []IntentChange{}
	}
	if c.Open == nil {
		c.Open = []string{}
	}
	// keep deterministic facts the model cannot know: memory writes, outputs
	if det != nil {
		c.Outputs = det.Outputs
		for _, l := range det.Learnings {
			if l.Source == "memory" || l.Source == "output" {
				c.Learnings = append(c.Learnings, l)
			}
		}
	}
	for i := range c.Learnings {
		if c.Learnings[i].ID == "" {
			c.Learnings[i].ID = spanID("lrn", c.Learnings[i].Text)
			c.Learnings[i].Ts = segment.FromTs
			c.Learnings[i].Seg = seg
		}
	}
	if c.Learnings == nil {
		c.Learnings = []Learning{}
	}
	summaryCache.mu.Lock()
	db := summaryCache.db
	summaryCache.mu.Unlock()
	if db != nil {
		raw, _ := json.Marshal(c)
		_, _ = db.db.Exec(`INSERT INTO chapters(segment_id,data,enriched_at,model) VALUES(?,?,?,?)
			ON CONFLICT(segment_id) DO UPDATE SET data=excluded.data, enriched_at=excluded.enriched_at, model=excluded.model`,
			key, string(raw), c.EnrichedAt, c.Model)
	}
	traceBus.publish(TraceEvent{Kind: "chapter", SessionID: sess.ID, Segment: seg})
	return &c, ""
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func fmtDurShort(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	return fmt.Sprintf("%dm%02ds", ms/60_000, (ms%60_000)/1000)
}

// ── promote a learning to a memory file ───────────────────────────────────

// promoteLearning writes a memory file into the project's memory directory
// (the same layout Claude Code's auto-memory uses) and appends an index line.
func promoteLearning(sess *Session, text, kind string) (string, error) {
	if kind == "" {
		kind = "project"
	}
	cwd := sess.Cwd
	if cwd == "" {
		cwd = homeDir()
	}
	enc := "-" + strings.ReplaceAll(strings.TrimPrefix(cwd, "/"), "/", "-")
	cfgDir := claudeConfigDir()
	if p, ok := claudeProfileOfPath(sess.TranscriptPath); ok {
		cfgDir = p.Dir
	}
	dir := filepath.Join(cfgDir, "projects", enc, "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	slug := regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(clipString(text, 48)), "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = fmt.Sprintf("learning-%d", time.Now().Unix())
	}
	path := filepath.Join(dir, slug+".md")
	body := fmt.Sprintf("---\nname: %s\ndescription: %s\nmetadata:\n  type: %s\n---\n\n%s\n\n**Why:** promoted from agent-monitor session %s on %s.\n**How to apply:** treat as a standing rule for this project.\n",
		slug, strings.ReplaceAll(clipString(text, 200), "\n", " "), kind, text, sess.SessionID[:min(8, len(sess.SessionID))], time.Now().Format("2006-01-02"))
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		return "", err
	}
	idx := filepath.Join(dir, "MEMORY.md")
	line := fmt.Sprintf("- [%s](%s.md) — %s\n", clipString(text, 60), slug, clipString(text, 120))
	f, err := os.OpenFile(idx, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = f.WriteString(line)
		f.Close()
	}
	return path, nil
}
