package main

import (
	"fmt"
	"strings"
	"time"
)

// needsYouSig holds only what changes a card, so a session's activity time alone never sends an event.
func needsYouSig(items []NeedsYouItem) string {
	var b strings.Builder
	for _, i := range items {
		step, sent := 0, int64(0)
		if i.Question != nil {
			step, sent = i.Question.Step, i.Question.SentAt
		}
		menuCnt, menuSig := 0, ""
		if i.Menu != nil {
			menuCnt = len(i.Menu.Options)
			menuSig = jsonSig(i.Menu)
		}
		fmt.Fprintf(&b, "%s:%t:%d:%d:%s:%s:%s:%s:%s:%d:%d:%s:%d:%s|",
			i.Key, i.Answerable, step, sent, i.PromptKey, i.Why, i.Message,
			i.Subagent, i.SubagentSessionID, i.QueueIndex, i.QueueTotal, i.Title, menuCnt, menuSig)
	}
	return b.String()
}

func v3Listeners() int {
	v3Bus.mu.Lock()
	defer v3Bus.mu.Unlock()
	return len(v3Bus.listeners)
}

// startNeedsYouPush sends {kind:"needs-you"} when the list changes, reading lock-free snapshots.
func startNeedsYouPush() {
	startCursorWaitRefresher()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		last := ""
		for range t.C {
			if v3Listeners() == 0 {
				last = ""
				continue
			}
			if sig := needsYouSig(needsYou()); sig != last {
				last = sig
				publishV3("needs-you", "", nil)
			}
			cursorQueueWatchTick()
		}
	}()
}
