#!/usr/bin/env bash
set -euo pipefail

if [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
  echo "ERROR: /dev/kvm is not readable/writable on this host." >&2
  exit 1
fi

TMP_KEY_DIR=$(mktemp -d)
ssh-keygen -q -t ed25519 -N "" -f "$TMP_KEY_DIR/id_ed25519"
export OPENMACHINE_SSH_PUBKEY
OPENMACHINE_SSH_PUBKEY=$(cat "$TMP_KEY_DIR/id_ed25519.pub")

./bin/openmachine-hostd \
  -data-dir=/tmp/openmachine-smoke \
  -rootfs=image/out/dev-x86_64/rootfs.ext4 \
  -kernel=image/out/vmlinux.bin \
  -firecracker=bin/firecracker &
HOSTD_PID=$!

cleanup() {
  local rc=$?
  if [ "$rc" -ne 0 ] && [ -f /tmp/openmachine-smoke/workspaces/demo/firecracker.log ]; then
    echo "=== Firecracker Serial Console Log ===" >&2
    cat /tmp/openmachine-smoke/workspaces/demo/firecracker.log >&2 || true
  fi
  kill "$HOSTD_PID" 2>/dev/null || true
  rm -rf /tmp/openmachine-smoke "$TMP_KEY_DIR"
}
trap cleanup EXIT

sleep 1
echo "==> 1. Cold-booting workspace 'demo'..."
./bin/openmachine start demo
./bin/openmachine status demo

echo "==> 2. Forwarding SSH over AF_VSOCK -> 127.0.0.1:2222 and verifying guest OS..."
./bin/openmachine forward demo 127.0.0.1:2222
SSH_OK=0
for _ in $(seq 1 20); do
  if ssh -i "$TMP_KEY_DIR/id_ed25519" \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=2 \
    -p 2222 dev@127.0.0.1 "uname -a && id && sudo -n true && mountpoint -q /home/dev"; then
    SSH_OK=1
    break
  fi
  sleep 0.5
done
if [ "$SSH_OK" -ne 1 ]; then
  echo "ERROR: SSH verification into guest OS failed" >&2
  exit 1
fi

echo "==> 3. Hibernating workspace 'demo' to snapshot..."
./bin/openmachine hibernate demo
./bin/openmachine status demo

echo "==> 4. Sub-second snapshot wake..."
./bin/openmachine start demo
./bin/openmachine status demo
echo "==> Smoke test passed!"
