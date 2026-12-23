#!/usr/bin/env bash
# The macOS installer for RepoGo Mic: a signed package that puts an
# already signed RepoGoMic.driver where Core Audio loads drivers from.
# Installing it asks for the password in macOS's own Installer, which an
# administrator script can't do without a warning that Apple can't verify it.
#
#   scripts/build-mic-installer.sh <RepoGoMic.driver> <out.pkg> [Developer ID Installer identity]
#
# Without an identity the package is unsigned, for a development build. With
# NOTARY_APPLE_ID, NOTARY_PASSWORD and NOTARY_TEAM_ID set it's notarized and
# stapled, so it opens without asking Apple.
set -euo pipefail
driver=$1 out=$2 identity=${3:-}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
version=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$driver/Contents/Info.plist")

mkdir -p "$work/root" "$work/scripts"
ditto --norsrc --noextattr "$driver" "$work/root/RepoGoMic.driver"
# Core Audio only looks for drivers as it starts, and launchd starts it again.
cat > "$work/scripts/postinstall" <<'SCRIPT'
#!/bin/sh
/usr/bin/killall coreaudiod 2>/dev/null
exit 0
SCRIPT
chmod 755 "$work/scripts/postinstall"

pkgbuild --quiet --root "$work/root" --scripts "$work/scripts" \
  --identifier app.repogo.mic.pkg --version "$version" --ownership recommended \
  --install-location /Library/Audio/Plug-Ins/HAL "$work/mic.pkg"

cat > "$work/distribution.xml" <<XML
<?xml version="1.0" encoding="utf-8"?>
<installer-gui-script minSpecVersion="2">
  <title>RepoGo Mic</title>
  <options customize="never" require-scripts="false" hostArchitectures="arm64,x86_64"/>
  <domains enable_localSystem="true" enable_anywhere="false" enable_currentUserHome="false"/>
  <choices-outline><line choice="mic"/></choices-outline>
  <choice id="mic" title="RepoGo Mic"><pkg-ref id="app.repogo.mic.pkg"/></choice>
  <pkg-ref id="app.repogo.mic.pkg" version="$version">mic.pkg</pkg-ref>
</installer-gui-script>
XML
sign=()
[ -z "$identity" ] || sign=(--timestamp --sign "$identity")
productbuild --quiet --distribution "$work/distribution.xml" --package-path "$work" ${sign[@]+"${sign[@]}"} "$out"
[ -n "$identity" ] || exit 0
pkgutil --check-signature "$out" >/dev/null

[ -n "${NOTARY_APPLE_ID:-}" ] || exit 0
status=$(xcrun notarytool submit "$out" --apple-id "$NOTARY_APPLE_ID" --password "$NOTARY_PASSWORD" --team-id "$NOTARY_TEAM_ID" \
  --wait --output-format json | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])')
[ "$status" = Accepted ] || { echo "RepoGo Mic installer: notarization $status" >&2; exit 1; }
xcrun stapler staple -q "$out"
spctl --assess --type install "$out"
