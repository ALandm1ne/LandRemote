pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

Views.KleinDialog {
    id: dialog
    objectName: "pairDeviceDialog"
    required property var bridge
    readonly property var info: bridge.pairState
    readonly property string phase: info.phase || "idle"
    readonly property bool idle: phase === "idle"
    readonly property bool waiting: phase === "waiting"
    readonly property bool paired: phase === "paired"
    readonly property bool terminal: phase === "cancelled" || phase === "failed"
    property bool host: false
    property bool both: false
    property bool direct: true
    property bool submitted: false
    readonly property var endpoints: info.directEndpoints || []
    property int addressIndex: 0
    readonly property string normalizedCode: code.text.toUpperCase().replace(/[ -]/g, "")
    readonly property bool codeValid: /^[A-HJ-NP-Z2-9]{16}$/.test(normalizedCode)
    readonly property bool addressValid: !address.text.trim()
        || /^(?:\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+):[1-9]\d{0,4}$/.test(address.text.trim())
            && Number(address.text.split(":").pop()) <= 65535
    readonly property bool portValid: !port.text || /^[1-9]\d{0,4}$/.test(port.text) && Number(port.text) <= 65535
    readonly property bool ready: (direct ? !!info.canPairDirect : !!info.canPairServer)
        && (host ? !direct || portValid : codeValid && (!direct || addressValid))
    property bool checkCode: false
    property bool retrying: false
    // Changing role or transport is input too. Closing is always explicit.
    allowOutsideDismiss: false
    title: paired ? qsTr("核对安全码") : waiting ? qsTr("一次性配对码")
        : phase === "failed" ? qsTr("配对失败") : qsTr("配对新设备")
    // Normal pairing exposes a short ID. Only the device list provides a revocable full ID.
    readonly property var matchedPeers: paired && info.peerId
        ? bridge.devices.filter(row => row.deviceId.length === 64 && row.deviceId.startsWith(info.peerId)) : []
    readonly property bool canUnpair: bridge.controllerAvailable && matchedPeers.length === 1
    signal unpairRequested(string peerId, string peerName)
    signal openSettingsRequested(int pageIndex)
    width: Math.min(480, parent.width - 32)
    onAboutToShow: {
        checkCode = false
        retrying = false
        host = false
        both = false
        direct = !info.canPairServer
        addressIndex = 0
        submitted = false
        if (terminal && !bridge.busy) bridge.resetPair()
    }
    onClosed: {
        if (info.active || (submitted && idle)) bridge.cancelPair()
        else if (!idle && !bridge.busy) bridge.resetPair()
        code.clear()
        address.clear()
        port.clear()
        label.clear()
    }
    onPhaseChanged: {
        if (phase !== "idle") submitted = false
        if (phase === "waiting") {
            addressIndex = 0
            addressDisclosure.expanded = false
        }
        if (visible) scroll.contentItem.contentY = 0
    }

    function submit() {
        if (bridge.busy || !idle) return
        if (!ready) {
            checkCode = true
            if (!host && !codeValid) code.forceActiveFocus()
            else if (!host && direct && !addressValid) address.forceActiveFocus()
            else if (host && direct && !portValid) port.forceActiveFocus()
            return
        }
        const params = {role: both ? "both" : host ? "host" : "controller", transport: direct ? "direct" : "signal_server"}
        if (!host) {
            params.code = normalizedCode
            if (direct && address.text.trim()) params.directAddr = address.text.trim()
        } else if (direct && port.text) params.listenPort = Number(port.text)
        if (label.text.trim()) params.label = label.text.trim()
        submitted = true
        bridge.startPair(params)
        checkCode = false
        code.clear()
    }

    component Hint: Views.PlainLabel {
        Layout.fillWidth: true
        font.pixelSize: Views.Theme.compact
        color: Views.Theme.secondary
        wrapMode: Text.Wrap
    }
    component CopyField: Views.KleinField {
        readOnly: true
        selectByMouse: true
        Layout.fillWidth: true
        font.family: Views.Theme.monoFontFamily
        function copyAll() {
            selectAll()
            copy()
            deselect()
        }
    }

    contentItem: ScrollView {
        id: scroll
        clip: true
        contentWidth: availableWidth
        contentHeight: form.implicitHeight
        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
        ColumnLayout {
            id: form
            width: scroll.availableWidth
            spacing: Views.Theme.spaceMD
            ColumnLayout {
                visible: dialog.idle
                onVisibleChanged: {
                    if (!visible || !dialog.retrying) return
                    dialog.retrying = false
                    const field = dialog.host ? (dialog.direct ? port : label) : code
                    field.forceActiveFocus(Qt.OtherFocusReason)
                }
                Layout.fillWidth: true
                spacing: Views.Theme.spaceSM
                Views.KleinSegmented {
                    Layout.fillWidth: true
                    currentValue: dialog.both ? "both" : dialog.host ? "host" : "controller"
                    model: [
                        {objectName: "pairRoleController", label: qsTr("连接设备"), value: "controller"},
                        {objectName: "pairRoleHost", label: qsTr("允许被控"), value: "host"},
                        {objectName: "pairRoleBoth", label: qsTr("双向互控（互为主被控）"), shortLabel: qsTr("双向互控"), value: "both"}
                    ]
                    onChosen: role => {
                        dialog.both = role === "both"
                        dialog.host = role === "host"
                    }
                }
                Views.KleinSegmented {
                    visible: dialog.both
                    Layout.fillWidth: true
                    currentValue: dialog.host
                    model: [
                        {objectName: "pairBothJoin", label: qsTr("输入配对码"), value: false},
                        {objectName: "pairBothGenerate", label: qsTr("生成配对码"), value: true}
                    ]
                    onChosen: host => dialog.host = host
                }
                Hint {
                    text: dialog.both ? qsTr("双向互控（互为主被控）。两端均选择双向互控，一端生成配对码，另一端输入。")
                        : dialog.host ? qsTr("生成一次性配对码，允许另一台设备连接本机。")
                                      : qsTr("输入对方设备生成的一次性配对码。")
                }
                Views.KleinSegmented {
                    Layout.fillWidth: true
                    Layout.topMargin: Views.Theme.spaceXS
                    currentValue: dialog.direct
                    model: [
                        {objectName: "pairTransportServer", label: qsTr("信令服务器"), value: false, enabled: !!dialog.info.canPairServer},
                        {objectName: "pairTransportDirect", label: qsTr("局域网直连"), value: true, enabled: !!dialog.info.canPairDirect}
                    ]
                    onChosen: direct => dialog.direct = direct
                }
                Hint { visible: !!text; text: dialog.info.notice || "" }
                RowLayout {
                    Layout.fillWidth: true
                    visible: !dialog.info.canPairServer && !dialog.bridge.managedMode
                    Views.ViewButton {
                        objectName: "pairConfigureSignalButton"
                        text: qsTr("前往配置信令")
                        implicitHeight: 28
                        onClicked: dialog.openSettingsRequested(2)
                    }
                    Item { Layout.fillWidth: true }
                }
                Hint {
                    text: !dialog.direct ? qsTr("两台设备需使用同一信令服务器。")
                        : dialog.host ? qsTr("临时监听本机端口。使用端口转发时，请填写映射的本机端口。")
                                      : qsTr("同一局域网可自动发现，跨网段请填写目标地址。")
                }
                GridLayout {
                    Layout.fillWidth: true
                    Layout.topMargin: Views.Theme.spaceXS
                    columns: 2; rowSpacing: 8; columnSpacing: 14
                    Views.PlainLabel { visible: code.visible; text: qsTr("配对码") }
                    Views.KleinField {
                        id: code
                        objectName: "pairCodeField"
                        font.family: Views.Theme.monoFontFamily
                        Layout.fillWidth: true
                        visible: !dialog.host
                        maximumLength: 64
                        Accessible.name: qsTr("配对码")
                        placeholderText: "XXXX-XXXX-XXXX-XXXX"
                        Accessible.description: codeError.text
                        onAccepted: {
                            if (!text.trim() && address.visible) {
                                dialog.checkCode = true
                                address.forceActiveFocus()
                            } else dialog.submit()
                        }
                    }
                    Hint {
                        id: codeError
                        objectName: "pairCodeError"
                        Layout.columnSpan: 2
                        visible: !!text
                        color: Views.Theme.danger
                        text: !dialog.host && !dialog.codeValid && (dialog.checkCode || !!code.text && !code.activeFocus)
                            ? qsTr("请输入 16 位配对码，不含 I、O、0 和 1。") : ""
                    }
                    Views.PlainLabel { visible: address.visible; text: qsTr("目标地址（可选）") }
                    Views.KleinField {
                        id: address
                        objectName: "pairDirectAddrField"
                        font.family: Views.Theme.monoFontFamily
                        Layout.fillWidth: true
                        visible: !dialog.host && dialog.direct
                        maximumLength: 260
                        Accessible.name: qsTr("目标地址（可选）")
                        placeholderText: qsTr("主机:端口")
                        Accessible.description: addressError.text
                        onAccepted: dialog.submit()
                    }
                    Hint {
                        id: addressError
                        objectName: "pairAddressError"
                        Layout.columnSpan: 2
                        visible: !!text
                        color: Views.Theme.danger
                        text: !dialog.host && dialog.direct && !dialog.addressValid
                            ? qsTr("请输入主机名或 IP 地址及端口（1–65535），例如 studio.local:19443。") : ""
                    }
                    Views.PlainLabel { visible: port.visible; text: qsTr("监听端口") }
                    Views.KleinField {
                        id: port
                        objectName: "pairListenPortField"
                        font.family: Views.Theme.monoFontFamily
                        Layout.fillWidth: true
                        visible: dialog.host && dialog.direct
                        maximumLength: 5
                        Accessible.description: portError.text
                        Accessible.name: qsTr("监听端口")
                        placeholderText: qsTr("留空自动分配")
                        onAccepted: dialog.submit()
                    }
                    Hint {
                        id: portError
                        objectName: "pairPortError"
                        Layout.columnSpan: 2
                        visible: !!text
                        color: Views.Theme.danger
                        text: dialog.host && dialog.direct && !dialog.portValid ? qsTr("请输入 1–65535 的端口号，或留空自动分配。") : ""
                    }
                    Views.PlainLabel { text: qsTr("本机备注名") }
                    Views.KleinField {
                        id: label
                        objectName: "pairLabelField"
                        Layout.fillWidth: true
                        maximumLength: 64
                        Accessible.name: qsTr("本机备注名")
                        placeholderText: qsTr("选填，例如：主力台式机")
                        Accessible.description: remarkHint.text
                        onAccepted: dialog.submit()
                    }
                    Item {}
                    Hint {
                        id: remarkHint
                        text: qsTr("显示在对方设备上")
                        font.pixelSize: Views.Theme.caption
                    }
                }
            }
            RowLayout {
                visible: !!dialog.info.active
                Views.StatusBadge {
                    tone: "neutral"
                    text: dialog.waiting ? qsTr("等待对方输入配对码") : qsTr("正在建立配对连接…")
                }
                Item { Layout.fillWidth: true }
                Views.PlainLabel {
                    visible: dialog.waiting
                    text: qsTr("剩余 %1 秒").arg(dialog.info.expiresInSec || 0)
                    font.family: Views.Theme.monoFontFamily
                    font.pixelSize: Views.Theme.title
                    font.weight: Font.DemiBold
                }
            }
            RowLayout {
                visible: dialog.waiting
                CopyField {
                    id: generated
                    objectName: "pairGeneratedCode"
                    text: dialog.info.code || ""
                    Accessible.name: qsTr("一次性配对码")
                    font.bold: true; font.pixelSize: Views.Theme.heading
                    implicitHeight: 44
                    horizontalAlignment: TextInput.AlignHCenter
                }
                Views.ViewButton {
                    objectName: "pairCopyCodeButton"
                    text: qsTr("复制配对码")
                    onClicked: generated.copyAll()
                }
            }
            ColumnLayout {
                visible: dialog.waiting && dialog.info.transport === "direct"
                Layout.fillWidth: true
                Hint { text: qsTr("同一局域网内输入配对码即可自动发现。") + (!dialog.endpoints.length ? dialog.info.notice || "" : "") }
                Views.KleinDisclosure {
                    id: addressDisclosure
                    objectName: "pairAddressDisclosure"
                    visible: dialog.endpoints.length > 0
                    text: qsTr("直连地址")
                    detail: qsTr("跨网段时一并发送")
                }
                RowLayout {
                    visible: addressDisclosure.visible && addressDisclosure.expanded
                    CopyField {
                        id: endpoint
                        objectName: "pairEndpointField"
                        Accessible.name: qsTr("直连地址")
                        text: dialog.endpoints[dialog.addressIndex] || ""
                    }
                    Views.ViewButton {
                        visible: dialog.endpoints.length > 1
                        text: qsTr("换一个")
                        onClicked: dialog.addressIndex = (dialog.addressIndex + 1) % dialog.endpoints.length
                    }
                    Views.ViewButton { text: qsTr("复制地址"); onClicked: endpoint.copyAll() }
                }
            }
            ColumnLayout {
                visible: dialog.paired
                Layout.fillWidth: true
                spacing: 10
                Views.StatusBadge { text: qsTr("已配对"); tone: "online" }
                Views.PlainLabel {
                    Layout.fillWidth: true
                    wrapMode: Text.WrapAnywhere
                    elide: Text.ElideNone
                    text: dialog.info.peerName && dialog.info.peerName !== dialog.info.peerId
                        ? dialog.info.peerName + "  ·  " + dialog.info.peerId : dialog.info.peerId || ""
                }
                RowLayout {
                    Views.PlainLabel { text: qsTr("安全码 (SAS)") }
                    CopyField {
                        objectName: "pairSasText"
                        font.family: Views.Theme.monoFontFamily
                        Accessible.name: qsTr("SAS 安全核对码")
                        text: dialog.info.sas || ""
                        horizontalAlignment: TextInput.AlignHCenter
                        implicitHeight: 48
                        font.bold: true; font.pixelSize: 24; font.letterSpacing: 4
                    }
                }
                Hint {
                    text: dialog.canUnpair ? qsTr("请核对两端的 6 位数字。若不一致，请立即解除配对，切勿连接。")
                        : qsTr("若两端的 6 位数字不一致，切勿连接。未找到唯一匹配的设备，请在“常规与权限”中管理配对。")
                }
            }
            Hint {
                objectName: "pairResultMessage"
                color: dialog.phase === "failed" ? Views.Theme.danger : Views.Theme.secondary
                visible: dialog.terminal
                text: dialog.phase === "cancelled" ? qsTr("配对已取消，配对码已失效。") : dialog.info.error || qsTr("未能建立配对连接，请检查输入后重试。")
            }
        }
    }
    footer: Views.KleinDialogActions {
        Views.ViewButton {
            visible: dialog.idle || dialog.terminal
            text: qsTr("关闭")
            onClicked: dialog.close()
        }
        Views.ViewButton {
            objectName: "pairStartButton"
            visible: dialog.idle
            enabled: dialog.ready && !dialog.bridge.busy
            role: "primary"
            text: dialog.host ? qsTr("生成配对码") : qsTr("开始配对")
            onClicked: dialog.submit()
        }
        Views.ViewButton {
            objectName: "pairCancelButton"
            visible: !!dialog.info.active
            text: qsTr("取消配对")
            onClicked: dialog.bridge.cancelPair()
        }
        Views.ViewButton {
            objectName: "pairRetryButton"
            visible: dialog.terminal
            enabled: !dialog.bridge.busy
            text: qsTr("重试")
            role: "primary"
            onClicked: {
                dialog.retrying = true
                dialog.bridge.resetPair()
            }
        }
        Views.ViewButton {
            objectName: "pairMismatchButton"
            visible: dialog.paired
            enabled: !dialog.bridge.busy && !!dialog.info.peerId
            text: dialog.canUnpair ? qsTr("不一致，解除配对") : qsTr("不一致，管理配对")
            role: "destructive"
            onClicked: {
                if (dialog.canUnpair)
                    dialog.unpairRequested(dialog.matchedPeers[0].deviceId, dialog.info.peerName || "")
                else dialog.openSettingsRequested(0)
            }
        }
        Views.ViewButton {
            objectName: "pairDoneButton"
            visible: dialog.paired
            enabled: !dialog.bridge.busy
            text: qsTr("一致，完成")
            role: "primary"
            onClicked: dialog.close()
        }
    }
}
