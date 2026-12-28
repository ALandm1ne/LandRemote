pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

Views.KleinDialog {
    id: settings
    objectName: "settingsDialog"
    required property var bridge
    required property var shell
    required property var updateController
    required property string serviceStatus
    required property string serviceTone
    readonly property bool editable: initial !== null && bridge.preferencesAvailable && !saving && !updates.installing && !bridge.serviceBusy
    readonly property bool canSave: editable && !bridge.busy && !(updates.dirty && updates.active) && (!signalPane.dirty || signalPane.valid) && (!diagPane.dirty || diagPane.valid)
    property string draftClose
    property string draftPolicy
    property bool draftExperimental
    property bool draftHud
    property string draftOutput: ""
    property bool draftMuted
    property bool draftDark
    property bool draftHostClipboard
    property var initial: null
    readonly property var draft: ({
        "set-close-mode": draftClose,
        "set-theme-mode": draftDark ? "dark" : "light",
        "set-host-clipboard-allowed": draftHostClipboard,
        "set-hud-visible": draftHud,
        "set-experimental-features": draftExperimental,
        "set-audio-output": draftOutput,
        "set-audio-volume": Math.round(settingsVolume.value),
        "set-audio-mute": draftMuted,
        "set-control": draftPolicy
    })
    readonly property var changes: initial ? Object.keys(draft).filter(op => draft[op] !== initial[op]) : []
    readonly property bool dirty: visible && (changes.length > 0 || updates.dirty || signalPane.dirty || diagPane.dirty)
    readonly property bool onUpdatePage: visible && tabs.currentIndex === 1
    readonly property bool serviceModal: bridge.serviceBusy || serviceConfirmDialog.visible
    readonly property bool peerModal: peerConfirmDialog.visible
    readonly property bool canManageService: editable && !bridge.busy && !dirty
    readonly property bool canManagePeers: editable && !bridge.busy && !dirty && bridge.controllerAvailable
    readonly property bool canResetIdentity: editable && !bridge.busy && !dirty && bridge.mode === "resident" && !bridge.serviceRunning
    property string serviceMessage: ""
    property bool serviceError: false
    property string peerMessage: ""
    property bool peerError: false
    readonly property bool conflictingModal: unsaved.visible || signalPane.confirming || settingsOutput.popupOpen || serviceModal || peerModal
    readonly property bool confirmingUpdate: updateController.updateConfirmVisible
    readonly property bool probeOnEntry: onUpdatePage && updates.canProbe
    onProbeOnEntryChanged: if (probeOnEntry) Qt.callLater(settings.probeSources)
    function probeSources() {
        if (probeOnEntry && updates.info.autoCheckEffective) bridge.probeUpdateSources(false)
    }
    // Refresh once per dialog session, when General is first visited.
    property bool cacheClearing: false
    property string cacheResult: ""
    function cacheSize(bytes) {
        if (bytes === undefined) return "—"
        const units = ["B", "KB", "MB", "GB", "TB"]
        let i = 0
        while (bytes >= 1024 && i < units.length - 1) { bytes /= 1024; ++i }
        return bytes.toFixed(i ? 1 : 0) + " " + units[i]
    }
    function loadPage(index) {
        if (index === 0) {
            loadOutputs()
            cacheResult = ""
            bridge.getCacheInfo()
        } else if (index === 2) {
            if (!signalPane.dirty) bridge.getSignalConfig()
            bridge.getFirewallStatus()
        } else if (index === 3 && !diagPane.dirty) bridge.getDiagConfig()
    }
    property bool outputsRequested: false
    function loadOutputs() {
        if (outputsRequested || tabs.currentIndex !== 0) return
        outputsRequested = true
        bridge.listAudioOutputs()
    }
    property string pending: ""
    property bool checkAfterSave: false
    property bool closeAfterSave: true
    readonly property bool saving: pending !== ""
    property string saveError: ""
    property var previousFocus: null
    readonly property bool compact: width < 560
    width: Math.min(680, parent.width - 32)
    height: Math.min(560, parent.height - 32)
    padding: 1; topPadding: 2
    closePolicy: dirty || saving || confirmingUpdate || signalPane.confirming || serviceModal || peerModal ? Popup.NoAutoClose : Popup.CloseOnEscape | Popup.CloseOnPressOutside
    Overlay.modal: Rectangle {
        color: Views.Theme.scrim
        // Qt 6.8 filters presses on the dimmer before its children receive them.
        // Extend the popup's background hit area over the scrim instead.
        MouseArea {
            id: backdrop
            parent: settings.background
            x: -settings.x; y: -settings.y
            width: settings.parent.width; height: settings.parent.height
            enabled: settings.opened && settings.dirty && !settings.saving && !settings.conflictingModal && !settings.confirmingUpdate
            containmentMask: QtObject {
                function contains(p: point): bool {
                    return !settings.background.contains(backdrop.mapToItem(settings.background, p))
                }
            }
            onClicked: settings.done()
        }
    }

    function showPage(index) {
        if (conflictingModal || confirmingUpdate || saving) return
        tabs.currentIndex = index
        if (!visible) open()
    }
    function openUpdates() {
        if (conflictingModal || confirmingUpdate || saving) return
        showPage(1)
        // Keep a verified installer available for retry after a declined UAC prompt.
        if (updates.phase !== "ready" && !dirty && !updates.active && bridge.preferencesAvailable) checkUpdate()
    }
    function checkUpdate() {
        updateController.clearUpdateIntent()
        bridge.checkUpdate()
    }
    function loadDraft() {
        if (initial || !bridge.preferencesAvailable) return
        draftClose = bridge.closeModeConfigured ? bridge.closeMode : "ask"
        draftPolicy = bridge.controlPolicy
        draftHud = bridge.hudVisible
        draftExperimental = bridge.experimentalFeatures
        draftMuted = bridge.audioMuted
        draftDark = bridge.themeMode === "dark"
        draftHostClipboard = bridge.hostClipboardAllowed
        draftOutput = bridge.audioOutputDeviceId
        settingsVolume.value = bridge.audioVolume
        initial = draft
        updates.reset()
    }
    onAboutToShow: {
        previousFocus = settings.parent.Window.window.activeFocusItem
        loadDraft()
        signalPane.reset()
        diagPane.reset()
        loadPage(tabs.currentIndex)
        generalScroll.contentItem.contentY = 0
        updates.contentItem.contentY = 0
    }
    onClosed: {
        outputsRequested = false
        signalPane.cancelProbe()
        signalPane.reset()
        diagPane.reset()
        initial = null
        saveError = ""
        serviceMessage = ""
        peerMessage = ""
        peerError = false
        updates.reset()
        if (previousFocus && previousFocus.visible) previousFocus.forceActiveFocus()
        previousFocus = null
    }
    function cancel() {
        if (saving || confirmingUpdate || serviceModal || peerModal) return
        if (unsaved.visible) unsaved.close()
        close()
    }
    function done() {
        if (saving || confirmingUpdate || serviceModal || peerModal) return
        if (signalPane.confirming) { signalPane.dismiss(); return }
        if (unsaved.visible) { unsaved.close(); return }
        if (dirty) unsaved.open()
        else close()
    }
    Shortcut {
        sequence: "Escape"
        enabled: settings.opened && settings.dirty && !settings.saving && !settings.conflictingModal && !settings.confirmingUpdate
        onActivated: settings.done()
    }

    // The bridge allows one outstanding request. Acknowledge each field before
    // sending the next one so failed saves can be corrected and retried.
    function save(check, closeWhenDone) {
        if (!canSave) return
        saveError = ""
        checkAfterSave = check
        closeAfterSave = closeWhenDone
        saveNext()
    }
    function saveNext() {
        if (updates.dirty) {
            pending = "set-update-config"
            updates.save()
        } else if (diagPane.dirty && !checkAfterSave) {
            pending = "set-diag-config"
            diagPane.save()
        } else if (checkAfterSave) {
            checkAfterSave = false
            checkUpdate()
        } else if (changes.length) {
            pending = changes[0]
            const value = draft[pending]
            switch (pending) {
            case "set-close-mode": bridge.setCloseMode(value); break
            case "set-theme-mode": bridge.setThemeMode(value); break
            case "set-host-clipboard-allowed": bridge.setHostClipboardAllowed(value); break
            case "set-experimental-features": bridge.setExperimentalFeatures(value); break
            case "set-hud-visible": bridge.setHudVisible(value); break
            case "set-audio-output": bridge.setAudioOutput(value); break
            case "set-audio-volume": bridge.setAudioVolume(value); break
            case "set-audio-mute": bridge.setAudioMuted(value); break
            case "set-control":
                // A local tray action may have already applied this choice.
                if (bridge.controlPolicy === value) saved(pending, true)
                else bridge.setDefaultControlPolicy(value)
                break
            }
        } else if (signalPane.dirty) {
            // Save signaling last so an automatic idle hot-reconnect never drops pending edits.
            pending = "set-signal-config"
            signalPane.errorText = ""
            const payload = signalPane.savePayload()
            signalPane.clearSecret()
            bridge.setSignalConfig(payload)
        } else {
            if (closeAfterSave) close()
        }
    }
    function saved(op, ok) {
        if (pending !== op) return
        pending = ""
        if (!ok || (op === "set-audio-output" && bridge.audioOutputDeviceId !== draftOutput)
                || (op === "set-experimental-features" && bridge.experimentalFeatures !== draftExperimental)
                || (op === "set-host-clipboard-allowed" && bridge.hostClipboardAllowed !== draftHostClipboard)) {
            saveError = op === "set-diag-config" ? qsTr("诊断设置未保存，请检查地址并重新输入令牌。")
                : op === "set-signal-config" ? (signalPane.errorText || qsTr("信令未保存，请核对配置并重新输入令牌。"))
                : op === "set-update-config" && updates.negotiated && updates.savedRevision !== updates.info.configRevision
                    ? qsTr("更新设置已在其他窗口更改。请重新打开设置后再编辑。")
                : op === "set-update-config" ? (updates.mirrorSelected ? qsTr("更新源未保存，请检查镜像地址。")
                    : qsTr("更新源未保存，请检查配置并重新输入令牌。"))
                : op === "set-host-clipboard-allowed" ? qsTr("被控时的剪贴板权限未保存，请重试。")
                : qsTr("部分设置未保存，请重试。")
            if (op === "set-signal-config") signalPane.errorText = ""
            return
        }
        if (op === "set-diag-config") {
            diagPane.reset()
        } else if (op === "set-signal-config") {
            signalPane.reset()
        } else if (op === "set-update-config") {
            updates.reset(true)
        } else {
            const next = Object.assign({}, initial)
            next[op] = draft[op]
            initial = next
        }
        saveNext()
    }
    Connections {
        target: settings.bridge
        function onChanged() {
            if (!settings.bridge.updateEnabled) { updates.clearSecret(); signalPane.clearSecret(); diagPane.clearSecret() }
            if (settings.visible && !settings.initial) settings.loadDraft()
        }
        function onPreferenceFinished(op, ok) { settings.saved(op, ok) }
        function onCacheActionFinished(ok, message) {
            settings.cacheClearing = false
            settings.cacheResult = message
        }
        function onServiceActionFinished(ok, message) {
            settings.serviceError = !ok
            settings.serviceMessage = message
        }
        function onPeerActionFinished(op, ok, message) {
            settings.peerError = !ok
            settings.peerMessage = message
        }
        function onBridgeRestarted() {
            if (settings.visible) settings.bridge.getSignalConfig()
        }
    }

    component ServiceButton: Views.ViewButton {
        required property string serviceAction
        enabled: settings.canManageService && !serviceConfirmDialog.visible
        horizontalPadding: 6
        implicitHeight: 28
        onClicked: {
            serviceConfirmDialog.action = serviceAction
            serviceConfirmDialog.title = qsTr("确认%1？").arg(text)
            serviceConfirmDialog.open()
        }
    }
    component SettingsTab: Views.ViewButton {
        id: tab
        required property int pageIndex
        required property string glyph
        Layout.fillWidth: true
        Layout.preferredWidth: 1
        implicitHeight: 36
        horizontalPadding: settings.compact ? 4 : 10
        variant: "quiet"
        checked: tabs.currentIndex === pageIndex
        selected: checked
        Accessible.role: Accessible.PageTab
        Accessible.checked: checked
        onClicked: tabs.currentIndex = pageIndex
        contentItem: RowLayout {
            spacing: 8
            Item { visible: settings.compact; Layout.fillWidth: true }
            UtilityIcon {
                implicitWidth: 18; implicitHeight: 18
                glyph: tab.glyph; ink: tab.foreground
            }
            Views.PlainLabel {
                text: tab.text; color: tab.foreground
                font: tab.font
            }
            Item { Layout.fillWidth: true }
        }
    }
    component Rule: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1; color: Views.Theme.line
    }
    component SettingRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 36
        spacing: 6
    }
    component SettingHint: Views.PlainLabel {
        Layout.fillWidth: true
        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
        wrapMode: Text.Wrap
    }
    contentItem: GridLayout {
        columns: settings.compact ? 1 : 2
        rowSpacing: 0; columnSpacing: 0
        Rectangle {
            Layout.rowSpan: settings.compact ? 1 : 3
            Layout.fillWidth: settings.compact
            Layout.fillHeight: !settings.compact
            Layout.preferredWidth: 172
            Layout.preferredHeight: 54
            color: Views.Theme.sidebar
            radius: Views.Theme.largeRadius
            bottomLeftRadius: settings.compact ? 0 : radius
            bottomRightRadius: 0
            topRightRadius: settings.compact ? radius : 0
            Views.PlainLabel {
                visible: !settings.compact
                x: 20; y: 18
                text: qsTr("工作台设置")
                font.pixelSize: Views.Theme.title; font.weight: Font.DemiBold
            }
            GridLayout {
                id: tabs
                enabled: !settings.bridge.serviceBusy
                property int currentIndex: 0
                x: 10; y: settings.compact ? 10 : 56
                width: parent.width - 20
                columns: settings.compact ? 4 : 1
                rowSpacing: 4; columnSpacing: 4
                SettingsTab { pageIndex: 0; glyph: "sliders"; objectName: "generalTab"; text: qsTr("常规与权限") }
                SettingsTab { pageIndex: 1; glyph: "download"; objectName: "updateTab"; text: qsTr("检查更新") }
                SettingsTab { pageIndex: 2; glyph: "globe"; objectName: "signalTab"; text: qsTr("网络与信令") }
                SettingsTab { pageIndex: 3; glyph: "activity"; objectName: "diagTab"; text: qsTr("诊断日志") }
                onCurrentIndexChanged: {
                    if (settings.visible) settings.loadPage(currentIndex)
                }
            }
            Rectangle {
                anchors.bottom: parent.bottom; anchors.right: parent.right
                width: settings.compact ? parent.width : 1
                height: settings.compact ? 1 : parent.height
                color: Views.Theme.line
            }
        }
        StackLayout {
            Layout.leftMargin: 16; Layout.rightMargin: 16
            Layout.topMargin: 15; Layout.bottomMargin: 8
            Layout.fillWidth: true; Layout.fillHeight: true
            Layout.minimumWidth: 0; Layout.minimumHeight: 0
            currentIndex: tabs.currentIndex
            ScrollView {
                id: generalScroll
                ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
                ScrollBar.vertical.palette.mid: Views.Theme.muted
                ScrollBar.vertical.palette.dark: Views.Theme.secondary
                clip: true; contentWidth: availableWidth
                ColumnLayout {
                    width: Math.max(0, generalScroll.availableWidth - (generalScroll.effectiveScrollBarWidth > 0 ? generalScroll.effectiveScrollBarWidth + 8 : 0))
                    spacing: 8
                    Views.KleinGroup {
                        SettingRow {
                            Views.PlainLabel {
                                Layout.minimumWidth: 0
                                text: "LandRemoteService"; font.weight: Font.DemiBold
                            }
                            Views.StatusBadge {
                                objectName: "serviceStatusBadge"
                                text: settings.bridge.serviceRunning ? qsTr("运行中")
                                    : settings.bridge.serviceInstalled ? qsTr("已停止") : qsTr("未安装")
                                tone: settings.serviceTone
                            }
                            Item { Layout.fillWidth: true }
                            ServiceButton {
                                objectName: "serviceInstallButton"
                                visible: !settings.bridge.serviceInstalled
                                serviceAction: "install"; text: qsTr("安装并启用")
                            }
                            ServiceButton {
                                objectName: "serviceStartButton"
                                visible: settings.bridge.serviceInstalled && !settings.bridge.serviceRunning
                                serviceAction: "start"; text: qsTr("启动服务")
                            }
                            ServiceButton {
                                objectName: "serviceStopButton"
                                visible: settings.bridge.serviceRunning
                                serviceAction: "stop"; text: qsTr("停止服务")
                            }
                            ServiceButton {
                                objectName: "serviceUninstallButton"
                                visible: settings.bridge.serviceInstalled
                                serviceAction: "uninstall"; text: qsTr("卸载"); variant: "danger"
                            }
                        }
                        SettingHint {
                            objectName: "serviceHint"
                            Layout.bottomMargin: 4
                            color: !settings.bridge.serviceBusy && !settings.dirty && settings.serviceMessage && settings.serviceError
                                ? Views.Theme.danger : Views.Theme.secondary
                            text: settings.bridge.serviceBusy ? qsTr("正在执行系统服务操作，请在系统弹窗中确认管理员权限…")
                                : settings.dirty ? qsTr("请先应用或取消未保存的更改后再管理系统服务。")
                                : settings.serviceMessage || (settings.bridge.serviceRunning ? qsTr("服务在后台驻留，支持锁屏和 UAC 远控。")
                                    : qsTr("退出应用后，本机将停止驻留。"))
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("外观")
                        Views.KleinSwitch {
                            objectName: "settingsDarkMode"; text: qsTr("深色模式")
                            Layout.fillWidth: true; Layout.preferredHeight: 36
                            trailingIndicator: true
                            enabled: settings.editable
                            checked: settings.draftDark
                            onClicked: settings.draftDark = !settings.draftDark
                        }
                        Rule {}
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("关闭主窗口时") }
                            Views.KleinSegmented {
                                Layout.preferredWidth: 270
                                enabled: settings.editable
                                currentValue: settings.draftClose
                                model: [
                                    {objectName: "askOnClose", label: qsTr("每次询问"), value: "ask"},
                                    {objectName: "hideOnClose", label: qsTr("隐藏到托盘"), value: "hide", enabled: settings.shell.trayAvailable},
                                    {objectName: "exitOnClose", label: qsTr("退出应用"), value: "exit"}
                                ]
                                onChosen: value => settings.draftClose = value
                            }
                        }
                        SettingHint {
                            Layout.bottomMargin: 4
                            text: settings.shell.trayAvailable ? qsTr("隐藏后，可从通知区域重新打开工作台。")
                                : qsTr("系统托盘不可用，关闭窗口将退出应用。")
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("被控权限")
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("默认被控权限") }
                            Views.KleinSegmented {
                                Layout.preferredWidth: 192
                                enabled: settings.editable && settings.bridge.hostManageable && settings.bridge.controlPolicy !== "unavailable"
                                currentValue: settings.draftPolicy
                                model: [
                                    {objectName: "allowFuture", label: qsTr("允许键鼠"), value: "allowed"},
                                    {objectName: "defaultReadOnly", label: qsTr("仅观看"), value: "read-only"}
                                ]
                                onChosen: value => settings.draftPolicy = value
                            }
                        }
                        SettingHint {
                            text: settings.bridge.controlPolicy === "unavailable" ? qsTr("此工作台无法管理本机键鼠权限。")
                                : settings.bridge.controlPolicy === "allowed" ? qsTr("保存「仅观看」会立即撤销当前会话的键鼠控制。")
                                : qsTr("重新允许键鼠只对未来会话生效。")
                        }
                        Rule { Layout.topMargin: 4 }
                        Views.KleinSwitch {
                            objectName: "settingsHostClipboardAllowed"
                            Layout.fillWidth: true; Layout.preferredHeight: 36
                            trailingIndicator: true
                            text: qsTr("允许被控时同步图文剪贴板")
                            enabled: settings.editable
                            checked: settings.draftHostClipboard
                            onClicked: settings.draftHostClipboard = !settings.draftHostClipboard
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("远控窗口")
                        Views.KleinSwitch {
                            objectName: "settingsHudVisible"; text: qsTr("默认显示状态浮窗")
                            Layout.fillWidth: true; Layout.preferredHeight: 36
                            trailingIndicator: true
                            enabled: settings.editable
                            checked: settings.draftHud
                            onClicked: settings.draftHud = !settings.draftHud
                        }
                        Rule {}
                        SettingRow {
                            Layout.preferredHeight: Math.max(40, settingsOutput.implicitHeight + 6)
                            Views.PlainLabel { text: qsTr("默认播放设备"); Layout.fillWidth: true }
                            Views.AudioOutputSelector {
                                id: settingsOutput; objectName: "settingsAudioOutput"
                                Layout.preferredWidth: 300; Layout.minimumWidth: 0
                                selectedMode: settings.draftOutput ? "pinned" : "default"
                                selectedDeviceId: settings.draftOutput
                                outputs: settings.bridge.audioOutputs
                                supported: settings.bridge.audioOutputsSupported
                                busy: !settings.editable || settings.bridge.busy
                                status: settings.bridge.audioOutputState.status || "idle"
                                activeName: settings.bridge.audioOutputState.activeName || ""
                                errorText: settings.bridge.audioOutputState.error || settings.bridge.audioOutputError || ""
                                onChosen: id => settings.draftOutput = id
                                onRefreshRequested: settings.bridge.listAudioOutputs()
                            }
                        }
                        Rule {}
                        SettingRow {
                            spacing: 8
                            Views.PlainLabel { text: qsTr("默认播放音量"); Layout.fillWidth: true }
                            Views.KleinSlider {
                                id: settingsVolume; objectName: "settingsAudioVolume"
                                Layout.preferredWidth: 146; Layout.minimumWidth: 110
                                Accessible.name: qsTr("本机播放音量")
                                from: 0; to: 100; stepSize: 1
                                enabled: settings.editable
                            }
                            Views.PlainLabel {
                                Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                                text: settingsVolume.valueAt(settingsVolume.position) + "%"
                                font.pixelSize: Views.Theme.compact
                            }
                            Views.KleinSwitch {
                                objectName: "toggleAudioMute"; text: qsTr("静音")
                                Layout.leftMargin: 4
                                trailingIndicator: true
                                readonly property bool selected: settings.draftMuted
                                checked: selected; enabled: settings.editable && settings.bridge.controllerAvailable
                                onClicked: settings.draftMuted = !settings.draftMuted
                            }
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("高级")
                        SettingRow {
                            Views.PlainLabel { text: qsTr("实验性功能") }
                            SettingHint {
                                Layout.leftMargin: 10
                                text: qsTr("解锁 HEVC 4:4:4 真彩文字等画质选项")
                            }
                            Views.KleinSwitch {
                                objectName: "settingsExperimentalFeatures"
                                Accessible.name: qsTr("实验性功能")
                                enabled: settings.editable
                                checked: settings.draftExperimental
                                onClicked: settings.draftExperimental = !settings.draftExperimental
                            }
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("存储与缓存")
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("本地缓存") }
                            Views.PlainLabel {
                                objectName: "cacheSizeLabel"
                                font.family: Views.Theme.monoFontFamily
                                text: settings.cacheSize(settings.bridge.cacheInfo.totalBytes)
                            }
                            Views.ViewButton {
                                objectName: "clearCacheButton"
                                text: qsTr("清理缓存")
                                implicitHeight: 28
                                enabled: settings.editable && !settings.bridge.busy && !updates.active && !settings.cacheClearing
                                onClicked: {
                                    settings.cacheClearing = true
                                    settings.bridge.clearCache()
                                }
                            }
                        }
                        SettingHint {
                            objectName: "cacheHint"
                            text: settings.cacheResult || settings.bridge.cacheInfo.message
                                || qsTr("包含更新安装包与临时缓存，保留待安装更新、密钥、配对设备和信令配置。")
                        }
                    }
                    Views.KleinGroup {
                        spacing: 4
                        title: qsTr("配对与身份")
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("清空全部配对设备") }
                            Views.ViewButton {
                                objectName: "clearAllPeersButton"
                                text: qsTr("清空全部")
                                variant: "danger"
                                implicitHeight: 28
                                enabled: settings.canManagePeers && !peerConfirmDialog.visible
                                onClicked: {
                                    peerConfirmDialog.action = "clear-all-peers"
                                    peerConfirmDialog.title = qsTr("清空全部配对设备？")
                                    peerConfirmDialog.open()
                                }
                            }
                        }
                        SettingHint {
                            text: qsTr("撤销并移除所有已配对设备与专属偏好，保留本机设备身份和信令配置。")
                        }
                        Rule { Layout.topMargin: 4 }
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("重置本机设备身份") }
                            Views.ViewButton {
                                objectName: "resetIdentityButton"
                                text: qsTr("重置身份")
                                variant: "danger"
                                implicitHeight: 28
                                enabled: settings.canResetIdentity && !peerConfirmDialog.visible
                                onClicked: {
                                    peerConfirmDialog.action = "reset-local-identity"
                                    peerConfirmDialog.title = qsTr("重置本机设备身份？")
                                    peerConfirmDialog.open()
                                }
                            }
                        }
                        SettingHint {
                            objectName: "peerManageHint"
                            Layout.bottomMargin: 4
                            color: !settings.dirty && settings.peerMessage && settings.peerError
                                ? Views.Theme.danger : Views.Theme.secondary
                            text: settings.dirty ? qsTr("请先应用或取消未保存的更改后再管理配对与身份。")
                                : settings.bridge.serviceRunning ? qsTr("请先停止 LandRemoteService 后再重置本机设备身份。")
                                : settings.peerMessage || qsTr("生成全新的设备密钥并清空全部配对设备（保留信令配置）。重置后所有设备需重新配对。")
                        }
                    }
                }
            }
            UpdatePane {
                id: updates
                enabled: !unsaved.visible
                bridge: settings.bridge
                updateController: settings.updateController
                generalDirty: settings.changes.length > 0 || signalPane.dirty || diagPane.dirty
                saving: settings.saving
                onCheckRequested: settings.save(true, false)
            }
            SignalPane {
                id: signalPane
                enabled: !unsaved.visible
                bridge: settings.bridge
                saving: settings.saving || updates.installing
                onManageServiceRequested: {
                    tabs.currentIndex = 0
                    generalScroll.contentItem.contentY = 0
                }
            }
            DiagPane {
                id: diagPane
                enabled: !unsaved.visible
                bridge: settings.bridge
                saving: settings.saving || updates.installing
            }
        }
        Rule {}
        RowLayout {
            Layout.fillWidth: true; Layout.topMargin: 11; Layout.bottomMargin: 11
            Layout.leftMargin: 16; Layout.rightMargin: 16
            spacing: 8
            Views.PlainLabel {
                objectName: "settingsSaveError"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                text: settings.saveError
                font.pixelSize: Views.Theme.caption; color: Views.Theme.danger
                wrapMode: Text.Wrap
            }
            Views.ViewButton {
                objectName: "settingsSaveCloseButton"
                text: settings.saving && settings.closeAfterSave ? qsTr("正在保存…") : qsTr("确定")
                variant: tabs.currentIndex === 3 && !diagPane.dirty ? "secondary"
                    : tabs.currentIndex !== 1 || updates.saveFirst ? "primary" : "secondary"
                Layout.preferredWidth: 80
                horizontalPadding: 6
                enabled: !settings.serviceModal && !settings.saving && !unsaved.visible && !updates.installing && (!settings.dirty || settings.canSave)
                onClicked: {
                    if (settings.saving || unsaved.visible || settings.confirmingUpdate) return
                    if (settings.dirty) settings.save(false, true)
                    else settings.close()
                }
            }
            Views.ViewButton {
                objectName: "settingsDoneButton"; text: qsTr("取消")
                variant: "secondary"
                Layout.preferredWidth: 80
                enabled: !settings.saving && !settings.serviceModal
                onClicked: settings.cancel()
            }
            Views.ViewButton {
                objectName: "settingsSaveButton"
                text: settings.saving && !settings.closeAfterSave ? qsTr("正在应用…") : qsTr("应用")
                variant: "secondary"
                Layout.preferredWidth: 80
                horizontalPadding: 6
                enabled: settings.canSave && settings.dirty && !unsaved.visible
                onClicked: settings.save(false, false)
            }
        }
    }
    Views.KleinDialog {
        id: serviceConfirmDialog
        objectName: "serviceConfirmDialog"
        property string action: ""
        width: Math.min(422, settings.width - 32)
        contentItem: ColumnLayout {
            spacing: 12
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap; elide: Text.ElideNone
                text: {
                    switch (serviceConfirmDialog.action) {
                    case "install": return qsTr("仅适用于个人单用户的受信任电脑。启用后支持锁屏和 UAC 远控，界面中的信令配置将变为只读。如需导入信令，请先完成配置。")
                    case "start": return qsTr("启动后台服务后，信令配置将由服务托管，界面中的配置将变为只读。")
                    case "stop": return qsTr("停止后台服务后，可在界面直接导入或修改信令配置。退出应用后，本机将不再后台驻留。")
                    case "uninstall": return qsTr("将停止并卸载 LandRemoteService，不会删除已配对设备与配置文件。")
                    default: return ""
                    }
                }
            }
            SettingHint { text: qsTr("点击「确认」后，系统将请求管理员授权。") }
            RowLayout {
                Layout.fillWidth: true; spacing: 8
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "serviceConfirmButton"; text: qsTr("确认")
                    variant: serviceConfirmDialog.action === "uninstall" ? "danger" : "primary"
                    enabled: settings.canManageService
                    onClicked: {
                        serviceConfirmDialog.close()
                        settings.bridge.manageService(serviceConfirmDialog.action)
                    }
                }
                Views.ViewButton {
                    objectName: "serviceCancelButton"; text: qsTr("取消")
                    onClicked: serviceConfirmDialog.close()
                }
            }
        }
    }
    Views.KleinDialog {
        id: peerConfirmDialog
        objectName: "peerConfirmDialog"
        property string action: ""
        width: Math.min(430, settings.width - 32)
        contentItem: ColumnLayout {
            spacing: 12
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap; elide: Text.ElideNone
                text: peerConfirmDialog.action === "reset-local-identity"
                    ? qsTr("此操作将永久替换本机设备密钥、清空全部已配对设备并自动重启工作台。保留当前信令配置。其他设备需重新配对才能连接。")
                    : qsTr("此操作将立即断开当前远控会话，撤销并移除所有已配对设备及专属偏好。保留本机设备身份和信令配置。")
            }
            RowLayout {
                Layout.fillWidth: true; spacing: 8
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "peerCancelButton"; text: qsTr("取消")
                    onClicked: peerConfirmDialog.close()
                }
                Views.ViewButton {
                    objectName: "peerConfirmButton"
                    text: peerConfirmDialog.action === "reset-local-identity" ? qsTr("确认重置") : qsTr("确认清空")
                    variant: "danger"
                    enabled: peerConfirmDialog.action === "reset-local-identity"
                        ? settings.canResetIdentity : settings.canManagePeers
                    onClicked: {
                        const op = peerConfirmDialog.action
                        peerConfirmDialog.close()
                        if (op === "reset-local-identity") settings.bridge.resetLocalIdentity()
                        else if (op === "clear-all-peers") settings.bridge.clearAllPeers()
                    }
                }
            }
        }
    }
    Views.KleinDialog {
        id: unsaved
        property var previousFocus: null
        onAboutToShow: previousFocus = settings.parent.Window.window.activeFocusItem
        onClosed: {
            if (settings.visible && previousFocus && previousFocus.visible) previousFocus.forceActiveFocus()
            previousFocus = null
        }
        objectName: "unsavedChangesDialog"
        width: Math.min(410, settings.width - 32)
        title: qsTr("是否保存对设置的改动？")
        contentItem: ColumnLayout {
            spacing: 14
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap
                color: Views.Theme.secondary
                text: qsTr("放弃后，所有选项卡中尚未保存的改动都将丢失。")
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; spacing: 8
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "unsavedSaveButton"; text: qsTr("保存并关闭"); variant: "primary"
                    enabled: settings.canSave
                    onClicked: {
                        unsaved.close()
                        settings.save(false, true)
                    }
                }
                Views.ViewButton {
                    objectName: "unsavedDiscardButton"; text: qsTr("放弃改动")
                    variant: "danger"
                    onClicked: {
                        unsaved.close()
                        settings.close()
                    }
                }
                Views.ViewButton {
                    objectName: "unsavedCancelButton"; text: qsTr("取消")
                    variant: "secondary"
                    onClicked: unsaved.close()
                }
            }
        }
    }
}
