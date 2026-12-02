package main

import "testing"

func fakeEnv(sent *[]string) monitorEnv {
	return monitorEnv{
		sessions: func() []*Session {
			return []*Session{
				{ID: "a", State: StateAwaitingInput, LastActivityAt: 1_000_000 - 20*60_000},
				{ID: "b", State: StateRunning, LastActivityAt: 0},
			}
		},
		spendSince: func(since int64) float64 { return 12.5 },
		errorSpans: func(since int64) int { return 7 },
		threads: func() []OThread {
			return []OThread{{Title: "t1", Status: "running", UpdatedAt: 1_000_000 - 30*60_000}, {Title: "t2", Status: "done", UpdatedAt: 0}}
		},
		notify: func(kind, title, body string) { *sent = append(*sent, kind+"|"+title) },
	}
}

func TestEvalUserMonitorKinds(t *testing.T) {
	var sent []string
	env := fakeEnv(&sent)
	now := int64(1_000_000)
	cases := []struct {
		m    UserMonitor
		want bool
	}{
		{UserMonitor{Kind: "spend", Params: map[string]float64{"usd": 10, "windowMin": 60}}, true},
		{UserMonitor{Kind: "spend", Params: map[string]float64{"usd": 20, "windowMin": 60}}, false},
		{UserMonitor{Kind: "stuck", Params: map[string]float64{"minutes": 10}}, true},
		{UserMonitor{Kind: "stuck", Params: map[string]float64{"minutes": 30}}, false},
		{UserMonitor{Kind: "errors", Params: map[string]float64{"count": 5, "windowMin": 30}}, true},
		{UserMonitor{Kind: "errors", Params: map[string]float64{"count": 7, "windowMin": 30}}, false},
		{UserMonitor{Kind: "idle-agent", Params: map[string]float64{"minutes": 20}}, true},
		{UserMonitor{Kind: "idle-agent", Params: map[string]float64{"minutes": 45}}, false},
	}
	for i, c := range cases {
		if got, msg := evalUserMonitor(c.m, env, now); got != c.want || msg == "" {
			t.Errorf("case %d (%s): got %v %q, want %v", i, c.m.Kind, got, msg, c.want)
		}
	}
}

func TestUserMonitorFireOnce(t *testing.T) {
	s := newUserMonitorStore(t.TempDir())
	m, err := s.put(UserMonitor{Name: "e", Kind: "errors", Enabled: true, Params: map[string]float64{"count": 5, "windowMin": 30}})
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	env := fakeEnv(&sent)
	errs := 7
	env.errorSpans = func(int64) int { return errs }
	s.run(m, env, 1000)
	s.run(m, env, 2000)
	if len(sent) != 1 {
		t.Fatalf("want 1 notification, got %d", len(sent))
	}
	errs = 0
	s.run(m, env, 3000)
	errs = 9
	s.run(m, env, 4000)
	if len(sent) != 2 {
		t.Fatalf("want a second notification after recovery, got %d", len(sent))
	}
}

func TestUserMonitorMuteAndHistoryCap(t *testing.T) {
	s := newUserMonitorStore(t.TempDir())
	m, _ := s.put(UserMonitor{Name: "s", Kind: "spend", Enabled: true, Params: map[string]float64{"usd": 1, "windowMin": 5}})
	s.mute(m.ID, 10_000)
	m, _ = s.get(m.ID)
	var sent []string
	env := fakeEnv(&sent)
	s.run(m, env, 1000)
	if len(sent) != 0 {
		t.Fatal("muted monitor must not notify")
	}
	for i := 0; i < 60; i++ {
		s.run(m, env, 20_000+int64(i))
	}
	if len(sent) != 1 {
		t.Fatalf("want one notification after mute ends, got %d", len(sent))
	}
	if v := s.views(30_000); len(v) != 1 || len(v[0].History) != 50 {
		t.Fatalf("history cap: %+v", v)
	}
}

func TestValidateUserMonitor(t *testing.T) {
	s := newUserMonitorStore(t.TempDir())
	if _, err := s.put(UserMonitor{Name: "x", Kind: "nope"}); err == nil {
		t.Error("bad kind accepted")
	}
	if _, err := s.put(UserMonitor{Name: "x", Kind: "stuck", Params: map[string]float64{}}); err == nil {
		t.Error("missing param accepted")
	}
}
