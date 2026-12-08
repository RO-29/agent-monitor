# Contributing

This file holds the build and check details that the README leaves out.

## Build

| Part | Command | Notes |
|---|---|---|
| Daemon | `go build -o agent-monitor ./cmd/agent-monitor` | `web/dist` is committed, so Go alone is enough. |
| Native helper | `rust/am-helper/build.sh "$PWD"` | Builds `am-helper` and copies it next to the binary. Pass an absolute path: the script changes into its own folder first. |
| Web app and daemon | `bin/build.sh` | Run it after you change anything under `web/`. It runs the CSS collision check, the markdown check, `npm run build` and `go build`. |
| Mac app | `./desk/build.sh` | Builds `agent-monitor.app` with `swiftc` and copies it to `/Applications` (when a copy is there) or `~/Applications`. `AM_APP_COPY=0` skips the copy. |

The Go binary has no copy of `mcp-perm-server`, `run` or `__pty-leader`. It exits with an error when
`am-helper` is missing. See `rust/am-helper/PROTOCOL.md`.

## Tests

```bash
go test ./...                       # Go tests
rust/am-helper/build.sh --test      # cargo tests, then Go parity tests that fail when am-helper is missing
```

The `e2e/` folder holds end-to-end tests.

## CSS collision check

`bin/css-collisions.py` reads every stylesheet under `web/src`. It fails when a change defines a
selector one more time (inside `@media` too), or styles a global class (`.x` or `.v3 .x`) under other
ancestors. Both broke the layout before. If the override is intended, run
`bin/css-collisions.py --update` and commit `web/css-baseline.txt`. The check counts rules only: a
change that removes one rule and adds another for the same selector passes.

## Screenshots

`bin/screenshots.sh` takes 16 screenshots of the web app on the build Mac after `bin/remote-build.sh`:
four screens, desktop and phone, dark and light. It uses the sample data of `?mock=1` and points the dev
server at a port with no daemon, so no real session can show.

## Rules for changes

- Never read login data that another app stores: browser or Electron cookies, tokens, `cursorAuth/*` keys in
  Cursor's `state.vscdb`, keychain items. SentinelOne reports this as credential theft
  (`chrome_unusual_artifacts_access`) and kills the daemon with every tmux session. Show only what the agent
  CLI or its own logs give.
- Do not use `pkill -f agent-monitor`. It also kills the MCP children that agents started.
- A binary that you copy over a running one must replace it with `rm` first. `cp` keeps the inode, and
  macOS can kill the new binary.
- `bin/privacy-scan.sh` counts private names in the staged diff. Run it before every commit. Keep emails, hostnames,
  IP addresses and tokens out of code, docs and tests.
- Write docs in plain English: short sentences, no em dashes. Use these words: Needs you (the inbox),
  Alerts (push settings), Approvals window (the Mac window), Insights (Errors, Spans, Tracing),
  session (any agent run) and task (a board item).

## Where things live

See "Repository layout" in the README. Design reasons are in `docs/DESIGN.md`, and the API and protocol
reference is in `docs/V3-SPEC.md`.
