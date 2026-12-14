package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ── codex ──

var codexShellTools = map[string]bool{"exec": true, "exec_command": true, "shell": true, "local_shell": true, "shell_command": true, "container.exec": true}

func (p *wParser) codexDup(text string, ts int64) bool {
	k := dupKey(text)
	if prev, ok := p.dup[k]; ok && abs64(ts-prev) < codexDupWindowMs {
		return true
	}
	if len(p.dup) > 64 {
		p.dup = map[string]int64{}
	}
	p.dup[k] = ts
	return false
}

func (p *wParser) codexText(off int64, n int, kind, text string, ts int64) {
	if strings.TrimSpace(text) == "" || p.codexDup(kind+"|"+text, ts) {
		return
	}
	p.add(off, n, &OItem{Kind: kind, Status: "completed", Text: text, StartedAt: ts, EndedAt: ts})
}

func (p *wParser) codexLine(off int64, b []byte, start bool) {
	var rec codexLineRec
	if json.Unmarshal(b, &rec) != nil {
		return
	}
	if codexSkipTop[rec.Type] || len(rec.Payload) == 0 || rec.Payload[0] != '{' {
		return
	}
	var pl wCodexPayload
	if json.Unmarshal(rec.Payload, &pl) != nil {
		return
	}
	ts := parseTimestamp(rec.Timestamp)
	if start {
		if pl.Type == "entered_review_mode" {
			p.startCmdTurn(off, ts, slashCmd{Name: "/review", Args: strings.TrimSpace(pl.UserFacingHint)}, "")
			p.review, p.slash = p.slash, nil
			return
		}
		if cmd, ok := codexUserShell(rec.Type, &pl); ok {
			// A ! command before any prompt opens its own turn, as a leading Claude local command does.
			p.startTurn(off, ts, "")
			p.cur.run.Prompt = "!" + cmd
			p.touch(off, ts)
			p.codexEvent(off, ts, &pl)
			p.endRun(off, ts, "completed")
			return
		}
		p.startTurn(off, ts, codexPromptOf(rec.Type, &pl))
		return
	}
	switch rec.Type {
	case "turn_context":
		if pl.Model != "" {
			p.model = pl.Model
		}
		if pl.Cwd != "" {
			p.cwd = pl.Cwd
		}
		return
	case "compacted":
		p.codexCompacted(off, ts)
		return
	}
	if p.cur == nil {
		return
	}
	p.touch(off, ts)
	switch rec.Type {
	case "event_msg":
		p.codexEvent(off, ts, &pl)
	case "response_item":
		p.codexResponseItem(off, ts, &pl)
	}
}

func (p *wParser) codexCompacted(off, ts int64) {
	if p.cur == nil || abs64(ts-p.lastCmp) < 5_000 {
		return
	}
	p.lastCmp = ts
	p.add(off, 0, &OItem{Kind: "other", Status: "completed", Text: "Context compacted", StartedAt: ts, EndedAt: ts})
}

func (p *wParser) codexEvent(off, ts int64, pl *wCodexPayload) {
	switch pl.Type {
	case "agent_message":
		p.codexText(off, 0, "agent", pl.Message, ts)
	case "agent_reasoning":
		p.codexText(off, 0, "reasoning", pl.Text, ts)
	case "task_complete":
		if last := pl.LastAgentMessage; last != "" {
			p.codexText(off, 1, "agent", last, ts)
		}
		p.endRun(off, ts, "completed")
	case "turn_aborted":
		p.endRun(off, ts, "interrupted")
	case "context_compacted":
		p.codexCompacted(off, ts)
	case "error":
		p.add(off, 0, &OItem{Kind: "error", Status: "failed", Text: firstOf(pl.Message, "error"), StartedAt: ts, EndedAt: ts})
	case "token_count":
		var info map[string]any
		if json.Unmarshal(pl.Info, &info) != nil || info == nil {
			return
		}
		d := codexUsageDelta(info, &p.prevTot)
		t := p.cur
		t.tok.Input += d.Input
		t.tok.CacheRead += d.CacheRead
		t.tok.Output += d.Output
		p.setUsage(off)
	case "exec_command_end", "mcp_tool_call_end", "patch_apply_end", "web_search_end":
		wi := p.pending[pl.CallID]
		if wi == nil {
			return
		}
		delete(p.pending, pl.CallID)
		status, out := "completed", ""
		var exit *int
		switch pl.Type {
		case "exec_command_end":
			out = firstOf(pl.AggregatedOutput, pl.Stdout)
			if pl.Stderr != "" && pl.AggregatedOutput == "" {
				out += "\n" + pl.Stderr
			}
			code := 0
			if pl.ExitCode != nil {
				code = int(*pl.ExitCode)
			}
			exit = &code
			if code != 0 {
				status = "failed"
			}
		case "mcp_tool_call_end":
			var res map[string]any
			_ = json.Unmarshal(pl.Result, &res)
			out = codexExtractMCPResult(res)
			if _, isErr := res["Err"]; isErr {
				status = "failed"
			}
			wi.it.Kind = "mcp"
		case "patch_apply_end":
			out = pl.Stdout + pl.Stderr
			if pl.Success != nil && !*pl.Success {
				status = "failed"
			}
		}
		p.complete(off, wi, status, ts, out, exit)
	case "item_completed":
		if pl.Item != nil {
			p.codexItem(off, ts, pl)
		}
	case "exited_review_mode":
		if wi, r := p.review, pl.ReviewOutput; wi != nil && r != nil {
			out := strings.Join(nonEmpty(r.Correctness, r.Explanation), "\n")
			if n := len(r.Findings); n > 0 {
				out += fmt.Sprintf("\n%d findings", n)
			}
			p.complete(off, wi, "", ts, strings.TrimSpace(out), nil)
		}
		p.review = nil
	case "thread_goal_updated":
		// Only the record that creates a goal is the user's /goal; later ones are progress.
		if g := pl.Goal; g != nil && g.Objective != "" && g.CreatedAt == g.UpdatedAt {
			c := slashCmd{Name: "/goal", Args: g.Objective}
			p.add(off, 0, &OItem{Kind: "command", By: "user", Status: "completed", Text: c.Name, Command: c.line(), StartedAt: ts, EndedAt: ts})
		}
	}
}

func (p *wParser) codexResponseItem(off, ts int64, pl *wCodexPayload) {
	switch pl.Type {
	case "message":
		if pl.Role == "assistant" {
			p.codexText(off, 0, "agent", codexFlattenContent(rawToAny(pl.Content)), ts)
		}
	case "reasoning":
		var sum []struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(pl.Summary, &sum)
		var parts []string
		for _, s := range sum {
			parts = append(parts, s.Text)
		}
		p.codexText(off, 0, "reasoning", strings.Join(parts, "\n\n"), ts)
	case "function_call", "custom_tool_call", "web_search_call":
		name := pl.Name
		if pl.Type == "web_search_call" {
			name = "web_search"
		}
		if name == "" || name == "exec" { // "exec" wraps a script; its calls arrive as item_completed records
			return
		}
		args := pl.Input
		if args == "" && len(pl.Arguments) > 0 {
			if pl.Arguments[0] == '"' {
				_ = json.Unmarshal(pl.Arguments, &args)
			} else {
				args = string(pl.Arguments)
			}
		}
		it := codexToolOItem(name, args, p.cwd)
		it.Status, it.StartedAt = "started", ts
		if pl.CallID != "" {
			it.ID = p.thread + "/" + pl.CallID
		}
		if wi := p.add(off, 0, it); wi != nil && pl.CallID != "" {
			p.pending[pl.CallID] = wi
		}
	case "function_call_output", "custom_tool_call_output":
		wi := p.pending[pl.CallID]
		if wi == nil {
			return
		}
		out := ""
		if len(pl.Output) > 0 && pl.Output[0] == '"' {
			_ = json.Unmarshal(pl.Output, &out)
		} else {
			out = codexFlattenContent(rawToAny(pl.Output))
		}
		var exit *int
		status := "completed"
		if wi.it.Kind == "command" {
			var meta struct {
				Output   string `json:"output"`
				Metadata struct {
					ExitCode *int `json:"exit_code"`
				} `json:"metadata"`
			}
			if json.Unmarshal([]byte(out), &meta) == nil && meta.Metadata.ExitCode != nil {
				exit, out = meta.Metadata.ExitCode, meta.Output
			} else if mm := reExitCode.FindStringSubmatch(out[:min(len(out), 200)]); mm != nil {
				code, _ := strconv.Atoi(mm[1])
				exit = &code
			}
			if exit != nil && *exit != 0 {
				status = "failed"
			}
		} else if wi.it.Command == "AskUserQuestion" {
			out = codexQuestionOutput(out)
		}
		// exec_command_end may still follow with the authoritative exit code.
		p.complete(off, wi, status, ts, out, exit)
		if wi.it.Kind != "command" && wi.it.Kind != "mcp" && wi.it.Kind != "fileChange" {
			delete(p.pending, pl.CallID)
		}
	}
}

// codexToolOItem maps a pre-item_completed Codex tool call to an item.
func codexToolOItem(name, args, cwd string) *OItem {
	it := &OItem{Kind: "other", Command: name, Text: codexToolResource(name, args)}
	var in map[string]any
	_ = json.Unmarshal([]byte(args), &in)
	switch {
	case codexShellTools[name]:
		it.Kind, it.Command, it.Text = "command", shellCommandOf(in), ""
		it.Cwd = firstOf(claudeStr(in, "workdir"), cwd)
	case name == "apply_patch":
		it.Kind, it.Command = "fileChange", ""
		patch := args
		if s := claudeStr(in, "input", "patch"); s != "" {
			patch = s
		}
		it.Files = patchFileStats(patch)
		var paths []string
		for _, f := range it.Files {
			paths = append(paths, f.Path)
		}
		it.Text = strings.Join(paths, "\n")
	case strings.HasPrefix(name, "mcp__"):
		it.Kind = "mcp"
	case name == "web_search":
		it.Kind = "web"
	case name == "update_plan":
		it.Kind, it.Command, it.Text = "plan", "", args
	case name == "request_user_input" || name == "request_user_input_async":
		it.Kind, it.Command = "other", "AskUserQuestion"
		it.Text = firstOf(codexQuestionSummary(in), "Question for you")
	}
	return it
}

func codexQuestionSummary(in map[string]any) string {
	qs, _ := in["questions"].([]any)
	var parts []string
	for _, q := range qs {
		m, ok := q.(map[string]any)
		if !ok {
			continue
		}
		hdr := strings.TrimSpace(claudeStr(m, "header"))
		txt := strings.TrimSpace(firstOf(claudeStr(m, "question"), claudeStr(m, "prompt"), hdr))
		if txt == "" {
			continue
		}
		if hdr != "" && !strings.EqualFold(hdr, txt) {
			parts = append(parts, hdr+": "+txt)
		} else {
			parts = append(parts, txt)
		}
	}
	return strings.Join(parts, "\n")
}

// codexQuestionOutput formats request_user_input JSON answer payloads into readable "key: answer" lines.
func codexQuestionOutput(raw string) string {
	var parsed struct {
		Answers map[string]any `json:"answers"`
	}
	if json.Unmarshal([]byte(raw), &parsed) != nil || len(parsed.Answers) == 0 {
		return raw
	}
	keys := make([]string, 0, len(parsed.Answers))
	for k := range parsed.Answers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		switch v := parsed.Answers[k].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				lines = append(lines, k+": "+strings.TrimSpace(v))
			}
		case map[string]any:
			if arr, ok := v["answers"].([]any); ok {
				var vals []string
				for _, item := range arr {
					if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
						vals = append(vals, s)
					}
				}
				if len(vals) > 0 {
					lines = append(lines, k+": "+strings.Join(vals, ", "))
				}
			}
		case []any:
			var vals []string
			for _, item := range v {
				if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
					vals = append(vals, s)
				}
			}
			if len(vals) > 0 {
				lines = append(lines, k+": "+strings.Join(vals, ", "))
			}
		}
	}
	if len(lines) == 0 {
		return raw
	}
	return strings.Join(lines, "\n")
}

// patchFileStats counts added and removed lines per file of an apply_patch body.
func patchFileStats(patch string) []OFile {
	var out []OFile
	var cur *OFile
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "*** Add File: "):
			out = append(out, OFile{Path: strings.TrimSpace(l[14:]), Kind: "add"})
			cur = &out[len(out)-1]
		case strings.HasPrefix(l, "*** Update File: "):
			out = append(out, OFile{Path: strings.TrimSpace(l[17:]), Kind: "update"})
			cur = &out[len(out)-1]
		case strings.HasPrefix(l, "*** Delete File: "):
			out = append(out, OFile{Path: strings.TrimSpace(l[17:]), Kind: "delete"})
			cur = nil
		case cur == nil || strings.HasPrefix(l, "***"):
		case strings.HasPrefix(l, "+"):
			cur.Add++
		case strings.HasPrefix(l, "-"):
			cur.Del++
		}
	}
	return out
}

func (p *wParser) codexItem(off, ts int64, pl *wCodexPayload) {
	ci := pl.Item
	startTs, endTs := pl.StartedAtMs, pl.CompletedAtMs
	if startTs == 0 {
		startTs = ts - ci.Duration.ms()
	}
	if endTs == 0 {
		endTs = startTs + ci.Duration.ms()
	}
	it := &OItem{Status: codexStatus(strings.ToLower(ci.Status), "completed"), StartedAt: startTs, EndedAt: endTs}
	if ci.ID != "" {
		it.ID = p.thread + "/" + ci.ID
	}
	switch ci.Type {
	case "UserMessage":
		return
	case "AgentMessage":
		p.codexText(off, 0, "agent", codexFlattenContent(rawToAny(ci.Content)), ts)
		return
	case "Reasoning":
		p.codexText(off, 0, "reasoning", strings.Join(ci.SummaryText, "\n\n"), ts)
		return
	case "ContextCompaction":
		p.codexCompacted(off, ts)
		return
	case "CommandExecution":
		s := codexCommandString(ci.Command)
		it.Kind, it.Command, it.Cwd = "command", s, strings.TrimPrefix(ci.Cwd, "file://")
		if ci.Source == "user_shell" {
			it.By, it.Text = "user", "Shell command"
		}
		it.Output = clipString(ci.AggregatedOutput, orchOutputCap)
		if ci.ExitCode != nil {
			code := int(*ci.ExitCode)
			it.ExitCode = &code
			if code != 0 {
				it.Status = "failed"
			}
		}
	case "FileChange":
		it.Kind = "fileChange"
		paths := make([]string, 0, len(ci.Changes))
		for path := range ci.Changes {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			var ch struct {
				Type        string `json:"type"`
				Content     string `json:"content"`
				UnifiedDiff string `json:"unified_diff"`
			}
			_ = json.Unmarshal(ci.Changes[path], &ch)
			f := OFile{Path: path, Kind: ch.Type}
			if ch.UnifiedDiff != "" {
				f.Add, f.Del = diffCounts(ch.Type, ch.UnifiedDiff)
			} else if ch.Type == "add" {
				f.Add = claudeLines(ch.Content)
			} else if ch.Type == "delete" {
				f.Del = claudeLines(ch.Content)
			}
			it.Files = append(it.Files, f)
		}
		it.Text = strings.Join(paths, "\n")
		it.Output = clipString(ci.Stderr, orchOutputCap)
	case "McpToolCall":
		it.Kind, it.Text = "mcp", ci.Server+"."+ci.Tool
		var res map[string]any
		_ = json.Unmarshal(ci.Result, &res)
		if res != nil {
			it.Output = clipString(codexExtractMCPResult(map[string]any{"Ok": res}), orchOutputCap)
		}
		if len(ci.Error) > 0 && string(ci.Error) != "null" {
			it.Status = "failed"
			it.Output = clipString(string(ci.Error)+"\n"+it.Output, orchOutputCap)
		}
	case "Extension":
		it.Kind, it.Text = "other", ci.Kind
		if strings.HasPrefix(ci.Kind, "web.") {
			it.Kind = "web"
			var a struct {
				Queries []string `json:"queries"`
				URL     string   `json:"url"`
			}
			_ = json.Unmarshal(ci.Action, &a)
			it.Text = firstOf(ci.Query, firstOf(strings.Join(a.Queries, "\n"), a.URL))
		}
	case "ImageView":
		it.Kind, it.Text = "other", "Viewed image "+ci.Path
	case "SubAgentActivity":
		it.Kind, it.Text = "other", strings.TrimSpace("Subagent "+ci.Kind+" "+ci.AgentPath)
	case "Plan", "TodoList":
		it.Kind, it.Text = "plan", firstOf(ci.Text, codexFlattenContent(rawToAny(ci.Content)))
	default:
		it.Kind, it.Text = "other", ci.Type
	}
	p.add(off, 0, it)
}
