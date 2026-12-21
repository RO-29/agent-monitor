package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func resetCursorLivePrompts(t *testing.T) {
	t.Helper()
	clearAll := func() {
		cursorLivePrompts.mu.Lock()
		for _, p := range cursorLivePrompts.probing {
			if p != nil && p.cancel != nil {
				p.cancel()
			}
		}
		clear(cursorLivePrompts.bySession)
		clear(cursorLivePrompts.persistedUsers)
		clear(cursorLivePrompts.recentReconciled)
		clear(cursorLivePrompts.probing)
		cursorLivePrompts.mu.Unlock()
	}
	clearAll()
	t.Cleanup(clearAll)
}

func fetchWatchedItemsTest(t *testing.T, id string, after int64) WatchedItems {
	t.Helper()
	u := "/api/session/" + id + "/items"
	if after >= 0 {
		u += fmt.Sprintf("?after=%d", after)
	}
	rec := httptest.NewRecorder()
	serveWatchedItems(rec, httptest.NewRequest(http.MethodGet, u, nil), id)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s -> HTTP %d: %s", u, rec.Code, rec.Body.String())
	}
	var got WatchedItems
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", u, err)
	}
	return got
}

func TestCursorImageNoteNumberedListAndTags(t *testing.T) {
	numberedTwo := "<image_files>\nThe following images were provided by the user and saved to disk for future use:\n1. /tmp/shot1.png\n2. /tmp/shot2.png\n\nThese files can be read with tools.\n</image_files>\n<user_query>\ncheck bugs\n</user_query>"
	got, isNotice := cleanCursorUserText(numberedTwo)
	if isNotice || got != "check bugs\n[2 images attached]" {
		t.Fatalf("numberedTwo = %q (notice=%v), want %q", got, isNotice, "check bugs\n[2 images attached]")
	}

	numberedOne := "<image_files>\nThe following images were provided by the user:\n1. /tmp/shot3.png\n\nThese files can be read.\n</image_files>\n<user_query>\nalso new question\n</user_query>"
	gotOne, _ := cleanCursorUserText(numberedOne)
	if gotOne != "also new question\n[1 image attached]" {
		t.Fatalf("numberedOne = %q, want %q", gotOne, "also new question\n[1 image attached]")
	}

	xmlTwo := "<image_files><image_file>a.png</image_file><image_file>b.png</image_file></image_files><user_query>hi</user_query>"
	gotXML, _ := cleanCursorUserText(xmlTwo)
	if gotXML != "hi\n[2 images attached]" {
		t.Fatalf("xmlTwo = %q, want %q", gotXML, "hi\n[2 images attached]")
	}
}

func TestCursorHostLivePromptPresentationOnlyAndDedupOnCommit(t *testing.T) {
	resetCursorLivePrompts(t)
	root := t.TempDir()
	t.Setenv("CURSOR_AGENT_HOST_DIR", root)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	cursorHostCache.mu.Lock()
	clear(cursorHostCache.m)
	cursorHostCache.mu.Unlock()

	sidRaw := "grok-live-prompt-1"
	threadID := "cursor:" + sidRaw
	sdir := filepath.Join(root, "sessions", sidRaw)
	bU0 := strings.Repeat("51", 32)
	bA0 := strings.Repeat("52", 32)
	dbPath := createTestCursorHostSessionDB(t, sdir, sidRaw, map[string]string{
		bU0: `{"role":"user","content":[{"type":"text","text":"<user_query>first question</user_query>"}]}`,
		bA0: `{"role":"assistant","content":[{"type":"text","text":"first answer"}]}`,
	}, []string{bU0, bA0})

	st.Upsert(UpsertInput{
		Tool: ToolCursor, SessionID: sidRaw, State: StateIdle, HasState: true,
		TranscriptPath: cursorHostPrefix + sidRaw, HasTranscript: true,
	})

	res0 := fetchWatchedItemsTest(t, threadID, -1)
	if len(res0.Items) != 2 || len(res0.Runs) != 1 {
		t.Fatalf("initial items=%d runs=%d", len(res0.Items), len(res0.Runs))
	}
	stamp0 := cursorHostItemsStamp(sidRaw)

	// Capture baseline before send, then simulate beforeSubmitPrompt arriving before SQLite commits.
	sendBaseline := captureCursorPromptBaseline(sidRaw)
	e := newApprovalEnv(t)
	code, _ := e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "beforeSubmitPrompt",
		"conversation_id": sidRaw,
		"generation_id":   "turn-364",
		"prompt":          "check why new question is missing",
		"attachments": []map[string]any{
			{"type": "image", "file_path": "/tmp/shot1.png"},
			{"type": "file", "file_path": "/tmp/shot2.png"},
		},
	})
	if code != 200 {
		t.Fatalf("beforeSubmitPrompt HTTP %d", code)
	}

	// Committed search reader MUST NOT see uncommitted live prompts (H5).
	committedItems, _, err := cursorReadItems(threadID, cursorHostPrefix+sidRaw)
	if err != nil || len(committedItems) != 2 {
		t.Fatalf("cursorReadItems leaked uncommitted prompt into search reader: len=%d err=%v", len(committedItems), err)
	}

	stamp1 := cursorHostItemsStamp(sidRaw)
	if stamp1 == stamp0 {
		t.Fatalf("cursorHostItemsStamp did not change after beforeSubmitPrompt: %q", stamp1)
	}
	res1 := fetchWatchedItemsTest(t, threadID, -1)
	if len(res1.Items) != 3 || len(res1.Runs) != 2 {
		t.Fatalf("got %d items, %d runs; want 3 items, 2 runs", len(res1.Items), len(res1.Runs))
	}
	wantPrompt := "check why new question is missing\n[2 images attached]"
	if res1.Items[2].Kind != "user" || res1.Items[2].Text != wantPrompt {
		t.Fatalf("live user item = %+v, want %q", res1.Items[2], wantPrompt)
	}
	if res1.Runs[0].Status != "completed" || res1.Runs[1].Status != "running" || res1.Runs[1].Prompt != wantPrompt {
		t.Fatalf("runs1 = %+v, %+v", res1.Runs[0], res1.Runs[1])
	}
	if res1.Cursor == res0.Cursor {
		t.Fatal("cursor did not change when live user prompt arrived")
	}

	// Second rapid turn before SQLite commits either turn.
	code, _ = e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "beforeSubmitPrompt",
		"conversation_id": sidRaw,
		"generation_id":   "turn-365",
		"prompt":          "also check screenshot 3",
		"attachments":     []map[string]any{{"type": "image", "file_path": "/tmp/shot3.png"}},
	})
	if code != 200 {
		t.Fatalf("second beforeSubmitPrompt HTTP %d", code)
	}
	res2 := fetchWatchedItemsTest(t, threadID, -1)
	if len(res2.Items) != 4 || len(res2.Runs) != 3 {
		t.Fatalf("rapid two prompts: items=%d runs=%d", len(res2.Items), len(res2.Runs))
	}

	// Commit both user prompts to session.sqlite and verify deduplication.
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	bU1 := strings.Repeat("53", 32)
	bU2 := strings.Repeat("54", 32)
	raw1, _ := hex.DecodeString(bU1)
	raw2, _ := hex.DecodeString(bU2)
	_, err = db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?), (?, ?), (?, ?), (?, ?)`,
		"agentKv:blob:"+bU1, []byte(`{"role":"user","content":[{"type":"text","text":"<image_files>\nThe following images:\n1. /tmp/shot1.png\n2. /tmp/shot2.png\n\nFooter.\n</image_files>\n<user_query>\ncheck why new question is missing\n</user_query>"}]}`),
		"agentKv:blob:"+bU2, []byte(`{"role":"user","content":[{"type":"text","text":"<image_files>\nThe following images:\n1. /tmp/shot3.png\n\nFooter.\n</image_files>\n<user_query>\nalso check screenshot 3\n</user_query>"}]}`),
		"agentHost:prompt:0002", raw1,
		"agentHost:prompt:0003", raw2,
	)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	res3 := fetchWatchedItemsTest(t, threadID, -1)
	if len(res3.Items) != 4 || len(res3.Runs) != 3 {
		t.Fatalf("expected deduplicated 4 items / 3 runs after SQLite commit, got %d items / %d runs", len(res3.Items), len(res3.Runs))
	}
	for _, it := range res3.Items {
		if strings.Contains(it.ID, "@live-") {
			t.Fatalf("live overlay item survived after SQLite commit: %+v", it)
		}
	}

	// Late send acknowledgement arriving AFTER SQLite commit + reconciliation must NOT create a duplicate (H4).
	recordCursorLivePromptWithBaseline(sidRaw, "", "check why new question is missing", 0, time.Now().UnixMilli(), sendBaseline)
	res4 := fetchWatchedItemsTest(t, threadID, -1)
	if len(res4.Items) != 4 || len(res4.Runs) != 3 {
		t.Fatalf("late send ack duplicated committed prompt: got %d items / %d runs", len(res4.Items), len(res4.Runs))
	}
}

func TestCursorLivePromptDistinctTurnsColdCacheAndTruncation(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	sidRaw := "repeat-prompt-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
	now := time.Now().UnixMilli()
	persistedItems := []*OItem{
		{ID: "u0", ThreadID: "cursor:" + sidRaw, RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: now - 20_000, EndedAt: now - 20_000},
		{ID: "a0", ThreadID: "cursor:" + sidRaw, RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: now - 10_000, EndedAt: now - 10_000},
	}
	persistedRuns := []*ORun{{ID: "r0", ThreadID: "cursor:" + sidRaw, Index: 0, Prompt: "continue", Status: "completed", StartedAt: now - 20_000, EndedAt: now - 10_000}}

	// Cold-cache repeated prompt (NO prior baseline read!) must NOT match 20s-old "continue" (M3).
	recordCursorLivePrompt(sidRaw, "turn-A", "continue", 0, now)
	// Second identical prompt 3s later with a DIFFERENT turn ID must remain distinct (H3).
	recordCursorLivePrompt(sidRaw, "turn-B", "continue", 0, now+3_000)

	gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, persistedItems, persistedRuns)
	if len(gotItems) != 4 || len(gotRuns) != 3 {
		t.Fatalf("cold-cache + distinct turn IDs: items=%d runs=%d, want 4/3", len(gotItems), len(gotRuns))
	}

	// History truncation from 20 messages down to 1 message must update baseline and still reconcile (M4).
	sidTrunc := "trunc-prompt-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidTrunc, State: StateRunning, HasState: true})
	many := make([]*OItem, 0, 20)
	for i := 0; i < 20; i++ {
		many = append(many, &OItem{ID: fmt.Sprintf("u%d", i), Kind: "user", Text: fmt.Sprintf("msg %d", i), StartedAt: now - 60_000 + int64(i*1000)})
	}
	_, _ = applyCursorLivePrompts("cursor:"+sidTrunc, sidTrunc, many, nil)
	recordCursorLivePrompt(sidTrunc, "turn-trunc", "after truncate", 0, now)
	truncated := []*OItem{
		{ID: "u0", Kind: "user", Text: "kept", StartedAt: now - 50_000},
		{ID: "u1", Kind: "user", Text: "after truncate", StartedAt: now},
	}
	afterTruncItems, _ := applyCursorLivePrompts("cursor:"+sidTrunc, sidTrunc, truncated, nil)
	if len(afterTruncItems) != 2 {
		t.Fatalf("truncated history failed to reconcile live prompt: len=%d", len(afterTruncItems))
	}
}

func TestCursorHostAttachSessionPromptProbeRejectsStaleTurn(t *testing.T) {
	resetCursorLivePrompts(t)
	sidRaw := "attach-probe-1"
	dir := cursorDaemonShortTempDir(t, "am-lp-")
	sock := filepath.Join(dir, "daemon.sock")
	writeJSONFrame := func(w http.ResponseWriter, flags byte, v any) {
		b, _ := json.Marshal(v)
		_ = cursorDaemonWriteFrame(w, flags, b)
	}
	cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent.v1.AgentHostService/AttachSession" {
			http.NotFound(w, r)
			return
		}
		_, _ = cursorDaemonReadReqFrame(r.Body)
		w.Header().Set("Content-Type", "application/connect+json")
		// Replay an older turn A before the requested turn B (M1).
		writeJSONFrame(w, 0x00, map[string]any{"eventId": "1", "turnStarted": map[string]any{"turnId": "t-old"}})
		writeJSONFrame(w, 0x00, map[string]any{
			"eventId": "2",
			"interactionUpdate": map[string]any{
				"userMessageAppended": map[string]any{
					"userMessage": map[string]any{"messageId": "m-old", "text": "old question from turn A"},
				},
			},
		})
		writeJSONFrame(w, 0x00, map[string]any{"eventId": "3", "turnStarted": map[string]any{"turnId": "t-live"}})
		writeJSONFrame(w, 0x00, map[string]any{
			"eventId": "4",
			"interactionUpdate": map[string]any{
				"messageStartedAtMs": "1797834475805",
				"userMessageAppended": map[string]any{
					"userMessage": map[string]any{
						"messageId": "m-new",
						"text":      "live question from AttachSession",
						"selectedContext": map[string]any{
							"selectedImages": []map[string]any{{"uuid": "img-1"}, {"uuid": "img-2"}},
						},
					},
				},
			},
		})
		writeJSONFrame(w, 0x02, map[string]any{})
	}))

	cl := NewCursorDaemonClient(sock)
	if !probeCursorHostRunningPrompt(context.Background(), cl, sidRaw, "t-live") {
		t.Fatal("probeCursorHostRunningPrompt did not capture userMessageAppended for t-live")
	}

	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})

	items, runs := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, nil, nil)
	if len(items) != 1 || len(runs) != 1 {
		t.Fatalf("items=%d runs=%d", len(items), len(runs))
	}
	want := "live question from AttachSession\n[2 images attached]"
	if items[0].Text != want {
		t.Fatalf("captured text = %q, want %q", items[0].Text, want)
	}
}

func TestCursorObservationAndThoughtHooksRestoreRunning(t *testing.T) {
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })
	t.Setenv("HOME", t.TempDir())

	raw := "obs-run-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: raw, State: StateIdle, HasState: true})
	e := newApprovalEnv(t)
	code, _ := e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "afterAgentThought",
		"conversation_id": raw,
		"text":            "Thinking through files",
	})
	if code != 200 {
		t.Fatalf("afterAgentThought HTTP %d", code)
	}
	if s := st.Get(sid(ToolCursor, raw)); s == nil || s.State != StateRunning {
		t.Fatalf("after afterAgentThought: %+v", s)
	}

	st.SetState(ToolCursor, raw, StateIdle, "")
	code, _ = e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "postToolUse",
		"conversation_id": raw,
		"tool_name":       "Read",
		"file_path":       "/w/a.go",
	})
	if code != 200 {
		t.Fatalf("postToolUse HTTP %d", code)
	}
	if s := st.Get(sid(ToolCursor, raw)); s == nil || s.State != StateRunning {
		t.Fatalf("after postToolUse: %+v", s)
	}

	// Preserve awaiting permission and completed states when delayed observation hooks arrive.
	st.SetState(ToolCursor, raw, StateAwaitingPermission, "Approve?")
	code, _ = e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "afterAgentThought",
		"conversation_id": raw,
		"text":            "Waiting on user",
	})
	if code != 200 {
		t.Fatalf("afterAgentThought while awaiting HTTP %d", code)
	}
	if s := st.Get(sid(ToolCursor, raw)); s == nil || s.State != StateAwaitingPermission || s.PermissionMessage != "Approve?" {
		t.Fatalf("must preserve StateAwaitingPermission, got %+v", s)
	}

	st.SetState(ToolCursor, raw, StateCompleted, "")
	code, _ = e.post("/api/approvals/hook/cursor-event", map[string]any{
		"hook_event_name": "postToolUse",
		"conversation_id": raw,
		"tool_name":       "Read",
	})
	if code != 200 {
		t.Fatalf("postToolUse after completed HTTP %d", code)
	}
	if s := st.Get(sid(ToolCursor, raw)); s == nil || s.State != StateCompleted {
		t.Fatalf("delayed observation hook resurrected completed session: %+v", s)
	}
}

func TestWatchedItemsServesCursorLivePromptAndResetsOnExpiry(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	raw := "new-chat-no-file"
	threadID := "cursor:" + raw
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: raw, State: StateRunning, HasState: true})
	recordCursorLivePrompt(raw, "t1", "brand new prompt", 0, time.Now().UnixMilli())

	got := fetchWatchedItemsTest(t, threadID, -1)
	if len(got.Items) != 1 || got.Items[0].Text != "brand new prompt" || len(got.Runs) != 1 || got.Runs[0].Status != "running" {
		t.Fatalf("unexpected WatchedItems: %+v", got)
	}

	// Expire the live prompt before any transcript exists and verify incremental poll receives Reset: true (L3).
	clearCursorLivePrompt(raw)
	expired := fetchWatchedItemsTest(t, threadID, got.Cursor)
	if !expired.Reset || len(expired.Items) != 0 {
		t.Fatalf("expired empty session did not request incremental reset: %+v", expired)
	}
}

func TestCursorLivePromptIstioMinuteFlooredAndPostCommitBaseline(t *testing.T) {
	resetCursorLivePrompts(t)
	root := t.TempDir()
	t.Setenv("CURSOR_AGENT_HOST_DIR", root)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	promptText := "given we rely o istion mesh and stoio header inghl for servid to service comms\n\ndesign a mtls based latency"
	turnID := "d5af1362-6741-4224-acf0-15b7f951fcdd"
	tsLabel := "Monday, Dec 21, 2026, 2:35 PM (UTC+5:30)"
	minuteStartMs := parseCursorTime(tsLabel)
	if minuteStartMs <= 0 || minuteStartMs%60_000 != 0 {
		t.Fatalf("parseCursorTime(%q) = %d, want minute-aligned ms", tsLabel, minuteStartMs)
	}
	submitAtMs := minuteStartMs + 14_715

	buildSessionDB := func(sidRaw string, withRequestID bool) {
		cursorHostCache.mu.Lock()
		clear(cursorHostCache.m)
		cursorHostCache.mu.Unlock()
		sdir := filepath.Join(root, "sessions", sidRaw)
		blobs := map[string]string{}
		order := make([]string, 0, 66)
		bU0 := fmt.Sprintf("%064x", 1)
		rawUser := fmt.Sprintf("<timestamp>%s</timestamp>\n<message_address>t0u</message_address>\n<user_query>\n%s\n</user_query>", tsLabel, promptText)
		userMsg := map[string]any{
			"role":    "user",
			"content": []map[string]any{{"type": "text", "text": rawUser}},
		}
		if withRequestID {
			userMsg["providerOptions"] = map[string]any{"cursor": map[string]any{"requestId": turnID}}
		}
		ub, _ := json.Marshal(userMsg)
		blobs[bU0] = string(ub)
		order = append(order, bU0)
		// 32 assistant tool steps (reasoning + tool-call + tool-result) with zero final agent reply.
		for step := 0; step < 32; step++ {
			bA := fmt.Sprintf("%064x", 10+step*2)
			bT := fmt.Sprintf("%064x", 11+step*2)
			callID := fmt.Sprintf("call-%d", step)
			aMsg, _ := json.Marshal(map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "reasoning", "text": fmt.Sprintf("step %d", step)},
					{"type": "tool-call", "toolCallId": callID, "toolName": "Read", "args": map[string]any{"path": "/tmp/a.yaml"}},
				},
			})
			tMsg, _ := json.Marshal(map[string]any{
				"role": "tool",
				"content": []map[string]any{
					{"type": "tool-result", "toolCallId": callID, "toolName": "Read", "result": "ok"},
				},
			})
			blobs[bA] = string(aMsg)
			blobs[bT] = string(tMsg)
			order = append(order, bA, bT)
		}
		createTestCursorHostSessionDB(t, sdir, sidRaw, blobs, order)
		st.Upsert(UpsertInput{
			Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true,
			TranscriptPath: cursorHostPrefix + sidRaw, HasTranscript: true,
		})
	}

	assertSingleUser := func(t *testing.T, threadID string, wantTurnID string) {
		t.Helper()
		res := fetchWatchedItemsTest(t, threadID, -1)
		userCount := 0
		for _, it := range res.Items {
			if strings.Contains(it.ID, "@live-") {
				t.Fatalf("unexpected @live- duplicate item: %+v", it)
			}
			if it.Kind == "user" {
				userCount++
			}
		}
		if userCount != 1 {
			t.Fatalf("user items = %d, want 1 (total items=%d runs=%d)", userCount, len(res.Items), len(res.Runs))
		}
		if len(res.Runs) != 1 || res.Runs[0].Status != "running" {
			t.Fatalf("runs = %+v, want 1 running run", res.Runs)
		}
		if wantTurnID != "" && res.Runs[0].TurnID != wantTurnID {
			t.Fatalf("run[0].TurnID = %q, want %q", res.Runs[0].TurnID, wantTurnID)
		}
	}

	t.Run("cold_cache_with_requestId", func(t *testing.T) {
		sidRaw := "istio-cold-reqid"
		buildSessionDB(sidRaw, true)
		recordCursorLivePrompt(sidRaw, turnID, promptText, 0, submitAtMs)
		assertSingleUser(t, "cursor:"+sidRaw, turnID)
	})

	t.Run("cold_cache_without_requestId_minute_floored", func(t *testing.T) {
		sidRaw := "istio-cold-noreqid"
		buildSessionDB(sidRaw, false)
		recordCursorLivePrompt(sidRaw, turnID, promptText, 0, submitAtMs)
		assertSingleUser(t, "cursor:"+sidRaw, "")
	})

	t.Run("post_commit_attach_probe_with_and_without_requestId", func(t *testing.T) {
		for _, withReq := range []bool{true, false} {
			sidRaw := fmt.Sprintf("istio-post-probe-%v", withReq)
			buildSessionDB(sidRaw, withReq)
			// Warm persistedUsers AFTER SQLite already committed the user turn + 32 steps.
			assertSingleUser(t, "cursor:"+sidRaw, func() string {
				if withReq {
					return turnID
				}
				return ""
			}())
			// Delayed AttachSession probe fires post-commit.
			dir := cursorDaemonShortTempDir(t, "am-post-")
			sock := filepath.Join(dir, "daemon.sock")
			cursorDaemonStartH2CServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = cursorDaemonReadReqFrame(r.Body)
				w.Header().Set("Content-Type", "application/connect+json")
				b1, _ := json.Marshal(map[string]any{"eventId": "1", "turnStarted": map[string]any{"turnId": turnID}})
				_ = cursorDaemonWriteFrame(w, 0x00, b1)
				b2, _ := json.Marshal(map[string]any{
					"eventId": "2",
					"interactionUpdate": map[string]any{
						"messageStartedAtMs": fmt.Sprintf("%d", submitAtMs),
						"userMessageAppended": map[string]any{
							"userMessage": map[string]any{"messageId": "m-1", "text": promptText},
						},
					},
				})
				_ = cursorDaemonWriteFrame(w, 0x00, b2)
				_ = cursorDaemonWriteFrame(w, 0x02, []byte(`{}`))
			}))
			cl := NewCursorDaemonClient(sock)
			probeCursorHostRunningPrompt(context.Background(), cl, sidRaw, turnID)
			assertSingleUser(t, "cursor:"+sidRaw, "")
		}
	})

	t.Run("post_commit_beforeSubmitPrompt_race", func(t *testing.T) {
		sidRaw := "istio-post-hook"
		buildSessionDB(sidRaw, false)
		// /items reads SQLite just before beforeSubmitPrompt arrives.
		assertSingleUser(t, "cursor:"+sidRaw, "")
		recordCursorLivePrompt(sidRaw, turnID, promptText, 0, submitAtMs)
		assertSingleUser(t, "cursor:"+sidRaw, "")
	})
}

func TestCursorLivePromptTextWhitespaceAttachmentsAndLiteralTags(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	now := time.Now().UnixMilli()

	// Literal <user_query> in user prose (no closing tag) must not be stripped.
	litPrompt := "explain why <user_query> breaks parser\r\n  with   spaces"
	sidLit := "lit-tag-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidLit, State: StateRunning, HasState: true})
	recordCursorLivePrompt(sidLit, "t-lit", litPrompt, 0, now)
	persistedLit, _ := cleanCursorUserText("<user_query>\nexplain why <user_query> breaks parser\nwith spaces\n</user_query>")
	gotItems, _ := applyCursorLivePrompts("cursor:"+sidLit, sidLit,
		[]*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: persistedLit, StartedAt: now}},
		[]*ORun{{ID: "r0", Index: 0, Prompt: persistedLit, Status: "running", StartedAt: now}},
	)
	if len(gotItems) != 1 {
		t.Fatalf("literal tag + CRLF prompt duplicated: got %d items (%+v)", len(gotItems), gotItems)
	}

	// Image-only prompt with differing image count between hook and SQLite must reconcile.
	sidImg := "img-only-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidImg, State: StateRunning, HasState: true})
	recordCursorLivePrompt(sidImg, "t-img", "", 1, now)
	gotImg, _ := applyCursorLivePrompts("cursor:"+sidImg, sidImg,
		[]*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "[2 images attached]", StartedAt: now}},
		[]*ORun{{ID: "r0", Index: 0, Prompt: "[2 images attached]", Status: "running", StartedAt: now}},
	)
	if len(gotImg) != 1 {
		t.Fatalf("image-only prompt duplicated: got %d items (%+v)", len(gotImg), gotImg)
	}
}

func TestCursorLivePromptDualAndTripleSources(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	now := time.Now().UnixMilli()

	// All three sources (cursor_send + beforeSubmitPrompt + AttachSession) with mismatched hook/probe IDs.
	sidAll := "triple-src-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidAll, State: StateRunning, HasState: true})
	coldBaseline := captureCursorPromptBaseline(sidAll)
	recordCursorLivePrompt(sidAll, "gen-hook-1", "deploy staging cluster", 0, now)
	recordCursorLivePromptProbe(sidAll, "turn-host-1", "deploy staging cluster", 0, now+120)
	recordCursorLivePromptWithBaseline(sidAll, "", "deploy staging cluster", 0, now+150, coldBaseline)

	preItems, preRuns := applyCursorLivePrompts("cursor:"+sidAll, sidAll, nil, nil)
	if len(preItems) != 1 || len(preRuns) != 1 {
		t.Fatalf("triple-source pre-commit overlay = %d items / %d runs, want 1/1", len(preItems), len(preRuns))
	}

	// Commit with host turn ID and verify reconciliation plus late ack / late probe suppression.
	committed := []*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "deploy staging cluster", StartedAt: now}}
	committedRuns := []*ORun{{ID: "r0", Index: 0, TurnID: "turn-host-1", Prompt: "deploy staging cluster", Status: "running", StartedAt: now}}
	postItems, _ := applyCursorLivePrompts("cursor:"+sidAll, sidAll, committed, committedRuns)
	if len(postItems) != 1 {
		t.Fatalf("triple-source post-commit = %d items, want 1", len(postItems))
	}

	// Late cold-cache send ack and late probe arriving AFTER reconciliation must be suppressed.
	if recordCursorLivePromptWithBaseline(sidAll, "", "deploy staging cluster", 0, now+250, coldBaseline) {
		t.Fatal("late cold-cache send ack should be suppressed after reconciliation")
	}
	if recordCursorLivePromptProbe(sidAll, "turn-host-1", "deploy staging cluster", 0, now+300) {
		t.Fatal("late probe for already-persisted turn should be suppressed")
	}

	// Reverse order: AttachSession probe arrives before beforeSubmitPrompt with mismatched IDs.
	sidRev := "triple-src-rev"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRev, State: StateRunning, HasState: true})
	recordCursorLivePromptProbe(sidRev, "turn-rev-1", "check logs", 0, now)
	recordCursorLivePrompt(sidRev, "gen-rev-1", "check logs", 0, now+100)
	revPre, _ := applyCursorLivePrompts("cursor:"+sidRev, sidRev, nil, nil)
	if len(revPre) != 1 {
		t.Fatalf("reverse probe+hook pre-commit = %d items, want 1", len(revPre))
	}
	revPost, _ := applyCursorLivePrompts("cursor:"+sidRev, sidRev,
		[]*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "check logs", StartedAt: now}},
		[]*ORun{{ID: "r0", Index: 0, TurnID: "turn-rev-1", Prompt: "check logs", Status: "running", StartedAt: now}},
	)
	if len(revPost) != 1 {
		t.Fatalf("reverse probe+hook post-commit = %d items, want 1", len(revPost))
	}

	// Late probe after cursor_send already reconciled a turn without a persisted TurnID.
	sidNoID := "send-then-probe-noid"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidNoID, State: StateRunning, HasState: true})
	bNoID := captureCursorPromptBaseline(sidNoID)
	recordCursorLivePromptWithBaseline(sidNoID, "", "run tests", 0, now, bNoID)
	_, _ = applyCursorLivePrompts("cursor:"+sidNoID, sidNoID,
		[]*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "run tests", StartedAt: now}},
		[]*ORun{{ID: "r0", Index: 0, Prompt: "run tests", Status: "running", StartedAt: now}},
	)
	if recordCursorLivePromptProbe(sidNoID, "t-late-probe", "run tests", 0, now+200) {
		t.Fatal("late probe duplicated a turn already reconciled from cursor_send")
	}
}

func TestCursorLivePromptLegitimateRepeatedPrompt(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	tsLabel := "Monday, Dec 21, 2026, 2:35 PM (UTC+5:30)"
	minMs := parseCursorTime(tsLabel)

	t.Run("same_minute_with_turnID_cold_cache", func(t *testing.T) {
		sidRaw := "rep-same-min-tid"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		turn1Items := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: minMs, EndedAt: minMs},
		}
		turn1Runs := []*ORun{{ID: "r0", Index: 0, TurnID: "t1", Prompt: "continue", Status: "completed", StartedAt: minMs, EndedAt: minMs}}

		recordCursorLivePrompt(sidRaw, "t2", "continue", 0, minMs+30_000)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("same-minute repeat pre-commit = %d items / %d runs, want 3/2", len(gotItems), len(gotRuns))
		}

		// Commit turn 2 and confirm reconciliation to 2 user items (3 total), not 3 user items.
		turn2Items := append(append([]*OItem{}, turn1Items...),
			&OItem{ID: "u1", RunID: "r1", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
		)
		turn2Runs := append(append([]*ORun{}, turn1Runs...),
			&ORun{ID: "r1", Index: 1, TurnID: "t2", Prompt: "continue", Status: "running", StartedAt: minMs},
		)
		finalItems, finalRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn2Items, turn2Runs)
		if len(finalItems) != 3 || len(finalRuns) != 2 {
			t.Fatalf("same-minute repeat post-commit = %d items / %d runs, want 3/2", len(finalItems), len(finalRuns))
		}
		for _, it := range finalItems {
			if strings.Contains(it.ID, "@live-") {
				t.Fatalf("unexpected @live- item after turn 2 commit: %+v", it)
			}
		}
	})

	t.Run("same_minute_without_turnID_warm_hook_and_send", func(t *testing.T) {
		for _, viaSend := range []bool{false, true} {
			sidRaw := fmt.Sprintf("rep-same-min-warm-%v", viaSend)
			st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
			turn1Items := []*OItem{
				{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
				{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: minMs, EndedAt: minMs},
			}
			turn1Runs := []*ORun{{ID: "r0", Index: 0, Prompt: "continue", Status: "completed", StartedAt: minMs, EndedAt: minMs}}
			// Warm persistedUsers with completed Turn 1.
			_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)

			if viaSend {
				base := captureCursorPromptBaseline(sidRaw)
				recordCursorLivePromptWithBaseline(sidRaw, "", "continue", 0, minMs+30_000, base)
			} else {
				recordCursorLivePrompt(sidRaw, "", "continue", 0, minMs+30_000)
			}

			gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)
			if len(gotItems) != 3 || len(gotRuns) != 2 {
				t.Fatalf("viaSend=%v pre-commit = %d items / %d runs, want 3/2", viaSend, len(gotItems), len(gotRuns))
			}

			turn2Items := append(append([]*OItem{}, turn1Items...),
				&OItem{ID: "u1", RunID: "r1", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
			)
			turn2Runs := append(append([]*ORun{}, turn1Runs...),
				&ORun{ID: "r1", Index: 1, Prompt: "continue", Status: "running", StartedAt: minMs},
			)
			finalItems, finalRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn2Items, turn2Runs)
			if len(finalItems) != 3 || len(finalRuns) != 2 {
				t.Fatalf("viaSend=%v post-commit = %d items / %d runs, want 3/2", viaSend, len(finalItems), len(finalRuns))
			}
		}
	})

	t.Run("later_minute_without_turnID_cold_cache", func(t *testing.T) {
		sidRaw := "rep-later-min-cold"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		turn1Items := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs - 120_000, EndedAt: minMs - 120_000},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: minMs - 120_000, EndedAt: minMs - 120_000},
		}
		turn1Runs := []*ORun{{ID: "r0", Index: 0, Prompt: "continue", Status: "completed", StartedAt: minMs - 120_000, EndedAt: minMs - 120_000}}
		recordCursorLivePrompt(sidRaw, "", "continue", 0, minMs+15_000)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("later-minute cold repeat = %d items / %d runs, want 3/2", len(gotItems), len(gotRuns))
		}
	})
}

func TestCursorLivePromptImmediateDisplayAndThreadPushWake(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	raw := "wake-brand-new-1"
	threadID := "cursor:" + raw
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: raw, State: StateRunning, HasState: true})

	viewing.Lock()
	viewing.by["test-live-prompt-viewer"] = viewReport{ids: []string{threadID}, until: time.Now().Add(time.Minute)}
	viewing.Unlock()
	t.Cleanup(func() {
		viewing.Lock()
		delete(viewing.by, "test-live-prompt-viewer")
		viewing.Unlock()
	})

	// Drain any pending wakeup, then confirm brand-new prompt wakes thread_push.
	select {
	case <-threadPushWakeCh:
	default:
	}
	stampBefore := cursorLivePromptStamp(raw)
	if !recordCursorLivePrompt(raw, "turn-wake-1", "brand new immediate prompt", 0, time.Now().UnixMilli()) {
		t.Fatal("recordCursorLivePrompt returned false for brand-new prompt")
	}
	select {
	case <-threadPushWakeCh:
	default:
		t.Fatal("thread_push did not receive wakeup signal")
	}
	if cursorLivePromptStamp(raw) == stampBefore {
		t.Fatal("cursorLivePromptStamp did not change")
	}
	res := fetchWatchedItemsTest(t, threadID, -1)
	if len(res.Items) != 1 || res.Items[0].Text != "brand new immediate prompt" || len(res.Runs) != 1 || res.Runs[0].TurnID != "turn-wake-1" {
		t.Fatalf("unexpected immediate WatchedItems: %+v", res)
	}
}

func TestCursorDesktopBubbleRequestIDTurnMatch(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	cid := "desk-reqid-1"
	st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: cid, State: StateRunning, HasState: true})
	_, err = db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)`,
		"bubbleId:"+cid+":b1",
		[]byte(`{"type":1,"requestId":"req-desk-1","text":"<timestamp>Monday, Dec 21, 2026, 2:35 PM (UTC+5:30)</timestamp>\n<user_query>desktop question</user_query>"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	heads := []cursorBubbleHead{{BubbleID: "b1", Type: 1}}
	items, runs := cursorBubbleItems(db, "cursor:"+cid, cid, heads, 1797843900000)
	if len(runs) != 1 || runs[0].TurnID != "req-desk-1" {
		t.Fatalf("runs = %+v, want TurnID req-desk-1", runs)
	}
	recordCursorLivePrompt(cid, "req-desk-1", "desktop question", 0, 1797843925000)
	gotItems, gotRuns := applyCursorLivePrompts("cursor:"+cid, cid, items, runs)
	if len(gotItems) != 1 || len(gotRuns) != 1 {
		t.Fatalf("desktop bubble TurnID reconciliation = %d items / %d runs, want 1/1", len(gotItems), len(gotRuns))
	}
}

func TestCursorLivePromptCodexReviewRegressions(t *testing.T) {
	resetCursorLivePrompts(t)
	prevStore := store
	st := NewStore()
	store = st
	t.Cleanup(func() { store = prevStore })

	tsLabel := "Monday, Dec 21, 2026, 2:35 PM (UTC+5:30)"
	minMs := parseCursorTime(tsLabel)
	now := time.Now().UnixMilli()

	// Codex #1: Cold-cache same-minute repeat without TurnID after Turn 1 finished with a final agent reply.
	t.Run("cold_cache_same_minute_repeat_without_turnID", func(t *testing.T) {
		sidRaw := "codex-1-cold-repeat"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		turn1Items := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: minMs, EndedAt: minMs},
		}
		turn1Runs := []*ORun{{ID: "r0", Index: 0, Prompt: "continue", Status: "completed", StartedAt: minMs, EndedAt: minMs}}

		recordCursorLivePrompt(sidRaw, "", "continue", 0, minMs+30_000)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("cold same-minute repeat hidden: items=%d runs=%d, want 3/2", len(gotItems), len(gotRuns))
		}
	})

	// Codex #2: Intermediate assistant agent narration followed by tool call must still reconcile post-commit.
	t.Run("post_commit_intermediate_agent_then_tool", func(t *testing.T) {
		sidRaw := "codex-2-mid-agent"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		u0 := &OItem{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "check the config", StartedAt: minMs, EndedAt: minMs}
		r0 := &ORun{ID: "r0", Index: 0, Prompt: "check the config", Status: "running", StartedAt: minMs}
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, []*OItem{u0}, []*ORun{r0})

		recordCursorLivePrompt(sidRaw, "gen-mid-1", "check the config", 0, minMs+12_000)
		midItems := []*OItem{
			u0,
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "I will check the configuration", StartedAt: minMs},
			{ID: "t0", RunID: "r0", Kind: "other", Command: "Read", Status: "started", StartedAt: minMs},
		}
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, midItems, []*ORun{r0})
		if len(gotItems) != 3 || len(gotRuns) != 1 {
			t.Fatalf("intermediate agent + tool duplicated: items=%d runs=%d, want 3/1", len(gotItems), len(gotRuns))
		}
	})

	// Codex #3: Hook delayed >5s after /items observed an in-progress turn without requestId must still reconcile.
	t.Run("hook_delayed_past_5s_in_progress_turn", func(t *testing.T) {
		sidRaw := "codex-3-slow-hook"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		persisted := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "audit mesh", StartedAt: minMs, EndedAt: minMs},
			{ID: "t0", RunID: "r0", Kind: "other", Command: "Read", Status: "started", StartedAt: minMs},
		}
		runs := []*ORun{{ID: "r0", Index: 0, Prompt: "audit mesh", Status: "running", StartedAt: minMs}}
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, persisted, runs)

		recordCursorLivePrompt(sidRaw, "gen-slow-1", "audit mesh", 0, minMs+15_000)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, persisted, runs)
		if len(gotItems) != 2 || len(gotRuns) != 1 {
			t.Fatalf("delayed hook duplicated in-progress turn: items=%d runs=%d, want 2/1", len(gotItems), len(gotRuns))
		}
	})

	// Codex #4: beforeSubmitPrompt (gen-hook-1) + wave5_api SendMessage (turn-host-1) must merge into one overlay.
	t.Run("hook_and_wave5_send_with_distinct_IDs", func(t *testing.T) {
		sidRaw := "codex-4-hook-send"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		base := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePrompt(sidRaw, "gen-hook-1", "deploy mesh", 0, now)
		recordCursorLivePromptWithBaseline(sidRaw, "turn-host-1", "deploy mesh", 0, now+150, base)

		preItems, preRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, nil, nil)
		if len(preItems) != 1 || len(preRuns) != 1 {
			t.Fatalf("hook + wave5 send pre-commit = %d items / %d runs, want 1/1", len(preItems), len(preRuns))
		}
		postItems, postRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw,
			[]*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "deploy mesh", StartedAt: now}},
			[]*ORun{{ID: "r0", Index: 0, TurnID: "turn-host-1", Prompt: "deploy mesh", Status: "running", StartedAt: now}},
		)
		if len(postItems) != 1 || len(postRuns) != 1 {
			t.Fatalf("hook + wave5 send post-commit = %d items / %d runs, want 1/1", len(postItems), len(postRuns))
		}
	})

	// Codex #5: Settled Turn A must not collapse with a brand-new ID-less Turn B send 2s later.
	t.Run("idless_send_does_not_collapse_into_settled_turn", func(t *testing.T) {
		sidRaw := "codex-5-settled-repeat"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		recordCursorLivePrompt(sidRaw, "turn-A", "continue", 0, now)
		markCursorLivePromptSettled(sidRaw, "turn-A")

		baseB := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePromptWithBaseline(sidRaw, "", "continue", 0, now+2_000, baseB)

		// SQLite commits Turn A; Turn B must remain overlaid.
		itemsA := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: now},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done A", StartedAt: now + 500},
		}
		runsA := []*ORun{{ID: "r0", Index: 0, TurnID: "turn-A", Prompt: "continue", Status: "completed", StartedAt: now, EndedAt: now + 500}}
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("new Turn B collapsed into settled Turn A: items=%d runs=%d, want 3/2", len(gotItems), len(gotRuns))
		}
		// Second read with unchanged SQLite must NOT match Turn B against Turn A's claimed u0.
		gotItems2, gotRuns2 := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)
		if len(gotItems2) != 3 || len(gotRuns2) != 2 {
			t.Fatalf("second read dropped Turn B against claimed u0: items=%d runs=%d, want 3/2", len(gotItems2), len(gotRuns2))
		}
	})

	// Codex #6: Incremental /items?after=<cursor> must observe a newly acquired TurnID on a live overlay.
	t.Run("incremental_cursor_updates_when_turnID_acquired", func(t *testing.T) {
		sidRaw := "codex-6-inc-turnid"
		threadID := "cursor:" + sidRaw
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		base := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePromptWithBaseline(sidRaw, "", "check cursor update", 0, now, base)

		res0 := fetchWatchedItemsTest(t, threadID, -1)
		if len(res0.Runs) != 1 || res0.Runs[0].TurnID != "" {
			t.Fatalf("initial overlay runs = %+v, want empty TurnID", res0.Runs)
		}
		stamp0 := cursorLivePromptStamp(sidRaw)

		recordCursorLivePrompt(sidRaw, "turn-acquired-1", "check cursor update", 0, now+50)
		if cursorLivePromptStamp(sidRaw) == stamp0 {
			t.Fatal("cursorLivePromptStamp did not bump when TurnID was acquired")
		}
		res1 := fetchWatchedItemsTest(t, threadID, res0.Cursor)
		if !res1.Reset || len(res1.Runs) != 1 || res1.Runs[0].TurnID != "turn-acquired-1" {
			t.Fatalf("incremental /items did not deliver acquired TurnID: %+v", res1)
		}
	})

	// Pass-2 Codex #1: Late SendMessage ack with persisted TurnID H drops unsettled cross-source hook alias G.
	t.Run("late_persisted_send_ack_drops_hook_alias", func(t *testing.T) {
		sidRaw := "codex-p2-1-alias"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		base := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePrompt(sidRaw, "gen-G", "deploy cluster", 0, now)
		persistedItems := []*OItem{{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "deploy cluster", StartedAt: now}}
		persistedRuns := []*ORun{{ID: "r0", Index: 0, TurnID: "host-H", Prompt: "deploy cluster", Status: "running", StartedAt: now}}
		// /items sees host-H before SendMessage returns.
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, persistedItems, persistedRuns)
		// SendMessage returns host-H, which is already persisted; must drop gen-G alias too.
		if recordCursorLivePromptWithBaseline(sidRaw, "host-H", "deploy cluster", 0, now+100, base) {
			t.Fatal("late persisted SendMessage ack should return false")
		}
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, persistedItems, persistedRuns)
		if len(gotItems) != 1 || len(gotRuns) != 1 || gotRuns[0].Status != "running" {
			t.Fatalf("hook alias survived late persisted send ack: items=%d runs=%+v", len(gotItems), gotRuns)
		}
	})

	// Pass-2 Codex #3: AttachSession probe for same-minute repeat without TurnID must not be swallowed by completed Turn 1.
	t.Run("probe_same_minute_repeat_without_turnID", func(t *testing.T) {
		sidRaw := "codex-p2-3-probe-rep"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		turn1Items := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: minMs, EndedAt: minMs},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done", StartedAt: minMs, EndedAt: minMs},
		}
		turn1Runs := []*ORun{{ID: "r0", Index: 0, Prompt: "continue", Status: "completed", StartedAt: minMs, EndedAt: minMs}}
		recordCursorLivePromptProbe(sidRaw, "t-probe-2", "continue", 0, minMs+30_000)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, turn1Items, turn1Runs)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("probe same-minute repeat swallowed by completed Turn 1: items=%d runs=%d, want 3/2", len(gotItems), len(gotRuns))
		}
	})

	// Pass-2 Codex #4: Intermediate assistant text seen before delayed hook, then followed by tool call, must still reconcile.
	t.Run("delayed_hook_after_transient_intermediate_agent_text", func(t *testing.T) {
		sidRaw := "codex-p2-4-transient-agent"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		u0 := &OItem{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "inspect nodes", StartedAt: minMs}
		a0 := &OItem{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "Checking nodes now.", StartedAt: minMs}
		r0 := &ORun{ID: "r0", Index: 0, Prompt: "inspect nodes", Status: "running", StartedAt: minMs}
		// Read 1 sees u0 + transient intermediate agent text before tool call arrives.
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, []*OItem{u0, a0}, []*ORun{r0})
		// Delayed hook arrives while a0 was at tail.
		recordCursorLivePrompt(sidRaw, "gen-mid-4", "inspect nodes", 0, minMs+12_000)
		// SQLite appends the tool call; next read must reconcile cleanly.
		withTool := []*OItem{u0, a0, {ID: "t0", RunID: "r0", Kind: "other", Command: "Read", Status: "started", StartedAt: minMs}}
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, withTool, []*ORun{r0})
		if len(gotItems) != 3 || len(gotRuns) != 1 {
			t.Fatalf("transient intermediate agent text blocked reconciliation: items=%d runs=%d, want 3/1", len(gotItems), len(gotRuns))
		}
	})

	// Pass-2 Codex #5: Exact TurnID match must take precedence over cross-source text merge.
	t.Run("exact_turnID_beats_cross_source_text_merge", func(t *testing.T) {
		sidRaw := "codex-p2-5-id-precedence"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		base := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePrompt(sidRaw, "turn-A", "continue", 0, now)
		recordCursorLivePrompt(sidRaw, "turn-B", "continue", 0, now+1_000)
		recordCursorLivePromptWithBaseline(sidRaw, "turn-B", "continue", 0, now+1_100, base)

		// Settling turn-B must NOT settle turn-A.
		markCursorLivePromptSettled(sidRaw, "turn-B")
		cursorLivePrompts.mu.Lock()
		list := append([]cursorLivePrompt(nil), cursorLivePrompts.bySession[sidRaw]...)
		cursorLivePrompts.mu.Unlock()
		if len(list) != 2 {
			t.Fatalf("expected 2 entries, got %d (%+v)", len(list), list)
		}
		if list[0].TurnID != "turn-A" || list[0].SettledAt != 0 || list[0].matchesTurnID("turn-B") {
			t.Fatalf("turn-A was polluted by turn-B send ack: %+v", list[0])
		}
		if list[1].TurnID != "turn-B" || list[1].SettledAt == 0 {
			t.Fatalf("turn-B was not settled cleanly: %+v", list[1])
		}
	})

	// Pass-3 Codex P2 #1: Late persisted ack for Turn A must not delete distinct Turn B with identical text.
	t.Run("late_persisted_ack_preserves_distinct_turnB", func(t *testing.T) {
		sidRaw := "codex-p3-1-preserve-b"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		baseA := captureCursorPromptBaseline(sidRaw)
		itemsA := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: now},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done A", StartedAt: now + 200},
		}
		runsA := []*ORun{{ID: "r0", Index: 0, TurnID: "host-A", Prompt: "continue", Status: "completed", StartedAt: now, EndedAt: now + 200}}
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)
		// Turn B submits via hook right after Turn A completed.
		recordCursorLivePrompt(sidRaw, "gen-B", "continue", 0, now+1_000)
		// Late SendMessage ack for Turn A arrives within 3s.
		_ = recordCursorLivePromptWithBaseline(sidRaw, "host-A", "continue", 0, now+1_100, baseA)
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("late persisted ack for Turn A deleted Turn B: items=%d runs=%d, want 3/2", len(gotItems), len(gotRuns))
		}
	})

	// Pass-3 Codex P2 #2: Probe for Turn B after ID-less Turn A reconciled must not be suppressed.
	t.Run("probe_for_turnB_after_idless_turnA_reconciled", func(t *testing.T) {
		sidRaw := "codex-p3-2-probe-b"
		st.Upsert(UpsertInput{Tool: ToolCursor, SessionID: sidRaw, State: StateRunning, HasState: true})
		baseA := captureCursorPromptBaseline(sidRaw)
		recordCursorLivePromptWithBaseline(sidRaw, "", "continue", 0, now, baseA)
		itemsA := []*OItem{
			{ID: "u0", RunID: "r0", Kind: "user", Status: "completed", Text: "continue", StartedAt: now},
			{ID: "a0", RunID: "r0", Kind: "agent", Status: "completed", Text: "done A", StartedAt: now + 500},
		}
		runsA := []*ORun{{ID: "r0", Index: 0, Prompt: "continue", Status: "completed", StartedAt: now, EndedAt: now + 500}}
		_, _ = applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)

		// Turn B starts 4s later and is captured via AttachSession probe.
		if !recordCursorLivePromptProbe(sidRaw, "t-probe-B", "continue", 0, now+4_000) {
			t.Fatal("probe for Turn B was falsely suppressed by reconciled Turn A")
		}
		gotItems, gotRuns := applyCursorLivePrompts("cursor:"+sidRaw, sidRaw, itemsA, runsA)
		if len(gotItems) != 3 || len(gotRuns) != 2 {
			t.Fatalf("probe Turn B did not overlay: items=%d runs=%d, want 3/2", len(gotItems), len(gotRuns))
		}
	})
}
