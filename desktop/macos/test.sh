#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/../.."
swiftc -warnings-as-errors -target arm64-apple-macos13.0 -typecheck desktop/macos/*.swift
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
swiftc -parse-as-library -D MAC_CONTROLLER_TESTS -target arm64-apple-macos13.0 desktop/macos/*.swift desktop/macos/tests/Regression.swift -o "$tmp/check"
cat > "$tmp/viewer-helper" <<'SH'
#!/bin/sh
set -eu
if [ "$1" = assist-control ] || [ "$1" = assist-watch ]; then
    test "$#" = 4 && test "$2" = 976035642 && test "$4" = h264 || exit 2
    IFS= read -r request
    case "$request" in
        *'"code":"ABCD2345"'*) echo 'viewer: assist_auth' >&2 ;;
        *) exit 2 ;;
    esac
    exit 1
fi
test "$1" = watch
dd bs=1 count=64 of=/dev/null 2>/dev/null
dd if=/dev/zero bs=65536 count=16 >&2
echo 'viewer: busy' >&2
SH
chmod +x "$tmp/viewer-helper"
"$tmp/check"
go test -race ./internal/peerstate ./cmd/landremote-mac ./internal/{input,inputwire,rendezvous,clientcore,viewerwire,media}
go vet ./cmd/landremote-mac
# The upstream command's general tests import Win32 named pipes on Darwin.
# Build the production files selected by Go plus the Mac-specific tests.
cd cmd/landremote
go test -race $(go list -f '{{join .GoFiles " "}}' .) viewer_darwin_test.go lan_recovery_darwin_test.go
