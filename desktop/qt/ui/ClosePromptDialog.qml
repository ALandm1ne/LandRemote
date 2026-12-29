pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

Views.KleinDialog {
    id: prompt
    required property var bridge
    required property var shell
    objectName: "closeConfirmDialog"
    title: qsTr("关闭 LandRemote 主窗口")
    width: Math.min(456, parent.width - 32)
    property bool rememberChoice: false
    property bool saving: false
    property string choice: ""
    property string errorText: ""
    property var previousFocus: null
    closePolicy: saving ? Popup.NoAutoClose : Popup.CloseOnEscape
    onRememberChoiceChanged: if (!rememberChoice) errorText = ""
    onAboutToShow: {
        previousFocus = prompt.parent.Window.window.activeFocusItem
        rememberChoice = false
        errorText = ""
        choice = ""
    }
    onClosed: {
        if (previousFocus && previousFocus.visible) previousFocus.forceActiveFocus()
        previousFocus = null
    }
    function dismiss() { if (!saving) close() }
    function confirm(mode) {
        if (saving) return
        if (rememberChoice) {
            save(mode)
            return
        }
        choice = mode
        errorText = ""
        execute()
    }
    function save(mode) {
        if (saving) return
        choice = mode
        errorText = ""
        saving = true
        bridge.setCloseMode(mode)
    }
    function execute() {
        if (saving) return
        if (choice === "hide" && !shell.trayAvailable) {
            errorText = qsTr("系统托盘不可用，请选择退出或取消。")
            return
        }
        close()
        if (choice === "hide") shell.hideToTray()
        else shell.exitApp()
    }
    Connections {
        target: prompt.bridge
        function onPreferenceFinished(op, ok) {
            if (!prompt.saving || op !== "set-close-mode") return
            prompt.saving = false
            if (ok && prompt.bridge.closeModeConfigured && prompt.bridge.closeMode === prompt.choice)
                prompt.execute()
            else prompt.errorText = qsTr("未能保存关闭偏好，请重试或仅本次执行。")
        }
    }
    contentItem: ColumnLayout {
        spacing: 10
        Views.PlainLabel {
            Layout.fillWidth: true
            wrapMode: Text.Wrap
            lineHeight: 1.2
            text: prompt.shell.trayAvailable ? qsTr("隐藏到系统托盘后，LandRemote 会继续在后台运行。")
                : qsTr("系统托盘不可用。关闭窗口将退出应用。")
        }
        Views.KleinGroup {
            caption: qsTr("勾选后将保存为默认关闭行为，随时可在「设置 → 常规与权限」中更改。")
            Views.KleinSwitch {
                objectName: "closeRememberSwitch"
                Layout.fillWidth: true
                Layout.preferredHeight: 38
                text: qsTr("记住我的选择，下次不再询问")
                trailingIndicator: true
                checked: prompt.rememberChoice
                enabled: !prompt.saving
                onToggled: prompt.rememberChoice = checked
            }
        }
        Views.PlainLabel {
            objectName: "closeSaveStatus"
            Layout.fillWidth: true
            visible: !!text
            wrapMode: Text.Wrap
            text: prompt.saving ? qsTr("正在保存…") : prompt.errorText
            color: prompt.saving ? Views.Theme.secondary : Views.Theme.danger
        }
        RowLayout {
            visible: !!prompt.errorText
            Views.ViewButton {
                objectName: "closeRetryButton"
                text: qsTr("重试")
                onClicked: prompt.save(prompt.choice)
            }
            Views.ViewButton {
                objectName: "closeOnceButton"
                text: qsTr("仅本次执行")
                enabled: prompt.choice !== "hide" || prompt.shell.trayAvailable
                onClicked: prompt.execute()
            }
        }
        Rectangle { Layout.fillWidth: true; implicitHeight: 1; color: Views.Theme.line }
        RowLayout {
            Layout.fillWidth: true; spacing: 8
            Views.ViewButton {
                objectName: "closeExitButton"; text: qsTr("直接退出应用")
                variant: "danger"
                enabled: !prompt.saving
                onClicked: prompt.confirm("exit")
            }
            Item { Layout.fillWidth: true }
            Views.ViewButton {
                objectName: "closeCancelButton"; text: qsTr("取消")
                variant: prompt.shell.trayAvailable ? "quiet" : "primary"
                enabled: !prompt.saving
                onClicked: prompt.dismiss()
            }
            Views.ViewButton {
                objectName: "closeHideButton"; text: qsTr("隐藏到系统托盘")
                variant: "primary"
                visible: prompt.shell.trayAvailable
                enabled: visible && !prompt.saving
                onClicked: prompt.confirm("hide")
            }
        }
    }
}
