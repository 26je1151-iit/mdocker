#!/usr/bin/env bash
set -euo pipefail

ALPINE_VERSION="3.20.3"
ROOTFS_DIR="${1:-./rootfs}"
ARCH="$(uname -m)"

case "$ARCH" in
  x86_64|aarch64) ;;
  *)
    echo "Unsupported architecture: $ARCH" >&2
    exit 1
    ;;
esac

TARBALL="alpine-minirootfs-${ALPINE_VERSION}-${ARCH}.tar.gz"
URL="https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/${ARCH}/${TARBALL}"

mkdir -p "$ROOTFS_DIR"

echo "Downloading Alpine minirootfs (${ARCH})..."
curl -fSL "$URL" -o "/tmp/${TARBALL}"

echo "Extracting into ${ROOTFS_DIR}..."
tar -xzf "/tmp/${TARBALL}" -C "$ROOTFS_DIR"
rm -f "/tmp/${TARBALL}"

echo "Rootfs ready at ${ROOTFS_DIR}"