package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// L3: a line over the cap is skipped with a marker and later lines still parse.
func TestWatchedItemsSkipsOverlongLine(t *testing.T) {
	old := watchedLineMax
	watchedLineMax = 2048
	defer func() { watchedLineMax = old }()
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	jsonl(t, path,
		cUser(1, "go"),
		cAsst(2, "m1", "", map[string]any{"type": "text", "text": strings.Repeat("x", 3<<20)}),
		cAsst(3, "m2", "end_turn", map[string]any{"type": "text", "text": "after"}),
	)
	ref := claudeRef(path)
	ref.ID = "claude:overlong"
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(res.Items); got != "user,other,agent" || res.Items[2].Text != "after" || res.Cursor != fileSize(t, path) {
		t.Fatalf("items %s cursor %d", got, res.Cursor)
	}
	if !strings.Contains(res.Items[1].Text, "skipped") {
		t.Fatalf("marker %+v", res.Items[1])
	}
}

// L3: a file rewritten in place to the same size is seen and resets.
func TestWatchedItemsSeesInPlaceRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	jsonl(t, path, cUser(1, "first prompt AAAA"), cAsst(2, "m1", "end_turn", map[string]any{"type": "text", "text": "reply"}))
	ref := claudeRef(path)
	ref.ID = "claude:rewrite"
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	b, _ := os.ReadFile(path)
	nb := strings.Replace(string(b), "first prompt AAAA", "other prompt BBBB", 1)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte(nb), 0)
	f.Close()
	os.Chtimes(path, st.ModTime().Add(time.Second), st.ModTime().Add(time.Second))
	rs, err := watchedItemsFor(ref, res.Cursor, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Reset || len(rs.Runs) != 1 || rs.Runs[0].Prompt != "other prompt BBBB" {
		t.Fatalf("rewrite not seen: reset=%v runs=%+v", rs.Reset, rs.Runs)
	}
}

// A session that stopped during a tool call and then got a new prompt closes the tool row.
func TestWatchedNewPromptClosesOrphanTool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orphan.jsonl")
	jsonl(t, path,
		cUser(1, "run the tests"),
		cAsst(2, "m1", "tool_use", map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}}),
		cUser(5, "never mind, do this instead"),
		cAsst(6, "m2", "end_turn", map[string]any{"type": "text", "text": "ok"}),
	)
	ref := claudeRef(path)
	ref.ID = "claude:orphan"
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range res.Items {
		if it.Status == "started" {
			t.Fatalf("item still started: %+v", it)
		}
	}
	if len(res.Runs) != 2 {
		t.Fatalf("runs %d", len(res.Runs))
	}
}

// A ! command with no <bash-stdout> line ends when the next prompt opens a turn.
func TestWatchedBangWithoutOutputCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bangnoout.jsonl")
	jsonl(t, path,
		cUser(1, "hi"),
		cAsst(2, "m1", "end_turn", map[string]any{"type": "text", "text": "hello"}),
		cUser(3, "<bash-input>sleep 100</bash-input>"),
		cUser(9, "next prompt"),
		cAsst(10, "m2", "end_turn", map[string]any{"type": "text", "text": "done"}),
	)
	ref := claudeRef(path)
	ref.ID = "claude:bangnoout"
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range res.Items {
		if it.By == "user" && it.Command == "sleep 100" {
			found = true
			if it.Status == "started" {
				t.Fatalf("! command still started: %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("no ! item: %s", kinds(res.Items))
	}
}

// "[Request interrupted" in assistant text or a tool result is not an interrupt.
func TestWatchedInterruptOnlyOnUserLines(t *testing.T) {
	for i, mid := range []map[string]any{
		cAsst(2, "m1", "tool_use", map[string]any{"type": "text", "text": "[Request interrupted by user] is what the log says"},
			map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": "grep x"}}),
		cResult(3, "tu1", "log.txt: [Request interrupted by user]", false),
	} {
		path := filepath.Join(t.TempDir(), "intr.jsonl")
		jsonl(t, path,
			cUser(1, "look at the log"),
			cAsst(2, "m0", "tool_use", map[string]any{"type": "tool_use", "id": "tu1", "name": "Bash", "input": map[string]any{"command": "grep x"}}),
			mid,
			cUser(4, "<bash-input>ls</bash-input>"),
			cUser(5, "<bash-stdout>a</bash-stdout><bash-stderr></bash-stderr>"),
			cAsst(6, "m2", "end_turn", map[string]any{"type": "text", "text": "done"}),
		)
		ref := claudeRef(path)
		ref.ID = "claude:intr" + strconv.Itoa(i)
		res, err := watchedItemsFor(ref, -1, -1)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Runs) != 1 {
			t.Fatalf("a ! in a running turn opened a turn of its own: %d runs", len(res.Runs))
		}
	}
	interrupt := claudeRec("user", 2, map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}}}, nil)
	b, _ := json.Marshal(interrupt)
	if !claudeInterruptLine(b) {
		t.Fatal("a real interrupt line is not seen")
	}
}

func TestWatchedPageItemBudget(t *testing.T) {
	turn := func(off int64, n int) *wTurn {
		tt := &wTurn{off: off}
		for i := 0; i < n; i++ {
			tt.items = append(tt.items, &wItem{off: off})
		}
		return tt
	}
	p := &wParser{turns: []*wTurn{turn(10, 5), turn(20, watchedPageItems), turn(30, 3), turn(40, 2)}}
	if got := p.budgetFrom(10, -1); got != 30 {
		t.Fatalf("from %d, want 30", got)
	}
	if got := p.budgetFrom(40, -1); got != 40 {
		t.Fatalf("from %d, want 40", got)
	}
	big := &wParser{turns: []*wTurn{turn(10, 5), turn(20, watchedPageItems+1)}}
	if got := big.budgetFrom(10, -1); got != 20 {
		t.Fatalf("one line over the budget stays whole: from %d", got)
	}
	small := &wParser{turns: []*wTurn{turn(10, 5), turn(20, 5)}}
	if got := small.budgetFrom(10, -1); got != 10 {
		t.Fatalf("from %d, want 10", got)
	}
	if got := p.budgetFrom(10, 20); got != 10 {
		t.Fatalf("an upper bound drops the newer turns: from %d, want 10", got)
	}
}

// bashPairs returns n Bash tool calls with results: two transcript lines and one item each.
func bashPairs(from, n int) []any {
	var recs []any
	for i := from; i < from+n; i++ {
		id := "t" + strconv.Itoa(i)
		recs = append(recs,
			cAsst(10+i, "m"+strconv.Itoa(i), "tool_use", map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "c" + strconv.Itoa(i)}}),
			cResult(10+i, id, "ok"+strconv.Itoa(i), false))
	}
	return recs
}

// walkPages reads the first page, then follows Earlier to the start; pages are newest first.
func walkPages(t *testing.T, ref watchedRef) []*WatchedItems {
	t.Helper()
	res, err := watchedItemsFor(ref, -1, -1)
	if err != nil {
		t.Fatal(err)
	}
	pages := []*WatchedItems{res}
	for res.Earlier != nil {
		if len(pages) > 50 {
			t.Fatal("paging does not end")
		}
		if res, err = watchedItemsFor(ref, -1, *res.Earlier); err != nil {
			t.Fatal(err)
		}
		pages = append(pages, res)
	}
	return pages
}

// One turn longer than the budget is cut inside; the pages hold every item once, in order.
func TestWatchedPagesSplitOneLongTurn(t *testing.T) {
	const n = 3000
	path := filepath.Join(t.TempDir(), "long.jsonl")
	jsonl(t, path, append([]any{cUser(1, "go")}, bashPairs(0, n)...)...)
	ref := claudeRef(path)
	ref.ID = "claude:longturn"
	pages := walkPages(t, ref)
	if len(pages) < 3 {
		t.Fatalf("%d pages for %d items", len(pages), n)
	}
	var cmds []string
	users := 0
	for i := len(pages) - 1; i >= 0; i-- {
		pg := pages[i]
		if len(pg.Items) > watchedPageItems {
			t.Fatalf("page %d holds %d items, budget %d", i, len(pg.Items), watchedPageItems)
		}
		if len(pg.Runs) != 1 {
			t.Fatalf("page %d holds %d runs", i, len(pg.Runs))
		}
		for _, it := range pg.Items {
			if it.Kind == "user" {
				users++
			} else {
				cmds = append(cmds, it.Command)
			}
		}
	}
	if users != 1 || len(cmds) != n {
		t.Fatalf("users %d commands %d, want 1 and %d", users, len(cmds), n)
	}
	for i, c := range cmds {
		if c != "c"+strconv.Itoa(i) {
			t.Fatalf("item %d is %q: duplicate or out of order", i, c)
		}
	}
}

// A command that starts before a cut and ends after it is complete in the older page.
func TestWatchedPagePendingAcrossCut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pend.jsonl")
	recs := []any{cUser(1, "go"),
		cAsst(2, "ms", "tool_use", map[string]any{"type": "tool_use", "id": "slow", "name": "Bash", "input": map[string]any{"command": "sleep"}})}
	recs = append(recs, bashPairs(0, 1500)...)
	recs = append(recs, cResult(5000, "slow", "slow done", false))
	jsonl(t, path, recs...)
	ref := claudeRef(path)
	ref.ID = "claude:pendcut"
	pages := walkPages(t, ref)
	if len(pages) < 2 {
		t.Fatalf("%d pages", len(pages))
	}
	found := 0
	for i, pg := range pages {
		for _, it := range pg.Items {
			if it.Command == "sleep" {
				found++
				if it.Status != "completed" || it.Output != "slow done" {
					t.Fatalf("page %d shows the slow command as %q output %q", i, it.Status, it.Output)
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("slow command in %d pages", found)
	}
}
