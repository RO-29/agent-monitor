//go:build darwin

package main

import (
	"strings"

	"golang.org/x/sys/unix"
)

type bootIdentity struct {
	BootID  string
	BootSec int64
}

// systemBootIdentity returns macOS's immutable boot session UUID and boot epoch seconds.
func systemBootIdentity() bootIdentity {
	var out bootIdentity
	if uuid, err := unix.Sysctl("kern.bootsessionuuid"); err == nil {
		out.BootID = strings.TrimSpace(strings.TrimRight(uuid, "\x00"))
	}
	if tv, err := unix.SysctlTimeval("kern.boottime"); err == nil && tv != nil && tv.Sec > 0 {
		out.BootSec = int64(tv.Sec)
	}
	return out
}
