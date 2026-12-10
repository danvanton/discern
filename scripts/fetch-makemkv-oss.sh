#!/bin/sh
# Downloads the pinned makemkv-oss tarball into the current folder, checks its
# SHA-256 against pin.env, and prints the file name. The Dockerfile builds
# from it and the release workflow publishes it, so both use this one script
# and always get the same file. Once a newer release is out, MakeMKV moves
# the older one to download/old/, so the file is looked for there when the
# main folder no longer has it; the checksum is checked the same either way.
#
#   scripts/fetch-makemkv-oss.sh internal/makemkv/install/pin.env
set -eu

pin=$1
case $pin in
*/*) ;;
*) pin=./$pin ;; # ". file" without a slash would search PATH
esac
. "$pin"

f="makemkv-oss-${MAKEMKV_VERSION}.tar.gz"
base=https://www.makemkv.com/download
curl -fsSL --proto '=https' -o "$f" "$base/$f" || {
	echo "$f is not in $base/ any more; trying $base/old/" >&2
	curl -fsSL --proto '=https' -o "$f" "$base/old/$f"
}
echo "${MAKEMKV_OSS_SHA256}  $f" | sha256sum -c - >&2
echo "$f"
