pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../qt/ui" as Icons

ScrollView {
    id: page
    required property var assistState
    property bool busy: false
    property int gutter: width < 400 ? 14 : width < 720 ? 24 : 28
    signal enabledRequested(bool enabled)
    signal refreshRequested()
    signal refreshPolicyRequested(string policy)
    signal copyInviteRequested()
    signal connectRequested(string targetId, string code, bool readOnly)
    signal disconnectRequested()
    signal removeRecentRequested(string targetId)
    signal clearRecentRequested()

    clip: true
    contentWidth: availableWidth
    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
    readonly property bool compact: height < 510
    readonly property int rowMargin: compact ? Theme.spacingSm : Theme.spacingMd
    readonly property bool hosting: assistState.allowIncoming
    readonly property string selfCode: hosting ? assistState.code : ""
    readonly property string hostPhase: assistState.hostPhase
    readonly property string outboundPhase: assistState.outboundPhase
    readonly property bool outboundActive: outboundPhase === "connecting" || outboundPhase === "connected"
    readonly property string targetId: partnerId.text.replace(/ /g, "")
    readonly property string targetCode: partnerCode.text.replace(/[ -]/g, "")
    readonly property bool canConnect: assistState.available && !busy && !outboundActive
        && /^[0-9]{9}$/.test(targetId) && /^[A-HJ-NP-Za-hj-np-z2-9]{8}$/.test(targetCode)
    property bool codeVisible: false
    property bool autofilled: false

    function applyInvite(invite) {
        partnerId.text = invite.formattedDeviceId
        partnerCode.text = invite.code
        autofilled = true
    }
    function showCopied() { copied.restart() }
    function requestConnection(readOnly) {
        if (!canConnect) return
        autofilled = false
        connectRequested(targetId, targetCode.toUpperCase(), readOnly)
    }
    function formattedId(id) {
        return id.replace(/^(\d{3})(\d{3})(\d{3})$/, "$1 $2 $3")
    }
    onSelfCodeChanged: {
        codeVisible = false
        copied.stop()
    }
    onVisibleChanged: if (!visible) {
        codeVisible = false
        refreshMenu.close()
    }
    Timer { id: copied; interval: 2500 }

    component Hairline: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1
        color: Theme.line
    }
    component Caption: PlainLabel {
        textRole: "caption"
        color: Theme.secondary
    }
    component Note: PlainLabel {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        color: Theme.secondary
        font.pixelSize: Theme.compact
        wrapMode: Text.Wrap
        elide: Text.ElideNone
    }
    component IconButton: ViewButton {
        id: button
        required property string glyph
        role: "quiet"
        implicitWidth: Theme.controlHeightSm
        implicitHeight: Theme.controlHeightSm
        horizontalPadding: 0
        Accessible.name: text
        contentItem: Item {
            Icons.UtilityIcon {
                anchors.centerIn: parent
                width: 17; height: 17
                glyph: button.glyph; ink: button.foreground
            }
        }
        KleinToolTip { text: button.text; visible: button.hovered || button.visualFocus }
    }
    component RefreshOption: MenuItem {
        id: option
        property string policy: ""
        objectName: policy ? "assistPolicy_" + policy : "assistRefreshNow"
        checkable: !!policy
        autoExclusive: checkable
        checked: checkable && page.assistState.refreshPolicy === policy
        indicator: null
        implicitHeight: Theme.controlHeight
        horizontalPadding: Theme.spacingSm
        contentItem: RowLayout {
            spacing: Theme.spacingSm
            Icons.UtilityIcon {
                implicitWidth: 16; implicitHeight: 16
                glyph: option.checkable ? "check" : "refresh"
                ink: option.checkable ? Theme.accentText : Theme.secondary
                opacity: option.checked || !option.checkable ? 1 : 0
            }
            PlainLabel {
                Layout.fillWidth: true
                text: option.text
                font.pixelSize: Theme.compact
                color: option.checked ? Theme.accentText : Theme.ink
            }
        }
        background: Rectangle {
            radius: Theme.smallRadius
            color: option.down ? Theme.pressedSurface : option.highlighted ? Theme.hoverSurface : Theme.surface
        }
        onTriggered: {
            if (policy) page.refreshPolicyRequested(policy)
            else page.refreshRequested()
        }
    }

    ColumnLayout {
        x: page.gutter
        width: Math.max(0, Math.min(760, page.availableWidth - 2 * page.gutter))
        spacing: page.compact ? Theme.spacingMd : Theme.groupSpacing

        ColumnLayout {
            Layout.fillWidth: true
            Layout.topMargin: page.compact ? Theme.spacingSm : Theme.groupSpacing
            spacing: Theme.spacingXs
            PlainLabel {
                text: qsTr("远程协助")
                font.pixelSize: Theme.heading; font.weight: Font.DemiBold
            }
            Note { text: qsTr("通过设备 ID 与临时验证码快速协助，不保存长期配对关系") }
            Note {
                visible: !page.assistState.available
                color: Theme.warningText
                text: page.assistState.reason || qsTr("请先配置可用的信令服务器以使用远程协助")
            }
        }

        KleinGroup {
            RowLayout {
                Layout.fillWidth: true
                Layout.preferredHeight: Theme.rowHeight
                PlainLabel {
                    Layout.fillWidth: true
                    text: qsTr("本设备"); font.weight: Font.DemiBold
                }
                KleinSwitch {
                    objectName: "assistAllowSwitch"
                    text: qsTr("允许他人远程协助")
                    font.pixelSize: Theme.compact
                    trailingIndicator: true
                    enabled: !page.busy && (page.assistState.available || page.hosting)
                    checked: page.hosting
                    onClicked: page.enabledRequested(checked)
                }
            }
            Hairline {}
            GridLayout {
                Layout.fillWidth: true
                Layout.topMargin: page.rowMargin
                Layout.bottomMargin: Theme.spacingSm
                columnSpacing: Theme.spacingLg; rowSpacing: Theme.spacingSm
                columns: width < 460 ? 1 : 2
                ColumnLayout {
                    Layout.fillWidth: true; Layout.preferredWidth: 160
                    Layout.alignment: Qt.AlignTop
                    spacing: Theme.spacingXs
                    Caption { text: qsTr("本设备 ID") }
                    PlainLabel {
                        objectName: "assistSelfId"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        Layout.preferredHeight: Theme.controlHeight
                        verticalAlignment: Text.AlignVCenter
                        textRole: "numeric"
                        font.family: Theme.monoFontFamily
                        font.pixelSize: 22; font.weight: Font.DemiBold
                        color: page.hosting && page.assistState.deviceId ? Theme.ink : Theme.muted
                        text: page.assistState.formattedDeviceId || page.formattedId(page.assistState.deviceId) || "––– ––– –––"
                    }
                    StatusBadge {
                        objectName: "assistHostStatus"
                        visible: page.hosting || page.hostPhase === "error"
                        mode: "pill"
                        text: {
                            switch (page.hostPhase) {
                            case "ready": return qsTr("等待协助")
                            case "active": return qsTr("正在被协助")
                            case "connecting": return qsTr("正在连接")
                            case "error": return qsTr("错误")
                            default: return qsTr("准备中")
                            }
                        }
                        tone: page.hostPhase === "error" ? "danger" : page.hostPhase === "active" ? "warning"
                            : page.hostPhase === "ready" ? "online" : "neutral"
                    }
                }
                ColumnLayout {
                    Layout.fillWidth: true; Layout.preferredWidth: 280
                    Layout.alignment: Qt.AlignTop
                    spacing: Theme.spacingXs
                    Caption { text: qsTr("临时验证码") }
                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spacingXs
                        PlainLabel {
                            objectName: "assistSelfCode"
                            Layout.minimumWidth: 100
                            textRole: "mono"; font.pixelSize: 20; font.weight: Font.DemiBold
                            color: page.selfCode ? Theme.ink : Theme.muted
                            text: page.codeVisible && page.selfCode ? page.selfCode : "••••••••"
                        }
                        IconButton {
                            objectName: "assistToggleCodeVisibility"
                            enabled: !!page.selfCode
                            glyph: page.codeVisible ? "eyeOff" : "eye"
                            text: page.codeVisible ? qsTr("隐藏验证码") : qsTr("显示验证码")
                            onClicked: page.codeVisible = !page.codeVisible
                        }
                        IconButton {
                            id: refreshButton
                            objectName: "assistRefreshMenuButton"
                            glyph: "gear"
                            text: qsTr("验证码刷新设置")
                            enabled: page.hosting && !page.busy && page.assistState.available
                            onClicked: refreshMenu.open()
                            Menu {
                                id: refreshMenu
                                objectName: "assistRefreshMenu"
                                x: refreshButton.width - width
                                y: refreshButton.height + Theme.spacingXs
                                width: 168
                                padding: Theme.spacingXs
                                margins: Theme.spacingSm
                                background: KleinSurface { radius: Theme.cardRadius }
                                RefreshOption { text: qsTr("立即刷新") }
                                MenuSeparator {
                                    padding: Theme.spacingXs
                                    contentItem: Rectangle { implicitHeight: 1; color: Theme.line }
                                }
                                RefreshOption { text: qsTr("每次远控结束"); policy: "after_session" }
                                RefreshOption { text: qsTr("每小时"); policy: "hourly" }
                                RefreshOption { text: qsTr("每 12 小时"); policy: "every_12h" }
                                RefreshOption { text: qsTr("每 24 小时"); policy: "every_24h" }
                                RefreshOption { text: qsTr("关闭"); policy: "off" }
                            }
                        }
                        Item { Layout.fillWidth: true }
                        ViewButton {
                            id: copyButton
                            objectName: "assistCopyInviteButton"
                            Layout.preferredWidth: 106
                            enabled: !!page.selfCode && !!page.assistState.deviceId
                            text: copied.running ? qsTr("已复制") : qsTr("复制并分享")
                            horizontalPadding: Theme.spacingSm
                            contentItem: Item {
                                Row {
                                    anchors.centerIn: parent
                                    spacing: Theme.spacingXs
                                    Icons.UtilityIcon {
                                        anchors.verticalCenter: parent.verticalCenter
                                        width: 16; height: 16
                                        glyph: copied.running ? "check" : "copy"
                                        ink: copied.running ? Theme.accentText : copyButton.foreground
                                    }
                                    PlainLabel {
                                        anchors.verticalCenter: parent.verticalCenter
                                        text: copyButton.text; font: copyButton.font
                                        color: copied.running ? Theme.accentText : copyButton.foreground
                                    }
                                }
                            }
                            onClicked: page.copyInviteRequested()
                        }
                    }
                    Caption {
                        visible: page.hosting
                        Layout.preferredHeight: 22
                        verticalAlignment: Text.AlignVCenter
                        text: {
                            switch (page.assistState.refreshPolicy) {
                            case "hourly": return qsTr("每小时自动刷新")
                            case "every_12h": return qsTr("每 12 小时自动刷新")
                            case "every_24h": return qsTr("每 24 小时自动刷新")
                            case "off": return qsTr("仅手动刷新")
                            default: return qsTr("每次远控结束自动刷新")
                            }
                        }
                    }
                }
            }
            Note {
                visible: !page.hosting
                Layout.bottomMargin: Theme.spacingSm
                font.pixelSize: Theme.caption
                text: qsTr("开启「允许他人远程协助」后生成临时验证码并接受协助连接")
            }
            Note {
                visible: page.hostPhase === "error" && !!text
                Layout.bottomMargin: Theme.spacingSm
                color: Theme.danger
                text: page.assistState.hostError
            }
        }

        KleinGroup {
            Layout.bottomMargin: page.compact ? Theme.spacingSm : Theme.spaceXL
            PlainLabel {
                Layout.topMargin: Theme.spacingSm
                font.weight: Font.DemiBold; text: qsTr("远控伙伴设备")
            }
            Note {
                Layout.topMargin: Theme.spacingXs
                Layout.bottomMargin: page.rowMargin
                text: qsTr("输入伙伴的设备 ID 与临时验证码发起远程协助，验证通过后可直接控制桌面")
            }
            Hairline {}
            GridLayout {
                id: form
                Layout.fillWidth: true
                Layout.topMargin: page.rowMargin
                Layout.bottomMargin: Theme.spacingSm
                columns: width < 304 ? 1 : width < 464 ? 2 : 3
                rowSpacing: Theme.spacingMd; columnSpacing: Theme.spacingMd
                ColumnLayout {
                    Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.preferredWidth: 1
                    spacing: Theme.spacingXs
                    Caption { text: partnerId.Accessible.name }
                    KleinField {
                        id: partnerId
                        objectName: "assistTargetIdInput"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.family: Theme.monoFontFamily
                        Accessible.name: qsTr("伙伴的设备 ID")
                        placeholderText: qsTr("输入 9 位设备 ID")
                        onTextEdited: page.autofilled = false
                        onAccepted: partnerCode.forceActiveFocus()
                    }
                }
                ColumnLayout {
                    Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.preferredWidth: 1
                    spacing: Theme.spacingXs
                    Caption { text: partnerCode.Accessible.name }
                    KleinField {
                        id: partnerCode
                        objectName: "assistTargetCodeInput"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.family: Theme.monoFontFamily
                        Accessible.name: qsTr("设备验证码")
                        placeholderText: qsTr("输入 8 位验证码")
                        onTextEdited: page.autofilled = false
                        onAccepted: page.requestConnection(false)
                    }
                }
                RowLayout {
                    Layout.columnSpan: form.columns === 2 ? 2 : 1
                    Layout.alignment: Qt.AlignRight | Qt.AlignBottom
                    spacing: Theme.spacingSm
                    ViewButton {
                        objectName: "assistReadOnlyButton"
                        enabled: page.canConnect
                        text: qsTr("只读观看")
                        onClicked: page.requestConnection(true)
                    }
                    ViewButton {
                        objectName: "assistConnectButton"
                        Layout.minimumWidth: 72
                        enabled: page.canConnect
                        variant: "primary"
                        text: qsTr("连接")
                        onClicked: page.requestConnection(false)
                    }
                }
            }
            RowLayout {
                visible: page.autofilled
                Layout.bottomMargin: Theme.spacingSm
                spacing: Theme.spacingXs
                Icons.UtilityIcon {
                    implicitWidth: 15; implicitHeight: 15
                    glyph: "check"; ink: Theme.accentText
                }
                Caption {
                    objectName: "assistClipboardHint"
                    text: qsTr("已自动识别剪贴板信息并填入")
                    color: Theme.accentText
                }
            }
            RowLayout {
                visible: page.outboundActive || page.outboundPhase === "failed"
                Layout.fillWidth: true
                Layout.bottomMargin: Theme.spacingSm
                Note {
                    objectName: "assistOutboundStatus"
                    color: page.outboundPhase === "failed" ? Theme.danger : Theme.secondary
                    text: page.outboundPhase === "failed" ? page.assistState.outboundError || qsTr("连接失败")
                        : page.outboundPhase === "connecting" ? qsTr("正在连接…")
                        : page.outboundPhase === "connected" ? qsTr("已连接 %1").arg(page.formattedId(page.assistState.outboundTargetId)) : ""
                }
                ViewButton {
                    objectName: "assistDisconnectButton"
                    visible: page.outboundActive
                    enabled: !page.busy
                    role: "destructive"
                    implicitHeight: Theme.compactControlHeight
                    text: page.outboundPhase === "connecting" ? qsTr("取消连接") : qsTr("断开连接")
                    onClicked: page.disconnectRequested()
                }
            }
            ColumnLayout {
                objectName: "assistRecentSection"
                visible: page.assistState.recentIds.length > 0
                Layout.fillWidth: true
                Layout.topMargin: Theme.spacingXs
                Layout.bottomMargin: page.rowMargin
                spacing: Theme.spacingSm
                Hairline {}
                RowLayout {
                    Layout.fillWidth: true
                    PlainLabel {
                        Layout.fillWidth: true
                        text: qsTr("最近连接")
                        font.weight: Font.Medium; font.pixelSize: Theme.compact
                    }
                    ViewButton {
                        id: clearRecent
                        objectName: "assistClearRecentButton"
                        enabled: !page.busy
                        role: "quiet"
                        implicitHeight: Theme.compactControlHeight
                        horizontalPadding: Theme.spacingSm
                        text: qsTr("清除记录")
                        contentItem: RowLayout {
                            spacing: Theme.spacingXs
                            Icons.UtilityIcon {
                                implicitWidth: 15; implicitHeight: 15
                                glyph: "trash"; ink: clearRecent.foreground
                            }
                            PlainLabel { text: clearRecent.text; font: clearRecent.font; color: clearRecent.foreground }
                        }
                        onClicked: page.clearRecentRequested()
                    }
                }
                Flow {
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    spacing: Theme.spacingSm
                    Repeater {
                        model: page.assistState.recentIds
                        delegate: Rectangle {
                            id: chip
                            required property string modelData
                            readonly property string formatted: page.formattedId(modelData)
                            implicitWidth: chipButtons.implicitWidth + 2
                            implicitHeight: Theme.compactControlHeight + 2
                            color: Theme.controlSurface
                            border.width: 1; border.color: Theme.line
                            radius: Theme.smallRadius
                            Row {
                                id: chipButtons
                                anchors.centerIn: parent
                                ViewButton {
                                    objectName: "assistRecent_" + chip.modelData
                                    role: "quiet"
                                    implicitHeight: Theme.compactControlHeight
                                    horizontalPadding: Theme.spacingSm
                                    text: chip.formatted
                                    font.family: Theme.monoFontFamily
                                    onClicked: {
                                        page.autofilled = false
                                        partnerId.text = chip.formatted
                                        partnerCode.clear()
                                        partnerCode.forceActiveFocus()
                                    }
                                }
                                IconButton {
                                    objectName: "assistRemove_" + chip.modelData
                                    enabled: !page.busy
                                    glyph: "close"
                                    text: qsTr("移除 %1").arg(chip.formatted)
                                    onClicked: page.removeRecentRequested(chip.modelData)
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}
