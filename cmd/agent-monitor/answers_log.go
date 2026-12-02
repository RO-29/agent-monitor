package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const answersLogMax = 5 << 20

var answersLogMu sync.Mutex

type answerLogLine struct {
	At         int64  `json:"at"`
	Session    string `json:"session"`
	Device     string `json:"device"`
	Kind       string `json:"kind"`
	Option     string `json:"option,omitempty"`
	PromptHash string `json:"promptHash,omitempty"`
}

func answersLogPath() string { return filepath.Join(stateDir(), "answers.jsonl") }

// requestDeviceName names the paired device behind a request, or "local".
func requestDeviceName(r *http.Request) string {
	if d := requestDevice(r); d != nil && d.Name != "" {
		return d.Name
	}
	return "local"
}

func answerKindOf(option string) string {
	switch option {
	case "":
		return "dismiss"
	case "yes", "no":
		return option
	}
	return "option"
}

func promptTextHash(text string) string {
	if text == "" {
		return ""
	}
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])[:16]
}

// logAnswer appends one line to answers.jsonl; it never writes the prompt text, only its hash.
func logAnswer(session, device, kind, option, promptText string) {
	if kind == "yes" || kind == "no" {
		option = ""
	}
	line := answerLogLine{At: time.Now().UnixMilli(), Session: session, Device: device, Kind: kind, Option: option, PromptHash: promptTextHash(promptText)}
	b, err := json.Marshal(line)
	if err != nil {
		return
	}
	answersLogMu.Lock()
	defer answersLogMu.Unlock()
	_ = os.MkdirAll(stateDir(), 0o700)
	p := answersLogPath()
	if st, err := os.Stat(p); err == nil && st.Size() >= answersLogMax {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}
