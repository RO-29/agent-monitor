#!/usr/bin/env bash
# Cursor hook: shell, MCP and tool requests go to agent-monitor for a decision; "stop" asks it for a follow-up message.
# Lifecycle events (session start and end, prompt submit, subagents) only report state and answer at once.
set -u
PAYLOAD=$(cat 2>/dev/null) || PAYLOAD='{}'
MONITOR_URL=${AGENT_MONITOR_URL:-http://127.0.0.1:${AGENT_MONITOR_PORT:-7777}}
# Local token header file (mode 0600, written by the daemon); sent only to a strict loopback URL.
AM_LOCAL_HDR=/dev/null
is_loopback_url() {
  local url="$1" rest authority port
  case "$url" in
    http://*) rest=${url#http://} ;;
    *) return 1 ;;
  esac
  authority=${rest%%[/?#]*}
  case "$authority" in
    *@*) return 1 ;;
    127.0.0.1|localhost|'[::1]') return 0 ;;
    127.0.0.1:*|localhost:*)
      port=${authority#*:}
      case "$port" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac
      ;;
    '[::1]':*)
      port=${authority#\[::1\]:}
      case "$port" in ''|*[!0-9]*) return 1 ;; *) return 0 ;; esac
      ;;
    *) return 1 ;;
  esac
}
if is_loopback_url "$MONITOR_URL" && [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ]; then
  AM_LOCAL_HDR="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr"
fi
report() {
  curl -q --noproxy '*' -s -g --max-time 2 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
    --data-binary "$PAYLOAD" "$MONITOR_URL/api/approvals/hook/cursor-event?ppid=$PPID" >/dev/null 2>&1
}
HOOK_GATE=0
if [ -f "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/cursor-hook-gate" ] || [ "${AGENT_MONITOR_CURSOR_FAIL_CLOSED:-0}" = "1" ]; then
  HOOK_GATE=1
fi
# Parse top-level JSON (e.g. {"hook_event_name":"sessionEnd"}) so nested command strings cannot spoof events.
EVENT_NAME=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c '
import json, sys
d = json.loads(sys.stdin.read())
if not isinstance(d, dict):
    sys.exit(1)
ev = d.get("hook_event_name", "")
if not isinstance(ev, str) or "\n" in ev or "\r" in ev:
    sys.exit(1)
sys.stdout.write(ev)
' 2>/dev/null) || {
  if [ "$HOOK_GATE" = "1" ]; then
    printf '%s\n' '{"permission":"deny","decision":"deny","user_message":"agent-monitor: invalid hook payload","agent_message":"agent-monitor: invalid hook payload"}'
  else
    printf '%s\n' '{}'
  fi
  exit 0
}
case "$EVENT_NAME" in
sessionStart|sessionEnd|postToolUse|postToolUseFailure|afterFileEdit|afterAgentResponse|afterShellExecution|afterMCPExecution|afterAgentThought|workspaceOpen|preCompact)
  report
  printf '%s\n' '{}'
  exit 0
  ;;
subagentStop)
  resp=$(curl -q --noproxy '*' -s -g --max-time 3 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
    --data-binary "$PAYLOAD" -w '\n%{http_code}' "$MONITOR_URL/api/approvals/hook/cursor-event?ppid=$PPID" 2>/dev/null) || resp=''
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
beforeSubmitPrompt)
  report
  printf '%s\n' '{"continue":true}'
  exit 0
  ;;
subagentStart)
  report
  if [ "$HOOK_GATE" != "1" ]; then
    printf '%s\n' '{"permission":"allow"}'
    exit 0
  fi
  ;;
stop)
  resp=$(curl -q --noproxy '*' -s -g --max-time 3550 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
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
if [ "$EVENT_NAME" = "preToolUse" ] || [ "$EVENT_NAME" = "beforeReadFile" ]; then
  PRE_TOOL=True
fi
resp=$(curl -q --noproxy '*' -s -g --max-time 170 -X POST -H 'Content-Type: application/json' -H @"$AM_LOCAL_HDR" \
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
  if [ "$EVENT_NAME" = "beforeShellExecution" ]; then
    printf '%s\n' '{"permission":"ask"}'
    exit 0
  fi
  printf '%s\n' '{"permission":"deny","decision":"deny","user_message":"agent-monitor is offline (Hook-Gate mode). Start agent-monitor or turn off Run Everything in Cursor.","agent_message":"agent-monitor is offline (Hook-Gate mode)."}'
  exit 0
fi
# The desktop app blocks the tool on a preToolUse "ask"; "allow" there still leaves Cursor's own prompt in place.
[ "$PRE_TOOL" = True ] && { printf '%s\n' '{"permission":"allow"}'; exit 0; }
printf '%s\n' '{"permission":"ask"}'
