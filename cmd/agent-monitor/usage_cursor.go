package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// Cursor plan and account come from the desktop app's login; spend comes from Cursor's API, only when asked for.

const (
	cursorAuthTTL   = 5 * time.Minute
	cursorAPIEvery  = 10 * time.Minute
	cursorAPIExpire = 45 * time.Minute
	cursorAPIURL    = "https://api2.cursor.sh/aiserver.v1.DashboardService/GetCurrentPeriodUsage"
	cursorAPIEnv    = "AGENT_MONITOR_CURSOR_API"
)

type cursorAuth struct {
	plan, email, team, authID string
}

type cursorAuthCache struct {
	at   time.Time
	auth *cursorAuth
}

// readCursorItems returns the named cursorAuth/ values of a Cursor state database.
func readCursorItems(path string, names ...string) map[string]string {
	if !pathExists(path) {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(1)")
	if err != nil {
		return nil
	}
	defer db.Close()
	out := map[string]string{}
	for _, n := range names {
		var v string
		if db.QueryRow(`SELECT value FROM ItemTable WHERE key = ?`, "cursorAuth/"+n).Scan(&v) == nil {
			out[n] = v
		}
	}
	return out
}

func readCursorAuth(path string) *cursorAuth {
	it := readCursorItems(path, "stripeMembershipType", "cachedEmail", "cachedTeam", "cachedScopedProfile")
	if len(it) == 0 {
		return nil
	}
	a := &cursorAuth{plan: strings.TrimSpace(it["stripeMembershipType"]), email: it["cachedEmail"]}
	var team struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal([]byte(it["cachedTeam"]), &team)
	a.team = team.Name
	var prof struct {
		AuthID string `json:"authId"`
	}
	_ = json.Unmarshal([]byte(it["cachedScopedProfile"]), &prof)
	a.authID = prof.AuthID
	if a.authID == "" {
		a.authID = a.email
	}
	return a
}

// cursorLogin reads the login at most once per cursorAuthTTL; caller holds u.mu.
func (u *usageLimits) cursorLogin(now time.Time) *cursorAuth {
	c := &u.cursorAuth
	if c.at.IsZero() || now.Sub(c.at) >= cursorAuthTTL {
		c.at, c.auth = now, nil
		for _, p := range u.cursorState {
			if a := readCursorAuth(p); a != nil {
				c.auth = a
				break
			}
		}
	}
	return c.auth
}

// cursorSpend is one answer of GetCurrentPeriodUsage; amounts are in cents.
type cursorSpend struct {
	At          int64
	CycleEnd    int64
	Spent       float64
	Limit       float64
	HasLimit    bool
	OnDemand    float64
	HasOnDemand bool
}

type cursorAPIState struct {
	busy   bool
	at     time.Time
	res    *cursorSpend
	err    string
	logged bool
}

// cursorSpendRead sends the desktop login's token to Cursor's own API and to no other host.
func cursorSpendRead(ctx context.Context, statePaths []string) (json.RawMessage, error) {
	token := ""
	for _, p := range statePaths {
		if token = readCursorItems(p, "accessToken")["accessToken"]; token != "" {
			break
		}
	}
	if token == "" {
		return nil, errors.New("no Cursor desktop login found")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cursorAPIURL, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("Cursor API answered " + resp.Status)
	}
	return b, nil
}

func parseCursorSpend(raw json.RawMessage, at int64) (*cursorSpend, error) {
	var v struct {
		BillingCycleEnd json.RawMessage `json:"billingCycleEnd"`
		PlanUsage       *struct {
			TotalSpend json.RawMessage `json:"totalSpend"`
			Limit      json.RawMessage `json:"limit"`
		} `json:"planUsage"`
		SpendLimitUsage *struct {
			IndividualUsed json.RawMessage `json:"individualUsed"`
			TotalSpend     json.RawMessage `json:"totalSpend"`
		} `json:"spendLimitUsage"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	s := &cursorSpend{At: at}
	if end, ok := rawFloat(v.BillingCycleEnd); ok {
		s.CycleEnd = int64(end)
	}
	if v.PlanUsage == nil && v.SpendLimitUsage == nil {
		return nil, errors.New("the answer has no planUsage and no spendLimitUsage")
	}
	if p := v.PlanUsage; p != nil {
		s.Spent, _ = rawFloat(p.TotalSpend)
		s.Limit, s.HasLimit = rawFloat(p.Limit)
	}
	if o := v.SpendLimitUsage; o != nil {
		if s.OnDemand, s.HasOnDemand = rawFloat(o.IndividualUsed); !s.HasOnDemand {
			s.OnDemand, s.HasOnDemand = rawFloat(o.TotalSpend)
		}
	}
	return s, nil
}

// kickCursorSpend starts a background read when the user turned the API reading on; caller holds u.mu.
func (u *usageLimits) kickCursorSpend(now time.Time) {
	s := &u.cursorAPI
	if os.Getenv(cursorAPIEnv) != "1" || s.busy || (!s.at.IsZero() && now.Sub(s.at) < cursorAPIEvery) {
		return
	}
	s.busy, s.at = true, now
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		raw, err := u.cursorRead(ctx, u.cursorState)
		var res *cursorSpend
		if err == nil {
			res, err = parseCursorSpend(raw, time.Now().UnixMilli())
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		if raw != nil && !s.logged {
			s.logged = true
			log.Printf("usage: cursor GetCurrentPeriodUsage fields: %s", jsonKeyPaths(raw))
		}
		s.busy = false
		if err != nil {
			s.err = "Cursor spend unavailable: " + clipString(strings.TrimSpace(err.Error()), 200)
		} else {
			s.res, s.err = res, ""
		}
		u.cached = nil
	}()
}

// applyCursorLogin adds the plan, the account and, when read, the spend of the billing period; caller holds u.mu.
func (u *usageLimits) applyCursorLogin(a *agentUsage, now time.Time) {
	auth := u.cursorLogin(now)
	if auth == nil {
		return
	}
	a.Plan = auth.plan
	a.Account = newUsageAccount("cursor/"+auth.authID, auth.email, auth.team)
	a.Source = "Cursor desktop login"
	a.Note = "Plan and account from the Cursor desktop login. Cursor keeps no token or credit data locally; messages count code-writing requests only."
	if os.Getenv(cursorAPIEnv) != "1" {
		a.Note += " Set " + cursorAPIEnv + "=1 to read the spend of the billing period from Cursor's API."
		return
	}
	u.kickCursorSpend(now)
	s := &u.cursorAPI
	if s.err != "" {
		a.Note = s.err
	}
	r := s.res
	if r == nil || now.UnixMilli()-r.At > cursorAPIExpire.Milliseconds() {
		return
	}
	spent := r.Spent / 100
	c := &usageCredits{Source: "Cursor API, current billing period", MeasuredAt: r.At, Spent: &spent, Currency: "USD"}
	if r.HasOnDemand {
		od := r.OnDemand / 100
		c.SpendUSD = &od
	}
	if r.HasLimit && r.Limit > 0 {
		limit := r.Limit / 100
		c.Limit = &limit
		c.Percent = pctPtr(r.Spent / r.Limit * 100)
		c.CapReached = r.Spent >= r.Limit
	}
	a.Credits, a.MeasuredAt = c, r.At
	a.Note = "Plan and account from the Cursor desktop login; spend from Cursor's API."
}
