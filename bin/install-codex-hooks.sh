#!/usr/bin/env bash
# Idempotently installs agent-monitor Codex 0.178.0 hooks into hooks.json without clobbering existing hooks.
set -euo pipefail

SCRIPT_DIR=$(CDPATH= cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
HOOK_SCRIPT="${SCRIPT_DIR}/codex-hook.sh"
HOOKS_FILE="${CODEX_HOME:-$HOME/.codex}/hooks.json"
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: install-codex-hooks.sh [--hooks-file <path>] [--hook-script <path>] [--dry-run]

Safely backs up and merges agent-monitor codex-hook.sh entries for Codex 0.178.0
without modifying or reordering existing user hooks.
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --hooks-file)
      [ $# -ge 2 ] || { echo "error: --hooks-file requires a path" >&2; exit 2; }
      HOOKS_FILE="$2"
      shift 2
      ;;
    --hooks-file=*)
      HOOKS_FILE="${1#*=}"
      shift
      ;;
    --hook-script)
      [ $# -ge 2 ] || { echo "error: --hook-script requires a path" >&2; exit 2; }
      HOOK_SCRIPT="$2"
      shift 2
      ;;
    --hook-script=*)
      HOOK_SCRIPT="${1#*=}"
      shift
      ;;
    --dry-run)
      DRY_RUN=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

/usr/bin/python3 - "$HOOKS_FILE" "$HOOK_SCRIPT" "$DRY_RUN" <<'PY'
import datetime
import json
import os
import shlex
import shutil
import sys
import tempfile

hooks_file = os.path.expanduser(sys.argv[1])
hook_script = os.path.abspath(os.path.expanduser(sys.argv[2]))
dry_run = sys.argv[3] == "1"

EVENTS = [
    ("PermissionRequest", 150),
    ("Stop", 15),
    ("SubagentStop", 15),
    ("SessionStart", 10),
    ("SessionEnd", 10),
    ("UserPromptSubmit", 10),
    ("Interrupt", 10),
    ("PreToolUse", 10),
    ("PostToolUse", 10),
]

def cmd_has_codex_hook(cmd):
    if not isinstance(cmd, str) or not cmd.strip():
        return False
    for tok in cmd.strip().split():
        clean = tok.strip("\"'")
        if clean == "codex-hook.sh" or clean.endswith("/codex-hook.sh"):
            return True
    return False

def buckets_have_codex_hook(buckets):
    if not isinstance(buckets, list):
        return False
    for bucket in buckets:
        if not isinstance(bucket, dict):
            continue
        if cmd_has_codex_hook(bucket.get("command")):
            return True
        inner = bucket.get("hooks")
        if isinstance(inner, list):
            for h in inner:
                if isinstance(h, dict) and cmd_has_codex_hook(h.get("command")):
                    return True
    return False

exists = os.path.exists(hooks_file)
if exists:
    with open(hooks_file, "r", encoding="utf-8") as f:
        raw = f.read()
    if raw.strip():
        try:
            doc = json.loads(raw)
        except json.JSONDecodeError as e:
            print(f"error: {hooks_file} contains invalid JSON: {e}", file=sys.stderr)
            sys.exit(1)
        if not isinstance(doc, dict):
            print(f"error: {hooks_file} root must be a JSON object", file=sys.stderr)
            sys.exit(1)
    else:
        doc = {}
else:
    doc = {}

hooks = doc.get("hooks")
if hooks is None:
    hooks = {}
    doc["hooks"] = hooks
elif not isinstance(hooks, dict):
    print(f"error: {hooks_file} 'hooks' field must be a JSON object", file=sys.stderr)
    sys.exit(1)

added = []
skipped = []
for event_name, timeout in EVENTS:
    buckets = hooks.get(event_name)
    if buckets is None:
        buckets = []
        hooks[event_name] = buckets
    elif not isinstance(buckets, list):
        print(f"error: hooks.{event_name} must be a list", file=sys.stderr)
        sys.exit(1)
    if buckets_have_codex_hook(buckets):
        skipped.append(event_name)
        continue
    cmd = f"{shlex.quote(hook_script)} {event_name}"
    buckets.append({
        "matcher": "",
        "hooks": [
            {
                "type": "command",
                "command": cmd,
                "timeout": timeout,
            }
        ],
    })
    added.append(event_name)

rendered = json.dumps(doc, indent=2) + "\n"

if dry_run:
    print(f"dry-run: target={hooks_file}")
    print(f"dry-run: would_add={','.join(added) if added else 'none'}")
    print(f"dry-run: already_present={','.join(skipped) if skipped else 'none'}")
    print(rendered, end="")
    sys.exit(0)

if not added and exists:
    print(f"unchanged: {hooks_file} already has all {len(EVENTS)} agent-monitor Codex hooks")
    sys.exit(0)

parent = os.path.dirname(hooks_file)
if parent:
    os.makedirs(parent, exist_ok=True)

backup_path = None
if exists:
    stamp = datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
    backup_path = f"{hooks_file}.bak.{stamp}"
    n = 1
    while os.path.exists(backup_path):
        backup_path = f"{hooks_file}.bak.{stamp}.{n}"
        n += 1
    shutil.copy2(hooks_file, backup_path)
    os.chmod(backup_path, 0o600)

fd, tmp_path = tempfile.mkstemp(prefix=".hooks.json.am-tmp.", dir=parent or ".")
try:
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(rendered)
    os.chmod(tmp_path, 0o600 if not exists else (os.stat(hooks_file).st_mode & 0o777))
    os.replace(tmp_path, hooks_file)
except Exception:
    try:
        os.unlink(tmp_path)
    except OSError:
        pass
    raise

if backup_path:
    print(f"backup: {backup_path}")
print(f"updated: {hooks_file} (added {len(added)}: {', '.join(added)}; kept {len(skipped)})")
PY
