package main

import (
	"os"
	"testing"
)

func TestRestoredInputPhase(t *testing.T) {
	sr, _ := setupResumeTestEnv(t, bootIdentity{})
	id, f := setupCLITest(t)
	_, raw := splitAgentID(id)
	it := ResumeJobItem{AgentID: id, SessionID: raw, Tool: ToolClaude, HostID: "h1", Status: ResumeItemStarted, StartedAt: 10}
	sr.state.LastBootRun = &ResumeJob{Items: []ResumeJobItem{it}}
	h := &HostInfo{Pid: os.Getpid(), HostID: "h1", Agent: "claude", AgentID: id, SessionID: raw, Tool: ToolClaude}
	hostRegistry.hosts[h.HostID] = h
	f.screens = []string{scrQueued}
	out, err := cliSendMode(id, "next", "queue")
	if err != nil || !out.Queued || len(f.typed) != 1 {
		t.Fatalf("busy follow-up: %+v %v %v", out, err, f.typed)
	}
	if got := watchedInputPhase(id, f.tgt, scrQueued, &Session{State: StateAwaitingPermission}); got != "prompt" {
		t.Fatalf("permission with busy indicator: %s", got)
	}
	if got := watchedInputPhase(id, f.tgt, scrPrompt, nil); got == "ready" || got == "busy" {
		t.Fatalf("permission accepted: %s", got)
	}
	h.SessionID, h.AgentID = "new", "claude:new"
	if watchedInputPhase(id, f.tgt, scrIdle, nil) != "off" || watchedInputPhase(h.AgentID, f.tgt, scrIdle, nil) != "ready" {
		t.Fatal("only the new linked session should accept input after clear")
	}
	reg := PaneRegistration{AgentID: id, Tool: ToolClaude, SessionID: raw, PaneID: "%5", RegisteredAt: 11}
	paneRegistry.Register(&reg)
	if watchedInputPhase(id, "%5", scrIdle, nil) != "off" {
		t.Fatal("live restore host still owns the terminal")
	}
	delete(hostRegistry.hosts, h.HostID)
	if watchedInputPhase(id, "%5", scrIdle, nil) != "ready" || watchedInputPhase(id, "%6", scrIdle, nil) != "off" {
		t.Fatal("expected only the registered replacement pane")
	}
}

func TestRestoredOtherComposers(t *testing.T) {
	for tool, screen := range map[Tool]string{
		ToolOpencode: "Ask anything...\n  Build   tab agents  ctrl+p commands",
		ToolPi:       cliRule + "\n\n" + cliRule + "\n~/work",
	} {
		h := &HostInfo{HostID: "h", SessionID: "id", Tool: tool, Agent: string(tool)}
		it := ResumeJobItem{HostID: "h", SessionID: "id", Tool: tool}
		if resumeReadiness(it, h, screen, true) != "ready" || resumeReadiness(it, h, "Loading", true) == "ready" {
			t.Fatalf("incorrect composer detection for %s", tool)
		}
	}
}
