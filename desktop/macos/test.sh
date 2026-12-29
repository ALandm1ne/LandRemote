#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/../.."
swiftc -warnings-as-errors -target arm64-apple-macos13.0 -typecheck desktop/macos/*.swift
go test -race ./cmd/landremote-mac ./internal/{input,inputwire,rendezvous,clientcore,viewerwire,media}
go vet ./cmd/landremote-mac
# The upstream command's general tests import Win32 named pipes on Darwin.
# Build the production files selected by Go plus the Mac-specific tests.
cd cmd/landremote
go test -race $(go list -f '{{join .GoFiles " "}}' .) viewer_darwin_test.go
