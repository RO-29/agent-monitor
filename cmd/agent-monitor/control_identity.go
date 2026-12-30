package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"time"
)

var controlEpoch = orchID("")

func driverInstance(id string, version uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", controlEpoch, id, version)))
	return fmt.Sprintf("%x", sum[:8])
}

func bindPane(c *ThreadCapabilities, p WatchedPane) {
	if p.HostID != "" {
		c.Controller = "host"
		c.Instance = p.HostID
	} else if p.Sendable && p.Target() != "" {
		c.Controller = "pane"
		c.Instance = fmt.Sprintf("%s:%d", p.Target(), p.Pid)
	}
}

func describeControls(c *ThreadCapabilities) {
	c.Machine, _ = os.Hostname()
	c.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if !c.CanSend && !c.CanStop && !c.CanQueue {
		c.Controller = "reader"
	}
	target := c.ThreadID
	if c.Kind != "driven" && c.NativeID != "" {
		target = sid(Tool(c.Agent), c.NativeID)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q", []string{controlEpoch, c.Machine, c.Agent, target, c.NativeID, c.Controller, c.Instance})))
	c.Generation = fmt.Sprintf("%x", sum[:16])
	c.Reasons = map[string]string{}
	if !c.CanSend {
		c.Reasons["send"] = "No active input route for this conversation."
		if c.Degraded != nil {
			c.Reasons["send"] = c.Degraded.Message
		}
	}
	if !c.CanQueue {
		c.Reasons["queue"] = "This connection has no queue."
	}
	if !c.CanStop {
		c.Reasons["stop"] = "No controllable turn is running."
	}
	if !c.CanSteer {
		c.Reasons["steer"] = "This connection cannot steer an active turn."
	}
	if !c.CanResume {
		c.Reasons["resume"] = "This session is active or has no resume route."
	}
	if !c.Controls.Model.Editable {
		c.Reasons["model"] = "This connection does not support model changes."
	}
}

func checkGeneration(w http.ResponseWriter, r *http.Request, id string) bool {
	expected := r.Header.Get("X-Agent-Generation")
	if expected == "" {
		return true
	}
	c, ok := computeThreadCapabilities(id)
	if !ok || c.Generation != expected {
		writeJSONStatus(w, http.StatusConflict, map[string]string{"code": "controller_changed", "error": "Control changed. Refresh the conversation before sending this command."})
		return false
	}
	return true
}
