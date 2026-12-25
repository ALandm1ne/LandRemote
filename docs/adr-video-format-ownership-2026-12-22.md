# ADR · 视频格式归属与协商边界

**状态**　已采纳（2026-12-22，作为 Batch 3 HEVC / 4:4:4 / HDR 开工前提）

## 背景

在 `main@95c6f27`，[当时的媒体偏好](../cmd/landremote/media_prefs.go)的五项设置为视频码率、帧率上限、编码器模式、音频码率和音频抖动模式。存储另含可选的 `audioOutputDeviceId`，没有 `codec`。其中 `encoderMode` 表示硬件优先或软件编码，无法表达目标编解码格式。

[跨平台偏好](../internal/prefs/prefs.go)已有 `"auto"`、`"h264"`、`"hevc"`、`"av1"` 以及 `Chroma444`、`HDR`。[Windows 能力原型](../internal/winmedia/capabilities.go)使用 `"H264"`、`"HEVC"`、`"AV1"`，同时定义 `VideoPreferences` 和 `NegotiateBestVideoProfile`。[查看器管道](../cmd/landremote/qt_viewer_pipe.go)给 HUD 写入固定的 `"H.264"` 和 `"UDP LAN"`，[MediaPrefsEditor.qml](../desktop/qt/ui/MediaPrefsEditor.qml) 也写死了 H.264 选项和级别说明。新格式接入前必须明确谁能决定本代实际格式。

## 决策（三层职责冻结）

### 1. 平台能力层只探测本地硬件事实

`internal/winmedia` 及未来平台适配器分别报告硬件编码与解码支持、各方向的格式矩阵（NV12 / P010 / YUV444）、色彩空间和显示器 HDR 能力及当前启用状态。每个模式单独验证，不能由 P010 与 YUV444 两项支持推导出 10-bit 4:4:4。

平台包不长期持有跨平台协商策略或用户偏好结构。Batch 3 接线时把 `NegotiateBestVideoProfile` 的策略移至平台中立的会话或协议层，平台探测保留在原处。

### 2. 会话层求两端交集并确定唯一格式

由 [paired_video.go](../cmd/landremote/paired_video.go) 编排，后续可迁至 `internal/session`。[rendezvous 签名信封](../internal/rendezvous/envelope.go)承载以下约定。

1. 主控在签名 Hello 中声明本地解码能力和用户意图。
2. 宿主与本地采集、编码能力求交，在签名 Ready 中选定本代 `epoch` 的唯一 `VideoFormat`，再用签名 Offer/Answer 确认一致性。格式变化须重新协商。
3. [视频传输](../cmd/landremote/video.go)、`qt_viewer_pipe` 的 `VideoConfig` 和 HUD 格式遥测均取自该结果。移除硬编码的 `"H.264"`，编辑器区分用户请求与实际生效值。传输路径标签另取已验证路径，不能从视频格式推断 `"UDP LAN"`。

### 3. 偏好层使用统一词汇与唯一权威存储

偏好序列化与跨语言 JSON 统一使用小写 `"auto"`、`"h264"`、`"hevc"`、`"av1"`。`"auto"` 只表达选择意图。Windows 适配器在边界映射现有大写标识，或直接统一为小写。

[internal/prefs](../internal/prefs/) 已接入运行路径，`<stateDir>/prefs.json` 是跨平台会话偏好的唯一权威存储。[存储适配器](../cmd/landremote/prefs_store.go) 在首次写入时通过 [legacy.go](../internal/prefs/legacy.go) 导入旧设备设置与全局音频，保留旧设备文件且停止写入。`controller-ui.json` 仅保存桌面外壳状态。

v1 媒体编辑只更新已有接口对应的字段，保留 `codec`、`chroma444`、`hdr` 和 `qualityPreset`。保存这些意图不会启用新格式或改变现有 JSONL、Viewer Pipe 与 CLI 契约。协商结果不能覆盖用户原始偏好。

## 兼容性与回退

未协商 `video_v2` 的旧对端一律回退到 H.264 8-bit 4:2:0 SDR。控制模式还须验证新格式的帧呈现凭据（[SEI](../internal/winmedia/sei.go) / Metadata OBU）与当前代次、实际呈现帧的绑定。验证未通过时不得升格到新格式，不能用解码成功或旧代回执续授输入权限。

## 退出 / 复审条件

Batch 3 完成 HEVC 与 4:4:4 接线并通过双机验收后复审本 ADR。核对两端格式、Viewer Pipe、HUD 与呈现授权的一致性，确认旧端回退，再移除 `winmedia` 中的过渡性协商函数。
