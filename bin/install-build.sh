#!/usr/bin/env bash
# Installs a build copied by bin/remote-build.sh into the live checkout, then restarts the daemon.
# Usage: bin/install-build.sh <commit> [--app]   (--app also replaces ~/Applications/agent-monitor.app)
set -euo pipefail
SHA="${1:?usage: bin/install-build.sh <commit> [--app]}"
SRC="$HOME/agent-monitor-builds/$SHA"
LIVE="${AM_REPO:-$HOME/agent-monitor}"
[[ -x "$SRC/agent-monitor" && "$(cat "$SRC/COMMIT")" == "$SHA" ]] || { echo "no build for $SHA in $SRC" >&2; exit 1; }
# The scripts and hooks come from git; the binaries come from the build Mac.
git -C "$LIVE" fetch -q origin
git -C "$LIVE" merge -q --ff-only "$SHA"
# rm first: a copy over the old file keeps its inode, and macOS then kills the new binary (code signature).
rm -f "$LIVE/agent-monitor"
cp "$SRC/agent-monitor" "$LIVE/agent-monitor"
cp "$SRC/am-helper" "$LIVE/.am-helper.new"
mv -f "$LIVE/.am-helper.new" "$LIVE/am-helper"
touch "$LIVE/am-helper.hooks"
INSTALL_APP=0
if [[ "${2:-}" == --app ]]; then
  INSTALL_APP=1
  osascript -e 'tell application id "dev.agentmonitor.desk" to quit' >/dev/null 2>&1 || true
  for _ in $(seq 1 20); do pgrep -x AgentMonitor >/dev/null 2>&1 || break; sleep 0.2; done
  pkill -x AgentMonitor >/dev/null 2>&1 || true
  for _ in $(seq 1 10); do pgrep -x AgentMonitor >/dev/null 2>&1 || break; sleep 0.1; done
  mkdir -p "$HOME/Applications"
  app="$HOME/Applications/agent-monitor.app"
  stage=$(mktemp -d "$HOME/Applications/.am-install.XXXXXX")
  ditto "$SRC/agent-monitor.app" "$stage/new.app"
  codesign --verify --deep "$stage/new.app"
  if [[ -e "$app" ]]; then mv "$app" "$stage/old.app"; fi
  if ! mv "$stage/new.app" "$app"; then
    if [[ -e "$stage/old.app" ]]; then mv "$stage/old.app" "$app"; fi
    exit 1
  fi
  rm -rf "$stage"
fi
# The restart ends every running driven turn; the new daemon sends each one a continue message.
curl -fsS --max-time 3 http://127.0.0.1:7777/api/orch/threads 2>/dev/null | python3 -c '
import json, sys
ts = [t for t in json.load(sys.stdin).get("threads", []) if t.get("status") in ("running", "starting")]
for t in ts: print("restart ends the running turn of: " + (t.get("title") or t["id"])[:70])
if ts: print("they continue by themselves after the restart (AGENT_MONITOR_NO_RESUME=1 turns this off)")
' || true
launchctl kickstart -k "gui/$(id -u)/com.rohit.agent-monitor"
# The daemon loads every session before it listens: wait for it (up to 60 s) before the smoke test.
for _ in $(seq 1 60); do curl -fsS -o /dev/null --max-time 2 http://127.0.0.1:7777/api/health 2>/dev/null && break; sleep 1; done
if [[ "$INSTALL_APP" == 1 ]]; then
  open "$HOME/Applications/agent-monitor.app"
fi
python3 "$LIVE/e2e/smoke.py" --no-agent
