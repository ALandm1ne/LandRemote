pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

ScrollView {
    id: pane
    objectName: "mediaInteractPane"
    required property var form
    readonly property var bridge: form.bridge
    readonly property var route: bridge.audioOutputState
    readonly property var viewport: form.draftViewport
    readonly property var sharing: bridge.hostAudio
    readonly property bool canShare: !!sharing.capable && !!sharing.canElevate
        && sharing.state !== "closing" && !bridge.hostAudioPending && bridge.hostAudioWritable
    property string recording: ""
    property string shortcutError: ""
    property Item shortcutTarget
    function focusShortcutError() {
        contentItem.contentY = Math.min(shortcuts.y, Math.max(0, contentHeight - availableHeight))
        if (shortcutTarget) shortcutTarget.forceActiveFocus(Qt.TabFocusReason)
    }
    property var remembered: ({})
    function resetRecording() {
        recording = ""
        shortcutError = ""
        remembered = Object.assign({}, bridge.defaultViewerShortcuts())
    }
    function editShortcut(action, chord, target) {
        const values = form.draftShortcuts
        if (chord !== "disabled" && Object.keys(values).some(k => k !== action && values[k] === chord)) {
            shortcutTarget = target
            shortcutError = qsTr("此组合键已用于其他操作，请选择不同的组合键。")
            return false
        }
        if (chord === "disabled") remembered[action] = values[action]
        const next = Object.assign({}, values)
        next[action] = chord
        form.draftShortcuts = next
        recording = ""
        shortcutError = ""
        return true
    }
    component ShortcutRow: RowLayout {
        id: row
        required property string action
        required property string label
        readonly property string chord: pane.form.draftShortcuts[action]
        readonly property bool listening: pane.recording === action
        Layout.fillWidth: true
        Layout.preferredHeight: Views.Theme.rowHeight
        enabled: pane.form.editable
        Views.PlainLabel {
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            text: row.label
        }
        Views.ViewButton {
            id: recorder
            objectName: "recordShortcut_" + row.action
            Layout.preferredWidth: Math.max(160, implicitWidth)
            Layout.minimumWidth: 0
            horizontalPadding: 6
            selected: row.listening
            text: row.listening ? qsTr("请按下组合键…") : row.chord === "disabled" ? qsTr("已禁用") : row.chord
            font.family: Views.Theme.monoFontFamily
            Accessible.name: row.label + " " + text
            onClicked: {
                pane.shortcutError = ""
                pane.recording = row.listening ? "" : row.action
                forceActiveFocus()
            }
            onActiveFocusChanged: if (!activeFocus && row.listening) {
                pane.recording = ""
                pane.shortcutError = ""
            }
            Keys.onShortcutOverride: event => { if (row.listening) event.accepted = true }
            Keys.onPressed: event => {
                if (!row.listening) return
                event.accepted = true
                if (event.isAutoRepeat) return
                if (event.key === Qt.Key_Escape) {
                    pane.recording = ""
                    pane.shortcutError = ""
                    return
                }
                if ([Qt.Key_Control, Qt.Key_Alt, Qt.Key_Shift, Qt.Key_Meta].includes(event.key)) return
                const chord = pane.bridge.recordViewerChord(event.key, event.modifiers)
                if (!chord) {
                    pane.shortcutTarget = recorder
                    pane.shortcutError = qsTr("请按修饰键和字母、数字、功能键或导航键。不能使用 Ctrl+Alt+Delete。")
                    return
                }
                pane.editShortcut(row.action, chord, recorder)
            }
        }
        Views.KleinSwitch {
            objectName: "enableShortcut_" + row.action
            Accessible.name: qsTr("启用") + row.label
            checked: row.chord !== "disabled"
            onToggled: {
                if (!pane.editShortcut(row.action, checked ? pane.remembered[row.action] : "disabled", recorder))
                    checked = Qt.binding(() => row.chord !== "disabled")
            }
        }
    }
    property string confirmation: ""
    readonly property string consentScope: canShare && sharing.processAvailable
        ? sharing.workerInstance + "/" + sharing.generation : ""
    onConsentScopeChanged: confirmation = ""
    onVisibleChanged: confirmation = ""
    function backendName(value) {
        // A standalone helper cannot observe another process's capture.
        if (!sharing.capable || sharing.state === "unconfirmed") return qsTr("未确认")
        switch (value) {
        case "endpoint": return qsTr("默认播放设备")
        case "process": return qsTr("进程回环")
        case "off": return qsTr("关闭")
        case "none": return qsTr("未采集")
        default: return qsTr("未确认")
        }
    }
    Timer {
        interval: 2000
        running: pane.visible && pane.form.visible
        triggeredOnStart: true
        repeat: true
        onTriggered: pane.bridge.queryHostAudio()
    }
    property alias volume: settingsVolume.value
    readonly property bool popupOpen: settingsOutput.popupOpen
    ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
    ScrollBar.vertical.palette.mid: Views.Theme.muted
    ScrollBar.vertical.palette.dark: Views.Theme.secondary
    clip: true
    contentWidth: availableWidth

    component Rule: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1
        color: Views.Theme.line
    }
    component DeviceName: Views.PlainLabel {
        id: device
        Layout.fillWidth: true; Layout.minimumWidth: 0
        textRole: "caption"
        color: Views.Theme.secondary
        HoverHandler { id: hover }
        Views.KleinToolTip {
            text: device.text
            visible: hover.hovered && device.truncated
        }
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: Views.Theme.spaceMD
        Views.KleinGroup {
            objectName: "settingsPlaybackGroup"
            title: qsTr("本机播放")
            caption: settingsOutput.needsAttention ? "" : pane.form.draftOutput
                ? qsTr("锁定的设备断开后会暂停播放，重新连接后恢复。")
                : qsTr("可在各设备的「画质与音频」中单独选择播放设备。")
            RowLayout {
                Layout.fillWidth: true
                Layout.preferredHeight: Math.max(Views.Theme.rowHeight, settingsOutput.implicitHeight + Views.Theme.spaceSM)
                spacing: Views.Theme.spaceSM
                Views.PlainLabel {
                    text: qsTr("播放设备")
                    Layout.fillWidth: true
                    Layout.minimumWidth: implicitWidth
                }
                Views.AudioOutputSelector {
                    id: settingsOutput; objectName: "settingsAudioOutput"
                    Layout.preferredWidth: 300; Layout.minimumWidth: 0
                    selectedMode: pane.form.draftOutput ? "pinned" : "default"
                    selectedDeviceId: pane.form.draftOutput
                    outputs: pane.bridge.audioOutputs
                    supported: pane.bridge.audioOutputsSupported
                    busy: !pane.form.editable || pane.bridge.busy
                    status: pane.route.status || "idle"
                    requestedId: pane.route.requestedId || ""
                    activeId: pane.route.activeId || ""
                    activeName: pane.route.activeName || ""
                    errorText: pane.route.error || pane.bridge.audioOutputError || ""
                    onChosen: id => pane.form.draftOutput = id
                    onRefreshRequested: pane.bridge.listAudioOutputs()
                }
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                spacing: Views.Theme.spaceSM
                Views.PlainLabel { text: qsTr("音量"); Layout.fillWidth: true }
                Views.KleinSlider {
                    id: settingsVolume; objectName: "settingsAudioVolume"
                    Layout.preferredWidth: 158; Layout.minimumWidth: 110
                    Accessible.name: qsTr("本机播放音量")
                    from: 0; to: 100; stepSize: 1
                    enabled: pane.form.editable
                }
                Views.PlainLabel {
                    Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                    textRole: "numeric"
                    text: settingsVolume.valueAt(settingsVolume.position) + "%"
                    font.pixelSize: Views.Theme.compact
                }
                Views.KleinSwitch {
                    objectName: "toggleAudioMute"; text: qsTr("静音")
                    Layout.leftMargin: 4
                    trailingIndicator: true
                    readonly property bool selected: pane.form.draftMuted
                    checked: selected; enabled: pane.form.editable && pane.bridge.controllerAvailable
                    onClicked: pane.form.draftMuted = !pane.form.draftMuted
                }
            }
            RowLayout {
                Layout.fillWidth: true
                Layout.preferredHeight: Views.Theme.controlHeight
                spacing: Views.Theme.spaceSM
                // Only compare routes when the draft or actual output differs
                // from the request. The picker already explains a paused pin.
                visible: settingsOutput.needsAttention && (settingsOutput.requestedId !== settingsOutput.selectedDeviceId
                    || (!!settingsOutput.activeId && settingsOutput.activeId !== settingsOutput.requestedId))
                Views.PlainLabel { text: qsTr("请求设备"); textRole: "caption" }
                DeviceName {
                    objectName: "mediaRequestedOutput"
                    text: settingsOutput.requestedName
                }
                Views.PlainLabel { text: qsTr("实际输出"); textRole: "caption" }
                DeviceName {
                    objectName: "mediaActiveOutput"
                    text: settingsOutput.playingName || (settingsOutput.activeId ? qsTr("正在获取设备名称…") : qsTr("未播放"))
                }
            }
        }
        Views.KleinGroup {
            objectName: "settingsViewportGroup"
            enabled: pane.form.editable
            title: qsTr("画面与窗口")
            caption: pane.form.viewportBase.revision ? qsTr("已单独设置的设备会保留自己的选择。") : ""
            Views.KleinSwitch {
                objectName: "settingsHudVisible"; text: qsTr("默认显示状态浮窗")
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                trailingIndicator: true
                checked: pane.form.draftHud
                onClicked: pane.form.draftHud = !pane.form.draftHud
            }
            ColumnLayout {
                visible: !!pane.form.viewportBase.revision
                Layout.fillWidth: true
                spacing: 0
                Rule {}
                RowLayout {
                    Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                    Views.PlainLabel { text: qsTr("画面缩放"); Layout.fillWidth: true }
                    Views.KleinSegmented {
                        Accessible.name: qsTr("画面缩放")
                        Layout.preferredWidth: 216
                        currentValue: pane.viewport.scaleMode || "fit"
                        model: [
                            {objectName: "settingsViewportFit", label: qsTr("适应"), value: "fit"},
                            {objectName: "settingsViewportActual", label: qsTr("1:1"), value: "actual_1to1"},
                            {objectName: "settingsViewportFill", label: qsTr("填充"), value: "fill"}
                        ]
                        onChosen: value => pane.form.editViewport({scaleMode: value})
                    }
                }
                Rule {}
                Views.KleinSwitch {
                    objectName: "settingsDefaultWindowed"
                    text: qsTr("连接时以窗口模式打开")
                    Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                    trailingIndicator: true
                    checked: pane.viewport.defaultWindowed !== false
                    onClicked: pane.form.editViewport({defaultWindowed: checked})
                }
                Rule {}
                Views.KleinSwitch {
                    objectName: "settingsEdgePan"
                    text: qsTr("边缘跟随平移")
                    Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                    trailingIndicator: true
                    checked: !!pane.viewport.edgePanEnabled
                    onClicked: pane.form.editViewport({edgePanEnabled: checked})
                }
                Rule {}
                Views.KleinSwitch {
                    objectName: "settingsRememberWindowBounds"
                    text: qsTr("记住窗口位置和大小")
                    Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                    trailingIndicator: true
                    checked: pane.viewport.rememberWindowBounds !== false
                    onClicked: pane.form.editViewport({rememberWindowBounds: checked})
                }
                Rule {}
                RowLayout {
                    Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                    Views.ViewButton {
                        objectName: "settingsImportLegacyViewport"
                        text: qsTr("导入旧版视口设置")
                        enabled: Object.keys(pane.bridge.legacyViewport).length > 0
                        variant: "secondary"
                        onClicked: pane.form.editViewport(pane.bridge.legacyViewport)
                    }
                    Item { Layout.fillWidth: true }
                    Views.ViewButton {
                        objectName: "settingsResetViewport"
                        text: qsTr("恢复默认")
                        variant: "quiet"
                        onClicked: pane.form.draftViewport = {
                            scaleMode: "fit", defaultWindowed: true, edgePanEnabled: false, rememberWindowBounds: true
                        }
                    }
                }
            }
        }
        Views.KleinGroup {
            id: shortcuts
            objectName: "settingsShortcutsGroup"
            title: qsTr("远控快捷键")
            caption: qsTr("点击组合键开始录制，按 Esc 取消。禁用后，按键将直接发送到远端。")
            ShortcutRow { action: "fullscreen"; label: qsTr("进入 / 退出全屏") }
            Views.PlainLabel {
                objectName: "fullscreenExitHint"
                visible: pane.form.draftShortcuts.fullscreen === "disabled"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                Layout.bottomMargin: Views.Theme.spaceSM
                textRole: "caption"
                wrapMode: Text.Wrap
                color: pane.form.shell.trayAvailable ? Views.Theme.secondary : Views.Theme.warningText
                text: pane.form.shell.trayAvailable
                    ? qsTr("禁用快捷键后，可右键单击系统托盘图标，选择「退出远控全屏」。")
                    : qsTr("系统托盘不可用。禁用快捷键后，远控窗口将无法进入全屏。")
            }
            Rule {}
            ShortcutRow { action: "mute"; label: qsTr("切换远端静音") }
            Rule {}
            ShortcutRow { action: "sas"; label: qsTr("发送 Ctrl+Alt+Del") }
            Rule {}
            RowLayout {
                Layout.fillWidth: true
                Layout.minimumHeight: Views.Theme.rowHeight
                Views.PlainLabel {
                    objectName: "shortcutError"
                    Layout.fillWidth: true
                    Layout.minimumWidth: 0
                    color: Views.Theme.danger
                    font.pixelSize: Views.Theme.caption
                    text: pane.shortcutError
                    wrapMode: Text.Wrap
                }
                Views.ViewButton {
                    objectName: "resetViewerShortcuts"
                    text: qsTr("恢复默认")
                    variant: "quiet"
                    enabled: pane.form.editable
                    onClicked: {
                        pane.resetRecording()
                        pane.form.draftShortcuts = pane.bridge.defaultViewerShortcuts()
                    }
                }
            }
        }
        Views.KleinGroup {
            title: qsTr("被控时共享声音 · 更改立即生效")
            caption: pane.sharing.processAvailable ? qsTr("声音共享独立于本机播放音量和静音设置。")
                : qsTr("当前系统或版本尚未通过进程回环验证。仅在手动选择后共享默认播放设备的声音。")
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                Views.StatusBadge {
                    objectName: "hostAudioStatus"
                    readonly property string phase: pane.sharing.state || "unconfirmed"
                    tone: phase === "active" ? "online" : phase === "off" || phase === "ready" ? "neutral" : "warning"
                    text: {
                        switch (phase) {
                        case "off": return qsTr("已关闭")
                        case "closing": return qsTr("关闭中")
                        case "active": return qsTr("正在共享")
                        case "ready": return pane.sharing.applied ? qsTr("等待连接") : qsTr("已保存，等待主机应用")
                        case "blocked": return qsTr("已阻断")
                        default: return qsTr("状态未确认")
                        }
                    }
                }
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "hostAudioEmergencyStop"
                    text: qsTr("紧急关闭声音共享")
                    role: pane.sharing.state === "off" ? "secondary" : "destructive"
                    onClicked: {
                        pane.confirmation = ""
                        pane.bridge.stopHostAudio()
                    }
                }
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                Views.PlainLabel {
                    objectName: "hostAudioConfigured"
                    Layout.fillWidth: true
                    text: qsTr("配置 · %1").arg(pane.backendName(pane.sharing.configured))
                }
                Views.PlainLabel {
                    objectName: "hostAudioActive"
                    color: Views.Theme.secondary
                    text: qsTr("实际采集 · %1").arg(pane.backendName(pane.sharing.active))
                }
            }
            Views.PlainLabel {
                objectName: "hostAudioReason"
                Layout.fillWidth: true; Layout.bottomMargin: 6
                text: pane.sharing.reason || ""
                visible: !!text
                font.pixelSize: Views.Theme.compact
                color: Views.Theme.secondary; wrapMode: Text.Wrap
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                visible: !pane.confirmation
                Views.ViewButton {
                    objectName: "hostAudioEndpoint"
                    text: qsTr("共享默认播放设备")
                    enabled: pane.canShare
                    onClicked: pane.bridge.applyHostAudio("endpoint", 0)
                }
                Views.ViewButton {
                    objectName: "hostAudioProcess"
                    text: qsTr("进程回环…")
                    enabled: !!pane.consentScope
                    onClicked: pane.confirmation = pane.consentScope
                }
                Item { Layout.fillWidth: true }
            }
            Views.PlainLabel {
                objectName: "hostAudioConsentWarning"
                visible: !!pane.confirmation
                Layout.fillWidth: true; Layout.topMargin: 8
                text: qsTr("进程回环可能包含其他播放设备上的声音。是否允许共享？")
                wrapMode: Text.Wrap
            }
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                visible: !!pane.confirmation
                Views.ViewButton {
                    objectName: "hostAudioConsentAccept"
                    text: qsTr("确认共享")
                    enabled: !!pane.confirmation && pane.confirmation === pane.consentScope
                    onClicked: {
                        pane.confirmation = ""
                        pane.bridge.applyHostAudio("process", 1)
                    }
                }
                Views.ViewButton {
                    objectName: "hostAudioConsentCancel"
                    text: qsTr("取消")
                    onClicked: pane.confirmation = ""
                }
                Item { Layout.fillWidth: true }
            }
        }
    }
}
