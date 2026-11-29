#!/bin/bash
# Keep the newest N builds (default 2) and the installed one; lists only, unless --yes.
set -euo pipefail
KEEP=2; YES=0
for a in "$@"; do case "$a" in --yes) YES=1 ;; [0-9]*) KEEP="$a" ;; *) echo "usage: $0 [N] [--yes]" >&2; exit 2 ;; esac; done
DIR="$HOME/agent-monitor-builds"
LIVE="${AM_REPO:-$HOME/agent-monitor}"
cur="$(git -C "$LIVE" rev-parse --short=7 HEAD 2>/dev/null || true)"
[[ -d "$DIR" ]] || { echo "no $DIR"; exit 0; }
i=0; drop=()
while IFS= read -r d; do
  i=$((i + 1))
  [[ -f "$DIR/$d/COMMIT" ]] || continue
  if (( i <= KEEP )) || [[ -n "$cur" && "$d" == "$cur"* ]]; then echo "keep  $d"; else drop+=("$d"); fi
done < <(ls -t "$DIR")
(( ${#drop[@]} )) || { echo "nothing to delete"; exit 0; }
size="$(cd "$DIR" && du -csh "${drop[@]}" | tail -1 | cut -f1)"
printf 'drop  %s\n' "${drop[@]}"
if (( YES )); then
  for d in "${drop[@]}"; do rm -rf "${DIR:?}/$d"; done
  echo "deleted ${#drop[@]} builds ($size)"
else
  echo "${#drop[@]} builds ($size) would go; run again with --yes to delete"
fi
