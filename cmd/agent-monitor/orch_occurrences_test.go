package main

import (
	"os"
	"testing"
	"time"
)

func TestScheduleOccurrenceCrashRecovery(t *testing.T) {
	e := newOrchEnv(t)
	now := time.Now()
	for _, exists := range []bool{false, true} {
		s := OSchedule{ID: orchID("sch_"), Cron: "* * * * *", Enabled: true, NextRunAt: now.Add(-time.Minute).UnixMilli()}
		s.reserveOccurrence(s.NextRunAt, now.UnixMilli(), false)
		o := s.pendingOccurrence()
		if exists {
			putTestThread(t, e.m.store, &OThread{ID: o.ThreadID, Kind: "driven", Agent: "codex", Status: "idle", ScheduleID: s.ID})
		}
		if err := e.m.saveSchedules([]OSchedule{s}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.m.RunScheduleNow(s.ID); err == nil {
			t.Fatal("manual replay before reconciliation")
		}
		e.m.scheduleTick(now)
		e.m.scheduleTick(now.Add(2 * time.Minute))
		got := e.schedule(s.ID)
		if got.Enabled || got.LastError == "" || len(got.Occurrences) != 1 || got.Occurrences[0].ID != o.ID {
			t.Fatalf("lost occurrence: %+v", got)
		}
		if exists {
			if got.LastThreadID != o.ThreadID || got.Occurrences[0].Status != "recovered" {
				t.Fatal(got)
			}
		} else if got.Occurrences[0].Status != "unconfirmed" {
			t.Fatal(got)
		}
	}
}

func TestScheduleSaveFailureStopsLaunch(t *testing.T) {
	e := newOrchEnv(t)
	tpl, err := e.m.SaveTemplate("", OTemplate{Name: "Check", Agent: "codex", Sandbox: "read-only", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.m.SaveSchedule("", OSchedule{TemplateID: tpl.ID, Cwd: e.cwd, Cron: "* * * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e.setNext(s.ID, now.Add(-time.Minute))
	info, err := os.Stat(e.m.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.m.stateDir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(e.m.stateDir, info.Mode().Perm())
	e.m.scheduleTick(now)
	if _, _, err := e.m.RunScheduleNow(s.ID); err == nil {
		t.Fatal("manual launch without reservation")
	}
	if n := len(e.scheduledThreads(s.ID)); n != 0 {
		t.Fatalf("launched %d threads despite save failure", n)
	}
	if err := os.Chmod(e.m.stateDir, info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	e.m.scheduleTick(now)
	got := e.schedule(s.ID)
	if len(got.Occurrences) != 1 || got.Occurrences[0].Status != "launched" || got.LastThreadID == "" || got.LastThreadID != got.Occurrences[0].ThreadID {
		t.Fatalf("retry: %+v", got)
	}
}
