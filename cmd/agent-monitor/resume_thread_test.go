package main

import "testing"

func TestResumedThread(t *testing.T) {
	old := resumeThreadOf
	defer func() { resumeThreadOf = old }()
	resumeThreadOf = func() map[string]string { return map[string]string{"claude:b": "claude:a"} }
	hostResumes.Store("h1", "claude:b")
	hostResumes.Store("h2", "claude:c")
	defer hostResumes.Delete("h1")
	defer hostResumes.Delete("h2")
	for host, want := range map[string]string{"h1": "claude:a", "h2": "claude:c", "nope": ""} {
		if got := resumedThread(host); got != want {
			t.Errorf("resumedThread(%q) = %q, want %q", host, got, want)
		}
	}
}
