#!/usr/bin/env bash
# Cursor hook: shell and MCP requests go to agent-monitor for a decision; "stop" asks it for a follow-up message.
set -u
PAYLOAD=$(cat 2>/dev/null) || PAYLOAD='{}'
MONITOR_URL=${AGENT_MONITOR_URL:-http://127.0.0.1:${AGENT_MONITOR_PORT:-7777}}
# Local token header file (mode 0600, written by the daemon); sent only to a loopback daemon.
AM_LOCAL_HDR=/dev/null
case "$MONITOR_URL" in http://127.0.0.1*|http://localhost*) [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ] && AM_LOCAL_HDR="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ;; esac
case "$PAYLOAD" in
*'"hook_event_name":"stop"'*|*'"hook_event_name": "stop"'*)
  resp=$(curl -s --max-time 3550 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
    --data-binary "$PAYLOAD" -w '\n%{http_code}' "$MONITOR_URL/api/approvals/hook/cursor-stop" 2>/dev/null) || resp=''
  status=${resp##*$'\n'}
  body=${resp%$'\n'*}
  if [ "$status" = "200" ] && [ -n "$body" ]; then
    out=$(printf '%s' "$body" | /usr/bin/python3 -c '
import json, sys
d = json.load(sys.stdin)
m = d.get("followup_message")
print(json.dumps({"followup_message": m} if isinstance(m, str) and m else {}, separators=(",", ":")))
' 2>/dev/null) && { printf '%s\n' "$out"; exit 0; }
  fi
  printf '%s\n' '{}'
  exit 0
  ;;
esac
resp=$(curl -s --max-time 170 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
  --data-binary "$PAYLOAD" -w '\n%{http_code}' "$MONITOR_URL/api/approvals/hook/cursor" 2>/dev/null) || resp=''
status=${resp##*$'\n'}
body=${resp%$'\n'*}
if [ "$status" = "200" ] && [ -n "$body" ]; then
  # Print only a well-formed Cursor permission; Cursor blocks the command on invalid JSON.
  out=$(printf '%s' "$body" | /usr/bin/python3 -c '
import json, sys
d = json.load(sys.stdin)
assert d["permission"] in ("allow", "deny", "ask")
print(json.dumps(d, separators=(",", ":")))
' 2>/dev/null) && { printf '%s\n' "$out"; exit 0; }
fi
printf '%s\n' '{"permission":"ask"}'
