package main

import (
	"fmt"
	"net/http"
)

type setupCheck struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Required bool   `json:"required"`
	Detail   string `json:"detail,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

type setupResponse struct {
	Checks   []setupCheck `json:"checks"`
	Sessions int          `json:"sessions"`
	Paired   bool         `json:"paired"`
	Ready    bool         `json:"ready"`
}

// buildSetup reuses the doctor checks and adds the two first-run facts. It reads only counts, never tokens.
func buildSetup(checks []doctorCheck, sessions, devices int) setupResponse {
	out := setupResponse{Sessions: sessions, Paired: devices > 0, Ready: sessions > 0}
	add := func(c doctorCheck) {
		out.Checks = append(out.Checks, setupCheck{Name: c.Name, OK: c.OK, Required: c.Required, Detail: c.Detail, Fix: c.Fix})
		if c.Required && !c.OK {
			out.Ready = false
		}
	}
	for _, c := range checks {
		add(c)
	}
	add(doctorCheck{Name: "first session seen", OK: sessions > 0, Detail: fmt.Sprintf("%d session(s)", sessions), Fix: "start an agent in a terminal or press Start a session"})
	add(doctorCheck{Name: "phone paired", OK: devices > 0, Detail: fmt.Sprintf("%d device(s)", devices), Fix: "open Pair your phone, or run: agent-monitor pair --tailscale"})
	return out
}

func registerSetupRoute(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/setup", func(w http.ResponseWriter, r *http.Request) {
		n := 0
		if store != nil {
			n = len(store.All())
		}
		writeJSON(w, buildSetup(runDoctorChecks(), n, deviceStore.ActiveExcept("")))
	})
}
