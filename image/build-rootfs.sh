#!/usr/bin/env bash
set -euo pipefail

PROFILE="${PROFILE:-dev}"
ARCH="${ARCH:-$(uname -m)}"
case "$ARCH" in
  x86_64|amd64) APKO_ARCH="x86_64" ;;
  aarch64|arm64) APKO_ARCH="aarch64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(dirname "$SCRIPT_DIR")"
OUT_DIR="${OUT_DIR:-$SCRIPT_DIR/out/$PROFILE-$APKO_ARCH}"
IMAGE_SIZE_MB="${IMAGE_SIZE_MB:-2048}"
MANIFEST="image/apko-${PROFILE}.yaml"

mkdir -p "$OUT_DIR"

echo "==> [1/4] Building Wolfi ($PROFILE) rootfs & SPDX SBOM for $APKO_ARCH..."
if command -v apko >/dev/null 2>&1; then
  apko build "$ROOT_DIR/$MANIFEST" "openmachine-wolfi-${PROFILE}:v1.0" "$OUT_DIR/rootfs.tar" \
    --arch "$APKO_ARCH" \
    --sbom-path "$OUT_DIR" \
    --sbom-formats spdx
elif command -v docker >/dev/null 2>&1; then
  docker run --rm -v "$ROOT_DIR:/work" -v "$OUT_DIR:/out" -w /work cgr.dev/chainguard/apko:latest \
    build "/work/$MANIFEST" "openmachine-wolfi-${PROFILE}:v1.0" /out/rootfs.tar \
    --arch "$APKO_ARCH" \
    --sbom-path /out \
    --sbom-formats spdx
else
  echo "Error: install 'apko' or 'docker' to build the rootfs." >&2
  exit 1
fi

echo "==> [2/4] Assembling ext4 filesystem image ($OUT_DIR/rootfs.ext4)..."
OCI_TMP=$(mktemp -d)
WORK_ROOT=$(mktemp -d)
trap 'rm -rf "$OCI_TMP" "$WORK_ROOT"' EXIT

tar -xf "$OUT_DIR/rootfs.tar" -C "$OCI_TMP"
for blob in "$OCI_TMP"/*.tar.gz; do
  tar --exclude="./dev/*" --exclude="dev/*" -xzf "$blob" -C "$WORK_ROOT"
done

chmod -R u+rwX "$WORK_ROOT"
mkdir -p "$WORK_ROOT/etc/pam.d"
if [ ! -f "$WORK_ROOT/etc/pam.d/sudo" ]; then
  cat <<PAM > "$WORK_ROOT/etc/pam.d/sudo"
auth       sufficient   pam_permit.so
account    sufficient   pam_permit.so
session    sufficient   pam_permit.so
PAM
fi
mkdir -p "$WORK_ROOT/etc/sudoers.d"
echo "dev ALL=(ALL) NOPASSWD:ALL" > "$WORK_ROOT/etc/sudoers.d/dev"
chmod 0440 "$WORK_ROOT/etc/sudoers.d/dev"
if [ -f "$WORK_ROOT/etc/shadow" ]; then
  sed -i "s/^dev:!:/dev:*:/" "$WORK_ROOT/etc/shadow"
  chmod 0640 "$WORK_ROOT/etc/shadow"
fi

mkdir -p "$WORK_ROOT/etc/ssh/sshd_config.d"
cp "$SCRIPT_DIR/sshd_openmachine.conf" "$WORK_ROOT/etc/ssh/sshd_config.d/openmachine.conf"

if [ -f "$ROOT_DIR/bin/openmachine-agent" ]; then
  mkdir -p "$WORK_ROOT/sbin"
  cp "$ROOT_DIR/bin/openmachine-agent" "$WORK_ROOT/sbin/openmachine-agent"
  chmod 0755 "$WORK_ROOT/sbin/openmachine-agent"
fi

if command -v ssh-keygen >/dev/null 2>&1; then
  ssh-keygen -q -t ed25519 -N "" -f "$WORK_ROOT/etc/ssh/ssh_host_ed25519_key"
  ssh-keygen -q -t rsa -b 4096 -N "" -f "$WORK_ROOT/etc/ssh/ssh_host_rsa_key"
fi

rm -f "$OUT_DIR/rootfs.ext4"
chmod -R u+rwX "$WORK_ROOT"
truncate -s "${IMAGE_SIZE_MB}M" "$OUT_DIR/rootfs.ext4"
mkfs.ext4 -q -F -L openmachine-root -d "$WORK_ROOT" "$OUT_DIR/rootfs.ext4"

echo "==> [3/4] Verifying shared library dependencies (Phase 1 Acceptance)..."
for name in sshd git chronyd bash curl openmachine-agent; do
  if ! find "$WORK_ROOT" \( -path "*/bin/$name" -o -path "*/sbin/$name" \) | grep -q .; then
    echo "MISSING BINARY: $name" >&2
    exit 1
  fi
done

find "$WORK_ROOT" -name "ld-linux-*.so*" | grep -q .
find "$WORK_ROOT" -name "libstdc++.so*" | grep -q .
find "$WORK_ROOT" -name "libz.so*" | grep -q .

echo "==> [4/4] Phase 1 Complete!"
echo "    Profile      : $PROFILE"
echo "    RootFS Image : $OUT_DIR/rootfs.ext4"
echo "    SPDX SBOM    : $(ls "$OUT_DIR"/sbom-*.spdx.json | head -n1)"
