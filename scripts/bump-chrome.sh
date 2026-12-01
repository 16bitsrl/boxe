#!/bin/bash
# Moves the Google Chrome of the image (image/Dockerfile) to the current
# stable. Chrome is pinned, so it no longer follows Google by itself: run
# this before every change that publishes a new boxeuntu, and commit the
# result with it. Google removes old versions, so a pin left behind for long
# stops building.
# Usage: scripts/bump-chrome.sh
set -euo pipefail
cd "$(dirname "$0")/.."
index=https://dl.google.com/linux/chrome/deb/dists/stable/main/binary-amd64/Packages
stanza=$(curl -fsSL "$index" | awk -v RS= '/^Package: google-chrome-stable\n/')
version=$(sed -n 's/^Version: //p' <<<"$stanza")
sha=$(sed -n 's/^SHA256: //p' <<<"$stanza")
[ -n "$version" ] && [ ${#sha} = 64 ] || { echo "could not read the current Chrome from $index" >&2; exit 1; }
old=$(grep -oE 'google-chrome-stable_[^_]+_amd64\.deb' image/Dockerfile | cut -d_ -f2)
if [ "$old" = "$version" ]; then
	echo "Chrome is current: $version"
	exit
fi
# The checksum is on the line before the address.
sed -i.bak -E "/^ADD --checksum=sha256:[0-9a-f]{64} \\\\$/{N;/google-chrome-stable_/s/sha256:[0-9a-f]{64}/sha256:$sha/;}
s/google-chrome-stable_[^_]+_amd64\\.deb/google-chrome-stable_${version}_amd64.deb/" image/Dockerfile
rm image/Dockerfile.bak
echo "Chrome $old -> $version"
