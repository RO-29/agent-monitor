package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestViewedIDsSkipsDrivenAndExpired(t *testing.T) {
	now := time.Now()
	t.Cleanup(func() {
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	setViewing("tab-a", []string{"claude:aaa", "ot_123", "claude:aaa"}, now)
	setViewing("tab-b", []string{"codex:bbb"}, now.Add(-time.Minute))
	got := viewedIDs(now)
	if !slices.Equal(got, []string{"claude:aaa"}) {
		t.Fatalf("viewedIDs = %v", got)
	}
	viewing.Lock()
	_, kept := viewing.by["tab-b"]
	viewing.Unlock()
	if kept {
		t.Fatal("an expired report was kept")
	}
}

func TestPeerViewedIDsAndThreadWait(t *testing.T) {
	now := time.Now()
	t.Cleanup(func() {
		viewing.Lock()
		viewing.by = map[string]viewReport{}
		viewing.Unlock()
	})
	setViewing("tab-a", []string{"@mini:claude:p1", "claude:local", "@bad", "@mini:ot_9"}, now)
	got := peerViewedIDs(now)
	if len(got) != 1 || !slices.Equal(got["mini"], []string{"claude:p1", "ot_9"}) {
		t.Fatalf("peerViewedIDs = %v", got)
	}
	if ids := viewedIDs(now); !slices.Equal(ids, []string{"claude:local"}) {
		t.Fatalf("viewedIDs kept peer ids: %v", ids)
	}

	srv := httptest.NewServer(http.HandlerFunc(serveThreadWait))
	defer srv.Close()
	done := make(chan string, 1)
	go func() {
		resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"client":"x","ids":["claude:w1"]}`))
		if err != nil {
			done <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		done <- string(b)
	}()
	for threadWaiterCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	wakeThreadWaiters(threadChange{ID: "claude:other", Parts: []string{"items"}})
	wakeThreadWaiters(threadChange{ID: "claude:w1", Parts: []string{"queue"}})
	if b := <-done; !strings.Contains(b, `"id":"claude:w1"`) || strings.Contains(b, "claude:other") {
		t.Fatalf("thread-wait answered %s", b)
	}
}
