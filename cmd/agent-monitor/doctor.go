package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type doctorCheck struct {
	Name     string
	OK       bool
	Required bool
	Detail   string
	Fix      string
}

// formatDoctor renders the checklist and returns the number of failed required checks.
func formatDoctor(checks []doctorCheck) (string, int) {
	var b strings.Builder
	failed := 0
	for _, c := range checks {
		mark := "OK  "
		switch {
		case !c.OK && c.Required:
			mark = "FAIL"
			failed++
		case !c.OK:
			mark = "WARN"
		}
		fmt.Fprintf(&b, "[%s] %s", mark, c.Name)
		if c.Detail != "" {
			fmt.Fprintf(&b, " (%s)", c.Detail)
		}
		b.WriteString("\n")
		if !c.OK && c.Fix != "" {
			fmt.Fprintf(&b, "       fix: %s\n", c.Fix)
		}
	}
	return b.String(), failed
}

func doctorFindBin(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range binDirs {
		p := filepath.Join(homeDir(), d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// doctorHookFile reports whether file exists and names the agent-monitor hook script; it never prints the content.
func doctorHookFile(file, script string) (bool, string) {
	p := filepath.Join(homeDir(), file)
	b, err := os.ReadFile(p)
	if err != nil {
		return false, "~/" + file + " not found"
	}
	if !strings.Contains(string(b), script) {
		return false, "~/" + file + " has no " + script + " entry"
	}
	return true, "~/" + file
}

func doctorDirWritable(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	return os.Remove(name) == nil
}

func runDoctorChecks() []doctorCheck {
	var out []doctorCheck
	add := func(c doctorCheck) { out = append(out, c) }

	tmux := doctorFindBin("tmux")
	add(doctorCheck{Name: "tmux found", OK: tmux != "", Required: true, Detail: tmux, Fix: "install tmux (brew install tmux) and keep it on PATH"})

	exe, _ := os.Executable()
	helper := filepath.Join(filepath.Dir(exe), rustHelperName)
	st, err := os.Stat(helper)
	add(doctorCheck{Name: "am-helper next to the binary", OK: err == nil && st.Mode().IsRegular(), Required: true, Detail: helper,
		Fix: "build it with rust/am-helper/build.sh and copy it next to " + exe})

	url := daemonURL() + "/api/health"
	ok, detail := false, url
	if resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(url); err == nil {
		resp.Body.Close()
		ok = resp.StatusCode == http.StatusOK
		detail = fmt.Sprintf("%s -> %d", url, resp.StatusCode)
	}
	add(doctorCheck{Name: "daemon reachable", OK: ok, Required: true, Detail: detail, Fix: "start the daemon: agent-monitor (or check $AGENT_MONITOR_PORT)"})

	// A hook is required only when its agent is installed.
	for _, h := range []struct{ name, bin, file, script string }{
		{"Claude Code hooks installed", "claude", ".claude/settings.json", "claude-hook.sh"},
		{"Codex hooks installed", "codex", ".codex/hooks.json", "codex-hook.sh"},
	} {
		if doctorFindBin(h.bin) == "" {
			continue
		}
		ok, d := doctorHookFile(h.file, h.script)
		add(doctorCheck{Name: h.name, OK: ok, Required: true, Detail: d, Fix: "run: agent-monitor install"})
	}

	for _, a := range []string{"claude", "codex", "cursor-agent", "opencode", "pi"} {
		p := doctorFindBin(a)
		add(doctorCheck{Name: a + " CLI on PATH", OK: p != "", Detail: p, Fix: "optional: install " + a + " if you use it"})
	}

	dir := stateDir()
	add(doctorCheck{Name: "data dir writable", OK: doctorDirWritable(dir), Required: true, Detail: dir, Fix: "make " + dir + " writable: chmod u+w " + dir})

	ts := doctorFindBin("tailscale")
	add(doctorCheck{Name: "Tailscale present (optional)", OK: ts != "", Detail: ts, Fix: "optional: install Tailscale for phone access"})
	return out
}

func runDoctorCmd(_ []string) int {
	text, failed := formatDoctor(runDoctorChecks())
	fmt.Print(text)
	if failed > 0 {
		fmt.Printf("\n%d required check(s) failed.\n", failed)
		return 1
	}
	fmt.Println("\nAll required checks passed.")
	return 0
}
