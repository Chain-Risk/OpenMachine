#!/usr/bin/env bash
set -euo pipefail

if [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
  echo "ERROR: /dev/kvm is not readable/writable on this host." >&2
  exit 1
fi

mkdir -p /tmp/openmachine-smoke
TMP_KEY_DIR=$(mktemp -d)
ssh-keygen -q -t ed25519 -N "" -f "$TMP_KEY_DIR/id_ed25519"
export OPENMACHINE_SSH_PUBKEY
OPENMACHINE_SSH_PUBKEY=$(cat "$TMP_KEY_DIR/id_ed25519.pub")
export OPENMACHINE_SSH_IDENTITY="$TMP_KEY_DIR/id_ed25519"

./bin/openmachine-hostd \
  -data-dir=/tmp/openmachine-smoke \
  -rootfs=image/out/dev-x86_64/rootfs.ext4 \
  -kernel=image/out/vmlinux.bin \
  -firecracker=bin/firecracker >/tmp/openmachine-smoke/hostd.log 2>&1 &
HOSTD_PID=$!

cleanup() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    if [ -f /tmp/openmachine-smoke/hostd.log ]; then
      echo "=== openmachine-hostd Log ===" >&2
      cat /tmp/openmachine-smoke/hostd.log >&2 || true
    fi
    if [ -f /tmp/openmachine-smoke/workspaces/demo/firecracker.log ]; then
      echo "=== Firecracker Serial Console Log ===" >&2
      cat /tmp/openmachine-smoke/workspaces/demo/firecracker.log >&2 || true
    fi
  fi
  kill "$HOSTD_PID" 2>/dev/null || true
  rm -rf /tmp/openmachine-smoke "$TMP_KEY_DIR"
}
trap cleanup EXIT

sleep 1
echo "==> 1. Cold-booting workspace 'demo'..."
./bin/openmachine start demo
./bin/openmachine status demo

echo "==> 2. Connecting via 'openmachine ssh demo' and verifying guest OS..."
SSH_READY=0
for _ in $(seq 1 20); do
  if ./bin/openmachine ssh demo -- "true"; then
    SSH_READY=1
    break
  fi
  sleep 0.5
done
if [ "$SSH_READY" -ne 1 ]; then
  echo "ERROR: SSH handshake into guest OS timed out" >&2
  exit 1
fi

./bin/openmachine ssh demo -- "uname -a"
./bin/openmachine ssh demo -- "id"
./bin/openmachine ssh demo -- "mountpoint /home/dev"
./bin/openmachine ssh demo -- "sudo -n id"

echo "==> 3. Hibernating workspace 'demo' to snapshot..."
./bin/openmachine hibernate demo
./bin/openmachine status demo

echo "==> 4. Sub-second snapshot wake + SSH reconnect..."
./bin/openmachine ssh demo -- "echo 'snapshot-wake-ok' && uptime"
./bin/openmachine status demo
echo "==> Smoke test passed!"
