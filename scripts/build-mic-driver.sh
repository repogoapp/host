#!/usr/bin/env bash
# Build RepoGoMic.driver, the Core Audio plug-in behind `repogo voice`, for
# Apple silicon and Intel in one bundle, signed ad hoc for this Mac; the
# release workflow signs it again with RepoGo's Developer ID.
#
#   scripts/build-mic-driver.sh <out/RepoGoMic.driver> [version]
set -euo pipefail

out=$1
version=${2:-$(cat "$(dirname "$0")/../packaging/macos/RepoGoMic/VERSION")}
src="$(cd "$(dirname "$0")/.." && pwd)/packaging/macos/RepoGoMic"

rm -rf "$out"
mkdir -p "$out/Contents/MacOS"
clang -bundle -O2 -Wall -Werror -Wno-unused-parameter \
  -arch arm64 -arch x86_64 -mmacosx-version-min=11.0 \
  -framework CoreAudio -framework CoreFoundation \
  -o "$out/Contents/MacOS/RepoGoMic" "$src/RepoGoMic.c"
sed "s/{{VERSION}}/$version/g" "$src/Info.plist" > "$out/Contents/Info.plist"
plutil -lint "$out/Contents/Info.plist" >/dev/null
codesign --force --sign - "$out"
