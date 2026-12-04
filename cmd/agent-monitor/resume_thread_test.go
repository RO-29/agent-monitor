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

func TestResumeArg(t *testing.T) {
	for in, want := range map[string]string{
		`AM_HOST_ID_ASSIGN=ab exec '/x/am-helper' run 'claude' '--resume' '5D9974DA-13b4-4283-8515-78f6ea874136'`:         "claude:5d9974da-13b4-4283-8515-78f6ea874136",
		`AM_HOST_ID_ASSIGN=ab exec '/x/am-helper' run 'codex' 'resume' '-m' 'gpt' '01a1bf26-f0aa-7d50-a036-ac2abe831a07'`: "codex:01a1bf26-f0aa-7d50-a036-ac2abe831a07",
		`AM_HOST_ID_ASSIGN=ab exec '/x/am-helper' run 'claude' '--model' 'opus'`:                                          "",
		`zsh`: "",
	} {
		if got := resumeArg(in); got != want {
			t.Errorf("resumeArg(%q) = %q, want %q", in, got, want)
		}
	}
}
