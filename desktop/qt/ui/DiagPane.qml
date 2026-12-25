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
        : /^(https:\/\/[^\/\s@]+|http:\/\/(127\.0\.0\.1|localhost)(:\d+)?)(\/[^#\s]*)?$/i.test(address.text.trim())
    property bool clearToken: false
    clip: true
    contentWidth: availableWidth
    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff

    function reset() {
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
    onSavedUrlChanged: reset()

    component Hint: Views.PlainLabel {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        font.pixelSize: Views.Theme.caption
        color: Views.Theme.secondary
        wrapMode: Text.Wrap
    }
    component FieldRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 40
        spacing: 8
    }
    component FieldTitle: Views.PlainLabel {
        Layout.preferredWidth: 120
        font.pixelSize: Views.Theme.compact
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: 14
        Views.KleinGroup {
            verticalPadding: 12
            rowSpacing: 4
            Views.PlainLabel {
                Layout.fillWidth: true
                wrapMode: Text.Wrap
                font.pixelSize: Views.Theme.compact
                text: qsTr("自动收集并脱敏本机日志与状态摘要（不含密钥、令牌及剪贴板内容）。")
            }
            FieldRow {
                Layout.topMargin: 6
                Views.ViewButton {
                    objectName: "diagExport"
                    text: pane.result.action === "export-diag" ? qsTr("正在导出…") : qsTr("导出诊断包")
                    primary: !pane.configured && !pane.dirty
                    enabled: pane.ready
                    onClicked: pane.bridge.exportDiagnostics()
                }
                Views.ViewButton {
                    objectName: "diagUpload"
                    text: pane.result.action === "upload-diag" ? qsTr("正在上传…") : qsTr("一键上传日志")
                    primary: pane.configured && !pane.dirty
                    enabled: pane.ready && pane.configured && !pane.dirty
                    onClicked: pane.bridge.uploadDiagnostics()
                }
                Hint {
                    horizontalAlignment: Text.AlignRight
                    text: pane.result.sizeBytes ? Math.ceil(pane.result.sizeBytes / 1024) + " KiB" : qsTr("ZIP · 最大 5 MiB")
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
            title: qsTr("日志服务器配置")
            verticalPadding: 12
            Hint {
                text: qsTr("仅在点击上传时发送到指定服务器。留空可停用上传。")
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
                visible: pane.dirty
                color: pane.valid ? Views.Theme.secondary : Views.Theme.danger
                text: !pane.valid ? qsTr("请填写有效的 HTTPS 上传地址，令牌请单独输入。")
                    : pane.hasToken && !pane.sameServer ? qsTr("更改地址会清除原令牌。请应用设置后再上传。")
                    : qsTr("请先应用设置，再上传日志。")
            }
        }
    }
}
