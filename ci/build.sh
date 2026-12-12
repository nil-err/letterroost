#!/usr/bin/env bash
set -euo pipefail
out=$1
version=$2
rev=$(git rev-parse HEAD)
[[ $version == dev || $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags="-X main.version=$version -X main.commit=$rev" -o "$out/mailhub-$arch" ./cmd/mailhub
done
python3 ci/image.py "$out" "$version" "$rev"
