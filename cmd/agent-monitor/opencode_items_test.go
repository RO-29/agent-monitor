package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeOCFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// opencodeFixture writes one session in the storage layout and returns its message dir.
func opencodeFixture(t *testing.T, home string) string {
	root := filepath.Join(home, ".local", "share", "opencode", "storage")
	w := func(rel, body string) { writeOCFile(t, filepath.Join(root, rel), body) }
	w("session/global/ses_a.json", `{"id":"ses_a","directory":"/work/demo","title":"t","time":{"created":1000,"updated":5000}}`)
	w("message/ses_a/msg_1.json", `{"id":"msg_1","sessionID":"ses_a","role":"user","time":{"created":1000}}`)
	w("message/ses_a/msg_2.json", `{"id":"msg_2","sessionID":"ses_a","role":"assistant","modelID":"m","providerID":"p","time":{"created":2000,"completed":4000},"tokens":{"input":10,"output":5,"reasoning":2,"cache":{"read":100,"write":1}}}`)
	w("part/msg_1/prt_1.json", `{"id":"prt_1","type":"text","text":"find the narwhal config"}`)
	w("part/msg_2/prt_1.json", `{"id":"prt_1","type":"reasoning","text":"think first","time":{"start":2001,"end":2002}}`)
	w("part/msg_2/prt_2.json", `{"id":"prt_2","type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"ls /etc","workdir":"/work"},"output":"hosts","metadata":{"exit":0},"time":{"start":2100,"end":2200}}}`)
	w("part/msg_2/prt_3.json", `{"id":"prt_3","type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"/work/a.go","oldString":"a","newString":"b\nc"},"output":"ok"}}`)
	w("part/msg_2/prt_4.json", `{"id":"prt_4","type":"tool","tool":"read","state":{"status":"error","input":{"filePath":"/nope"},"error":"missing"}}`)
	w("part/msg_2/prt_5.json", `{"id":"prt_5","type":"text","text":"found it"}`)
	return filepath.Join(root, "message", "ses_a")
}

func TestOpencodeItemsFromStorage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	msgDir := opencodeFixture(t, home)
	items, runs, err := opencodeItemsFor("opencode:ses_a", msgDir)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, it := range items {
		kinds = append(kinds, it.Kind+"/"+it.Status)
	}
	want := "user/completed reasoning/completed command/completed fileChange/completed other/failed agent/completed"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("kinds = %s", got)
	}
	if c := items[2]; c.Command != "ls /etc" || c.Cwd != "/work" || c.Output != "hosts" || c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("command = %+v", c)
	}
	if f := items[3].Files; len(f) != 1 || f[0].Path != "/work/a.go" || f[0].Add != 2 || f[0].Del != 1 {
		t.Fatalf("files = %+v", f)
	}
	if items[4].Text != "read /nope" || items[4].Output != "missing" {
		t.Fatalf("other = %+v", items[4])
	}
	if len(runs) != 1 || runs[0].Prompt != "find the narwhal config" || runs[0].Status != "completed" || runs[0].EndedAt != 4000 {
		t.Fatalf("runs = %+v", runs)
	}
	if u := runs[0].Usage; u == nil || u.InTokens != 111 || u.CachedIn != 100 || u.OutTokens != 7 {
		t.Fatalf("usage = %+v", runs[0].Usage)
	}
	for _, it := range items {
		if it.RunID != runs[0].ID {
			t.Fatalf("item %s run %q", it.ID, it.RunID)
		}
	}
	if p := editedPaths(items); len(p) != 1 || p[0] != "/work/a.go" {
		t.Fatalf("editedPaths = %v", p)
	}
}

func TestOpencodeItemsEndpoint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	msgDir := opencodeFixture(t, home)
	rec := httptest.NewRecorder()
	serveOpencodeItems(rec, watchedRef{ID: "opencode:ses_a", Tool: ToolOpencode, Path: msgDir}, -1)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"more":false`) || !strings.Contains(rec.Body.String(), `"agent":"opencode"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	serveOpencodeItems(rec, watchedRef{ID: "opencode:ses_x", Tool: ToolOpencode, Path: filepath.Join(home, "none")}, -1)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("missing dir: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOpencodeFilesIndexIncremental(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	opencodeFixture(t, home)
	ix, _ := newTestIndex(t)
	ix.indexOpencode()
	res, err := ix.search(parseSearchQuery("agent:opencode narwhal", nil), "", "", 10, 0, time.Now())
	if err != nil || len(res.Hits) != 1 || res.Hits[0].Session != "opencode:ses_a" {
		t.Fatalf("hits = %+v err %v", res.Hits, err)
	}
	docs := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='opencode'`)
	if docs < 4 || countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='opencode' AND kind='command'`) != 1 {
		t.Fatalf("docs = %d", docs)
	}
	ix.indexOpencode()
	if got := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='opencode'`); got != docs {
		t.Fatalf("docs after second run = %d, want %d", got, docs)
	}
}

func TestCursorIndexIncremental(t *testing.T) {
	prev := store
	store = NewStore()
	t.Cleanup(func() { store = prev })
	dir := filepath.Join(t.TempDir(), "agent-transcripts", "abc")
	path := filepath.Join(dir, "abc.jsonl")
	user := `{"role":"user","message":{"content":[{"type":"text","text":"<user_query>\nfind the pelican config\n</user_query>"}]}}` + "\n"
	writeOCFile(t, path, user+
		`{"role":"assistant","message":{"content":[{"type":"text","text":"Looking now."},{"type":"tool_use","name":"Shell","input":{"command":"grep -r pelican ."}}]}}`+"\n")
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "abc", Cwd: "/work/demo", HasCwd: true, LastActivityAtOverride: 7000, TranscriptPath: path, HasTranscript: true})
	ix, _ := newTestIndex(t)
	ix.indexCursor()
	res, err := ix.search(parseSearchQuery("agent:cursor pelican", nil), "", "", 10, 0, time.Now())
	if err != nil || len(res.Hits) < 1 || res.Hits[0].Agent != "cursor" {
		t.Fatalf("hits = %+v err %v", res.Hits, err)
	}
	for _, k := range []string{"prompt", "reply", "command"} {
		if n := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='cursor' AND kind=?`, k); n != 1 {
			t.Fatalf("kind %s rows = %d", k, n)
		}
	}
	total := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='cursor'`)
	ix.indexCursor()
	if got := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='cursor'`); got != total {
		t.Fatalf("rows after second run = %d, want %d", got, total)
	}
	writeOCFile(t, path, user+`{"role":"assistant","message":{"content":[{"type":"text","text":"Found the walrus file."}]}}`+"\n")
	store.Upsert(UpsertInput{Tool: ToolCursor, SessionID: "abc", LastActivityAtOverride: 9000})
	ix.indexCursor()
	if got := countRows(t, ix, `SELECT COUNT(*) FROM docs WHERE agent='cursor' AND kind='prompt'`); got != 1 {
		t.Fatalf("prompt rows after change = %d", got)
	}
	if res, _ := ix.search(parseSearchQuery("agent:cursor walrus", nil), "", "", 10, 0, time.Now()); len(res.Hits) != 1 {
		t.Fatalf("walrus hits = %+v", res.Hits)
	}
}
