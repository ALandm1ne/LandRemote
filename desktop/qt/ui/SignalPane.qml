pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

Item {
    id: pane
    objectName: "signalPane"
    required property var bridge
    readonly property var firewall: bridge.firewallStatus
    property string firewallMessage: ""
    required property bool saving
    property alias contentItem: scroll.contentItem
    property alias contentWidth: scroll.contentWidth
    property alias contentHeight: scroll.contentHeight
    property alias availableWidth: scroll.availableWidth
    property alias availableHeight: scroll.availableHeight
    property alias effectiveScrollBarWidth: scroll.effectiveScrollBarWidth
    property var base: ({})
    property var profiles: []
    property var policies: ({})
    property string defaultId: ""
    property int selected: 0
    property var edits: ({})
    property alias iceExpanded: iceHeader.expanded
    property bool revealIcePending: false
    property var iceEdits: ({})
    readonly property var iceEdit: iceEdits[current.id] || ({})
    readonly property var stun: iceEntry(current, false)
    readonly property var turn: iceEntry(current, true)
    readonly property bool savedTurn: turn.hasCredential === true
        && (current.turnUser ?? turn.username) === turn.username
        && JSON.stringify(parseList(current.turnText ?? turn.urls.join(", "))) === JSON.stringify(turn.urls)
    property bool imported: false
    property string errorText: ""
    property bool probeRequested: false
    property bool exportRequested: false
    property bool showReport: false
    readonly property var current: profiles[selected] || ({})
    readonly property var endpoint: (current.endpoints || [])[0] || ({})
    readonly property var edit: edits[current.id] || ({})
    readonly property var original: (base.profiles || []).find(p => p.id === current.id) || ({})
    readonly property bool sameServer: original.hasToken === true && original.url === current.url
        && original.tls_policy === current.tls_policy && (original.cert_pin_sha256 || "") === (current.cert_pin_sha256 || "")
    readonly property bool server: current.mode === "signal_server"
    readonly property bool editable: base.editable === true && bridge.signalConfig.editable === true && !saving && bridge.preferencesAvailable
    readonly property bool dirty: imported || Object.keys(iceEdits).length > 0 || Object.keys(edits).length > 0
        || defaultId !== (base.defaultProfileId || "")
        || JSON.stringify(profiles) !== JSON.stringify(base.profiles || [])
    readonly property var invalidProfile: {
        for (let index = 0; index < profiles.length; ++index) {
            const issue = profileIssue(profiles[index])
            if (issue) return {index, issue}
        }
        return null
    }
    readonly property bool valid: editable && !invalidProfile
    readonly property string validationError: {
        if (!invalidProfile) return qsTr("当前无法编辑连接配置。")
        if (profiles.length === 1) return invalidProfile.issue.message
        const name = (profiles[invalidProfile.index]?.name || "").trim()
        const label = name && name.length <= 20 ? qsTr("「%1」").arg(name)
                                               : qsTr("第 %1 项 · ").arg(invalidProfile.index + 1)
        return label + invalidProfile.issue.message
    }
    readonly property var result: bridge.signalProbe || ({})
    readonly property bool probing: probeRequested || result.running === true
    readonly property bool confirming: bundleDialog.visible || selector.popup.visible
    readonly property var stages: server ? ["dns","tcp","tls","ws","auth"]
        : endpoint.transport === "tcp-tls" ? ["dns","tcp","tls"] : ["dns","tcp"]
    readonly property int stage: showReport && result.profileId === current.id ? stages.indexOf(result.stage) : -1
    onSelectedChanged: showReport = false
    readonly property var errors: ({
        dns_failed: qsTr("无法解析主机名"), tcp_failed: qsTr("无法连接目标端口"),
        egress_denied: qsTr("当前网卡或网段策略不允许此连接"), egress_unverified: qsTr("无法验证出站网卡路由"),
        tls_failed: qsTr("TLS 连接失败"), ca_verification_failed: qsTr("证书未通过系统验证"),
        pin_mismatch: qsTr("证书指纹不匹配"), ws_upgrade_failed: qsTr("服务器未接受 WebSocket 握手"),
        auth_rejected: qsTr("服务器拒绝鉴权"), auth_failed: qsTr("鉴权交换失败"),
        missing_token: qsTr("缺少可用令牌，无法完成鉴权"), timeout: qsTr("检测超时"), canceled: qsTr("已取消检测")
    })
    onContentHeightChanged: {
        if (revealIcePending) Qt.callLater(pane.revealIce)
        else if (showReport && visible) Qt.callLater(pane.revealReport)
    }
    function revealIce() {
        // A click can precede the first layout pass, especially after a resize.
        if (!revealIcePending || !iceExpanded || iceHeader.y <= 0) return
        contentItem.contentY = Math.max(0, Math.min(contentHeight - availableHeight, iceHeader.y - 6))
        revealIcePending = false
    }
    function revealReport() {
        if (showReport && visible) contentItem.contentY = Math.max(0, contentHeight - availableHeight)
    }

    function validProfile(p) { return !profileIssue(p) }
    function profileIssue(p) {
        if (!(p.name || "").trim()) return {field: nameField, message: qsTr("请输入配置名称。")}
        for (const [text, scheme, field, protocol] of [[p.stunText, /^stuns?:/, stunUrls, "STUN"],
                                                       [p.turnText, /^turns?:/, turnUrls, "TURN"]]) {
            if (text === undefined) continue
            const urls = parseList(text)
            if (urls.length > 4 || urls.some(url => !scheme.test(url)))
                return {field, advanced: true, message: qsTr("请核对 %1 地址，最多填写 4 项。").arg(protocol)}
        }
        if (iceEdits[p.id]?.credential && !(p.turnUser ?? iceEntry(p, true).username ?? "").trim())
            return {field: turnUser, advanced: true, message: qsTr("请输入 TURN 用户名。")}
        if (p.mode !== "signal_server") {
            const ep = (p.endpoints || [])[0]
            if (!ep?.host?.trim()) return {field: host, message: qsTr("请输入主端点的主机名或 IP 地址。")}
            if (!(ep.port > 0 && ep.port <= 65535)) return {field: port, message: qsTr("主端点端口应为 1 至 65535。")}
            if (p.listen_port && !(p.listen_port >= 1 && p.listen_port <= 65535))
                return {field: listenPort, message: qsTr("监听端口应为 1 至 65535。")}
        } else {
            if (!/^wss:\/\/[^\/\s?#@]+(\/[^\s?#]*)?$/.test(p.url || ""))
                return {field: serverUrl, message: qsTr("请输入有效的 WSS 服务器地址。")}
            if (p.tls_policy !== "system_ca" && !/^(sha256:)?([a-f0-9]{64}|([a-f0-9]{2}:){31}[a-f0-9]{2})$/i.test(p.cert_pin_sha256 || ""))
                return {field: pin, message: qsTr("请输入有效的 SHA-256 证书指纹。")}
        }
        return null
    }
    function focusError() {
        if (!invalidProfile) { contentItem.contentY = 0; return }
        selected = invalidProfile.index
        const issue = invalidProfile.issue
        if (issue.advanced) {
            iceExpanded = true
            revealIcePending = true
            Qt.callLater(pane.revealIce)
        } else {
            contentItem.contentY = 0
        }
        issue.field.forceActiveFocus()
    }
    function reset() {
        revealIcePending = false
        clearSecret()
        dismiss()
        base = bridge.signalConfig || {}
        load(base)
        imported = false
        exportRequested = false
        showReport = probing
        contentItem.contentY = 0
        errorText = ""
    }
    function load(config) {
        showReport = false
        profiles = config.profiles || []
        policies = config.peerPolicies || {}
        defaultId = config.defaultProfileId || ""
        selected = Math.max(0, profiles.findIndex(p => p.id === defaultId))
    }
    function dismiss() { selector.popup.close(); bundleDialog.close() }
    function clearSecret() {
        edits = ({})
        iceEdits = ({})
        secret.clear()
        password.clear()
    }
    function iceEntry(p, relay) {
        return (p.ice_servers || []).find(s => /^turns?:/.test(s.urls[0]) === relay) || ({urls:[]})
    }
    function iceEditValue(value) {
        const copy = Object.assign({}, iceEdits)
        if (!value.credential && !value.clear) delete copy[current.id]
        else copy[current.id] = value
        iceEdits = copy
    }
    function editTurn(values) {
        iceEditValue({})
        change(values)
    }
    // Preserve additional imported entries and their original order.
    function iceRows(p) {
        const rows = (p.ice_servers || []).map(s => {
            const item = {urls:s.urls}
            if (s.username) item.username = s.username
            if (s.credential_required) item.credential_required = true
            return item
        })
        for (const relay of [false, true]) {
            const text = relay ? p.turnText : p.stunText
            if (text === undefined && (!relay || p.turnUser === undefined)) continue
            const idx = rows.findIndex(s => /^turns?:/.test(s.urls[0]) === relay)
            const urls = text === undefined ? iceEntry(p, relay).urls : parseList(text)
            if (!urls.length) {
                if (idx >= 0) rows.splice(idx, 1)
                continue
            }
            const item = {urls:urls}
            if (relay) item.username = (p.turnUser ?? iceEntry(p, true).username ?? "").trim()
            if (idx >= 0) rows[idx] = item
            else rows.push(item)
        }
        return rows
    }
    function tokenEdit(value) {
        showReport = false
        const copy = Object.assign({}, edits)
        if (!value.token && !value.clear) delete copy[current.id]
        else copy[current.id] = value
        edits = copy
    }
    function change(values) {
        showReport = false
        const destination = ["url", "tls_policy", "cert_pin_sha256"]
        if (edit.token && destination.some(key => key in values && current[key] !== values[key])) tokenEdit({})
        const copy = profiles.slice()
        copy[selected] = Object.assign({}, current, values)
        profiles = copy
        errorText = ""
    }
    function setEndpoint(values) {
        const list = (current.endpoints || []).slice()
        list[0] = Object.assign({}, endpoint, values)
        change({endpoints:list})
    }
    function changeMode(mode) {
        if (mode === current.mode) return
        if (server) tokenEdit({})
        const values = {mode:mode, tls_policy:current.tls_policy || "system_ca"}
        if (mode !== "signal_server" && !current.endpoints?.length)
            values.endpoints = [{host:"", port:51270, transport:"tcp"}]
        change(values)
    }
    function addProfile() {
        let suffix = Date.now()
        while (profiles.some(p => p.id === "profile-" + suffix)) ++suffix
        const id = "profile-" + suffix
        profiles = profiles.concat([{id:id, name:qsTr("新配置"), mode:"signal_server", url:"", tls_policy:"system_ca"}])
        selected = profiles.length - 1
        if (!defaultId) defaultId = id
        nameField.forceActiveFocus()
        nameField.selectAll()
    }
    function removeProfile() {
        if (Object.values(policies).some(p => p.bound_profile_id === current.id && !p.allow_fallback)) {
            errorText = qsTr("设备已绑定此配置，请先解除绑定。")
            return
        }
        if (profiles.length === 1 && Object.keys(policies).length) {
            errorText = qsTr("存在设备连接规则，请至少保留一项配置。")
            return
        }
        tokenEdit({})
        iceEditValue({})
        const removed = current.id
        profiles = profiles.filter(p => p.id !== removed)
        selected = Math.max(0, Math.min(selected, profiles.length - 1))
        if (defaultId === removed) defaultId = current.id || ""
    }
    function publicProfile(p) {
        const row = { id:p.id, name:p.name.trim(), mode:p.mode }
        if (p.mode === "signal_server") {
            row.url = p.url.trim()
            row.tls_policy = p.tls_policy
            if (p.tls_policy === "pinned_cert") row.cert_pin_sha256 = p.cert_pin_sha256 || ""
            row.token_required = !!p.token_required
        } else {
            row.endpoints = p.endpoints
            if (p.listen_port) row.listen_port = p.listen_port
        }
        if (p.allowed_interfaces || p.allowed_cidrs || p.allow_proxy_tun) {
            row.allowed_interfaces = p.allowed_interfaces || []
            row.allowed_cidrs = p.allowed_cidrs || []
            row.allow_proxy_tun = !!p.allow_proxy_tun
        }
        const servers = iceRows(p)
        if (servers.length) row.ice_servers = servers
        return row
    }
    function savePayload() {
        const bundle = {version:1, profiles:profiles.map(p => publicProfile(p)), default_profile_id:defaultId,
                        peer_policies:policies}
        const credentials = {}
        for (const p of bundle.profiles) {
            const change = iceEdits[p.id]
            if (!change) continue
            const index = (p.ice_servers || []).findIndex(s => /^turns?:/.test(s.urls[0]))
            if (index >= 0) {
                credentials[p.id] = {}
                credentials[p.id][String(index)] = change
            }
        }
        return {revision:base.revision, bundle:bundle, tokens:edits, iceCredentials:credentials}
    }
    function beginProbe() {
        errorText = ""
        showReport = true
        probeRequested = true
        Qt.callLater(pane.revealReport)
        const payload = {draft:publicProfile(current)}
        if (server) Object.assign(payload, {token:edit.token || "", clearToken:!!edit.clear})
        bridge.probeSignal(payload)
    }
    function cancelProbe() {
        if (probing) bridge.cancelSignalProbe()
        probeRequested = false
    }
    function stageText(i) {
        if (i < stage) return qsTr("通过")
        if (i > stage) return (stage === 3 && result.ok && i === 4) ? qsTr("已跳过") : qsTr("未执行")
        if (result.running) return qsTr("检测中")
        if (result.cancelled) return qsTr("已取消")
        return result.ok ? qsTr("通过") : qsTr("失败")
    }
    function parseList(text) { return text.split(/[,，\r\n]/).map(x => x.trim()).filter(x => !!x) }
    Connections {
        target: pane.bridge
        function onChanged() {
            if (pane.result.running) pane.probeRequested = false
            const next = pane.bridge.signalConfig
            if (!pane.saving && !pane.dirty && (next.revision !== pane.base.revision
                    || next.scope !== pane.base.scope || next.editable !== pane.base.editable
                    || next.notice !== pane.base.notice)) pane.reset()
        }
        function onFirewallActionFinished(ok, message) {
            pane.firewallMessage = !ok && message !== pane.firewall.summary ? message : ""
        }
        function onSignalOperationFailed(error) {
            pane.probeRequested = false
            pane.exportRequested = false
            pane.errorText = error
        }
        function onSignalImportPreviewed(ok, preview, error) {
            if (!bundleDialog.visible || bundleDialog.exporting || !bundleDialog.waiting) return
            bundleDialog.waiting = false
            bundleDialog.preview = ok ? preview : null
            bundleDialog.error = error
        }
        function onSignalConfigExported(ok, jsonText, error) {
            if (!pane.exportRequested) return
            pane.exportRequested = false
            if (ok) bundleDialog.showText(true, jsonText)
            else pane.errorText = error
        }
    }

    component Row: RowLayout {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        Layout.preferredHeight: Views.Theme.rowHeight
        spacing: 6
    }
    component Caption: Views.PlainLabel {
        Layout.preferredWidth: 84
        font.pixelSize: Views.Theme.compact
    }
    component Hint: Views.PlainLabel {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        textRole: "caption"
        wrapMode: Text.Wrap
        color: Views.Theme.secondary
    }
    component Rule: Rectangle {
        Layout.fillWidth: true
        Layout.topMargin: Views.Theme.spaceXS
        Layout.bottomMargin: Views.Theme.spaceXS
        implicitHeight: 1
        color: Views.Theme.line
    }
    component Field: Views.KleinField {
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        selectByMouse: true
    }
    Rectangle {
        id: noticeBar
        readonly property bool isInfo: pane.bridge.signalConfig.editable === true
            && !pane.bridge.signalConfig.restartRequired
            && (pane.bridge.signalConfig.source === "builtin" || pane.bridge.signalConfig.scope === "service-managed")
        width: parent.width
        visible: !!notice.text
        implicitHeight: noticeRow.implicitHeight + 12
        radius: Views.Theme.radius
        color: isInfo ? Views.Theme.accentSoft : Views.Theme.warningBg
        RowLayout {
            id: noticeRow
            anchors.fill: parent
            anchors.margins: 6
            spacing: 8
            Hint {
                id: notice
                objectName: "signalNotice"
                Layout.leftMargin: 4
                text: pane.bridge.signalConfig.notice || pane.base.notice
                    || (pane.bridge.managedMode ? qsTr("信令由系统服务管理") : "")
                color: noticeBar.isInfo ? Views.Theme.accentText : Views.Theme.warningText
                elide: Text.ElideNone
            }
        }
    }
    ScrollView {
        id: scroll
        objectName: "signalScroll"
        anchors.fill: parent
        anchors.topMargin: noticeBar.visible ? noticeBar.height + 6 : 0
        clip: true
        contentWidth: availableWidth
        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
        ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
        ScrollBar.vertical.palette.mid: Views.Theme.muted
        ScrollBar.vertical.palette.dark: Views.Theme.secondary
        contentChildren: [pane.form]
    }
    readonly property Item form: ColumnLayout {
        width: Math.max(0, scroll.availableWidth - (scroll.effectiveScrollBarWidth > 0 ? scroll.effectiveScrollBarWidth + 8 : 0))
        spacing: 0
        Hint {
            visible: !!text
            text: pane.errorText
            color: Views.Theme.danger
            topPadding: 6
        }
        Hint {
            visible: !pane.current.id && pane.editable
            topPadding: 8
            text: qsTr("新建连接配置，或导入已有配置包。清空列表后将回退到内置默认信令或旧版配置。")
        }
        Views.PlainLabel {
            Layout.leftMargin: Views.Theme.spaceXS
            text: qsTr("连接配置")
            font.pixelSize: Views.Theme.compact
            font.weight: Font.DemiBold
            color: Views.Theme.secondary
        }
        Row {
            Layout.topMargin: 6
            Views.KleinComboBox {
                id: selector
                objectName: "signalSelector"
                Layout.fillWidth: true
                Layout.minimumWidth: 0
                Accessible.name: qsTr("连接配置")
                placeholderText: qsTr("暂无配置")
                enabled: pane.profiles.length > 0 && !pane.probing
                model: pane.profiles.map(p => ({
                    profileId: p.id,
                    label: (p.id === pane.defaultId ? qsTr("默认 · ") : "") + p.name,
                    error: !pane.validProfile(p)
                }))
                currentIndex: model.findIndex(entry => entry.profileId === pane.current.id)
                onActivated: index => pane.selected = index
            }
            Views.ViewButton {
                objectName: "signalDefault"
                text: qsTr("设为默认")
                enabled: pane.editable && !!pane.current.id && pane.current.id !== pane.defaultId
                onClicked: pane.defaultId = pane.current.id
            }
            Views.ViewButton {
                objectName: "signalNew"
                text: qsTr("新建")
                enabled: pane.editable && !pane.probing
                onClicked: pane.addProfile()
            }
            Views.ViewButton {
                objectName: "signalDelete"
                text: qsTr("删除")
                variant: "danger"
                enabled: pane.editable && !!pane.current.id && !pane.probing
                onClicked: pane.removeProfile()
            }
        }
        Views.KleinGroup {
            Layout.topMargin: 8
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            visible: !!pane.current.id
            enabled: pane.editable && !pane.probing
            Row {
                Caption { text: qsTr("配置名称") }
                Field {
                    id: nameField
                    objectName: "signalName"
                    text: pane.current.name || ""
                    onTextEdited: pane.change({name:text})
                }
            }
            Row {
                Caption { text: qsTr("连接方式") }
                Views.KleinSegmented {
                    Layout.fillWidth: true
                    currentValue: pane.current.mode
                    model: [
                        {objectName: "signalServer", label: qsTr("信令服务器"), value: "signal_server"},
                        {objectName: "signalDirect", label: qsTr("直连端点"), value: "direct_endpoint"},
                        {objectName: "signalMesh", label: qsTr("虚拟组网"), value: "virtual_mesh"}
                    ]
                    onChosen: mode => pane.changeMode(mode)
                }
            }
            Row {
                visible: pane.server
                Caption { text: qsTr("服务器地址") }
                Field {
                    id: serverUrl
                    objectName: "signalUrl"
                    font.family: Views.Theme.monoFontFamily
                    placeholderText: "wss://example.com/v1/ws"
                    text: pane.current.url || ""
                    onTextEdited: pane.change({url:text})
                }
            }
            Row {
                visible: pane.server
                Caption { text: qsTr("证书验证") }
                Views.KleinSegmented {
                    Layout.fillWidth: true
                    currentValue: pane.current.tls_policy
                    model: [
                        {objectName: "signalPinned", label: qsTr("指纹固定"), value: "pinned_cert"},
                        {objectName: "signalSystemCA", label: qsTr("系统受信 CA"), value: "system_ca"}
                    ]
                    onChosen: policy => pane.change(policy === "system_ca"
                        ? {tls_policy: policy, cert_pin_sha256: ""} : {tls_policy: policy})
                }
            }
            Row {
                visible: pane.server && pane.current.tls_policy === "pinned_cert"
                Caption { text: qsTr("证书指纹") }
                Field {
                    id: pin
                    objectName: "signalPin"
                    font.family: Views.Theme.monoFontFamily
                    placeholderText: "sha256:…"
                    text: pane.current.cert_pin_sha256 || ""
                    onTextEdited: pane.change({cert_pin_sha256:text})
                }
            }
            Row {
                visible: pane.server
                Caption { text: qsTr("访问令牌") }
                Field {
                    id: secret
                    objectName: "signalToken"
                    echoMode: TextInput.Password
                    passwordMaskDelay: 0
                    maximumLength: 4096
                    placeholderText: pane.edit.clear ? qsTr("应用后将清除令牌")
                        : pane.sameServer ? qsTr("已保存令牌（留空保持不变）") : qsTr("输入新令牌")
                    text: pane.edit.token || ""
                    onTextEdited: pane.tokenEdit({token:text})
                }
                Views.ViewButton {
                    objectName: "signalClear"
                    text: pane.edit.clear ? qsTr("撤销") : qsTr("清除")
                    enabled: pane.sameServer || !!secret.text || !!pane.edit.clear
                    onClicked: pane.tokenEdit({clear:!pane.edit.clear})
                }
            }
            Row {
                visible: pane.server
                Hint {
                    text: pane.original.hasToken && !pane.sameServer ? qsTr("地址或证书策略已更改，请重新输入令牌。")
                        : qsTr("WSS 设置在下次连接或重启后生效。")
                }
                Views.KleinSwitch {
                    objectName: "signalRequired"
                    text: qsTr("需要鉴权令牌")
                    trailingIndicator: true
                    checked: !!pane.current.token_required
                    onClicked: pane.change({token_required:!pane.current.token_required})
                }
            }
            Hint {
                visible: !pane.server
                topPadding: 4
                bottomPadding: 6
                text: qsTr("仅连接已配对设备（Ed25519 鉴权，媒体全程 DTLS-SRTP 加密）。局域网/虚拟组网默认推荐 tcp；tcp-tls 需主机配置 direct.crt 与 direct.key。")
            }
            Row {
                visible: !pane.server
                Caption { text: qsTr("主端点") }
                Field {
                    id: host
                    objectName: "endpointHost"
                    font.family: Views.Theme.monoFontFamily
                    placeholderText: qsTr("主机名或 IP")
                    text: pane.endpoint.host || ""
                    onTextEdited: pane.setEndpoint({host:text})
                }
                Views.PlainLabel { text: qsTr("端口") }
                Views.KleinField {
                    id: port
                    objectName: "endpointPort"
                    font.family: Views.Theme.monoFontFamily
                    Layout.preferredWidth: 76
                    text: pane.endpoint.port ? String(pane.endpoint.port) : ""
                    validator: IntValidator { bottom: 1; top: 65535 }
                    onTextEdited: pane.setEndpoint({port:Number(text)})
                }
            }
            Row {
                visible: !pane.server
                Caption { text: qsTr("本机监听") }
                Field {
                    id: listenPort
                    objectName: "signalListenPort"
                    font.family: Views.Theme.monoFontFamily
                    placeholderText: qsTr("可选，被控端默认使用主端点端口")
                    text: pane.current.listen_port ? String(pane.current.listen_port) : ""
                    validator: IntValidator { bottom: 1; top: 65535 }
                    onTextEdited: pane.change({listen_port: Number(text)})
                }
            }
            Row {
                visible: !pane.server
                Caption { text: qsTr("传输协议") }
                Views.KleinSegmented {
                    Layout.fillWidth: true
                    currentValue: pane.endpoint.transport
                    model: [
                        {objectName: "endpointTLS", label: "tcp-tls", value: "tcp-tls"},
                        {objectName: "endpointTCP", label: "tcp", value: "tcp"}
                    ]
                    onChosen: value => pane.setEndpoint({transport: value})
                }
            }
        }
        Views.KleinDisclosure {
            id: iceHeader
            objectName: "signalIceToggle"
            Layout.fillWidth: true
            Layout.topMargin: Views.Theme.spaceSM
            text: qsTr("高级网络")
            detail: pane.firewall.repairable ? qsTr("防火墙待修复")
                : pane.current.id ? qsTr("中继、网卡与防火墙") : qsTr("Windows 防火墙")
            onExpandedChanged: {
                pane.revealIcePending = expanded
                if (expanded) Qt.callLater(pane.revealIce)
            }
            onYChanged: if (pane.revealIcePending) Qt.callLater(pane.revealIce)
        }
        Views.KleinGroup {
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            visible: !!pane.current.id && pane.iceExpanded
            enabled: pane.editable && !pane.probing
            Row {
                Caption { text: qsTr("STUN 地址") }
                Field {
                    id: stunUrls
                    objectName: "signalStunUrls"
                    placeholderText: "stun:stun.example.com:3478"
                    text: pane.current.stunText ?? pane.stun.urls.join(", ")
                    onTextEdited: pane.change({stunText:text})
                }
            }
            Row {
                Caption { text: qsTr("TURN 地址") }
                Field {
                    id: turnUrls
                    objectName: "signalTurnUrls"
                    placeholderText: "turns:turn.example.com:443?transport=tcp"
                    text: pane.current.turnText ?? pane.turn.urls.join(", ")
                    onTextEdited: pane.editTurn({turnText:text})
                }
            }
            Row {
                Caption { text: qsTr("TURN 用户名") }
                Field {
                    id: turnUser
                    objectName: "signalTurnUser"
                    enabled: !!turnUrls.text.trim()
                    text: pane.current.turnUser ?? pane.turn.username ?? ""
                    onTextEdited: pane.editTurn({turnUser:text})
                }
            }
            Row {
                Caption { text: qsTr("TURN 密码") }
                Field {
                    id: password
                    objectName: "signalTurnPassword"
                    enabled: !!turnUrls.text.trim()
                    maximumLength: 4096
                    echoMode: TextInput.Password
                    passwordMaskDelay: 0
                    placeholderText: pane.iceEdit.clear ? qsTr("应用后将清除密码")
                        : pane.savedTurn ? qsTr("已保存密码（留空保持不变）") : qsTr("输入新密码")
                    text: pane.iceEdit.credential || ""
                    onTextEdited: pane.iceEditValue({credential:text})
                }
                Views.ViewButton {
                    objectName: "signalTurnClear"
                    text: pane.iceEdit.clear ? qsTr("撤销") : qsTr("清除")
                    enabled: pane.savedTurn || !!password.text || !!pane.iceEdit.clear
                    onClicked: pane.iceEditValue({clear:!pane.iceEdit.clear})
                }
            }
            Hint {
                text: pane.turn.hasCredential && !pane.savedTurn && !!turnUrls.text.trim()
                    ? qsTr("地址或用户名已更改，请重新输入 TURN 密码。")
                    : qsTr("每项最多 4 个地址，用逗号分隔。优先直连，TURN 需本机密码。")
            }
        }
        Views.KleinGroup {
            Layout.topMargin: Views.Theme.spaceSM
            visible: !!pane.current.id && pane.iceExpanded
            enabled: pane.editable && !pane.probing
            Row {
                Caption { text: qsTr("允许的网卡") }
                Field {
                    objectName: "signalInterfaces"
                    placeholderText: qsTr("用逗号分隔，如 wg*, Tailscale*")
                    text: pane.current.interfacesText ?? (pane.current.allowed_interfaces || []).join(", ")
                    onTextEdited: pane.change({interfacesText:text, allowed_interfaces:pane.parseList(text)})
                }
            }
            Row {
                Caption { text: qsTr("允许的网段") }
                Field {
                    objectName: "signalCIDRs"
                    placeholderText: qsTr("CIDR，用逗号分隔")
                    text: pane.current.cidrsText ?? (pane.current.allowed_cidrs || []).join(", ")
                    onTextEdited: pane.change({cidrsText:text, allowed_cidrs:pane.parseList(text)})
                }
            }
            Row {
                Hint { text: qsTr("代理可能接收远控流量，请仅允许可信网卡。") }
                Views.KleinSwitch {
                    objectName: "signalProxy"
                    text: qsTr("允许代理 TUN")
                    trailingIndicator: true
                    checked: !!pane.current.allow_proxy_tun
                    onClicked: pane.change({allow_proxy_tun:!pane.current.allow_proxy_tun})
                }
            }
        }
        Views.KleinGroup {
            Layout.topMargin: 6
            Layout.bottomMargin: 6
            visible: pane.iceExpanded
            title: qsTr("Windows 防火墙权限 · 更改立即生效")
            verticalPadding: 8
            rowSpacing: 4
            RowLayout {
                Layout.fillWidth: true
                Views.StatusBadge {
                    objectName: "firewallStatusBadge"
                    tone: pane.firewall.status === "ok" ? "online"
                        : pane.firewall.status === "blocked_custom" ? "danger" : "warning"
                    text: pane.bridge.firewallBusy ? qsTr("检测中")
                        : pane.firewall.status === "ok" ? qsTr("正常")
                        : pane.firewall.status === "blocked_custom" ? qsTr("策略受限")
                        : pane.firewall.repairable ? qsTr("待修复") : qsTr("未知")
                }
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "refreshFirewallButton"
                    text: qsTr("重新检测")
                    implicitHeight: Views.Theme.compactControlHeight
                    enabled: !pane.bridge.firewallBusy && !pane.bridge.busy && !pane.saving
                    onClicked: pane.bridge.getFirewallStatus()
                }
                Views.ViewButton {
                    objectName: "repairFirewallButton"
                    text: qsTr("一键修复网络权限")
                    visible: pane.firewall.repairable === true
                    implicitHeight: Views.Theme.compactControlHeight
                    enabled: !pane.bridge.firewallBusy && !pane.bridge.busy && !pane.saving
                    onClicked: pane.bridge.repairFirewall()
                }
            }
            Hint {
                objectName: "firewallSummaryHint"
                text: pane.firewall.summary || qsTr("暂时无法检测 Windows 防火墙权限")
            }
            Hint { visible: !!text; text: pane.firewallMessage; color: Views.Theme.warningText }
        }
        Rule { visible: pane.profiles.length > 0 }
        Row {
            visible: pane.profiles.length > 0
            Views.PlainLabel {
                Layout.fillWidth: true
                text: pane.server ? qsTr("连通性检测") : qsTr("连通性检测（不验证设备身份）")
                font.weight: Font.DemiBold
            }
            Views.ViewButton {
                objectName: "signalProbeButton"
                text: pane.probing ? qsTr("取消检测") : qsTr("开始检测")
                enabled: pane.probing || (!pane.saving && !pane.bridge.busy && pane.validProfile(pane.current))
                onClicked: pane.probing ? pane.cancelProbe() : pane.beginProbe()
            }
        }
        Repeater {
            model: pane.showReport && pane.profiles.length ? pane.stages : []
            delegate: RowLayout {
                id: step
                required property int index
                required property string modelData
                Layout.fillWidth: true
                Layout.preferredHeight: 26
                Views.PlainLabel {
                    Layout.fillWidth: true
                    text: [qsTr("DNS 解析"), qsTr("TCP 连接"), qsTr("TLS 证书"), qsTr("WSS 握手"), qsTr("身份鉴权")][step.index]
                    font.pixelSize: Views.Theme.compact
                }
                Views.PlainLabel {
                    objectName: "signalStage_" + step.modelData
                    Layout.preferredWidth: 74
                    text: pane.stageText(step.index)
                    color: text === qsTr("通过") ? Views.Theme.onlineText
                        : text === qsTr("失败") ? Views.Theme.danger : Views.Theme.secondary
                    font.pixelSize: Views.Theme.compact
                }
                Views.PlainLabel {
                    objectName: "signalLatency_" + step.modelData
                    Layout.preferredWidth: 80
                    horizontalAlignment: Text.AlignRight
                    font.family: Views.Theme.monoFontFamily
                    font.pixelSize: Views.Theme.compact
                    color: Views.Theme.secondary
                    text: step.index > pane.stage || (step.index === pane.stage && (pane.probing || pane.result.cancelled))
                        || (step.index === 4 && pane.result.code === "missing_token") ? "—"
                        : String(pane.result[["dns_ms","tcp_ms","tls_ms","upgrade_ms","auth_ms"][step.index]] || 0) + " ms"
                }
            }
        }
        Hint {
            visible: pane.stage >= 0 && !!text
            topPadding: 4
            text: pane.errors[pane.result.code] || ""
            color: pane.result.cancelled ? Views.Theme.secondary : Views.Theme.danger
        }
        Hint {
            objectName: "signalCampusHint"
            visible: pane.showReport && pane.current.id === "builtin-default"
                && pane.result.profileId === pane.current.id && !pane.probing && !pane.result.ok && !pane.result.cancelled
            text: qsTr("默认内测信令公开可用，配对请求受频率限制。同一局域网内选择「局域网直连」，只需配对码即可配对，之后会自动发现设备，无需配置端点。")
        }
        Row {
            visible: pane.stage >= 0 && !!pane.result.observed_pin
            Caption { text: qsTr("实测指纹") }
            Field {
                id: observed
                objectName: "signalObservedPin"
                font.family: Views.Theme.monoFontFamily
                onTextChanged: cursorPosition = 0
                readOnly: true
                text: pane.result.observed_pin || ""
            }
            Views.ViewButton {
                text: qsTr("复制")
                onClicked: { observed.selectAll(); observed.copy() }
            }
        }
        Rule {}
        Row {
            Hint { text: pane.dirty ? qsTr("仅导出已保存的配置。") : qsTr("导出不含令牌和密码。") }
            Views.ViewButton {
                objectName: "signalImport"
                enabled: pane.editable && !pane.bridge.busy && !pane.probing
                text: qsTr("导入配置")
                onClicked: bundleDialog.showText(false, "")
            }
            Views.ViewButton {
                objectName: "signalExport"
                enabled: !pane.bridge.busy && !pane.saving && !!pane.base.revision
                text: qsTr("导出脱敏配置")
                onClicked: { pane.exportRequested = true; pane.bridge.exportSignalConfig() }
            }
        }
    }

    Views.KleinDialog {
        id: bundleDialog
        objectName: "signalBundleDialog"
        property bool exporting: false
        property var preview: null
        property string error: ""
        property bool waiting: false
        width: Math.min(484, parent.width - 48)
        height: Math.min(406, parent.height - 48)
        title: exporting ? qsTr("导出脱敏配置") : qsTr("导入配置")
        function showText(output, value) {
            exporting = output
            error = ""
            preview = null
            area.text = value
            open()
            if (!output) area.forceActiveFocus()
        }
        onClosed: { area.clear(); preview = null; waiting = false }
        contentItem: ColumnLayout {
            spacing: 10
            Hint {
                text: bundleDialog.exporting ? qsTr("不含令牌和密码。地址、设备关联与网络规则仍然可见，请谨慎分享。")
                    : qsTr("粘贴 JSON 配置包。预览确认后替换当前草稿，点击「应用」或「确定」才会保存。")
            }
            ScrollView {
                Layout.fillWidth: true
                Layout.fillHeight: true
                Layout.minimumHeight: 0
                Layout.minimumWidth: 0
                clip: true
                TextArea {
                    id: area
                    objectName: "signalBundleText"
                    readOnly: bundleDialog.exporting || bundleDialog.waiting
                    selectByMouse: true
                    textFormat: TextEdit.PlainText
                    wrapMode: TextEdit.WrapAnywhere
                    font.family: Views.Theme.monoFontFamily
                    font.pixelSize: Views.Theme.compact
                    color: Views.Theme.ink
                    selectionColor: Views.Theme.primary
                    selectedTextColor: Views.Theme.primaryText
                    onTextChanged: { bundleDialog.preview = null; bundleDialog.error = "" }
                    background: Rectangle {
                        color: Views.Theme.inset
                        border.color: area.activeFocus ? Views.Theme.accent : Views.Theme.lineStrong
                        radius: Views.Theme.radius
                    }
                }
            }
            Hint {
                objectName: "signalPreviewSummary"
                visible: !!text
                color: bundleDialog.error ? Views.Theme.danger : Views.Theme.secondary
                text: {
                    const p = bundleDialog.preview
                    if (!p) return bundleDialog.error
                    const missing = p.missingTokenProfileIds
                    return qsTr("共 %1 项，默认配置为 %2。").arg(p.profiles.length).arg(p.defaultProfileId || qsTr("无"))
                        + (missing.length ? qsTr("有 %1 项需要本机令牌或 TURN 密码，请在保存前核对。").arg(missing.length) : "")
                }
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                objectName: "signalBundleClose"
                text: bundleDialog.exporting ? qsTr("关闭") : qsTr("取消")
                onClicked: bundleDialog.close()
            }
            Views.ViewButton {
                objectName: "signalBundleAction"
                text: bundleDialog.exporting ? qsTr("复制") : bundleDialog.preview ? qsTr("载入草稿") : qsTr("预览")
                variant: "primary"
                enabled: bundleDialog.exporting || (!bundleDialog.waiting && !pane.bridge.busy && !!area.text.trim() && pane.editable)
                onClicked: {
                    if (bundleDialog.exporting) {
                        area.selectAll()
                        area.copy()
                    } else if (!bundleDialog.preview) {
                        bundleDialog.waiting = true
                        pane.bridge.previewSignalImport(area.text)
                    } else {
                        pane.clearSecret()
                        pane.load(bundleDialog.preview)
                        pane.imported = true
                        bundleDialog.close()
                        pane.contentItem.contentY = 0
                    }
                }
            }
        }
    }
}
