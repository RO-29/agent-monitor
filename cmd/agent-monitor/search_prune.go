package main

import (
	"log"
	"strconv"
	"time"
)

// searchKeepDays: docs and spans older than this leave the index; the transcripts themselves stay on disk.
const searchKeepDays = 90

// pruneOld deletes in small batches so the indexer and readers never wait long on the write lock.
func (ix *searchIndex) pruneOld(cutoff int64) (docs, spans int, err error) {
	for {
		n, err := ix.pruneDocBatch(cutoff, 2000)
		docs += n
		if err != nil || n == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return docs, spans, err
	}
	for {
		res, err := ix.w.Exec(`DELETE FROM spans WHERE rowid IN (SELECT rowid FROM spans WHERE ts > 0 AND ts < ? LIMIT 5000)`, cutoff)
		if err != nil {
			return docs, spans, err
		}
		n, _ := res.RowsAffected()
		spans += int(n)
		if n == 0 {
			return docs, spans, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (ix *searchIndex) pruneDocBatch(cutoff int64, limit int) (int, error) {
	tx, err := ix.w.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, kind, text, path FROM docs WHERE ts > 0 AND ts < ? LIMIT ?`, cutoff, limit)
	if err != nil {
		return 0, err
	}
	type old struct {
		id               int64
		kind, text, path string
	}
	var all []old
	for rows.Next() {
		var o old
		if rows.Scan(&o.id, &o.kind, &o.text, &o.path) == nil {
			all = append(all, o)
		}
	}
	rows.Close()
	for _, o := range all {
		if ix.fts5 {
			if _, err := tx.Exec(`INSERT INTO docs_fts(docs_fts, rowid, text, path) VALUES('delete', ?, ?, ?)`, o.id, o.text, o.path); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(`INSERT INTO docs_tri(docs_tri, rowid, text, path) VALUES('delete', ?, ?, ?)`, o.id, triText(o.kind, o.text), o.path); err != nil {
				return 0, err
			}
		}
		if _, err := tx.Exec(`DELETE FROM docs WHERE id=?`, o.id); err != nil {
			return 0, err
		}
	}
	return len(all), tx.Commit()
}

// maybePrune runs at most once a day, after the index pass.
// The time is kept in the meta table, so a daemon restart does not prune again.
func (ix *searchIndex) maybePrune(now time.Time) {
	if ix.prunedAt.IsZero() {
		var ms int64
		if ix.w.QueryRow(`SELECT CAST(v AS INTEGER) FROM meta WHERE k='prunedAt'`).Scan(&ms) == nil && ms > 0 {
			ix.prunedAt = time.UnixMilli(ms)
		}
	}
	if !ix.prunedAt.IsZero() && now.Sub(ix.prunedAt) < 24*time.Hour {
		return
	}
	ix.prunedAt = now
	_, _ = ix.w.Exec(`INSERT INTO meta(k, v) VALUES('prunedAt', ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, strconv.FormatInt(now.UnixMilli(), 10))
	d, s, err := ix.pruneOld(now.AddDate(0, 0, -searchKeepDays).UnixMilli())
	if err != nil {
		log.Printf("search: prune: %v", err)
		return
	}
	if d+s > 0 {
		log.Printf("search: pruned %d docs and %d spans older than %d days", d, s, searchKeepDays)
	}
}
