#!/usr/bin/env bash
# Run from the module root with the output path followed by go build flags.
set -euo pipefail
binary=$1
shift
if [[ "${GOOS:-$(go env GOOS)}" != darwin ]]; then
  exec go build "$@" -o "$binary" ./repogo
fi

# The external linker defaults to the build machine's macOS. Include the
# target in cgo's cache key too, so native objects follow the bundle minimum.
minimum=$(plutil -extract LSMinimumSystemVersion raw packaging/macos/Info.plist)
export MACOSX_DEPLOYMENT_TARGET="$minimum"
export CGO_CFLAGS="${CGO_CFLAGS:--O2 -g} -mmacosx-version-min=$minimum"
export CGO_LDFLAGS="${CGO_LDFLAGS:--O2 -g} -mmacosx-version-min=$minimum"

mkdir -p "$(dirname "$binary")"
staging=$(mktemp -d "$(dirname "$binary")/.host-build.XXXXXX")
trap 'rm -rf "$staging"' EXIT
go build "$@" -o "$staging/repogo" ./repogo
actual=$(otool -l "$staging/repogo" | awk '$1 == "minos" {print $2}')
if [[ "$actual" != "$minimum" ]]; then
  echo "Host targets macOS $actual, expected $minimum" >&2
  exit 1
fi
mv -f "$staging/repogo" "$binary"
