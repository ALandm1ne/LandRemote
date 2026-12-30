# LandRemote · Qt Quick 视图

壳可相对导入 `import "../components" as Views`。使用 Qt 资源时，将 `qmldir` 与本目录的生产 QML 文件放在同一资源目录，保留各自的文件名。同一 QML 引擎里的工作台、弹窗和查看器共享 `Views.Theme.darkMode`，由壳同步桥接层的主题偏好。组件使用 Qt Quick、Layouts、Quick Controls 的 Basic 类型，无需注册 C++ 类型。生产包不含 `tests/` 和 `fixtures/`。

## 设备页：快照向下，意图向上

```qml
Views.DeviceWorkspace {
    anchors.fill: parent
    devices: host.deviceSnapshots
    selectedId: host.selectedDeviceId
    updateAvailable: host.hasUpdate
    onSettingsRequested: host.openSettings()
    onSelectionRequested: id => host.selectDevice(id)
    onStartRequested: id => host.requestStart(id)
    onRevealViewerRequested: id => host.raiseExistingViewer(id)
}
```

`host` 由壳提供。`devices` 接受 JS 数组或 QVariantList 快照，每项有唯一非空字符串 `deviceId`（宿主身份键，不能用 IP）、`name` 和 `phase`。可选字段包括纯文本 `detail`、视频像素尺寸 `pixelWidth` 和 `pixelHeight`。仅在宽高均为正整数时显示尺寸。数据变更时整体替换列表并发出属性通知。没有有效选中项时，组件通过 `selectionRequested` 请求选中首台设备，选中设备不会发起连接。

上次连接时间 `lastConnectedAt` 接受正数 Unix 时间戳（秒或毫秒）。缺失或无效时隐藏整行。可选的 `lastRoute` 和 `lastRttMs` 分别补充线路名称和往返延迟（毫秒）。这些信息仅供参考，连接按钮始终按当前阶段和权限显示。

| 宿主阶段 | 设备页动作 | 宿主处理 |
| --- | --- | --- |
| `offline` / `waiting` | 设备离线 / 等待设备就绪，禁用 | 不探测、不重试 |
| `ready` | 进入桌面 | `startRequested`；宿主重新检查身份和授权，防止重复连接 |
| `connected` | 显示远控窗口 | `revealViewerRequested`；唤回该设备**现存**的 viewer，不存在则刷新快照，绝不退化为新建会话 |
| 未知值 | 暂不可用，禁用 | 不推断在线状态 |

宽度达到 720 个逻辑像素时，侧栏默认宽 204 像素，可拖动到 176–280 像素。「我的设备」下方是「远程协助」，「设置」固定在底部，可通过 `sidebarFooter` 追加工具栏。「开始协助」仅切换到 v0.3.7 占位页，保留当前设备。点击设备行或「我的设备」返回。`canvasFooter` 横跨工作台底部，显示共享与传输状态。壳传入 `managedContent` 时，托管页面优先显示，协助入口停用。桥接层忙时可将 `actionsEnabled` 设为 `false`，设备列表和详情暂停响应，工具栏及托管页面仍可用。

更窄的独立视图把设备列表改为横向滚动的选择条，详情可纵向滚动。建议至少 320 × 360 个逻辑像素。名称、说明和操作标签均按纯文本绘制，不解析 HTML 或远程图片。

## 会话控制中心：仅在 viewer 的 Qt 窗口覆盖层打开

```qml
Views.SessionControlCenter {
    id: center
    sessionId: host.viewerSessionId
    deviceName: host.viewerDeviceName
    actions: host.viewerActions
    returnFocusTo: viewerSurface
    onActionRequested: (sid, id) => host.requestViewerAction(sid, id)
}
```

`center.open()` / `close()` 在本地操作。在已存在的 viewer 窗口内使用，不能当作跨原生顶层窗口的覆盖层。`actions` 也是整体替换的数组，每项 `{id, label, enabled}`；只提供与当前 `sessionId` 相符的操作。空数组没有会话操作。需要非空 ID、标签、会话键且 `enabled === true` 才可触发。点击不改变能力、不假定操作成功；宿主按会话键复核，可选择更新快照或关闭菜单。会话键变化会关掉旧菜单。

可将本地查看器控制器传给 `viewport`，显示与查看器快捷菜单共用的 `ViewportControls`。控制器提供可写的 `scaleMode`（`fit`、`actual_1to1`、`fill`）和 `edgePanEnabled`，只读的 `pannable`、`manualZoom`、`effectiveScale` 以及 `resetPan()`。这些操作仅改变本地视野，只读观察时也能使用，不触发 `actionRequested`。省略 `viewport` 时隐藏缩放控件。

仅当 `remoteHostUpdate.eligible === true` 时显示宿主更新提示。独立组件点击后发出 `actionRequested(sessionId, "remoteHostUpdate")`。Windows 查看器通过 `ViewerChrome` 调用控制器的 `requestRemoteHostUpdate()`，仅在已连接、有控制权限且控制器提供此方法时启用。

输入契约：打开时焦点落在「返回画面」，空白处左击或 Escape **松开**关闭，关闭后焦点交还 `returnFocusTo`。覆盖层截获窗口内的指针/滚轮及未处理的按键，但 QML 不能截获宿主的原生事件过滤器、全局快捷键或另一 HWND 的输入。宿主**必须**在最早的输入转发路径检查 `center.blocksRemoteInput`，打开之前先释放已转发的按键/鼠标键，并就地消费唤出菜单的整个输入序列。被菜单消费的按下事件，其重复/松开即使发生在关闭后也不能单独发给远端。回焦不等于恢复授权。

## 离线验证

在 worktree 根目录运行；将已有 Qt 6 SDK 的 `bin` 放进当前 PowerShell 的 PATH，或使用 `qmltestrunner.exe` 的完整路径。需要与运行器同一套 Qt 的 QtTest、QtQuick、Controls.Basic、Layouts QML 模块和 `offscreen` 平台插件；不需要配对设备。

```powershell
$env:QT_QUICK_BACKEND = 'software'
$env:QML_DISABLE_DISK_CACHE = '1'
$env:QT_QPA_FONTDIR = "$env:WINDIR\Fonts" # Windows offscreen 也使用系统中文字形
$log = Join-Path $env:TEMP ('landremote-qml-' + [guid]::NewGuid() + '.txt')
qmltestrunner.exe -platform offscreen -input desktop/components/tests -o "$log,txt" | Out-Host
$rc = $LASTEXITCODE
Get-Content -Encoding UTF8 -LiteralPath $log
if ($rc -ne 0) { throw "Qt Quick Tests failed: $rc" }
```

测试发送真实的 Qt 测试按键/鼠标/滚轮事件，检查四态与未知状态、缺失选择与尺寸、纯文本、菜单授权、Escape 和焦点归还；不调用产品协议或模拟服务端。Qt SDK 缺失不是通过。视觉检查可在有桌面的机器另运行：

```powershell
qml.exe desktop/components/fixtures/Demo.qml
```

夹具窗口固定标有「演示」。点选四种设备，再预览控制中心、用 Tab 和 Escape 返回；尝试将窗口缩到最小，看列表与详情是否仍可达。它只记录本地意图，不会连接，也不证明原生输入拦截、同一 viewer 唤回或双机验收已经完成。
