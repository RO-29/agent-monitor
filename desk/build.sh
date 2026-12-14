#!/usr/bin/env bash
# Build "agent-monitor.app" (the Workspace in its own Mac window). Run it yourself; nothing starts at login.
#   ./desk/build.sh                   compile + assemble agent-monitor.app in the repo root
#   AGENT_MONITOR_URL=http://100.x.y.z:7777 AGENT_MONITOR_TOKEN=amd_... open agent-monitor.app   for a remote daemon
set -euo pipefail
cd "$(dirname "$0")/.."
APP="agent-monitor.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
SWIFT_FILES=(
  desk/main.swift
  desk/Window.swift
  desk/Notify.swift
  desk/Approvals.swift
  desk/TouchID.swift
  desk/CursorAX.swift
  desk/ClaudeAX.swift
  desk/MenuBarController.swift
  desk/QuickSwitcher.swift
)
swiftc -O -o "$APP/Contents/MacOS/AgentMonitor" "${SWIFT_FILES[@]}" -lsqlite3 -framework Cocoa -framework WebKit -framework UserNotifications -framework Carbon -framework LocalAuthentication -framework ApplicationServices
[ -f tv/AppIcon.icns ] && cp tv/AppIcon.icns "$APP/Contents/Resources/AppIcon.icns"
cat > "$APP/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>agent-monitor</string>
  <key>CFBundleDisplayName</key><string>agent-monitor</string>
  <key>CFBundleIdentifier</key><string>dev.agentmonitor.desk</string>
  <key>CFBundleExecutable</key><string>AgentMonitor</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>0.2</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSMinimumSystemVersion</key><string>12.0</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>CFBundleIconFile</key><string>AppIcon</string>
  <key>NSMicrophoneUsageDescription</key><string>The mic button in agent-monitor turns your speech into a prompt for an agent.</string>
  <key>NSSpeechRecognitionUsageDescription</key><string>The mic button in agent-monitor turns your speech into a prompt for an agent.</string>
  <key>NSAppTransportSecurity</key>
  <dict><key>NSAllowsLocalNetworking</key><true/><key>NSAllowsArbitraryLoads</key><true/></dict>
</dict>
</plist>
PLIST
SIGN_ID="${AM_SIGN_IDENTITY:--}"
if ! codesign --force --sign "$SIGN_ID" "$APP" >/dev/null; then
  echo "warning: codesign failed for identity '$SIGN_ID'; Accessibility permission may not persist" >&2
fi
echo "built $APP"

# Refresh the installed copy: /Applications when one is there (Spotlight indexes it), else ~/Applications. AM_APP_COPY=0 skips it.
if [[ -n "${AM_APP_DEST:-}" ]]; then DEST="$AM_APP_DEST"
elif [[ -d "/Applications/$APP" ]]; then DEST="/Applications/$APP"
else DEST="$HOME/Applications/$APP"; fi
if [[ "${AM_APP_COPY:-1}" == "1" ]]; then
  mkdir -p "$(dirname "$DEST")"
  if rm -rf "$DEST" && ditto "$APP" "$DEST"; then echo "copied to $DEST (restart the app to use it)"
  else echo "could not copy to $DEST; open $APP from the repo instead" >&2; fi
fi
