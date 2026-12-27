# LandRemote Android controller

This arm64 viewer targets Android 35 and runs on API 26 or later. It uses a single secure SurfaceView, a hardware H.264 decoder and a local read-only gate. Remote input, automatic reconnect and cellular fallback remain disabled.

## Pair and view

Rebuild the AAR from the current `mobile/controller` package. The bound app uses `Controller.newClientWithSecrets` for device management and viewing. The unbound build keeps Connect disabled and never provisions a controller.

1. Unlock the device. Go can provision an identity on first use in the app's no-backup directory. AndroidKeyStore holds the AES-256 master key. The `keystore_vault/` directory contains authenticated AES-GCM ciphertext for the identity seed and signal tokens. Go stores public peer records, server settings and an opaque token reference alongside the vault. On `store_locked`, unlock and retry. Keep the existing data intact if the master key is unavailable.
2. Enter a `wss://` server and optionally a SHA-256 certificate pin. Enter a token only in the masked field. Saving an empty token clears the configured credential.
3. On Wi-Fi, choose **Pair Device** and enter the host's code. An optional hint can specify the host's full 64-character lowercase hexadecimal ID or a one-time direct `host:port`. A direct pairing address does not configure a permanent signal server.
4. Compare all six SAS digits with the host before connecting. Go saves the peer when pairing succeeds. If the digits differ or you missed the comparison, revoke the peer and pair again.
5. Identify the computer by its name and ID prefix. Use **Rename** to change its local label, **Read-only connect** to view it or **Revoke** to block it. These actions use the full device ID.

The vault checks the user and keyguard lock state on every platform version. On API 28 and later, new master keys also request `setUnlockedDeviceRequired(true)`. API 26–27 rely on the app's lock checks.

## Build on a provisioned machine

Use JDK 17, Gradle 8.9, Android SDK platform 35, a compatible NDK and an initialized gomobile/gobind matching the repository's Go toolchain. The project pins AGP 8.7.3 and Kotlin 2.0.21. Use the system Gradle executable. For offline builds provision the plugin and dependency caches first.

From the repository root in PowerShell, build the real Android binding and select it explicitly.

```powershell
New-Item -ItemType Directory -Force mobile/android/build | Out-Null
gomobile bind -target=android/arm64 -androidapi 26 -o mobile/android/build/controller.aar ./mobile/controller
if ($LASTEXITCODE -ne 0) { throw 'gomobile bind failed' }
Set-Location mobile/android
gradle --offline -PcontrollerAar=build/controller.aar :app:assembleDebug :app:testDebugUnitTest :app:assembleDebugAndroidTest
```

The property accepts an absolute path or a path relative to `mobile/android`. A missing explicit path fails configuration. The default also detects `build/controller.aar` when present. Without an AAR, Gradle selects the unbound source set. The same JVM tests and an offline UI with Connect disabled can be built independently of gomobile. Run from `mobile/android` on a provisioned build host.

```powershell
gradle :app:assembleDebug :app:testDebugUnitTest
```

Add `--offline` for a cache-only build. With an attached arm64 test device, run the instrumentation separately.

```powershell
gradle --offline -PcontrollerAar=build/controller.aar :app:connectedDebugAndroidTest
```

Keep AAR, APK, caches, keystore material, and local SDK paths out of source control. Rebuild the AAR after cleaning the root build directory.

## What to verify

Run `node mobile/android/verify.mjs` from the repository root with Node 20+ and PowerShell. The script reads source files and Git status without updating the index. It expects a clean starting worktree outside this project and the concurrent `mobile/ios` tree. It checks the file inventory, UTF-8 and LF, Kotlin delimiters, manifest XML, Go tags, all 13 request shapes including the two read-only input probes, peer and pairing replies, `NewClientWithSecrets`, the four `SecretStore` methods, LE offsets and the mobile golden AU. It also replays all viewport samples with an independent formula.

These are static checks. The JVM tests exercise the command flows and vault encryption with a test key and simulated lock state. Gradle resolves the shared viewport, viewer and Unicode fixtures directly from `testdata`. On a bound device, verify AndroidKeyStore lock behavior, the same controller ID after restart, token rotation, SAS comparison, read-only playback and rejection after revocation. Keep credentials and codes out of test reports.

- Kind 31 is M1's complete identity-first AU2 frame. Only its envelope is shared with the desktop corpus. The callback copies before returning. Overload tells Go to drop to IDR and request recovery.
- The decoder reserves a hardware component before ACK. M1 sends the first IDR only after ACK. Its Annex-B SPS and PPS become separate codec-specific buffers. The decoder strips them from the picture and joins output to render callbacks via a 64-entry synthetic PTS table. Only kinds 32 and 33 go back to Go. API 26–28 requires an explicit vendor component allowlist. API 29+ checks the hardware flags. No software fallback is used.
- Gate freshness starts at the monotonic native arrival. Go independently checks its earlier receive time. A redraw cannot renew either clock. At 500 ms the frame is stale. At 1.5 s the generation expires. Local pause, focus loss, lock, PiP, surface loss or changed path revokes the view before asynchronous shutdown. The under-10-ms local target requires measurement.
- Wi-Fi is pinned for the single-client process through disconnect and the idle check. An unconfirmed shutdown blocks new attempts until process restart. Metered Wi-Fi stays at 30 fps. Unmetered Wi-Fi can offer 60 after 60 stable seconds at none/light thermal status with power saving off. Severe heat pauses viewing. Android 26–28 lacks per-UID blocked callbacks and thermal status. Per-socket enforcement and actual path evidence require the Go transport and device captures.
- Touch, hardware keyboard and local IME components are isolated from transport. The read-only screen never mounts the editor. Only the explicit Send action can freeze a draft. The preflight uses platform Unicode categories plus Go's supplemental ranges. Older devices may reject newer characters. M1 supplies neither a verified foreground challenge nor an input grant.
- `SurfaceProofTest` includes a synthetic gray IDR hardware smoke test. It skips when the hardware probe fails. Callback, crop, visibility and window traversal checks cannot attest exact physical scanout. Only the read-only Present2 receipt is implemented.

## Real-device release gates

**P0-25-01..11 remain open.** Follow phase2c batch 3 §2.1. Record device, SoC, OS, refresh rate, controller and host builds, evidence and skips. Emulator or JVM results cannot sign off these gates.

| Gates | Evidence still required |
| --- | --- |
| 01, 02 | Arm64 API 26–28, 29–33, 34 and 35+, Qualcomm and MediaTek, 60/120 Hz. Compare external markers to AU, PTS, crop and actual display through rotation, occlusion, lock and reordered callbacks. |
| 03, 04, 06 | Gesture and geometry matrix, physical keyboards, multilingual composing and cancellation, approved test target and short writes. Active-input paths remain disabled. |
| 05, 09, 10 | Denial, replay, overflow and restart cases. Measure local fence and host neutralization independently across focus loss, background, lock and process death. |
| 07 | Separate exclusive-display recovery and teardown trials. Exclusive display is outside this viewer. |
| 08 | NET-01…14 and EXP-D02, including Wi-Fi loss and cellular denial. Capture traffic on every interface and verify complete retirement before reconnecting. |
| 11 | Per-FPS power, thermal, frame age, drops, recovery and background decoding traces, plus UX-01…08. |
