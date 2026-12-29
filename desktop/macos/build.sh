#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${1:-build/macos}
mkdir -p "$out"
stage=$(mktemp -d "$out/build.XXXXXX")
trap 'rm -rf "$stage"' EXIT
app="$stage/LandRemote.app"
bin="$app/Contents/MacOS"
res="$app/Contents/Resources"
icons="$stage/LandRemote.iconset"
mkdir -p "$bin" "$res" "$icons"
cp desktop/macos/Info.plist "$app/Contents/"
cp desktop/macos/fixtures/probe*.hevc "$res/"
cp LICENSE NOTICE THIRD_PARTY_NOTICES.md "$res/"
for size in 16 32 128 256; do
    sips -z "$size" "$size" desktop/qt/ui/mark.png --out "$icons/icon_${size}x${size}.png" >/dev/null
done
cp "$icons/icon_32x32.png" "$icons/icon_16x16@2x.png"
cp "$icons/icon_256x256.png" "$icons/icon_128x128@2x.png"
iconutil -c icns "$icons" -o "$res/LandRemote.icns"
export MACOSX_DEPLOYMENT_TARGET=13.0
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$bin/pair-helper" ./cmd/landremote-mac
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$bin/viewer-helper" ./cmd/landremote
codesign --force --sign - "$bin/viewer-helper"
swiftc -O -parse-as-library -target arm64-apple-macos13.0 desktop/macos/Controller.swift desktop/macos/Video.swift desktop/macos/Viewer.swift -o "$bin/LandRemote"
codesign --force --sign - "$bin/pair-helper"
codesign --force --sign - "$app"
codesign --verify --strict --deep "$app"
if [ -e "$out/LandRemote.app" ]; then echo "Choose an unused output directory" >&2; exit 1; fi
mv "$app" "$out/"
