package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Budget caps the driven spend of one scope over a calendar period and alerts at alertAt and at 100%.
type Budget struct {
	ID       string  `json:"id"`
	Scope    string  `json:"scope"` // day | week | month
	By       string  `json:"by"`    // all | project | agent | machine
	Match    string  `json:"match,omitempty"`
	LimitUSD float64 `json:"limitUSD"`
	AlertAt  float64 `json:"alertAt"`
}

type budgetStatus struct {
	Budget
	Spent    float64 `json:"spent"`
	Limit    float64 `json:"limit"`
	Fraction float64 `json:"fraction"`
}

type budgetStore struct {
	mu    sync.Mutex
	dir   string
	list  []Budget
	fired map[string]int // "id|period" -> 1 after alertAt, 2 after 100%
}

func newBudgetStore(dir string) *budgetStore {
	s := &budgetStore{dir: dir, fired: map[string]int{}}
	if b, err := os.ReadFile(filepath.Join(dir, "budgets.json")); err == nil {
		_ = json.Unmarshal(b, &s.list)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "budgets-alerts.json")); err == nil {
		_ = json.Unmarshal(b, &s.fired)
	}
	return s
}

func (s *budgetStore) saveLocked() {
	_ = writeFileAtomic(filepath.Join(s.dir, "budgets.json"), s.list)
	_ = writeFileAtomic(filepath.Join(s.dir, "budgets-alerts.json"), s.fired)
}

func (s *budgetStore) all() []Budget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Budget{}, s.list...)
}

func validateBudget(b *Budget) error {
	switch b.Scope {
	case "day", "week", "month":
	default:
		return fmt.Errorf("scope must be day, week or month")
	}
	switch b.By {
	case "all":
		b.Match = ""
	case "project", "agent", "machine":
	default:
		return fmt.Errorf("by must be all, project, agent or machine")
	}
	b.Match = strings.TrimSpace(b.Match)
	if b.By != "all" && b.Match == "" {
		return fmt.Errorf("match is required unless by is all")
	}
	if b.LimitUSD <= 0 {
		return fmt.Errorf("limitUSD must be above 0")
	}
	if b.AlertAt <= 0 || b.AlertAt >= 1 {
		b.AlertAt = 0.8
	}
	return nil
}

func (s *budgetStore) put(b Budget) (Budget, error) {
	if err := validateBudget(&b); err != nil {
		return b, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b.ID == "" {
		var r [4]byte
		_, _ = rand.Read(r[:])
		b.ID = hex.EncodeToString(r[:])
	}
	for i := range s.list {
		if s.list[i].ID == b.ID {
			s.list[i] = b
			s.saveLocked()
			return b, nil
		}
	}
	s.list = append(s.list, b)
	s.saveLocked()
	return b, nil
}

func (s *budgetStore) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.list {
		if s.list[i].ID == id {
			s.list = append(s.list[:i], s.list[i+1:]...)
			for k := range s.fired {
				if strings.HasPrefix(k, id+"|") {
					delete(s.fired, k)
				}
			}
			s.saveLocked()
			return true
		}
	}
	return false
}

// periodStart is the local start of the budget's current period; key names it for alert dedupe.
func periodStart(scope string, now time.Time) (time.Time, string) {
	y, mo, d := now.Date()
	day := time.Date(y, mo, d, 0, 0, 0, 0, time.Local)
	switch scope {
	case "week":
		day = day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	case "month":
		day = time.Date(y, mo, 1, 0, 0, 0, 0, time.Local)
	}
	return day, scope + ":" + day.Format("2006-01-02")
}

func budgetMatches(b Budget, th *OThread, host string) bool {
	switch b.By {
	case "project":
		return th.Cwd == b.Match || strings.HasPrefix(th.Cwd, strings.TrimRight(b.Match, "/")+"/")
	case "agent":
		return strings.EqualFold(th.Agent, b.Match)
	case "machine":
		return strings.EqualFold(host, b.Match)
	}
	return true
}

// budgetSpent sums the cost of runs started in the budget's period for threads that match it.
func budgetSpent(b Budget, threads map[string]*OThread, runs []ORun, cfg SpendSettings, host string, now time.Time) float64 {
	from, _ := periodStart(b.Scope, now)
	var sum float64
	for i := range runs {
		r := &runs[i]
		th := threads[r.ThreadID]
		if th == nil || r.StartedAt < from.UnixMilli() || !budgetMatches(b, th, host) {
			continue
		}
		sum += runCost(th, r, cfg)
	}
	return sum
}

func (m *OrchManager) budgetData() (map[string]*OThread, []ORun) {
	by := map[string]*OThread{}
	var runs []ORun
	_ = m.store.read(func(tx *sql.Tx) error {
		threads, err := scanJSONRows[OThread](tx.Query(`SELECT json FROM threads`))
		if err != nil {
			return err
		}
		for i := range threads {
			by[threads[i].ID] = &threads[i]
		}
		runs, err = scanJSONRows[ORun](tx.Query(`SELECT json FROM runs ORDER BY idx`))
		return err
	})
	return by, runs
}

func budgetStatuses(list []Budget, threads map[string]*OThread, runs []ORun, cfg SpendSettings, host string, now time.Time) []budgetStatus {
	out := make([]budgetStatus, 0, len(list))
	for _, b := range list {
		sp := budgetSpent(b, threads, runs, cfg, host, now)
		out = append(out, budgetStatus{Budget: b, Spent: round2(sp), Limit: b.LimitUSD, Fraction: sp / b.LimitUSD})
	}
	return out
}

// check sends one alert per budget per period at alertAt and one more at 100%.
func (s *budgetStore) check(sts []budgetStatus, now time.Time, send func(title, body string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := map[string]bool{}
	changed := false
	for _, st := range sts {
		_, pk := periodStart(st.Scope, now)
		key := st.ID + "|" + pk
		live[key] = true
		level := 0
		if st.Fraction >= 1 {
			level = 2
		} else if st.Fraction >= st.AlertAt {
			level = 1
		}
		if level <= s.fired[key] {
			continue
		}
		s.fired[key] = level
		changed = true
		what := "reached its limit"
		if level == 1 {
			what = fmt.Sprintf("is at %d%% of its limit", int(st.AlertAt*100+0.5))
		}
		send(fmt.Sprintf("Budget %s %s", budgetLabel(st.Budget), what), fmt.Sprintf("$%.2f of $%.2f this %s.", st.Spent, st.Limit, st.Scope))
	}
	for k := range s.fired {
		if !live[k] {
			delete(s.fired, k)
			changed = true
		}
	}
	if changed {
		s.saveLocked()
	}
}

func budgetLabel(b Budget) string {
	if b.By == "all" {
		return "all spend, per " + b.Scope
	}
	return b.Match + ", per " + b.Scope
}

var budgets *budgetStore
var budgetOnce sync.Once

func budgetLoop(m *OrchManager) {
	host, _ := os.Hostname()
	for range time.Tick(60 * time.Second) {
		if len(budgets.all()) == 0 {
			continue
		}
		th, runs := m.budgetData()
		now := time.Now()
		sts := budgetStatuses(budgets.all(), th, runs, m.spendSettings(), host, now)
		budgets.check(sts, now, func(t, b string) { m.notify(notifyEvent{Kind: "spend", Title: t, Body: b}) })
	}
}

func registerBudgetRoutes(mux *http.ServeMux) {
	budgetOnce.Do(func() {
		budgets = newBudgetStore(stateDir())
		if orchMgr != nil {
			go budgetLoop(orchMgr)
		}
	})
	mux.HandleFunc("GET /api/budgets", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"budgets": budgets.all()})
	})
	mux.HandleFunc("POST /api/budgets", func(w http.ResponseWriter, r *http.Request) {
		var b Budget
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		nb, err := budgets.put(b)
		if err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, nb)
	})
	mux.HandleFunc("DELETE /api/budgets/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !budgets.remove(r.PathValue("id")) {
			writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no such budget"})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/budgets/status", func(w http.ResponseWriter, r *http.Request) {
		host, _ := os.Hostname()
		sts := []budgetStatus{}
		if orchMgr != nil {
			th, runs := orchMgr.budgetData()
			sts = budgetStatuses(budgets.all(), th, runs, orchMgr.spendSettings(), host, time.Now())
		}
		writeJSON(w, map[string]any{"budgets": sts})
	})
}
