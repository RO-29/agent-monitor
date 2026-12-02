package main

import (
	"strings"
	"testing"
)

const ghFixture = `[{"number":1,"title":"Example one","body":"Body one","url":"https://github.com/example/repo/issues/1","labels":[{"name":"Bug"}]},
{"number":2,"title":"Example two","body":"","url":"https://github.com/example/repo/issues/2","labels":[]}]`

func TestGhRepoValidation(t *testing.T) {
	for _, ok := range []string{"example/repo", "a-b/c.d_e"} {
		if !ghRepoRe.MatchString(ok) {
			t.Errorf("rejected %q", ok)
		}
	}
	for _, bad := range []string{"", "example", "a/b/c", "-a/b", "a/b c", "a/b;ls", "--repo/x"} {
		if ghRepoRe.MatchString(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestGhParseFixture(t *testing.T) {
	is, err := ghParseIssues([]byte(ghFixture))
	if err != nil || len(is) != 2 || is[0].Labels[0].Name != "Bug" || is[1].Number != 2 {
		t.Fatalf("%v %v", is, err)
	}
	if _, err := ghParseIssues([]byte("nope")); err == nil {
		t.Fatal("bad json accepted")
	}
}

func TestGhImportDedupeAndComment(t *testing.T) {
	b, err := openBoard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	var stdin string
	old := ghRun
	defer func() { ghRun = old }()
	ghRun = func(args []string, in string) ([]byte, error) {
		calls = append(calls, args)
		stdin = in
		return []byte(ghFixture), nil
	}
	if _, err := b.importGitHub("bad repo", ""); err == nil {
		t.Fatal("bad repo accepted")
	}
	r, err := b.importGitHub("example/repo", "bug")
	if err != nil || r.Created != 2 || r.Skipped != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if !strings.Contains(strings.Join(calls[0], " "), "--label bug") {
		t.Fatalf("args %v", calls[0])
	}
	r, _ = b.importGitHub("example/repo", "")
	if r.Created != 0 || r.Skipped != 2 {
		t.Fatalf("second run %+v", r)
	}
	ts, _ := b.all()
	var one *BTask
	for i := range ts {
		if ts[i].Ext == "gh:example/repo#1" {
			one = &ts[i]
		}
	}
	if one == nil || !strings.HasPrefix(one.Body, "https://github.com/example/repo/issues/1\n") || strings.Join(one.Labels, ",") != "github,bug" {
		t.Fatalf("task %+v", one)
	}
	if err := b.commentGitHub(one.ID, "done"); err != nil || stdin != "done" || strings.Join(calls[len(calls)-1], " ") != "issue comment 1 --repo example/repo --body-file -" {
		t.Fatalf("comment %v %q %v", calls[len(calls)-1], stdin, err)
	}
	plain, _ := b.create(boardCreateIn{Title: "plain"})
	if err := b.commentGitHub(plain.ID, "x"); err == nil {
		t.Fatal("commented on a task with no issue")
	}
}
