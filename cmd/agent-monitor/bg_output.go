package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var reSafeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// bgOutputPath finds tasks/<task>.output for a Claude session; both ids are checked so no path can escape.
func bgOutputPath(session, task string) string {
	uuid := strings.TrimPrefix(session, "claude:")
	if !reSafeID.MatchString(uuid) || !reSafeID.MatchString(task) {
		return ""
	}
	pat := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(taskOutputGlob())))), "*", uuid, "tasks", task+".output")
	m, _ := filepath.Glob(pat)
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// bgOutputTail returns the last bytes of a task's output; a subagent's JSONL becomes its last replies.
func bgOutputTail(path string, n int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	off := max(0, fi.Size()-n)
	b := make([]byte, fi.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
		return "", 0, err
	}
	txt := string(b)
	if off > 0 {
		if i := strings.IndexByte(txt, '\n'); i >= 0 {
			txt = txt[i+1:]
		}
	}
	if strings.HasPrefix(strings.TrimSpace(txt), "{") {
		txt = agentReplies(txt)
	}
	return reANSI.ReplaceAllString(txt, ""), fi.Size(), nil
}

func agentReplies(jsonl string) string {
	var out []string
	for _, ln := range strings.Split(jsonl, "\n") {
		var j struct {
			Type    string `json:"type"`
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(ln), &j) != nil || apiRequestLine(j.Type) || j.Message.Role != "assistant" {
			continue
		}
		var blocks []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		}
		if json.Unmarshal(j.Message.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					out = append(out, t)
				}
			case "tool_use":
				d, _ := b.Input["description"].(string)
				if d == "" {
					d, _ = b.Input["command"].(string)
				}
				out = append(out, "→ "+b.Name+" "+clipString(d, 160))
			}
		}
	}
	if len(out) > 40 {
		out = out[len(out)-40:]
	}
	return strings.Join(out, "\n")
}

func registerBgOutputRoute(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bg/output", func(w http.ResponseWriter, r *http.Request) {
		p := bgOutputPath(r.URL.Query().Get("session"), r.URL.Query().Get("task"))
		if p == "" {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "no output file for this task"})
			return
		}
		txt, size, err := bgOutputTail(p, 24<<10)
		if err != nil {
			writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"text": txt, "size": size})
	})
}
