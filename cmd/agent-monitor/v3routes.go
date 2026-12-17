package main

import "net/http"

// registerV3Routes wires the v3 API. Each part owns its own file.
func registerV3Routes(mux *http.ServeMux) {
	registerApprovalRoutes(mux)    // approvals.go
	registerOrchRoutes(mux)        // orch_api.go: driven Codex threads; needs the approval store
	registerBudgetRoutes(mux)      // budgets.go: cost budgets and their alert loop; needs orchMgr
	registerOTARoutes(mux)         // ios_ota.go: iPhone install files for ios/ota.sh
	registerIOSRenewRoutes(mux)    // ios_renew.go: the iPhone asks for a build before its profile ends
	registerLocalPprof(mux)        // pprof_local.go: profiler for this Mac only
	registerNeedsYouRoutes(mux)    // needs_you.go: the one list of requests every surface draws
	registerPromptRoutes(mux)      // prompt_history.go: prompts you typed, from the agents' history files
	registerPushRoutes(mux)        // push_bark.go: lock-screen alerts through the Bark app
	registerNotifyRoutes(mux)      // notify.go: notification centre, SSE, Web Push; needs orchMgr
	registerSearchRoutes(mux)      // search.go
	registerOpsRoutes(mux)         // ops.go: child links, cross-agent traces, monitors, intel
	registerUserMonitorRoutes(mux) // monitors_user.go: user-defined monitors
	registerSetupRoute(mux)        // setup.go: first-run checklist
	registerDeviceRoutes(mux)      // devices.go: per-device tokens
	registerSecretRoutes(mux)      // secrets.go: request_secret cards
	registerLoginRoutes(mux)       // logins.go: sign-in, password and run cards
	registerMCPRoutes(mux)         // mcp_servers.go: MCP servers per agent CLI and their sign-in
	registerBgOutputRoute(mux)     // bg_output.go: live output of a background task
	registerBoardRoutes(mux)       // board.go: task board that agents claim and complete
	registerBoardGitHubRoutes(mux) // board_github.go: GitHub issue import and issue comment
	registerProjectIconRoute(mux)  // project_icon.go: a project's own favicon for the sidebar
	mux.HandleFunc("GET /api/debug/requests", handleReqStats)
	registerViewingRoute(mux)
	registerTermRoutes(mux)    // term.go: browser terminals on a pty
	registerHostRoutes(mux)    // host_registry.go: session hosts and terminal sessions
	registerUsageRoutes(mux)   // usage_limits.go: plan usage windows and local token totals
	registerCommandRoutes(mux) // session_cmds.go: ! command history across sessions
	registerWiringRoutes(mux)  // wire_run.go: agent wiring status, first-run confirmation, agent registry
	claudeProfileRoutes(mux)   // claude_profiles.go: the Claude config dirs (logins) on this machine
	registerVoiceRoutes(mux)   // voice.go: dictation cleanup through ~/voice-dictation/clean.sh
	registerCapabilityRoutes(mux)
	registerWave5Routes(mux) // wave5_api.go: Claude UDS/Cowork, Codex hooks/bridge, Cursor daemon, P1 controls
	registerResumeAllRoutes(mux)
}
