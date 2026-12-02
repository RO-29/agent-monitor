package main

import (
	"os"
	"testing"
)

// allowCwds makes dirs known folders for the length of the test.
func allowCwds(t *testing.T, dirs ...string) {
	t.Helper()
	knownCwdExtra.mu.Lock()
	old := knownCwdExtra.dirs
	knownCwdExtra.dirs = append(append([]string{}, old...), dirs...)
	knownCwdExtra.mu.Unlock()
	t.Cleanup(func() {
		knownCwdExtra.mu.Lock()
		knownCwdExtra.dirs = old
		knownCwdExtra.mu.Unlock()
	})
}

func TestKnownCwdIncludesLiveHosts(t *testing.T) {
	dir := t.TempDir()
	prev := hostRegistry
	t.Cleanup(func() { hostRegistry = prev })
	hostRegistry = NewHostRegistry(shortTempDir(t) + "/hosts.json")
	if knownCwd(dir) {
		t.Fatal("folder known before any host registered")
	}
	hostRegistry.mu.Lock()
	hostRegistry.hosts["h1"] = &HostInfo{HostID: "h1", Pid: os.Getpid(), Cwd: dir}
	hostRegistry.mu.Unlock()
	if !knownCwd(dir) {
		t.Fatal("live host folder not known")
	}
}
