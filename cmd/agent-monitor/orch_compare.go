package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	compareMinRuns = 2
	compareMaxRuns = 4
)

// orchCompareRunIn picks the agent and model of one parallel run.
type orchCompareRunIn struct {
	Agent          string `json:"agent"`
	Model          string `json:"model,omitempty"`
	Sandbox        string `json:"sandbox,omitempty"`
	ApprovalPolicy string `json:"approvalPolicy,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
}

type orchCompareIn struct {
	Cwd         string             `json:"cwd"`
	Prompt      string             `json:"prompt"`
	Attachments []string           `json:"attachments,omitempty"`
	Runs        []orchCompareRunIn `json:"runs"`
}

type orchCompareStat struct {
	Files int `json:"files"`
	Add   int `json:"add"`
	Del   int `json:"del"`
}

type orchCompareFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Add    int    `json:"add"`
	Del    int    `json:"del"`
}

type orchCompareRun struct {
	ThreadID   string            `json:"threadId"`
	Agent      string            `json:"agent"`
	Model      string            `json:"model"`
	State      string            `json:"state"`
	Cost       float64           `json:"cost"`
	DurationMs int64             `json:"durationMs"`
	Stat       orchCompareStat   `json:"stat"`
	Files      []orchCompareFile `json:"diffStat"`
	Tests      string            `json:"tests"` // pass | fail | "" when unknown
	Branch     string            `json:"branch,omitempty"`
	Worktree   bool              `json:"worktree"`
	Merged     bool              `json:"merged"`
	DiffError  string            `json:"diffError,omitempty"`
}

var reTestCmd = regexp.MustCompile(`\b(go test|npm (run )?test|yarn test|pnpm test|bun test|pytest|jest|vitest|cargo test|make test)\b`)

// testStatusOf reads the newest test command in the thread: its exit code tells pass or fail.
func testStatusOf(items []OItem) string {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Command == "" || it.ExitCode == nil || !reTestCmd.MatchString(it.Command) {
			continue
		}
		if *it.ExitCode == 0 {
			return "pass"
		}
		return "fail"
	}
	return ""
}

// durationOf sums the turns; a turn that still runs counts up to now.
func durationOf(runs []ORun, now int64) int64 {
	var d int64
	for _, r := range runs {
		end := r.EndedAt
		if end == 0 {
			end = now
		}
		if r.StartedAt > 0 && end > r.StartedAt {
			d += end - r.StartedAt
		}
	}
	return d
}

// compareRunOf builds one column of the comparison from data already loaded.
func compareRunOf(th *OThread, runs []ORun, items []OItem, cost float64, files []orchDiffFile, now int64) orchCompareRun {
	out := orchCompareRun{
		ThreadID: th.ID, Agent: th.Agent, Model: th.Model, State: th.Status, Cost: cost,
		DurationMs: durationOf(runs, now), Tests: testStatusOf(items), Files: []orchCompareFile{},
		Worktree: th.Worktree != nil && !th.Worktree.Removed, Merged: th.Merge != nil,
	}
	if th.Worktree != nil {
		out.Branch = th.Worktree.Branch
	}
	for _, f := range files {
		out.Files = append(out.Files, orchCompareFile{Path: f.Path, Status: f.Status, Add: f.Add, Del: f.Del})
		out.Stat.Add += f.Add
		out.Stat.Del += f.Del
	}
	out.Stat.Files = len(files)
	return out
}

func (s *OrchStore) ensureCompare() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS compare_runs(group_id TEXT, thread_id TEXT, ord INTEGER, PRIMARY KEY(group_id, thread_id))`)
	return err
}

func (s *OrchStore) addCompareGroup(group string, ids []string) error {
	if err := s.ensureCompare(); err != nil {
		return err
	}
	return s.write(func(t *orchTx) error {
		for i, id := range ids {
			if _, err := t.tx.Exec(`INSERT OR REPLACE INTO compare_runs(group_id, thread_id, ord) VALUES(?,?,?)`, group, id, i); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *OrchStore) compareGroup(group string) ([]string, error) {
	if err := s.ensureCompare(); err != nil {
		return nil, err
	}
	var ids []string
	err := s.read(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT thread_id FROM compare_runs WHERE group_id=? ORDER BY ord`, group)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// StartCompare starts one driven thread per run, each in its own worktree; a failure closes those already started.
func (m *OrchManager) StartCompare(in orchCompareIn) (string, []*OThread, error) {
	if len(in.Runs) < compareMinRuns || len(in.Runs) > compareMaxRuns {
		return "", nil, orchBadRequest("runs must hold 2 to 4 entries")
	}
	if strings.TrimSpace(in.Prompt) == "" || strings.TrimSpace(in.Cwd) == "" {
		return "", nil, orchBadRequest("cwd and prompt are required")
	}
	var made []*OThread
	for _, r := range in.Runs {
		th, err := m.CreateThread(orchCreate{Agent: r.Agent, Cwd: in.Cwd, Prompt: in.Prompt, Model: r.Model, Sandbox: r.Sandbox,
			ApprovalPolicy: r.ApprovalPolicy, PermissionMode: r.PermissionMode, Workspace: "worktree", Attachments: in.Attachments})
		if err != nil {
			for _, t := range made {
				_ = m.Close(t.ID)
			}
			return "", nil, err
		}
		made = append(made, th)
	}
	group := orchID("cmp_")
	ids := make([]string, len(made))
	for i, t := range made {
		ids[i] = t.ID
	}
	if err := m.store.addCompareGroup(group, ids); err != nil {
		return "", nil, err
	}
	return group, made, nil
}

// Compare loads every run of a group with its cost, duration, test status and diff stat against its base.
func (m *OrchManager) Compare(group string, now int64) ([]orchCompareRun, error) {
	ids, err := m.store.compareGroup(group)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, &orchHTTPError{http.StatusNotFound, "unknown compare group"}
	}
	costs := m.ThreadCosts()
	out := make([]orchCompareRun, 0, len(ids))
	for _, id := range ids {
		d, err := m.store.ThreadDetail(id)
		if err != nil {
			continue // a deleted thread leaves a gap, not an error
		}
		files, derr := m.compareFiles(d.Thread)
		run := compareRunOf(d.Thread, d.Runs, d.Items, costs[id], files, now)
		if derr != nil {
			run.DiffError = derr.Error()
		}
		out = append(out, run)
	}
	return out, nil
}

func (m *OrchManager) compareFiles(th *OThread) ([]orchDiffFile, error) {
	if th.Worktree == nil || th.Worktree.Removed {
		return nil, nil
	}
	root := gitTop(th.Cwd)
	if root == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	a, err := m.resolveTree(ctx, th, root, "base")
	if err != nil {
		return nil, err
	}
	b, err := m.resolveTree(ctx, th, root, "worktree")
	if err != nil {
		return nil, err
	}
	files, _, err := diffTrees(ctx, root, a, b, "", false)
	return files, err
}

func (m *OrchManager) compareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/compare", func(w http.ResponseWriter, r *http.Request) {
		var in orchCompareIn
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		for _, run := range in.Runs {
			if denyNoApprovals(w, r, run.ApprovalPolicy, run.PermissionMode, run.Sandbox) {
				return
			}
		}
		group, threads, err := m.StartCompare(in)
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, map[string]any{"group": group, "threads": threads})
	})
	mux.HandleFunc("GET /api/compare/{group}", func(w http.ResponseWriter, r *http.Request) {
		runs, err := m.Compare(r.PathValue("group"), time.Now().UnixMilli())
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"group": r.PathValue("group"), "runs": runs})
	})
}
