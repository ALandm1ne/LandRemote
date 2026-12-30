pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../qt/ui" as Icons

ColumnLayout {
    id: selector
    property bool allowInherit: false
    property string inheritedDeviceId: ""
    property string inheritedLabel: labelFor(inheritedDeviceId)
    property string selectedMode: "default"
    property string selectedDeviceId: ""
    property var outputs: []
    property bool supported: true
    property string status: "idle"
    property string requestedId: selectedMode === "inherit" ? inheritedDeviceId : selectedDeviceId
    property string activeId: ""
    property string activeName: ""
    property string errorText: ""
    property bool busy: false
    property bool compact: false
    readonly property bool popupOpen: picker.popup.visible
    readonly property var devices: outputs.filter(d => d.active)
    readonly property string missing: qsTr("已保存设备（未连接）")
    // An unplugged pin can disappear entirely from the next enumeration.
    // Keep its label in this selector only, never use it to resolve a route.
    readonly property var requestedDevice: outputs.find(d => d.id === requestedId)
    property var lastRequestedDevice: null
    onRequestedDeviceChanged: if (requestedDevice?.name) lastRequestedDevice = requestedDevice
    readonly property string requestedName: !requestedId ? qsTr("系统默认设备")
        : lastRequestedDevice?.id === requestedId ? lastRequestedDevice.name : qsTr("已锁定设备")
    readonly property string playingName: activeName || outputs.find(d => d.id === activeId)?.name || ""
    readonly property string defaultLabel: {
        const device = devices.find(d => d.isDefault)
        return device ? qsTr("跟随系统默认（%1）").arg(labelFor(device.id)) : qsTr("跟随系统默认")
    }
    function labelFor(id) {
        if (!id) return defaultLabel
        const device = devices.find(d => d.id === id)
        if (!device) return status === "waiting_pinned" && id === lastRequestedDevice?.id
            ? qsTr("%1（未连接）").arg(lastRequestedDevice.name) : missing
        const matches = devices.filter(d => d.name === device.name)
        const name = device.name || qsTr("播放设备")
        return matches.length > 1 ? (matches.findIndex(d => d.id === id) + 1) + " · " + name : name
    }
    // A late enumeration must not replace a delegate between press and release.
    property var openChoices: null
    readonly property var choices: openChoices ?? liveChoices
    readonly property var liveChoices: {
        const result = []
        if (allowInherit) result.push({label: qsTr("继承全局设置 · %1").arg(inheritedLabel), value: null})
        result.push({label: defaultLabel, value: ""})
        for (const d of devices) result.push({label: labelFor(d.id), value: d.id})
        if (selectedMode === "pinned" && !devices.some(d => d.id === selectedDeviceId))
            result.push({label: labelFor(selectedDeviceId), value: selectedDeviceId, missing: true})
        return result
    }
    readonly property bool needsAttention: !supported || !!errorText
        || !["idle", "playing", "follow_default", "active"].includes(status)
        || (status === "idle" && !devices.length)
    readonly property string routeLabel: {
        if (!supported) return ""
        switch (status) {
        case "playing": return qsTr("播放中")
        case "waiting_pinned": return qsTr("等待重连")
        case "recovering": return qsTr("正在重试")
        case "unavailable": return qsTr("不可用")
        case "follow_default": return qsTr("跟随默认")
        default: return ""
        }
    }
    readonly property string caption: {
        if (!supported || status === "unsupported") return qsTr("当前构建不支持播放设备切换")
        if (status === "waiting_pinned") return qsTr("%1 · 播放已暂停").arg(requestedName)
        if (status === "recovering") return qsTr("正在恢复 · %1").arg(requestedName)
        if (status === "unavailable") return errorText || qsTr("暂无可用播放设备")
        if (status === "switching") return qsTr("正在切换播放设备…")
        if (status === "no-output") return qsTr("暂无可用播放设备")
        if (status === "failed") {
            const reason = errorText || qsTr("切换失败，继续使用原设备")
            return activeName ? qsTr("%1 · %2").arg(reason).arg(activeName) : reason
        }
        if (status === "fallback") {
            const route = qsTr("当前输出 · %1（已回退默认）").arg(playingName || qsTr("系统默认"))
            return errorText ? route + " · " + errorText : route
        }
        if (errorText) return errorText
        if (status === "playing" || status === "follow_default" || status === "active") {
            if (playingName) return qsTr("当前输出 · %1").arg(playingName)
            if (activeId) return qsTr("正在获取设备名称…")
            if (status === "follow_default") return qsTr("使用 Windows 默认播放设备")
        }
        return devices.length ? "" : qsTr("暂无可用播放设备")
    }
    signal chosen(var deviceId)
    signal refreshRequested()
    spacing: 3

    RowLayout {
        Layout.fillWidth: true
        spacing: 6
        KleinComboBox {
            id: picker
            objectName: "audioOutputPicker"
            Layout.fillWidth: true; Layout.minimumWidth: 0
            Layout.preferredWidth: 180
            implicitHeight: selector.compact ? Theme.compactControlHeight : Theme.controlHeight
            optionPrefix: "audioOutputOption"
            enabled: selector.supported && !selector.busy
            Accessible.name: qsTr("播放设备")
            model: selector.choices
            readonly property var requestedValue: selector.allowInherit && selector.selectedMode === "inherit"
                ? null : selector.selectedMode === "pinned" ? selector.selectedDeviceId : ""
            // Qt resets the index on a new model, even if the pin kept its position.
            currentIndex: model.findIndex(d => d.value === requestedValue)
            // A rejected command must not leave the closed picker displaying
            // the delegate that was clicked instead of the saved preference.
            displayText: model.find(d => d.value === requestedValue)?.label || ""
            onActivated: index => {
                const choice = selector.choices[index]
                if (choice && !choice.missing) selector.chosen(choice.value)
            }
            onOpening: selector.openChoices = selector.liveChoices
            onClosed: Qt.callLater(() => {
                if (!picker.popup.visible) selector.openChoices = null
            })
        }
        ViewButton {
            objectName: "refreshAudioOutputs"
            Layout.preferredWidth: picker.height
            implicitHeight: picker.height
            horizontalPadding: 0
            contentItem: Item {
                Icons.UtilityIcon { anchors.centerIn: parent; width: 16; height: 16; glyph: "refresh"; ink: Theme.secondary }
            }
            Accessible.name: qsTr("刷新播放设备")
            KleinToolTip { text: qsTr("刷新播放设备"); visible: parent.hovered }
            enabled: selector.supported && !selector.busy
            onClicked: selector.refreshRequested()
        }
    }
    RowLayout {
        Layout.fillWidth: true; Layout.minimumWidth: 0
        visible: selector.needsAttention
        spacing: Theme.spaceSM
        StatusBadge {
            objectName: "audioOutputRouteBadge"
            visible: !!text
            text: selector.routeLabel
            tone: selector.status === "waiting_pinned" || selector.status === "recovering" ? "warning"
                : selector.status === "unavailable" ? "danger"
                : selector.status === "playing" || selector.activeId ? "online" : "neutral"
        }
        PlainLabel {
            id: detail
            objectName: "audioOutputCaption"
            Layout.fillWidth: true; Layout.minimumWidth: 0
            visible: !!text
            text: selector.caption
            textRole: "caption"
            elide: Text.ElideMiddle
            HoverHandler { id: detailHover }
            KleinToolTip {
                objectName: "audioOutputDetailToolTip"
                text: detail.text
                visible: detailHover.hovered && detail.truncated
            }
            color: selector.status === "fallback" ? Theme.warningText
                : selector.status === "failed" || selector.errorText ? Theme.danger : Theme.secondary
        }
    }
}
