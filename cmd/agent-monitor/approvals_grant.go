package main

import (
	"sync"
	"time"
)

// Session windows: "allow this session for N minutes" answers that session's later low and medium permission requests.

const grantMaxMin = 30

var sessionGrants = struct {
	sync.Mutex
	m map[string]int64 // agent|session -> until (ms)
}{m: map[string]int64{}}

func grantKey(agent, session string) string { return agent + "|" + session }

func setSessionGrant(agent, session string, minutes int, now time.Time) int64 {
	until := now.Add(time.Duration(minutes) * time.Minute).UnixMilli()
	sessionGrants.Lock()
	defer sessionGrants.Unlock()
	if minutes <= 0 {
		delete(sessionGrants.m, grantKey(agent, session))
		return 0
	}
	sessionGrants.m[grantKey(agent, session)] = until
	return until
}

// sessionGrantUntil returns when the session's window ends, 0 when none is open.
func sessionGrantUntil(agent, session string, now int64) int64 {
	if session == "" {
		return 0
	}
	sessionGrants.Lock()
	defer sessionGrants.Unlock()
	u := sessionGrants.m[grantKey(agent, session)]
	if u <= now {
		delete(sessionGrants.m, grantKey(agent, session))
		return 0
	}
	return u
}

// grantCovers: a window never answers a question, a plan, a high-risk call or a read-only workspace.
func grantCovers(a *Approval) bool {
	return a.Kind == "permission" && a.Risk != "high" && !a.noAutoAllow
}

// grantDecision allows a request inside an open window and records it; nil means no window applies.
func (s *ApprovalStore) grantDecision(a *Approval) *approvalDecision {
	if !grantCovers(a) || sessionGrantUntil(a.Agent, a.SessionID, time.Now().UnixMilli()) == 0 {
		return nil
	}
	a.State, a.DecidedBy = "auto-allowed", "session-window"
	s.recordFinal(a)
	return &approvalDecision{Behavior: "allow"}
}

// allowCoveredPending answers the session's other waiting requests that the new window covers.
func (s *ApprovalStore) allowCoveredPending(agent, session, by string) {
	s.mu.Lock()
	var ids []string
	for id, p := range s.pending {
		if p.a.Agent == agent && p.a.SessionID == session && grantCovers(p.a) {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.finish(id, "allowed", by, "", &approvalDecision{Behavior: "allow"})
	}
}

// activeGrants lists open windows for the approvals list.
func activeGrants(now int64) []map[string]any {
	sessionGrants.Lock()
	defer sessionGrants.Unlock()
	out := []map[string]any{}
	for k, u := range sessionGrants.m {
		if u <= now {
			delete(sessionGrants.m, k)
			continue
		}
		for i := 0; i < len(k); i++ {
			if k[i] == '|' {
				out = append(out, map[string]any{"agent": k[:i], "sessionId": k[i+1:], "until": u})
				break
			}
		}
	}
	return out
}
