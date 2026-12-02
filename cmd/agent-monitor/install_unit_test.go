package main

import (
	"strings"
	"testing"
)

func TestSystemdUnit(t *testing.T) {
	u := systemdUnit("/opt/am bin/agent-monitor")
	for _, want := range []string{"ExecStart=/opt/am\\x20bin/agent-monitor\n", "WantedBy=default.target", "[Service]"} {
		if !strings.Contains(u, want) {
			t.Fatalf("unit lacks %q:\n%s", want, u)
		}
	}
}
