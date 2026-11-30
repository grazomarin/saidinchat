#!/usr/bin/env bash
# Bump whatsmeow and swap the running bridge, only if the tests and the build pass.
set -euo pipefail
cd "$(dirname "$0")"

cp go.mod go.mod.before && cp go.sum go.sum.before
trap 'mv go.mod.before go.mod; mv go.sum.before go.sum; echo "Update failed; go.mod and go.sum restored." >&2' ERR

go get go.mau.fi/whatsmeow@latest
go mod tidy
go test ./...
go build -o whatsapp-bridge.new .
mv whatsapp-bridge.new whatsapp-bridge
trap - ERR
rm go.mod.before go.sum.before
systemctl --user restart whatsapp-bridge.service
echo "Bridge rebuilt and restarted. Commit go.mod and go.sum."
