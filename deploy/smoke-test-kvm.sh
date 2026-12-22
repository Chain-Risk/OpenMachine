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
HOSTD_PID=""

start_hostd() {
  ./bin/openmachine-hostd \
    -data-dir=/tmp/openmachine-smoke \
    -rootfs=image/out/dev-x86_64/rootfs.ext4 \
    -kernel=image/out/vmlinux.bin \
    -firecracker=bin/firecracker \
    -admin-sock-mode=0600 >>/tmp/openmachine-smoke/hostd.log 2>&1 &
  HOSTD_PID=$!
  sleep 1
}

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
  if [ -n "$HOSTD_PID" ]; then
    kill "$HOSTD_PID" 2>/dev/null || true
    wait "$HOSTD_PID" 2>/dev/null || true
  fi
  rm -rf /tmp/openmachine-smoke "$TMP_KEY_DIR"
}
trap cleanup EXIT

wait_for_ssh() {
  local ready=0
  for _ in $(seq 1 25); do
    if ./bin/openmachine ssh demo -- "true"; then
      ready=1
      break
    fi
    sleep 0.5
  done
  if [ "$ready" -ne 1 ]; then
    echo "ERROR: SSH handshake into guest OS timed out" >&2
    exit 1
  fi
}

start_hostd

echo "==> 1. Configuring & cold-booting workspace 'demo'..."
cat > "$TMP_KEY_DIR/policy.yaml" <<YAML
version: "1"
profile: wolfi-dev-base
vcpu_count: 2
mem_size_mib: 1024
idle_policy:
  timeout_minutes: 15
  countdown_seconds: 60
  keep_alive_ports: [3000, 8080]
  auto_wake_on_http: true
YAML
./bin/openmachine config demo --file "$TMP_KEY_DIR/policy.yaml"
./bin/openmachine start demo
./bin/openmachine list
./bin/openmachine status demo

echo "==> 2. Connecting via 'openmachine ssh demo' and verifying guest OS..."
wait_for_ssh
./bin/openmachine ssh demo -- "uname -a"
./bin/openmachine ssh demo -- "id"
./bin/openmachine ssh demo -- "mountpoint /home/dev"
./bin/openmachine ssh demo -- "sudo -n id"
./bin/openmachine ssh demo -- "echo 'persist-v1' > /home/dev/persist.txt"
./bin/openmachine keep-alive demo

echo "==> 3. Restarting hostd and verifying graceful hibernate + recovery..."
kill -TERM "$HOSTD_PID"
wait "$HOSTD_PID"
HOSTD_PID=""
start_hostd
./bin/openmachine status demo | grep -q '"hibernated"'

echo "==> 4. Sub-second snapshot wake + SSH reconnect..."
wait_for_ssh
./bin/openmachine ssh demo -- "grep -q persist-v1 /home/dev/persist.txt && echo 'snapshot-wake-ok' && uptime"

echo "==> 5. Upgrading rootfs while preserving /home/dev..."
./bin/openmachine upgrade demo
wait_for_ssh
./bin/openmachine ssh demo -- "grep -q persist-v1 /home/dev/persist.txt && echo 'upgrade-preserve-ok'"

echo "==> 6. Deleting workspace 'demo'..."
./bin/openmachine delete demo
echo "==> v1 Smoke test passed!"
