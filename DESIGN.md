# LandRemote Desktop Design System (`DESIGN.md`)

> Single source of truth for LandRemote's Windows Qt 6.8.3 / QML desktop client (`desktop/components/` and `desktop/qt/`).
> Visual language: **Apple Light Purity + Apple/Linear Dark Precision + Refined Klein Blue**, paired with **uncompromised Windows desktop ergonomics**.

---

## 1. Visual Philosophy & Atmosphere

LandRemote is a **high-frequency native Windows remote-control utility**. Its interface recedes behind the user's devices and live remote desktop—calm, razor-sharp, tactile, and immediately legible at 100%, 125%, 150%, and 200% DPI.

- **Task first, zero decorative heroes**: Foreground paired devices, live status, and one-click connect (`进入桌面` / `只读观察`). Never add marketing banners, decorative illustrations, or promotional copy.
- **Layered surfaces over card-in-card**: Build hierarchy through soft tonal separation (sidebar vs. main canvas vs. inset-grouped preference blocks) and subtle `1px` hairlines—never heavy dark borders or nested rounded cards.
- **Disciplined brand accent**: Refined Klein blue carries brand identity and primary action focus only. Neutrals carry 95% of the chrome. Semantic colors (online green, warning amber, danger red) appear strictly for real system state.
- **Windows ergonomics intact**: Preserve Win32 frameless resize/snap/titlebar hit-testing, top-right window controls (`—`, `□`, `×`), close-prompt semantics, and Windows Property Sheet button order (`确定` / `取消` / `应用`) with dirty-state protection.

---

## 2. Color System (`desktop/components/Theme.qml`)

All hex and RGBA tokens live exclusively in `Theme.qml` (and mirror in `desktop/qt/shell.cpp` for native tray menus). Feature views must never hardcode palette colors.

### 2.1 Light Mode (Apple Pure Neutrals)

| Role | Token | Value | Usage |
| :--- | :--- | :--- | :--- |
| Sidebar / App Canvas | `canvas` / `sidebar` | `#F5F5F7` | Left device list, settings navigation rail, secondary shell chrome |
| Primary Surface | `surface` | `#FFFFFF` | Main workspace canvas, settings detail pane, dialog body |
| Inset Grouped Surface | `inset` / `groupSurface` | `#F5F5F7` | macOS-style inset preference groups, file list panes, segmented track |
| Elevated Control | `controlSurface` | `#FFFFFF` | Segmented active thumb, text inputs, dropdown buttons |
| Hover Surface | `hoverSurface` | `#EBECEF` | List row hover, subtle button hover |
| Selected Row | `rowSelected` | `#E4E6EC` | Neutral selected row (sidebar / file list) |
| Pressed Surface | `pressedSurface` | `#DCDFE7` | Tactile press feedback |
| Subtle Hairline | `line` | `rgba(0, 0, 0, 0.08)` (`#14000000`) | Group separators, inset row dividers, structural splits |
| Control Border | `lineStrong` | `rgba(0, 0, 0, 0.14)` (`#24000000`) | Inputs, secondary buttons, popovers |
| Top Highlight | `topHighlight` | `rgba(255, 255, 255, 0.70)` (`#B3FFFFFF`) | Subtle 1px inner top rim on raised surfaces |
| Ambient Shadow | `shadowColor` | `rgba(0, 0, 0, 0.12)` (`#1F000000`) | Soft outer elevation for dialogs, popovers, control center |
| Primary Ink | `ink` | `#1D1D1F` | Headings, labels, active values |
| Secondary Ink | `secondary` | `#6E6E73` | Captions, hints, metadata, inactive icons |
| Muted Ink | `muted` | `#86868B` | Disabled labels, placeholders |
| Modal Scrim | `scrim` | `rgba(14, 17, 23, 0.34)` (`#570E1117`) | Modal backdrop |

### 2.2 Dark Mode (Apple Charcoal + Linear Layered Depth)

| Role | Token | Value | Usage |
| :--- | :--- | :--- | :--- |
| Deep Backdrop / Sidebar | `canvas` / `sidebar` | `#121315` | Left device list, settings navigation rail, app frame |
| Primary Surface | `surface` | `#1A1B1E` | Main workspace canvas, dialog body, viewer titlebar |
| Inset Grouped Surface | `inset` / `groupSurface` | `#222428` | Preference groups, file list panes, segmented track |
| Elevated Control | `controlSurface` | `#2B2E34` | Segmented active thumb, inputs, dropdown triggers |
| Hover Surface | `hoverSurface` | `#282B31` | Subtle row / icon hover |
| Selected Row | `rowSelected` | `#30343D` | Selected list row |
| Pressed Surface | `pressedSurface` | `#383D47` | Tactile press state |
| Subtle Hairline | `line` | `rgba(255, 255, 255, 0.08)` (`#14FFFFFF`) | Inset dividers, structural splits |
| Control Border | `lineStrong` | `rgba(255, 255, 255, 0.13)` (`#21FFFFFF`) | Inputs, secondary buttons, popovers |
| Top Rim Highlight | `topHighlight` | `rgba(255, 255, 255, 0.12)` (`#1FFFFFFF`) | Linear-style `1px` crisp top inner highlight on dialogs/popovers |
| Ambient Shadow | `shadowColor` | `rgba(0, 0, 0, 0.45)` (`#73000000`) | Deep ambient separation for floating overlays |
| Primary Ink | `ink` | `#F5F5F7` | Headings, primary labels |
| Secondary Ink | `secondary` | `#9A9FA8` | Metadata, hints, inactive icons |
| Muted Ink | `muted` | `#6F7580` | Disabled labels, placeholders |
| Modal Scrim | `scrim` | `rgba(5, 6, 8, 0.62)` (`#9E050608`) | Modal backdrop |

### 2.3 Refined Klein Blue Brand & Semantic States

- **Light Brand**: `primary #0038C2`, `hover #002EA3`, `pressed #002585`, `accent #1A56E8`, `accentText #0038C2`, `accentSoft #EBF1FF`, `tintBorder #C2D4FF`.
- **Dark Brand**: solid button fill `primary #3465E8` (**5.03:1** AA with white), `hover #3E6DF0` (**4.52:1** AA), `pressed #2954CC` (**6.15:1** AA); vibrant indicators `accent #4C7BFF` / `#6B93FF`, `accentText #8AB0FF`, `accentSoft #1C2744`, `tintBorder #324C8A`.
  - White `#FFFFFF` on `#3465E8` (dark) and `#0038C2` (light) meets WCAG AA (≥4.5:1) contrast across default, hover, and pressed states.
- **Semantics** (state-only):
  - **Online**: Light `#14804A` (`#EAF6EF` bg) · Dark `#46C987` (`#173026` bg)
  - **Warning**: Light `#B86B00` (`#FFF5E5` bg) · Dark `#F0B44C` (`#34291B` bg)
  - **Danger**: Light `#C92A38` (`#FDEEEF` bg) · Dark `#FF7B84` (`#3B2025` bg) · Solid `#D12F3D` / Pressed `#B12230`
- **Viewer Video Overlays (`StatusHud` / video canvas)**: Always dark translucent glass (`#E614161A` + `rgba(255,255,255,0.12)` hairline) so telemetry remains crisp over white documents and dark videos alike. Opacity is applied **once** on the HUD container—never double-stacked on text and background.

---

## 3. Typography & Embedded OFL Font Stack

LandRemote bundles 100% SIL OFL 1.1 fonts under `desktop/qt/fonts/` (loaded at startup via `QFontDatabase::addApplicationFont`, with clean system fallback):

- **Latin & UI numerals** use `Inter` (`Regular 400`, `Medium 500`, `SemiBold 600`). Enable tabular digits (`tnum`) for inline readouts, including clocks, percentages, rates and file sizes.
- **Simplified Chinese**: `Noto Sans CJK SC` (`Regular 400`, `Medium 500`, paired with `Microsoft YaHei UI` fallback if fonts dir is absent)
- **Technical text** uses `JetBrains Mono` (`Regular 400`, `Medium 500`) for HUD telemetry, paths, codes, endpoints, URLs, fingerprints, versions, hashes and logs.

### Type Scale

| Role | Token | Size (px) | Weight | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Caption / Status | `caption` | `12` | Normal (400) | Hints, status bar, secondary metadata |
| Compact Control | `compact` | `13` | Normal / Medium | Buttons, chips, table/file rows, tabs |
| Body / Row Label | `body` | `14` | Normal / Medium | Standard preference labels, dialog copy |
| Section / Dialog Title | `title` | `17` | DemiBold (600) | Modal headers, device workspace section |
| Device Heading | `heading` | `20` | DemiBold (600) | Selected device name in workbench header |

---

## 4. Geometry, Spacing & Tactile Controls

### 4.1 Radius Discipline (Zero Pill Spam)
- Small controls / inner pills: `smallRadius: 5`
- Standard buttons / inputs / list rows / segmented tracks: `radius: 7`
- Inset grouped sections / popovers / menus: `cardRadius: 10`
- Modals / dialogs / control center: `largeRadius: 12`
- Full pills (`height / 2`): strictly reserved for `KleinSwitch` tracks, status dots, and compact micro-badges.

### 4.2 Target Heights
- Main workbench title bar: `40px`
- Remote viewer non-fullscreen title bar: `36px`
- Bottom status bar: `30px` (expands cleanly when inbound control is active)
- Sidebar device rows: `50px` (left `3px` Klein-blue rounded indicator bar when selected)
- Preference / settings rows inside Inset Grouped blocks: `42px` (with `14px` horizontal padding and `1px` inset hairline dividers between rows)

### 4.3 Apple-Tactile Primitives (`desktop/components/`)
1. **`KleinSegmented`**: Unified segmented control with a soft inset track (`Theme.segmentedTrack`), elevated rounded thumb (`Theme.segmentedThumb` with a subtle border and `Theme.accentText` label), and smooth `120ms` `OutCubic` sliding pill indicator. Replaces scattered multi-button option clusters in Settings and Media preferences.
2. **`KleinGroup`**: macOS System Settings-style Inset Grouped container (`Theme.groupSurface`, `cardRadius: 10`, subtle `1px` hairline border, optional uppercase/muted section header above and muted caption below) for clean grouping without card-in-card clutter.
3. **`KleinSwitch`**: Solid soft neutral track (`38×22px`) turning refined Klein blue when checked, pure white `18px` circular knob with subtle rim/shadow and crisp `120ms` travel.
4. **`KleinSlider`**: Refined `4px` rounded track with Klein-blue active fill, pure white `16px` circular knob with soft border/shadow and crisp hover/press scale.
5. **`KleinDialog`**: Floating elevation (`shadowColor` halo + `1px` dark-mode `topHighlight` rim + `1px` subtle outer stroke), clean padding, zero heavy outlines.
6. **`ViewButton`**: Disciplined variants (`primary`, `secondary`, `quiet`, `danger`, `quiet-danger`) with distinct default/hover/pressed/focus/disabled states and `≤110ms` immediate feedback.
7. **`StatusBadge`**: Crisp `6px` dot + clean label (optional soft pill when acting as a standalone state indicator), never full-width boxed capsules.
8. **`UtilityIcon` (Unified 1.5px SF-Style Vector Icons)**: Rounded-cap, rounded-join `1.5px` stroke SVG/vector glyph set covering workbench chrome, settings navigation (`general`, `update`, `network`, `diagnostics`), file manager (`computer`, `home`, `folder`, `file`, `upload`, `download`, `refresh`, `plus`, `search`, `back`, `more`), and viewer controls (`display`, `audio`, `clipboard`, `lock`, `fullscreen`, `close`, `shield`). Crisp at 100% / 125% / 150% / 200% DPI.

### 4.4 Signature Motion & Latency Rules
- High-frequency interactions (device switch, connect, switch/segmented toggle, file navigation, viewer input): crisp `≤120ms`, zero staggered list fly-ins or bouncy springs.
- **Preserved Brand Craft**:
  - Theme toggle circular reveal + celestial sun/moon/stars animation (`ThemeToggleButton.qml` + `theme_reveal_overlay.*`).
  - Refresh button smooth rotation + upright settle animation.

---

## 5. View Blueprints

1. **Main Workbench (`Main.qml` + `DeviceWorkspace.qml`)**:
   - `40px` frameless titlebar: brand mark + `LandRemote` left; theme toggle, `+` pair icon/action, `设置` button, Win32 window controls right.
   - Resizable dual-pane (`~208px` sidebar default, collapses cleanly `<720px` so `540px` minimum width never cramps):
     - Sidebar: `我的设备` + inline refresh icon + `+` pair trigger + compact `50px` device rows with `3px` Klein-blue active pill, status dot, and subtle secondary connection hint.
     - Right canvas: compact device header (device name `20px` DemiBold + status dot + metadata left; primary `进入桌面` + subtle `只读观察` + `文件管理` right), followed by macOS-style `KleinGroup` inset sections (`连接偏好`, `画质与音频` disclosure row) with indented `1px` dividers.
   - `30px` bottom status bar with subtle status dot + service state + share state; expands seamlessly into a high-visibility `InboundBanner` safety bar (`撤销键鼠` / `断开入站`) when controlled.
2. **Settings Dialog (`SettingsDialog.qml` + `UpdatePane.qml` + `SignalPane.qml` + `DiagPane.qml`)**:
   - Upgraded to **macOS System Settings dual-pane** (`~680×560`, responsive collapse on narrow windows): left `172px` sidebar (`Theme.sidebar`) with `1.5px` vector icons + labels (`常规与权限`, `检查更新`, `网络与信令`, `诊断日志`), right scrollable detail pane (`Theme.surface`) using `KleinGroup` inset sections and `KleinSegmented` controls.
   - Bottom footer retains Windows Property Sheet button order (`确定` / `取消` / `应用`) + unsaved-changes confirmation guard.
3. **File Manager Dialog (`FileManagerDialog.qml`)**:
   - Unified dual-pane local + remote Windows explorer (`此电脑` / `C:\` / `D:\` + `此电脑 · 主目录 · 桌面 · 下载 · 文档` quick chips on both sides), crisp vector folder/drive/file icons, tabular byte sizes/speeds (`Inter` with `tnum`), auto-refresh on upload/download completion, and refined transfer queue.
4. **Remote Viewer (`RemoteViewerWindow.qml`, `SessionControlCenter.qml`, `StatusHud.qml`)**:
   - Light/dark theme harmony on non-fullscreen `36px` titlebar (subtle hairline, refined status dot, `Inter` session clock with `tnum`, compact right-aligned tools).
   - `SessionControlCenter` (`368px` stable width) structured with `KleinGroup` inset sections, `KleinSegmented` selectors, and isolated destructive actions (`断开连接`).
   - `StatusHud` narrow, mouse-pass-through, `JetBrains Mono` telemetry, single-layer opacity.

---

## 6. Verification & Visual Critique Gate

Every UI iteration must pass:
1. All automated tests (`qt_components`, `qt_shell_*`, `qt_frameless_win`, `qt_viewer_*`).
2. Multi-state, multi-DPI screenshot matrix (`tools/ui-screenshot-matrix.ps1` / test harness):
   - Light & Dark modes
   - 0 devices, 1 device, 3+ devices, inbound-controlled state
   - Default (`960×640`), narrow (`560×600`), wide (`1280×800`)
   - `100%`, `125%`, `150%` DPI scale factors
   - Settings (all 4 panes), File Manager, Pair Device wizard, Media Prefs, Remote Viewer titlebar + Control Center + StatusHud (over bright and dark scenes)
3. Iterative Codex 5-dimension visual critique (first-impression craft, typographic alignment & spacing, surface depth & breathing room, cross-view consistency, contrast & high-DPI sharpness) until a full pass reports **zero P0/P1 defects**.
