package main

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Wave 4 additive Claude Code hooks: registration in claudeEvents/agentRegistry and runtime handlers.

var claudeExtraHookEvents = []string{
	"PreCompact",
	"PostCompact",
	"CwdChanged",
	"TaskCreated",
	"TaskCompleted",
}

func init() {
	registerClaudeExtraHookEvents()
}

// registerClaudeExtraHookEvents adds Wave 4 hook events to claudeEvents and agentRegistry without clobbering user hooks.
func registerClaudeExtraHookEvents() {
	seen := make(map[string]bool, len(claudeEvents))
	for _, ev := range claudeEvents {
		seen[ev] = true
	}
	for _, ev := range claudeExtraHookEvents {
		if !seen[ev] {
			claudeEvents = append(claudeEvents, ev)
			seen[ev] = true
		}
	}
	for i := range agentRegistry {
		if agentRegistry[i].ID != "claude" {
			continue
		}
		for j := range agentRegistry[i].Wire {
			if agentRegistry[i].Wire[j].Kind == "hook" {
				agentRegistry[i].Wire[j] = hookStep(hookJSON{
					agent: "claude", file: ".claude/settings.json", events: claudeEvents, script: "claude-hook.sh",
					elem: bucketElem(func(string) int { return 2000 }), fresh: "{\n}\n",
				})
			}
		}
	}
}

type ClaudeExtraHookPayload struct {
	ClaudeHookPayload
	Trigger            string `json:"trigger,omitempty"`
	CustomInstructions string `json:"custom_instructions,omitempty"`
	CompactSummary     string `json:"compact_summary,omitempty"`
	OldCwd             string `json:"old_cwd,omitempty"`
	NewCwd             string `json:"new_cwd,omitempty"`
	TaskID             string `json:"task_id,omitempty"`
	TaskSubject        string `json:"task_subject,omitempty"`
	TaskDescription    string `json:"task_description,omitempty"`
	TeammateName       string `json:"teammate_name,omitempty"`
	TeamName           string `json:"team_name,omitempty"`
}

type claudeHookTask struct {
	ID          string `json:"id"`
	Subject     string `json:"subject,omitempty"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"`
	UpdatedAt   int64  `json:"updatedAt"`
}

type claudeHookSessionMeta struct {
	Compacting         bool                      `json:"compacting,omitempty"`
	LastCompactAt      int64                     `json:"lastCompactAt,omitempty"`
	LastCompactTrigger string                    `json:"lastCompactTrigger,omitempty"`
	LastCompactSummary string                    `json:"lastCompactSummary,omitempty"`
	LastOldCwd         string                    `json:"lastOldCwd,omitempty"`
	LastNewCwd         string                    `json:"lastNewCwd,omitempty"`
	Tasks              map[string]claudeHookTask `json:"tasks,omitempty"`
}

var claudeHookMeta = struct {
	mu   sync.Mutex
	byID map[string]*claudeHookSessionMeta
}{byID: map[string]*claudeHookSessionMeta{}}

func claudeHookMetaFor(sessionID string) *claudeHookSessionMeta {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return nil
	}
	claudeHookMeta.mu.Lock()
	defer claudeHookMeta.mu.Unlock()
	m := claudeHookMeta.byID[id]
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.Tasks) > 0 {
		cp.Tasks = make(map[string]claudeHookTask, len(m.Tasks))
		for k, v := range m.Tasks {
			cp.Tasks[k] = v
		}
	}
	return &cp
}

func resetClaudeHookMeta() {
	claudeHookMeta.mu.Lock()
	claudeHookMeta.byID = map[string]*claudeHookSessionMeta{}
	claudeHookMeta.mu.Unlock()
}

func updateClaudeHookMeta(fullID string, fn func(m *claudeHookSessionMeta)) {
	claudeHookMeta.mu.Lock()
	defer claudeHookMeta.mu.Unlock()
	m := claudeHookMeta.byID[fullID]
	if m == nil {
		m = &claudeHookSessionMeta{}
		claudeHookMeta.byID[fullID] = m
	}
	fn(m)
}

func isClaudeExtraHookEvent(event string) bool {
	switch event {
	case "PreCompact", "PostCompact", "CwdChanged", "TaskCreated", "TaskCompleted":
		return true
	default:
		return false
	}
}

// handleClaudeExtraHook processes PreCompact, PostCompact, CwdChanged, TaskCreated, and TaskCompleted events.
func handleClaudeExtraHook(s *Store, tool Tool, p ClaudeExtraHookPayload) bool {
	evt := strings.TrimSpace(p.HookEventName)
	if !isClaudeExtraHookEvent(evt) {
		return false
	}
	if s == nil || p.SessionID == "" || codexInternalCwd(tool, p.Cwd) {
		return true
	}

	fullID := sid(tool, p.SessionID)
	prev := s.Get(fullID)
	now := time.Now().UnixMilli()
	msg := firstOf(strings.TrimSpace(p.Message), strings.TrimSpace(p.Reason))

	in := UpsertInput{
		Tool:      tool,
		SessionID: p.SessionID,
		EventKind: evt,
	}
	if cwd := strings.TrimSpace(p.Cwd); cwd != "" {
		in.Cwd, in.HasCwd = cwd, true
	}
	if p.PermissionMode != "" {
		mode := normalizeClaudePermissionMode(p.PermissionMode)
		if mode == "" {
			mode = p.PermissionMode
		}
		in.Mode, in.HasMode = mode, true
	}
	if p.TranscriptPath != "" {
		in.TranscriptPath, in.HasTranscript = p.TranscriptPath, true
		if tool == ToolClaude {
			learnClaudeDir(p.TranscriptPath)
		}
		WakeTail(p.TranscriptPath)
	}

	switch evt {
	case "PreCompact":
		trigger := strings.TrimSpace(p.Trigger)
		txt := firstOf(trigger, msg, "compacting context")
		in.EventText = txt
		if prev == nil || prev.State != StateAwaitingPermission {
			in.State, in.HasState = StateRunning, true
		}
		updateClaudeHookMeta(fullID, func(m *claudeHookSessionMeta) {
			m.Compacting = true
			m.LastCompactTrigger = trigger
		})

	case "PostCompact":
		trigger := strings.TrimSpace(p.Trigger)
		summary := strings.TrimSpace(p.CompactSummary)
		txt := firstOf(summary, trigger, msg, "context compacted")
		in.EventText = txt
		if summary != "" {
			in.Message, in.HasMessage = clipString(summary, 400), true
		}
		if prev == nil {
			in.State, in.HasState = StateRunning, true
		}
		updateClaudeHookMeta(fullID, func(m *claudeHookSessionMeta) {
			m.Compacting = false
			m.LastCompactAt = now
			if trigger != "" {
				m.LastCompactTrigger = trigger
			}
			if summary != "" {
				m.LastCompactSummary = summary
			}
		})

	case "CwdChanged":
		oldCwd := strings.TrimSpace(p.OldCwd)
		newCwd := strings.TrimSpace(firstOf(p.NewCwd, p.Cwd))
		if newCwd != "" {
			in.Cwd, in.HasCwd = newCwd, true
			if pathExists(newCwd) {
				if _, br := gitInfo(newCwd); br != "" {
					in.Branch, in.HasBranch = br, true
				}
			}
		}
		if oldCwd != "" && newCwd != "" && oldCwd != newCwd {
			in.EventText = oldCwd + " -> " + newCwd
		} else {
			in.EventText = firstOf(newCwd, msg, "cwd changed")
		}
		if prev == nil {
			in.State, in.HasState = StateRunning, true
		}
		updateClaudeHookMeta(fullID, func(m *claudeHookSessionMeta) {
			m.LastOldCwd = oldCwd
			m.LastNewCwd = newCwd
		})

	case "TaskCreated":
		subject := strings.TrimSpace(p.TaskSubject)
		desc := strings.TrimSpace(p.TaskDescription)
		taskID := strings.TrimSpace(firstOf(p.TaskID, subject))
		in.EventText = firstOf(subject, desc, taskID, msg, "task created")
		if prev == nil || (prev.State != StateAwaitingPermission && prev.State != StateAwaitingInput) {
			in.State, in.HasState = StateRunning, true
		}
		if taskID != "" {
			updateClaudeHookMeta(fullID, func(m *claudeHookSessionMeta) {
				if m.Tasks == nil {
					m.Tasks = map[string]claudeHookTask{}
				}
				m.Tasks[taskID] = claudeHookTask{
					ID:          taskID,
					Subject:     subject,
					Description: desc,
					Status:      "created",
					UpdatedAt:   now,
				}
			})
		}

	case "TaskCompleted":
		subject := strings.TrimSpace(p.TaskSubject)
		desc := strings.TrimSpace(p.TaskDescription)
		taskID := strings.TrimSpace(firstOf(p.TaskID, subject))
		in.EventText = firstOf(subject, desc, taskID, msg, "task completed")
		if prev == nil {
			in.State, in.HasState = StateRunning, true
		}
		if taskID != "" {
			updateClaudeHookMeta(fullID, func(m *claudeHookSessionMeta) {
				if m.Tasks == nil {
					m.Tasks = map[string]claudeHookTask{}
				}
				prevTask := m.Tasks[taskID]
				m.Tasks[taskID] = claudeHookTask{
					ID:          taskID,
					Subject:     firstOf(subject, prevTask.Subject),
					Description: firstOf(desc, prevTask.Description),
					Status:      "completed",
					UpdatedAt:   now,
				}
			})
		}
	}

	s.Upsert(in)
	if tool == ToolClaude && p.TranscriptPath != "" && !claudeTailed(p.SessionID) {
		ensureClaudeTail(s, p.TranscriptPath, p.SessionID, firstOf(in.Cwd, p.Cwd))
	}
	return true
}

// handleClaudeHookJSON parses a Claude hook JSON payload and dispatches Wave 4 or base hook handlers.
func handleClaudeHookJSON(s *Store, tool Tool, raw []byte) error {
	var p ClaudeExtraHookPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if handleClaudeExtraHook(s, tool, p) {
		return nil
	}
	handleHook(s, tool, p.ClaudeHookPayload)
	return nil
}
