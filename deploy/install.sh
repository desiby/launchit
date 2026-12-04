#!/bin/sh
# launchit installer — "cloud in 15 minutes".
#
#   Control plane + first node (one machine):
#     sudo ./install.sh server
#
#   Additional nodes:
#     sudo LAUNCHIT_SERVER=http://10.0.0.1:8080 LAUNCHIT_JOIN_TOKEN=join_... ./install.sh agent
#
# Requires: Linux, systemd, Docker Engine. Optional: wireguard-tools + iproute2
# for multi-node container networking, git for git-native deploys.
set -eu

ROLE="${1:-server}"
case "$(uname -m)" in aarch64|arm64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
BIN_SRC="${LAUNCHIT_BINARY:-$(dirname "$0")/../bin/launchit}"
[ -x "$BIN_SRC" ] || BIN_SRC="$(dirname "$0")/../dist/launchit-linux-$ARCH"
PREFIX=/usr/local/bin
ETC=/etc/launchit

need() { command -v "$1" >/dev/null 2>&1 || { echo "error: $1 is required" >&2; exit 1; }; }
need docker
need systemctl
[ "$(id -u)" = 0 ] || { echo "error: run as root" >&2; exit 1; }
[ -x "$BIN_SRC" ] || { echo "error: launchit binary not found at $BIN_SRC (build with 'make build' or set LAUNCHIT_BINARY)" >&2; exit 1; }

install -m 0755 "$BIN_SRC" "$PREFIX/launchit"
install -d -m 0700 "$ETC" /var/lib/launchit /var/lib/launchit-agent
UNITS="$(dirname "$0")/systemd"

case "$ROLE" in
server)
  if [ ! -f "$ETC/server.env" ]; then
    PW="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    echo "Starting PostgreSQL 16 in Docker (container launchit-postgres)..."
    docker volume create launchit-pgdata >/dev/null
    docker run -d --name launchit-postgres --restart always \
      -e POSTGRES_USER=launchit -e POSTGRES_PASSWORD="$PW" -e POSTGRES_DB=launchit \
      -v launchit-pgdata:/var/lib/postgresql/data -p 127.0.0.1:55432:5432 postgres:16-alpine >/dev/null
    cat > "$ETC/server.env" <<EOF
LAUNCHIT_DB=postgres://launchit:$PW@127.0.0.1:55432/launchit?sslmode=disable
LAUNCHIT_LISTEN=:8080
LAUNCHIT_DATA_DIR=/var/lib/launchit
EOF
    chmod 600 "$ETC/server.env"
  fi
  install -m 0644 "$UNITS/launchit-server.service" /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable --now launchit-server
  echo "Waiting for the control plane..."
  i=0; until curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1; do i=$((i+1)); [ $i -gt 60 ] && { journalctl -u launchit-server -n 30; exit 1; }; sleep 1; done
  JOIN="$(journalctl -u launchit-server -o cat | grep -o 'join_[0-9a-f]*' | tail -1)"
  cat > "$ETC/agent.env" <<EOF
LAUNCHIT_SERVER=http://127.0.0.1:8080
LAUNCHIT_JOIN_TOKEN=$JOIN
EOF
  chmod 600 "$ETC/agent.env"
  install -m 0644 "$UNITS/launchit-agent.service" "$UNITS/launchit-ingress.service" /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable --now launchit-agent launchit-ingress
  TOKEN="$(cat /var/lib/launchit/admin-token 2>/dev/null || true)"
  IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
  echo
  echo "launchit is running."
  echo "  dashboard:   http://$IP:8080/#token=$TOKEN"
  echo "  CLI login:   launchit login --server http://$IP:8080 --token $TOKEN"
  echo "  add a node:  LAUNCHIT_SERVER=http://$IP:8080 LAUNCHIT_JOIN_TOKEN=$JOIN ./install.sh agent"
  ;;
agent)
  : "${LAUNCHIT_SERVER:?set LAUNCHIT_SERVER}" "${LAUNCHIT_JOIN_TOKEN:?set LAUNCHIT_JOIN_TOKEN}"
  cat > "$ETC/agent.env" <<EOF
LAUNCHIT_SERVER=$LAUNCHIT_SERVER
LAUNCHIT_JOIN_TOKEN=$LAUNCHIT_JOIN_TOKEN
EOF
  chmod 600 "$ETC/agent.env"
  install -m 0644 "$UNITS/launchit-agent.service" "$UNITS/launchit-ingress.service" /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable --now launchit-agent launchit-ingress
  echo "node agent started; check with: launchit nodes"
  ;;
*)
  echo "usage: $0 server|agent" >&2; exit 2 ;;
esac
