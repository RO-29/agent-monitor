package main

// deliverWatchedPrompt routes a prompt to a Pi extension or OpenCode HTTP server before tmux keys.
func deliverWatchedPrompt(id, text string, enter bool) (via string, delivered bool) {
	if !enter {
		return "", false
	}
	tool, _ := splitAgentID(id)
	if tool == "" {
		tool = resolveWatched(id).Tool
	}
	if tool == ToolPi && piExt.Enqueue(id, text) {
		return "pi-ext", true
	}
	if tool == ToolOpencode && opencodeHTTP.Send(id, text) == nil {
		return "opencode-http", true
	}
	return "", false
}
