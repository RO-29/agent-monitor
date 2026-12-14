#!/usr/bin/env bash
# am-helper beside the agent-monitor binary runs this hook natively; AGENT_MONITOR_RUST_HELPERS=0 keeps the shell code below.
if [ "${AGENT_MONITOR_RUST_HELPERS:-}" != 0 ]; then
  case ${AGENT_MONITOR_URL:-http://} in
    http://*)
      am_helper=${BASH_SOURCE[0]%/*}/../am-helper
      # The .hooks marker is written by rust/am-helper/build.sh, so an older am-helper without hook mode is never used.
      if [ -f "$am_helper" ] && [ -x "$am_helper" ] && [ -f "$am_helper.hooks" ]; then
        shopt -s execfail
        exec "$am_helper" hook codex
      fi
      ;;
  esac
fi
set -u

PAYLOAD=$(cat 2>/dev/null) || PAYLOAD='{}'
MONITOR_URL=${AGENT_MONITOR_URL:-http://127.0.0.1:${AGENT_MONITOR_PORT:-7777}}
# Local token header file (mode 0600, written by the daemon); sent only to a loopback daemon.
AM_LOCAL_HDR=/dev/null
case "$MONITOR_URL" in http://127.0.0.1*|http://localhost*) [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ] && AM_LOCAL_HDR="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ;; esac

event=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c 'import json,sys; print(json.load(sys.stdin).get("hook_event_name", ""))' 2>/dev/null) || event=''
session_id=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c 'import json,sys; print(json.load(sys.stdin).get("session_id", ""))' 2>/dev/null) || session_id=''

resolve_pane() {
  local pane match='' pane_script
  pane_script=$HOME/bin/tmux-pane-id.sh
  [ -f "$pane_script" ] || pane_script=${BASH_SOURCE[0]%/*}/tmux-pane-id.sh
  pane=$(CODEX_THREAD_ID="$session_id" /bin/sh "$pane_script" "$PPID") || pane=''
  if [ -n "$pane" ]; then
    printf '%s\n' "$pane"
    return 0
  fi
  while IFS= read -r pane; do
    [ -n "$pane" ] || continue
    if tmux capture-pane -p -S -100 -t "$pane" 2>/dev/null | grep -Fq -- "$session_id"; then
      [ -z "$match" ] || return 1
      match=$pane
    fi
  done < <(tmux list-panes -a -F '#{pane_id}' 2>/dev/null)
  [ -n "$match" ] || return 1
  printf '%s\n' "$match"
}

# Under `agent-monitor run`, name the session host so the daemon links this session to it.
events_url="$MONITOR_URL/events/codex"
case "${AM_HOST_ID:-}" in
  ''|*[!A-Za-z0-9_-]*) ;;
  *) events_url="${events_url}?host=${AM_HOST_ID}&ppid=${PPID}" ;;
esac

# Forward raw event without flipping PermissionRequest to Notification before the approval hook decides.
curl -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
  -H 'Content-Type: application/json' \
  --data-binary "$PAYLOAD" \
  "$events_url" >/dev/null 2>&1 || true

case "$event" in
  SessionStart|UserPromptSubmit|Stop|PermissionRequest|PreToolUse)
    pane_id=$(resolve_pane) || pane_id=''
    if [ -n "$pane_id" ] && [ -n "$session_id" ]; then
      body=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c '
import json
import os
import sys

p = json.load(sys.stdin)
print(json.dumps({
    "tool": "codex",
    "sessionId": p.get("session_id", ""),
    "paneId": sys.argv[1],
    "tmuxSocket": os.environ.get("TMUX", ""),
    "cwd": p.get("cwd", ""),
    "source": "hook",
}, separators=(",", ":")))
' "$pane_id" 2>/dev/null) || body='{}'
      curl -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
        -H 'Content-Type: application/json' \
        --data-binary "$body" \
        "$MONITOR_URL/api/pane/register" >/dev/null 2>&1 || true
    fi
    ;;
  SessionEnd)
    if [ -n "$session_id" ]; then
      curl -fsS --connect-timeout 0.2 --max-time 0.5 -X DELETE -H @"$AM_LOCAL_HDR" \
        "$MONITOR_URL/api/pane/registration/codex:${session_id}" \
        >/dev/null 2>&1 || true
    fi
    ;;
esac

# Ask the daemon for a decision; print it only on HTTP 200 so any failure falls back to the terminal prompt.
if [ "$event" = "PermissionRequest" ] || [ "$event" = "PreToolUse" ]; then
  settings_file="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/approval-settings.json"
  hold=$(/usr/bin/python3 -c 'import json,sys; print(int(json.load(open(sys.argv[1])).get("holdSeconds") or 120))' "$settings_file" 2>/dev/null) || hold=120
  case "$hold" in ''|*[!0-9]*) hold=120 ;; esac
  resp=$(curl -sS --connect-timeout 0.5 --max-time $((hold + 5)) -H @"$AM_LOCAL_HDR" \
    -H 'Content-Type: application/json' \
    --data-binary "$PAYLOAD" \
    -w '\n%{http_code}' \
    "$MONITOR_URL/api/approvals/hook/codex" 2>/dev/null) || resp=''
  status=${resp##*$'\n'}
  body=${resp%$'\n'*}
  decision_out=''
  if [ "$status" = "200" ] && [ -n "$body" ]; then
    # Accept well-formed PermissionRequest (with interrupt/updatedInput/etc.) and PreToolUse decisions.
    decision_out=$(printf '%s' "$body" | /usr/bin/python3 -c '
import json, sys
d = json.load(sys.stdin)
assert isinstance(d, dict)
h = d.get("hookSpecificOutput")
if isinstance(h, dict):
    ev = h.get("hookEventName")
    if ev == "PermissionRequest":
        dec = h.get("decision")
        assert isinstance(dec, dict) and dec.get("behavior") in ("allow", "deny")
    elif ev == "PreToolUse":
        pd = h.get("permissionDecision")
        dec = h.get("decision")
        assert pd in ("allow", "deny", "ask") or (isinstance(dec, dict) and dec.get("behavior") in ("allow", "deny"))
    else:
        raise AssertionError("unsupported hookEventName")
elif d.get("decision") == "block" or d.get("continue") is False:
    pass
else:
    raise AssertionError("unsupported decision")
print(json.dumps(d, separators=(",", ":")))
' 2>/dev/null) || decision_out=''
  fi
  if [ -n "$decision_out" ]; then
    printf '%s\n' "$decision_out"
  elif [ "$event" = "PermissionRequest" ]; then
    # Emit Notification/permission_prompt only after the approval hook falls back to the terminal.
    notif_payload=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c '
import json
import sys

p = json.load(sys.stdin)
tool_input = p.get("tool_input")
detail = ""
if isinstance(tool_input, dict):
    detail = tool_input.get("command") or tool_input.get("description") or ""
if not detail and tool_input not in (None, {}, []):
    detail = json.dumps(tool_input, separators=(",", ":"))
detail = " ".join(str(detail).split())
if len(detail) > 200:
    detail = detail[:197] + "..."
tool_name = str(p.get("tool_name") or "tool")
message = "Permission required"
if detail:
    message += ": " + detail
else:
    message += " for " + tool_name
print(json.dumps({
    "session_id": p.get("session_id", ""),
    "transcript_path": p.get("transcript_path"),
    "cwd": p.get("cwd", ""),
    "hook_event_name": "Notification",
    "notification_type": "permission_prompt",
    "message": message,
    "tool_name": tool_name,
}, separators=(",", ":")))
' 2>/dev/null) || notif_payload=''
    if [ -n "$notif_payload" ]; then
      curl -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
        -H 'Content-Type: application/json' \
        --data-binary "$notif_payload" \
        "$events_url" >/dev/null 2>&1 || true
    fi
  fi
fi

exit 0
