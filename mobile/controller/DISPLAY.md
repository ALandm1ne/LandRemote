# Wave 2 移动端超级屏接口

所有请求通过 `Client.Request(string)` 提交，每次传一个 JSON 对象。状态通过 `Events.OnState(string)` 返回。原有 `status` 和 `NewClientWithSecrets` 保持不变。下面的设备 ID 占位符需要替换成已确认配对的主机 ID。

## 连接前选择显示控制

默认关闭。仅为下一次桌面控制连接请求显示能力时，先调用第一行，再按原流程连接。只读连接不会使用或消耗这个选项。

```jsonl
{"command":"set_display_enabled","enabled":true}
{"command":"connect","peer":"<host-id>","read_only":false,"control_mode":"desktop"}
```

若要为某台主机保存选择，改用带 `peer_id` 的请求。同一设备取消授权或重新配对时会清除偏好。带 `peer_id` 的关闭操作同时清除已记住的自动进入模式。

```jsonl
{"command":"set_display_enabled","enabled":true,"peer_id":"<host-id>"}
{"command":"set_display_enabled","enabled":false,"peer_id":"<host-id>"}
```

协商显示能力本身不会切屏。主机未提供该能力时仍可使用普通桌面和输入。仅协商成功的连接会发送 `display_state` 事件。请等待 `available && sudovda_installed && !switching`，在原生 UI 中向用户说明物理输出会暂时停用，确认后再请求进入。

## 进入、调整和退出

```jsonl
{"command":"set_super_screen","enabled":true,"width":1260,"height":2800,"dpi":0,"orientation":"portrait","cutout_avoidance":false,"remember":true}
{"command":"set_super_screen","enabled":true,"width":1260,"height":2800,"dpi":150,"orientation":"follow","cutout_avoidance":true,"mobile_safe_area":{"left":0,"top":64,"right":0,"bottom":8}}
{"command":"set_super_screen","enabled":false}
{"command":"restore_display"}
```

- 启用时必须提供 `width`、`height`、`dpi` 和 `orientation`。尺寸为当前方向下的原生像素。横屏 `landscape` 要求宽 ≥ 高，竖屏 `portrait` 要求高 ≥ 宽。`follow` 原样使用尺寸，旋转时由 UI 重发新尺寸和边距。
- `cutout_avoidance` 默认关闭，使用全屏。可选 `mobile_safe_area` 必须包含四个非负整数，表示各边内缩像素。开启避让后才扣除边距，第二行得到 1260×2728。若已传入安全区尺寸，请省略边距，避免重复扣减。最终宽 ≥ 640、高 ≥ 480、长边 ≤ 3840、短边 ≤ 2160。
- `dpi` 是 Windows 缩放百分比。0 使用推荐值。可选固定值为 100、125、150、175、200、225、250、300、350、400、450、500，当前目标支持的子集见 `dpi_options`。
- `remember:true` 在主机确认成功后为该配对保存显示能力和模式，后续符合条件的连接会自动尝试一次。省略 `remember` 保留原先保存的模式。`remember:false`、关闭超级屏或恢复显示会在请求成功发出后清除自动进入模式，保留该设备的显示协商偏好。
- 首次进入发送 `display_super_screen_set`，激活后修改尺寸或缩放发送 `display_apply`。关闭发送 `display_super_screen_set`，恢复发送 `display_restore`。两种退出方式都会请求恢复物理输出。断开时主机也会执行恢复。

## 查询与事件

```json
{"command":"get_display_state"}
```

以下是一份示例响应。事件在同一顶层对象中额外带有 `"event":"display_state"`。未获得主机状态时查询仍返回 `ok:true`、`available:false`，未知数值为 0、列表为 `[]`、方向为 `follow`。

```json
{
  "ok": true,
  "available": true,
  "super_screen_active": true,
  "sudovda_installed": true,
  "current_width": 1260,
  "current_height": 2800,
  "current_hz": 60,
  "current_dpi": 125,
  "recommended_dpi": 125,
  "modes": [{"width": 1260, "height": 2800, "refresh_rates_hz": [60]}],
  "dpi_options": [100, 125, 150],
  "orientation": "portrait",
  "switching": false,
  "encoded_width": 972,
  "encoded_height": 2160,
  "user_pinned_dpi": 0,
  "cutout_avoidance": false,
  "mobile_safe_area": {"left": 0, "top": 0, "right": 0, "bottom": 0},
  "remembered": true
}
```

`current_*` 和方向取自主机实际显示模式。`encoded_*` 取自最近一次视频配置，可能晚于显示结果更新。`user_pinned_dpi` 为最近成功请求的固定值或 0。`remembered` 表示已保存自动进入模式。按现有 `frame_geometry` 映射输入。

设置成功返回 `{"ok":true}`。切屏操作异步完成，请按状态事件更新 UI。失败响应形如 `{"ok":false,"error":"invalid_request"}`。同步错误还包括 `busy`、`display_unavailable`、`closed`，保存设备偏好时还可能返回 `peer_unknown`、`peer_revoked`、`sas_unconfirmed`、`secret_store_unavailable`、`store_locked` 或 `store_error`。异步错误在快照的可选 `last_error` 中返回 `display_failed`、`display_unavailable` 或 `store_error`。

收到 `display_switching` 控制阶段后停止转发输入，丢弃旧触摸序列。即使尺寸相同，也要处理新的 `OnVideoConfig`、确认配置、提交新画面的 `Present3` 并响应前台挑战。核心会校验新布局和来源租约。等到本次切屏后的 `control_state` 事件给出 `"phase":"active"` 再恢复输入。仅凭 `switching:false` 无法判断输入是否可用。
