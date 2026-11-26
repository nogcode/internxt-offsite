#!/usr/bin/env bash
# Install pinned restic and rclone into .tools/bin; sha256 is checked before unpacking.
set -euo pipefail

restic_ver=0.19.1
rclone_ver=1.76.0
root=$(cd "$(dirname "$0")/.." && pwd)
bin="$root/.tools/bin"

case $(uname -m) in
  x86_64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
esac

case $arch in
  amd64)
    restic_sum=f415415624dcc452f2a02b8c33641791a8c6d6d3b65bbb3543fcf9a25151585c
    rclone_sum=b00f00b3266c3764413afe599d3ec316f6f43b3e0ea8a0bc1d186d2133e46df7
    ;;
  arm64)
    restic_sum=a5f64aaab53d51e311fa3829124c5b703f2d14cf187d8640b6be3b2b49376465
    rclone_sum=ee169016675e23a69d77240565133ff7dbc9b33d16fa8f7053d4af39f1eaeb78
    ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$bin"

# fetch <url> <file> <sha256>: download into $tmp, fail unless the digest matches.
fetch() {
  curl -fsSL --proto '=https' --tlsv1.2 -o "$tmp/$2" "$1"
  echo "$3  $tmp/$2" | sha256sum -c --quiet - || { echo "checksum mismatch: $2" >&2; return 1; }
}

# installed <name> <version-line>: true when the binary already reports the pinned version.
installed() {
  local out
  out=$("$bin/$1" version 2>/dev/null) || return 1
  [[ $out == *"$2"* ]]
}

if ! installed restic "restic $restic_ver "; then
  fetch "https://github.com/restic/restic/releases/download/v$restic_ver/restic_${restic_ver}_linux_$arch.bz2" \
    restic.bz2 "$restic_sum"
  bzip2 -dc "$tmp/restic.bz2" > "$tmp/restic"
  install -m 0755 "$tmp/restic" "$bin/restic"
fi

if ! installed rclone "rclone v$rclone_ver"; then
  fetch "https://downloads.rclone.org/v$rclone_ver/rclone-v$rclone_ver-linux-$arch.zip" \
    rclone.zip "$rclone_sum"
  unzip -p "$tmp/rclone.zip" "rclone-v$rclone_ver-linux-$arch/rclone" > "$tmp/rclone"
  install -m 0755 "$tmp/rclone" "$bin/rclone"
fi

"$bin/restic" version
"$bin/rclone" version
