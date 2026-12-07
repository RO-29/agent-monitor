package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func cursorStateFixture(t *testing.T, home string) {
	t.Helper()
	p := filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"stripeMembershipType": "enterprise", "cachedEmail": "someone@example.com", "cachedTeam": `{"teamId":7,"name":"Acme"}`,
		"cachedScopedProfile": `{"authId":"auth0|user_1"}`, "accessToken": "tok-secret",
	} {
		if _, err := db.Exec(`INSERT INTO ItemTable VALUES (?, ?)`, "cursorAuth/"+k, v); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUsageCursorLogin(t *testing.T) {
	home := usageHome(t)
	cursorStateFixture(t, home)
	u, _ := usageFixture(t, home)
	called := false
	u.cursorRead = func(context.Context, []string) (json.RawMessage, error) { called = true; return nil, nil }
	a := findAgent(t, u.get(), "cursor")
	if a.Plan != "enterprise" || a.Account == nil || a.Account.Label != "s•••@example.com" || a.Account.Org != "Acme" || a.Credits != nil {
		t.Fatalf("cursor %+v account %+v", a, a.Account)
	}
	b, _ := json.Marshal(a)
	if called || strings.Contains(string(b), "tok-secret") || strings.Contains(string(b), "someone@") || strings.Contains(string(b), "user_1") {
		t.Fatalf("api called %v, json %s", called, b)
	}
}

func TestUsageCursorSpend(t *testing.T) {
	home := usageHome(t)
	cursorStateFixture(t, home)
	t.Setenv(cursorAPIEnv, "1")
	u, _ := usageFixture(t, home)
	u.cursorRead = func(_ context.Context, paths []string) (json.RawMessage, error) {
		if readCursorItems(paths[0], "accessToken")["accessToken"] != "tok-secret" {
			t.Error("token not readable")
		}
		return json.RawMessage(`{"billingCycleEnd":"1800000000000","planUsage":{"totalSpend":1250,"limit":5000},"spendLimitUsage":{"individualUsed":300}}`), nil
	}
	var a agentUsage
	for i := 0; i < 200; i++ {
		if a = findAgent(t, u.get(), "cursor"); a.Credits != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c := a.Credits
	if c == nil || c.Spent == nil || *c.Spent != 12.5 || c.Limit == nil || *c.Limit != 50 || c.Percent == nil || *c.Percent != 25 ||
		c.SpendUSD == nil || *c.SpendUSD != 3 || c.CapReached {
		t.Fatalf("credits %+v", c)
	}
}

func TestParseCursorSpendRejectsUnknownShape(t *testing.T) {
	if _, err := parseCursorSpend(json.RawMessage(`{"other":1}`), 1); err == nil {
		t.Fatal("want an error")
	}
}
