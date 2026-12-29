package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// boxHost fakes a Claude Code terminal: an input box that typed text may or may not reach.
type boxHost struct {
	mu       sync.Mutex
	drawn    bool   // the input box is on screen
	echo     bool   // typed text shows in the box
	box      string // the box text
	failRead bool   // screen reads fail
	inputs   []string
	keys     []string
	onExit   func() // run when "/exit" is entered
	codex    bool   // draw Codex's input box
	newlines int    // this many Enters add a new line instead of sending (Codex paste burst)
	cover    bool   // a menu covers the box right after the first input
	raw      string // a fixed screen, when set
}

func (b *boxHost) screen() string {
	if b.raw != "" {
		return b.raw
	}
	if b.codex {
		if !b.drawn {
			return "› 1. Trust and continue\n  2. Back\n  enter continue · esc back"
		}
		line := b.box
		if line == "" {
			line = "Ask Codex to do anything"
		}
		return "› earlier prompt\n\n• Done\n\n› " + line + "\n\n  gpt · Context 100% left\n  ? for shortcuts"
	}
	if !b.drawn {
		return " ▐▛███▜▌   Claude Code\n starting…"
	}
	rule := strings.Repeat("─", 60)
	line := b.box
	if line == "" {
		line = `Try "edit host.go to…"`
	}
	return " Claude Code\n" + rule + "\n❯ " + line + "\n" + rule + "\n  ⏵⏵ auto mode on"
}

func (b *boxHost) handle(req hostRequest) hostResponse {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch req.Op {
	case "ping":
		return hostResponse{OK: true, OutBytes: 4096, IdleMs: 5000}
	case "size":
		return hostResponse{OK: true, Cols: 100, Rows: 30}
	case "screen":
		if b.failRead {
			return hostResponse{Error: "read failed"}
		}
		return hostResponse{OK: true, Text: b.screen()}
	case "input":
		b.inputs = append(b.inputs, req.Data)
		if b.echo {
			b.box += req.Data
		}
		if b.cover {
			b.cover, b.drawn = false, false
		}
		return hostResponse{OK: true}
	case "keys":
		for _, k := range req.Keys {
			b.keys = append(b.keys, k)
			if k == "Enter" {
				if strings.TrimSpace(b.box) == "/exit" && b.onExit != nil {
					b.onExit()
				}
				if b.newlines > 0 {
					b.newlines--
					b.box += "\n"
					continue
				}
				b.box = ""
			}
		}
		return hostResponse{OK: true}
	}
	return hostResponse{Error: "unknown op"}
}

func (b *boxHost) got() ([]string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.inputs...), append([]string(nil), b.keys...)
}

// serveBoxHost registers a host backed by b, with agentPid as its agent, and links it to session sid.
func serveBoxHost(t *testing.T, b *boxHost, agentPid int, sid string) *HostInfo {
	t.Helper()
	id := newHostID()
	sock := shortTempDir(t) + "/" + id + ".sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req hostRequest
				_ = json.Unmarshal(line, &req)
				_ = json.NewEncoder(c).Encode(b.handle(req))
			}()
		}
	}()
	h, err := hostRegistry.Register(hostRegistration{HostID: id, Pid: os.Getpid(), AgentPid: agentPid, Agent: "claude", Cwd: "/tmp", Socket: sock})
	if err != nil {
		t.Fatal(err)
	}
	if sid != "" {
		hostRegistry.LinkFromHook(id, ToolClaude, sid, 0)
	}
	return h
}

func withBoxRegistry(t *testing.T) {
	t.Helper()
	prevHR, prevStore := hostRegistry, store
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	hostRegistry = NewHostRegistry(shortTempDir(t) + "/hosts.json")
	store = NewStore()
	prevPoll, prevTyped, prevCodexPause := hostReadyPoll, hostTypedWithin, cliCodexEnterPause
	hostReadyPoll, hostTypedWithin, cliCodexEnterPause = 20*time.Millisecond, 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		hostRegistry, store, hostReadyPoll, hostTypedWithin, cliCodexEnterPause = prevHR, prevStore, prevPoll, prevTyped, prevCodexPause
	})
}

func TestTypeFirstPromptWaitsForTheBox(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{echo: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	if done, err := typeFirstPrompt(h, "fix the build"); done || err != nil {
		t.Fatalf("no box yet: done %v err %v", done, err)
	}
	if in, _ := b.got(); len(in) != 0 {
		t.Fatalf("typed before the box: %v", in)
	}
	b.mu.Lock()
	b.drawn = true
	b.mu.Unlock()
	if done, err := typeFirstPrompt(h, "fix the build"); !done || err != nil {
		t.Fatalf("box drawn: done %v err %v", done, err)
	}
	in, keys := b.got()
	if len(in) != 1 || in[0] != "fix the build" || len(keys) != 1 || keys[0] != "Enter" {
		t.Fatalf("inputs %v keys %v", in, keys)
	}
}

func TestTypeFirstPromptCodexWaitsAndResendsEnter(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{codex: true, echo: true, newlines: 1}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h.Agent = "codex"
	if done, err := typeFirstPrompt(h, "fix the build"); done || err != nil {
		t.Fatalf("trust menu is not the input box: done %v err %v", done, err)
	}
	b.mu.Lock()
	b.drawn = true
	b.mu.Unlock()
	if done, err := typeFirstPrompt(h, "fix the build"); !done || err != nil {
		t.Fatalf("box drawn: done %v err %v", done, err)
	}
	in, keys := b.got()
	if len(in) != 1 || in[0] != "fix the build" || len(keys) != 2 {
		t.Fatalf("want one input and a second Enter: inputs %v keys %v", in, keys)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.box != "" {
		t.Fatalf("prompt not sent: box %q", b.box)
	}
}

func TestTypeFirstPromptCodexMenuCoversTheBox(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{codex: true, drawn: true, echo: true, cover: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h.Agent = "codex"
	if done, err := typeFirstPrompt(h, "fix the build"); done || err != nil {
		t.Fatalf("covered box: done %v err %v, want a later try", done, err)
	}
	b.mu.Lock()
	b.drawn = true // the menu closed and the box kept the text
	b.mu.Unlock()
	if done, err := typeFirstPrompt(h, "fix the build"); !done || err != nil {
		t.Fatalf("box back: done %v err %v", done, err)
	}
	if in, keys := b.got(); len(in) != 1 || len(keys) != 1 {
		t.Fatalf("typed twice or no Enter: inputs %v keys %v", in, keys)
	}
}

func TestCodexComposer(t *testing.T) {
	if got := codexComposer(screenFixture(t, "codex-draft.txt")); got != "line one\nline two" {
		t.Fatalf("draft: %q", got)
	}
	if got := codexComposer(screenFixture(t, "codex-idle.txt")); got != "Ask Codex to do anything" {
		t.Fatalf("idle: %q", got)
	}
	for _, f := range []string{"codex-0.169-trust.txt", "codex-0.169-update.txt"} {
		if got := codexComposer(screenFixture(t, f)); got != "" {
			t.Fatalf("%s: menu read as the input box: %q", f, got)
		}
	}
}

func TestTypeFirstPromptNeedsProofAndNeverTypesTwice(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{drawn: true, echo: false} // keys lost: the box keeps its placeholder
	h := serveBoxHost(t, b, os.Getpid(), "")
	done, err := typeFirstPrompt(h, "fix the build")
	if !done || err == nil {
		t.Fatalf("lost keys: done %v err %v, want done with an error", done, err)
	}
	in, keys := b.got()
	if len(in) != 1 || len(keys) != 0 {
		t.Fatalf("lost keys must not retype or press Enter: inputs %v keys %v", in, keys)
	}
}

func TestTypeFirstPromptFailedReadIsNoProof(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{drawn: true, echo: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	b.mu.Lock()
	b.failRead = true
	b.mu.Unlock()
	if done, _ := typeFirstPrompt(h, "fix the build"); done {
		t.Fatal("a failed read counted as a drawn box")
	}
	if _, keys := b.got(); len(keys) != 0 {
		t.Fatalf("Enter pressed without proof: %v", keys)
	}
}

func agentProc(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

func TestEndSessionRefusesADraft(t *testing.T) {
	withBoxRegistry(t)
	p := agentProc(t)
	b := &boxHost{drawn: true, box: "delete the old migration"}
	serveBoxHost(t, b, p.Process.Pid, "s-draft")
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "s-draft", State: StateAwaitingInput, HasState: true})
	if _, code, err := endSession("claude:s-draft"); code != statusRefused || err == nil {
		t.Fatalf("code %d err %v", code, err)
	}
	if in, keys := b.got(); len(in) != 0 || len(keys) != 0 {
		t.Fatalf("typed into a draft: inputs %v keys %v", in, keys)
	}
}

func TestEndSessionExitsTheAgent(t *testing.T) {
	withBoxRegistry(t)
	prevInt := sessionInterrupt
	sessionInterrupt = 10 * time.Millisecond
	t.Cleanup(func() { sessionInterrupt = prevInt })
	p := agentProc(t)
	b := &boxHost{drawn: true, echo: true, onExit: func() { _ = p.Process.Kill() }}
	serveBoxHost(t, b, p.Process.Pid, "s-run")
	store.Upsert(UpsertInput{Tool: ToolClaude, SessionID: "s-run", State: StateRunning, HasState: true})
	ended, code, err := endSession("claude:s-run")
	if err != nil || code != 200 || !ended {
		t.Fatalf("ended %v code %d err %v", ended, code, err)
	}
	in, keys := b.got()
	if len(in) != 1 || in[0] != "/exit" || len(keys) < 2 || keys[0] != "Escape" || keys[len(keys)-1] != "Enter" {
		t.Fatalf("inputs %v keys %v, want Escape, /exit, Enter", in, keys)
	}
	if st := store.Get("claude:s-run").State; st != StateCompleted {
		t.Fatalf("state %s, want completed", st)
	}
}

// Claude Code gets a multi-line text typed, with "\" Enter per line break: a paste would reach the model as pasted content.
func TestHostSendTextTypesLinesForClaude(t *testing.T) {
	withBoxRegistry(t)
	prev, prevPause := pasteSettle, typePause
	pasteSettle, typePause = time.Millisecond, time.Millisecond
	t.Cleanup(func() { pasteSettle, typePause = prev, prevPause })
	b := &boxHost{drawn: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	long := "look at these\n\n- /a.png\n- /b.png"
	if err := hostSendText(h, long, true); err != nil {
		t.Fatal(err)
	}
	if err := hostSendText(h, "short", false); err != nil {
		t.Fatal(err)
	}
	in, keys := b.got()
	want := []string{"look at these", "\\", "\\", "- /a.png", "\\", "- /b.png", "short"}
	if !slices.Equal(in, want) || len(keys) != 4 {
		t.Fatalf("inputs %q keys %v", in, keys)
	}
}

// A host in a tmux pane is read through tmux, which renders every escape; the helper's copy is the fallback.
func TestTargetCapturePrefersTmuxForHost(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{drawn: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	if _, err := hostRegistry.Register(hostRegistration{HostID: h.HostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "claude", Cwd: "/tmp", Socket: h.Socket, TmuxPane: "%77"}); err != nil {
		t.Fatal(err)
	}
	prev := tmuxCaptureFn
	t.Cleanup(func() { tmuxCaptureFn = prev })
	tmuxCaptureFn = func(p string, _ int, _ bool) (string, error) { return "from tmux " + p, nil }
	if s, _ := targetCapture(hostTargetPrefix+h.HostID, 40, true); s != "from tmux %77" {
		t.Fatalf("got %q", s)
	}
	tmuxCaptureFn = func(string, int, bool) (string, error) { return "", errors.New("no pane") }
	if s, _ := targetCapture(hostTargetPrefix+h.HostID, 40, true); !strings.Contains(s, "Claude Code") {
		t.Fatalf("fallback got %q", s)
	}
}

func TestNeedsYouHostMenuAnswered(t *testing.T) {
	withBoxRegistry(t)
	b := &boxHost{raw: screenFixture(t, "opencode-1.2-question.txt")}
	h := serveBoxHost(t, b, os.Getpid(), "")
	items := needsYouHosts()
	if len(items) != 1 || items[0].Menu == nil || len(items[0].Menu.Options) != 4 || items[0].SessionID != "host:"+h.HostID || items[0].PromptKey == "" {
		t.Fatalf("items %+v", items)
	}
	if code, err := answerPrompt(items[0].SessionID, "option", items[0].PromptKey, "option2"); err != nil {
		t.Fatalf("answer: %d %v", code, err)
	}
	in, keys := b.got()
	if len(in) != 0 || strings.Join(keys, ",") != "2,Enter" {
		t.Fatalf("inputs %v keys %v", in, keys)
	}
	if len(needsYouHosts()) != 0 {
		t.Fatal("an answered host card came back at once")
	}
}

func TestTypeFirstPromptPrefersTmuxCaptureOverLossyHostScreen(t *testing.T) {
	withBoxRegistry(t)
	// Lossy helper screen drops the blank separator and footer; tmux capture preserves them.
	b := &boxHost{codex: true, drawn: true, echo: true, raw: "  >_ OpenAI Codex (v0.178.0)\n› "}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h, err := hostRegistry.Register(hostRegistration{
		HostID: h.HostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp", Socket: h.Socket, TmuxPane: "%58",
	})
	if err != nil {
		t.Fatal(err)
	}
	prevCap := tmuxCaptureFn
	t.Cleanup(func() { tmuxCaptureFn = prevCap })
	tmuxCaptures := 0
	tmuxCaptureFn = func(pane string, lines int, plain bool) (string, error) {
		if pane != "%58" || lines != 0 || !plain {
			t.Fatalf("unexpected tmux capture args: pane=%q lines=%d plain=%v", pane, lines, plain)
		}
		tmuxCaptures++
		b.mu.Lock()
		txt := b.box
		b.mu.Unlock()
		return "  >_ OpenAI Codex (v0.178.0)\n\n› " + txt + "\n\n  gpt-5.4 · 100% left · /tmp\n", nil
	}
	if done, err := typeFirstPrompt(h, "fix the build"); !done || err != nil {
		t.Fatalf("typeFirstPrompt failed: done=%v err=%v", done, err)
	}
	if tmuxCaptures == 0 {
		t.Fatal("expected tmux capture to be used")
	}
	in, keys := b.got()
	if len(in) != 1 || in[0] != "fix the build" || len(keys) != 1 || keys[0] != "Enter" {
		t.Fatalf("inputs=%v keys=%v", in, keys)
	}
}

func TestCodexEmptyComposerReadyWithoutDraft(t *testing.T) {
	withBoxRegistry(t)
	emptyScr := "  >_ OpenAI Codex (v0.178.0)\n     ~/repo\n\n› \n\n  gpt-5.4 · 100% left · ~/repo\n  ? for shortcuts\n"
	text, ready := codexComposerState(emptyScr)
	if !ready || text != "" {
		t.Fatalf("codexComposerState(empty) = (%q, %v), want (\"\", true)", text, ready)
	}
	if got := codexComposer(emptyScr); got != "" {
		t.Fatalf("codexComposer(empty) = %q, want empty", got)
	}
	if got := draftOfFor(ToolCodex, emptyScr); got != "" {
		t.Fatalf("draftOfFor(empty) = %q, want empty", got)
	}
	if boxDraftFor(ToolCodex, emptyScr) {
		t.Fatal("boxDraftFor treated empty Codex box as user draft")
	}
	if ph := watchedPhaseOf(&Session{Tool: ToolCodex}, true, emptyScr); ph != "ready" {
		t.Fatalf("watchedPhaseOf(empty Codex box) = %q, want ready", ph)
	}
	_, f := setupCLITest(t)
	f.sess = &Session{Tool: ToolCodex, State: StateAwaitingInput}
	f.screens = []string{emptyScr}
	if v, _, err := cliQueueView("codex:"+testCodexSID, false); err != nil || v.Draft != "" {
		t.Fatalf("cliQueueView(empty Codex box) draft=%q err=%v", v.Draft, err)
	}

	// Scrollback prompt above assistant output without a bottom composer is not ready.
	historyOnly := "› earlier prompt\n\n• Working on it...\n"
	if txt, rdy := codexComposerState(historyOnly); rdy || txt != "" {
		t.Fatalf("history-only screen read as composer: (%q, %v)", txt, rdy)
	}

	// Empty Codex box is accepted as ready by typeFirstPrompt and submits cleanly.
	b := &boxHost{codex: true, drawn: true, echo: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h, err := hostRegistry.Register(hostRegistration{
		HostID: h.HostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp", Socket: h.Socket, TmuxPane: "%59",
	})
	if err != nil {
		t.Fatal(err)
	}
	prevCap := tmuxCaptureFn
	t.Cleanup(func() { tmuxCaptureFn = prevCap })
	tmuxCaptureFn = func(string, int, bool) (string, error) {
		b.mu.Lock()
		txt := b.box
		b.mu.Unlock()
		return "  >_ OpenAI Codex (v0.178.0)\n\n› " + txt + "\n\n  gpt-5.4 · 100% left\n", nil
	}
	if done, err := typeFirstPrompt(h, "do"); !done || err != nil {
		t.Fatalf("typeFirstPrompt on empty Codex box: done=%v err=%v", done, err)
	}
	if in, keys := b.got(); len(in) != 1 || in[0] != "do" || len(keys) != 1 || keys[0] != "Enter" {
		t.Fatalf("inputs=%v keys=%v", in, keys)
	}
}

func TestCodexMultilineDraftAndAskCodexPrompt(t *testing.T) {
	withBoxRegistry(t)
	// Multiline draft with internal blank line and indented bullets stays visible to draft guards.
	multi := "› Review this change\n\n  • Check concurrency\n  • Check retries\n\n  gpt-5.4 · 90% left\n"
	text, ready := codexComposerState(multi)
	if !ready || !strings.Contains(text, "Review this change") || !strings.Contains(text, "Check retries") {
		t.Fatalf("multiline draft lost: (%q, %v)", text, ready)
	}
	if got := draftOfFor(ToolCodex, multi); !strings.Contains(got, "Check concurrency") {
		t.Fatalf("draftOfFor dropped multiline draft: %q", got)
	}
	// Six-line wrapped footer still detects an empty composer.
	sixFooter := "› \n\n  line 1\n  line 2\n  line 3\n  line 4\n  line 5\n  line 6\n"
	if txt, rdy := codexComposerState(sixFooter); !rdy || txt != "" {
		t.Fatalf("6-line footer empty box = (%q, %v), want (\"\", true)", txt, rdy)
	}
	// Flush-left assistant output between earlier prompt and footer is not a composer.
	historyFooter := "› earlier prompt\n\n• Done\n\n  footer\n"
	if txt, rdy := codexComposerState(historyFooter); rdy || txt != "" {
		t.Fatalf("history above assistant bullet read as composer: (%q, %v)", txt, rdy)
	}

	// Real prompt starting with "Ask Codex " must not be suppressed as placeholder text.
	b := &boxHost{codex: true, drawn: true, echo: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h, err := hostRegistry.Register(hostRegistration{
		HostID: h.HostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp", Socket: h.Socket, TmuxPane: "%60",
	})
	if err != nil {
		t.Fatal(err)
	}
	prevCap := tmuxCaptureFn
	t.Cleanup(func() { tmuxCaptureFn = prevCap })
	tmuxCaptureFn = func(string, int, bool) (string, error) {
		b.mu.Lock()
		txt := b.box
		b.mu.Unlock()
		if txt == "" {
			txt = "Ask Codex to do anything"
		}
		return "  >_ OpenAI Codex (v0.178.0)\n\n› " + txt + "\n\n  gpt-5.4 · 100% left\n", nil
	}
	prompt := "Ask Codex to review the payment changes"
	if done, err := typeFirstPrompt(h, prompt); !done || err != nil {
		t.Fatalf("typeFirstPrompt(%q): done=%v err=%v", prompt, done, err)
	}
	if in, keys := b.got(); len(in) != 1 || in[0] != prompt || len(keys) != 1 || keys[0] != "Enter" {
		t.Fatalf("inputs=%v keys=%v", in, keys)
	}
}

func TestCodexRuledComposerAndStatusLine(t *testing.T) {
	withBoxRegistry(t)
	rule := strings.Repeat("─", 80)
	footer := "  01a2c0ab-2123-7203-b323-3dc4b1679706 · GPT-6.3-Astra medium · ~/repo · Ready · 0.178.0\n  Standard · 01a2c0ab-2123-7203-b323-3dc4b1679706\n  ← for agents · ? for shortcuts\n"
	idle := "  >_ OpenAI Codex (v0.178.0)\n     ~/repo\n\n" + rule + "\n› Ask Codex to do anything\n" + rule + "\n" + footer

	text, ready := codexComposerState(idle)
	if !ready || text != "Ask Codex to do anything" {
		t.Fatalf("codexComposerState(ruled idle) = (%q, %v), want (%q, true)", text, ready, "Ask Codex to do anything")
	}
	if boxDraftFor(ToolCodex, idle) {
		t.Fatal("boxDraftFor treated ruled placeholder as user draft")
	}
	st := codexStatusLine(idle)
	if len(st) != 3 || strings.HasPrefix(st[0], "─") {
		t.Fatalf("codexStatusLine(ruled idle) = %q, want 3 footer lines without rule", st)
	}

	multi := rule + "\n› Review this change\n\n  • Check concurrency\n" + rule + "\n" + footer
	mtext, mready := codexComposerState(multi)
	if !mready || !strings.Contains(mtext, "Review this change") || !strings.Contains(mtext, "Check concurrency") {
		t.Fatalf("codexComposerState(ruled multiline) = (%q, %v)", mtext, mready)
	}

	// History prompt above a single markdown rule without a top composer rule is not ready.
	unframed := "› previous request\n" + rule + "\nSome output below\n"
	if utxt, urdy := codexComposerState(unframed); urdy || utxt != "" {
		t.Fatalf("unframed history above rule read as composer: (%q, %v)", utxt, urdy)
	}

	b := &boxHost{codex: true, drawn: true, echo: true}
	h := serveBoxHost(t, b, os.Getpid(), "")
	h, err := hostRegistry.Register(hostRegistration{
		HostID: h.HostID, Pid: os.Getpid(), AgentPid: os.Getpid(), Agent: "codex", Cwd: "/tmp", Socket: h.Socket, TmuxPane: "%61",
	})
	if err != nil {
		t.Fatal(err)
	}
	prevCap := tmuxCaptureFn
	t.Cleanup(func() { tmuxCaptureFn = prevCap })
	tmuxCaptureFn = func(string, int, bool) (string, error) {
		b.mu.Lock()
		txt := b.box
		b.mu.Unlock()
		if txt == "" {
			txt = "Ask Codex to do anything"
		}
		return "  >_ OpenAI Codex (v0.178.0)\n\n" + rule + "\n› " + txt + "\n" + rule + "\n" + footer, nil
	}
	if done, err := typeFirstPrompt(h, "fix the ruled composer"); !done || err != nil {
		t.Fatalf("typeFirstPrompt on ruled Codex box: done=%v err=%v", done, err)
	}
	if in, keys := b.got(); len(in) != 1 || in[0] != "fix the ruled composer" || len(keys) != 1 || keys[0] != "Enter" {
		t.Fatalf("inputs=%v keys=%v", in, keys)
	}
}
