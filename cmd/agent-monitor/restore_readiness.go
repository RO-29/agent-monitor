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
	if detectStartPrompt(screen, h.Agent) != nil || panePromptOpen(screen) || reTUIBusy.MatchString(lastLines(screen, 12)) {
		return "connected"
	}
	switch h.Tool {
	case ToolCodex:
		if _, drawn := codexComposerState(screen); drawn {
			return "ready"
		}
	case ToolClaude:
		if strings.Contains(cliInputBox(screen), "❯") {
			return "ready"
		}
	case ToolCursor, ToolCursorAgent:
		if cursorInputLine(screen) {
			return "ready"
		}
	}
	return "connected"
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

func restoreAllowsInput(session, hostID, screen string) bool {
	if sessionRestore == nil {
		return true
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
		return true
	}
	if hostRegistry == nil {
		return false
	}
	if hostID != found.HostID {
		if hostRegistry.Get(found.HostID) != nil || hostID == "" {
			return false
		}
		replacement := hostRegistry.Get(hostID)
		if replacement == nil || replacement.RegisteredAt < found.StartedAt {
			return false
		}
		found.HostID = hostID
	}
	return resumeReadiness(*found, hostRegistry.Get(hostID), screen, true) == "ready"
}
