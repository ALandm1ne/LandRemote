pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

Views.KleinDialog {
    id: dialog
    objectName: "fileManagerDialog"
    dialogRole: "workspace"
    required property var bridge
    property string deviceId: ""
    property string deviceName: ""
    readonly property var status: bridge.fileManager
    readonly property bool available: !!status.available && status.deviceId === deviceId
    readonly property string conflictPolicy: policy.currentValue || "rename"
    readonly property bool compact: width <= 620
    readonly property bool iconOnly: width < 820
    property string activeSide: "local"
    property var localListing: ({})
    property var remoteListing: ({})
    property bool localPending: false
    property string remotePending: ""
    property var lastTaskStates: ({})
    property bool pendingRemoteRefresh: false
    property bool pendingLocalRefresh: false
    readonly property bool remoteWritable: remoteListing.path !== undefined && remoteListing.path !== "computer"
    property string feedback: ""
    property bool feedbackError: false
    property string promptOp: ""
    property var promptEntry: null
    function requestClose() {
        if (deleteAlert.visible) deleteAlert.close()
        else if (discardAlert.visible) discardAlert.close()
        else close()
    }

    width: Math.min(920, parent ? parent.width - 36 : 920)
    height: Math.min(620, parent ? parent.height - 36 : 620)
    padding: compact ? 12 : 16
    closePolicy: Popup.CloseOnEscape
    title: qsTr("文件管理")
    header: null

    function showFor(id, name) {
        if (visible || !id) return
        deviceId = id
        deviceName = name
        localListing = ({})
        remoteListing = ({})
        localPending = false
        remotePending = ""
        lastTaskStates = ({})
        pendingRemoteRefresh = false
        pendingLocalRefresh = false
        activeSide = "local"
        feedback = ""
        promptOp = ""
        policy.currentIndex = 0
        open()
    }

    function requestLocal(path) {
        if (localPending) return
        localPending = true
        feedback = ""
        bridge.listLocalDir(path)
    }

    function requestRemote(path) {
        if (!available || remotePending) return
        remotePending = "file-manager-list-remote"
        feedback = ""
        bridge.listRemoteDir(deviceId, path)
    }

    function displayPath(path, local) {
        if (path === "computer") return qsTr("此电脑")
        if (local) return path
        if (/^[A-Za-z]:$/.test(path)) return path + "\\"
        if (/^[A-Za-z]:\//.test(path)) return path.replace(/\//g, "\\")
        return "/" + path
    }

    function joinPath(parentPath, name, local) {
        if (parentPath === "computer") return local && !name.endsWith("\\") ? name + "\\" : name
        if (!local && /^[A-Za-z]:$/.test(parentPath)) return parentPath + "/" + name
        if (!parentPath) return name
        if (parentPath.endsWith("\\") || parentPath.endsWith("/")) return parentPath + name
        const separator = local && parentPath.indexOf("\\") >= 0 ? "\\" : "/"
        return parentPath + separator + name
    }

    // The current transfer bridge spells the completed state "complete".
    function queueState(state) {
        return state === "completed" ? "complete" : state
    }

    function taskState(state) {
        switch (state) {
        case "queued": return qsTr("排队中")
        case "running": return qsTr("传输中")
        case "paused": return qsTr("已暂停")
        case "complete": return qsTr("已完成")
        case "skipped": return qsTr("已跳过")
        case "cancelled": return qsTr("已取消")
        case "failed": return qsTr("失败")
        default: return ""
        }
    }

    // Coalesce completions per pane. Use the current directory after navigation
    // finishes, and consume the flag before the bridge can emit another snapshot.
    function flushRefreshes() {
        if (pendingLocalRefresh && !localPending) {
            pendingLocalRefresh = false
            requestLocal(localListing.path || "")
        }
        if (pendingRemoteRefresh && available && !remotePending) {
            pendingRemoteRefresh = false
            requestRemote(remoteListing.path || "")
        }
    }

    function syncTasks() {
        const states = Object.create(null)
        const current = status.deviceId === deviceId ? status.tasks || [] : []
        for (let i = 0; i < current.length; ++i) {
            const task = current[i]
            const transferId = String(task.id)
            const previous = lastTaskStates[transferId]
            const state = queueState(task.state)
            states[transferId] = state
            if (previous !== undefined && previous !== "complete" && state === "complete") {
                if (task.direction === "upload") pendingRemoteRefresh = true
                if (task.direction === "download") pendingLocalRefresh = true
            }
            const row = {
                transferId: transferId,
                direction: task.direction || "",
                fileName: task.fileName || "",
                transferState: state || "",
                bytesTotal: Number(task.bytesTotal || 0),
                bytesTransferred: Number(task.bytesTransferred || 0),
                bytesPerSecond: Number(task.bytesPerSecond || 0),
                resolvedPath: task.resolvedPath || "",
                transferError: task.error || ""
            }
            let prior = i
            while (prior < queueModel.count && queueModel.get(prior).transferId !== transferId)
                ++prior
            if (prior === queueModel.count) {
                queueModel.insert(i, row)
            } else {
                if (prior !== i) queueModel.move(prior, i, 1)
                queueModel.set(i, row)
            }
        }
        if (queueModel.count > current.length)
            queueModel.remove(current.length, queueModel.count - current.length)
        lastTaskStates = states
        if (discardAlert.visible && states[discardAlert.transferId] !== "failed")
            discardAlert.close()
        flushRefreshes()
    }

    function openPrompt(op, entry) {
        if (!available || remotePending || !remoteWritable) return
        feedback = ""
        activeSide = "remote"
        promptEntry = entry
        promptOp = op
        deleteAlert.recursive = false
        promptField.text = op === "rename" && entry ? entry.name : ""
        if (op === "delete") {
            deleteAlert.open()
        } else {
            promptField.forceActiveFocus(Qt.TabFocusReason)
            promptField.selectAll()
        }
    }

    function finishPrompt() {
        if (!available || remotePending || !remoteWritable || !promptOp) return
        const op = promptOp
        const entry = promptEntry
        const parentPath = remoteListing.path || ""
        const next = promptField.text
        if (op !== "delete" && (!next.trim() || next === "." || next === ".." || /[\\/:]/.test(next)))
            return
        const original = entry ? joinPath(parentPath, entry.name, false) : ""
        const destination = joinPath(parentPath, next, false)
        promptOp = ""
        remotePending = "file-manager-" + op
        if (op === "mkdir") bridge.remoteMkdir(deviceId, destination)
        else if (op === "rename") bridge.remoteRename(deviceId, original, destination, conflictPolicy)
        else if (op === "delete") {
            deleteAlert.close()
            bridge.remoteDelete(deviceId, original, entry.isDir && deleteAlert.recursive)
        }
    }

    onStatusChanged: if (visible) syncTasks()
    onAvailableChanged: {
        if (!visible) return
        if (available) {
            pendingRemoteRefresh = false
            requestRemote(remoteListing.path || "")
        }
        else {
            remotePending = ""
            deleteAlert.close()
            discardAlert.close()
            promptOp = ""
        }
    }
    onOpened: {
        bridge.setFileManagerOpen(true)
        syncTasks()
        requestLocal("")
        requestRemote("")
        policy.forceActiveFocus(Qt.PopupFocusReason)
    }
    onClosed: {
        deleteAlert.close()
        discardAlert.close()
        bridge.setFileManagerOpen(false)
    }

    Connections {
        target: dialog.bridge
        enabled: dialog.visible
        function onFileManagerDirReady(listing) {
            if (listing.side === "local" && dialog.localPending) {
                dialog.localListing = listing
            } else if (listing.side === "remote" && dialog.available &&
                       dialog.remotePending === "file-manager-list-remote" &&
                       (!listing.deviceId || listing.deviceId === dialog.deviceId)) {
                dialog.remoteListing = listing
            }
        }
        function onFileManagerOpFinished(op, ok, message) {
            if (op === "file-manager-list-local") {
                if (!dialog.localPending) return
                dialog.localPending = false
            } else if (op === dialog.remotePending) {
                dialog.remotePending = ""
                if (ok && op !== "file-manager-list-remote")
                    dialog.pendingRemoteRefresh = true
            }
            dialog.flushRefreshes()
            if (!ok || (op === "file-manager-rename" && message)) {
                dialog.feedbackError = !ok
                dialog.feedback = message || qsTr("操作未完成，请重试。")
            }
        }
    }

    Views.KleinDialog {
        id: deleteAlert
        objectName: "fileManagerDeleteAlert"
        dialogRole: "alert"
        property bool recursive: false
        readonly property bool folder: !!dialog.promptEntry?.isDir
        title: folder ? qsTr("删除远程文件夹？") : qsTr("删除远程文件？")
        onOpened: cancelDelete.forceActiveFocus(Qt.TabFocusReason)
        onClosed: {
            if (dialog.promptOp === "delete") dialog.promptOp = ""
            if (dialog.visible) remotePane.refreshFocus()
        }
        body: ColumnLayout {
            spacing: Views.Theme.spaceSM
            Views.PlainLabel {
                objectName: "fileManagerDeleteTarget"
                Layout.fillWidth: true
                wrapMode: Text.WrapAnywhere
                elide: Text.ElideNone
                text: qsTr("将从远程设备“%1”删除“%2”。")
                    .arg(dialog.deviceName || dialog.deviceId).arg(dialog.promptEntry?.name || "")
            }
            Views.PlainLabel {
                Layout.fillWidth: true
                wrapMode: Text.Wrap
                color: Views.Theme.secondary
                text: !deleteAlert.folder ? qsTr("只删除远程文件，本机副本不受影响。")
                    : deleteAlert.recursive ? qsTr("将同时删除其中的所有文件和文件夹。")
                                              : qsTr("仅删除空文件夹。")
            }
            Views.KleinCheckbox {
                objectName: "fileManagerRecursiveDelete"
                visible: deleteAlert.folder
                text: qsTr("包含子项")
                checked: deleteAlert.recursive
                onToggled: deleteAlert.recursive = checked
            }
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                id: cancelDelete
                objectName: "fileManagerDeleteCancel"
                text: qsTr("取消")
                onClicked: deleteAlert.close()
            }
            Views.ViewButton {
                objectName: "fileManagerDeleteConfirm"
                text: qsTr("删除")
                role: "destructive"
                highConsequence: true
                enabled: dialog.available && !dialog.remotePending && dialog.remoteWritable && dialog.promptOp === "delete"
                onClicked: dialog.finishPrompt()
            }
        }
    }

    Views.KleinDialog {
        id: discardAlert
        objectName: "fileManagerDiscardAlert"
        dialogRole: "alert"
        title: qsTr("放弃传输？")
        // The queue can change while the alert is open. Keep the full string
        // ID, never a delegate or list index, and recheck it before cancelling.
        property string transferId: ""
        readonly property var target: dialog.available && transferId
            ? (dialog.status.tasks || []).find(row => String(row.id) === transferId && row.state === "failed")
            : null
        function ask(id) {
            transferId = id
            if (target) open()
        }
        onOpened: keepTask.forceActiveFocus(Qt.TabFocusReason)
        onClosed: transferId = ""
        body: Views.PlainLabel {
            objectName: "fileManagerDiscardWarning"
            text: qsTr("将删除“%1”的断点续传记录。此操作无法撤销，再次传输需要从头开始。")
                .arg(discardAlert.target?.fileName || "")
            wrapMode: Text.WrapAnywhere
            elide: Text.ElideNone
        }
        footer: Views.KleinDialogActions {
            Views.ViewButton {
                id: keepTask
                objectName: "fileManagerDiscardCancel"
                text: qsTr("取消")
                onClicked: discardAlert.close()
            }
            Views.ViewButton {
                objectName: "fileManagerDiscardConfirm"
                text: qsTr("放弃传输")
                role: "destructive"
                highConsequence: true
                enabled: !!discardAlert.target
                onClicked: {
                    if (!discardAlert.target) return
                    const id = discardAlert.transferId
                    discardAlert.close()
                    dialog.bridge.fileManagerTaskAction(dialog.deviceId, id, "cancel")
                }
            }
        }
    }

    ListModel { id: queueModel }

    component FileAction: Views.ViewButton {
        id: action
        required property string glyph
        variant: "quiet"
        implicitHeight: 28
        horizontalPadding: 6
        Accessible.name: text
        ToolTip.visible: (hovered || visualFocus) && dialog.iconOnly
        ToolTip.text: text
        contentItem: RowLayout {
            spacing: 4
            UtilityIcon {
                glyph: action.glyph; ink: action.foreground
                implicitWidth: 16; implicitHeight: 16
            }
            Views.PlainLabel {
                visible: !dialog.iconOnly
                text: action.text; color: action.foreground
                font.pixelSize: Views.Theme.compact
            }
        }
    }
    component BrowserPane: ColumnLayout {
        id: pane
        required property bool local
        readonly property var listing: local ? dialog.localListing : dialog.remoteListing
        readonly property var entries: (listing.entries || []).slice().sort((a, b) => {
            if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
            return a.name.localeCompare(b.name)
        })
        readonly property string path: listing.path || ""
        readonly property bool busy: local ? dialog.localPending : !!dialog.remotePending
        readonly property bool canBrowse: !busy && (local || (dialog.available && !dialog.promptOp))
        property var selected: []
        property int anchorIndex: -1
        readonly property var selectedNames: new Set(selected.map(entry => entry.name))
        readonly property var selectedFilePaths: selected.filter(entry => !entry.isDir)
            .map(entry => dialog.joinPath(path, entry.name, local))
        readonly property var selectedEntry: selected.length === 1 ? selected[0] : null
        readonly property string key: local ? "local" : "remote"

        spacing: dialog.compact ? 3 : 5
        onListingChanged: {
            selected = []
            anchorIndex = -1
        }
        Keys.onPressed: event => {
            if (!canBrowse || !event.matches(StandardKey.SelectAll)) return
            dialog.activeSide = key
            selected = entries.slice()
            anchorIndex = selected.length ? 0 : -1
            event.accepted = true
        }
        function openPath(next) {
            if (!canBrowse) return
            if (local) dialog.requestLocal(next)
            else dialog.requestRemote(next)
        }
        function refreshFocus() { refresh.forceActiveFocus(Qt.TabFocusReason) }
        function selectEntry(index, modifiers) {
            dialog.activeSide = key
            const entry = entries[index]
            const toggle = modifiers & Qt.ControlModifier
            if ((modifiers & Qt.ShiftModifier) && anchorIndex >= 0) {
                const range = entries.slice(Math.min(anchorIndex, index), Math.max(anchorIndex, index) + 1)
                selected = toggle ? selected.concat(range.filter(row => !selectedNames.has(row.name))) : range
                return
            }
            anchorIndex = index
            if (!toggle) selected = [entry]
            else if (selectedNames.has(entry.name)) selected = selected.filter(row => row.name !== entry.name)
            else selected = selected.concat(entry)
        }

        RowLayout {
            Layout.fillWidth: true
            Layout.preferredHeight: 28
            spacing: 2
            Views.PlainLabel {
                Layout.fillWidth: true
                objectName: pane.key + "FileManagerHeading"
                readonly property string title: dialog.compact
                    ? (pane.listing.truncated ? qsTr("仅显示部分文件") : qsTr("%1 项").arg(pane.entries.length))
                    : pane.local ? qsTr("主控端文件") : qsTr("被控端文件")
                text: pane.selected.length ? qsTr("%1 · 已选 %2 项").arg(title).arg(pane.selected.length) : title
                font.pixelSize: dialog.iconOnly ? Views.Theme.compact : Views.Theme.body
                Layout.minimumWidth: 0
                font.weight: Font.DemiBold
            }
            FileAction {
                objectName: "fileManagerMkdir"
                visible: !pane.local
                glyph: "folderPlus"; text: qsTr("新建文件夹")
                enabled: pane.canBrowse && dialog.remoteWritable
                onClicked: dialog.openPrompt("mkdir", null)
            }
            FileAction {
                objectName: "fileManagerRename"
                visible: !pane.local
                glyph: "edit"; text: qsTr("重命名")
                enabled: pane.canBrowse && dialog.remoteWritable && !!pane.selectedEntry
                onClicked: dialog.openPrompt("rename", pane.selectedEntry)
            }
            FileAction {
                objectName: "fileManagerDelete"
                visible: !pane.local
                glyph: "trash"; text: qsTr("删除")
                variant: "quiet-danger"
                enabled: pane.canBrowse && dialog.remoteWritable && !!pane.selectedEntry
                onClicked: dialog.openPrompt("delete", pane.selectedEntry)
            }
        }
        RowLayout {
            Layout.fillWidth: true; spacing: 4
            Views.KleinField {
                objectName: pane.local ? "fileManagerLocalPath" : "fileManagerRemotePath"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                readOnly: !pane.local; selectByMouse: true
                enabled: !pane.local || pane.canBrowse
                Accessible.name: pane.local ? qsTr("主控端路径") : qsTr("被控端路径")
                text: dialog.displayPath(pane.path, pane.local)
                font.family: Views.Theme.monoFontFamily
                onAccepted: pane.openPath(text === qsTr("此电脑") ? "computer" : text)
            }
            FileAction {
                glyph: "arrowUp"
                objectName: pane.key + "FileManagerUp"
                text: qsTr("上级"); horizontalPadding: 6
                enabled: pane.canBrowse && !!pane.path && pane.listing.parent !== undefined
                    && pane.path !== pane.listing.parent && (!pane.local || !!pane.listing.parent)
                onClicked: pane.openPath(pane.listing.parent)
            }
            FileAction {
                glyph: "refresh"
                id: refresh
                objectName: pane.key + "FileManagerRefresh"
                text: qsTr("刷新"); horizontalPadding: 6
                enabled: pane.canBrowse
                onClicked: pane.openPath(pane.path)
            }
        }
        RowLayout {
            visible: !!pane.listing.quickRoots?.length
            Layout.fillWidth: true; Layout.preferredHeight: 28; spacing: 1
            Repeater {
                model: pane.listing.quickRoots || []
                delegate: Views.ViewButton {
                    required property var modelData
                    objectName: pane.key + "FileManagerRoot." + modelData.path
                    text: modelData.path === "computer" ? qsTr("此电脑")
                        : modelData.name === "用户目录" ? qsTr("主目录") : modelData.name
                    implicitHeight: 26; horizontalPadding: dialog.compact ? 3 : 7
                    font.pixelSize: dialog.compact ? Views.Theme.caption : Views.Theme.compact
                    variant: "quiet"
                    selected: modelData.path === pane.path
                    enabled: pane.canBrowse
                    onClicked: pane.openPath(modelData.path)
                }
            }
            Item { Layout.fillWidth: true }
        }

        Rectangle {
            Layout.fillWidth: true; Layout.fillHeight: true
            Layout.minimumHeight: 42
            color: Views.Theme.inset
            border.color: Views.Theme.line
            radius: Views.Theme.radius
            ListView {
                id: files
                objectName: pane.key + "FileManagerEntries"
                anchors.fill: parent; anchors.margins: 1
                clip: true
                model: pane.entries
                boundsBehavior: Flickable.StopAtBounds
                ScrollBar.vertical: ScrollBar {}
                delegate: Views.ViewButton {
                    id: fileRow
                    required property int index
                    property int clickModifiers: Qt.NoModifier
                    TapHandler {
                        onPressedChanged: if (pressed) fileRow.clickModifiers = point.modifiers
                    }
                    required property var modelData
                    objectName: pane.key + "FileManagerEntry." + modelData.name
                    width: files.width - (files.ScrollBar.vertical.visible ? 10 : 0)
                    height: 30; horizontalPadding: 8
                    variant: "quiet"
                    enabled: pane.canBrowse
                    background: Rectangle {
                        radius: Views.Theme.smallRadius
                        color: fileRow.down ? Views.Theme.pressedSurface
                             : fileRow.selected ? Views.Theme.rowSelected
                             : fileRow.hovered ? Views.Theme.hoverSurface : "transparent"
                        Views.KleinFocusRing {
                            focused: fileRow.visualFocus
                            cornerRadius: Views.Theme.smallRadius
                            offset: 0
                        }
                    }
                    selected: pane.selectedNames.has(modelData.name)
                    Accessible.name: modelData.isDir ? qsTr("文件夹 %1").arg(modelData.name) : modelData.name
                    onClicked: {
                        forceActiveFocus(Qt.MouseFocusReason)
                        pane.selectEntry(index, clickModifiers)
                        clickModifiers = Qt.NoModifier
                    }
                    onCanceled: clickModifiers = Qt.NoModifier
                    function openEntry() {
                        pane.openPath(dialog.joinPath(pane.path, modelData.name, pane.local))
                    }
                    function activateEntry() {
                        if (modelData.isDir) openEntry()
                        else pane.selectEntry(index, Qt.NoModifier)
                    }
                    onDoubleClicked: if (modelData.isDir) openEntry()
                    Keys.onReturnPressed: activateEntry()
                    Keys.onEnterPressed: activateEntry()
                    contentItem: RowLayout {
                        spacing: 7
                        UtilityIcon {
                            implicitWidth: 16; implicitHeight: 16
                            glyph: pane.path === "computer" ? "computer" : fileRow.modelData.isDir ? "folder" : "file"
                            ink: fileRow.selected ? Views.Theme.accent : Views.Theme.secondary
                        }
                        Views.PlainLabel {
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            text: fileRow.modelData.name
                            color: fileRow.enabled ? Views.Theme.ink : Views.Theme.muted
                            font.weight: fileRow.modelData.isDir ? Font.DemiBold : Font.Normal
                            font.pixelSize: Views.Theme.compact
                            verticalAlignment: Text.AlignVCenter
                        }
                        Views.PlainLabel {
                            textRole: "numeric"
                            text: pane.path === "computer" ? qsTr("驱动器")
                                : fileRow.modelData.isDir ? qsTr("文件夹") : Views.TransferFormat.size(fileRow.modelData.size || 0)
                            color: fileRow.selected ? Views.Theme.selectedSecondary : Views.Theme.secondary
                            font.pixelSize: Views.Theme.caption
                        }
                    }
                }
            }
            Views.PlainLabel {
                anchors.centerIn: parent
                width: parent.width - 16
                horizontalAlignment: Text.AlignHCenter
                visible: files.count === 0
                text: pane.busy ? qsTr("正在处理…")
                    : pane.local || dialog.available ? qsTr("没有可显示的文件") : ""
                color: Views.Theme.secondary
                font.pixelSize: Views.Theme.caption
            }
        }
        RowLayout {
            Layout.fillWidth: true; spacing: 4
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                HoverHandler { id: targetHover }
                id: targetStatus
                Views.KleinToolTip {
                    visible: targetHover.hovered && targetStatus.truncated
                    text: targetStatus.text
                }
                objectName: pane.local ? "fileManagerUploadStatus" : "fileManagerDownloadStatus"
                elide: Text.ElideMiddle
                text: {
                    if (!dialog.compact && pane.busy && pane.entries.length) return qsTr("正在处理…")
                    const count = pane.selectedFilePaths.length
                    const path = pane.local ? dialog.remoteListing.path : dialog.localListing.path
                    if (dialog.compact) {
                        const target = path === undefined ? "…" : dialog.displayPath(path, !pane.local)
                        const destination = (pane.local ? qsTr("上传至被控端 · %1") : qsTr("下载至主控端 · %1")).arg(target)
                        if (path === "computer") return qsTr("%1（请选择目标文件夹）").arg(destination)
                        return pane.selected.length > count ? qsTr("不含文件夹 · %1").arg(destination) : destination
                    }
                    if (count && path === "computer")
                        return pane.local ? qsTr("请先在被控端打开目标文件夹") : qsTr("请先在主控端打开目标文件夹")
                    if (pane.listing.truncated) return qsTr("仅显示部分文件")
                    return pane.selected.length > count ? qsTr("仅传输文件，不含文件夹") : ""
                }
                color: Views.Theme.secondary
                font.pixelSize: Views.Theme.caption
            }
            Views.ViewButton {
                objectName: pane.local ? "fileManagerUpload" : "fileManagerDownload"
                id: transfer
                text: dialog.compact ? (pane.local ? qsTr("上传") : qsTr("下载"))
                    : pane.local ? qsTr("上传到被控端") : qsTr("下载到主控端")
                contentItem: RowLayout {
                    spacing: 5
                    UtilityIcon {
                        implicitWidth: 16; implicitHeight: 16
                        glyph: pane.local ? "upload" : "download"
                        ink: transfer.foreground
                    }
                    Views.PlainLabel { text: transfer.text; font: transfer.font; color: transfer.foreground }
                }
                horizontalPadding: 7
                primary: dialog.activeSide === pane.key
                enabled: dialog.available && !dialog.remotePending && !dialog.localPending && !dialog.promptOp &&
                    pane.selectedFilePaths.length > 0 && dialog.localListing.path !== undefined &&
                    dialog.remoteListing.path !== undefined &&
                    (pane.local ? dialog.remoteWritable : dialog.localListing.path !== "computer")
                onClicked: {
                    dialog.activeSide = pane.key
                    dialog.feedback = ""
                    if (pane.local)
                        dialog.bridge.uploadFilesV2(dialog.deviceId, pane.selectedFilePaths, dialog.remoteListing.path, dialog.conflictPolicy)
                    else
                        dialog.bridge.downloadFilesV2(dialog.deviceId, pane.selectedFilePaths, dialog.localListing.path, dialog.conflictPolicy)
                }
            }
        }
    }

    contentItem: ColumnLayout {
        spacing: dialog.compact ? 5 : 8

        RowLayout {
            Layout.fillWidth: true
            spacing: 8
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                text: dialog.deviceName ? qsTr("文件管理 · %1").arg(dialog.deviceName) : qsTr("文件管理")
                font.pixelSize: dialog.compact ? Views.Theme.body : Views.Theme.title
                font.weight: Font.DemiBold
            }
            Views.StatusBadge {
                text: dialog.available ? qsTr("已连接") : qsTr("不可用")
                tone: dialog.available ? "online" : "warning"
            }
            Views.KleinComboBox {
                id: policy
                objectName: "fileManagerConflictPolicy"
                Layout.preferredWidth: 126
                Accessible.name: qsTr("同名文件处理方式")
                valueRole: "value"
                model: [
                    { label: qsTr("重命名保留"), value: "rename" },
                    { label: qsTr("覆盖"), value: "overwrite" },
                    { label: qsTr("跳过"), value: "skip" }
                ]
            }
            Views.ViewButton {
                objectName: "closeFileManager"
                text: qsTr("关闭")
                onClicked: dialog.close()
            }
        }

        Rectangle {
            objectName: "fileManagerOfflineBanner"
            visible: !dialog.available
            Layout.fillWidth: true; implicitHeight: offlineText.implicitHeight + 14
            radius: Views.Theme.smallRadius
            color: Views.Theme.warningBg
            Views.PlainLabel {
                id: offlineText
                anchors.fill: parent; anchors.margins: 7
                verticalAlignment: Text.AlignVCenter
                text: qsTr("文件管理连接已断开，或当前没有文件权限。")
                color: Views.Theme.warningText
                font.pixelSize: Views.Theme.compact
            }
        }

        Views.KleinSegmented {
            visible: dialog.compact
            Layout.fillWidth: true
            enabled: !dialog.promptOp
            currentValue: dialog.activeSide
            model: [
                {objectName: "fileManagerLocalTab", label: qsTr("主控端"), value: "local"},
                {objectName: "fileManagerRemoteTab", label: qsTr("被控端"), value: "remote"}
            ]
            onChosen: side => {
                dialog.activeSide = side
                if (side === "local") localPane.forceActiveFocus()
                else remotePane.forceActiveFocus()
            }
        }

        RowLayout {
            Layout.fillWidth: true; Layout.fillHeight: true
            spacing: 12
            BrowserPane {
                id: localPane
                visible: !dialog.compact || dialog.activeSide === key
                local: true
                Layout.fillWidth: true; Layout.fillHeight: true; Layout.preferredWidth: 1
            }
            Rectangle { visible: !dialog.compact; Layout.fillHeight: true; implicitWidth: 1; color: Views.Theme.line }
            BrowserPane {
                id: remotePane
                visible: !dialog.compact || dialog.activeSide === key
                local: false
                Layout.fillWidth: true; Layout.fillHeight: true; Layout.preferredWidth: 1
            }
        }

        RowLayout {
            visible: dialog.promptOp === "rename" || dialog.promptOp === "mkdir"
            Layout.fillWidth: true; spacing: 6
            Views.PlainLabel {
                text: dialog.promptOp === "mkdir" ? qsTr("文件夹名称") : qsTr("新名称")
                font.pixelSize: Views.Theme.compact
            }
            Views.KleinField {
                id: promptField
                objectName: "fileManagerPromptField"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                Accessible.name: dialog.promptOp === "mkdir" ? qsTr("文件夹名称") : qsTr("新名称")
                onAccepted: dialog.finishPrompt()
            }
            Views.ViewButton {
                objectName: "fileManagerPromptCancel"
                text: qsTr("取消")
                onClicked: {
                    dialog.promptOp = ""
                    remotePane.refreshFocus()
                }
            }
            Views.ViewButton {
                objectName: "fileManagerPromptConfirm"
                text: dialog.promptOp === "mkdir" ? qsTr("新建") : qsTr("重命名")
                role: "primary"
                enabled: !!promptField.text.trim() && !/[\\/:]/.test(promptField.text)
                    && promptField.text !== "." && promptField.text !== ".."
                onClicked: dialog.finishPrompt()
            }
        }

        Views.PlainLabel {
            Layout.fillWidth: true
            visible: !!dialog.feedback
            text: dialog.feedback
            color: dialog.feedbackError ? Views.Theme.danger : Views.Theme.secondary
            font.pixelSize: Views.Theme.compact
        }

        Rectangle { Layout.fillWidth: true; implicitHeight: 1; color: Views.Theme.line }
        RowLayout {
            Layout.fillWidth: true
            Views.PlainLabel {
                Layout.fillWidth: true
                text: qsTr("传输队列")
                font.weight: Font.DemiBold
            }
            Views.ViewButton {
                objectName: "fileManagerClearTasks"
                text: qsTr("清空已完成")
                implicitHeight: Views.Theme.compactControlHeight
                role: "quiet"
                // Match pairedTransferV2.clearTasks. It filters the latest
                // snapshot under lock and never discards failed checkpoints.
                enabled: dialog.available && (dialog.status.tasks || []).some(task =>
                    ["complete", "skipped", "cancelled"].includes(dialog.queueState(task.state)))
                onClicked: dialog.bridge.clearFileManagerTasks(dialog.deviceId)
            }
        }

        ListView {
            id: queue
            objectName: "fileManagerQueue"
            Layout.bottomMargin: 4
            Layout.fillWidth: true
            Layout.preferredHeight: count ? Math.min(dialog.height < 540 ? 110 : 154, contentHeight) : 22
            Layout.minimumHeight: count ? 54 : 22
            spacing: Views.Theme.spaceSM
            clip: true
            model: queueModel
            boundsBehavior: Flickable.StopAtBounds
            ScrollBar.vertical: ScrollBar {}
            Views.PlainLabel {
                visible: queue.count === 0
                text: qsTr("暂无传输")
                color: Views.Theme.secondary
                font.pixelSize: Views.Theme.caption
            }

            delegate: Rectangle {
                id: task
                required property string transferId
                required property string direction
                required property string fileName
                required property string transferState
                required property real bytesTotal
                required property real bytesTransferred
                required property real bytesPerSecond
                required property string resolvedPath
                required property string transferError
                readonly property bool canPause: transferState === "running"
                readonly property bool preparing: transferState === "running" && direction === "download" && bytesTransferred === 0
                readonly property bool canResume: transferState === "paused" || transferState === "failed"
                readonly property bool canCancel: canPause || canResume || transferState === "queued"
                objectName: "fileManagerTask." + transferId

                width: queue.width - (queue.ScrollBar.vertical.visible ? 10 : 0)
                height: taskContent.implicitHeight + 2 * Views.Theme.spaceSM
                radius: Views.Theme.radius
                color: Views.Theme.inset
                border.color: transferState === "failed" ? Views.Theme.dangerBorder : Views.Theme.line
                ColumnLayout {
                    id: taskContent
                    anchors.fill: parent
                    anchors.margins: Views.Theme.spaceSM
                    spacing: Views.Theme.spaceXS
                    RowLayout {
                        Layout.fillWidth: true; spacing: dialog.compact ? 4 : 8
                        Views.StatusBadge {
                            text: task.direction === "upload" ? qsTr("上传") : qsTr("下载")
                        }
                        Views.PlainLabel {
                            id: file
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            text: task.resolvedPath || task.fileName
                            elide: Text.ElideMiddle
                            font.family: task.resolvedPath ? Views.Theme.monoFontFamily : Views.Theme.fontFamily
                            font.weight: Font.DemiBold
                            font.pixelSize: Views.Theme.compact
                            HoverHandler { id: fileHover }
                            Views.KleinToolTip {
                                visible: fileHover.hovered && (file.truncated || !!task.transferError || !!task.resolvedPath)
                                text: [task.fileName, task.resolvedPath, task.transferError].filter(Boolean).join("\n")
                            }
                        }
                        Views.StatusBadge {
                            objectName: "fileManagerTaskState." + task.transferId
                            text: task.preparing ? qsTr("准备中…") : dialog.taskState(task.transferState)
                            tone: task.transferState === "failed" ? "danger" : task.transferState === "complete" ? "online"
                                : task.canPause ? "brand" : task.transferState === "paused" ? "warning" : "neutral"
                        }
                        Views.ViewButton {
                            objectName: "fileManagerTaskToggle." + task.transferId
                            visible: task.canPause || task.canResume
                            enabled: dialog.available
                            implicitHeight: Views.Theme.compactControlHeight; horizontalPadding: 8
                            text: task.canPause ? qsTr("暂停") : qsTr("继续")
                            onClicked: dialog.bridge.fileManagerTaskAction(dialog.deviceId, task.transferId, task.canPause ? "pause" : "resume")
                        }
                        Views.ViewButton {
                            objectName: "fileManagerTaskCancel." + task.transferId
                            visible: task.canCancel
                            enabled: dialog.available
                            implicitHeight: Views.Theme.compactControlHeight; horizontalPadding: 8
                            text: task.transferState === "failed" ? qsTr("放弃传输") : qsTr("取消")
                            variant: task.transferState === "failed" ? "quiet-danger" : "secondary"
                            Accessible.description: task.transferState === "failed" ? qsTr("删除断点，无法继续此任务") : ""
                            onClicked: {
                                if (task.transferState === "failed") discardAlert.ask(task.transferId)
                                else dialog.bridge.fileManagerTaskAction(dialog.deviceId, task.transferId, "cancel")
                            }
                        }
                    }
                    RowLayout {
                        Layout.fillWidth: true; spacing: 5
                        Views.KleinProgress {
                            objectName: "fileManagerProgress." + task.transferId
                            Layout.fillWidth: true
                            enabled: task.canPause || task.transferState === "complete"
                            indeterminate: task.preparing
                            value: task.bytesTotal > 0 ? Math.min(1, task.bytesTransferred / task.bytesTotal)
                                : task.transferState === "complete" ? 1 : 0
                        }
                        Views.PlainLabel {
                            objectName: "fileManagerBytes." + task.transferId
                            textRole: "numeric"
                            text: Views.TransferFormat.size(task.bytesTransferred) + " / " + Views.TransferFormat.size(task.bytesTotal)
                            font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                        }
                        Views.PlainLabel {
                            visible: !!text
                            textRole: "numeric"
                            text: task.canPause && !task.preparing ? Views.TransferFormat.speed(task.bytesPerSecond) : ""
                            font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
                            horizontalAlignment: Text.AlignRight
                        }
                        Views.ViewButton {
                            id: errorDetails
                            objectName: "fileManagerTaskDetails." + task.transferId
                            visible: !!task.transferError
                            role: "quiet"
                            checkable: true
                            text: checked ? qsTr("收起详情") : qsTr("错误详情")
                            implicitHeight: Views.Theme.compactControlHeight
                            horizontalPadding: Views.Theme.spaceSM
                            onVisibleChanged: if (!visible) checked = false
                        }
                        Views.ViewButton {
                            objectName: "fileManagerCopyError." + task.transferId
                            visible: errorDetails.visible && errorDetails.checked
                            role: "quiet"
                            text: qsTr("复制错误")
                            implicitHeight: Views.Theme.compactControlHeight
                            horizontalPadding: Views.Theme.spaceSM
                            onClicked: {
                                errorText.selectAll()
                                errorText.copy()
                                errorText.deselect()
                            }
                        }
                    }
                    TextEdit {
                        id: errorText
                        objectName: "fileManagerTaskError." + task.transferId
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        visible: !!text && errorDetails.checked
                        readOnly: true
                        selectByMouse: true
                        textFormat: TextEdit.PlainText
                        wrapMode: TextEdit.Wrap
                        text: task.transferError
                        font.family: Views.Theme.fontFamily
                        font.pixelSize: Views.Theme.caption
                        color: Views.Theme.danger
                        selectionColor: Views.Theme.primary
                        selectedTextColor: Views.Theme.primaryText
                    }
                }
            }
        }
    }
}
