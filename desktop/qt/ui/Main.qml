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
    readonly property bool conflictingModal: closePrompt.visible || deviceMedia.visible || sendDialog.visible || endInbound.visible
        || !!workspace.hostGroupItem?.hasModal
        || unpairDialog.visible || managedPair.visible || fileManagerDialog.visible || pairDialog.visible || settings.conflictingModal
    readonly property bool updateConfirmVisible: updateConfirmDialog.visible
    readonly property bool otherModal: conflictingModal || updateConfirmVisible
    readonly property bool hasModal: settings.visible || otherModal
    readonly property real captionEnd: hasModal ? 0 : actions.x
    readonly property rect maximizeButtonRect: hasModal ? Qt.rect(0, 0, 0, 0)
        : windowButtons.maximizeButtonRect
    property bool reducedMotion: false
    property bool maximizeHovered: false
    property bool maximizePressed: false
    readonly property bool darkChrome: Views.Theme.darkMode
    onDarkChromeChanged: shell.syncTheme(darkChrome)
    Component.onCompleted: shell.syncTheme(darkChrome)
    readonly property bool managed: !bridge.controllerAvailable
    readonly property bool managedInstallation: bridge.managedMode
    readonly property bool accessBlocked: bridge.recoveryRequired || bridge.upgradeRequired || bridge.serviceStatus === "maintenance"
    onAccessBlockedChanged: {
        if (!accessBlocked) return
        if (pairDialog.visible) pairDialog.close()
        if (managedPair.visible) managedPair.close()
        if (installOrigin) clearUpdateIntent()
    }
    readonly property bool conflict: bridge.mode === "resident-in-use"
    property string pendingTheme: ""
    Binding {
        target: Views.Theme
        property: "darkMode"
        value: (root.pendingTheme || root.bridge.themeMode) === "dark"
    }
    readonly property bool narrow: width < 650
    readonly property var updateInfo: bridge.update
    readonly property bool installing: ["authorizing", "draining", "launching", "applying"].includes(updateInfo.state)
    readonly property bool hasUpdate: ["available", "downloading", "ready"].includes(updateInfo.state) || installing
    readonly property bool startFailed: bridge.mode === "service-controller" && bridge.serviceStartFailed
    readonly property string serviceStatus: startFailed ? qsTr("驻留模块启动失败") : !bridge.managedMode
        ? (bridge.serviceRunning ? qsTr("系统服务运行中") : qsTr("系统服务未运行"))
        : bridge.recoveryRequired ? qsTr("需要恢复")
        : bridge.upgradeRequired ? qsTr("需要升级")
        : bridge.serviceStatus === "management-ready" ? qsTr("管理服务就绪")
        : bridge.serviceStatus === "maintenance" ? qsTr("维护中")
        : bridge.serviceStatus === "draining" ? qsTr("正在断开会话") : qsTr("管理服务不可用")
    readonly property string serviceTone: startFailed ? "danger" : accessBlocked ? "warning"
        : (bridge.managedMode ? bridge.serviceStatus === "management-ready" : bridge.serviceRunning) ? "online" : "neutral"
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
            clearUpdateIntent()
            event.accepted = true
            return
        }
        event.accepted = false
        requestClose()
    }
    // A click reserves an identity. Only an accepted, matching download may
    // turn that reservation into permission to request a preflight.
    property bool installAfterDownload: false
    property string installOrigin: ""
    property string intentRequestId: ""
    property string intentReleaseId: ""
    property string intentDownloadId: ""
    property string intentBridgeEpoch: ""
    property string intentSource: ""
    property string preflightRequestId: ""
    property string preflightId: ""
    property string updateBlockReason: ""
    readonly property string updateReleaseId: updateInfo.releaseId || ""
    onUpdateReleaseIdChanged: updateBlockReason = ""
    property bool showUpdatesAfterModal: false
    readonly property bool settingsBlocked: settings.dirty || settings.saving
    onSettingsBlockedChanged: if (settingsBlocked && installOrigin) clearUpdateIntent()
    onConflictingModalChanged: if (conflictingModal && installOrigin) clearUpdateIntent()
    onOtherModalChanged: {
        if (!otherModal && showUpdatesAfterModal) {
            showUpdatesAfterModal = false
            settings.showPage(1)
        }
    }
    onVisibleChanged: if (!visible) clearUpdateIntent()
    onActiveChanged: if (active && workspace.showingAssistance) checkAssistClipboard()

    function checkAssistClipboard() {
        if (!workspace.assistanceItem) return
        const invite = bridge.takeNewAssistInvite()
        if (invite.matched) workspace.assistanceItem.applyInvite(invite)
    }

    function clearUpdateIntent() {
        installAfterDownload = false
        installOrigin = ""
        intentRequestId = ""
        intentReleaseId = ""
        intentDownloadId = ""
        intentBridgeEpoch = ""
        intentSource = ""
        preflightRequestId = ""
        preflightId = ""
        updateBlockReason = ""
        if (updateConfirmDialog.visible) updateConfirmDialog.close()
    }
    function blockInstall(reason) {
        clearUpdateIntent()
        updateBlockReason = reason || qsTr("无法确认当前远程会话状态，请重试。")
        if (!otherModal) settings.showPage(1)
    }
    function beginIntent(origin) {
        installOrigin = origin
        intentBridgeEpoch = bridge.bridgeEpoch
        intentReleaseId = updateInfo.updateNegotiated ? updateInfo.releaseId : ""
        intentSource = updateInfo.source
        updateBlockReason = ""
    }
    function intentMatches() {
        const info = bridge.update
        return !!installOrigin && !!intentBridgeEpoch && bridge.bridgeEpoch === intentBridgeEpoch
            && bridge.updateEnabled && !info.checkingInBackground && !settingsBlocked && !conflictingModal
            && (installOrigin !== "pane" || settings.onUpdatePage)
            && info.source === intentSource
            && (intentReleaseId ? info.updateNegotiated && info.releaseId === intentReleaseId : !info.updateNegotiated)
            && (!intentDownloadId || (info.downloadId === intentDownloadId && info.operationOrigin === "manual"))
    }
    function redirectUpdateAction(manualDownload = false) {
        if (updateConfirmVisible) return true
        if (conflictingModal) {
            showUpdatesAfterModal = true
            return true
        }
        if (settingsBlocked || updateInfo.revalidating || updateInfo.checkingInBackground || !bridge.preferencesAvailable
                || (!manualDownload && updateInfo.updateNegotiated && (!updateInfo.boundInstallSupported || !updateInfo.releaseId))) {
            settings.showPage(1)
            return true
        }
        return false
    }
    function startBoundDownloadAndInstall(origin) {
        if (updateInfo.state !== "available" || updateInfo.checkingInBackground || installOrigin) return
        // With unsaved general preferences the pane only offers a download.
        const downloadOnly = origin === "pane" && settings.dirty && !settings.saving && !otherModal
        if (!downloadOnly && redirectUpdateAction(updateInfo.manualDownloadOnly)) return
        updateBlockReason = ""
        const id = bridge.requestUpdateDownload(updateInfo.releaseId || "")
        if (!id) {
            blockInstall(qsTr("无法开始下载，请重试。"))
        } else if (!downloadOnly && !updateInfo.manualDownloadOnly && updateInfo.updateNegotiated) {
            beginIntent(origin)
            intentRequestId = id
        }
    }
    function cancelUpdateDownload() {
        clearUpdateIntent()
        bridge.requestUpdateCancel(updateInfo.downloadId || "")
    }
    function requestBoundInstall(origin) {
        if (updateInfo.state !== "ready" || preflightRequestId || redirectUpdateAction()) return
        if (installOrigin) clearUpdateIntent()
        beginIntent(origin)
        sendPreflight()
    }
    function sendPreflight() {
        installAfterDownload = false
        preflightRequestId = bridge.requestUpdatePreflight(intentReleaseId)
        if (!preflightRequestId) blockInstall(qsTr("无法检查安装条件，请重试。"))
    }
    function maybeInstallDownload() {
        if (!installAfterDownload || !intentDownloadId || !intentMatches()) return
        if (bridge.update.state !== "ready" || bridge.update.revalidating || bridge.busy || otherModal) return
        sendPreflight()
    }
    function applyPreflight(allowDisconnect) {
        if (!intentMatches() || bridge.update.state !== "ready" || bridge.update.revalidating
                || (bridge.update.updateNegotiated && !preflightId)) {
            clearUpdateIntent()
            return
        }
        const id = bridge.requestUpdateApply(intentReleaseId, preflightId, allowDisconnect)
        clearUpdateIntent()
        if (!id) blockInstall(qsTr("无法开始安装，请重新确认更新。"))
    }
    property var viewerWindows: Object.create(null)
    property string focusedViewerId: ""
    property bool closingViewers: false
    // Compatibility for single-window consumers. Actions always use a device ID.
    readonly property var viewer: viewerWindows[focusedViewerId] || Object.values(viewerWindows)[0] || null
    readonly property var fullscreenViewers: Object.values(viewerWindows).filter(w => w.visibility === Window.FullScreen)
    readonly property bool viewerFullscreen: fullscreenViewers.length > 0
    onFullscreenViewersChanged: shell.setFullscreenViewerCount(fullscreenViewers.length)

    function updateViewerFocus(window) {
        const id = window.descriptor.deviceId
        if (closingViewers || viewerWindows[id] !== window) return
        if (window.active && window.visible && window.visibility !== Window.Minimized && !window.ending) {
            if (focusedViewerId === id) return
            focusedViewerId = id
        } else {
            // The previous window can lose activation after the next one gained it.
            if (focusedViewerId !== id) return
            focusedViewerId = ""
        }
        bridge.setFocusedViewer(focusedViewerId)
    }
    function startViewer(descriptor) {
        if (closingViewers) return
        const id = descriptor.deviceId, sessionId = descriptor.sessionId
        const previous = viewerWindows[id]
        if (previous) {
            if (previous.descriptor.sessionId === sessionId) return
            previous.finish(false)
        }
        const window = viewerFactory.createObject(null, { descriptor: descriptor })
        if (!window) {
            bridge.stopViewerFor(id)
            return
        }
        window.screen = root.screen
        window.x = root.x
        window.y = root.y
        const next = Object.assign(Object.create(null), viewerWindows)
        next[id] = window
        viewerWindows = next
        window.finished.connect(function(userClose) {
            if (viewerWindows[id] === window && window.descriptor.sessionId === sessionId) {
                // A closing window can finish before the platform reports blur.
                root.updateViewerFocus(window)
                const remaining = Object.assign(Object.create(null), viewerWindows)
                delete remaining[id]
                viewerWindows = remaining
                if (userClose && !closingViewers) bridge.stopViewerFor(id)
            }
            window.destroy()
        })
        window.start()
    }
    function revealViewer(id) {
        const window = viewerWindows[id]
        bridge.revealDevice(id)
        if (!window || window.ending) return
        if (window.visibility === Window.Minimized) window.showNormal()
        else if (!window.visible) window.show()
        window.raise()
        window.requestActivate()
    }
    Component {
        id: viewerFactory
        RemoteViewerWindow {
            id: viewerWindow
            title: {
                const name = descriptor.deviceName || qsTr("远程桌面")
                const duplicate = Object.values(root.viewerWindows).some(other =>
                    other !== viewerWindow && other.descriptor.deviceName === viewerWindow.descriptor.deviceName)
                return (duplicate ? name + " · " + descriptor.deviceId.slice(0, 6) : name) + " · LandRemote"
            }
            onActiveChanged: root.updateViewerFocus(viewerWindow)
            onVisibilityChanged: root.updateViewerFocus(viewerWindow)
            viewerShortcuts: root.bridge.viewerShortcuts
            trayAvailable: root.shell.trayAvailable
            globalOutputId: root.bridge.audioOutputDeviceId
            fileManagerAvailable: !descriptor.ephemeral && root.bridge.devices.some(row =>
                row.deviceId === viewerWindow.descriptor.deviceId && row.canFileManager)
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
        if (hasModal || !bridge.selectFileManager(deviceId)) return
        fileManagerDialog.showFor(deviceId, deviceName || "")
    }
    Connections {
        target: root.bridge
        function onViewerSessionStarted(descriptor) { root.startViewer(descriptor) }
        function onViewerSessionEndedFor(deviceId) {
            const window = root.viewerWindows[deviceId]
            if (window) window.finish(false)
        }
        function onChanged() {
            if (endInbound.opened && !root.bridge.canDisconnect) endInbound.close()
            if (!root.installOrigin) return
            const phase = root.bridge.update.state
            if (!root.intentMatches() || !["available", "downloading", "ready"].includes(phase)
                    || (phase === "available" && root.intentDownloadId)
                    || ((root.preflightRequestId || root.updateConfirmVisible) && phase !== "ready")) {
                root.clearUpdateIntent()
            } else if (root.installAfterDownload && phase === "ready") {
                Qt.callLater(root.maybeInstallDownload)
            }
        }
        function onUpdateOperationReceipt(receipt) {
            if (!receipt.requestId) return
            const download = receipt.operation === "download-update" && receipt.requestId === root.intentRequestId
            const preparing = receipt.operation === "prepare-update" && receipt.requestId === root.preflightRequestId
            if (!download && !preparing) return
            if (receipt.status === "cancelled") {
                root.clearUpdateIntent()
            } else if (receipt.status === "rejected" || receipt.status === "failed") {
                root.blockInstall(receipt.reason)
            } else if (download && receipt.status === "accepted" && !root.intentDownloadId) {
                if (!root.intentMatches() || !receipt.downloadId || receipt.releaseId !== root.intentReleaseId) {
                    root.clearUpdateIntent()
                    return
                }
                root.intentDownloadId = receipt.downloadId
                root.installAfterDownload = true
                Qt.callLater(root.maybeInstallDownload)
            }
        }
        function onBoundUpdatePreflightReady(requestId, preflight) {
            if (!requestId || requestId !== root.preflightRequestId || !root.intentMatches()
                    || (preflight.releaseId || "") !== root.intentReleaseId) return
            root.preflightRequestId = ""
            if (preflight.blocked || (root.intentReleaseId && !preflight.preflightId)) {
                root.blockInstall(preflight.blockReason)
                return
            }
            root.preflightId = preflight.preflightId || ""
            if (preflight.needsConfirmation) {
                updateConfirmDialog.summary = preflight.sessionSummary || qsTr("当前存在活动远程会话")
                updateConfirmDialog.open()
            } else {
                root.applyPreflight(false)
            }
        }
        function onPreferenceFinished(op, ok) {
            if (op === "set-theme-mode") root.pendingTheme = ""
        }
        function onDevicesChanged() {
            if (!root.bridge.devices.some(row => row.deviceId === root.selectedId)) root.selectedId = ""
            if (unpairDialog.visible && !root.bridge.devices.some(row => row.deviceId === unpairDialog.peerId))
                unpairDialog.close()
        }
    }
    Connections {
        target: root.shell
        function onExitViewerFullscreenRequested() {
            for (const window of root.fullscreenViewers) window.exitFullscreen()
        }
        function onShuttingDown() {
            root.closingViewers = true
            root.focusedViewerId = ""
            root.showUpdatesAfterModal = false
            root.clearUpdateIntent()
            for (const window of Object.values(root.viewerWindows))
                window.finish(false, root.bridge.updateHandoffCommitted)
        }
        function onSettingsRequested() { if (!root.otherModal) settings.showPage(0) }
        function onUpdatesRequested() { if (!root.otherModal) settings.openUpdates() }
        function onInstallUpdateRequested() { root.requestBoundInstall("tray") }
    }
    function toggleMaximized() {
        if (visibility === Window.Maximized) showNormal()
        else showMaximized()
    }
    function requestClose() {
        if (updateConfirmDialog.visible) { clearUpdateIntent(); return }
        if (closePrompt.visible) { closePrompt.dismiss(); return }
        if (settings.visible) { settings.done(); return }
        if (deviceMedia.visible) { deviceMedia.close(); return }
        if (sendDialog.visible) { sendDialog.close(); return }
        if (fileManagerDialog.visible) { fileManagerDialog.requestClose(); return }
        if (pairDialog.visible) { pairDialog.close(); return }
        if (unpairDialog.visible) { unpairDialog.close(); return }
        if (managedPair.visible) { managedPair.close(); return }
        if (endInbound.visible) { endInbound.close(); return }
        if (workspace.hostGroupItem?.hasModal) { workspace.hostGroupItem.closeDialog(); return }
        clearUpdateIntent()
        if (shell.trayAvailable && !bridge.closeModeConfigured) closePrompt.open()
        else shell.closeWindow()
    }
    ClosePromptDialog { id: closePrompt; bridge: root.bridge; shell: root.shell }
    FileManagerDialog { id: fileManagerDialog; bridge: root.bridge }
    PairDeviceDialog {
        id: pairDialog; bridge: root.bridge
        onUnpairRequested: (id, name) => {
            // Closing resets the one-time code and refreshes the trusted device list.
            pairDialog.close()
            unpairDialog.peerId = id
            unpairDialog.peerName = name
            unpairDialog.open()
        }
        onOpenSettingsRequested: pageIndex => {
            pairDialog.close()
            settings.showPage(pageIndex)
        }
    }
    Views.KleinDialog {
        dialogRole: "alert"
        id: managedPair
        objectName: "managedPairDialog"
        title: qsTr("通过系统服务配对")
        readonly property var info: root.bridge.pairState
        readonly property bool confirming: info.phase === "approval-pending"
        readonly property bool terminal: ["committed", "cancelled", "failed"].includes(info.phase)
        readonly property bool approving: root.bridge.approvalPending
        onApprovingChanged: if (visible && approving) close()
        onAboutToShow: if (terminal && !root.bridge.busy) root.bridge.resetPair()
        onClosed: {
            if (approving) return
            if (info.active && info.phase !== "committing") root.bridge.cancelPair()
            else if (terminal && !root.bridge.busy) root.bridge.resetPair()
        }
        contentItem: ColumnLayout {
            spacing: 12
            Views.PlainLabel {
                Layout.fillWidth: true
                wrapMode: Text.Wrap
                color: managedPair.info.error ? Views.Theme.danger : Views.Theme.secondary
                text: managedPair.info.error || (managedPair.info.phase === "waiting"
                    ? qsTr("请在另一台设备上输入配对码，剩余 %1 秒。").arg(managedPair.info.expiresInSec)
                    : managedPair.info.phase === "connecting" ? qsTr("正在建立配对连接…")
                    : managedPair.info.phase === "committing" ? qsTr("系统服务正在保存配对…")
                    : managedPair.info.notice || qsTr("请在常规与权限中申请操作权限。"))
            }
            Views.PlainLabel {
                Layout.fillWidth: true
                visible: managedPair.confirming
                wrapMode: Text.WrapAnywhere
                font.family: Views.Theme.monoFontFamily
                text: managedPair.info.peerId || ""
            }
            Views.KleinField {
                Layout.fillWidth: true
                visible: managedPair.confirming || managedPair.info.phase === "waiting"
                readOnly: true; selectByMouse: true
                Accessible.name: managedPair.confirming ? qsTr("安全核对码") : qsTr("一次性配对码")
                font.family: Views.Theme.monoFontFamily; font.pixelSize: Views.Theme.title
                text: managedPair.info.sas || managedPair.info.code || ""
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                text: managedPair.info.active ? qsTr("取消配对") : qsTr("关闭")
                enabled: !root.bridge.busy && managedPair.info.phase !== "committing"
                onClicked: managedPair.close()
            }
            Views.ViewButton {
                objectName: "managedStartPairButton"
                visible: managedPair.info.phase === "idle"
                enabled: !!managedPair.info.canPairServer && !root.accessBlocked && !root.bridge.busy && !managedPair.approving
                variant: "primary"; text: qsTr("生成配对码")
                onClicked: root.bridge.startPair({role: "host", transport: "signal_server"})
            }
            Views.ViewButton {
                objectName: "managedConfirmPairButton"
                visible: managedPair.confirming
                enabled: !root.accessBlocked && !root.bridge.busy && !managedPair.approving
                variant: "primary"; text: qsTr("安全码一致，请求管理员确认")
                onClicked: root.bridge.confirmPair()
            }
        }
    }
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
            Views.ViewButton {
                id: topUpdateButton
                objectName: "topUpdateButton"
                readonly property bool downloading: root.updateInfo.state === "downloading"
                readonly property bool ready: root.updateInfo.state === "ready"
                readonly property bool compact: root.width < 700
                readonly property bool critical: root.updateInfo.signatureVerified === true
                    && root.updateInfo.securityCritical === true
                readonly property string description: root.updateInfo.checkingInBackground ? qsTr("正在后台复查更新…")
                    : root.installing ? qsTr("正在安装更新…")
                    : downloading ? qsTr("查看下载进度 · %1").arg(text)
                    : ready ? qsTr("重启以更新")
                    : root.updateInfo.updateNegotiated && !root.updateInfo.manualDownloadOnly ? qsTr("下载并安装更新") : qsTr("下载更新")
                visible: root.hasUpdate
                enabled: visible && root.bridge.updateEnabled && !root.installing && !root.preflightRequestId
                    && !root.updateInfo.checkingInBackground && (downloading || !root.intentRequestId)
                implicitHeight: 30
                horizontalPadding: compact ? 7 : 9
                variant: "quiet"
                text: root.installing ? qsTr("安装中") : ready ? qsTr("重启以更新")
                    : downloading ? (root.updateInfo.progress >= 99 ? qsTr("校验中") : root.updateInfo.progress + "%")
                    : qsTr("更新")
                Accessible.name: description
                Accessible.description: critical ? qsTr("重要安全更新可用") : ""
                contentItem: Row {
                    spacing: 5
                    UtilityIcon {
                        anchors.verticalCenter: parent.verticalCenter
                        width: 16; height: 16
                        glyph: root.installing || topUpdateButton.ready ? "refresh" : "download"
                        ink: topUpdateButton.enabled ? Views.Theme.accentText : Views.Theme.muted
                    }
                    Views.PlainLabel {
                        visible: !topUpdateButton.compact && !topUpdateButton.downloading
                        anchors.verticalCenter: parent.verticalCenter
                        text: topUpdateButton.text
                        font: topUpdateButton.font
                        color: topUpdateButton.enabled ? Views.Theme.accentText : Views.Theme.muted
                    }
                    Views.PlainLabel {
                        objectName: "topUpdateProgress"
                        visible: !topUpdateButton.compact && topUpdateButton.downloading
                        anchors.verticalCenter: parent.verticalCenter
                        text: topUpdateButton.text
                        font.pixelSize: Views.Theme.compact
                        font.family: Views.Theme.monoFontFamily
                        color: Views.Theme.accentText
                    }
                    UtilityIcon {
                        objectName: "topUpdateSecurityIndicator"
                        visible: topUpdateButton.critical
                        anchors.verticalCenter: parent.verticalCenter
                        width: 16; height: 16
                        glyph: "shield"; ink: Views.Theme.danger
                        Accessible.name: qsTr("重要安全更新可用")
                    }
                }
                ToolTip {
                    id: topUpdateTip
                    objectName: "topUpdateTip"
                    visible: topUpdateButton.hovered || backgroundCheckHover.hovered
                    delay: 450
                    text: topUpdateButton.critical && !root.updateInfo.checkingInBackground
                        ? qsTr("重要安全更新可用") : topUpdateButton.description
                    contentItem: Views.PlainLabel { text: topUpdateTip.text; font.pixelSize: Views.Theme.caption }
                    background: Rectangle {
                        color: Views.Theme.surface; border.color: Views.Theme.lineStrong; radius: Views.Theme.radius
                    }
                }
                onClicked: {
                    if (downloading) settings.showPage(1)
                    else if (ready) root.requestBoundInstall("toolbar")
                    else root.startBoundDownloadAndInstall("toolbar")
                }
            }
            ThemeToggleButton {
                reducedMotion: root.reducedMotion
                enabled: root.bridge.preferencesAvailable && !root.bridge.busy && !reveal.visible
                onClicked: {
                    const point = mapToItem(reveal, width / 2, height / 2)
                    if (!root.reducedMotion) reveal.captureAndReveal(point.x, point.y)
                    root.pendingTheme = Views.Theme.darkMode ? "light" : "dark"
                    root.bridge.setThemeMode(root.pendingTheme)
                }
            }
        }
        // A disabled button does not receive hover events for its tooltip.
        Item {
            visible: topUpdateButton.visible && !!root.updateInfo.checkingInBackground
            x: actions.x + topUpdateButton.x; y: actions.y + topUpdateButton.y
            width: topUpdateButton.width; height: topUpdateButton.height
            HoverHandler { id: backgroundCheckHover }
        }
        WindowControls {
            id: windowButtons
            anchors.right: parent.right
            targetWindow: root
            buttonWidth: 46
            buttonHeight: bar.height
            onCloseRequested: root.close()
        }
        Rectangle { anchors.bottom: parent.bottom; height: 1; width: parent.width; color: Views.Theme.line }
    }

    component ManagedBanner: Rectangle {
        property bool waiting: false
        property alias text: label.text
        width: parent.width
        implicitHeight: label.implicitHeight + 16
        color: waiting ? Views.Theme.inset : Views.Theme.warningBg
        Views.PlainLabel {
            id: label
            anchors.centerIn: parent
            width: parent.width - 32
            wrapMode: Text.Wrap; elide: Text.ElideNone
            color: parent.waiting ? Views.Theme.secondary : Views.Theme.warningText; font.pixelSize: Views.Theme.compact
        }
        Rectangle { anchors.bottom: parent.bottom; width: parent.width; height: 1; color: parent.waiting ? Views.Theme.line : Views.Theme.warningBorder }
    }
    Column {
        id: serviceNotices
        width: parent.width
        ManagedBanner {
            objectName: "managedRecoveryBanner"
            visible: root.bridge.recoveryRequired
            text: qsTr("托管状态需要离线恢复。请在「设置 → 常规与权限」查看服务状态，并联系管理员修复安装。恢复前无法连接或配对。")
        }
        ManagedBanner {
            objectName: "managedUpgradeBanner"
            visible: root.bridge.upgradeRequired
            text: qsTr("托管数据格式比当前客户端更新。请先升级 LandRemote，再连接或配对。")
        }
        ManagedBanner {
            objectName: "managedApprovalBanner"
            waiting: true
            visible: root.bridge.managedMode && root.bridge.approvalPending
            text: qsTr("正在等待管理员通过 Windows 用户账户控制 (UAC) 批准请求（%1）。仍可停止共享或切换为仅观看。")
                .arg(root.bridge.approvalStatus || qsTr("待批准"))
        }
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
                    color: root.startFailed ? Views.Theme.danger
                        : root.accessBlocked || root.conflict ? Views.Theme.warningText : Views.Theme.ink
                    Layout.fillWidth: true
                    horizontalAlignment: Text.AlignHCenter
                    text: root.startFailed ? qsTr("后台系统服务启动失败")
                        : !root.bridge.updateEnabled ? qsTr("工作台暂不可用")
                        : root.accessBlocked ? root.serviceStatus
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
                    objectName: "managedSubtitle"
                    text: root.startFailed || !root.bridge.updateEnabled ? root.bridge.message
                        : root.accessBlocked ? (root.updateInfo.installNotice || qsTr("当前无法连接或配对。"))
                        : root.conflict ? qsTr("请在已打开的 LandRemote 实例中管理设备和远控会话。")
                        : qsTr("连接后将自动显示已配对设备。")
                }
                RowLayout {
                    Layout.alignment: Qt.AlignHCenter; Layout.topMargin: 10; spacing: 8
                    Views.ViewButton {
                        objectName: "managedPairButton"
                        visible: !root.bridge.managedMode && root.bridge.mode === "service-controller" && !!root.bridge.pairState.canPairDirect
                        enabled: !root.bridge.busy && !root.accessBlocked
                        text: qsTr("配对新设备")
                        onClicked: pairDialog.open()
                    }
                    Views.ViewButton {
                        objectName: "managedUpdates"; text: qsTr("检查更新")
                        variant: root.startFailed ? "quiet" : "primary"
                        onClicked: settings.showPage(1)
                    }
                    Views.ViewButton {
                        objectName: "managedSettings"
                        text: qsTr("打开设置")
                        variant: root.startFailed ? "primary" : "secondary"
                        onClicked: settings.showPage(0)
                    }
                }
            }
        }
    }

    Views.DeviceWorkspace {
        id: workspace
        objectName: "deviceWorkspace"
        anchors.fill: parent; anchors.topMargin: serviceNotices.height
        // An unobserved peer may be tried, but is never advertised as online.
        devices: !root.managedInstallation ? root.bridge.devices : root.bridge.devices.map(row =>
            row.phase === "ready" && row.canAttemptViewer === false ? Object.assign({}, row, {phase: "unknown"}) : row)
        selectedId: root.selectedId
        activeViewerIds: Object.keys(root.viewerWindows)
        viewerModes: {
            const modes = Object.create(null)
            for (const session of root.bridge.viewerSessions) {
                const window = root.viewerWindows[session.deviceId]
                modes[session.deviceId] = !window || session.state === "closing" || session.state === "closed" ? "closing"
                    : window.reconnecting || session.state === "reconnecting" ? "reconnecting"
                    : window.descriptor.readOnly || session.readOnly ? "readOnly"
                    : window.canControl ? "control" : ""
            }
            return modes
        }
        actionsEnabled: root.bridge.controllerAvailable && !root.bridge.busy && !root.accessBlocked
        assistanceEnabled: !root.managed && !root.accessBlocked
        hostGroupContent: Views.HostGroupWorkspace {
            bridge: root.bridge
            gutter: workspace.gutter
        }
        onAssistanceOpened: root.checkAssistClipboard()
        assistanceContent: Views.AssistWorkspace {
            id: assistance
            assistState: root.bridge.assistState
            busy: !workspace.actionsEnabled
            gutter: workspace.gutter
            onEnabledRequested: enabled => root.bridge.setAssistEnabled(enabled)
            onRefreshRequested: root.bridge.refreshAssistCode()
            onRefreshPolicyRequested: policy => root.bridge.setAssistRefreshPolicy(policy)
            onCopyInviteRequested: if (root.bridge.copyAssistInvite()) assistance.showCopied()
            onConnectRequested: (targetId, code, readOnly) => root.bridge.startAssistConnect(targetId, code, readOnly)
            onDisconnectRequested: root.bridge.disconnectAssistOutbound()
            onRemoveRecentRequested: targetId => root.bridge.removeAssistRecent(targetId)
            onClearRecentRequested: root.bridge.clearAssistRecent()
        }
        updateAvailable: root.hasUpdate
        managedContent: root.managed ? managedState : null
        canvasFooter: statusFooter
        refreshEnabled: actionsEnabled
        refreshing: root.bridge.refreshing
        settingsEnabled: root.bridge.controllerAvailable
        onRefreshRequested: root.bridge.refresh()
        onPairRequested: {
            if (root.accessBlocked) return
            if (root.bridge.managedMode) managedPair.open()
            else pairDialog.open()
        }
        onSettingsRequested: settings.showPage(0)
        onSelectionRequested: id => root.selectedId = id
        onStartRequested: id => root.bridge.startDevice(id, false)
        onReadOnlyRequested: id => root.bridge.startDevice(id, true)
        onRevealViewerRequested: id => root.revealViewer(id)
        onClipboardRequested: value => root.bridge.setClipboardSync(root.selectedId, value)
        onFileTransferRequested: value => root.bridge.setFileTransfer(root.selectedId, value)
        onSuperScreenRequested: value => root.bridge.setSuperScreenOnConnect(root.selectedId, value)
        onMediaRequested: {
            deviceMedia.outputEdited = false
            deviceMedia.draft = Object.assign({}, root.selectedPrefs)
            deviceMedia.open()
            root.bridge.listAudioOutputs()
        }
        onFileManagerRequested: root.openFileManager(root.selectedId, workspace.device ? workspace.device.name : "")
        onUnpairRequested: (id, name) => {
            unpairDialog.peerId = id
            unpairDialog.peerName = name
            unpairDialog.open()
        }
        onSendFilesRequested: {
            sendDialog.peer = root.selectedId
            sendDialog.peerName = workspace.device?.name || root.selectedId
            sendDialog.sessionId = root.viewerWindows[root.selectedId]?.descriptor.sessionId || ""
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
                RowLayout {
                    id: attempt
                    readonly property bool canTry: workspace.device?.canAttemptViewer === true
                    visible: !workspace.showingAssistance && !workspace.showingHostGroup && root.bridge.managedMode && !root.accessBlocked && workspace.phase === "unknown"
                        && workspace.device?.canAttemptViewer !== undefined
                    Layout.fillWidth: true; Layout.margins: 8
                    Views.PlainLabel {
                        objectName: "managedViewerHint"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        wrapMode: Text.Wrap; color: attempt.canTry ? Views.Theme.secondary : Views.Theme.warningText
                        font.pixelSize: Views.Theme.compact
                        text: attempt.canTry ? qsTr("设备在线状态未知，可尝试连接。") : qsTr("系统服务暂不允许连接此设备。")
                    }
                    Views.ViewButton {
                        objectName: "managedAttemptViewerButton"
                        visible: attempt.canTry; enabled: workspace.actionsEnabled
                        text: qsTr("尝试连接"); variant: "primary"
                        onClicked: root.bridge.startDevice(root.selectedId, false)
                    }
                    Views.ViewButton {
                        objectName: "managedReadOnlyButton"
                        visible: attempt.canTry; enabled: workspace.actionsEnabled
                        text: qsTr("只读观察")
                        onClicked: root.bridge.startDevice(root.selectedId, true)
                    }
                }
                RowLayout {
                    id: progressRow
                    readonly property var info: !root.bridge.transfer.deviceId || root.bridge.transfer.deviceId === root.selectedId
                        ? root.bridge.transfer : ({})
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
                        indeterminate: !!progressRow.info.active && !(progressRow.info.bytesTotal > 0)
                        value: progressRow.info.bytesTotal > 0 ? progressRow.info.bytesTransferred / progressRow.info.bytesTotal : progressRow.info.state === "complete" ? 1 : 0
                    }
                    Views.PlainLabel {
                        textRole: "numeric"
                        text: Views.TransferFormat.size(progressRow.info.bytesTransferred || 0) + " / "
                            + Views.TransferFormat.size(progressRow.info.bytesTotal)
                        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                    }
                    Views.ViewButton {
                        objectName: "cancelTransfer"; text: qsTr("取消传输"); visible: !!progressRow.info.active
                        enabled: !root.bridge.busy; onClicked: root.bridge.cancelTransfer()
                    }
                }
                Rectangle {
                    id: assistSharing
                    readonly property var stateInfo: root.bridge.assistState
                    visible: !root.bridge.canDisconnect && stateInfo.inboundActive
                    Layout.fillWidth: true
                    implicitHeight: assistActions.implicitHeight + 14
                    color: Views.Theme.warningBg
                    Rectangle { width: parent.width; height: 1; color: Views.Theme.warningBorder }
                    RowLayout {
                        id: assistActions
                        anchors.verticalCenter: parent.verticalCenter
                        x: Views.Theme.spaceLG
                        width: parent.width - 2 * x
                        spacing: Views.Theme.spaceSM
                        UtilityIcon {
                            implicitWidth: 18; implicitHeight: 18
                            glyph: "shield"; ink: Views.Theme.warning
                        }
                        Views.PlainLabel {
                            objectName: "assistInboundStatus"
                            Layout.fillWidth: true
                            text: assistSharing.stateInfo.inboundControlPolicy === "read-only"
                                ? qsTr("临时远程协助中 · 仅观看") : qsTr("临时远程协助中 · 允许键鼠")
                            color: Views.Theme.warningText
                            font.pixelSize: Views.Theme.compact; font.weight: Font.DemiBold
                        }
                        Views.ViewButton {
                            objectName: "assistRevokeInbound"
                            visible: assistSharing.stateInfo.inboundCanRevoke
                            enabled: workspace.actionsEnabled
                            text: qsTr("撤销键鼠")
                            onClicked: root.bridge.setAssistInboundControl("read-only")
                        }
                        Views.ViewButton {
                            objectName: "assistEndInbound"
                            enabled: workspace.actionsEnabled && assistSharing.stateInfo.inboundCanDisconnect
                            text: qsTr("停止共享"); role: "destructive"
                            onClicked: root.bridge.disconnectAssistInbound()
                        }
                    }
                }
                Views.InboundBanner {
                    Layout.fillWidth: true
                    sharing: root.bridge.canDisconnect
                    status: root.bridge.inboundStatus
                    controllerName: root.bridge.activeInbound.name || ""
                    canRevoke: root.bridge.canRevokeControl && root.bridge.activeInbound.controlPolicy !== "read-only"
                    busy: root.bridge.busy
                    onRevokeRequested: root.bridge.setControlPolicy("read-only")
                    onDisconnectRequested: endInbound.open()
                    details: RowLayout {
                        spacing: 6
                        Views.StatusBadge {
                            objectName: "serviceBadge"
                            text: root.serviceStatus
                            tone: root.serviceTone
                        }
                        Views.ViewButton {
                            id: serviceLink
                            objectName: "serviceWarningLink"
                            visible: !root.bridge.serviceRunning && root.bridge.updateEnabled && !root.conflict
                            variant: "quiet"
                            implicitHeight: 24
                            horizontalPadding: 6
                            text: qsTr("恢复系统服务")
                            contentItem: Views.PlainLabel {
                                text: serviceLink.text
                                font.pixelSize: Views.Theme.caption
                                color: Views.Theme.warningText
                                verticalAlignment: Text.AlignVCenter
                            }
                            onClicked: settings.showPage(0)
                        }
                        Views.PlainLabel {
                            objectName: "localHostStatus"
                            visible: root.bridge.hostObservable
                            Layout.minimumWidth: 0
                            Layout.maximumWidth: firewallLink.visible ? 160 : root.narrow ? 210 : 360
                            elide: Text.ElideRight
                            font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                            text: root.bridge.host ? qsTr("· %1").arg(root.bridge.host) : qsTr("· 后台服务")
                        }
                        Views.ViewButton {
                            id: firewallLink
                            objectName: "firewallWarningLink"
                            readonly property string status: root.bridge.firewallStatus.status || ""
                            visible: status === "blocked_auto" || status === "missing_allow" || status === "blocked_custom"
                            variant: "quiet"
                            implicitHeight: 24
                            horizontalPadding: 6
                            text: status === "blocked_custom" ? qsTr("防火墙策略受限 · 查看") : qsTr("防火墙可能拦截入站 · 去修复")
                            contentItem: Views.PlainLabel {
                                text: firewallLink.text
                                font.pixelSize: Views.Theme.caption
                                color: Views.Theme.warningText
                                verticalAlignment: Text.AlignVCenter
                            }
                            onClicked: settings.showPage(2)
                        }
                        Views.PlainLabel {
                            id: feedback
                            objectName: "feedback"
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                            horizontalAlignment: Text.AlignRight
                            readonly property string rawText: root.bridge.busy ? qsTr("正在处理请求…")
                                : root.managed ? "" : root.bridge.message
                                    || (root.bridge.canDisconnect || assistSharing.visible ? "" : root.bridge.inboundStatus)
                            text: rawText.replace(/\r?\n/g, " · ")
                            maximumLineCount: 1
                            elide: Text.ElideRight
                            HoverHandler { id: feedbackHover }
                            ToolTip {
                                objectName: "feedbackToolTip"
                                visible: feedbackHover.hovered && (feedback.truncated || feedback.text !== feedback.rawText)
                                text: feedback.rawText
                                delay: 550
                                width: Math.min(implicitWidth, root.width - 32)
                                contentItem: Views.PlainLabel {
                                    text: feedback.rawText; wrapMode: Text.Wrap; elide: Text.ElideNone; font.pixelSize: Views.Theme.caption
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
                outputState: root.viewerWindows[root.selectedId]?.output || ({})
                experimentalFeatures: root.bridge.experimentalFeatures
                monitorRefreshHz: root.shell.currentScreen && root.shell.currentScreen.refreshRate > 1
                    ? Math.round(root.shell.currentScreen.refreshRate) : 60
                onEdited: change => {
                    if ("audioOutputDeviceId" in change) deviceMedia.outputEdited = true
                    deviceMedia.draft = Object.assign({}, deviceMedia.draft, change)
                }
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                text: qsTr("取消")
                onClicked: deviceMedia.reject()
            }
            Views.ViewButton {
                role: "primary"; objectName: "saveDeviceMedia"; text: qsTr("保存")
                enabled: root.bridge.controllerAvailable && !root.bridge.busy && !!workspace.device
                onClicked: deviceMedia.accept()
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
        property string peerName
        property string sessionId
        title: qsTr("发送文件到 %1").arg(peerName)
        width: Math.min(420, root.width - 40)
        contentItem: ColumnLayout {
            Views.PlainLabel { text: qsTr("对方保存目录（可选）") }
            Views.KleinField { id: destDir; objectName: "transferDestDir"; Layout.fillWidth: true; placeholderText: qsTr("留空默认保存到对方下载目录") }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton { text: qsTr("取消"); onClicked: sendDialog.close() }
            Views.ViewButton {
                text: qsTr("选择文件…"); role: "primary"
                enabled: !sendDialog.sessionId || root.viewerWindows[sendDialog.peer]?.descriptor.sessionId === sendDialog.sessionId
                onClicked: {
                    const peer = sendDialog.peer, session = sendDialog.sessionId, dir = destDir.text
                    sendDialog.close()
                    const paths = root.bridge.pickFiles()
                    // The native picker runs a nested event loop. A replacement
                    // session on the same device must not inherit this request.
                    if (paths.length && (root.viewerWindows[peer]?.descriptor.sessionId || "") === session)
                        root.bridge.sendFiles(peer, paths, dir)
                }
            }
        }
    }
    Views.KleinDialog {
        dialogRole: "alert"
        id: unpairDialog; objectName: "unpairDeviceDialog"
        property string peerId: ""
        property string peerName: ""
        title: qsTr("解除配对？")
        contentItem: ColumnLayout {
            spacing: Views.Theme.spaceMD
            RowLayout {
                Layout.fillWidth: true; spacing: 8
                Views.PlainLabel {
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    wrapMode: Text.Wrap
                    font.weight: Font.DemiBold
                    text: unpairDialog.peerName || qsTr("未命名设备")
                }
                Views.PlainLabel {
                    font.family: Views.Theme.monoFontFamily
                    font.pixelSize: Views.Theme.caption
                    color: Views.Theme.secondary
                    text: unpairDialog.peerId.slice(0, 12)
                }
            }
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap
                color: Views.Theme.secondary
                text: root.bridge.managedMode
                    ? qsTr("系统服务将撤销整项配对并移除专属偏好。当前版本无法恢复该设备 ID 的授权。")
                    : qsTr("将立即断开与该设备的连接、移除本机配对及专属偏好。设备组授权不受影响。")
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton { objectName: "cancelUnpairButton"; text: qsTr("取消"); onClicked: unpairDialog.close() }
            Views.ViewButton {
                objectName: "confirmUnpairButton"; text: qsTr("解除配对"); role: "destructive"
                enabled: root.bridge.controllerAvailable && !root.bridge.busy && !!unpairDialog.peerId
                    && root.bridge.devices.some(row => row.deviceId === unpairDialog.peerId)
                onClicked: {
                    const target = unpairDialog.peerId
                    unpairDialog.close()
                    root.bridge.unpairDevice(target)
                }
            }
        }
    }
    Views.KleinDialog {
        dialogRole: "alert"
        id: endInbound; objectName: "endInboundDialog"
        title: qsTr("停止共享屏幕？")
        contentItem: ColumnLayout {
            spacing: Views.Theme.spaceMD
            Views.PlainLabel { Layout.fillWidth: true; wrapMode: Text.Wrap; text: qsTr("这会结束对方对本机的观看和控制，不会关闭你正在查看的其他设备。") }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton { text: qsTr("取消"); onClicked: endInbound.close() }
            Views.ViewButton { objectName: "confirmDisconnect"; text: qsTr("停止共享"); role: "destructive"; enabled: root.bridge.canDisconnect && !root.bridge.busy; onClicked: { endInbound.close(); root.bridge.disconnectSession() } }
        }
    }
    SettingsDialog {
        id: settings
        bridge: root.bridge
        shell: root.shell
        updateController: root
        serviceStatus: root.serviceStatus
        serviceTone: root.serviceTone
        onOnUpdatePageChanged: {
            if (!onUpdatePage) {
                root.updateBlockReason = ""
                if (root.installOrigin === "pane") root.clearUpdateIntent()
            }
        }
    }
    Views.KleinDialog {
        dialogRole: "alert"
        id: updateConfirmDialog
        objectName: "updateConfirmDialog"
        property string summary
        property var previousFocus: null
        title: qsTr("安装更新并断开远程连接？")
        closePolicy: Popup.CloseOnEscape
        onAboutToShow: previousFocus = root.activeFocusItem
        onClosed: {
            root.clearUpdateIntent()
            summary = ""
            if (root.visible && !root.otherModal) {
                if (previousFocus && previousFocus.visible && previousFocus.enabled)
                    previousFocus.forceActiveFocus()
                else if (!settings.visible && topUpdateButton.visible && topUpdateButton.enabled)
                    topUpdateButton.forceActiveFocus()
            }
            previousFocus = null
        }
        contentItem: ColumnLayout {
            spacing: Views.Theme.spaceMD
            Views.PlainLabel {
                objectName: "updateSessionSummary"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.Wrap; color: Views.Theme.warningText; font.bold: true
                text: updateConfirmDialog.summary
            }
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.Wrap; elide: Text.ElideNone; lineHeight: 1.3
                color: Views.Theme.secondary
                text: (root.updateInfo.uacFreeEligible === true
                    ? qsTr("将通过系统服务静默安装，无需管理员确认。")
                    : qsTr("将先请求 Windows 管理员授权。"))
                    + qsTr("安装会断开当前远程连接、恢复本机显示器并重启 LandRemote 与系统服务。更新完成后即可重新连接。")
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "updateConfirmCancelButton"; text: qsTr("取消")
                Layout.preferredWidth: 86
                onClicked: root.clearUpdateIntent()
            }
            Views.ViewButton {
                objectName: "updateConfirmProceedButton"; text: qsTr("继续安装"); variant: "primary"
                enabled: updateConfirmDialog.visible && !root.bridge.busy && !root.updateInfo.revalidating
                    && root.updateInfo.state === "ready" && root.intentMatches()
                onClicked: root.applyPreflight(true)
            }
        }
    }
}
