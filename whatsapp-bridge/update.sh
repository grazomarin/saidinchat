#!/usr/bin/env bash
# Bump whatsmeow and swap the running bridge, only if the tests and the build pass.
set -euo pipefail
cd "$(dirname "$0")"

go get go.mau.fi/whatsmeow@latest
go mod tidy
go test ./...
go build -o whatsapp-bridge.new .
mv whatsapp-bridge.new whatsapp-bridge
systemctl --user restart whatsapp-bridge.service
echo "Bridge rebuilt and restarted. Commit go.mod and go.sum."
