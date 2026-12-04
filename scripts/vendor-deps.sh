#!/usr/bin/env bash
# Fetches launchit's Go dependencies with checksum verification
# (sum.golang.org), builds and tests with them, and packs vendor/ +
# go.mod + go.sum into vendor.tar.gz for offline builds.
#
#   cd ~/projects/launchit && ./scripts/vendor-deps.sh
set -euo pipefail
cd "$(dirname "$0")/.."
LOG=scripts/vendor-deps.log
exec > >(tee "$LOG") 2>&1

echo "== $(go version)"
# Versions are pinned to releases that support Go 1.24.
export GOTOOLCHAIN=auto GOFLAGS=-mod=mod
go mod edit -go=1.24.0 -toolchain=none
go get \
  github.com/jackc/pgx/v5@v5.8.0 \
  github.com/nats-io/nats.go@v1.49.0 \
  github.com/nats-io/nats-server/v2@v2.11.12 \
  github.com/spf13/cobra@v1.10.2
go mod tidy -go=1.24.0
go mod edit -toolchain=none
echo "== go.mod"; cat go.mod
echo "== verifying module checksums"
go mod verify
echo "== vendoring"
rm -rf vendor
go mod vendor
unset GOFLAGS
echo "== vet"
go vet ./...
echo "== build"
CGO_ENABLED=0 go build -o bin/launchit-host ./cmd/launchit
./bin/launchit-host version
echo "== unit tests"
go test ./...
echo "== linux binaries for the test kit"
LDF="-s -w -X github.com/launchit/launchit/internal/version.Version=v0.1.0"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -ldflags "$LDF" -o dist/launchit-linux-$arch ./cmd/launchit
done
ls -lh dist/
echo "== packing"
tar czf vendor.tar.gz vendor go.mod go.sum
ls -lh vendor.tar.gz
echo "DONE — tell Claude it finished."
