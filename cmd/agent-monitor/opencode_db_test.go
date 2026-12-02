package main

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestOpencodeDBAggregate(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "oc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE message (id text, session_id text, time_created integer, time_updated integer, data text)`,
		`CREATE TABLE part (id text, message_id text, session_id text, time_created integer, time_updated integer, data text)`,
		`INSERT INTO message VALUES ('msg_1','ses_a',1,1,'{"role":"user","model":{"providerID":"google","modelID":"g3"}}')`,
		`INSERT INTO message VALUES ('msg_2','ses_a',2,2,'{"role":"assistant","providerID":"opencode","modelID":"ds","tokens":{"input":10,"output":5,"cache":{"read":100,"write":0}}}')`,
		`INSERT INTO message VALUES ('msg_9','ses_b',3,3,'{"role":"user"}')`,
		`INSERT INTO part VALUES ('prt_1','msg_1','ses_a',1,1,'{"type":"text","text":"read the hosts file"}')`,
		`INSERT INTO part VALUES ('prt_2','msg_2','ses_a',2,2,'{"type":"tool","tool":"read","state":{"status":"error","input":{"filePath":"/etc/hosts"},"error":"rejected"}}')`,
		`INSERT INTO part VALUES ('prt_3','msg_2','ses_a',2,2,'{"type":"text","text":"done"}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	det := &SessionDetail{}
	agg, err := opencodeDBAggregate(db, "ses_a", det, 0)
	if err != nil {
		t.Fatal(err)
	}
	if agg.MessageCount != 2 || agg.FirstMessage != "read the hosts file" || agg.LastMessage != "done" {
		t.Fatalf("agg = %+v", agg)
	}
	if agg.Model != "opencode/ds" || agg.Tokens.Input != 10 || agg.Tokens.CacheRead != 100 || agg.ToolUsage["read"] != 1 {
		t.Fatalf("model/tokens/tools = %q %+v %v", agg.Model, agg.Tokens, agg.ToolUsage)
	}
	if _, ok := agg.Files["/etc/hosts"]; !ok {
		t.Fatalf("files = %v", agg.Files)
	}
	if len(det.ToolCalls) != 1 || det.ToolCalls[0].Result != "rejected" || len(det.Messages) != 2 {
		t.Fatalf("detail = %+v", det)
	}
	if id, ok := opencodeDBSessionID(opencodeDBMark + "ses_a"); !ok || id != "ses_a" {
		t.Fatal("transcript mark not parsed")
	}
}

func TestOpencodeDefaultTitle(t *testing.T) {
	if !opencodeDefaultTitle("New session - 2026-12-01T13:15:14.936Z") || opencodeDefaultTitle("Fix login bug") {
		t.Fatal("default title match is wrong")
	}
}
