#!/bin/bash
set +x
set -euo pipefail
cd "$(dirname "$0")/../.."

flags=(-s -w)
if [[ -n "${LANDREMOTE_SIGNAL_URL:-}" ]]; then
    [[ "$LANDREMOTE_SIGNAL_URL" == wss://* ]]
    # Quote the entire -X assignment for Go's flag parser, including spaces.
    add_default() {
        local key="$1" value="$2"
        [[ -n "$value" ]] || return 0
        [[ "$value" != *[[:cntrl:]]* ]]
        if [[ "$value" != *"'"* ]]; then
            flags+=(-X "'main.$key=$value'")
        elif [[ "$value" != *'"'* ]]; then
            flags+=(-X "\"main.$key=$value\"")
        else
            echo "Cannot quote a build default containing both quote types" >&2
            exit 1
        fi
    }
    add_default defaultSignalURL "$LANDREMOTE_SIGNAL_URL"
    add_default defaultSignalCertPin "${LANDREMOTE_SIGNAL_CERT_PIN:-}"
    add_default defaultSignalToken "${LANDREMOTE_SIGNAL_TOKEN:-}"
fi
export -n LANDREMOTE_SIGNAL_URL LANDREMOTE_SIGNAL_CERT_PIN LANDREMOTE_SIGNAL_TOKEN

build_helper() {
    GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -mod=readonly -trimpath \
        -ldflags="${flags[*]}" -o "$bin/$1" "$2"
}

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
build_helpers() {
    build_helper pair-helper ./cmd/landremote-mac &&
        build_helper viewer-helper ./cmd/landremote
}
if [[ -n "${LANDREMOTE_SIGNAL_URL:-}" ]]; then
    build_helpers >/dev/null 2>&1 || { echo "Helper build failed with embedded defaults" >&2; exit 1; }
else
    build_helpers
fi
codesign --force --sign - "$bin/viewer-helper"
swiftc -O -parse-as-library -target arm64-apple-macos13.0 desktop/macos/Controller.swift desktop/macos/Video.swift desktop/macos/Viewer.swift -o "$bin/LandRemote"
codesign --force --sign - "$bin/pair-helper"
codesign --force --sign - "$app"
codesign --verify --strict --deep "$app"
if [ -e "$out/LandRemote.app" ]; then echo "Choose an unused output directory" >&2; exit 1; fi
mv "$app" "$out/"
