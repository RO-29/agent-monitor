package main

import "strings"

// systemdUnit returns the user unit text; the binary path must not contain spaces or newlines.
func systemdUnit(exe string) string {
	exe = strings.NewReplacer("\n", "", "\r", "", " ", "\\x20").Replace(exe)
	return "[Unit]\nDescription=agent-monitor daemon\nAfter=network.target\n\n" +
		"[Service]\nExecStart=" + exe + "\nRestart=on-failure\nRestartSec=3\n" +
		"Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin\n\n" +
		"[Install]\nWantedBy=default.target\n"
}
