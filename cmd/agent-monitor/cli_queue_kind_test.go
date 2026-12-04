package main

import "testing"

func TestCLIQueueKind(t *testing.T) {
	for in, want := range map[string]string{
		`<event kind="repl-eval" at="2026-12-04T09:38:23Z">x</event>`:   "system",
		"<task-notification>\n<task-id>a</task-id></task-notification>": "system",
		"in databases backdoor scripts":                                 "user",
		"<div>pasted html</div>":                                        "user",
	} {
		if got := cliQueueKind(in); got != want {
			t.Errorf("cliQueueKind(%q) = %q, want %q", in, got, want)
		}
	}
}
