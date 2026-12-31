package main

import (
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
)

// ThreadCapabilities describes controls, context, usage, and health for one thread or watched session.
type ThreadCapabilities struct {
	Machine       string               `json:"machine"`
	NativeID      string               `json:"nativeId,omitempty"`
	Controller    string               `json:"controller"`
	Instance      string               `json:"instance,omitempty"`
	Generation    string               `json:"generation"`
	ObservedAt    string               `json:"observedAt"`
	Reasons       map[string]string    `json:"reasons"`
	ThreadID      string               `json:"threadId"`
	Kind          string               `json:"kind"`
	Agent         string               `json:"agent"`
	Cwd           string               `json:"cwd,omitempty"`
	CwdExists     *bool                `json:"cwdExists,omitempty"`
	CwdFallback   string               `json:"cwdFallback,omitempty"`
	CanSend       bool                 `json:"canSend"`
	CanStop       bool                 `json:"canStop"`
	CanResume     bool                 `json:"canResume"`
	CanQueue      bool                 `json:"canQueue"`
	CanSteer      bool                 `json:"canSteer"`
	CanFork       bool                 `json:"canFork"`
	CanRevert     bool                 `json:"canRevert,omitempty"`
	CanReview     bool                 `json:"canReview,omitempty"`
	CanCompact    bool                 `json:"canCompact,omitempty"`
	CanContinueIn []string             `json:"canContinueIn"`
	Controls      ThreadControlsCap    `json:"controls"`
	Context       ThreadContextCap     `json:"context"`
	Usage         ThreadUsageCap       `json:"usage"`
	Degraded      *ThreadDegradedState `json:"degraded"`
	Wave5         *ThreadWave5Cap      `json:"wave5,omitempty"`
}

type ThreadControlsCap struct {
	Model  ControlCap `json:"model"`
	Mode   ControlCap `json:"mode"`
	Effort ControlCap `json:"effort"`
}

type ControlCap struct {
	Supported bool     `json:"supported"`
	Editable  bool     `json:"editable"`
	Current   string   `json:"current"`
	Options   []string `json:"options"`
}

type ThreadContextCap struct {
	Used    int     `json:"used"`
	Window  int     `json:"window"`
	Percent float64 `json:"percent"`
	Source  string  `json:"source"`
}

type ThreadUsageCap struct {
	FiveHourPct *float64 `json:"fiveHourPct"`
	SevenDayPct *float64 `json:"sevenDayPct"`
	Profile     string   `json:"profile"`
}

const (
	degradedActionEnableAX     = "enable-ax"
	degradedActionOpenApp      = "open-app"
	degradedActionContinueACP  = "continue-acp"
	degradedActionOpenSettings = "open-settings"
	degradedActionOpenParent   = "open-parent"
)

type ThreadDegradedState struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	ActionLabel string `json:"actionLabel"`
	Action      string `json:"action"`
}

func isClaudeDesktopID(id, sessID, rawID string) bool {
	return strings.HasPrefix(id, "claude-desk:") ||
		strings.HasPrefix(id, "claude:local_") ||
		strings.HasPrefix(sessID, "claude:local_") ||
		strings.HasPrefix(rawID, "local_")
}

func cursorDesktopDegraded(st map[string]any) *ThreadDegradedState {
	switch {
	case !capBool(st, "deskConnected"):
		return &ThreadDegradedState{
			Code:        "desk-offline",
			Message:     "AgentMonitor desktop helper is not connected.",
			ActionLabel: "Open Settings",
			Action:      degradedActionOpenSettings,
		}
	case !capBool(st, "deskAxTrusted"):
		return &ThreadDegradedState{
			Code:        "ax-not-trusted",
			Message:     "Accessibility permission is required to send to Cursor Desktop.",
			ActionLabel: "Grant Accessibility",
			Action:      degradedActionEnableAX,
		}
	case !capBool(st, "cursorRunning"):
		return &ThreadDegradedState{
			Code:        "cursor-not-running",
			Message:     "Cursor Desktop is not running.",
			ActionLabel: "Continue in Cursor ACP",
			Action:      degradedActionContinueACP,
		}
	case capBool(st, "isSubagent"):
		return &ThreadDegradedState{
			Code:        "cursor-subagent",
			Message:     "Cursor Desktop subagents do not accept direct messages. Stop this subagent or message the parent chat.",
			ActionLabel: "Open parent chat",
			Action:      degradedActionOpenParent,
		}
	case capBool(st, "archived"):
		return &ThreadDegradedState{
			Code:        "cursor-archived",
			Message:     "Archived Cursor Desktop chats are read-only.",
			ActionLabel: "Continue in Cursor ACP",
			Action:      degradedActionContinueACP,
		}
	case capBool(st, "draft"):
		return &ThreadDegradedState{
			Code:    "cursor-draft",
			Message: "Send the first message in Cursor Desktop before messaging from agent-monitor.",
		}
	default:
		return &ThreadDegradedState{
			Code:        "cursor-unsendable",
			Message:     "Cannot send directly to this Cursor Desktop chat.",
			ActionLabel: "Continue in Cursor ACP",
			Action:      degradedActionContinueACP,
		}
	}
}

func claudeDesktopDegraded(st map[string]any) *ThreadDegradedState {
	switch {
	case !capBool(st, "deskConnected"):
		return &ThreadDegradedState{
			Code:        "desk-offline",
			Message:     "AgentMonitor desktop helper is not connected.",
			ActionLabel: "Open Settings",
			Action:      degradedActionOpenSettings,
		}
	case !(capBool(st, "axTrusted") || capBool(st, "deskAxTrusted")):
		return &ThreadDegradedState{
			Code:        "ax-not-trusted",
			Message:     "Accessibility permission is required to control Claude Desktop.",
			ActionLabel: "Grant Accessibility",
			Action:      degradedActionEnableAX,
		}
	default:
		return &ThreadDegradedState{
			Code:        "claude-desktop-not-running",
			Message:     "Claude Desktop is not running.",
			ActionLabel: "Open Claude Desktop",
			Action:      degradedActionOpenApp,
		}
	}
}

func registerCapabilityRoutes(mux *http.ServeMux) {
	// /api/session/{id}/capabilities is served by watchedSessionRoute under /api/session/ to avoid conflicting with GET /api/session/owner/{id}.
	mux.HandleFunc("GET /api/thread/{id}/capabilities", handleThreadCapabilities)
	mux.HandleFunc("GET /api/receipts/{id}", handleReceipts)
}

func handleThreadCapabilities(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "thread id is required"})
		return
	}
	cap, ok := computeThreadCapabilities(id)
	if !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "thread not found"})
		return
	}
	writeJSON(w, cap)
}

func emptyControls() ThreadControlsCap {
	return ThreadControlsCap{
		Model:  ControlCap{Options: []string{}},
		Mode:   ControlCap{Options: []string{}},
		Effort: ControlCap{Options: []string{}},
	}
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func capBool(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func capStr(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func continueTargets() []string {
	targets := []string{"claude", "codex", "cursor"}
	seen := map[string]bool{"claude": true, "codex": true, "cursor": true}
	if orchMgr != nil {
		for _, a := range orchMgr.acpRegistry() {
			if seen[a.ID] {
				continue
			}
			if resolveBinary(a.Command) != "" {
				targets = append(targets, a.ID)
				seen[a.ID] = true
			}
		}
	}
	return targets
}

func modelOptionsFor(agent string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	extract := func(items []any) {
		for _, it := range items {
			switch v := it.(type) {
			case string:
				add(v)
			case map[string]any:
				if id, _ := v["id"].(string); id != "" {
					add(id)
				}
			}
		}
	}
	if orchMgr != nil && orchMgr.agents != nil {
		orchMgr.agents.mu.Lock()
		extract(orchMgr.agents.models[agent])
		if p, ok := orchMgr.agents.probes[agent]; ok {
			extract(p.models)
		}
		orchMgr.agents.mu.Unlock()
	}
	if len(out) == 0 {
		cat := loadModelCatalog()
		if ca, ok := cat.Agents[agent]; ok {
			for _, m := range ca.Models {
				if !m.Removed && !m.Deprecated {
					add(m.ID)
				}
			}
		}
	}
	return nonNilStrings(out)
}

func claudeEffortFromTokens(tokens int) string {
	switch tokens {
	case 0:
		return "off"
	case 4096:
		return "low"
	case 10240:
		return "medium"
	case 24576:
		return "high"
	case 49152:
		return "xhigh"
	case 63999:
		return "max"
	default:
		return strconv.Itoa(tokens)
	}
}

func usageForAgent(agent, profile string) ThreadUsageCap {
	out := ThreadUsageCap{Profile: profile}
	if usageLimitsSvc == nil {
		return out
	}
	norm := agent
	if norm == string(ToolCursorAgent) {
		norm = string(ToolCursor)
	}
	usageLimitsSvc.mu.Lock()
	rep := usageLimitsSvc.cached
	usageLimitsSvc.mu.Unlock()
	if rep == nil {
		return out
	}
	var fallback *agentUsage
	var matched *agentUsage
	for i := range rep.Agents {
		a := &rep.Agents[i]
		if a.Agent != norm {
			continue
		}
		if a.Profile == profile {
			matched = a
			break
		}
		if a.Profile == "" && fallback == nil {
			fallback = a
		}
	}
	if matched == nil {
		matched = fallback
	}
	if matched == nil {
		return out
	}
	for _, w := range matched.Windows {
		if w.UsedPercent == nil {
			continue
		}
		v := *w.UsedPercent
		switch w.Key {
		case "5h":
			out.FiveHourPct = &v
		case "weekly":
			out.SevenDayPct = &v
		}
	}
	return out
}

func contextFromTrace(sess *Session) (ThreadContextCap, bool) {
	if sess == nil {
		return ThreadContextCap{}, false
	}
	sum := cachedSummary(sess)
	if sum == nil || (sum.ContextUsed <= 0 && sum.ContextWindow <= 0) {
		return ThreadContextCap{}, false
	}
	pct := 0.0
	if sum.ContextWindow > 0 {
		pct = float64(sum.ContextUsed) * 100 / float64(sum.ContextWindow)
	}
	return ThreadContextCap{
		Used:    int(sum.ContextUsed),
		Window:  int(sum.ContextWindow),
		Percent: pct,
		Source:  "trace",
	}, true
}

func contextFromStatusline(rawID string) (ThreadContextCap, string, bool) {
	rec, ok := lookupStatuslineSession(rawID)
	if !ok {
		return ThreadContextCap{}, "", false
	}
	if rec.ContextUsedPct == nil {
		return ThreadContextCap{}, rec.Model, false
	}
	return ThreadContextCap{
		Used:    0,
		Window:  0,
		Percent: *rec.ContextUsedPct,
		Source:  "statusline",
	}, rec.Model, true
}

func contextForSession(sess *Session, rawID string, cursorMeta *cursorComposerMeta) (ThreadContextCap, string) {
	if ctx, ok := contextFromTrace(sess); ok {
		return ctx, ""
	}
	if ctx, slModel, ok := contextFromStatusline(rawID); ok {
		return ctx, slModel
	}
	if cursorMeta != nil && cursorMeta.HasContext {
		return ThreadContextCap{
			Used:    cursorMeta.ContextUsed,
			Window:  cursorMeta.ContextWindow,
			Percent: cursorMeta.ContextPct,
			Source:  "cursor-db",
		}, ""
	}
	slModel := ""
	if rec, ok := lookupStatuslineSession(rawID); ok {
		slModel = rec.Model
	}
	return ThreadContextCap{Source: "unavailable"}, slModel
}

func computeThreadCapabilities(id string) (ThreadCapabilities, bool) {
	if orchMgr != nil {
		if th, err := orchMgr.store.Thread(id); err == nil {
			return drivenCapabilities(orchMgr, th), true
		}
	}
	return watchedCapabilities(id)
}

// cursorParameterizedEffort reads cached cursor/list_available_models effort choices for model.
func cursorParameterizedEffort(model string) (string, []string) {
	cursorACPModelCache.mu.Lock()
	models := append([]acpAvailableModel(nil), cursorACPModelCache.models...)
	cursorACPModelCache.mu.Unlock()
	if len(models) == 0 {
		return "", nil
	}
	baseModel := strings.TrimSpace(model)
	if idx := strings.IndexByte(baseModel, '['); idx > 0 {
		baseModel = baseModel[:idx]
	}
	var fallbackCur string
	var fallbackOpts []string
	for _, m := range models {
		id := strings.TrimSpace(firstOf(m.Value, m.ID, m.ModelID))
		var cur string
		var opts []string
		for _, opt := range m.ConfigOptions {
			if cursorACPParamKey(opt) != "effort" {
				continue
			}
			cur = strings.TrimSpace(opt.CurrentValue)
			for _, v := range opt.Options {
				if val := strings.TrimSpace(v.Value); val != "" {
					opts = append(opts, val)
				}
			}
			break
		}
		if len(opts) == 0 {
			continue
		}
		if baseModel != "" && (id == baseModel || id == model) {
			return cur, opts
		}
		if len(fallbackOpts) == 0 {
			fallbackCur, fallbackOpts = cur, opts
		}
	}
	return fallbackCur, fallbackOpts
}

func cursorParameterizedModelIDs() []string {
	cursorACPModelCache.mu.Lock()
	models := append([]acpAvailableModel(nil), cursorACPModelCache.models...)
	cursorACPModelCache.mu.Unlock()
	var out []string
	seen := map[string]bool{}
	for _, m := range models {
		if id := strings.TrimSpace(firstOf(m.Value, m.ID, m.ModelID)); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func drivenCapabilities(m *OrchManager, th *OThread) ThreadCapabilities {
	agent := firstOf(th.Agent, "codex")
	open := th.Status != "closed"
	running := activeStatus(th.Status)
	canFork := th.Cwd != "" && gitTop(th.Cwd) != ""
	var canRevert, canReview, canCompact bool

	m.mu.Lock()
	drv := m.drivers[th.ID]
	version := m.driverVersions[th.ID]
	m.mu.Unlock()

	controls := emptyControls()
	modelOpts := modelOptionsFor(agent)
	switch agent {
	case "claude":
		curEffort := getStoredThreadEffort(th.ID)
		if cd, ok := drv.(*claudeDriver); ok && curEffort == "" {
			cd.mu.Lock()
			if cd.wantEffort != "" {
				curEffort = cd.wantEffort
			} else if cd.wantThinkingTokens != nil {
				curEffort = claudeEffortFromTokens(*cd.wantThinkingTokens)
			}
			cd.mu.Unlock()
		}
		controls.Model = ControlCap{Supported: true, Editable: open, Current: th.Model, Options: modelOpts}
		controls.Mode = ControlCap{Supported: true, Editable: open, Current: firstOf(th.PermissionMode, "manual"), Options: []string{"manual", "acceptEdits", "plan", "auto"}}
		controls.Effort = ControlCap{Supported: true, Editable: open, Current: curEffort, Options: []string{"off", "low", "medium", "high", "xhigh", "max"}}
		canRevert = open
		canFork = canFork || (open && th.NativeID != "")
	case "codex":
		curEffort := getStoredThreadEffort(th.ID)
		if cd, ok := drv.(*codexDriver); ok && curEffort == "" {
			cd.mu.Lock()
			curEffort = cd.effort
			cd.mu.Unlock()
		}
		curMode := firstOf(th.PermissionMode, codexPermFromSettings(th.ApprovalPolicy, th.Sandbox, ""), "manual")
		controls.Model = ControlCap{Supported: true, Editable: open, Current: th.Model, Options: modelOpts}
		controls.Mode = ControlCap{Supported: true, Editable: open, Current: curMode, Options: []string{"manual", "acceptEdits", "plan", "auto"}}
		controls.Effort = ControlCap{Supported: true, Editable: open, Current: curEffort, Options: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}}
		canRevert, canReview = open, open
		canFork = canFork || (open && th.NativeID != "")
	case "pi":
		curEffort := getStoredThreadEffort(th.ID)
		effOpts := append([]string(nil), piThinkingLevels...)
		if pd, ok := drv.(*piDriver); ok {
			pd.mu.Lock()
			if curEffort == "" && pd.thinkingLevel != "" {
				curEffort = pd.thinkingLevel
			}
			if len(pd.availThinking) > 0 {
				effOpts = append([]string(nil), pd.availThinking...)
			}
			pd.mu.Unlock()
		}
		controls.Model = ControlCap{Supported: true, Editable: open, Current: th.Model, Options: modelOpts}
		controls.Mode = ControlCap{Supported: false, Editable: false, Current: th.PermissionMode, Options: []string{}}
		controls.Effort = ControlCap{Supported: true, Editable: open, Current: curEffort, Options: nonNilStrings(effOpts)}
		canCompact = open
		canFork = canFork || (open && th.NativeID != "")
	case "opencode":
		curEffort := getStoredThreadEffort(th.ID)
		curMode := firstOf(th.PermissionMode, "build")
		if ocd, ok := drv.(*opencodeHTTPDriver); ok {
			ocd.mu.Lock()
			if curEffort == "" && ocd.variant != "" {
				curEffort = ocd.variant
			}
			if ocd.agent != "" {
				curMode = ocd.agent
			}
			ocd.mu.Unlock()
		}
		controls.Model = ControlCap{Supported: true, Editable: open, Current: th.Model, Options: modelOpts}
		controls.Mode = ControlCap{Supported: true, Editable: open, Current: curMode, Options: []string{"build", "plan"}}
		controls.Effort = ControlCap{Supported: true, Editable: open, Current: curEffort, Options: []string{"low", "medium", "high", "max"}}
		canRevert, canCompact = open, open
		canFork = canFork || (open && th.NativeID != "")
	default:
		modeOpts := []string{"manual", "acceptEdits", "plan", "ask", "auto"}
		effCur := getStoredThreadEffort(th.ID)
		effOpts := []string{}
		effSup := agent == "cursor"
		if ad, ok := drv.(*acpDriver); ok {
			ad.mu.Lock()
			if len(ad.modeIDs) > 0 {
				modeOpts = append([]string(nil), ad.modeIDs...)
			}
			ad.mu.Unlock()
			if c, opts, sup := ad.acpEffortConfig(); sup {
				effSup = true
				if c != "" {
					effCur = c
				}
				if len(opts) > 0 {
					effOpts = opts
				}
			}
		}
		if agent == "cursor" {
			if len(modelOpts) == 0 {
				modelOpts = cursorParameterizedModelIDs()
			}
			if len(effOpts) == 0 {
				if pCur, pOpts := cursorParameterizedEffort(th.Model); len(pOpts) > 0 {
					effOpts = pOpts
					if effCur == "" {
						effCur = pCur
					}
				}
			}
		}
		if effSup && len(effOpts) == 0 {
			effOpts = []string{"low", "medium", "high"}
		}
		controls.Model = ControlCap{Supported: true, Editable: open, Current: th.Model, Options: nonNilStrings(modelOpts)}
		controls.Mode = ControlCap{Supported: true, Editable: open, Current: firstOf(th.PermissionMode, "manual"), Options: nonNilStrings(modeOpts)}
		controls.Effort = ControlCap{Supported: effSup, Editable: open && effSup, Current: effCur, Options: nonNilStrings(effOpts)}
	}

	var sess *Session
	if store != nil && th.NativeID != "" {
		sess = store.Get(sid(Tool(agent), th.NativeID))
	}
	var ctxCap ThreadContextCap
	if cp, ok := drv.(orchContextCapProvider); ok {
		if cc, ok := cp.ContextCap(); ok {
			ctxCap = cc
		}
	}
	if ctxCap.Source == "" {
		ctxCap, _ = contextForSession(sess, th.NativeID, nil)
	}

	var degraded *ThreadDegradedState
	if th.Status == "error" && strings.TrimSpace(th.Error) != "" {
		degraded = &ThreadDegradedState{
			Code:        "thread-error",
			Message:     clipString(th.Error, 300),
			ActionLabel: "Open Settings",
			Action:      degradedActionOpenSettings,
		}
	}

	canSteer := open && (agent == "codex" || agent == "claude" || agent == "pi" || agent == "opencode" || agent == "cursor")
	cap := ThreadCapabilities{
		ThreadID: th.ID, NativeID: th.NativeID, Controller: "driver",
		Kind:          "driven",
		Agent:         agent,
		CanSend:       open,
		CanStop:       running,
		CanResume:     false,
		CanQueue:      open,
		CanSteer:      canSteer,
		CanFork:       canFork,
		CanRevert:     canRevert,
		CanReview:     canReview,
		CanCompact:    canCompact,
		CanContinueIn: continueTargets(),
		Controls:      controls,
		Context:       ctxCap,
		Usage:         usageForAgent(agent, th.Profile),
		Degraded:      degraded,
		Wave5:         buildThreadWave5Cap(Tool(agent), th.NativeID, drv, false),
	}
	cwd := th.Cwd
	preferredFallback := ""
	forceMissing := false
	if th.Worktree != nil {
		if th.Worktree.Removed {
			forceMissing = true
		} else if th.Worktree.Path != "" {
			cwd = th.Worktree.Path
		}
		preferredFallback = th.Worktree.Origin
	}
	fillCwdCaps(&cap, cwd, preferredFallback, forceMissing)
	if h := m.handover(th.ID); h.Terminal {
		cap.Controller = "terminal"
		bindPane(&cap, watchedPane(h.SessionID))
	} else {
		cap.Instance = driverInstance(th.ID, version)
	}
	describeControls(&cap)
	return cap
}

func fillCwdCaps(cap *ThreadCapabilities, cwd, preferredFallback string, forceMissing bool) {
	cwd = strings.TrimSpace(cwd)
	cap.Cwd = cwd
	exists := !forceMissing && cwd != "" && dirExists(cwd)
	cap.CwdExists = &exists
	if !exists {
		if preferredFallback != "" && dirExists(preferredFallback) {
			cap.CwdFallback = filepath.Clean(preferredFallback)
		} else {
			cap.CwdFallback = nearestExistingDir(cwd)
		}
	}
}

func watchedCapabilities(id string) (ThreadCapabilities, bool) {
	var sess *Session
	var sessID, rawID, cwd, model, mode, transcript string
	var tool Tool
	isClaudeDesk := false

	if raw, ok := strings.CutPrefix(id, "claude-desk:"); ok && raw != "" {
		isClaudeDesk = true
		tool = ToolClaude
		rawID = claudeDesktopRawID(raw)
		sessID = sid(ToolClaude, rawID)
		if store != nil {
			sess = store.Get(sessID)
		}
		if sess == nil && claudeDesktopMeta(rawID) == nil {
			return ThreadCapabilities{}, false
		}
		if sess != nil {
			cwd = sess.Cwd
			model = sess.Model
			mode = sess.Mode
			transcript = sess.TranscriptPath
		}
	} else {
		if store != nil {
			// Prefer the thread's latest session (same resolution order as lookupWatched).
			v := loadThreads()
			if t := v.thread(id); t != nil && len(t.Sessions) > 0 {
				lastID := t.Sessions[len(t.Sessions)-1]
				sess = v.byID[lastID]
				cwd = t.Cwd
				model = t.Model
			}
			if sess == nil {
				sess = store.Get(id)
			}
		}
		if sess != nil {
			sessID = sess.ID
			tool = sess.Tool
			rawID = sess.SessionID
			cwd = firstOf(sess.Cwd, cwd)
			model = firstOf(sess.Model, model)
			mode = sess.Mode
			transcript = sess.TranscriptPath
		} else {
			ref := resolveWatched(id)
			if ref.Resolved {
				sessID = ref.ID
				tool = ref.Tool
				rawID = ref.RawID
				cwd = ref.Cwd
				model = ref.Model
				transcript = ref.Path
			} else if raw, ok := strings.CutPrefix(id, string(ToolCursor)+":"); ok && raw != "" {
				cm := cursorDesktopComposerMeta(raw)
				if !cm.HasContext && cm.Model == "" && cm.Mode == "" {
					return ThreadCapabilities{}, false
				}
				sessID = id
				tool = ToolCursor
				rawID = raw
			} else if claudeDesktopMeta(id) != nil {
				isClaudeDesk = true
				tool = ToolClaude
				rawID = claudeDesktopRawID(id)
				sessID = sid(ToolClaude, rawID)
			} else {
				return ThreadCapabilities{}, false
			}
		}
	}

	if !isClaudeDesk && tool == ToolClaude && (isClaudeDesktopID(id, sessID, rawID) || isClaudeDesktopSession(sessID)) {
		isClaudeDesk = true
	}

	agent := string(tool)
	if agent == "" {
		agent = "claude"
	}
	kind := "watched-cli"
	switch {
	case isClaudeDesk:
		kind = "claude-desktop"
	case tool == ToolCursorAgent:
		kind = "cursor-cli"
	case tool == ToolCursor:
		if cursorCLIChat(sess) {
			kind = "cursor-cli"
		} else {
			kind = "cursor-desktop"
		}
	}

	profile := ""
	if tool == ToolClaude && transcript != "" {
		if p, ok := claudeProfileOfPath(transcript); ok {
			profile = p.Name
		}
	}

	controls := emptyControls()
	cap := ThreadCapabilities{
		ThreadID: id, NativeID: rawID, Controller: kind,
		Kind:          kind,
		Agent:         agent,
		CanContinueIn: continueTargets(),
		Controls:      controls,
		Usage:         usageForAgent(agent, profile),
	}

	paneSendable := false
	switch kind {
	case "cursor-desktop":
		st := cursorChatState(rawID)
		cm := cursorDesktopComposerMeta(rawID)
		deskAx := capBool(st, "deskAx")
		bridge := capBool(st, "bridge")
		official := capBool(st, "officialBridge") || len(cursorDesktopBridgeDescriptors()) > 0
		unsendable := capBool(st, "isSubagent") || capBool(st, "archived") || capBool(st, "draft")
		canSend := capBool(st, "canSend") || (official && !unsendable)
		running := (sess != nil && sess.State == StateRunning) || cursorActiveWakelock(rawID)
		isSub := capBool(st, "isSubagent")
		cap.CanSend = canSend
		cap.CanStop = running && (deskAx || (official && !isSub) || (bridge && !isSub))
		cap.CanResume = capBool(st, "canResume") || (!running && official && !unsendable)
		cap.CanQueue = canSend
		cap.CanSteer = canSend && (deskAx || official || bridge)
		curModel := firstOf(cm.Model, model)
		curMode := firstOf(cm.Mode, mode)
		cap.Controls.Model = ControlCap{Supported: curModel != "", Editable: false, Current: curModel, Options: []string{}}
		cap.Controls.Mode = ControlCap{Supported: curMode != "", Editable: false, Current: curMode, Options: []string{}}
		cap.Controls.Effort = ControlCap{Supported: false, Editable: false, Current: "", Options: []string{}}
		cap.Context, _ = contextForSession(sess, rawID, &cm)
		if !canSend {
			cap.Degraded = cursorDesktopDegraded(st)
		}
	case "claude-desktop":
		st := claudeDeskChatState(rawID)
		meta := claudeDesktopMeta(rawID)
		cliSessionID := ""
		if meta != nil {
			cliSessionID = strings.TrimSpace(meta.CLISessionID)
			cwd = firstOf(cwd, meta.Cwd)
		}
		ready := capBool(st, "bridgeReady")
		canSend := capBool(st, "canSend")
		running := capBool(st, "running")
		cap.CanSend = canSend
		cap.CanStop = running && ready
		cap.CanResume = !running && cliSessionID != ""
		cap.CanQueue = canSend
		cap.CanSteer = false
		curModel := firstOf(capStr(st, "model"), model)
		curMode := firstOf(capStr(st, "mode"), mode)
		curEffort := capStr(st, "effort")
		cap.Controls.Model = ControlCap{Supported: curModel != "", Editable: false, Current: curModel, Options: []string{}}
		cap.Controls.Mode = ControlCap{Supported: curMode != "", Editable: false, Current: curMode, Options: []string{}}
		cap.Controls.Effort = ControlCap{Supported: curEffort != "", Editable: false, Current: curEffort, Options: []string{}}
		ctxCap, slModel := contextForSession(sess, rawID, nil)
		cap.Context = ctxCap
		if cap.Controls.Model.Current == "" && slModel != "" {
			cap.Controls.Model.Current = slModel
			cap.Controls.Model.Supported = true
		}
		if !ready && capStr(st, "deliveryMode") != "native-resume" {
			cap.Degraded = claudeDesktopDegraded(st)
		}
	default:
		wp := watchedPane(sessID)
		bindPane(&cap, wp)
		paneSendable = wp.Sendable
		ocLive := tool == ToolOpencode && opencodeWatchedActive(sessID)
		piLive := tool == ToolPi && piExt.Active(sessID)
		codexDesk := tool == ToolCodex && codexDesktopAppInstalled() && rawID != ""
		if tool == ToolCodex && !wp.Live && !wp.Sendable && (codexDesk || (sess != nil && sess.Entrypoint == "codex-desktop")) {
			cap.Kind = "codex-desktop"
		}
		live := wp.Live || ocLive || piLive || sessionLive(sess, sessID)
		running := sess != nil && sess.State == StateRunning
		switch {
		case ocLive:
			cap.CanSend = true
			cap.CanStop = running
			cap.CanResume = false
			cap.CanQueue = true
			cap.CanSteer = true
		case piLive:
			cap.CanSend = true
			cap.CanStop = wp.Sendable && running
			cap.CanResume = false
			cap.CanQueue = true
			cap.CanSteer = false
		default:
			canDeskQueue := codexDesk && !wp.Sendable
			cap.CanSend = wp.Sendable || canDeskQueue
			cap.CanStop = wp.Sendable && running
			cap.CanResume = !live && (transcript != "" || kind == "cursor-cli" || tool == ToolOpencode || tool == ToolPi || (tool == ToolCodex && rawID != ""))
			cap.CanQueue = wp.Sendable || canDeskQueue
			cap.CanSteer = false
		}
		ctxCap, slModel := contextForSession(sess, rawID, nil)
		cap.Context = ctxCap
		curModel := firstOf(model, slModel)
		cap.Controls.Model = ControlCap{Supported: curModel != "", Editable: false, Current: curModel, Options: []string{}}
		cap.Controls.Mode = ControlCap{Supported: mode != "", Editable: false, Current: mode, Options: []string{}}
		cap.Controls.Effort = ControlCap{Supported: false, Editable: false, Current: "", Options: []string{}}
		if live && !cap.CanSend {
			cap.Degraded = &ThreadDegradedState{
				Code:        "no-pane",
				Message:     "This session has no controllable terminal pane.",
				ActionLabel: "Open Settings",
				Action:      degradedActionOpenSettings,
			}
		}
	}

	if tool == ToolClaude {
		cwd = repairClaudeCwd(cwd, transcript)
	}
	cap.CanFork = cwd != "" && gitTop(cwd) != ""
	fillCwdCaps(&cap, cwd, "", false)
	cap.Wave5 = buildThreadWave5Cap(tool, rawID, nil, paneSendable)
	describeControls(&cap)
	return cap, true
}
