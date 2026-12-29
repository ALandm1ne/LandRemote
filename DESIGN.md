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
| Top Rim Highlight | `topHighlight` | `rgba(255, 255, 255, 0.12)` (`#1FFFFFFF`) | Use 30% of this alpha for the inner rim of a `KleinSurface` so the outer stroke stays distinct |
| Ambient Shadow | `shadowColor` | `rgba(0, 0, 0, 0.45)` (`#73000000`) | Deep ambient separation for floating overlays |
| Primary Ink | `ink` | `#F5F5F7` | Headings, primary labels |
| Secondary Ink | `secondary` | `#9A9FA8` | Metadata, hints, inactive icons |
| Muted Ink | `muted` | `#6F7580` | Disabled labels, placeholders |
| Modal Scrim | `scrim` | `rgba(0, 0, 0, 0.44)` (`#70000000`) | Keep the underlying workspace and inbound safety state legible |

### 2.3 Refined Klein Blue Brand & Semantic States

- **Light Brand**: `primary #0038C2`, `hover #002EA3`, `pressed #002585`, `accent #1A56E8`, `accentText #0038C2`, `accentSoft #EBF1FF`, `tintBorder #C2D4FF`.
- **Dark Brand**: solid button fill `primary #3465E8` (**5.03:1** AA with white), `hover #3E6DF0` (**4.52:1** AA), `pressed #2954CC` (**6.15:1** AA); vibrant indicators `accent #4C7BFF` / `#6B93FF`, `accentText #8AB0FF`, `accentSoft #1C2744`, `tintBorder #324C8A`.
  - White `#FFFFFF` on `#3465E8` (dark) and `#0038C2` (light) meets WCAG AA (≥4.5:1) contrast across default, hover, and pressed states.
- **Semantics** (state-only):
  - **Online**: Light `#14804A` (`#EAF6EF` bg) · Dark `#46C987` (`#173026` bg)
  - **Warning** uses `warning` for dots and icons only (Light `#B86B00`, Dark `#F0B44C`). Use `warningText` for copy and links (Light `#82490B`, Dark `#F5CD8C`). Keep ≥4.5:1 contrast on canvas, surface, group, control, hover, pressed and warning backgrounds (`#FFF5E5` / `#34291B`).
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

### 4.2 Layout tokens and target heights

All measurements are logical pixels. Use these `Theme` tokens for new layouts.

| Spacing | px | Control or dialog | px |
| --- | ---: | --- | ---: |
| `spaceXS` | 4 | `compactControlHeight` | 28 |
| `spaceSM` | 8 | `controlHeight` | 32 |
| `spaceMD` | 12 | `primaryActionHeight` | 34 |
| `spaceLG` | 16 | `rowHeight` | 42 |
| `spaceXL` | 20 | `dialogPadding` | 20 |
| `spaceXXL` | 24 | `dialogActionSpacing` | 8 |

Use `controlHeight` for aligned dialog actions and `primaryActionHeight` for the workbench’s main action row.

- Main workbench title bar: `40px`
- Remote viewer non-fullscreen title bar: `36px`
- Bottom status bar: `30px` (expands cleanly when inbound control is active)
- Sidebar device rows: `50px` (left `3px` Klein-blue rounded indicator bar when selected)
- Preference / settings rows inside Inset Grouped blocks: `42px` (with `14px` horizontal padding and `1px` inset hairline dividers between rows)

### 4.3 Apple-Tactile Primitives (`desktop/components/`)
- **`KleinFocusRing`** draws a 2px `focusRing` stroke with a 3px outward offset. Bind `focused` to the control’s `visualFocus`, or `activeFocus` for a text field. Match `cornerRadius` to the outlined shape. Reserve room for the ring at clipped edges.
- **`KleinCheckbox`** uses a 16×16 square with a 4px radius and vector checkmark. Use `text` and optional `description` for a suppression choice or independent option. The whole row toggles, with at least 28px of hit height. Give an unlabelled option an accessible name.
- **`KleinSwitch`** applies immediate on/off settings with a 38×22 track and 18px thumb. **`KleinSlider`** uses a 4px track and 16px thumb. Both share hover, press and disabled colors and knob feedback.
- **`KleinSegmented`** presents one choice per group with a 120ms sliding thumb. Left and Right move focus and emit `chosen(value)`, skipping disabled choices. The caller supplies `currentValue` and can set a contextual `Accessible.name`.
- **`KleinGroup.variant`** defaults to `grouped` with a subtle hairline. Use `plain` for a borderless inset fill and `transparent` for spacing alone in dialogs and popovers.
- **`KleinDialog.dialogRole`** supports `alert` for confirmations, `form` (default) for editing and `workspace` for larger tools. Their preferred widths are 420, 480 and 680px respectively, capped by the available window width. Alerts and forms use `dialogPadding`. Workspaces use `spaceLG`. Outside dismissal requires `allowOutsideDismiss`. Explicit `closePolicy` still takes precedence, including dirty-state guards. Supply a single implicit-height layout through `body` to scroll within `maximumHeight` while the header and footer stay in place. An explicit `contentItem` owns its own scrolling.
- **`KleinDialogActions`** goes in `footer`. Declare buttons in display order, right-aligned by default with `dialogActionSpacing`, a 72px minimum width and `controlHeight`. Set `balanced` for equal widths or provide a `leading` component for an auxiliary action.
- **`ViewButton.role`** supports `primary`, `secondary`, `quiet` and `destructive`. Reserve the red border and tint for destructive actions. Quiet actions gain a neutral surface on hover or press. Legacy `primary`, `selected`, `highlighted` and `variant` bindings remain supported, including `danger`, `quiet-danger`, `ghost` and `dark`. An explicit `variant` takes precedence over `role`.
- **`PlainLabel.textRole`** defaults to `body`. Use `caption` for metadata, `numeric` for tabular readouts and `mono` for technical strings. Keep peer and host text in `Text.PlainText`.
- **`KleinProgress`** uses `indeterminate` while preparing a transfer with unknown progress. Switch to the measured fraction once available.
- **`StatusBadge.mode`** defaults to `dot` with a 6px indicator and quiet text. Reserve `pill` for a standalone state. Use the `warning` or `danger` tone for problems. The existing `pill` boolean remains supported.
- **`UtilityIcon`** uses rounded, 1.5px vector strokes for navigation, file actions and viewer controls at 100%, 125%, 150% and 200% DPI.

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
2. **Settings Dialog (`SettingsDialog.qml` + `MediaInteractPane.qml` + `UpdatePane.qml` + `SignalPane.qml` + `DiagPane.qml`)**:
   - Upgraded to **macOS System Settings dual-pane** (`~680×560`, responsive collapse on narrow windows): left `172px` sidebar (`Theme.sidebar`) with `1.5px` vector icons + labels (`常规与权限`, `媒体与交互`, `检查更新`, `网络与信令`, `诊断日志`), right scrollable detail pane (`Theme.surface`) using `KleinGroup` inset sections and `KleinSegmented` controls.
   - Bottom footer retains Windows Property Sheet button order (`确定` / `取消` / `应用`) + unsaved-changes confirmation guard.
3. **File Manager Dialog (`FileManagerDialog.qml`)**:
   - Unified dual-pane local + remote Windows explorer (`此电脑` / `C:\` / `D:\` + `此电脑 · 主目录 · 桌面 · 下载 · 文档` quick chips on both sides), crisp vector folder/drive/file icons, tabular byte sizes/speeds (`Inter` with `tnum`), auto-refresh on upload/download completion, and a transfer queue.
   - `清空已完成` removes only `complete`, `skipped` and `cancelled` tasks. Failed tasks retain their checkpoints until the user resumes or chooses `放弃传输` for that row.
4. **Remote Viewer (`RemoteViewerWindow.qml`, `SessionControlCenter.qml`, `StatusHud.qml`)**:
   - Light/dark theme harmony on non-fullscreen `36px` titlebar (subtle hairline, refined status dot, `Inter` session clock with `tnum`, compact right-aligned tools).
   - `SessionControlCenter` (`368px` stable width) structured with `KleinGroup` inset sections, `KleinSegmented` selectors, and isolated destructive actions (`断开连接`).
   - Fullscreen hides the title bar. A passive hint shows the configured exit chord for 2.8 seconds or directs users to the native tray action `退出远控全屏` when disabled. Keep Esc available to remote applications.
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
   - Settings (all 5 panes), File Manager, Pair Device wizard, Media Prefs, Remote Viewer titlebar + Control Center + StatusHud (over bright and dark scenes)
3. Iterative Codex 5-dimension visual critique (first-impression craft, typographic alignment & spacing, surface depth & breathing room, cross-view consistency, contrast & high-DPI sharpness) until a full pass reports **zero P0/P1 defects**.
