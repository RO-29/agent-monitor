package main

import (
	"os"
	"strings"
	"testing"
)

func TestFormatDoctor(t *testing.T) {
	out, failed := formatDoctor([]doctorCheck{
		{Name: "tmux found", OK: true, Required: true, Detail: "/usr/bin/tmux", Fix: "x"},
		{Name: "daemon reachable", OK: false, Required: true, Fix: "start it"},
		{Name: "pi CLI on PATH", OK: false, Fix: "install pi"},
	})
	if failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
	for _, want := range []string{"[OK  ] tmux found (/usr/bin/tmux)", "[FAIL] daemon reachable", "fix: start it", "[WARN] pi CLI on PATH"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "fix: x") {
		t.Errorf("fix line printed for a passing check:\n%s", out)
	}
}

func TestDoctorHookFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if ok, _ := doctorHookFile(".codex/hooks.json", "codex-hook.sh"); ok {
		t.Fatal("missing file reported OK")
	}
	_ = os.MkdirAll(home+"/.codex", 0o755)
	if err := os.WriteFile(home+"/.codex/hooks.json", []byte(`{"hooks":{"Stop":[{"command":"/x/bin/codex-hook.sh"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := doctorHookFile(".codex/hooks.json", "codex-hook.sh"); !ok {
		t.Fatal("present hook reported missing")
	}
}
