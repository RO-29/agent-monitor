#!/usr/bin/env bash
# Packs cursor-ext/ into a .vsix and installs it into Cursor with Cursor's own CLI.
set -euo pipefail
src="$(cd "$(dirname "${BASH_SOURCE[0]}")/../cursor-ext" && pwd)"
ver=$(/usr/bin/python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' "$src/package.json")
vsix="${TMPDIR:-/tmp}/agent-monitor-cursor-$ver.vsix"
/usr/bin/python3 - "$src" "$vsix" "$ver" <<'PY'
import os, sys, zipfile
src, out, ver = sys.argv[1:4]
manifest = f'''<?xml version="1.0" encoding="utf-8"?>
<PackageManifest Version="2.0.0" xmlns="http://schemas.microsoft.com/developer/vsx-schema/2011">
  <Metadata><Identity Language="en-US" Id="agent-monitor-cursor" Version="{ver}" Publisher="agent-monitor"/>
    <DisplayName>agent-monitor bridge</DisplayName><Description xml:space="preserve">agent-monitor bridge</Description></Metadata>
  <Installation><InstallationTarget Id="Microsoft.VisualStudio.Code"/></Installation><Dependencies/>
  <Assets><Asset Type="Microsoft.VisualStudio.Code.Manifest" Path="extension/package.json" Addressable="true"/></Assets>
</PackageManifest>'''
types = '''<?xml version="1.0" encoding="utf-8"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension=".json" ContentType="application/json"/><Default Extension=".js" ContentType="application/javascript"/>
  <Default Extension=".md" ContentType="text/markdown"/><Default Extension=".vsixmanifest" ContentType="text/xml"/>
</Types>'''
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as z:
    z.writestr("extension.vsixmanifest", manifest)
    z.writestr("[Content_Types].xml", types)
    for name in sorted(os.listdir(src)):
        z.write(os.path.join(src, name), "extension/" + name)
PY
cursor_bin=/Applications/Cursor.app/Contents/Resources/app/bin/cursor
[ -x "$cursor_bin" ] || cursor_bin=$(command -v cursor)
"$cursor_bin" --install-extension "$vsix" --force
rm -f "$vsix"
echo "Installed agent-monitor bridge $ver. In Cursor, run \"Developer: Reload Window\" once."
