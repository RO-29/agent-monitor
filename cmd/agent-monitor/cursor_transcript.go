package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Cursor agent transcripts: ~/.cursor/projects/<ws>/agent-transcripts/<id>/<id>.jsonl, one message per line.
// Lines carry no time; a prompt's <timestamp> dates its turn, and the file time ends the last one.

type cursorTLine struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Status  string `json:"status"`
	Error   string `json:"error"`
	Message *struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

var cursorTCache = struct {
	mu sync.Mutex
	m  map[string]cursorParsed
}{m: map[string]cursorParsed{}}

func isCursorTranscript(path string) bool {
	return strings.HasSuffix(path, ".jsonl") && strings.Contains(path, "/agent-transcripts/")
}

// cursorTranscriptItems reads a Cursor agent transcript into items and runs; cached until the file changes.
// cursorTranscriptFirstPrompt reads a bounded prefix of a JSONL transcript to derive a short title.
func cursorTranscriptFirstPrompt(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 16<<10), 256<<10)
	for lines := 0; lines < 200 && sc.Scan(); lines++ {
		var l cursorTLine
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.Message == nil || l.Role != "user" {
			continue
		}
		var rawText string
		for _, p := range l.Message.Content {
			if p.Type == "text" {
				rawText += p.Text
			}
		}
		q, isSystemNotice := cleanCursorUserText(rawText)
		if q != "" && !isSystemNotice {
			return clipString(cursorPromptTitle(q), 80)
		}
	}
	return ""
}

func cursorTranscriptSessionID(path string) string {
	base := filepath.Base(path)
	if id, ok := strings.CutSuffix(base, ".jsonl"); ok && terminalResumePattern.MatchString(id) {
		return id
	}
	if parent := filepath.Base(filepath.Dir(path)); terminalResumePattern.MatchString(parent) {
		return parent
	}
	return ""
}

func cursorTranscriptItems(threadID, path string) ([]*OItem, []*ORun, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	stamp := fmt.Sprintf("%d/%d", st.Size(), st.ModTime().UnixNano())
	cacheKey := threadID + "\x00" + path
	cursorTCache.mu.Lock()
	if c, ok := cursorTCache.m[cacheKey]; ok && c.stamp == stamp {
		items, runs := c.items, c.runs
		cursorTCache.mu.Unlock()
		return items, runs, nil
	}
	cursorTCache.mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	items, runs := cursorTranscriptBuild(threadID, bufio.NewScanner(f), st.ModTime().UnixMilli())
	cursorTCache.mu.Lock()
	if len(cursorTCache.m) > 32 {
		for k := range cursorTCache.m {
			delete(cursorTCache.m, k)
			if len(cursorTCache.m) <= 16 {
				break
			}
		}
	}
	cursorTCache.m[cacheKey] = cursorParsed{stamp: stamp, items: items, runs: runs}
	cursorTCache.mu.Unlock()
	return items, runs, nil
}

func cursorTranscriptBuild(threadID string, sc *bufio.Scanner, fileAt int64) ([]*OItem, []*ORun) {
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var items []*OItem
	var runs []*ORun
	var run *ORun
	ts := fileAt
	n := 0
	add := func(it *OItem) {
		n++
		it.ID, it.ThreadID, it.StartedAt = sanitizeCursorID(fmt.Sprintf("%s@t%d", threadID, n)), threadID, ts
		if it.EndedAt == 0 && it.Status == "completed" {
			it.EndedAt = ts
		}
		if run != nil {
			it.RunID = run.ID
		}
		items = append(items, it)
	}
	end := func(at int64) {
		if run != nil && run.Status == "running" {
			run.Status, run.EndedAt = "completed", max(at, run.StartedAt)
		}
	}
	endTurn := func(l cursorTLine) {
		switch l.Status {
		case "error":
			if run != nil && run.Status == "running" {
				run.Status, run.EndedAt = "failed", max(ts, run.StartedAt)
				add(&OItem{Kind: "error", Status: "failed", Text: firstOf(l.Error, "The turn failed"), EndedAt: ts})
			}
		case "aborted":
			if run != nil && run.Status == "running" {
				run.Status, run.EndedAt = "interrupted", max(ts, run.StartedAt)
			}
		default:
			end(ts)
		}
	}
	for sc.Scan() {
		var l cursorTLine
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if l.Type == "turn_ended" {
			endTurn(l)
			continue
		}
		if l.Message == nil {
			continue
		}
		switch l.Role {
		case "user":
			var rawText string
			for _, p := range l.Message.Content {
				if p.Type == "text" {
					rawText += p.Text
				}
			}
			if t := reCursorTime.FindStringSubmatch(rawText); t != nil {
				if at := parseCursorTime(t[1]); at > 0 {
					ts = at
				}
			}
			q, isSystemNotice := cleanCursorUserText(rawText)
			if q == "" {
				continue
			}
			if isSystemNotice {
				add(&OItem{Kind: "other", Command: "notice", Status: "completed", Text: q, EndedAt: ts})
				continue
			}
			end(ts)
			run = &ORun{ID: sanitizeCursorID(fmt.Sprintf("%s@r%d", threadID, len(runs))), ThreadID: threadID, Index: len(runs), Prompt: q, Status: "running", StartedAt: ts}
			runs = append(runs, run)
			add(&OItem{Kind: "user", Status: "completed", Text: q})
		case "assistant":
			for _, p := range l.Message.Content {
				switch p.Type {
				case "text":
					thinks, text := splitCursorThinking(p.Text)
					for _, t := range thinks {
						add(&OItem{Kind: "reasoning", Status: "completed", Text: t})
					}
					if text != "" {
						add(&OItem{Kind: "agent", Status: "completed", Text: text})
					}
				case "tool_use":
					it := cursorToolItem(cursorPart{ToolName: p.Name, Args: p.Input})
					it.Status = "completed" // the transcript keeps no results; a later line means the call returned
					add(it)
				}
			}
		}
	}
	// The newest turn ends at the file's last write once Cursor marked it ended.
	if run != nil && run.Status != "running" && run.EndedAt == run.StartedAt && fileAt > run.EndedAt {
		run.EndedAt = fileAt
	}
	return items, runs
}

func cursorEditPath(in json.RawMessage) string {
	var a map[string]any
	_ = json.Unmarshal(cursorUnwrapJSON(in), &a)
	for _, k := range []string{"relativeWorkspacePath", "path", "file_path", "target_file", "targetFile", "filePath", "effectiveUri"} {
		if v, _ := a[k].(string); v != "" {
			return v
		}
	}
	return ""
}
