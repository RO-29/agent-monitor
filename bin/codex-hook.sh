#!/usr/bin/env bash
# Codex 0.178.0 hook shim: supports Wave 5 /api/codex-hook (with $1 event or AM_PORT) and legacy CLI hook parity.
set -u

# Send local-token.hdr only to a strict loopback HTTP URL.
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

run_v2_hook() {
  local arg_event="$1"
  local payload monitor_url local_hdr event_name max_time hold settings_file resp status body out

  payload=$(cat 2>/dev/null) || payload='{}'
  [ -n "$payload" ] || payload='{}'

  if [ -n "${AM_CODEX_HOOK_URL:-}" ]; then
    monitor_url="$AM_CODEX_HOOK_URL"
  elif [ -n "${AGENT_MONITOR_URL:-}" ]; then
    monitor_url="$AGENT_MONITOR_URL"
  else
    monitor_url="http://127.0.0.1:${AM_PORT:-${AGENT_MONITOR_PORT:-7777}}"
  fi
  monitor_url="${monitor_url%/}"

  local_hdr=/dev/null
  if is_loopback_url "$monitor_url" && [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ]; then
    local_hdr="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr"
  fi

  event_name="$arg_event"
  if [ -z "$event_name" ]; then
    # Read top-level hook_event_name only so nested command strings cannot spoof events.
    event_name=$(printf '%s' "$payload" | /usr/bin/python3 -c '
import json, sys
d = json.loads(sys.stdin.read())
if not isinstance(d, dict):
    sys.exit(1)
ev = d.get("hook_event_name", "")
if not isinstance(ev, str) or "\n" in ev or "\r" in ev:
    sys.exit(1)
sys.stdout.write(ev)
' 2>/dev/null) || event_name=''
  fi

  case "$event_name" in
    *[!A-Za-z0-9_-]*) event_name='' ;;
  esac

  case "$event_name" in
    PermissionRequest)
      settings_file="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/approval-settings.json"
      hold=$(/usr/bin/python3 -c 'import json,sys; print(int(json.load(open(sys.argv[1])).get("holdSeconds") or 120))' "$settings_file" 2>/dev/null) || hold=120
      case "$hold" in ''|*[!0-9]*) hold=120 ;; esac
      max_time=$((hold + 10))
      ;;
    Stop|SubagentStop)
      max_time=5
      ;;
    *)
      max_time=2
      ;;
  esac
  if [ -n "${AM_CODEX_HOOK_TIMEOUT:-}" ]; then
    case "$AM_CODEX_HOOK_TIMEOUT" in
      ''|*[!0-9]*) ;;
      *) max_time="$AM_CODEX_HOOK_TIMEOUT" ;;
    esac
  fi

  resp=$(curl -q --noproxy '*' -s -g --connect-timeout 1 --max-time "$max_time" \
    -X POST -H 'Content-Type: application/json' -H @"$local_hdr" \
    --data-binary "$payload" -w '\n%{http_code}' \
    "$monitor_url/api/codex-hook?event=$event_name&ppid=$PPID" 2>/dev/null) || resp=''
  status=${resp##*$'\n'}
  body=${resp%$'\n'*}

  if [ "$status" = "200" ] && [ -n "$body" ]; then
    out=$(printf '%s' "$body" | EVENT_NAME="$event_name" /usr/bin/python3 -c '
import json, os, sys

ev = os.environ.get("EVENT_NAME", "")
d = json.loads(sys.stdin.read())
if not isinstance(d, dict):
    raise SystemExit(1)

if ev == "PermissionRequest":
    # Strip or reject fields that cause fail-closed rejection in codex 0.178.0.
    for bad in ("continue", "suppressOutput", "stopReason"):
        if bad in d:
            raise SystemExit(1)
    h = d.get("hookSpecificOutput")
    if h is None:
        print("{}")
        raise SystemExit(0)
    if not isinstance(h, dict) or h.get("hookEventName") != "PermissionRequest":
        raise SystemExit(1)
    dec = h.get("decision")
    if dec is None:
        print("{}")
        raise SystemExit(0)
    if not isinstance(dec, dict) or dec.get("behavior") not in ("allow", "deny"):
        raise SystemExit(1)
    for bad in ("interrupt", "updatedInput", "updatedPermissions"):
        if bad in dec:
            raise SystemExit(1)
    clean_dec = {"behavior": dec["behavior"]}
    msg = dec.get("message")
    if isinstance(msg, str) and msg:
        clean_dec["message"] = msg
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PermissionRequest", "decision": clean_dec}}, separators=(",", ":")))
elif ev in ("Stop", "SubagentStop"):
    if d.get("decision") == "block":
        reason = d.get("reason")
        if not isinstance(reason, str) or not reason.strip():
            print("{}")
        else:
            out = {"decision": "block", "reason": reason}
            sm = d.get("systemMessage")
            if isinstance(sm, str) and sm:
                out["systemMessage"] = sm
            print(json.dumps(out, separators=(",", ":")))
    else:
        print("{}")
else:
    print(json.dumps(d, separators=(",", ":")))
' 2>/dev/null) && { printf '%s\n' "$out"; exit 0; }
  fi

  # Fail-safe fallback so Desktop never stalls if agent-monitor is offline.
  printf '%s\n' '{}'
  exit 0
}

if [ $# -gt 0 ] || [ -n "${AM_PORT:-}" ] || [ "${AM_CODEX_HOOK_MODE:-}" = "v2" ] || [ -n "${AM_CODEX_HOOK_URL:-}" ]; then
  run_v2_hook "${1:-}"
fi

# am-helper beside the agent-monitor binary runs the legacy CLI hook natively unless disabled.
if [ "${AGENT_MONITOR_RUST_HELPERS:-}" != 0 ]; then
  case ${AGENT_MONITOR_URL:-http://} in
    http://*)
      am_helper=${BASH_SOURCE[0]%/*}/../am-helper
      if [ -f "$am_helper" ] && [ -x "$am_helper" ] && [ -f "$am_helper.hooks" ]; then
        shopt -s execfail
        exec "$am_helper" hook codex
      fi
      ;;
  esac
fi

PAYLOAD=$(cat 2>/dev/null) || PAYLOAD='{}'
MONITOR_URL=${AGENT_MONITOR_URL:-http://127.0.0.1:${AGENT_MONITOR_PORT:-7777}}
MONITOR_URL="${MONITOR_URL%/}"
AM_LOCAL_HDR=/dev/null
if is_loopback_url "$MONITOR_URL" && [ -r "${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr" ]; then
  AM_LOCAL_HDR="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/local-token.hdr"
fi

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

events_url="$MONITOR_URL/events/codex"
case "${AM_HOST_ID:-}" in
  ''|*[!A-Za-z0-9_-]*) ;;
  *) events_url="${events_url}?host=${AM_HOST_ID}&ppid=${PPID}" ;;
esac

curl -q --noproxy '*' -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
  -H 'Content-Type: application/json' \
  --data-binary "$PAYLOAD" \
  "$events_url" >/dev/null 2>&1 || true

case "$event" in
  SessionStart|UserPromptSubmit|Stop|PermissionRequest|PreToolUse)
    pane_id=$(resolve_pane) || pane_id=''
    if [ -n "$pane_id" ] && [ -n "$session_id" ]; then
      body=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c '
import json, os, sys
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
      curl -q --noproxy '*' -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
        -H 'Content-Type: application/json' \
        --data-binary "$body" \
        "$MONITOR_URL/api/pane/register" >/dev/null 2>&1 || true
    fi
    ;;
  SessionEnd)
    case "$session_id" in
      ''|*[!A-Za-z0-9_.:-]*) ;;
      *)
        curl -q --noproxy '*' -fsS --connect-timeout 0.2 --max-time 0.5 -X DELETE -H @"$AM_LOCAL_HDR" \
          "$MONITOR_URL/api/pane/registration/codex:${session_id}" \
          >/dev/null 2>&1 || true
        ;;
    esac
    ;;
esac

if [ "$event" = "PermissionRequest" ] || [ "$event" = "PreToolUse" ]; then
  settings_file="${AGENT_MONITOR_HOME:-$HOME/.agent-monitor}/approval-settings.json"
  hold=$(/usr/bin/python3 -c 'import json,sys; print(int(json.load(open(sys.argv[1])).get("holdSeconds") or 120))' "$settings_file" 2>/dev/null) || hold=120
  case "$hold" in ''|*[!0-9]*) hold=120 ;; esac
  resp=$(curl -q --noproxy '*' -sS --connect-timeout 0.5 --max-time $((hold + 5)) -H @"$AM_LOCAL_HDR" \
    -H 'Content-Type: application/json' \
    --data-binary "$PAYLOAD" \
    -w '\n%{http_code}' \
    "$MONITOR_URL/api/approvals/hook/codex" 2>/dev/null) || resp=''
  status=${resp##*$'\n'}
  body=${resp%$'\n'*}
  decision_out=''
  if [ "$status" = "200" ] && [ -n "$body" ]; then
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
        # Omit fields that fail closed in codex 0.178.0 while preserving canonical key order.
        clean = {"behavior": dec["behavior"]}
        if isinstance(dec.get("message"), str) and dec["message"]:
            clean["message"] = dec["message"]
        d = {"hookSpecificOutput": {"decision": clean, "hookEventName": "PermissionRequest"}}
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
    notif_payload=$(printf '%s' "$PAYLOAD" | /usr/bin/python3 -c '
import json, sys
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
      curl -q --noproxy '*' -fsS --connect-timeout 0.2 --max-time 0.5 -H @"$AM_LOCAL_HDR" \
        -H 'Content-Type: application/json' \
        --data-binary "$notif_payload" \
        "$events_url" >/dev/null 2>&1 || true
    fi
  fi
fi

exit 0
