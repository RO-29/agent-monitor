#!/usr/bin/env bash
# Builds a commit on the build Mac and copies the results here; nothing is compiled on this Mac.
# Usage: bin/remote-build.sh [commit] [--test]   (commit: default origin/main; --test also runs every test there)
# AM_BUILD_HOST (user@host) and AM_BUILD_DIR come from ~/.config/agent-monitor/build.env.
set -euo pipefail
[[ -f "$HOME/.config/agent-monitor/build.env" ]] && source "$HOME/.config/agent-monitor/build.env"
HOST="${AM_BUILD_HOST:?set AM_BUILD_HOST=user@host in ~/.config/agent-monitor/build.env}"
DIR="${AM_BUILD_DIR:-am-build}"
REF="origin/main"; TEST=0
for a in "$@"; do [[ $a == --test ]] && TEST=1 || REF=$a; done
[[ "$REF" =~ ^[A-Za-z0-9._/-]+$ ]] || { echo "bad commit: $REF" >&2; exit 2; }

SHA=$(ssh "$HOST" "set -e; cd ~/$DIR; git fetch -q origin; git rev-parse --short '$REF'")
OUT="$HOME/agent-monitor-builds/$SHA"
SIGN_ID_Q=$(printf '%q' "${AM_SIGN_IDENTITY:-}")
echo "build $SHA on $HOST"
# bash, whatever the login shell is: zsh stops on an empty glob and set -e must hold.
ssh "$HOST" bash -s <<EOF
set -euo pipefail
export PATH=\$HOME/.cargo/bin:/opt/homebrew/bin:/usr/local/go/bin:/usr/bin:/bin:/usr/sbin:/sbin
cd ~/$DIR && git checkout -q --detach $SHA
python3 bin/css-collisions.py
( cd web && npm ci --no-audit --no-fund >/dev/null && npx tsc -b && npm run build >/dev/null )
go vet ./... && go build -o agent-monitor ./cmd/agent-monitor
( cd rust/am-helper && cargo build --release -q )
SIGN_ID=$SIGN_ID_Q
if [[ -z "\$SIGN_ID" ]]; then
  # Pick the first valid non-revoked Apple Development SHA-1 so Accessibility stays granted.
  SIGN_ID=\$( (security find-identity -v -p codesigning 2>/dev/null || true) | awk '!/CSSMERR_TP_CERT_REVOKED/ && /"Apple Development:/ && length(\$2) == 40 && \$2 ~ /^[0-9A-Fa-f]+\$/ { print \$2; exit }' )
fi
SIGN_ID="\${SIGN_ID:--}"
if [[ "\$SIGN_ID" != "-" ]] && tmux list-sessions >/dev/null 2>&1; then
  AM_APP_COPY=0 AM_SIGN_IDENTITY="-" bash desk/build.sh >/dev/null
  # Signing needs the login keychain: an ssh shell has it locked, the build Mac's tmux server has it open.
  printf 'codesign --force --sign %q %q > /tmp/am-desk-sign.log 2>&1\necho \$? > /tmp/am-desk-sign.rc\n' "\$SIGN_ID" "\$PWD/agent-monitor.app" > /tmp/am-desk-sign.sh
  rm -f /tmp/am-desk-sign.rc /tmp/am-desk-sign.log
  tmux run-shell "bash /tmp/am-desk-sign.sh" || true
  [[ "\$(cat /tmp/am-desk-sign.rc 2>/dev/null)" == 0 ]] || { cat /tmp/am-desk-sign.log >&2; echo "MAC CODESIGN FAILED" >&2; exit 1; }
else
  AM_APP_COPY=0 AM_SIGN_IDENTITY="\$SIGN_ID" bash desk/build.sh >/dev/null
fi
if [[ $TEST == 1 ]]; then
  # A failing run prints everything, not only the last line.
  ( cd rust/am-helper && cargo test 2>&1 ) > /tmp/am-cargo-test.out || { cat /tmp/am-cargo-test.out; echo "CARGO TEST FAILED"; exit 1; }
  tail -3 /tmp/am-cargo-test.out
  go test ./... > /tmp/am-go-test.out 2>&1 || { cat /tmp/am-go-test.out; echo "GO TEST FAILED"; exit 1; }
  grep -E "^(ok|FAIL)" /tmp/am-go-test.out
fi
rm -rf out && mkdir out && cp agent-monitor rust/am-helper/target/release/am-helper out/ && ditto agent-monitor.app out/agent-monitor.app
echo $SHA > out/COMMIT
EOF
mkdir -p "$OUT"
rsync -a --delete "$HOST:$DIR/out/" "$OUT/"
echo "copied to $OUT"
echo "install: bin/install-build.sh $SHA"
