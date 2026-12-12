#!/bin/bash
set -euo pipefail
umask 077
ios=$(cd "$(dirname "$0")/.." && pwd)
server=$(cd "${1:?provide the local LetterRoost server directory}" && pwd)
mode=${2:-python}
case "$mode" in
  python) ;;
  swift) command -v swift >/dev/null || { echo 'Swift 5.9+ required' >&2; exit 1; } ;;
  *) exit 2 ;;
esac
base="${TMPDIR:-/tmp}/letterroost-ios-pilot-$(date -u +%Y%m%d)"
TMPDIR=$(mktemp -d "$base-run.XXXXXXXX")
export TMPDIR
export XDG_CONFIG_HOME="$TMPDIR/config" GOENV=off GOWORK=off GOFLAGS=''
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local GOMAXPROCS=2
export AWS_EC2_METADATA_DISABLED=true GCE_METADATA_HOST=127.0.0.1:1 OTEL_SDK_DISABLED=true
export NO_PROXY='*' no_proxy='*'
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy
mkdir -p "$XDG_CONFIG_HOME/go/telemetry"
echo off > "$XDG_CONFIG_HOME/go/telemetry/mode"
[[ $(go env GOTELEMETRY) == off ]]
mkdir "$TMPDIR/server"
cd "$TMPDIR/server"
cp "$server"/go.{mod,sum} .
cp -R "$server/internal" .
cp "$ios/Integration/pilot_test.go.in" internal/httpapi/ios_pilot_test.go
export IOS_PACKAGE="$ios" IOS_MODE="$mode"
go test -p 1 -mod=readonly -count=1 -v -run '^TestIOSPilot$' ./internal/httpapi
