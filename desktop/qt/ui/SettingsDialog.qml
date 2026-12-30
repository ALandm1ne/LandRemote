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
    readonly property bool canGrantControl: !bridge.approvalPending && !updateController.accessBlocked
    // Page ids are also used by the tray and the pairing wizard. Keep visual order independent.
    readonly property var pageOrder: [0, 4, 1, 2, 3]
    readonly property var pageNames: [qsTr("常规与权限"), qsTr("检查更新"), qsTr("网络与信令"), qsTr("诊断日志"), qsTr("媒体与交互")]
    readonly property var pageErrors: [
        "", "",
        signalPane.dirty && !signalPane.valid && !saving && !updates.installing ? signalPane.validationError : "",
        diagPane.dirty && !diagPane.valid ? diagPane.validationError : "",
        mediaPane.shortcutError
    ]
    readonly property int invalidPage: pageErrors[tabs.currentIndex] ? tabs.currentIndex : pageErrors.findIndex(error => !!error)
    readonly property bool canSave: editable && !mediaPane.recording && !bridge.busy
        && !(updates.dirty && updates.active) && invalidPage < 0
    function fixError() {
        const page = invalidPage
        if (page < 0) return
        tabs.currentIndex = page
        if (page === 2) signalPane.focusError()
        else if (page === 3) diagPane.focusError()
        else if (page === 4) mediaPane.focusShortcutError()
    }
    property string draftClose
    property string draftPolicy
    property bool draftExperimental
    property bool draftHud
    property string draftOutput: ""
    property bool draftMuted
    property bool draftDark
    property bool draftHostClipboard
    property var draftShortcuts: bridge.defaultViewerShortcuts()
    property var viewportBase: ({})
    property var draftViewport: ({})
    readonly property var viewportPatch: {
        const base = viewportBase.global
        const patch = {}
        if (!base) return patch
        for (const key of ["scaleMode", "defaultWindowed", "edgePanEnabled", "rememberWindowBounds"]) {
            if (draftViewport[key] !== base[key]) patch[key] = draftViewport[key]
        }
        // Turning memory off already clears the global hint atomically.
        if (draftViewport.rememberWindowBounds
                && JSON.stringify(base.savedWindowRect) !== JSON.stringify(draftViewport.savedWindowRect)) {
            if (draftViewport.savedWindowRect) patch.savedWindowRect = draftViewport.savedWindowRect
            else patch.resetFields = ["savedWindowRect"]
        }
        return patch
    }
    function resetViewportDraft() {
        // Keep this dialog's revision fixed while the workbench polls.
        const state = bridge.viewportState
        viewportBase = state.revision ? {
            revision: state.revision, global: Object.assign({}, state.global)
        } : {}
        draftViewport = Object.assign({}, viewportBase.global || {})
    }
    function editViewport(change) {
        draftViewport = Object.assign({}, draftViewport, change)
    }
    property var initial: null
    readonly property var draft: ({
        "set-close-mode": draftClose,
        "set-viewer-shortcuts": JSON.stringify(draftShortcuts),
        "set-theme-mode": draftDark ? "dark" : "light",
        "set-host-clipboard-allowed": draftHostClipboard,
        "viewport.update": JSON.stringify(viewportPatch),
        "set-hud-visible": draftHud,
        "set-experimental-features": draftExperimental,
        "set-audio-output": draftOutput,
        "set-audio-volume": Math.round(mediaPane.volume),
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
    readonly property bool canResetIdentity: !bridge.managedMode && editable && !bridge.busy && !dirty && (bridge.mode === "resident" || bridge.mode === "service-controller")
    property string serviceMessage: ""
    property string peerMessage: ""
    property bool peerError: false
    readonly property bool conflictingModal: unsaved.visible || signalPane.confirming || mediaPane.popupOpen
        || pageSelector.popup.visible || diagPane.confirming || serviceModal || peerModal
    readonly property bool confirmingUpdate: updateController.updateConfirmVisible
    readonly property bool probeOnEntry: onUpdatePage && updates.canProbe
    onProbeOnEntryChanged: if (probeOnEntry) Qt.callLater(settings.probeSources)
    function probeSources() {
        if (probeOnEntry && updates.info.autoCheckEffective) bridge.probeUpdateSources(false)
    }
    property bool cacheClearing: false
    property string cacheResult: ""
    property bool outputsRequested: false
    function loadPage(index) {
        if (index === 0) {
            cacheResult = ""
            bridge.getCacheInfo()
        } else if (index === 2) {
            if (!signalPane.dirty) bridge.getSignalConfig()
            bridge.getFirewallStatus()
        } else if (index === 3 && !diagPane.dirty) {
            bridge.getDiagConfig()
        } else if (index === 4 && !outputsRequested) {
            outputsRequested = true
            bridge.listAudioOutputs()
        }
    }
    property string pending: ""
    property bool checkAfterSave: false
    property bool closeAfterSave: true
    readonly property bool saving: pending !== ""
    property string saveError: ""
    property var previousFocus: null
    readonly property bool compact: width < 640
    dialogRole: "workspace"
    width: Math.min(720, parent.width - 2 * Views.Theme.spaceLG)
    height: Math.min(580, maximumHeight)
    padding: 1; topPadding: 2
    closePolicy: mediaPane.recording || dirty || saving || confirmingUpdate || conflictingModal
        ? Popup.NoAutoClose : Popup.CloseOnEscape | Popup.CloseOnPressOutside
    Overlay.modal: Rectangle {
        color: Views.Theme.scrim
        // Qt 6.8 filters presses on the dimmer before its children receive them.
        // Extend the popup's background hit area over the scrim instead.
        MouseArea {
            id: backdrop
            parent: settings.background
            x: -settings.x; y: -settings.y
            width: settings.parent.width; height: settings.parent.height
            enabled: settings.opened && !mediaPane.recording && settings.dirty && !settings.saving && !settings.conflictingModal && !settings.confirmingUpdate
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
        draftShortcuts = bridge.viewerShortcuts
        mediaPane.resetRecording()
        draftDark = bridge.themeMode === "dark"
        draftHostClipboard = bridge.hostClipboardAllowed
        draftOutput = bridge.audioOutputDeviceId
        resetViewportDraft()
        mediaPane.volume = bridge.audioVolume
        initial = draft
        updates.reset()
    }
    onAboutToShow: {
        previousFocus = settings.parent.Window.window.activeFocusItem
        maintenance.expanded = false
        signalPane.iceExpanded = false
        loadDraft()
        signalPane.reset()
        diagPane.reset()
        loadPage(tabs.currentIndex)
        generalScroll.contentItem.contentY = 0
        mediaPane.contentItem.contentY = 0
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
        if (saving || confirmingUpdate || serviceModal || peerModal || diagPane.confirming) return
        if (unsaved.visible) unsaved.close()
        close()
    }
    function done() {
        if (saving || confirmingUpdate || serviceModal || peerModal) return
        if (pageSelector.popup.visible) { pageSelector.popup.close(); return }
        if (diagPane.confirming) { diagPane.dismiss(); return }
        if (signalPane.confirming) { signalPane.dismiss(); return }
        if (unsaved.visible) { unsaved.close(); return }
        if (dirty) unsaved.open()
        else close()
    }
    Shortcut {
        sequence: "Escape"
        enabled: settings.opened && !mediaPane.recording && settings.dirty && !settings.saving && !settings.conflictingModal && !settings.confirmingUpdate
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
            case "set-viewer-shortcuts": bridge.setViewerShortcuts(draftShortcuts); break
            case "set-theme-mode": bridge.setThemeMode(value); break
            case "set-host-clipboard-allowed": bridge.setHostClipboardAllowed(value); break
            case "viewport.update": bridge.setViewportPrefs(viewportBase.revision, viewportPatch); break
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
        if (op === "viewport.update" && !ok && bridge.viewportState.result === "conflict") {
            resetViewportDraft()
            saveError = qsTr("远控窗口设置已更改，已载入最新值。请重新编辑。")
            return
        }
        if (op === "set-viewer-shortcuts" && (!ok || Object.keys(draftShortcuts).some(key =>
                bridge.viewerShortcuts[key] !== draftShortcuts[key]))) {
            saveError = qsTr("远控快捷键未保存，请检查组合键是否有效且没有重复。")
            return
        }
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
            // Submission starts UAC. A later service observation confirms the grant.
            if (op === "set-control" && bridge.managedMode && bridge.approvalPending)
                draftPolicy = bridge.controlPolicy
            if (op === "viewport.update") resetViewportDraft()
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
            if (settings.initial && settings.bridge.managedMode && !settings.saving
                    && settings.draftPolicy === settings.initial["set-control"]
                    && settings.draftPolicy !== settings.bridge.controlPolicy) {
                settings.draftPolicy = settings.bridge.controlPolicy
                settings.initial = Object.assign({}, settings.initial, {"set-control": settings.draftPolicy})
            }
        }
        function onPreferenceFinished(op, ok) { settings.saved(op, ok) }
        function onCacheActionFinished(ok, message) {
            settings.cacheClearing = false
            settings.cacheResult = message
        }
        function onServiceActionFinished(ok, message) {
            settings.serviceMessage = ok ? "" : message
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
        implicitHeight: Views.Theme.compactControlHeight
        onClicked: {
            serviceConfirmDialog.action = serviceAction
            serviceConfirmDialog.title = qsTr("%1？").arg(text)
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
        horizontalPadding: 10
        text: settings.pageNames[pageIndex]
        variant: "quiet"
        checked: tabs.currentIndex === pageIndex
        selected: checked
        Accessible.role: Accessible.PageTab
        Accessible.checked: checked
        Accessible.description: settings.pageErrors[pageIndex]
        onClicked: tabs.currentIndex = pageIndex
        contentItem: RowLayout {
            spacing: 8
            UtilityIcon {
                implicitWidth: 18; implicitHeight: 18
                glyph: tab.glyph; ink: tab.foreground
            }
            Views.PlainLabel {
                text: tab.text; color: tab.foreground
                font: tab.font
            }
            Item { Layout.fillWidth: true }
            Views.PlainLabel {
                objectName: tab.objectName + "Error"
                visible: !!settings.pageErrors[tab.pageIndex]
                textRole: "caption"
                text: qsTr("有误")
                color: Views.Theme.danger
            }
        }
    }
    component Rule: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1; color: Views.Theme.line
    }
    component SettingRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: Views.Theme.rowHeight
        spacing: Views.Theme.spaceSM
    }
    component SettingHint: Views.PlainLabel {
        Layout.fillWidth: true
        textRole: "caption"; color: Views.Theme.secondary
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
            Views.KleinComboBox {
                id: pageSelector
                objectName: "settingsPageSelector"
                visible: settings.compact
                enabled: tabs.enabled
                anchors.centerIn: parent
                width: parent.width - 2 * Views.Theme.spaceLG
                Accessible.name: qsTr("设置页面")
                model: settings.pageOrder.map(page => ({
                    page,
                    label: settings.pageNames[page] + (settings.pageErrors[page] ? qsTr(" · 有误") : ""),
                    error: !!settings.pageErrors[page]
                }))
                // A model replacement resets ComboBox to its first item. Re-evaluate
                // against the new model even if only a validation marker changed.
                currentIndex: model.findIndex(entry => entry.page === tabs.currentIndex)
                onActivated: index => tabs.currentIndex = model[index].page
            }
            ColumnLayout {
                id: tabs
                visible: !settings.compact
                enabled: !settings.bridge.serviceBusy
                property int currentIndex: 0
                x: 10; y: 56
                width: parent.width - 20
                spacing: Views.Theme.spaceXS
                SettingsTab { pageIndex: 0; glyph: "sliders"; objectName: "generalTab" }
                SettingsTab { pageIndex: 4; glyph: "volume"; objectName: "mediaTab" }
                SettingsTab { pageIndex: 1; glyph: "download"; objectName: "updateTab" }
                SettingsTab { pageIndex: 2; glyph: "globe"; objectName: "signalTab" }
                SettingsTab { pageIndex: 3; glyph: "activity"; objectName: "diagTab" }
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
                        spacing: 4
                        title: qsTr("外观与行为")
                        Views.KleinSwitch {
                            objectName: "settingsDarkMode"; text: qsTr("深色模式")
                            Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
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
                        Rule {}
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
                        title: qsTr("被控权限")
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("默认被控权限") }
                            Views.KleinSegmented {
                                Layout.preferredWidth: 192
                                enabled: settings.editable && settings.bridge.hostManageable && settings.bridge.controlPolicy !== "unavailable"
                                currentValue: settings.draftPolicy
                                model: [
                                    {objectName: "allowFuture", label: qsTr("允许键鼠"), value: "allowed",
                                        enabled: settings.canGrantControl},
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
                            Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                            trailingIndicator: true
                            text: qsTr("允许被控时同步图文剪贴板")
                            enabled: settings.editable && !settings.bridge.managedMode
                            checked: settings.draftHostClipboard
                            onClicked: settings.draftHostClipboard = !settings.draftHostClipboard
                        }
                    }
                    Views.KleinGroup {
                        title: qsTr("启动与服务 · 更改立即生效")
                        SettingRow {
                            Views.PlainLabel {
                                Layout.minimumWidth: 0
                                text: "LandRemoteService"
                            }
                            Views.StatusBadge {
                                objectName: "serviceStatusBadge"
                                text: settings.bridge.managedMode ? settings.serviceStatus : settings.bridge.serviceRunning ? qsTr("运行中")
                                    : settings.bridge.serviceInstalled ? qsTr("已停止") : qsTr("未安装")
                                tone: settings.bridge.managedMode ? settings.serviceTone : settings.bridge.serviceRunning ? "online" : "warning"
                            }
                            Item { Layout.fillWidth: true }
                            ServiceButton {
                                objectName: "serviceInstallButton"
                                visible: !settings.bridge.managedMode && !settings.bridge.serviceInstalled
                                serviceAction: "install"; text: qsTr("安装并启动服务")
                            }
                            ServiceButton {
                                objectName: "serviceStartButton"
                                visible: !settings.bridge.managedMode && settings.bridge.serviceInstalled && !settings.bridge.serviceRunning
                                serviceAction: "start"; text: qsTr("启动服务")
                            }
                            ServiceButton {
                                objectName: "serviceRestartButton"
                                visible: !settings.bridge.managedMode && settings.bridge.serviceRunning
                                serviceAction: "restart"; text: qsTr("重启服务"); variant: "quiet"
                            }
                        }
                        SettingHint {
                            objectName: "serviceHint"
                            Layout.bottomMargin: 4
                            color: !settings.bridge.serviceBusy && !settings.dirty && settings.serviceMessage
                                ? Views.Theme.danger : Views.Theme.secondary
                            text: settings.bridge.serviceBusy ? qsTr("正在处理系统服务请求…")
                                : settings.dirty ? qsTr("请先应用或取消未保存的更改后再管理系统服务。")
                                : settings.bridge.managedMode && !settings.bridge.serviceRunning
                                    ? qsTr("请在 Windows「服务」中启动 LandRemoteService，然后重新打开工作台。若服务缺失，请联系管理员修复安装。")
                                : settings.bridge.managedMode ? qsTr("由系统服务托管，授权需管理员批准。")
                                : settings.serviceMessage || (settings.bridge.serviceRunning ? qsTr("后台系统服务正常运行，支持锁屏、开机密码与 UAC 远控。")
                                    : qsTr("被控端需要后台系统服务以支持锁屏、开机密码和管理员窗口操作。"))
                        }
                        SettingHint {
                            visible: !!updates.maintenanceText
                            text: updates.maintenanceText
                            color: Views.Theme.warningText
                        }
                        SettingHint {
                            visible: settings.bridge.managedMode && !!settings.bridge.approvalStatus
                            text: settings.bridge.approvalPending ? qsTr("等待管理员批准，请查看 Windows 授权提示。")
                                : settings.bridge.approvalStatus === "committed" ? qsTr("审批已记录，仍需等待服务应用权限。")
                                : settings.bridge.approvalStatus === "applied" ? qsTr("服务已应用权限，正在确认运行状态。")
                                : settings.bridge.approvalStatus === "runtime-ready" ? qsTr("服务已确认授权生效。")
                                : settings.bridge.approvalStatus === "cancelled" ? qsTr("审批已取消。")
                                : settings.bridge.approvalStatus === "expired" ? qsTr("审批已过期，请重新申请。")
                                : qsTr("无法确认审批结果。")
                        }
                        Views.ViewButton {
                            objectName: "requestOperatorButton"
                            // The managed service only offers host pairing to an operator.
                            visible: settings.bridge.managedMode && !settings.bridge.pairState.canPairServer
                            enabled: settings.editable && settings.bridge.controllerAvailable && !settings.bridge.busy
                                && !settings.bridge.approvalPending && !settings.updateController.accessBlocked
                            Layout.bottomMargin: 8; Layout.topMargin: 4
                            text: qsTr("请求管理员授予操作权限")
                            onClicked: settings.bridge.requestOperator()
                        }
                    }
                    Views.KleinDisclosure {
                        id: maintenance
                        objectName: "settingsMaintenanceToggle"
                        Layout.fillWidth: true
                        text: qsTr("高级维护")
                        detail: qsTr("更改立即生效")
                        onExpandedChanged: if (expanded) Qt.callLater(() => {
                            generalScroll.contentItem.contentY = Math.max(0, generalScroll.contentHeight - generalScroll.availableHeight)
                        })
                    }
                    Views.KleinGroup {
                        spacing: 4
                        visible: maintenance.expanded
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("本地缓存") }
                            Views.PlainLabel {
                                objectName: "cacheSizeLabel"
                                font.family: Views.Theme.monoFontFamily
                                text: Views.TransferFormat.size(settings.bridge.cacheInfo.totalBytes)
                            }
                            Views.ViewButton {
                                objectName: "clearCacheButton"
                                text: qsTr("清理缓存")
                                implicitHeight: Views.Theme.compactControlHeight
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
                        visible: maintenance.expanded
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("清空全部配对设备") }
                            Views.ViewButton {
                                objectName: "clearAllPeersButton"
                                text: qsTr("清空全部")
                                variant: "danger"
                                implicitHeight: Views.Theme.compactControlHeight
                                enabled: settings.canManagePeers && !peerConfirmDialog.visible
                                onClicked: {
                                    peerConfirmDialog.action = "clear-all-peers"
                                    peerConfirmDialog.title = qsTr("清空全部配对设备？")
                                    peerConfirmDialog.open()
                                }
                            }
                        }
                        SettingHint {
                            text: settings.bridge.managedMode ? qsTr("撤销全部设备的配对权限，保留本机身份、信令配置和撤销记录。")
                                : qsTr("撤销并移除所有已配对设备与专属偏好，保留本机设备身份和信令配置。")
                        }
                        Rule { Layout.topMargin: 4 }
                        SettingRow {
                            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("重置本机设备身份") }
                            Views.ViewButton {
                                objectName: "resetIdentityButton"
                                text: qsTr("重置身份")
                                variant: "danger"
                                implicitHeight: Views.Theme.compactControlHeight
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
                                : settings.bridge.managedMode ? (settings.peerMessage || qsTr("本机身份由系统服务保护，无法在工作台直接重置。"))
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
            }
            DiagPane {
                id: diagPane
                enabled: !unsaved.visible
                bridge: settings.bridge
                saving: settings.saving || updates.installing
            }
            MediaInteractPane {
                id: mediaPane
                enabled: !unsaved.visible
                form: settings
            }
        }
        ColumnLayout {
            Layout.fillWidth: true
            spacing: 0
            Rectangle {
                objectName: "settingsValidationBanner"
                visible: settings.invalidPage >= 0
                Layout.fillWidth: true
                implicitHeight: validationRow.implicitHeight + 2 * Views.Theme.spaceXS
                color: Views.Theme.dangerBg
                RowLayout {
                    id: validationRow
                    anchors.fill: parent
                    anchors.leftMargin: Views.Theme.spaceLG
                    anchors.rightMargin: Views.Theme.spaceLG
                    spacing: Views.Theme.spaceSM
                    SettingHint {
                        Layout.minimumWidth: 0
                        color: Views.Theme.danger
                        text: settings.invalidPage < 0 ? "" : qsTr("%1 · %2").arg(settings.pageNames[settings.invalidPage])
                            .arg(settings.pageErrors[settings.invalidPage])
                    }
                    Views.ViewButton {
                        objectName: "settingsFixButton"
                        text: qsTr("前往修正")
                        implicitHeight: Views.Theme.compactControlHeight
                        onClicked: settings.fixError()
                    }
                }
            }
            Rule {}
        }
        RowLayout {
            Layout.fillWidth: true; Layout.topMargin: 11; Layout.bottomMargin: 11
            Layout.leftMargin: 16; Layout.rightMargin: 16
            spacing: 8
            Views.PlainLabel {
                objectName: "settingsSaveError"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                text: settings.saveError || (settings.dirty && !settings.saving ? qsTr("更改待应用") : "")
                textRole: "caption"
                color: settings.saveError ? Views.Theme.danger : Views.Theme.secondary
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
        dialogRole: "alert"
        id: serviceConfirmDialog
        objectName: "serviceConfirmDialog"
        property string action: ""
        contentItem: ColumnLayout {
            spacing: 12
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap; elide: Text.ElideNone
                text: {
                    switch (serviceConfirmDialog.action) {
                    case "install": return qsTr("将安装并启动后台系统服务，允许已获授权的设备在锁屏时连接本机。")
                    case "start": return qsTr("将启动后台系统服务，恢复本机的远程访问。")
                    case "restart": return qsTr("将重新加载后台服务。正在进行的会话或更新会阻止此次重启。")
                    default: return ""
                    }
                }
            }
            SettingHint {
                text: serviceConfirmDialog.action === "restart"
                    ? qsTr("仅在无法连接后台服务时请求管理员授权。")
                    : qsTr("系统将请求管理员授权。")
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "serviceCancelButton"; text: qsTr("取消")
                onClicked: serviceConfirmDialog.close()
            }
            Views.ViewButton {
                objectName: "serviceConfirmButton"
                text: serviceConfirmDialog.action === "install" ? qsTr("安装并启动")
                    : serviceConfirmDialog.action === "restart" ? qsTr("重启服务") : qsTr("启动服务")
                variant: "primary"
                enabled: settings.canManageService
                onClicked: {
                    serviceConfirmDialog.close()
                    settings.bridge.manageService(serviceConfirmDialog.action)
                }
            }
        }
    }
    Views.KleinDialog {
        dialogRole: "alert"
        id: peerConfirmDialog
        objectName: "peerConfirmDialog"
        property string action: ""
        contentItem: ColumnLayout {
            spacing: 12
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap; elide: Text.ElideNone
                text: peerConfirmDialog.action === "reset-local-identity"
                    ? qsTr("此操作将永久替换本机设备密钥、清空全部已配对设备并自动重启工作台。保留当前信令配置。其他设备需重新配对才能连接。")
                    : qsTr("此操作将立即断开当前远控会话，撤销并移除所有已配对设备及专属偏好。保留本机设备身份和信令配置。")
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "peerCancelButton"; text: qsTr("取消")
                onClicked: peerConfirmDialog.close()
            }
            Views.ViewButton {
                objectName: "peerConfirmButton"
                text: peerConfirmDialog.action === "reset-local-identity" ? qsTr("重置身份") : qsTr("清空配对")
                role: "destructive"
                highConsequence: true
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
    Views.KleinDialog {
        dialogRole: "alert"
        id: unsaved
        property var previousFocus: null
        onAboutToShow: previousFocus = settings.parent.Window.window.activeFocusItem
        onClosed: {
            if (settings.visible && previousFocus && previousFocus.visible) previousFocus.forceActiveFocus()
            previousFocus = null
        }
        objectName: "unsavedChangesDialog"
        title: qsTr("是否保存对设置的改动？")
        contentItem: ColumnLayout {
            spacing: Views.Theme.spaceMD
            Views.PlainLabel {
                Layout.fillWidth: true; wrapMode: Text.Wrap
                color: Views.Theme.secondary
                text: qsTr("放弃后，所有页面尚未保存的改动都将丢失。")
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "unsavedDiscardButton"; text: qsTr("放弃改动")
                role: "destructive"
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
            Views.ViewButton {
                objectName: "unsavedSaveButton"; text: qsTr("保存并关闭"); variant: "primary"
                enabled: settings.canSave
                onClicked: {
                    unsaved.close()
                    settings.save(false, true)
                }
            }
        }
    }
}
