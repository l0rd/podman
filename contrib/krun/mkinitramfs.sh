#!/usr/bin/env bash
# Builds the initramfs of the microVMs that run containers on darwin. It holds
# krun-init and a static crun for linux/arm64, and runs on Linux and macOS.
#
#   contrib/krun/mkinitramfs.sh CRUN OUTPUT
set -euo pipefail

if [[ $# -ne 2 ]]; then
    echo "usage: $0 CRUN OUTPUT" >&2
    exit 2
fi
crun=$(realpath "$1")
mkdir -p "$(dirname "$2")"
output=$(realpath "$(dirname "$2")")/$(basename "$2")
cd "$(dirname "$0")/../.."

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
root=$work/root
# /dev/console comes from the initramfs that is built into the kernel.
mkdir -p "$root"/{bin,dev,proc,run,sys,tmp}
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
    go build -trimpath -ldflags='-s -w' -o "$root/init" ./cmd/krun-init
install -m 0755 "$crun" "$root/bin/crun"

# The same input gives the same output.
find "$root" -exec env TZ=UTC touch -h -t 197001010000 {} +
(cd "$root" && find . -mindepth 1 | LC_ALL=C sort | cpio --quiet -o -H newc -R 0:0) |
    gzip -9 -n >"$work/initramfs.cpio.gz"
mv "$work/initramfs.cpio.gz" "$output"
