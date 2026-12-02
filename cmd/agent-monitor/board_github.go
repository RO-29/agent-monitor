package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ghRepoRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	ghExtRe   = regexp.MustCompile(`^gh:([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+)#([0-9]+)$`)
	ghImportM sync.Mutex
)

// ghRun runs gh with args (no shell) and stdin; tests replace it.
var ghRun = func(args []string, stdin string) ([]byte, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return nil, orchBadRequest("gh is not installed. Fix: install gh (https://cli.github.com), then run gh auth login.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, orchBadRequest("gh timed out after 20 s")
		}
		msg := errb.String()
		if strings.Contains(msg, "gh auth login") || strings.Contains(strings.ToLower(msg), "not logged in") {
			return nil, orchBadRequest("gh is not logged in. Fix: run gh auth login.")
		}
		return nil, orchBadRequest("gh failed: " + bclip(strings.TrimSpace(msg), 300))
	}
	return out.Bytes(), nil
}

type ghIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func ghParseIssues(b []byte) ([]ghIssue, error) {
	var is []ghIssue
	if err := json.Unmarshal(b, &is); err != nil {
		return nil, errors.New("gh printed unexpected output")
	}
	return is, nil
}

func ghKey(repo string, n int) string { return "gh:" + repo + "#" + strconv.Itoa(n) }

type ghImportResult struct {
	Created int      `json:"created"`
	Skipped int      `json:"skipped"`
	Errors  []string `json:"errors"`
}

func (b *boardStore) importGitHub(repo, label string) (*ghImportResult, error) {
	if !ghRepoRe.MatchString(repo) {
		return nil, orchBadRequest("repo must look like owner/name")
	}
	if label != "" && (len(label) > 50 || strings.HasPrefix(label, "-")) {
		return nil, orchBadRequest("bad label")
	}
	args := []string{"issue", "list", "--repo", repo, "--state", "open", "--json", "number,title,body,labels,url", "--limit", "50"}
	if label != "" {
		args = append(args, "--label", label)
	}
	ghImportM.Lock()
	defer ghImportM.Unlock()
	out, err := ghRun(args, "")
	if err != nil {
		return nil, err
	}
	issues, err := ghParseIssues(out)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	ts, err := b.all()
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		if t.Ext != "" {
			have[t.Ext] = true
		}
	}
	res := &ghImportResult{Errors: []string{}}
	for _, is := range issues {
		key := ghKey(repo, is.Number)
		if have[key] {
			res.Skipped++
			continue
		}
		ls := []string{"github"}
		for _, l := range is.Labels {
			ls = append(ls, l.Name)
		}
		t, err := b.create(boardCreateIn{Title: is.Title, Body: is.URL + "\n\n" + is.Body, Labels: ls, Who: "github"})
		if err == nil {
			b.mu.Lock()
			t.Ext = key
			err = b.put(t)
			b.mu.Unlock()
		}
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("#%d: %v", is.Number, err))
			continue
		}
		have[key] = true
		res.Created++
	}
	return res, nil
}

func (b *boardStore) commentGitHub(id, text string) error {
	t, err := b.get(id)
	if err != nil {
		return err
	}
	m := ghExtRe.FindStringSubmatch(t.Ext)
	if m == nil {
		return orchBadRequest("this task has no GitHub issue")
	}
	if strings.TrimSpace(text) == "" || len(text) > 60000 {
		return orchBadRequest("text is required (60000 characters at most)")
	}
	if _, err := ghRun([]string{"issue", "comment", m[2], "--repo", m[1], "--body-file", "-"}, text); err != nil {
		return err
	}
	b.event(id, "you", "github-comment", "commented on "+t.Ext)
	return nil
}

func registerBoardGitHubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/board/import/github", func(w http.ResponseWriter, r *http.Request) {
		if board == nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "the task board did not open"})
			return
		}
		var in struct {
			Repo  string `json:"repo"`
			Label string `json:"label"`
			State string `json:"state"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		if in.State != "" && in.State != "open" {
			orchWriteErr(w, orchBadRequest(`state must be "open"`))
			return
		}
		res, err := board.importGitHub(strings.TrimSpace(in.Repo), strings.TrimSpace(in.Label))
		if err != nil {
			orchWriteErr(w, err)
			return
		}
		if res.Created > 0 {
			publishV3("board", "", nil)
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("POST /api/board/tasks/{id}/github-comment", func(w http.ResponseWriter, r *http.Request) {
		if board == nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]string{"error": "the task board did not open"})
			return
		}
		var in struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			orchWriteErr(w, orchBadRequest("bad json"))
			return
		}
		if err := board.commentGitHub(r.PathValue("id"), in.Text); err != nil {
			orchWriteErr(w, err)
			return
		}
		publishV3("board", "", nil)
		writeJSON(w, map[string]bool{"ok": true})
	})
}
