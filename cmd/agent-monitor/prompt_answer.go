package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// statusRefused is a refusal that leaves the request open (423); 409 means another surface or the terminal answered first.
// Clients keep the card and show the message for 423.
const statusRefused = http.StatusLocked

var rePromptEnd = regexp.MustCompile(`(?i)esc to cancel|enter to confirm|enter to select|enter continue · esc|enter confirm|enter submit|\((?:esc or n|n or esc|y)\)\s*$|switch to .+ mode\?|ready to build\?|clarifying questions|question\s+\d+\s+of\s+\d+|ready to proceed\?|^\s*[❯›]?\s*[1-9]\.\s`)

// promptKey fingerprints the open prompt: the lines up to its last choice or footer, so the status bar below does not count.
func promptKey(screen string) string {
	if !promptOrMenuOpen(screen) {
		return ""
	}
	lines := strings.Split(lastLines(screen, 40), "\n")
	end := -1
	for i, ln := range lines {
		if rePromptEnd.MatchString(ln) {
			end = i
		}
	}
	if end < 0 {
		return ""
	}
	// The ❯ cursor moves with the arrow keys; it is not a new prompt.
	sum := sha256.Sum256([]byte(compactText(strings.ReplaceAll(strings.Join(lines[max(0, end-20):end+1], "\n"), "❯", " "))))
	return hex.EncodeToString(sum[:6])
}

// promptAnswerKeys picks the keys for "yes" or "no" from the prompt itself; nil when it cannot tell.
func promptAnswerKeys(screen, answer string) []string {
	if claudePermOptions(screen) == nil && codexPermOptions(screen) == nil {
		if k := cursorDecisionKey(screen, answer); k != "" {
			return []string{k}
		}
	}
	if answer == "no" {
		return []string{"Escape"}
	}
	if o := claudePermOptions(screen); o != nil {
		return []string{strconv.Itoa(o[0].N)} // a digit selects at once
	}
	if o := codexPermOptions(screen); o != nil {
		if o[0].Key != "" && o[0].Key != "esc" {
			return []string{o[0].Key}
		}
		return []string{strconv.Itoa(o[0].N), "Enter"}
	}
	return cursorMenuKeys(screen, "Yes")
}

var (
	reCursorKeyRow  = regexp.MustCompile(`^\s*[▶→]?\s*\[([A-Za-z0-9])\]\s+(\S.*?)\s*$`)
	reCursorHintRow = regexp.MustCompile(`(?i)\((?:esc or )?(?:n|y)(?: or [a-z])*\)\s*$`)
)

// cursorDecisionKey is the key Cursor's decision surface takes at once: y runs or approves, n skips (Esc does too),
// and a "[a] Trust..." startup row takes its own letter. "" when the screen is not Cursor's.
func cursorDecisionKey(screen, answer string) string {
	lines := strings.Split(lastLines(screen, 24), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if !reCursorHintRow.MatchString(ln) {
			continue
		}
		if answer == "no" {
			return "n"
		}
		return "y"
	}
	for _, ln := range lines {
		m := reCursorKeyRow.FindStringSubmatch(strings.Trim(ln, " │┃║"))
		if m == nil {
			continue
		}
		low := strings.ToLower(m[2])
		deny := strings.HasPrefix(low, "quit") || strings.HasPrefix(low, "continue without") || strings.HasPrefix(low, "skip")
		if deny == (answer == "no") {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

var (
	reMenuFooter = regexp.MustCompile(`(?i)enter to (confirm|select)`)
	reMenuCur    = regexp.MustCompile(`^\s{0,2}❯\s+(\S.*?)\s*$`)
	reMenuRow    = regexp.MustCompile(`^\s{3,}(\S.*?)\s*$`)
)

// cursorMenuKeys moves the ❯ of a menu with no numbers (Claude Code's folder trust) to the choice that starts with want.
func cursorMenuKeys(screen, want string) []string {
	lines := strings.Split(lastLines(screen, 24), "\n")
	end := -1
	for i, ln := range lines {
		if reMenuFooter.MatchString(ln) {
			end = i
		}
	}
	if end < 0 {
		return nil
	}
	// Read the choices upward from the footer, then put them in screen order.
	// A choice starts in the column of the label after ❯; wrapped or description lines sit deeper and are skipped.
	type row struct {
		text string
		col  int
	}
	labelCol := func(ln string) int {
		n := 0
		for _, r := range ln {
			if r != ' ' && r != '❯' && r != '\u00a0' {
				break
			}
			n++
		}
		return n
	}
	var all []row
	curFromEnd := -1
	for i := end - 1; i >= 0; i-- {
		ln := lines[i]
		if strings.TrimSpace(ln) == "" && len(all) == 0 {
			continue
		}
		if m := reMenuCur.FindStringSubmatch(ln); m != nil && curFromEnd < 0 {
			curFromEnd = len(all)
			all = append(all, row{m[1], labelCol(ln)})
			continue
		}
		if m := reMenuRow.FindStringSubmatch(ln); m != nil {
			all = append(all, row{m[1], labelCol(ln)})
			continue
		}
		break
	}
	if curFromEnd < 0 {
		return nil
	}
	col := all[curFromEnd].col
	var rows []string
	for k, r := range all {
		if r.col == col {
			if k == curFromEnd {
				curFromEnd = len(rows)
			}
			rows = append(rows, r.text)
		}
	}
	slices.Reverse(rows)
	cur := -1
	if curFromEnd >= 0 {
		cur = len(rows) - 1 - curFromEnd
	}
	if cur < 0 || len(rows) < 2 {
		return nil
	}
	for i, r := range rows {
		if reMenuNum.MatchString(r) {
			return nil // a numbered menu takes digits
		}
		if strings.HasPrefix(r, want) {
			var keys []string
			for ; i > cur; i-- {
				keys = append(keys, "Down")
			}
			for ; i < cur; i++ {
				keys = append(keys, "Up")
			}
			return append(keys, "Enter")
		}
	}
	return nil
}

var reMenuNum = regexp.MustCompile(`^[1-9]\.\s`)

// answerPrompt types yes, no or a menu option into the prompt a card showed, after checking that the screen still shows it.
func answerPrompt(id, answer, key, option string) (int, error) {
	return answerPromptBy("local", id, answer, key, option)
}

// answerPromptBy is answerPrompt for a named caller; the audit log records the device.
func answerPromptBy(device, id, answer, key, option string) (int, error) {
	if answer == "dismiss" {
		code, err := dismissPrompt(id)
		if err == nil {
			logAnswer(id, device, "dismiss", "", "")
		}
		return code, err
	}
	if answer != "yes" && answer != "no" && answer != "option" {
		return http.StatusBadRequest, errors.New(`answer must be "yes", "no", "option" or "dismiss"`)
	}
	if answer == "option" && option == "" {
		return http.StatusBadRequest, errors.New("option required")
	}
	// Two answers to one prompt (banner and card) must not both send: the second would hit the next prompt.
	sentKey := id + "\x00" + key
	promptAnswerMu.Lock()
	defer promptAnswerMu.Unlock()
	loadPromptAnswered()
	if e, ok := promptAnswered[sentKey]; ok && key != "" && e.state != "failed" && time.Since(e.at) < 10*time.Second {
		return http.StatusConflict, errors.New("an answer to this prompt was already sent")
	}
	if key != "" {
		promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sending"}
		savePromptAnswered()
	}
	code := http.StatusOK
	promptText := ""
	_, rcode, err := withTerminal(id, func(t string) error {
		scr, err := targetCapture(t, 0, true)
		promptText = scr
		switch {
		case err != nil:
			code = http.StatusBadGateway
			return err
		case !promptOrMenuOpen(scr):
			code = http.StatusConflict
			return errors.New("the prompt is no longer open")
		case key == "":
			code = statusRefused
			return errors.New("this prompt has no fingerprint; answer it in the terminal")
		case promptKey(scr) != key:
			code = statusRefused
			return errors.New("the terminal shows a different prompt now; check it again")
		}
		if answer == "option" {
			return answerScreenMenu(t, scr, option, &code)
		}
		keys := promptAnswerKeys(scr, answer)
		if keys == nil {
			code = statusRefused
			return errors.New("agent-monitor cannot read the choices of this prompt; answer it in the terminal")
		}
		return targetKeys(t, keys)
	})
	if err != nil {
		if code == http.StatusOK {
			code = rcode
		}
		if key != "" {
			promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "failed"}
			savePromptAnswered()
		}
		return code, err
	}
	promptAnswered[sentKey] = promptAnswerEntry{at: time.Now(), state: "sent"}
	savePromptAnswered()
	logAnswer(id, device, answer, option, promptText)
	if hid, ok := strings.CutPrefix(id, hostTargetPrefix); ok && hostRegistry != nil {
		if h := hostRegistry.Get(hid); h != nil {
			_ = markAnswered(h, nil)
		}
	}
	return http.StatusOK, nil
}

// screenMenu is the menu a session's screen shows (any agent, any time), nil for Claude permission dialogs or no menu.
func screenMenu(scr string) *hostPrompt {
	if claudePermOptions(scr) != nil {
		return nil
	}
	return detectStartPrompt(scr, "")
}

func promptOrMenuOpen(scr string) bool { return panePromptOpen(scr) || screenMenu(scr) != nil }

// readScreenMenu reads the menu on a terminal; a row menu also gets its selection from a capture with colours.
func readScreenMenu(t string) (*hostPrompt, error) {
	s, err := targetCapture(t, 0, true)
	if err != nil {
		return nil, err
	}
	p := screenMenu(s)
	if p != nil && p.row {
		if ansi, err := targetCapture(t, 0, false); err == nil {
			p.cursor = rowSelected(ansi, p)
		}
	}
	return p, nil
}

// answerScreenMenu picks option on the menu of a session's terminal; code is set for a refusal.
func answerScreenMenu(t, scr, option string, code *int) error {
	p := screenMenu(scr)
	if p != nil && p.row {
		p, _ = readScreenMenu(t)
	}
	if p == nil {
		*code = statusRefused
		return errors.New("agent-monitor cannot read the choices of this prompt; answer it in the terminal")
	}
	_, err := answerMenu(p, option, func(k []string) error { return targetKeys(t, k) }, func() (*hostPrompt, error) { return readScreenMenu(t) })
	if errors.As(err, new(errTerminalBadRequest)) {
		*code = http.StatusBadRequest
	}
	return err
}

type promptAnswerEntry struct {
	at     time.Time
	state  string // sending, sent or failed
	answer string
}

var (
	promptAnswerMu     sync.Mutex
	promptAnswered     = map[string]promptAnswerEntry{}
	promptAnsweredLoad bool
)

const promptAnswerKeep = time.Minute

func promptAnsweredPath() string { return filepath.Join(stateDir(), "prompt-answered.json") }

// loadPromptAnswered merges the saved guard once; the caller holds promptAnswerMu.
func loadPromptAnswered() {
	if promptAnsweredLoad {
		return
	}
	promptAnsweredLoad = true
	b, err := os.ReadFile(promptAnsweredPath())
	if err != nil {
		return
	}
	var m map[string]struct {
		At     int64  `json:"at"`
		State  string `json:"state"`
		Answer string `json:"answer,omitempty"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	for k, e := range m {
		at := time.UnixMilli(e.At)
		if _, ok := promptAnswered[k]; !ok && time.Since(at) < promptAnswerKeep {
			promptAnswered[k] = promptAnswerEntry{at: at, state: e.State, answer: e.Answer}
		}
	}
}

// savePromptAnswered drops entries older than a minute and writes the rest; the caller holds promptAnswerMu.
func savePromptAnswered() {
	out := map[string]any{}
	for k, e := range promptAnswered {
		if time.Since(e.at) > promptAnswerKeep {
			delete(promptAnswered, k)
			continue
		}
		row := map[string]any{"at": e.at.UnixMilli(), "state": e.state}
		if e.answer != "" {
			row["answer"] = e.answer
		}
		out[k] = row
	}
	_ = os.MkdirAll(stateDir(), 0o700)
	_ = writeFileAtomic(promptAnsweredPath(), out)
}

// dismissPrompt clears a prompt card the user answered elsewhere; a prompt still on a watched screen comes back.
func dismissPrompt(id string) (int, error) {
	if strings.HasPrefix(id, hostTargetPrefix) {
		return http.StatusOK, nil // a host card lasts while its menu shows
	}
	if store == nil {
		return http.StatusServiceUnavailable, errors.New("no session store")
	}
	s := store.Get(id)
	if s == nil {
		return http.StatusNotFound, errors.New("session not found")
	}
	if s.State == StateAwaitingPermission { // answered in the terminal: the turn goes on until Stop
		store.SetState(s.Tool, s.SessionID, StateRunning, "")
	}
	return http.StatusOK, nil
}

func promptAnswerSubagentFromKey(key string) string {
	rest, ok := strings.CutPrefix(key, "cursor-wait:")
	if !ok {
		return ""
	}
	_, fp, ok := strings.Cut(rest, ":")
	if !ok {
		return ""
	}
	subRest, ok := strings.CutPrefix(fp, "sub:")
	if !ok {
		return ""
	}
	subID, _, ok := strings.Cut(subRest, ":")
	if !ok {
		return ""
	}
	return subID
}

func logPromptAnswer502(op, id, key string, started time.Time, err error) {
	if err == nil {
		return
	}
	chatID := strings.TrimPrefix(strings.TrimPrefix(id, "cursor:"), "claude:")
	subID := promptAnswerSubagentFromKey(key)
	targetTab := firstOf(subID, chatID)
	log.Printf("prompt-answer 502: op=%s chat=%s subagent=%s targetTab=%s elapsedMs=%d err=%q",
		op, chatID, subID, targetTab, time.Since(started).Milliseconds(), err.Error())
}

// POST /api/session/prompt/{id}: {answer: "yes"|"no"|"option"|"dismiss", key: promptKey from the needs-you item, option: a menu option id}.
func registerPromptAnswerRoute(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/session/prompt/{id}", func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		var in struct {
			Answer string `json:"answer"`
			Key    string `json:"key"`
			Option string `json:"option"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		if strings.HasPrefix(in.Key, "codex-hook:") || strings.HasPrefix(in.Key, "codex-bridge:") || strings.HasPrefix(in.Key, "cursor-daemon:") {
			ans := strings.ToLower(strings.TrimSpace(in.Answer))
			opt := strings.TrimSpace(in.Option)
			if ans == "no" && opt != "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "contradictory answer and option"})
				return
			}
			beh := "deny"
			passOpt := ""
			if ans == "yes" || ans == "allow" || ans == "approve" {
				beh = "allow"
			} else if ans == "option" {
				passOpt = opt
				if opt == "allow" || opt == "approve" {
					beh = "allow"
				}
			}
			dec := approvalDecision{
				Behavior: beh,
				OptionID: passOpt,
				limited:  callerLevel(r) < LevelAdmin,
				device:   callerDevice(r),
				proof:    requestProof(r),
			}
			if handled, out, code, err := resolveWave5Approval(r.Context(), in.Key, dec); handled {
				if err != nil {
					if len(out) > 0 {
						writeJSONStatus(w, code, out)
						return
					}
					writeJSONStatus(w, code, map[string]any{"error": err.Error()})
					return
				}
				writeJSON(w, out)
				return
			}
		}
		if id := r.PathValue("id"); strings.HasPrefix(in.Key, "oc-perm:") {
			idx := strings.LastIndexByte(in.Key, ':')
			permID := ""
			if idx >= 0 {
				permID = in.Key[idx+1:]
			}
			if permID == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "missing OpenCode permission id"})
				return
			}
			decision := "once"
			switch strings.ToLower(strings.TrimSpace(in.Answer)) {
			case "option":
				switch strings.ToLower(strings.TrimSpace(in.Option)) {
				case "always":
					decision = "always"
				case "reject", "no", "deny":
					decision = "reject"
				default:
					decision = "once"
				}
			case "always":
				decision = "always"
			case "no", "deny", "reject", "dismiss":
				decision = "reject"
			}
			if err := opencodeWatchedReplyPermission(id, permID, decision, ""); err != nil {
				writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
			logAnswer(id, requestDeviceName(r), decision, in.Option, "")
			writeJSON(w, map[string]any{"ok": true, "via": "opencode-http"})
			return
		}
		if id := r.PathValue("id"); strings.HasPrefix(in.Key, "oc-q:") {
			idx := strings.LastIndexByte(in.Key, ':')
			reqID := ""
			if idx >= 0 {
				reqID = in.Key[idx+1:]
			}
			if reqID == "" {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "missing OpenCode question id"})
				return
			}
			ans := strings.ToLower(strings.TrimSpace(in.Answer))
			if ans == "no" || ans == "reject" || ans == "dismiss" {
				if err := opencodeWatchedRejectQuestion(id, reqID); err != nil {
					writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
					return
				}
			} else {
				val := strings.TrimSpace(firstOf(in.Option, in.Answer))
				if err := opencodeWatchedReplyQuestion(id, reqID, [][]string{{val}}); err != nil {
					writeJSONStatus(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
					return
				}
			}
			logAnswer(id, requestDeviceName(r), in.Answer, in.Option, "")
			writeJSON(w, map[string]any{"ok": true, "via": "opencode-http"})
			return
		}
		if id := r.PathValue("id"); strings.HasPrefix(in.Key, "claude-wait:") {
			if code, err := claudeDesktopAnswerWait(id, in.Answer, in.Key); err != nil {
				if code == http.StatusBadGateway {
					logPromptAnswer502(in.Answer, id, in.Key, started, err)
				}
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			logAnswer(id, requestDeviceName(r), in.Answer, "", "")
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		if id := r.PathValue("id"); strings.HasPrefix(in.Key, "cursor-wait:") {
			if in.Answer == "dismiss" {
				raw := strings.TrimPrefix(id, "cursor:")
				if !strings.HasPrefix(in.Key, "cursor-wait:"+raw+":") {
					writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "this Cursor prompt changed; reload and look again"})
					return
				}
				cursorDismissWait(raw, in.Key)
				logAnswer(id, requestDeviceName(r), "dismiss", "", "")
				writeJSON(w, map[string]any{"ok": true})
				return
			}
			code, already, err := cursorAnswerWaitStatus(id, in.Answer, in.Key)
			if err != nil {
				if code == http.StatusBadGateway {
					logPromptAnswer502(in.Answer, id, in.Key, started, err)
				}
				writeJSONStatus(w, code, map[string]any{"error": err.Error()})
				return
			}
			if already {
				writeJSON(w, map[string]any{"ok": true, "alreadyAnswered": true})
				return
			}
			logAnswer(id, requestDeviceName(r), in.Answer, "", "")
			writeJSON(w, map[string]any{"ok": true})
			return
		}
		id := r.PathValue("id")
		if code, err := answerPromptBy(requestDeviceName(r), id, in.Answer, in.Key, in.Option); err != nil {
			if code == http.StatusBadGateway {
				logPromptAnswer502(in.Answer, id, in.Key, started, err)
			}
			writeJSONStatus(w, code, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
}
