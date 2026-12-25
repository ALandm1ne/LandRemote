pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import LandRemote.Chrome 1.0
import "../components" as Views

ApplicationWindow {
    id: root
    required property var bridge
    required property var shell
    property string selectedId: ""
    readonly property var selectedPrefs: workspace.device ? workspace.device.mediaPrefs : ({})
    onSelectedIdChanged: if (deviceMedia.visible) deviceMedia.close()
    title: "LandRemote"
    width: 1000; height: 720; minimumWidth: 540; minimumHeight: 500
    flags: Qt.Window | Qt.FramelessWindowHint | Qt.WindowMinMaxButtonsHint | Qt.WindowSystemMenuHint
    readonly property real captionHeight: bar.height
    readonly property bool otherModal: closePrompt.visible || deviceMedia.visible || sendDialog.visible || endInbound.visible
        || fileManagerDialog.visible || pairDialog.visible
    readonly property bool hasModal: settings.visible || otherModal
    readonly property real captionEnd: hasModal ? 0 : actions.x
    readonly property rect maximizeButtonRect: hasModal ? Qt.rect(0, 0, 0, 0)
        : Qt.rect(windowButtons.x + maximize.x, windowButtons.y + maximize.y, maximize.width, maximize.height)
    property bool maximizeHovered: false
    property bool maximizePressed: false
    readonly property bool darkChrome: Views.Theme.darkMode
    onDarkChromeChanged: shell.syncTheme(darkChrome)
    Component.onCompleted: shell.syncTheme(darkChrome)
    readonly property bool managed: !bridge.controllerAvailable
    readonly property bool conflict: bridge.mode === "resident-in-use"
    property string pendingTheme: ""
    Binding {
        target: Views.Theme
        property: "darkMode"
        value: (root.pendingTheme || root.bridge.themeMode) === "dark"
    }
    readonly property bool narrow: width < 650
    readonly property bool hasUpdate: bridge.update.state === "available" || bridge.update.state === "ready"
    readonly property string serviceStatus: bridge.serviceRunning ? qsTr("系统服务运行中") : qsTr("未运行")
    readonly property string serviceTone: bridge.serviceRunning ? "online" : "neutral"
    color: Views.Theme.canvas
    palette.window: Views.Theme.canvas
    palette.base: Views.Theme.surface
    palette.text: Views.Theme.ink
    palette.windowText: Views.Theme.ink
    palette.button: Views.Theme.surface
    palette.buttonText: Views.Theme.ink
    palette.highlight: Views.Theme.primary
    palette.highlightedText: Views.Theme.primaryText
    font.family: Views.Theme.fontFamily
    font.pixelSize: Views.Theme.body
    onClosing: event => {
        if (shell.systemShuttingDown || bridge.updateHandoffCommitted) {
            event.accepted = true
            return
        }
        event.accepted = false
        requestClose()
    }
    property var viewer: null
    Component {
        id: viewerFactory
        RemoteViewerWindow {
            id: viewerWindow
            globalOutputId: root.bridge.audioOutputDeviceId
            fileManagerAvailable: !!root.bridge.fileManager.available
                && root.bridge.fileManager.deviceId === descriptor.deviceId
            onFileManagerRequested: {
                if (root.visibility === Window.Minimized) root.showNormal()
                else root.show()
                root.raise()
                root.requestActivate()
                root.openFileManager(viewerWindow.descriptor.deviceId, viewerWindow.descriptor.deviceName)
            }
        }
    }
    function openFileManager(deviceId, deviceName) {
        if (hasModal || !bridge.fileManager.available || bridge.fileManager.deviceId !== deviceId) return
        fileManagerDialog.showFor(deviceId, deviceName || "")
    }
    Connections {
        target: root.bridge
        function onViewerSessionStarted(descriptor) {
            const window = viewerFactory.createObject(null, { descriptor: descriptor })
            if (!window) { root.bridge.stopViewer(); return }
            window.screen = root.screen
            window.x = root.x
            window.y = root.y
            root.viewer = window
            window.finished.connect(function(userClose) {
                if (root.viewer === window) {
                    root.viewer = null
                    if (userClose) root.bridge.stopViewer()
                }
                window.destroy()
            })
            window.start()
        }
        function onViewerSessionEnded() { if (root.viewer) root.viewer.finish(false) }
        function onChanged() { if (endInbound.opened && !root.bridge.canDisconnect) endInbound.close() }
        function onPreferenceFinished(op, ok) {
            if (op === "set-theme-mode") root.pendingTheme = ""
        }
        function onDevicesChanged() {
            if (!root.bridge.devices.some(row => row.deviceId === root.selectedId)) root.selectedId = ""
        }
    }
    Connections {
        target: root.shell
        function onShuttingDown() {
            if (root.viewer) root.viewer.finish(false, root.bridge.updateHandoffCommitted)
        }
        function onSettingsRequested() { if (!root.otherModal) settings.showPage(0) }
        function onUpdatesRequested() { if (!root.otherModal) settings.openUpdates() }
    }
    function toggleMaximized() {
        if (visibility === Window.Maximized) showNormal()
        else showMaximized()
    }
    function requestClose() {
        if (closePrompt.visible) { closePrompt.dismiss(); return }
        if (settings.visible) { settings.done(); return }
        if (deviceMedia.visible) { deviceMedia.close(); return }
        if (sendDialog.visible) { sendDialog.close(); return }
        if (fileManagerDialog.visible) { fileManagerDialog.close(); return }
        if (pairDialog.visible) { pairDialog.close(); return }
        if (endInbound.visible) { endInbound.close(); return }
        if (shell.trayAvailable && !bridge.closeModeConfigured) closePrompt.open()
        else shell.closeWindow()
    }
    ClosePromptDialog { id: closePrompt; bridge: root.bridge; shell: root.shell }
    FileManagerDialog { id: fileManagerDialog; bridge: root.bridge }
    PairDeviceDialog { id: pairDialog; bridge: root.bridge }
    ThemeRevealOverlay {
        id: reveal
        objectName: "themeRevealOverlay"
        parent: Overlay.overlay
        anchors.fill: parent
        z: 10000
    }

    Shortcut {
        sequence: "F5"
        enabled: workspace.refreshEnabled && !root.hasModal
        onActivated: root.bridge.refresh()
    }
    component WindowButton: AbstractButton {
        id: action
        required property string glyph
        implicitWidth: 46
        implicitHeight: bar.height
        hoverEnabled: true
        readonly property bool held: down || (action === maximize && root.maximizePressed)
        readonly property bool hot: hovered || held || visualFocus || (action === maximize && root.maximizeHovered)
        background: Rectangle {
            color: !action.hot ? "transparent"
                : action.glyph === "close" ? (action.held ? Views.Theme.dangerPressed : Views.Theme.dangerSolid)
                : action.held ? Views.Theme.pressedSurface : Views.Theme.rowSelected
            border.color: action.visualFocus ? Views.Theme.accent : "transparent"
        }
        contentItem: Item {
            UtilityIcon {
                anchors.centerIn: parent
                glyph: action.glyph
                ink: action.hot && glyph === "close" ? Views.Theme.primaryText : Views.Theme.ink
            }
        }
    }
    header: Rectangle {
        id: bar
        implicitHeight: 40
        color: Views.Theme.sidebar
        Row {
            anchors.left: parent.left; anchors.leftMargin: 14
            anchors.verticalCenter: parent.verticalCenter
            spacing: 8
            Image {
                width: 20; height: 20; mipmap: true
                source: "mark.png"
            }
            Views.PlainLabel {
                anchors.verticalCenter: parent.verticalCenter
                text: root.title
                font.pixelSize: Views.Theme.body; font.weight: Font.DemiBold
            }
        }
        MouseArea {
            objectName: "captionDrag"
            width: root.captionEnd; height: parent.height
            onDoubleClicked: root.toggleMaximized()
            onPressed: root.startSystemMove()
        }
        Row {
            id: actions
            anchors.verticalCenter: parent.verticalCenter
            anchors.right: windowButtons.left; anchors.rightMargin: 10
            spacing: 4
            ThemeToggleButton {
                enabled: root.bridge.preferencesAvailable && !root.bridge.busy && !reveal.visible
                onClicked: {
                    const point = mapToItem(reveal, width / 2, height / 2)
                    reveal.captureAndReveal(point.x, point.y)
                    root.pendingTheme = Views.Theme.darkMode ? "light" : "dark"
                    root.bridge.setThemeMode(root.pendingTheme)
                }
            }
            Views.ViewButton {
                id: openSettings
                objectName: "openSettings"; text: qsTr("设置")
                variant: "quiet"
                implicitHeight: 30
                horizontalPadding: 10
                contentItem: Row {
                    spacing: 6
                    UtilityIcon {
                        anchors.verticalCenter: parent.verticalCenter
                        width: 16; height: 16
                        glyph: "gear"; ink: openSettings.foreground
                    }
                    Views.PlainLabel {
                        anchors.verticalCenter: parent.verticalCenter
                        text: openSettings.text; color: openSettings.foreground
                        font: openSettings.font
                    }
                }
                onClicked: settings.showPage(0)
                AbstractButton {
                    objectName: "updateBadge"
                    visible: root.hasUpdate
                    Accessible.name: qsTr("有新版本")
                    width: 20; height: 20; x: parent.width - 14; y: -3
                    onClicked: settings.showPage(1)
                    background: Item {
                        Rectangle {
                            anchors.centerIn: parent
                            width: 10; height: 10; radius: 5
                            color: Views.Theme.dangerSolid; border.width: 2; border.color: Views.Theme.sidebar
                        }
                    }
                }
            }
        }
        Row {
            id: windowButtons
            anchors.right: parent.right
            WindowButton {
                objectName: "minimizeButton"; text: qsTr("最小化"); glyph: "minimize"
                onClicked: root.showMinimized()
            }
            WindowButton {
                id: maximize
                objectName: "maximizeButton"
                glyph: root.visibility === Window.Maximized ? "restore" : "maximize"
                text: root.visibility === Window.Maximized ? qsTr("还原") : qsTr("最大化")
                onClicked: root.toggleMaximized()
            }
            WindowButton {
                objectName: "closeButton"; text: qsTr("关闭"); glyph: "close"
                onClicked: root.close()
            }
        }
        Rectangle { anchors.bottom: parent.bottom; height: 1; width: parent.width; color: Views.Theme.line }
    }

    Component {
        id: managedState
        Item {
            objectName: "managedView"
            ColumnLayout {
                anchors.centerIn: parent
                width: Math.min(440, parent.width - 48)
                spacing: 8
                Views.PlainLabel {
                    objectName: "managedTitle"
                    Layout.fillWidth: true
                    horizontalAlignment: Text.AlignHCenter
                    text: !root.bridge.updateEnabled ? qsTr("工作台暂不可用")
                        : root.conflict ? qsTr("已有其他实例运行")
                        : root.bridge.mode === "service-controller" ? (root.bridge.message || qsTr("正在连接后台系统服务…"))
                        : qsTr("正在启动工作台…")
                    wrapMode: Text.Wrap
                    font.pixelSize: Views.Theme.title; font.weight: Font.DemiBold
                }
                Views.PlainLabel {
                    Layout.fillWidth: true
                    horizontalAlignment: Text.AlignHCenter
                    wrapMode: Text.Wrap; color: Views.Theme.secondary
                    font.pixelSize: Views.Theme.compact
                    text: !root.bridge.updateEnabled ? root.bridge.message
                        : root.conflict ? qsTr("请在已打开的 LandRemote 实例中管理设备和远控会话。")
                        : qsTr("连接后将自动显示已配对设备。")
                }
                RowLayout {
                    Layout.alignment: Qt.AlignHCenter; Layout.topMargin: 10; spacing: 8
                    Views.ViewButton {
                        objectName: "managedPairButton"
                        visible: root.bridge.mode === "service-controller" && !!root.bridge.pairState.canPairDirect
                        enabled: !root.bridge.busy
                        text: qsTr("配对新设备")
                        onClicked: pairDialog.open()
                    }
                    Views.ViewButton {
                        objectName: "managedUpdates"; text: qsTr("检查更新")
                        variant: "primary"; onClicked: settings.showPage(1)
                    }
                    Views.ViewButton {
                        text: qsTr("打开设置"); onClicked: settings.showPage(0)
                    }
                }
            }
        }
    }

    Views.DeviceWorkspace {
        id: workspace
        objectName: "deviceWorkspace"
        anchors.fill: parent
        devices: root.bridge.devices; selectedId: root.selectedId
        viewerDeviceId: root.viewer ? root.viewer.descriptor.deviceId || "" : ""
        viewerMode: !root.viewer ? "" : root.viewer.reconnecting ? "reconnecting"
            : root.viewer.canControl ? "control" : root.viewer.descriptor.readOnly ? "readOnly" : ""
        actionsEnabled: root.bridge.controllerAvailable && !root.bridge.busy
        managedContent: root.managed ? managedState : null
        canvasFooter: statusFooter
        refreshEnabled: actionsEnabled
        refreshing: root.bridge.refreshing
        settingsEnabled: root.bridge.controllerAvailable
        onRefreshRequested: root.bridge.refresh()
        onPairRequested: pairDialog.open()
        onSettingsRequested: settings.showPage(0)
        onSelectionRequested: id => root.selectedId = id
        onStartRequested: id => root.bridge.startDevice(id, false)
        onReadOnlyRequested: id => root.bridge.startDevice(id, true)
        onRevealViewerRequested: id => root.bridge.revealDevice(id)
        onClipboardRequested: value => root.bridge.setClipboardSync(root.selectedId, value)
        onFileTransferRequested: value => root.bridge.setFileTransfer(root.selectedId, value)
        onSuperScreenRequested: value => root.bridge.setSuperScreenOnConnect(root.selectedId, value)
        onMediaRequested: {
            deviceMedia.outputEdited = false
            deviceMedia.draft = Object.assign({}, root.selectedPrefs)
            deviceMedia.open()
        }
        onFileManagerRequested: root.openFileManager(root.selectedId, workspace.device ? workspace.device.name : "")
        onSendFilesRequested: {
            sendDialog.peer = root.selectedId
            destDir.clear()
            sendDialog.open()
        }
    }

    Component {
        id: statusFooter
        Rectangle {
            implicitHeight: status.implicitHeight; color: Views.Theme.sidebar
            ColumnLayout {
                id: status
                width: parent.width; spacing: 0
                Views.InboundBanner {
                    Layout.fillWidth: true
                    visible: root.bridge.canDisconnect
                    status: root.bridge.inboundStatus
                    canRevoke: root.bridge.canRevokeControl
                    busy: root.bridge.busy
                    onRevokeRequested: root.bridge.setControlPolicy("read-only")
                    onDisconnectRequested: endInbound.open()
                }
                Rectangle { Layout.fillWidth: true; implicitHeight: 1; color: Views.Theme.line }
                RowLayout {
                    id: progressRow
                    readonly property var info: root.bridge.transfer
                    visible: !!info.state
                    Layout.fillWidth: true; Layout.preferredHeight: 42
                    Layout.leftMargin: 16; Layout.rightMargin: 16; spacing: 10
                    Views.PlainLabel {
                        Layout.fillWidth: true; Layout.minimumWidth: 0; elide: Text.ElideMiddle
                        text: progressRow.info.error || (progressRow.info.state === "complete" ? qsTr("传输完成") : progressRow.info.currentFile || qsTr("正在准备文件…"))
                        color: progressRow.info.error ? Views.Theme.danger : Views.Theme.ink
                    }
                    Views.KleinProgress {
                        objectName: "transferProgress"; Layout.preferredWidth: root.narrow ? 68 : 140
                        value: progressRow.info.bytesTotal > 0 ? progressRow.info.bytesTransferred / progressRow.info.bytesTotal : progressRow.info.state === "complete" ? 1 : 0
                    }
                    Views.PlainLabel {
                        text: (progressRow.info.bytesTransferred || 0) + " / " + (progressRow.info.bytesTotal || 0) + " B"
                        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                    }
                    Views.ViewButton {
                        objectName: "cancelTransfer"; text: qsTr("取消传输"); visible: !!progressRow.info.active
                        enabled: !root.bridge.busy; onClicked: root.bridge.cancelTransfer()
                    }
                }
                RowLayout {
                    Layout.fillWidth: true
                    Layout.preferredHeight: 29
                    Layout.leftMargin: 16; Layout.rightMargin: 16
                    spacing: 6
                    Views.StatusBadge {
                        objectName: "serviceBadge"
                        text: root.bridge.serviceRunning ? root.serviceStatus
                            : root.bridge.ownedHostAvailable ? qsTr("本机驻留中") : qsTr("系统服务未运行")
                        tone: root.bridge.ownedHostAvailable ? "online" : root.serviceTone
                    }
                    Views.PlainLabel {
                        objectName: "localHostStatus"
                        visible: root.bridge.hostObservable
                        Layout.maximumWidth: root.narrow ? 210 : 360
                        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                        text: root.bridge.host ? qsTr("· %1").arg(root.bridge.host) : qsTr("· 后台服务")
                    }
                    Views.PlainLabel {
                        id: feedback
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                        horizontalAlignment: Text.AlignRight
                        text: root.bridge.busy ? qsTr("正在处理请求…")
                            : root.managed ? "" : root.bridge.message
                                || (root.bridge.canDisconnect ? "" : root.bridge.inboundStatus)
                        HoverHandler { id: feedbackHover }
                        ToolTip {
                            visible: feedback.truncated && feedbackHover.hovered
                            delay: 550
                            width: Math.min(implicitWidth, root.width - 32)
                            contentItem: Views.PlainLabel {
                                text: feedback.text; wrapMode: Text.Wrap; font.pixelSize: Views.Theme.caption
                            }
                            background: Rectangle {
                                color: Views.Theme.surface; border.color: Views.Theme.lineStrong; radius: Views.Theme.radius
                            }
                        }
                    }
                }
            }
        }
    }
    Views.KleinDialog {
        id: deviceMedia; objectName: "deviceMediaDialog"
        property bool outputEdited: false
        property var draft: ({})
        width: Math.min(540, root.width - 40)
        height: Math.min(implicitHeight, root.height - 36)
        bottomPadding: 12
        title: qsTr("画质与音频 · %1").arg(workspace.device ? workspace.device.name : "")
        contentItem: ScrollView {
            id: mediaScroll
            ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
            clip: true; contentWidth: availableWidth
            MediaPrefsEditor {
                width: mediaScroll.availableWidth - mediaScroll.effectiveScrollBarWidth
                prefs: deviceMedia.draft
                outputBridge: root.bridge
                outputState: root.viewer && root.viewer.descriptor.deviceId === root.selectedId
                    ? root.bridge.audioOutputState : ({})
                experimentalFeatures: root.bridge.experimentalFeatures
                monitorRefreshHz: root.shell.currentScreen && root.shell.currentScreen.refreshRate > 1
                    ? Math.round(root.shell.currentScreen.refreshRate) : 60
                onEdited: change => {
                    if ("audioOutputDeviceId" in change) deviceMedia.outputEdited = true
                    deviceMedia.draft = Object.assign({}, deviceMedia.draft, change)
                }
            }
        }
        footer: DialogButtonBox {
            alignment: Qt.AlignRight
            padding: 20; topPadding: 12; bottomPadding: 16; spacing: 8
            background: Item {
                Rectangle { x: 20; width: parent.width - 40; height: 1; color: Views.Theme.line }
            }
            Views.ViewButton {
                text: qsTr("取消"); implicitWidth: 76
                DialogButtonBox.buttonRole: DialogButtonBox.RejectRole
            }
            Views.ViewButton {
                variant: "primary"; objectName: "saveDeviceMedia"; text: qsTr("保存")
                implicitWidth: 76
                enabled: root.bridge.controllerAvailable && !root.bridge.busy && !!workspace.device
                DialogButtonBox.buttonRole: DialogButtonBox.AcceptRole
            }
        }
        onAccepted: {
            // A live viewer may have changed the output since this dialog opened.
            const edits = Object.assign({}, draft)
            if (!outputEdited) delete edits.audioOutputDeviceId
            root.bridge.setMediaPrefs(root.selectedId, edits)
        }
    }
    Views.KleinDialog {
        id: sendDialog; objectName: "sendFilesDialog"
        property string peer
        title: qsTr("发送文件…")
        width: Math.min(420, root.width - 40)
        contentItem: ColumnLayout {
            Views.PlainLabel { text: qsTr("对方保存目录（可选）") }
            Views.KleinField { id: destDir; objectName: "transferDestDir"; Layout.fillWidth: true; placeholderText: qsTr("留空默认保存到对方下载目录") }
            RowLayout {
                Item { Layout.fillWidth: true }
                Views.ViewButton { text: qsTr("取消"); onClicked: sendDialog.close() }
                Views.ViewButton {
                    text: qsTr("选择文件…"); primary: true
                    onClicked: {
                        const peer = sendDialog.peer, dir = destDir.text
                        sendDialog.close()
                        const paths = root.bridge.pickFiles()
                        if (paths.length) root.bridge.sendFiles(peer, paths, dir)
                    }
                }
            }
        }
    }
    Views.KleinDialog {
        id: endInbound; objectName: "endInboundDialog"
        width: Math.min(416, root.width - 40)
        title: qsTr("断开本机屏幕共享？")
        contentItem: ColumnLayout {
            spacing: 16
            Views.PlainLabel { Layout.fillWidth: true; wrapMode: Text.Wrap; text: qsTr("这会结束对方对本机的观看和控制，不会关闭你正在查看的其他设备。") }
            RowLayout {
                Item { Layout.fillWidth: true }
                Views.ViewButton { text: qsTr("取消"); onClicked: endInbound.close() }
                Views.ViewButton { objectName: "confirmDisconnect"; text: qsTr("断开入站"); variant: "danger"; enabled: root.bridge.canDisconnect && !root.bridge.busy; onClicked: { endInbound.close(); root.bridge.disconnectSession() } }
            }
        }
    }
    SettingsDialog {
        id: settings
        bridge: root.bridge
        shell: root.shell
        serviceStatus: root.serviceStatus
        serviceTone: root.serviceTone
    }
}
