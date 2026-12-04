# agent-monitor bridge (Cursor extension)

Lets the agent-monitor daemon drive Cursor: accept, reject, open a composer,
write the clipboard, and start a new chat. No dependencies, no build step.

The extension long-polls the local daemon (loopback only) and runs each op.
It reads the auth header from `~/.agent-monitor/local-token.hdr`.

Install: run `bin/install-cursor-ext.sh`, then run "Developer: Reload Window".
Check: run "agent-monitor: Bridge status". Logs: Output panel, "agent-monitor".
