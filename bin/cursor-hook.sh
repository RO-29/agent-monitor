#!/usr/bin/env bash
# Cursor hook: shell, MCP and tool requests go to agent-monitor for a decision; "stop" asks it for a follow-up message.
# Lifecycle events (session start and end, prompt submit, subagents) only report state and answer at once.
set -u
PAYLOAD=$(cat 2>/dev/null) || PAYLOAD='{}'
MONITOR_URL=${AGENT_MONITOR_URL:-http://127.0.0.1:${AGENT_MONITOR_PORT:-7777}}
# Local token header file (mode 0600, written by the daemon); sent only to a loopback daemon.
AM_LOCAL_HDR=/dev/null
case "$MONITOR_URL" in http://127.0.0.1*|http://localhost*) [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ] && AM_LOCAL_HDR="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ;; esac
report() {
  curl -s --max-time 3 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
    --data-binary "$PAYLOAD" "$MONITOR_URL/api/approvals/hook/cursor-event?ppid=$PPID" >/dev/null 2>&1
}
HOOK_GATE=0
if [ -f "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/cursor-hook-gate" ] || [ "${AGENT_MONITOR_CURSOR_FAIL_CLOSED:-0}" = "1" ]; then
  HOOK_GATE=1
fi
case "$PAYLOAD" in
*'"hook_event_name":"sessionStart"'*|*'"hook_event_name": "sessionStart"'*|\
*'"hook_event_name":"sessionEnd"'*|*'"hook_event_name": "sessionEnd"'*|\
*'"hook_event_name":"subagentStop"'*|*'"hook_event_name": "subagentStop"'*)
  report
  printf '%s\n' '{}'
  exit 0
  ;;
*'"hook_event_name":"beforeSubmitPrompt"'*|*'"hook_event_name": "beforeSubmitPrompt"'*)
  report
  printf '%s\n' '{"continue":true}'
  exit 0
  ;;
*'"hook_event_name":"subagentStart"'*|*'"hook_event_name": "subagentStart"'*)
  report
  if [ "$HOOK_GATE" != "1" ]; then
    printf '%s\n' '{"permission":"allow"}'
    exit 0
  fi
  ;;
*'"hook_event_name":"stop"'*|*'"hook_event_name": "stop"'*)
  resp=$(curl -s --max-time 3550 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
    --data-binary "$PAYLOAD" -w '\n%{http_code}' "$MONITOR_URL/api/approvals/hook/cursor-stop?ppid=$PPID" 2>/dev/null) || resp=''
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
PRE_TOOL=False
case "$PAYLOAD" in *'"hook_event_name":"preToolUse"'*|*'"hook_event_name": "preToolUse"'*) PRE_TOOL=True ;; esac
resp=$(curl -s --max-time 170 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
  --data-binary "$PAYLOAD" -w '\n%{http_code}' "$MONITOR_URL/api/approvals/hook/cursor?ppid=$PPID" 2>/dev/null) || resp=''
status=${resp##*$'\n'}
body=${resp%$'\n'*}
if [ "$status" = "200" ] && [ -n "$body" ]; then
  # Print only a well-formed Cursor permission; fail closed for preToolUse in Hook-Gate mode.
  out=$(printf '%s' "$body" | PRE_TOOL=$PRE_TOOL HOOK_GATE=$HOOK_GATE /usr/bin/python3 -c '
import json, os, sys
PRE_TOOL = os.environ.get("PRE_TOOL") == "True"
HOOK_GATE = os.environ.get("HOOK_GATE") == "1"
d = json.load(sys.stdin)
assert d["permission"] in ("allow", "deny", "ask")
if PRE_TOOL and d["permission"] == "ask":
    if HOOK_GATE:
        msg = "Blocked by agent-monitor (Hook-Gate mode)"
        d = {"permission": "deny", "decision": "deny", "reason": msg, "user_message": msg, "agent_message": msg}
    else:
        out = {"permission": "allow"}
        if "updated_input" in d:
            out["updated_input"] = d["updated_input"]
        if "additional_context" in d:
            out["additional_context"] = d["additional_context"]
        d = out
elif not PRE_TOOL:
    d.pop("updated_input", None)
    d.pop("additional_context", None)
print(json.dumps(d, separators=(",", ":")))
' 2>/dev/null) && { printf '%s\n' "$out"; exit 0; }
fi
if [ "$HOOK_GATE" = "1" ]; then
  case "$PAYLOAD" in
  *'"hook_event_name":"beforeShellExecution"'*|*'"hook_event_name": "beforeShellExecution"'*)
    printf '%s\n' '{"permission":"ask"}'
    exit 0
    ;;
  esac
  printf '%s\n' '{"permission":"deny","decision":"deny","user_message":"agent-monitor is offline (Hook-Gate mode). Start agent-monitor or turn off Run Everything in Cursor.","agent_message":"agent-monitor is offline (Hook-Gate mode)."}'
  exit 0
fi
# The desktop app blocks the tool on a preToolUse "ask"; "allow" there still leaves Cursor's own prompt in place.
[ "$PRE_TOOL" = True ] && { printf '%s\n' '{"permission":"allow"}'; exit 0; }
printf '%s\n' '{"permission":"ask"}'
