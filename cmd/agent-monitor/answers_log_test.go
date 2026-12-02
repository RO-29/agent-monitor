package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAnswersLogLineShape(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	logAnswer("claude:s1", "iPhone", "option", "allow", "Do you want to run rm -rf?")
	b, err := os.ReadFile(answersLogPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "rm -rf") {
		t.Fatal("prompt text reached the log")
	}
	var l answerLogLine
	if err := json.Unmarshal(bytes.TrimSpace(b), &l); err != nil {
		t.Fatal(err)
	}
	if l.Session != "claude:s1" || l.Device != "iPhone" || l.Kind != "option" || l.Option != "allow" || len(l.PromptHash) != 16 || l.At == 0 {
		t.Fatalf("bad line %+v", l)
	}
}

func TestAnswersLogRotates(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	if err := os.WriteFile(answersLogPath(), bytes.Repeat([]byte("x"), answersLogMax), 0o600); err != nil {
		t.Fatal(err)
	}
	logAnswer("claude:s1", "local", "yes", "", "p")
	if _, err := os.Stat(answersLogPath() + ".1"); err != nil {
		t.Fatalf("no rotated file: %v", err)
	}
	if st, err := os.Stat(answersLogPath()); err != nil || st.Size() > 1024 {
		t.Fatalf("new log not small: %v", err)
	}
}

func TestPromptGuardPersists(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	promptAnswerMu.Lock()
	defer promptAnswerMu.Unlock()
	promptAnswered = map[string]promptAnswerEntry{}
	promptAnsweredLoad = true
	promptAnswered["s\x00k"] = promptAnswerEntry{at: time.Now(), state: "sent"}
	promptAnswered["old\x00k"] = promptAnswerEntry{at: time.Now().Add(-2 * time.Minute), state: "sent"}
	savePromptAnswered()

	promptAnswered = map[string]promptAnswerEntry{}
	promptAnsweredLoad = false
	loadPromptAnswered()
	if e, ok := promptAnswered["s\x00k"]; !ok || e.state != "sent" {
		t.Fatalf("guard not reloaded: %+v", promptAnswered)
	}
	if _, ok := promptAnswered["old\x00k"]; ok {
		t.Fatal("stale entry kept")
	}
	promptAnsweredLoad = false
	promptAnswered = map[string]promptAnswerEntry{}
}

func TestPromptGuardBlocksSecondAnswerAfterRestart(t *testing.T) {
	t.Setenv("AGENT_MONITOR_HOME", t.TempDir())
	promptAnswerMu.Lock()
	promptAnswered = map[string]promptAnswerEntry{"claude:s1\x00k1": {at: time.Now(), state: "sent"}}
	promptAnsweredLoad = true
	savePromptAnswered()
	promptAnswered = map[string]promptAnswerEntry{}
	promptAnsweredLoad = false
	promptAnswerMu.Unlock()
	t.Cleanup(func() {
		promptAnswerMu.Lock()
		promptAnswered = map[string]promptAnswerEntry{}
		promptAnsweredLoad = false
		promptAnswerMu.Unlock()
	})
	if code, err := answerPrompt("claude:s1", "yes", "k1", ""); err == nil || code != 409 {
		t.Fatalf("second answer not blocked: code %d err %v", code, err)
	}
}

func TestWorktreeHashSkipsLargeFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(worktreeHashMax + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if worktreeHash(dir, "small.txt") == "" {
		t.Fatal("small file not hashed")
	}
	if worktreeHash(dir, "big.bin") != "" {
		t.Fatal("large file hashed")
	}
	if err := os.Symlink("small.txt", filepath.Join(dir, "link")); err == nil && worktreeHash(dir, "link") != "" {
		t.Fatal("symlink hashed")
	}
}
