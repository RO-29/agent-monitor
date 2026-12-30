package main

import (
	"strings"
	"sync"
	"time"
)

func resumeReadiness(it ResumeJobItem, h *HostInfo, screen string, responded bool) string {
	if it.HostID == "" {
		return "unverified"
	}
	if h == nil {
		return "launched"
	}
	if it.HostID != h.HostID || it.SessionID == "" || h.SessionID != it.SessionID || normalizeHostTool(it.Tool) != normalizeHostTool(h.Tool) || !responded {
		return "unverified"
	}
	if restoredComposerPhase(h.Tool, h.Agent, screen) == "ready" {
		return "ready"
	}
	return "connected"
}

func restoredComposerPhase(tool Tool, agent, screen string) string {
	if detectStartPrompt(screen, agent) != nil || panePromptOpen(screen) {
		return "prompt"
	}
	tail := strings.ToLower(lastLines(screen, 12))
	busy := reTUIBusy.MatchString(tail)
	drawn := false
	switch tool {
	case ToolCodex:
		_, drawn = codexComposerState(screen)
	case ToolClaude:
		drawn = strings.Contains(cliInputBox(screen), "❯")
	case ToolCursor, ToolCursorAgent:
		drawn = cursorInputLine(screen)
	case ToolOpencode:
		drawn = strings.Contains(tail, "ask anything") ||
			(strings.Contains(tail, "tab agents") && strings.Contains(tail, "commands"))
	case ToolPi:
		rules := 0
		for _, line := range strings.Split(tail, "\n") {
			if isBoxRule(strings.TrimSpace(line)) {
				rules++
			}
		}
		drawn = rules >= 2 && strings.TrimSpace(cliInputBox(tail)) == ""
	}
	if !drawn {
		return "off"
	}
	if busy {
		return "busy"
	}
	return "ready"
}

func refreshResumeReadiness(j *ResumeJob) {
	if j == nil || hostRegistry == nil {
		return
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i := range j.Items {
		it := &j.Items[i]
		if it.Status != ResumeItemStarted {
			continue
		}
		h := hostRegistry.Get(it.HostID)
		it.Readiness = resumeReadiness(*it, h, "", false)
		if h == nil {
			if it.EndedAt > 0 && time.Since(time.UnixMilli(it.EndedAt)) > 30*time.Second {
				it.Readiness = "unverified"
			}
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			res, err := hostCallWithin(h, hostRequest{Op: "screen", Lines: 40}, 100*time.Millisecond, 300*time.Millisecond)
			it.Readiness = resumeReadiness(*it, hostRegistry.Get(it.HostID), res.Text, err == nil)
		}()
	}
	wg.Wait()
}

func watchedInputPhase(session, target, screen string, s *Session) string {
	hostID, hosted := strings.CutPrefix(target, hostTargetPrefix)
	if !hosted {
		hostID = ""
	}
	if sessionRestore == nil {
		return watchedPhaseOf(s, true, screen)
	}
	sr := sessionRestore
	sr.mu.Lock()
	var found *ResumeJobItem
	for _, job := range []*ResumeJob{sr.activeJob, sr.state.LastRun, sr.state.LastBootRun} {
		if job == nil {
			continue
		}
		for _, it := range job.Items {
			if it.AgentID == session || (hostID != "" && it.HostID == hostID) {
				if it.Status != ResumeItemStarted || it.HostID == "" {
					continue
				}
				cp := it
				found = &cp
				break
			}
		}
		if found != nil {
			break
		}
	}
	sr.mu.Unlock()
	if found == nil {
		return watchedPhaseOf(s, true, screen)
	}
	if hostRegistry == nil || found.SessionID == "" {
		return "off"
	}
	if hostID != found.HostID && hostRegistry.Get(found.HostID) != nil {
		return "off"
	}
	agent := string(found.Tool)
	if hosted {
		h := hostRegistry.Get(hostID)
		if h == nil || normalizeHostTool(h.Tool) != normalizeHostTool(found.Tool) ||
			(hostID != found.HostID && h.RegisteredAt < found.StartedAt) {
			return "off"
		}
		// After /clear only the newly linked session may address the same host.
		if h.SessionID != found.SessionID {
			if h.SessionID == "" || session != h.AgentID || session != sid(h.Tool, h.SessionID) {
				return "off"
			}
		} else if _, raw := splitAgentID(session); raw != h.SessionID {
			return "off"
		}
		agent = h.Agent
	} else {
		if paneRegistry == nil {
			return "off"
		}
		reg := paneRegistry.Get(session)
		if reg == nil || reg.PaneID != target || reg.SessionID != found.SessionID ||
			normalizeHostTool(reg.Tool) != normalizeHostTool(found.Tool) || reg.RegisteredAt < found.StartedAt {
			return "off"
		}
	}
	if s != nil && s.State == StateAwaitingPermission {
		return "prompt"
	}
	return restoredComposerPhase(found.Tool, agent, screen)
}
