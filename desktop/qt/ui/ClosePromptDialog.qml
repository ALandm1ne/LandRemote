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
    dialogRole: "alert"
    title: qsTr("关闭主窗口？")
    readonly property bool losesSharing: bridge.canDisconnect && bridge.ownedHostAvailable
    property bool saveFailed: false
    property bool rememberChoice: false
    property bool saving: false
    property string choice: ""
    property string errorText: ""
    property var previousFocus: null
    closePolicy: saving ? Popup.NoAutoClose : Popup.CloseOnEscape
    onRememberChoiceChanged: if (!rememberChoice) { saveFailed = false; errorText = "" }
    onAboutToShow: {
        previousFocus = prompt.parent.Window.window.activeFocusItem
        saveFailed = false
        rememberChoice = false
        errorText = ""
        choice = ""
    }
    onClosed: {
        if (previousFocus && previousFocus.visible) previousFocus.forceActiveFocus()
        previousFocus = null
    }
    function safeDefault() {
        if (saving) return
        if (saveFailed || !shell.trayAvailable) dismiss()
        else confirm("hide")
    }
    Shortcut { sequence: "Return"; enabled: prompt.visible; autoRepeat: false; onActivated: prompt.safeDefault() }
    Shortcut { sequence: "Enter"; enabled: prompt.visible; autoRepeat: false; onActivated: prompt.safeDefault() }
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
        saveFailed = false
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
            else {
                prompt.saveFailed = true
                prompt.errorText = qsTr("未能保存“%1”偏好。请重试或仅本次执行。")
                    .arg(prompt.choice === "exit" ? qsTr("退出应用") : qsTr("隐藏到托盘"))
            }
        }
    }
    contentItem: ColumnLayout {
        spacing: Views.Theme.spaceMD
        Views.PlainLabel {
            objectName: "closePromptMessage"
            Layout.fillWidth: true
            wrapMode: Text.Wrap
            lineHeight: 1.2
            text: (prompt.shell.trayAvailable ? qsTr("隐藏到系统托盘后，应用将在后台继续运行。")
                                              : qsTr("系统托盘不可用。关闭窗口将退出应用。"))
                + (prompt.bridge.canDisconnect
                   ? "\n" + (prompt.shell.trayAvailable ? qsTr("隐藏窗口不会停止当前屏幕共享。") : qsTr("本机正在共享屏幕。"))
                     + (prompt.losesSharing ? qsTr("退出应用将停止共享。") : "")
                   : "")
        }
        Views.KleinCheckbox {
            objectName: "closeRememberCheckbox"
            text: qsTr("记住我的选择，下次不再询问")
            checked: prompt.rememberChoice
            enabled: !prompt.saving
            onToggled: prompt.rememberChoice = checked
        }
        Views.PlainLabel {
            objectName: "closeSaveStatus"
            Layout.fillWidth: true
            visible: !!text
            wrapMode: Text.Wrap
            text: prompt.saving ? qsTr("正在保存…") : prompt.errorText
            color: prompt.saving ? Views.Theme.secondary : Views.Theme.danger
        }
    }
    footer: Views.KleinDialogActions {
        enabled: !prompt.saving
        Views.ViewButton {
            objectName: "closeExitButton"
            visible: !prompt.saveFailed
            text: qsTr("退出应用")
            role: prompt.losesSharing ? "destructive" : "secondary"
            onClicked: prompt.confirm("exit")
        }
        Views.ViewButton {
            objectName: "closeCancelButton"
            text: qsTr("取消")
            onClicked: prompt.dismiss()
        }
        Views.ViewButton {
            objectName: "closeHideButton"
            visible: !prompt.saveFailed && prompt.shell.trayAvailable
            text: qsTr("隐藏到托盘")
            role: "primary"
            onClicked: prompt.confirm("hide")
        }
        Views.ViewButton {
            objectName: "closeOnceButton"
            visible: prompt.saveFailed
            text: qsTr("仅本次执行")
            enabled: prompt.choice !== "hide" || prompt.shell.trayAvailable
            onClicked: prompt.execute()
        }
        Views.ViewButton {
            objectName: "closeRetryButton"
            visible: prompt.saveFailed
            text: qsTr("重试保存")
            role: "primary"
            enabled: prompt.choice !== "hide" || prompt.shell.trayAvailable
            onClicked: prompt.save(prompt.choice)
        }
    }
}
