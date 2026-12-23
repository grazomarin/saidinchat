#!/usr/bin/env bash
# Bump whatsmeow and swap the running bridge, only if the tests and the build pass.
set -euo pipefail
cd "$(dirname "$0")"

cp go.mod go.mod.before && cp go.sum go.sum.before
trap 'mv go.mod.before go.mod; mv go.sum.before go.sum; echo "Update failed; go.mod and go.sum restored." >&2' ERR

go get go.mau.fi/whatsmeow@latest
go mod tidy
go test ./...
program="whatsapp-bridge$(go env GOEXE)"
go build -o whatsapp-bridge.new .
mv whatsapp-bridge.new "$program"
trap - ERR
rm go.mod.before go.sum.before
if systemctl --user cat whatsapp-bridge.service >/dev/null 2>&1; then
  systemctl --user restart whatsapp-bridge.service
  echo "Bridge rebuilt and restarted. go.mod and go.sum changed."
else
  echo "Bridge rebuilt; go.mod and go.sum changed. Stop the running bridge (Ctrl+C) and start it again."
fi
