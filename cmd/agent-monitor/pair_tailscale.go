package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type tailscaleSelf struct {
	DNSName string
	IP      string
}

// parseTailscaleStatus reads this machine's MagicDNS name and first IPv4 from `tailscale status --json`.
func parseTailscaleStatus(raw []byte) (tailscaleSelf, error) {
	var st struct {
		BackendState string
		Self         struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return tailscaleSelf{}, fmt.Errorf("tailscale status is not JSON: %w", err)
	}
	if st.BackendState != "" && st.BackendState != "Running" {
		return tailscaleSelf{}, fmt.Errorf("tailscale is %s: run `tailscale up`", st.BackendState)
	}
	out := tailscaleSelf{DNSName: strings.TrimSuffix(st.Self.DNSName, ".")}
	for _, ip := range st.Self.TailscaleIPs {
		if !strings.Contains(ip, ":") {
			out.IP = ip
			break
		}
	}
	if out.IP == "" {
		return out, fmt.Errorf("no Tailscale IPv4 in status")
	}
	return out, nil
}

func formatTailscalePair(s tailscaleSelf, port int) string {
	var b strings.Builder
	b.WriteString("Set these before you start agent-monitor (nothing was written):\n\n")
	fmt.Fprintf(&b, "  AGENT_MONITOR_BIND=%s\n", s.IP)
	if s.DNSName != "" {
		fmt.Fprintf(&b, "  AGENT_MONITOR_ALLOWED_HOSTS=%s\n", s.DNSName)
		fmt.Fprintf(&b, "  AGENT_MONITOR_PAIR_BASE=http://%s:%d\n", s.DNSName, port)
	} else {
		fmt.Fprintf(&b, "  AGENT_MONITOR_PAIR_BASE=http://%s:%d\n", s.IP, port)
	}
	b.WriteString("\nThen restart the daemon. To get the pairing link and QR code:\n")
	b.WriteString("  open Settings > Devices on this Mac and add a device.\n")
	b.WriteString("  The link looks like <PAIR_BASE>/pair#<code>. Scan the QR code with the phone.\n")
	return b.String()
}

const tailscaleInstallHint = "Tailscale is not installed. Install it from https://tailscale.com/download, sign in, then run this command again.\n"

func runPairCmd(args []string) int {
	ts := false
	for _, a := range args {
		if a == "--tailscale" {
			ts = true
		}
	}
	if !ts {
		fmt.Println("usage: agent-monitor pair --tailscale")
		return 2
	}
	bin := doctorFindBin("tailscale")
	if bin == "" {
		fmt.Print(tailscaleInstallHint)
		return 1
	}
	raw, err := exec.Command(bin, "status", "--json").Output()
	if err != nil {
		fmt.Printf("tailscale status failed: %v\nStart Tailscale and sign in, then run this command again.\n", err)
		return 1
	}
	self, err := parseTailscaleStatus(raw)
	if err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Print(formatTailscalePair(self, daemonPort()))
	return 0
}
