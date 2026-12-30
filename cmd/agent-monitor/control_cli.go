package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"time"
)

func handleReceipts(w http.ResponseWriter, r *http.Request) {
	if orchMgr == nil {
		http.Error(w, "orchestrator unavailable", 503)
		return
	}
	var rows []deliveryReceipt
	err := orchMgr.store.read(func(tx *sql.Tx) error {
		var err error
		rows, err = readReceipts(tx, r.PathValue("id"))
		return err
	})
	if err != nil {
		orchWriteErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"receipts": rows})
}

var controlID = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9:._-]{0,159}$`)

func controlCmd(args []string) error {
	usage := fmt.Errorf("usage: agent-monitor control inbox | tasks | task ID | wait ID | receipts ID | capabilities ID | send THREAD COMMAND_ID GENERATION < prompt")
	if len(args) == 0 {
		return usage
	}
	path := ""
	generation := ""
	var data []byte
	switch {
	case len(args) == 1 && args[0] == "inbox":
		path = "needs-you"
	case len(args) == 1 && args[0] == "tasks":
		path = "board/tasks"
	case len(args) == 2 && controlID.MatchString(args[1]):
		switch args[0] {
		case "task", "wait":
			path = "board/tasks/" + args[1]
		case "capabilities":
			path = "thread/" + args[1] + "/capabilities"
		case "receipts":
			path = "receipts/" + args[1]
		default:
			return usage
		}
	case len(args) == 4 && args[0] == "send" && controlID.MatchString(args[1]) && commandIDPattern.MatchString(args[2]) && commandIDPattern.MatchString(args[3]):
		prompt, err := io.ReadAll(io.LimitReader(os.Stdin, queueMaxText+1))
		if err != nil {
			return err
		}
		if len(prompt) > queueMaxText || len(bytes.TrimSpace(prompt)) == 0 {
			return fmt.Errorf("provide a nonempty prompt of up to 64 KB")
		}
		data, _ = json.Marshal(map[string]string{"text": string(prompt), "commandId": args[2]})
		path = "orch/threads/" + args[1] + "/messages"
		generation = args[3]
	default:
		return usage
	}
	client := http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for {
		method := "GET"
		if data != nil {
			method = "POST"
		}
		req, err := http.NewRequest(method, daemonURL()+"/api/"+path, bytes.NewReader(data))
		if err != nil {
			return err
		}
		if generation != "" {
			req.Header.Set("X-Agent-Generation", generation)
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		err = json.NewDecoder(resp.Body).Decode(&raw)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode/100 != 2 {
			fmt.Println(string(raw))
			return fmt.Errorf("daemon returned %s", resp.Status)
		}
		if args[0] == "wait" {
			var v struct {
				Task BTask `json:"task"`
			}
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			if v.Task.Status == "open" || v.Task.Status == "claimed" {
				time.Sleep(time.Second)
				continue
			}
		}
		fmt.Println(string(raw))
		return nil
	}
}
