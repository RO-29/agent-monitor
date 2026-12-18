#!/bin/bash
# Checks ios/AgentMonitor/Views/MarkdownParser.swift using a temporary macOS binary.
set -euo pipefail
cd "$(dirname "$0")/.."
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
xcrun swiftc -O -o "$out/md-check" ios/AgentMonitor/Views/MarkdownParser.swift ios/MarkdownCheck/main.swift
"$out/md-check"
