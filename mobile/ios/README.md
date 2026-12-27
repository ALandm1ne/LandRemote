# LandRemote for iPad and iPhone

The application targets iOS and iPadOS 16 or later, with an arm64 device build and a Swift 5.9 portable package. Use Xcode 16 or later. The project has a shared `LandRemote` scheme, a `LandRemoteCore` static library and a hostless `LandRemoteCoreTests` bundle.

## Pair and view

Rebuild `Controller.xcframework` from the current `mobile/controller` package. Both the device list and the viewer use `ControllerNewClientWithSecrets`. A UI-only build has no native pairing or streaming.

1. On the first unlocked launch, Go can provision a controller identity when it opens a fresh store. The Keychain keeps the seed and signal tokens in non-synchronizing, device-only items accessible while unlocked. Application Support holds the peer list, server settings and opaque token reference. On `store_locked`, unlock and retry with the same data. A missing key for an existing identity also blocks access.
2. Configure a `wss://` server, optionally adding a SHA-256 certificate pin and a token. Use the masked field for the token. Saving with an empty token clears the configured credential. Leave the profile ID empty unless a profile is already provisioned.
3. Choose **Pair Device** and enter the host's code. The optional host hint accepts a full 64-character lowercase hexadecimal host ID or a one-time direct `host:port`. A direct pairing address does not configure a permanent signal server.
4. Compare all six SAS digits with the host before connecting. Go saves the peer when pairing succeeds. If the digits differ or you missed the comparison, revoke the peer and pair again.
5. Identify the computer by its name and ID prefix. Use the pencil to rename it locally, **Connect read-only** to view it or **Revoke** to block it. These actions use the full device ID.

## Viewer behavior

- The Swift proxy copies borrowed Annex-B bytes synchronously. Two pending AUs share a 4 MiB allowance and there are at most four outstanding frame callbacks. An overload returns 1 to M1, which drops the reference chain and coalesces PLI until an IDR. The bridge converts compressed NALs to AVCC. Decoded NV12 planes stay in IOSurface-backed storage until GPU completion.
- **Hardware enforcement requires iOS 17 or later.** The iOS 16 shell declines playback because the required VideoToolbox hardware selection and verification keys are unavailable. No software decoder is selected. The preflight creates a High 4.2 hardware session with the M1 1080p parameter sets. The offer caps visible size at 1920 × 1080 and memory at 64 MiB. Level 5.2, DPB 16 and 16 references are product ceilings. Preflight does not certify every combination. The real SPS/PPS, clean aperture, hardware flag, output format and range must also pass the stream checks.
- The config acknowledgement permits delivery of the first IDR. A receipt uses both Metal callbacks, the current window and a one-use token. Receipt times echo the original signed values. Only local monotonic time measures age. M1 retains the original Go arrival and proof. Resize retires drawing tickets. Scene loss immediately covers the window, revokes input and detaches the layer. VT and GPU draining run off the main thread.
- The viewer is **read-only**. The keyboard and pointer mappers have no send path. The local draft does not transmit text. Send stays disabled because M1 lacks target binding and input authorization. Done, unmark, dismissal and composition produce zero network bytes. No frame, draft, proof or session intent is saved.
- The app accepts only an unmetered Wi-Fi or wired path. Path changes close the current session. There is no automatic reconnect or cellular failover. `NWPathMonitor` cannot enforce a socket route. Per-socket path proof remains a Go platform responsibility. The default is 30 fps. A user preference allows 60 fps on the next connection after 60 seconds of stable nominal power and network conditions. A lower ceiling ends an incompatible session because M1 rejects live budget changes. Critical thermal state pauses viewing.

## Reproduce the Windows checks

From the worktree root, before creating build artifacts in this directory, run

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File mobile/ios/Verify.ps1
```

The script reads Git status without index refresh and excludes the concurrent Android tree. It checks all 13 Go request shapes, including the two read-only input probes, peer and pairing replies, `NewClientWithSecrets` and the four `SecretStore` methods. It also checks source encoding, delimiters, plist and scheme XML, project references, callback signatures, binary offsets, the Go AU2 golden bytes and fixture coverage. It independently computes the expected geometry results. These source checks cannot establish Swift or Metal compilation, display timing or device performance.

The generated Unicode 17.0.0 table keeps the editor precheck independent of the OS Unicode version. Regenerate only when reviewing a policy update against the matching Go toolchain, with `./mobile/ios/GenerateUnicodePolicy.ps1 -GoRoot (go env GOROOT)` in PowerShell. The Go data license is included in `UnicodePolicy.swift`.

## Portable tests

Run in a checkout containing the repository's `testdata` directory. SwiftPM builds only Foundation code and reads the original fixtures relative to the test source files. The Xcode test bundle copies the same three JSON files as resources. The tests exercise the management codecs and use an in-memory store behind the shared secret bridge. A signed device run is needed for actual Keychain lock behavior.

```sh
swift test --package-path mobile/ios
```

## Bind and build on macOS

Use the Go version specified by the root module and an initialized gomobile installation. Install `gomobile` and `gobind` from the same revision. This example reads that pinned revision from the installed executable. If the tool is a local development build, supply its module version in `MOBILE_VERSION`. The frozen module does not declare the generator dependency. Stage a temporary Go module so dependency resolution leaves the working tree intact.

Run from the repository root in a fresh shell with Xcode selected.

```sh
set -eu
out="$(mktemp -d "${TMPDIR:-/tmp}/landremote-ios.XXXXXX")"
export GOWORK=off
command -v gomobile
command -v gobind
version="${MOBILE_VERSION:-$(go version -m "$(command -v gomobile)" | awk '$1=="mod" && $2=="golang.org/x/mobile" {print $3}')}"
test -n "$version" && test "$version" != '(devel)' || exit 1
mkdir -p "$out/src/mobile"
cp go.mod go.sum "$out/src/"
cp -R internal "$out/src/"
cp -R mobile/controller "$out/src/mobile/"
(
  cd "$out/src"
  go get "golang.org/x/mobile/bind@$version"
  gomobile bind -target=ios/arm64 -iosversion=16.0 -o "$out/Controller.xcframework" ./mobile/controller
)
test -f "$out/Controller.xcframework/ios-arm64/Controller.framework/Modules/module.modulemap"
xcodebuild -project mobile/ios/LandRemote.xcodeproj -scheme LandRemote \
  -configuration Debug -sdk iphoneos -destination 'generic/platform=iOS' \
  -derivedDataPath "$out/DerivedData" ARCHS=arm64 CODE_SIGNING_ALLOWED=NO \
  CONTROLLER_FRAMEWORK_DIR="$out" SWIFT_ACTIVE_COMPILATION_CONDITIONS='DEBUG REQUIRE_CONTROLLER' build
```

`CONTROLLER_FRAMEWORK_DIR` is the parent of the XCFramework. The device search path selects its static `ios-arm64` framework and Swift imports the module. The build above fails if the module is missing. The simulator and UI-only builds can omit `REQUIRE_CONTROLLER` and use the unavailable port. They never fabricate remote frames.

Run hostless tests on an installed simulator, substituting a device name shown by `xcrun simctl list devices available` if needed.

```sh
xcodebuild -project mobile/ios/LandRemote.xcodeproj -scheme LandRemote \
  -configuration Debug -destination 'platform=iOS Simulator,name=iPhone 16' \
  -derivedDataPath "$out/Simulator" -only-testing:LandRemoteCoreTests test
```

For a signed device, select the development team and a provisioned application identifier in Xcode, set the same framework path, require the binary and use the LandRemote scheme. Check the generated `ControllerEventsProtocol`, `ControllerSecretStoreProtocol`, factory with error parameter and throwing instance methods. Pair a test host, lock and unlock the device, restart the app and confirm the same controller ID. Verify token rotation, SAS comparison, read-only playback and rejection after revocation without recording credentials or codes.

## Outstanding acceptance

P0-25-01 through P0-25-11 remain open. Xcode, Metal compilation, generated framework interoperability, XCTest and signed iPhone/iPad runs require an Apple runner. A successful simulator test cannot establish hardware decoding, secure storage behavior, or actual visible presentation. Real streaming requires a working signal route and a paired host.

| Gates | Evidence to collect |
| --- | --- |
| 01–02 | External frame markers, AU and PTS correlation, correct crop and color, out-of-order callbacks, occlusion, missing drawable, rotation, Stage Manager and Split View. Check explicit refusal on 16 and hardware-only playback on 17+. |
| 03–04, 06 | Physical keyboard, touch, trackpad and IME traces. Confirm no preedit traffic and keep input and text release gated on host tests. |
| 05, 09–10 | Measure local revocation against the under-10-ms target, generation invalidation, held modifiers, lock, background, abrupt termination and late callbacks. |
| 07–08 | Dedicated host display recovery and network path matrices, including interface-level observation of denied cellular traffic. These require additional host and transport capabilities. |
| 11 | Instruments traces of power, thermal changes, sustained frame age, drops, recovery and zero background decoding. |
