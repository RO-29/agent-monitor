package main

import (
	"testing"
	"time"
)

func TestSearchPruneDropsOnlyOldRows(t *testing.T) {
	ix, _ := newTestIndex(t)
	now := time.Now()
	old, fresh := now.AddDate(0, 0, -100).UnixMilli(), now.AddDate(0, 0, -10).UnixMilli()
	for i, ts := range []int64{old, old, fresh} {
		res, err := ix.w.Exec(`INSERT INTO docs(session, agent, cwd, repo, ts, kind, tool, turn, span, path, text) VALUES('claude:s','claude','','',?,'prompt','',?,'','','zebrafish word')`, ts, i)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if ix.fts5 {
			_, _ = ix.w.Exec(`INSERT INTO docs_fts(rowid, text, path) VALUES(?, 'zebrafish word', '')`, id)
			_, _ = ix.w.Exec(`INSERT INTO docs_tri(rowid, text, path) VALUES(?, 'zebrafish word', '')`, id)
		}
	}
	for i, ts := range []int64{old, fresh} {
		if _, err := ix.w.Exec(`INSERT INTO spans(id, session, ts) VALUES(?, 'claude:s', ?)`, string(rune('a'+i)), ts); err != nil {
			t.Fatal(err)
		}
	}
	ix.maybePrune(now)
	var docs, spans int
	ix.w.QueryRow(`SELECT count(*) FROM docs`).Scan(&docs)
	ix.w.QueryRow(`SELECT count(*) FROM spans`).Scan(&spans)
	if docs != 1 || spans != 1 {
		t.Fatalf("after prune: %d docs, %d spans; want 1 and 1", docs, spans)
	}
	if ix.fts5 {
		var hits int
		ix.w.QueryRow(`SELECT count(*) FROM docs_fts WHERE docs_fts MATCH 'zebrafish'`).Scan(&hits)
		if hits != 1 {
			t.Fatalf("fts still finds %d rows; want 1", hits)
		}
	}
	ix.maybePrune(now.Add(time.Hour)) // a second call within a day does nothing
}

func TestSearchPruneTimeSurvivesRestart(t *testing.T) {
	ix, _ := newTestIndex(t)
	now := time.Now()
	ix.maybePrune(now)
	ix.prunedAt = time.Time{} // a new daemon starts with no time in memory
	if _, err := ix.w.Exec(`INSERT INTO spans(id, session, ts) VALUES('old', 'claude:s', ?)`, now.AddDate(0, 0, -100).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	ix.maybePrune(now.Add(time.Hour))
	var n int
	ix.w.QueryRow(`SELECT count(*) FROM spans`).Scan(&n)
	if n != 1 || !ix.prunedAt.Equal(time.UnixMilli(now.UnixMilli())) {
		t.Fatalf("restart pruned again: %d spans left, prunedAt %v", n, ix.prunedAt)
	}
}
