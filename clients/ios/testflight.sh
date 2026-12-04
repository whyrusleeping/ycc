#!/usr/bin/env bash
# Build the committed iOS app (HEAD) on a build Mac and upload it to TestFlight.
# See README.md, "Building the iOS app".
#
#   clients/ios/testflight.sh
#
# Settings come from the environment or, if present, from the private file
# ${YCC_TESTFLIGHT_ENV:-~/.config/ycc/testflight.env} (shell syntax):
#   TEAM_ID        Apple Developer team ID                      (required)
#   ASC_KEY_ID     App Store Connect API key ID (Admin role)    (required)
#   ASC_ISSUER_ID  App Store Connect API issuer ID              (required)
#   MAC            ssh host of the build Mac (Xcode, xcodegen)  (default: mac)
#   CI_KEYCHAIN    signing keychain name on the Mac             (default: ycc-ci)
# The API key must be on the Mac at ~/.appstoreconnect/private_keys/AuthKey_$ASC_KEY_ID.p8.
set -euo pipefail
cd "$(dirname "$0")/../.."

CONF=${YCC_TESTFLIGHT_ENV:-$HOME/.config/ycc/testflight.env}
# shellcheck disable=SC1090
[ -f "$CONF" ] && . "$CONF"
: "${TEAM_ID:?set TEAM_ID in the environment or $CONF}"
: "${ASC_KEY_ID:?set ASC_KEY_ID in the environment or $CONF}"
: "${ASC_ISSUER_ID:?set ASC_ISSUER_ID in the environment or $CONF}"
MAC=${MAC:-mac}
CI_KEYCHAIN=${CI_KEYCHAIN:-ycc-ci}

git diff --quiet HEAD -- clients/ios 2>/dev/null ||
  echo "warning: uncommitted changes in clients/ios are not shipped; building HEAD" >&2
echo "==> building $(git rev-parse --short HEAD) on $MAC"
git archive --format=tar HEAD clients/ios |
  ssh "$MAC" 'rm -rf ~/ycc-build-testflight && mkdir -p ~/ycc-build-testflight && tar -x -C ~/ycc-build-testflight'

ssh "$MAC" TEAM_ID="$TEAM_ID" ASC_KEY_ID="$ASC_KEY_ID" ASC_ISSUER_ID="$ASC_ISSUER_ID" \
  CI_KEYCHAIN="$CI_KEYCHAIN" 'bash -s' <<'REMOTE'
set -euo pipefail
W=~/ycc-build-testflight
cd "$W/clients/ios"
/opt/homebrew/bin/xcodegen --quiet

AUTH=(-allowProvisioningUpdates
  -authenticationKeyPath ~/.appstoreconnect/private_keys/AuthKey_$ASC_KEY_ID.p8
  -authenticationKeyID "$ASC_KEY_ID" -authenticationKeyIssuerID "$ASC_ISSUER_ID")

# Over SSH the login keychain is locked, so signing keys live in a separate
# keychain whose password is in a file. It is the default keychain only while
# archiving, so a development key Xcode creates is stored there.
KC=~/Library/Keychains/$CI_KEYCHAIN.keychain-db
PWF=~/.appstoreconnect/ci-keychain-password
if [ ! -f "$KC" ]; then
  (umask 077; [ -f "$PWF" ] || openssl rand -hex 24 > "$PWF")
  security create-keychain -p "$(cat "$PWF")" "$KC"
  security set-keychain-settings "$KC"  # no auto-lock
  security list-keychains -d user -s $(security list-keychains -d user | tr -d '"') "$KC"
fi
security unlock-keychain -p "$(cat "$PWF")" "$KC"
OLD_DEFAULT=$(security default-keychain -d user | tr -d ' "')
trap 'security default-keychain -d user -s "$OLD_DEFAULT"' EXIT
security default-keychain -d user -s "$KC"

echo "==> archiving (log: $W/archive.log)"
xcodebuild archive -project Ycc.xcodeproj -scheme Ycc -configuration Release \
  -destination generic/platform=iOS -archivePath "$W/Ycc.xcarchive" "${AUTH[@]}" \
  DEVELOPMENT_TEAM="$TEAM_ID" \
  > "$W/archive.log" 2>&1 || { grep -E 'error:' "$W/archive.log" | sort -u >&2; exit 1; }
security default-keychain -d user -s "$OLD_DEFAULT"

# Distribution signing uses a cloud-managed certificate; Xcode sets the build
# number to the next free one on upload.
cat > "$W/ExportOptions.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>method</key><string>app-store-connect</string>
  <key>destination</key><string>upload</string>
  <key>teamID</key><string>$TEAM_ID</string>
  <key>signingStyle</key><string>automatic</string>
</dict></plist>
EOF
echo "==> uploading (log: $W/export.log)"
xcodebuild -exportArchive -archivePath "$W/Ycc.xcarchive" -exportOptionsPlist "$W/ExportOptions.plist" \
  -exportPath "$W/export" "${AUTH[@]}" \
  > "$W/export.log" 2>&1 || { grep -E 'error' "$W/export.log" | sort -u >&2; exit 1; }
grep -E 'Upload succeeded|EXPORT SUCCEEDED' "$W/export.log"
REMOTE
echo "==> uploaded; App Store Connect processes the build before it appears in TestFlight"
