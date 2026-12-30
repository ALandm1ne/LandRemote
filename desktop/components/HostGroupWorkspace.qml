pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts

ScrollView {
    id: page
    objectName: "hostGroupWorkspace"
    required property var bridge
    property int gutter: Theme.spaceXL
    readonly property var group: bridge.groupState
    readonly property var active: bridge.activeInbound
    readonly property bool controlling: bridge.canRevokeControl && active.controlPolicy !== "read-only"
    readonly property bool managed: bridge.managedMode || !!group.managedBlocked
    readonly property bool canEdit: !!group.isAdmin && !group.hasConflict && !managed
    readonly property bool hasModal: edit.visible || confirm.visible || backup.visible
    property string feedback: ""
    property bool failed: false
    clip: true
    contentWidth: availableWidth
    contentHeight: panel.implicitHeight + 2 * gutter
    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff

    function closeDialog() {
        // The one-time key must be explicitly acknowledged.
        if (confirm.visible) confirm.close()
        else if (!edit.pending) edit.close()
    }
    function source(peer) {
        return peer.source === "group" ? qsTr("我的设备组") : qsTr("单独配对")
    }
    function role(peer) {
        if (!peer.canHost && !peer.canController) return qsTr("暂停访问")
        if (!peer.canHost) return qsTr("仅主控")
        return peer.canController ? qsTr("双向") : qsTr("仅被控")
    }
    function report(ok, message) {
        failed = !ok
        feedback = message || (ok ? qsTr("已完成") : qsTr("操作失败，请重试。"))
        dismiss.restart()
    }
    Timer { id: dismiss; interval: 6000; onTriggered: page.feedback = "" }
    Connections {
        target: page.bridge
        function onPeerActionFinished(op, ok, message) {
            if (page.visible && op === "unpair-device") page.report(ok, message)
        }
        function onGroupActionFinished(op, ok, message) {
            if (edit.pending) {
                edit.pending = false
                if (ok) edit.close()
                else {
                    edit.error = message || qsTr("操作失败，请检查输入后重试。")
                    return
                }
            }
            page.report(ok, message)
        }
        function onGroupVaultCreated(secretKey, vaultJson) {
            edit.pending = false
            edit.close()
            backup.secret = secretKey
            backup.vault = vaultJson
            backup.open()
        }
    }

    component Hint: PlainLabel {
        Layout.fillWidth: true
        wrapMode: Text.Wrap
        font.pixelSize: Theme.compact
        color: Theme.secondary
    }
    component Divider: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1
        color: Theme.line
    }
    component Action: ViewButton {
        enabled: !page.bridge.busy
        implicitHeight: Theme.compactControlHeight
        horizontalPadding: Theme.spaceSM
    }
    component DeviceLabel: ColumnLayout {
        id: device
        required property var peer
        spacing: 0
        Layout.fillWidth: true
        Layout.minimumWidth: 0
        PlainLabel {
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            font.weight: Font.Medium
            text: device.peer.name || qsTr("未命名设备")
        }
        PlainLabel {
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            textRole: "mono"
            font.pixelSize: Theme.caption
            color: Theme.secondary
            text: (device.peer.deviceId || "").slice(0, 12)
        }
    }
    component CopyRow: RowLayout {
        id: copyRow
        required property string label
        required property string value
        Layout.fillWidth: true
        spacing: Theme.spaceSM
        PlainLabel { text: copyRow.label; font.pixelSize: Theme.compact }
        KleinField {
            id: field
            Layout.fillWidth: true
            Layout.minimumWidth: 0
            readOnly: true
            selectByMouse: true
            Accessible.name: copyRow.label
            font.family: Theme.monoFontFamily
            text: copyRow.value
            onTextChanged: cursorPosition = 0
        }
        ViewButton {
            text: qsTr("复制")
            Accessible.name: qsTr("复制%1").arg(copyRow.label)
            onClicked: {
                field.selectAll()
                field.copy()
                field.deselect()
                field.cursorPosition = 0
                if (backup.visible) backup.note = qsTr("已复制%1").arg(copyRow.label)
                else page.report(true, qsTr("已复制%1").arg(copyRow.label))
            }
        }
    }

    ColumnLayout {
        id: panel
        x: page.gutter; y: page.gutter
        width: Math.max(0, page.availableWidth - 2 * x)
        spacing: Theme.groupSpacing
        RowLayout {
            Layout.fillWidth: true
            PlainLabel {
                text: qsTr("本机与设备组")
                font.pixelSize: Theme.heading
                font.weight: Font.DemiBold
            }
            Hint {
                objectName: "hostGroupFeedback"
                Layout.minimumWidth: 0
                text: page.feedback
                color: page.failed ? Theme.danger : Theme.secondary
                horizontalAlignment: Text.AlignRight
            }
        }
        KleinGroup {
            title: qsTr("可控制本机的设备")
            verticalPadding: Theme.spaceMD
            rowSpacing: Theme.spaceSM
            ColumnLayout {
                Layout.fillWidth: true
                visible: !!page.active.deviceId && page.bridge.canDisconnect
                spacing: Theme.spaceSM
                RowLayout {
                    Layout.fillWidth: true
                    PlainLabel {
                        objectName: "activeController"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.weight: Font.DemiBold
                        font.pixelSize: Theme.title
                        color: Theme.warningText
                        text: (page.controlling ? qsTr("当前控制者：%1") : qsTr("当前观看者：%1"))
                            .arg(page.active.name || (page.active.deviceId || "").slice(0, 12))
                    }
                    StatusBadge { text: page.source(page.active); mode: "pill" }
                }
                Flow {
                    Layout.fillWidth: true
                    spacing: Theme.spaceSM
                    Action {
                        objectName: "reclaimControllerInput"
                        enabled: page.controlling && !page.bridge.busy
                        text: page.controlling ? qsTr("收回键鼠") : qsTr("仅观看")
                        onClicked: page.bridge.setControlPolicy("read-only")
                    }
                    Action {
                        objectName: "disconnectController"
                        text: qsTr("断开本次连接")
                        onClicked: page.bridge.disconnectSession()
                    }
                    Action {
                        objectName: "blockActiveController"
                        visible: !page.managed || page.bridge.controllers.some(peer => peer.deviceId === page.active.deviceId)
                        text: page.managed ? qsTr("解除配对并禁止访问") : qsTr("禁止访问本机")
                        role: "destructive"
                        onClicked: page.bridge.blockController(page.active.deviceId)
                    }
                }
                Divider { visible: page.bridge.controllers.length > 0 }
            }
            Hint {
                visible: !page.bridge.controllers.length && (!page.active.deviceId || page.managed)
                text: !page.bridge.controllerAvailable ? qsTr("暂时无法读取本机授权。")
                    : page.managed && !page.bridge.pairState.canPairServer ? qsTr("请在「常规与权限」申请操作员权限，以查看和撤销控制端。")
                    : page.managed ? qsTr("系统服务未返回控制端记录。") : qsTr("暂无获准控制本机的设备。")
            }
            Repeater {
                model: page.bridge.controllers
                delegate: ColumnLayout {
                    id: controller
                    required property int index
                    required property var modelData
                    readonly property bool paired: modelData.source === "pairwise"
                    readonly property bool both: modelData.role === "both"
                    Layout.fillWidth: true
                    spacing: Theme.spaceSM
                    Divider { visible: controller.index > 0 }
                    RowLayout {
                        Layout.fillWidth: true
                        spacing: Theme.spaceSM
                        DeviceLabel { peer: controller.modelData }
                        StatusBadge { mode: "pill"; text: page.source(controller.modelData) }
                        StatusBadge { mode: "pill"; text: page.role(controller.modelData) }
                        StatusBadge {
                            text: controller.modelData.denied ? qsTr("已禁止")
                                : !controller.modelData.active ? qsTr("允许控制")
                                : page.controlling ? qsTr("正在控制") : qsTr("正在观看")
                            tone: controller.modelData.denied ? "danger" : controller.modelData.active ? "warning" : "online"
                        }
                    }
                    Flow {
                        Layout.fillWidth: true
                        spacing: Theme.spaceSM
                        Action {
                            objectName: "toggleControllerBlock" + controller.index
                            text: controller.modelData.denied ? qsTr("恢复允许")
                                : page.managed ? qsTr("解除配对并禁止访问") : qsTr("禁止访问本机")
                            role: controller.modelData.denied ? "secondary" : "destructive"
                            onClicked: {
                                if (controller.modelData.denied) page.bridge.unblockController(controller.modelData.deviceId)
                                else page.bridge.blockController(controller.modelData.deviceId)
                            }
                        }
                        Action {
                            objectName: "revokeInboundOnly" + controller.index
                            visible: controller.both && controller.paired && !controller.modelData.denied
                            text: qsTr("仅撤销控制本机")
                            onClicked: page.bridge.unpairDeviceDirection(controller.modelData.deviceId, "inbound")
                        }
                        Action {
                            objectName: "removeController" + controller.index
                            visible: controller.paired || page.canEdit
                            variant: "quiet-danger"
                            text: controller.paired ? qsTr("解除配对") : qsTr("移出设备组")
                            onClicked: confirm.ask(controller.modelData, controller.paired)
                        }
                    }
                }
            }
            Hint {
                visible: page.bridge.controllers.length > 0
                text: page.managed ? qsTr("禁止访问会撤销整项配对。当前版本无法恢复该设备 ID 的授权。")
                    : qsTr("禁止访问立即断开对方的入站连接，只对本机生效。")
            }
        }
        KleinGroup {
            title: qsTr("我的设备组")
            verticalPadding: Theme.spaceMD
            rowSpacing: Theme.spaceMD
            Hint {
                objectName: "groupManagedNotice"
                visible: page.managed
                text: qsTr("托管模式下设备组授权将在 Phase 3 接入 UAC 审批策略，本机已配对控制端查看与撤销可正常使用。")
                color: Theme.warningText
            }
            ColumnLayout {
                Layout.fillWidth: true
                visible: !page.managed && !page.group.initialized
                spacing: Theme.spaceMD
                Hint { text: qsTr("把常用设备加入同一组，分别设置每台设备的主控与被控权限。") }
                RowLayout {
                    spacing: Theme.spaceSM
                    ViewButton {
                        objectName: "createDeviceGroup"
                        role: "primary"
                        text: qsTr("创建我的设备组")
                        enabled: page.bridge.controllerAvailable && !page.bridge.busy
                        onClicked: edit.begin("create")
                    }
                    ViewButton {
                        objectName: "joinDeviceGroup"
                        text: qsTr("加入设备组")
                        enabled: page.bridge.controllerAvailable && !page.bridge.busy
                        onClicked: edit.begin("join")
                    }
                }
            }
            ColumnLayout {
                Layout.fillWidth: true
                visible: !page.managed && !!page.group.initialized
                spacing: Theme.spaceSM
                RowLayout {
                    Layout.fillWidth: true
                    PlainLabel {
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        text: page.group.groupName || ""
                        font.weight: Font.DemiBold
                        font.pixelSize: Theme.title
                    }
                    PlainLabel {
                        textRole: "mono"
                        font.pixelSize: Theme.caption
                        color: Theme.secondary
                        text: qsTr("名单 v%1 · 管理员 v%2").arg(page.group.rosterRevision || 0).arg(page.group.adminRevision || 0)
                    }
                }
                CopyRow { label: qsTr("设备组 ID"); value: page.group.groupId || "" }
                Hint {
                    color: page.group.hasConflict ? Theme.danger : Theme.secondary
                    text: page.group.hasConflict ? qsTr("名单存在冲突，设备组授权已暂停。")
                        : qsTr("%1 台已确认 · %2 台等待同步").arg(page.group.syncedCount || 0).arg(page.group.pendingCount || 0)
                    font.family: Theme.monoFontFamily
                }
                Flow {
                    Layout.fillWidth: true
                    spacing: Theme.spaceSM
                    Action {
                        objectName: "addGroupMember"
                        visible: page.canEdit
                        role: "primary"
                        text: qsTr("添加成员")
                        onClicked: edit.begin("add")
                    }
                    Action {
                        objectName: "syncGroupNow"
                        text: qsTr("立即同步")
                        onClicked: page.bridge.syncGroupNow()
                    }
                    Action {
                        visible: !!page.group.hasVault
                        objectName: "exportGroupVault"
                        text: qsTr("导出恢复包")
                        onClicked: page.bridge.exportGroupVault()
                    }
                    Action {
                        visible: !!page.group.hasVault
                        objectName: "changeGroupPassphrase"
                        text: qsTr("修改恢复口令（全组零重签）")
                        onClicked: edit.begin("passphrase")
                    }
                }
                Repeater {
                    model: page.group.members || []
                    delegate: ColumnLayout {
                        id: member
                        required property int index
                        required property var modelData
                        readonly property string stateLabel: modelData.syncStatus || "pending"
                        Layout.fillWidth: true
                        spacing: Theme.spaceSM
                        Divider {}
                        RowLayout {
                            Layout.fillWidth: true
                            spacing: Theme.spaceSM
                            DeviceLabel { peer: member.modelData }
                            PlainLabel { visible: !!member.modelData.isLocal; textRole: "caption"; text: qsTr("本机") }
                            StatusBadge { visible: !!member.modelData.isAdmin; mode: "pill"; text: qsTr("管理员") }
                            PlainLabel { textRole: "caption"; text: page.role(member.modelData) }
                            StatusBadge {
                                text: member.stateLabel === "synced" ? qsTr("已同步")
                                    : member.stateLabel === "offline" ? qsTr("离线")
                                    : member.stateLabel === "conflict" ? qsTr("冲突") : qsTr("等待同步")
                                tone: member.stateLabel === "conflict" ? "danger" : member.stateLabel === "synced" ? "online" : "neutral"
                            }
                        }
                        RowLayout {
                            visible: !member.modelData.isLocal && (page.canEdit || (member.modelData.isAdmin && page.group.hasVault))
                            spacing: Theme.spaceSM
                            Action {
                                visible: page.canEdit
                                objectName: "editGroupMember" + member.index
                                text: qsTr("修改权限")
                                onClicked: edit.begin("change", member.modelData)
                            }
                            Action {
                                visible: !!member.modelData.isAdmin && !!page.group.hasVault
                                text: qsTr("撤销管理员")
                                variant: "quiet-danger"
                                onClicked: edit.begin("revoke", member.modelData)
                            }
                            Action {
                                visible: page.canEdit
                                text: qsTr("移出设备组")
                                variant: "quiet-danger"
                                onClicked: confirm.ask(member.modelData, false)
                            }
                        }
                    }
                }
            }
            KleinDisclosure {
                id: identity
                objectName: "showLocalGroupIdentity"
                visible: !page.managed && !!page.group.localDeviceId
                text: qsTr("本机 ID 与公钥")
                detail: qsTr("供管理员添加本机")
            }
            ColumnLayout {
                Layout.fillWidth: true
                visible: identity.visible && identity.expanded
                CopyRow { label: qsTr("本机 ID"); value: page.group.localDeviceId || "" }
                CopyRow { label: qsTr("本机公钥"); value: page.group.localPublicKey || "" }
            }
        }
    }

    KleinDialog {
        id: confirm
        objectName: "confirmControllerRemoval"
        property var peer: ({})
        property bool pairwise: false
        function ask(target, paired) {
            peer = target
            pairwise = paired
            open()
        }
        dialogRole: "alert"
        title: pairwise ? qsTr("解除配对？") : qsTr("移出设备组？")
        body: Hint {
            text: (confirm.peer.name || "") + " · " + (confirm.peer.deviceId || "").slice(0, 12) + "\n"
                + (page.managed ? qsTr("系统服务将撤销整项配对。当前版本无法恢复该设备 ID 的授权。")
                    : confirm.pairwise ? qsTr("本机将撤销与该设备的单独配对权限。设备组授权不受影响。")
                    : qsTr("该设备将失去设备组授权。已单独配对的权限将保留。"))
        }
        footer: KleinDialogActions {
            ViewButton { text: qsTr("取消"); onClicked: confirm.close() }
            ViewButton {
                objectName: "confirmControllerRemovalButton"
                enabled: !page.bridge.busy && (confirm.pairwise || page.canEdit)
                text: confirm.pairwise ? qsTr("解除配对") : qsTr("移出设备组")
                role: "destructive"
                highConsequence: true
                onClicked: {
                    const id = confirm.peer.deviceId
                    confirm.close()
                    if (confirm.pairwise) page.bridge.unpairDevice(id)
                    else page.bridge.removeGroupMember(id)
                }
            }
        }
    }

    KleinDialog {
        id: edit
        objectName: "groupEditor"
        property string operation: ""
        property string targetId: ""
        property string error: ""
        property bool pending: false
        readonly property bool creating: operation === "create"
        readonly property bool joining: operation === "join"
        readonly property bool adding: operation === "add"
        readonly property bool member: adding || operation === "change"
        readonly property bool changePass: operation === "passphrase"
        readonly property bool revoke: operation === "revoke"
        readonly property bool ready: (!creating && !member || !!nameInput.text.trim())
            && (!joining || !!identityInput.text.trim())
            && (!adding || !!identityInput.text.trim() || !!publicKey.text.trim())
            && (!creating && !changePass || !!newPass.text && newPass.text === repeatPass.text)
            && (!changePass && !revoke || !!oldPass.text && !!secretInput.text.trim())
        closePolicy: pending ? Popup.NoAutoClose : Popup.CloseOnEscape
        title: creating ? qsTr("创建我的设备组") : joining ? qsTr("加入设备组")
            : adding ? qsTr("添加成员") : member ? qsTr("修改成员权限")
            : revoke ? qsTr("撤销管理员") : qsTr("修改恢复口令")
        function begin(op, peer) {
            operation = op
            error = ""
            targetId = peer?.deviceId || ""
            nameInput.text = peer?.name || ""
            roles.currentValue = !peer ? "host" : peer.canHost ? (peer.canController ? "both" : "host")
                                                            : peer.canController ? "controller" : "paused"
            identityInput.clear()
            publicKey.clear()
            picker.currentIndex = -1
            open()
        }
        function submit() {
            if (!ready || pending || page.bridge.busy) return
            pending = true
            error = ""
            const host = roles.currentValue === "host" || roles.currentValue === "both"
            const control = roles.currentValue === "controller" || roles.currentValue === "both"
            if (creating) page.bridge.createGroup(nameInput.text.trim(), newPass.text)
            else if (joining) page.bridge.joinGroup(identityInput.text.trim())
            else if (adding) page.bridge.addGroupMember(identityInput.text.trim(), publicKey.text.trim(),
                                                        nameInput.text.trim(), host, control)
            else if (member) page.bridge.changeGroupMember(targetId, nameInput.text.trim(), host, control)
            else if (changePass) page.bridge.changeGroupPassphrase(oldPass.text, secretInput.text.trim(), newPass.text)
            else if (revoke) page.bridge.revokeGroupAdmin(targetId, oldPass.text, secretInput.text.trim())
            clearSecrets()
        }
        function clearSecrets() {
            newPass.clear()
            repeatPass.clear()
            oldPass.clear()
            secretInput.clear()
        }
        onClosed: clearSecrets()
        contentItem: ScrollView {
            id: form
            clip: true
            contentWidth: availableWidth
            contentHeight: fields.implicitHeight
            ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
            ColumnLayout {
                id: fields
                width: form.availableWidth
                spacing: Theme.spaceMD
                enabled: !edit.pending
                Hint {
                    visible: !!text
                    text: edit.creating ? qsTr("恢复口令用于加密恢复包。请妥善保管，遗忘后无法找回。")
                        : edit.joining ? qsTr("请管理员添加本机并立即同步。向可信管理员核实完整设备组 ID 后再加入，组内主控端将获得相应权限。")
                        : edit.adding ? qsTr("已配对设备可直接选择或填写 ID。其他设备请填写本机公钥。")
                        : edit.changePass ? qsTr("只重新加密恢复包，无需重新签署成员名单。修改后请重新备份恢复包。")
                        : edit.revoke ? qsTr("撤销 %1 的管理权限，不会将其移出设备组。").arg(nameInput.text || edit.targetId.slice(0, 12)) : ""
                }
                KleinComboBox {
                    id: picker
                    Layout.fillWidth: true
                    visible: edit.adding && count > 0
                    Accessible.name: qsTr("已配对设备")
                    placeholderText: qsTr("选择已配对设备")
                    model: {
                        const seen = new Set((page.group.members || []).map(peer => peer.deviceId))
                        const choices = []
                        for (const peer of page.bridge.controllers.concat(page.bridge.devices)) {
                            if (!peer.deviceId || seen.has(peer.deviceId)) continue
                            seen.add(peer.deviceId)
                            choices.push({ label: (peer.name || "") + " · " + peer.deviceId.slice(0, 12), peer })
                        }
                        return choices
                    }
                    onActivated: index => {
                        const peer = model[index].peer
                        nameInput.text = peer.name || ""
                        identityInput.text = peer.deviceId
                        publicKey.clear()
                    }
                }
                KleinField {
                    id: identityInput
                    objectName: "groupIdentityInput"
                    visible: edit.joining || edit.adding
                    Layout.fillWidth: true
                    font.family: Theme.monoFontFamily
                    placeholderText: edit.joining ? qsTr("完整设备组 ID") : qsTr("已配对设备 ID")
                    Accessible.name: placeholderText
                    maximumLength: 128
                }
                KleinField {
                    id: publicKey
                    visible: edit.adding
                    Layout.fillWidth: true
                    placeholderText: qsTr("设备公钥（已配对时可留空）")
                    Accessible.name: placeholderText
                    maximumLength: 128
                }
                KleinField {
                    id: nameInput
                    objectName: "groupNameInput"
                    Layout.fillWidth: true
                    visible: edit.creating || edit.member
                    maximumLength: 64
                    placeholderText: edit.creating ? qsTr("设备组名称") : qsTr("设备名称")
                    Accessible.name: placeholderText
                }
                KleinSegmented {
                    id: roles
                    currentValue: "host"
                    Layout.fillWidth: true
                    visible: edit.member
                    model: [
                        { label: qsTr("仅被控"), value: "host" },
                        { label: qsTr("仅主控"), value: "controller" },
                        { label: qsTr("双向"), value: "both" },
                        { label: qsTr("暂停访问"), value: "paused" }
                    ]
                    onChosen: value => currentValue = value
                }
                KleinField {
                    id: oldPass
                    visible: edit.revoke || edit.changePass
                    Layout.fillWidth: true
                    placeholderText: qsTr("当前恢复口令")
                    Accessible.name: placeholderText
                    echoMode: TextInput.Password
                    maximumLength: 256
                }
                KleinField {
                    id: secretInput
                    visible: edit.revoke || edit.changePass
                    Layout.fillWidth: true
                    placeholderText: qsTr("一次性密钥 SecretKey")
                    Accessible.name: placeholderText
                    echoMode: TextInput.Password
                    maximumLength: 128
                }
                KleinField {
                    id: newPass
                    objectName: "groupPassphraseInput"
                    visible: edit.creating || edit.changePass
                    Layout.fillWidth: true
                    placeholderText: edit.creating ? qsTr("恢复口令") : qsTr("新恢复口令")
                    Accessible.name: placeholderText
                    echoMode: TextInput.Password
                    maximumLength: 256
                }
                KleinField {
                    id: repeatPass
                    objectName: "groupPassphraseConfirm"
                    visible: edit.creating || edit.changePass
                    Layout.fillWidth: true
                    placeholderText: qsTr("确认恢复口令")
                    Accessible.name: placeholderText
                    echoMode: TextInput.Password
                    maximumLength: 256
                }
                Hint {
                    visible: !!text
                    color: Theme.danger
                    text: edit.error || (repeatPass.text && newPass.text !== repeatPass.text ? qsTr("两次输入的恢复口令不一致。") : "")
                }
            }
        }
        footer: KleinDialogActions {
            ViewButton { text: qsTr("取消"); enabled: !edit.pending; onClicked: edit.close() }
            ViewButton {
                objectName: "submitGroupEdit"
                role: edit.revoke ? "destructive" : "primary"
                text: edit.revoke ? qsTr("确认撤销") : edit.joining ? qsTr("确认加入") : qsTr("确定")
                enabled: edit.ready && !page.bridge.busy && !edit.pending
                onClicked: edit.submit()
            }
        }
    }

    KleinDialog {
        id: backup
        objectName: "groupBackupDialog"
        property string secret: ""
        property string vault: ""
        property string note: ""
        readonly property bool sharing: page.bridge.canDisconnect || !!page.bridge.assistState.inboundActive
        title: secret ? qsTr("备份设备组恢复凭据") : qsTr("导出恢复包")
        closePolicy: secret ? Popup.NoAutoClose : Popup.CloseOnEscape
        onClosed: {
            secret = ""
            vault = ""
            note = ""
        }
        body: ColumnLayout {
            spacing: Theme.spaceMD
            Hint {
                color: Theme.warningText
                text: backup.secret ? qsTr("SecretKey 仅显示一次。恢复需要密钥、恢复口令和加密恢复包，请分开保管。请勿在共享屏幕时展示密钥。")
                    : qsTr("请妥善保管加密恢复包。恢复时还需原密钥和对应的恢复口令。")
            }
            Hint {
                visible: !!backup.secret && backup.sharing
                text: qsTr("本机屏幕正在共享，密钥暂时隐藏。停止共享后即可查看。")
                color: Theme.danger
            }
            ViewButton {
                visible: !!backup.secret && backup.sharing
                enabled: !page.bridge.busy
                text: qsTr("停止共享")
                onClicked: page.bridge.canDisconnect ? page.bridge.disconnectSession() : page.bridge.disconnectAssistInbound()
            }
            CopyRow {
                visible: !!backup.secret && !backup.sharing
                label: "SecretKey"
                value: backup.sharing ? "" : backup.secret
            }
            CopyRow { label: qsTr("加密恢复包"); value: backup.vault }
            Hint { visible: !!backup.note; text: backup.note }
        }
        footer: KleinDialogActions {
            ViewButton {
                text: qsTr("保存恢复包…")
                onClicked: backup.note = page.bridge.saveGroupVault(backup.vault) ? qsTr("恢复包已保存。") : qsTr("未保存恢复包。")
            }
            ViewButton {
                objectName: "acknowledgeGroupBackup"
                enabled: !backup.secret || !backup.sharing
                role: "primary"
                text: backup.secret ? qsTr("我已备份") : qsTr("关闭")
                onClicked: backup.close()
            }
        }
    }
}
