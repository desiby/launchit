#!/bin/sh
# Boots one test node: tools, dockerd, SeaweedFS FUSE mount, launchit agent.
set -e
log() { echo "[node-entrypoint] $*"; }

log "installing wireguard-tools, iproute2, fuse"
apk add --no-cache wireguard-tools iproute2 fuse fuse3 >/dev/null
apk add --no-cache wireguard-go >/dev/null 2>&1 || log "wireguard-go not available (kernel WireGuard will be used)"

log "starting dockerd"
dind dockerd --host=unix:///var/run/docker.sock >/var/log/dockerd.log 2>&1 &
i=0
until docker info >/dev/null 2>&1; do
  i=$((i+1)); [ $i -gt 90 ] && { cat /var/log/dockerd.log; exit 1; }
  sleep 1
done

if [ -n "${SEAWEED_FILER:-}" ]; then
  if ! command -v weed >/dev/null 2>&1; then
    log "fetching the weed binary from chrislusf/seaweedfs"
    docker pull -q chrislusf/seaweedfs:latest >/dev/null
    cid=$(docker create chrislusf/seaweedfs:latest)
    docker cp "$cid:/usr/bin/weed" /usr/local/bin/weed
    docker rm "$cid" >/dev/null
  fi
  mkdir -p /mnt/seaweed
  log "mounting SeaweedFS filer $SEAWEED_FILER at /mnt/seaweed"
  i=0
  while ! grep -q " /mnt/seaweed " /proc/mounts; do
    if ! pgrep -f "weed mount" >/dev/null; then
      weed mount -filer="$SEAWEED_FILER" -dir=/mnt/seaweed -filer.path=/ >/var/log/weed-mount.log 2>&1 &
    fi
    i=$((i+1)); [ $i -gt 60 ] && { log "SeaweedFS mount failed:"; tail -20 /var/log/weed-mount.log; break; }
    sleep 2
  done
  grep -q " /mnt/seaweed " /proc/mounts && export LAUNCHIT_SEAWEEDFS_MOUNT=/mnt/seaweed
fi

log "starting launchit agent as $NODE_NAME"
exec launchit agent --name "$NODE_NAME" --label "name=$NODE_NAME" --data-dir /var/lib/launchit-agent
