//go:build linux

package main

import (
	"fmt"
	"os"
)

// printServiceHint prints a systemd user unit and the enable commands. It never runs systemctl.
func printServiceHint() {
	exe, err := os.Executable()
	if err != nil {
		exe = "agent-monitor"
	}
	fmt.Print(systemdUnit(exe))
	fmt.Println()
	fmt.Println("Service (optional): save the unit above as ~/.config/systemd/user/agent-monitor.service, then run:")
	fmt.Println("    systemctl --user daemon-reload")
	fmt.Println("    systemctl --user enable --now agent-monitor.service")
	fmt.Println("    loginctl enable-linger \"$USER\"   # keep it running after logout")
}
