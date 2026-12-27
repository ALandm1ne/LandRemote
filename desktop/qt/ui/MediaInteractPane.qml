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
    // General retains its quick controls. Only the visible LayoutItemProxy
    // hosts this group, so switching pages never copies a draft or picker.
    readonly property Item playbackGroup: Views.KleinGroup {
        spacing: 4
        title: qsTr("远控窗口")
        Views.KleinSwitch {
            objectName: "settingsHudVisible"; text: qsTr("默认显示状态浮窗")
            Layout.fillWidth: true; Layout.preferredHeight: 36
            trailingIndicator: true
            enabled: pane.form.editable
            checked: pane.form.draftHud
            onClicked: pane.form.draftHud = !pane.form.draftHud
        }
        Rule {}
        RowLayout {
            Layout.fillWidth: true
            Layout.preferredHeight: Math.max(40, settingsOutput.implicitHeight + 6)
            spacing: 6
            Views.PlainLabel { text: qsTr("默认播放设备"); Layout.fillWidth: true }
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
            Layout.fillWidth: true; Layout.preferredHeight: 36
            spacing: 8
            Views.PlainLabel { text: qsTr("默认播放音量"); Layout.fillWidth: true }
            Views.KleinSlider {
                id: settingsVolume; objectName: "settingsAudioVolume"
                Layout.preferredWidth: 146; Layout.minimumWidth: 110
                Accessible.name: qsTr("本机播放音量")
                from: 0; to: 100; stepSize: 1
                enabled: pane.form.editable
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
                readonly property bool selected: pane.form.draftMuted
                checked: selected; enabled: pane.form.editable && pane.bridge.controllerAvailable
                onClicked: pane.form.draftMuted = !pane.form.draftMuted
            }
        }
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: 16
        LayoutItemProxy { target: pane.playbackGroup }
        Views.KleinGroup {
            title: qsTr("本机播放")
            caption: qsTr("在设备的「画质与音频」中可单独选择播放设备。锁定的设备断开后，声音会暂停，直到该设备重新连接。")
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: 42
                Views.PlainLabel { text: qsTr("请求设备") }
                Views.PlainLabel {
                    objectName: "mediaRequestedOutput"
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    horizontalAlignment: Text.AlignRight
                    color: Views.Theme.secondary
                    text: settingsOutput.requestedName
                }
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: 42
                Views.PlainLabel { text: qsTr("实际输出") }
                Views.PlainLabel {
                    objectName: "mediaActiveOutput"
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    horizontalAlignment: Text.AlignRight
                    color: Views.Theme.secondary
                    text: settingsOutput.playingName || (settingsOutput.activeId ? qsTr("正在获取设备名称…") : qsTr("未播放"))
                }
            }
        }
        Views.KleinGroup {
            title: qsTr("远控快捷键")
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: 42
                Views.PlainLabel { Layout.fillWidth: true; text: qsTr("切换全屏") }
                Views.PlainLabel { text: "Ctrl+Alt+F"; font.family: Views.Theme.monoFontFamily; color: Views.Theme.secondary }
            }
        }
    }
}
