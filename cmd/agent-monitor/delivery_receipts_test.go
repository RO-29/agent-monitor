package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeliveryReceiptRejectsReplayWhilePendingAndChangedPayload(t *testing.T) {
	s := newTestOrchStore(t)
	ctx := context.Background()
	count := 0
	send := func(context.Context) (string, error) {
		count++
		return "turn", nil
	}
	r, err := s.runDelivery(ctx, "ot_1", "once", "messages", "a", func(c context.Context) (string, error) {
		if _, err := s.runDelivery(ctx, "ot_1", "once", "messages", "a", send); err == nil {
			t.Fatal("pending command was replayed")
		}
		return send(c)
	})
	if err != nil || r.State != "sent" {
		t.Fatalf("initial send: %+v %v", r, err)
	}
	if again, err := s.runDelivery(ctx, "ot_1", "once", "messages", "a", send); err != nil || again != r {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if _, err := s.runDelivery(ctx, "ot_1", "once", "messages", "b", send); err == nil || count != 1 {
		t.Fatalf("payload mismatch: calls=%d err=%v", count, err)
	}
}

func TestQueueFinalWriteFailureBlocksResend(t *testing.T) {
	s := newTestOrchStore(t)
	d := &fakeQDriven{st: "running"}
	q := testQueue(t, s, d, &fakeQWatched{})
	in := queueAdd{Text: "one", CommandID: "single"}
	it := mustAdd(t, q, "ot_1", in)
	q.kicks.Wait()
	if _, err := s.db.Exec(`CREATE TRIGGER fail_sent BEFORE DELETE ON queue BEGIN SELECT RAISE(ABORT,'lost write'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.SendNow("ot_1", it.ID); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("expected uncertain outcome, got %v", err)
	}
	v, err := q.View("ot_1", "")
	if err != nil || len(v.Receipts) != 1 || v.Receipts[0].State != "unknown" || len(v.Items) != 1 || !v.Items[0].Uncertain {
		t.Fatalf("uncertain receipt missing: %+v %v", v, err)
	}
	if _, _, err := q.SendNow("ot_1", it.ID); err == nil {
		t.Fatal("uncertain send repeated")
	}
	if _, err := q.Add("ot_1", in); err == nil || len(d.got()) != 1 {
		t.Fatalf("command repeated: %v %v", d.got(), err)
	}
}

func TestCursorDeliveryOneOwnerAfterLostReply(t *testing.T) {
	dir := wave4ShortTempDir(t, "am-owner-")
	t.Setenv("CURSOR_DESKTOP_BRIDGE_DIR", dir)
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	var count atomic.Int32
	for _, name := range []string{"owner", "other"} {
		path := filepath.Join(dir, name+".sock")
		startMockDesktopBridge(t, path, "test-token", []cursorBridgeThread{{ID: name}}, func(req mockBridgeSendCall) (int, map[string]any) {
			count.Add(1)
			if name != "owner" {
				t.Error("wrong Cursor owner")
			}
			return 200, map[string]any{"status": "timeout"}
		})
		writeBridgeDescriptor(t, dir, name+".json", map[string]any{
			"protocolVersion": 1, "pid": os.Getpid(), "socketPath": path, "token": "test-token", "appName": "Cursor",
		})
	}
	if _, code, err := cursorSendWithMode("owner", "one", ""); err == nil || code != 502 || count.Load() != 1 {
		t.Fatalf("calls=%d code=%d err=%v", count.Load(), code, err)
	}
}

func TestCodexDeliveryLostQueueReply(t *testing.T) {
	for _, scenario := range []string{"timeout", "disconnect"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("WAVE4_DROP_QUEUE_REPLY", scenario)
			e, logPath := newWave4CodexEnv(t)
			e.m.queue = testQueue(t, e.store, &fakeQDriven{st: "running"}, &fakeQWatched{})
			th := e.create("hello")
			e.waitRunEnd()
			drv, err := e.m.driver(th.ID)
			if err != nil {
				t.Fatal(err)
			}
			d := drv.(*codexDriver)
			d.mu.Lock()
			d.runID = "active"
			d.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			mode, err := e.m.FollowUp(ctx, th.ID, "next", nil)
			if scenario == "timeout" && (err != nil || mode != "queued") {
				t.Fatalf("accepted message not reconciled: %s %v", mode, err)
			}
			if scenario == "disconnect" && err == nil {
				t.Fatal("disconnect reported as success")
			}
			items, err := e.m.queue.List(th.ID)
			if err != nil || len(items) != 0 {
				t.Fatalf("daemon fallback: %+v %v", items, err)
			}
			var nativeID string
			if err := e.store.db.QueryRow(`SELECT native_id FROM delivery_receipts WHERE thread_id=?`, th.ID).Scan(&nativeID); err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(logPath)
			if err != nil || nativeID == "" || !strings.Contains(string(log), nativeID) || strings.Count(string(log), "thread/queue/add ") != 1 {
				t.Fatalf("expected one submission with persisted client ID: %v", err)
			}
		})
	}
}
