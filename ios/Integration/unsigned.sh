#!/bin/bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
for tool in swift xcodebuild xcodegen python3; do
  command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
base="${TMPDIR:-/tmp}/letterroost-ios-$(date -u +%Y%m%d)"
export TMPDIR
TMPDIR=$(mktemp -d "$base-unsigned.XXXXXXXX")
cp -R App Core Tests Stub Integration Package.swift project.yml "$TMPDIR/"
cd "$TMPDIR"
python3 -B Stub/check.py --swift
xcodegen generate --spec project.yml
xcodebuild -project LetterRoost.xcodeproj -scheme LetterRoost -jobs 2 -destination 'generic/platform=iOS Simulator' \
  -derivedDataPath "$TMPDIR/DerivedData" -disableAutomaticPackageResolution \
  CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO ENABLE_DEBUG_DYLIB=NO \
  OTHER_LDFLAGS="-Wl,-no_adhoc_codesign" build
