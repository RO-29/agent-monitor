package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Local usage of pi: assistant replies in the session files, with the cost pi recorded or an estimate.

type piUsageRow struct {
	at        int64
	model     string
	tok       TokenUsage
	cost      float64
	estimated bool
}

type piUsageFile struct {
	mod  time.Time
	size int64
	rows []piUsageRow
}

type piUsageScanner struct {
	root  string
	files map[string]*piUsageFile
	nowFn func() time.Time
}

func newPiUsageScanner(root string, now func() time.Time) *piUsageScanner {
	if v := os.Getenv("PI_CODING_AGENT_DIR"); v != "" {
		root = filepath.Join(v, "sessions")
	}
	return &piUsageScanner{root: root, files: map[string]*piUsageFile{}, nowFn: now}
}

// scan re-reads only session files whose size or mtime changed; files untouched for a week are dropped.
func (s *piUsageScanner) scan() {
	cut := s.nowFn().Add(-usageWeek - time.Hour)
	seen := map[string]bool{}
	dirs, _ := os.ReadDir(s.root)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(s.root, d.Name()))
		for _, fe := range files {
			fi, err := fe.Info()
			if err != nil || !strings.HasSuffix(fe.Name(), ".jsonl") || fi.ModTime().Before(cut) {
				continue
			}
			p := filepath.Join(s.root, d.Name(), fe.Name())
			seen[p] = true
			if f := s.files[p]; f != nil && f.size == fi.Size() && f.mod.Equal(fi.ModTime()) {
				continue
			}
			s.files[p] = &piUsageFile{mod: fi.ModTime(), size: fi.Size(), rows: readPiUsage(p, cut.UnixMilli())}
		}
	}
	for p := range s.files {
		if !seen[p] {
			delete(s.files, p)
		}
	}
}

func readPiUsage(path string, keepFrom int64) []piUsageRow {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	var rows []piUsageRow
	model := ""
	for {
		line, tooLong, err := piReadLine(r)
		if !tooLong && len(line) > 0 {
			var rec piLine
			if json.Unmarshal(line, &rec) == nil {
				if rec.Type == "model_change" && rec.ModelID != "" {
					model = rec.ModelID
				}
				if row, ok := piUsageRowOf(&rec, model); ok && row.at >= keepFrom {
					rows = append(rows, row)
				}
			}
		}
		if err != nil {
			return rows
		}
	}
}

func piUsageRowOf(rec *piLine, model string) (piUsageRow, bool) {
	m := rec.Message
	if rec.Type != "message" || m == nil || m.Role != "assistant" {
		return piUsageRow{}, false
	}
	u := m.Usage
	row := piUsageRow{at: m.Timestamp, model: m.Model,
		tok: TokenUsage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheCreate: u.CacheWrite}}
	if row.at == 0 {
		row.at = parseRFC3339Ms(rec.Timestamp)
	}
	if row.model == "" {
		row.model = model
	}
	if row.model == "" {
		row.model = "unknown"
	}
	if row.at == 0 || (u.Input == 0 && u.Output == 0 && u.CacheRead == 0 && u.CacheWrite == 0) {
		return piUsageRow{}, false
	}
	if u.Cost != nil {
		row.cost = u.Cost.Total
	} else {
		row.cost, row.estimated = estimateCost(row.model, row.tok), true
	}
	return row, true
}

func (s *piUsageScanner) modelTotals(from int64) map[string]*usageModel {
	out := map[string]*usageModel{}
	for _, f := range s.files {
		for _, row := range f.rows {
			if row.at < from {
				continue
			}
			r := out[row.model]
			if r == nil {
				r = &usageModel{Model: row.model}
				out[row.model] = r
			}
			r.InTokens += row.tok.Input
			r.OutTokens += row.tok.Output
			r.CacheRead += row.tok.CacheRead
			r.CacheWrite += row.tok.CacheCreate
			r.CostUSD += row.cost
			r.Messages++
		}
	}
	return out
}

func (s *piUsageScanner) estimated() bool {
	for _, f := range s.files {
		for _, row := range f.rows {
			if row.estimated {
				return true
			}
		}
	}
	return false
}

func (u *usageLimits) piUsage(now time.Time) agentUsage {
	a := agentUsage{Agent: "pi", Installed: u.installed("pi"), Source: "pi session files", SourcePath: u.pi.root, Windows: []usageWindow{},
		LocalSource: "pi sessions in ~/.pi/agent/sessions: tokens of each reply, cost as recorded by pi or estimated when pi recorded none"}
	a.Local, a.Models = u.local(u.pi.modelTotals, nil, now, u.pi.estimated())
	switch {
	case len(u.pi.files) > 0:
		a.Note = "pi has no plan windows."
	case a.Installed:
		a.Note = "pi is installed, but it has no session from the last 7 days."
	default:
		a.Note = "pi is not installed: no pi binary on PATH or in the known install dirs."
	}
	return a
}
