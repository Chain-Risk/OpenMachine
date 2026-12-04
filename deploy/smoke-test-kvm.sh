#!/usr/bin/env bash
set -euo pipefail

if [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
  echo "ERROR: /dev/kvm is not readable/writable on this host." >&2
  exit 1
fi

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
  rm -rf /tmp/openmachine-smoke
}
trap cleanup EXIT

sleep 1
echo "==> 1. Cold-booting workspace 'demo'..."
./bin/openmachine start demo
./bin/openmachine status demo

echo "==> 2. Forwarding SSH over AF_VSOCK -> 127.0.0.1:2222..."
./bin/openmachine forward demo 127.0.0.1:2222

sleep 2
echo "==> 3. Hibernating workspace 'demo' to snapshot..."
./bin/openmachine hibernate demo
./bin/openmachine status demo

echo "==> 4. Sub-second snapshot wake..."
./bin/openmachine start demo
./bin/openmachine status demo
echo "==> Smoke test passed!"
