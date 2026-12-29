pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

ScrollView {
    id: pane
    objectName: "diagPane"
    required property var bridge
    required property bool saving
    readonly property var result: bridge.diagState
    readonly property string savedUrl: bridge.diagConfig.uploadUrl || ""
    readonly property bool hasToken: bridge.diagConfig.hasToken === true
    readonly property bool sameServer: address.text.trim() === savedUrl
    readonly property bool dirty: !sameServer || token.text.length > 0 || clearToken
    readonly property bool editable: bridge.preferencesAvailable && !saving && !result.busy
    readonly property bool ready: editable && !bridge.busy
    readonly property bool configured: savedUrl.length > 0
    readonly property bool valid: address.text.trim() === "" ? token.text === ""
        : /^(https:\/\/[^\/?#\\\s@]+|http:\/\/(127\.0\.0\.1|localhost)(:\d+)?)([\/?][^#\\\s]*)?$/i.test(address.text.trim())
    readonly property string validationError: qsTr("请填写有效的 HTTPS 上传地址，令牌请单独输入。")
    readonly property string targetHost: /^https?:\/\/([^\/?#@\s]+)(?:[\/?#]|$)/i.exec(savedUrl)?.[1] || ""
    readonly property string redaction: qsTr("仅包含脱敏的本机日志与状态摘要，不含密钥、令牌和剪贴板内容。")
    readonly property bool canUpload: ready && configured && !!targetHost && !dirty && valid
    readonly property bool confirming: confirmation.visible
    property string confirmedUrl: ""
    property bool clearToken: false
    clip: true
    contentWidth: availableWidth
    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
    ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
    ScrollBar.vertical.palette.mid: Views.Theme.muted
    ScrollBar.vertical.palette.dark: Views.Theme.secondary

    function reset() {
        dismiss()
        address.text = savedUrl
        token.clear()
        clearToken = false
    }
    function save() {
        const secret = token.text
        token.clear()
        bridge.setDiagConfig(address.text.trim(), secret, clearToken)
    }
    function clearSecret() { token.clear() }
    function focusError() {
        contentItem.contentY = Math.max(0, contentHeight - availableHeight)
        address.forceActiveFocus()
    }
    function dismiss() { confirmation.close() }
    onSavedUrlChanged: {
        confirmedUrl = ""
        reset()
    }
    onVisibleChanged: if (!visible) dismiss()

    component Hint: Views.PlainLabel {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        textRole: "caption"
        color: Views.Theme.secondary
        wrapMode: Text.Wrap
    }
    component FieldRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: Views.Theme.rowHeight
        spacing: Views.Theme.spaceSM
    }
    component FieldTitle: Views.PlainLabel {
        Layout.preferredWidth: 120
        font.pixelSize: Views.Theme.compact
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: Views.Theme.spaceLG
        Views.KleinGroup {
            title: qsTr("诊断包 · 立即执行")
            verticalPadding: Views.Theme.spaceMD
            rowSpacing: Views.Theme.spaceXS
            Views.PlainLabel {
                objectName: "diagUploadTarget"
                Layout.fillWidth: true
                Layout.minimumWidth: 0
                wrapMode: Text.WrapAnywhere
                elide: Text.ElideNone
                text: pane.targetHost ? qsTr("上传至 %1").arg(pane.targetHost) : qsTr("未配置上传服务器，可导出到本机。")
            }
            Hint { text: pane.redaction }
            FieldRow {
                Views.ViewButton {
                    objectName: "diagExport"
                    text: pane.result.action === "export-diag" ? qsTr("正在导出…") : qsTr("导出诊断包")
                    primary: !pane.configured && !pane.dirty
                    enabled: pane.ready
                    onClicked: pane.bridge.exportDiagnostics()
                }
                Views.ViewButton {
                    objectName: "diagUpload"
                    text: pane.result.action === "upload-diag" ? qsTr("正在上传…") : qsTr("上传诊断包")
                    primary: pane.configured && !pane.dirty
                    enabled: pane.canUpload && !pane.confirming
                    onClicked: {
                        if (pane.confirmedUrl === pane.savedUrl) pane.bridge.uploadDiagnostics()
                        else confirmation.open()
                    }
                }
                Hint {
                    horizontalAlignment: Text.AlignRight
                    textRole: "mono"
                    font.pixelSize: Views.Theme.caption
                    text: pane.result.sizeBytes ? Views.TransferFormat.size(pane.result.sizeBytes)
                        : qsTr("ZIP · 最大 %1").arg(Views.TransferFormat.size(5 * 1024 * 1024))
                }
            }
            Hint {
                objectName: "diagFeedback"
                text: pane.result.error || pane.result.message || qsTr("导出位置  %1").arg(pane.bridge.diagConfig.defaultExportDir || "")
                color: pane.result.error ? Views.Theme.danger : Views.Theme.secondary
                maximumLineCount: 2
            }
            RowLayout {
                Layout.fillWidth: true
                visible: !!pane.result.lastExportPath
                Hint {
                    text: pane.result.lastExportPath
                    font.family: Views.Theme.monoFontFamily
                    wrapMode: Text.NoWrap
                    elide: Text.ElideMiddle
                }
                Views.ViewButton {
                    objectName: "diagReveal"
                    variant: "quiet"
                    text: qsTr("打开位置")
                    enabled: pane.ready
                    onClicked: pane.bridge.revealDiagFile(pane.result.lastExportPath)
                }
            }
            RowLayout {
                Layout.fillWidth: true
                visible: !!pane.result.lastUploadRef
                Hint { text: qsTr("上传回执  %1").arg(pane.result.lastUploadRef); maximumLineCount: 2 }
                Views.ViewButton {
                    objectName: "diagCopy"
                    variant: "quiet"
                    text: qsTr("复制回执")
                    onClicked: pane.bridge.copyDiagReference()
                }
            }
        }
        Views.KleinGroup {
            title: qsTr("上传服务器")
            verticalPadding: Views.Theme.spaceMD
            Hint {
                text: qsTr("点击「确定」或「应用」保存地址，留空可停用上传。")
                Layout.bottomMargin: 6
            }
            FieldRow {
                FieldTitle { text: qsTr("上传地址") }
                Views.KleinField {
                    id: address
                    objectName: "diagUrl"
                    font.family: Views.Theme.monoFontFamily
                    Layout.fillWidth: true
                    Layout.minimumWidth: 0
                    enabled: pane.editable
                    Accessible.name: qsTr("上传地址")
                    placeholderText: "https://logs.example.com/upload"
                    maximumLength: 4096
                }
            }
            FieldRow {
                FieldTitle { text: qsTr("访问令牌（可选）") }
                Views.KleinField {
                    id: token
                    objectName: "diagToken"
                    Layout.fillWidth: true
                    Layout.minimumWidth: 0
                    enabled: pane.editable && !pane.clearToken
                    echoMode: TextInput.Password
                    passwordMaskDelay: 0
                    inputMethodHints: Qt.ImhHiddenText | Qt.ImhSensitiveData | Qt.ImhNoPredictiveText
                    maximumLength: 4096
                    Accessible.name: qsTr("访问令牌")
                    placeholderText: pane.clearToken ? qsTr("保存后清除") : pane.hasToken && pane.sameServer
                        ? qsTr("已保存令牌") : qsTr("输入访问令牌")
                }
                Views.ViewButton {
                    objectName: "diagClear"
                    visible: pane.hasToken && pane.sameServer
                    enabled: pane.editable
                    variant: "quiet"
                    text: pane.clearToken ? qsTr("撤销清除") : qsTr("清除令牌")
                    onClicked: { token.clear(); pane.clearToken = !pane.clearToken }
                }
            }
            Hint {
                visible: pane.dirty && pane.valid
                text: pane.hasToken && !pane.sameServer ? qsTr("更改地址会清除原令牌。请应用设置后再上传。")
                    : qsTr("请先应用设置，再上传诊断包。")
            }
        }
    }
    Views.KleinDialog {
        id: confirmation
        objectName: "diagUploadConfirmDialog"
        dialogRole: "alert"
        title: qsTr("上传诊断包？")
        contentItem: ColumnLayout {
            spacing: Views.Theme.spaceSM
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.WrapAnywhere; elide: Text.ElideNone
                text: qsTr("将诊断包发送至 %1。").arg(pane.targetHost)
            }
            Hint { text: pane.redaction }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "diagUploadCancelButton"
                text: qsTr("取消")
                onClicked: pane.dismiss()
            }
            Views.ViewButton {
                objectName: "diagUploadConfirmButton"
                role: "primary"
                text: qsTr("上传诊断包")
                enabled: pane.canUpload
                onClicked: {
                    pane.confirmedUrl = pane.savedUrl
                    pane.dismiss()
                    pane.bridge.uploadDiagnostics()
                }
            }
        }
    }
}
