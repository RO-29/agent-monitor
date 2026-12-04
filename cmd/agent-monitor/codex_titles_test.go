package main

import (
	"strings"
	"testing"
)

func TestParseCodexSessionIndex(t *testing.T) {
	in := `{"id":"a","thread_name":"First","updated_at":"x"}
not json
{"id":"b","thread_name":"Bee"}
{"id":"a","thread_name":"Renamed"}
{"id":"b","thread_name":"  "}
{"id":"","thread_name":"No id"}
{"id":"c","thread_name":"Last no newline"}`
	got := parseCodexSessionIndex(strings.NewReader(in))
	want := map[string]string{"a": "Renamed", "b": "Bee", "c": "Last no newline"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("id %s: got %q want %q", k, got[k], v)
		}
	}
}
