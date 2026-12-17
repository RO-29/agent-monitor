//go:build !darwin

package main

import (
	"os"
	"strconv"
	"strings"
)

type bootIdentity struct {
	BootID  string
	BootSec int64
}

// systemBootIdentity reads the Linux kernel boot UUID and /proc/stat btime.
func systemBootIdentity() bootIdentity {
	var out bootIdentity
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		out.BootID = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if rest, ok := strings.CutPrefix(line, "btime "); ok {
				if sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && sec > 0 {
					out.BootSec = sec
				}
				break
			}
		}
	}
	return out
}
