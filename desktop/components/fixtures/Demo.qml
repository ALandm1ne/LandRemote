pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import ".." as Views

// Visual/test fixture only. All identities, states and actions are invented locally.
ApplicationWindow {
    id: demo
    title: "LandRemote · 离线演示"
    width: 1000; height: 680; minimumWidth: 540; minimumHeight: 500; visible: true
    color: Views.Theme.canvas
    property string selection: "demo-b"
    property string lastIntent: "仅记录本地操作"
    property string inbound: ""

    Views.DeviceWorkspace {
        id: workspace
        anchors.fill: parent
        devices: [
            {deviceId: "demo-a", name: "档案工作站", phase: "offline"},
            {deviceId: "demo-b", name: "设计工作站", phase: "ready", pixelWidth: 2560, pixelHeight: 1440,
             clipboardSync: true, mediaPrefs: {bitrateMbps: 30, fpsCap: 60, audioJitterMode: "low"}},
            {deviceId: "demo-c", name: "渲染工作站", phase: "waiting", detail: "正在等待主机就绪"},
            {deviceId: "demo-d", name: "剪辑工作站", phase: "connected", pixelWidth: 1920, pixelHeight: 1080,
             fileTransfer: true, canSendFiles: true}
        ]
        selectedId: demo.selection
        viewerDeviceId: "demo-d"
        viewerMode: "control"
        function applyPreference(change) {
            devices = devices.map(row => row.deviceId === selectedId ? Object.assign({}, row, change) : row)
            demo.lastIntent = "已更新演示偏好 · " + device.name
        }
        onClipboardRequested: value => applyPreference({clipboardSync: value})
        onFileTransferRequested: value => applyPreference({fileTransfer: value})
        onSuperScreenRequested: value => applyPreference({superScreenOnConnect: value})
        onRefreshRequested: demo.lastIntent = "刷新设备"
        onSelectionRequested: deviceId => demo.selection = deviceId
        onStartRequested: demo.lastIntent = "进入桌面 · " + device.name
        onReadOnlyRequested: demo.lastIntent = "只读观察 · " + device.name
        onRevealViewerRequested: demo.lastIntent = "显示窗口 · " + device.name
        onMediaRequested: demo.lastIntent = mediaSummary
        onSendFilesRequested: demo.lastIntent = "发送文件 · " + device.name
        canvasFooter: ColumnLayout {
            spacing: 0
            Views.InboundBanner {
                Layout.fillWidth: true
                visible: !!demo.inbound
                canRevoke: demo.inbound === "control"
                status: canRevoke ? "本机正被远控" : "本机正在共享屏幕 · 仅观看"
                busy: false
                onRevokeRequested: demo.inbound = "readOnly"
                onDisconnectRequested: demo.inbound = ""
            }
            Rectangle { Layout.fillWidth: true; implicitHeight: 1; color: Views.Theme.line }
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: 31
                Layout.leftMargin: 16; Layout.rightMargin: 8; spacing: 6
                Views.StatusBadge { text: "离线演示" }
                Views.PlainLabel {
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                    text: demo.lastIntent
                }
                Views.ViewButton {
                    variant: "quiet"; implicitHeight: 28; horizontalPadding: 8
                    text: Views.Theme.darkMode ? "切换浅色" : "切换暗色"
                    onClicked: Views.Theme.darkMode = !Views.Theme.darkMode
                }
                Views.ViewButton {
                    variant: "quiet"; implicitHeight: 28; horizontalPadding: 8
                    text: "预览入站"; enabled: !demo.inbound
                    onClicked: demo.inbound = "control"
                }
                Views.ViewButton {
                    variant: "quiet"; implicitHeight: 28; horizontalPadding: 8
                    text: "预览控制中心"
                    onClicked: { menu.returnFocusTo = this; menu.open() }
                }
            }
        }
    }
    Views.SessionControlCenter {
        id: menu
        sessionId: "fixture-session"; deviceName: "演示会话 · 剪辑工作站"
        actions: [{id: "stats", label: "查看会话状态", enabled: true},
                  {id: "display", label: "切换显示器", enabled: false},
                  {id: "disconnect", label: "断开连接", enabled: true}]
        onActionRequested: (sessionId, actionId) => { demo.lastIntent = "菜单操作 · " + actionId; close() }
    }
}
