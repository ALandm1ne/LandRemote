pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

ScrollView {
    id: pane
    objectName: "updatePane"
    required property var bridge
    required property bool saving
    required property bool generalDirty
    signal checkRequested()
    readonly property var info: bridge.update
    readonly property string phase: info.state
    readonly property bool downloading: phase === "downloading"
    readonly property bool installing: ["authorizing", "draining", "launching", "applying"].includes(phase)
    readonly property bool active: downloading || phase === "checking" || installing
    readonly property bool hasRelease: phase === "available" || downloading || phase === "ready" || installing
    readonly property bool saveFirst: phase === "ready" && generalDirty && !dirty
    readonly property bool editable: bridge.preferencesAvailable && !bridge.busy && !saving && !active
    readonly property bool canInstall: visible && phase === "ready" && bridge.preferencesAvailable
                                       && !saving && !dirty && !generalDirty
    readonly property bool confirming: confirm.visible
    readonly property bool bridgeBusy: bridge.busy
    property bool installAfterDownload: false
    property bool preflightRequested: false
    property string blockReason: ""
    property string savedSource: "github"
    property string source: "github"
    property string savedMirror
    property string savedRepo
    property bool sourceExpanded: false
    property bool clearTokenPending: false
    readonly property bool mirrorSelected: source === "mirror"
    readonly property string mirrorHost: bridge.updateMirrorHost(mirror.text.trim() || info.defaultMirrorUrl)
    readonly property bool dirty: source !== savedSource || mirror.text.trim() !== savedMirror
                                  || repo.text.trim() !== savedRepo || token.text.length > 0 || clearTokenPending
    readonly property var phases: ({
        idle: [qsTr("待检查"), "neutral"], checking: [qsTr("检查中"), "warning"],
        up_to_date: [qsTr("已是最新"), "online"], available: [qsTr("有新版本"), "brand"],
        downloading: [qsTr("下载中"), "brand"], ready: [qsTr("可安装"), "online"],
        authorizing: [qsTr("等待授权"), "warning", qsTr("等待授权，请在 Windows 提示中允许管理员权限。")],
        draining: [qsTr("正在断开会话"), "warning", qsTr("正在断开会话并恢复本机显示器…")],
        launching: [qsTr("正在重启安装"), "brand", qsTr("正在重启安装，更新完成后即可重新连接。")],
        applying: [qsTr("安装中"), "warning"], error: [qsTr("更新失败"), "danger"]
    })
    readonly property var status: phases[phase] || phases.idle
    clip: true
    contentWidth: availableWidth
    function version(value) { return value && !value.startsWith("v") ? "v" + value : value }
    function lastCheck(value) {
        const time = new Date(value)
        return isNaN(time.getTime()) ? value : Qt.formatDateTime(time, "yyyy-MM-dd HH:mm")
    }
    function size(bytes) {
        if (bytes >= 1048576) return (bytes / 1048576).toFixed(1) + " MB"
        if (bytes >= 1024) return Math.round(bytes / 1024) + " KB"
        return Math.round(bytes) + " B"
    }
    function requestInstall() {
        pane.blockReason = ""
        pane.preflightRequested = true
        pane.bridge.prepareUpdate()
    }
    function maybeAutoInstall() {
        if (!pane.installAfterDownload || pane.phase !== "ready") return
        if (pane.bridge.busy || pane.saving) return
        pane.installAfterDownload = false
        if (pane.canInstall && !pane.confirming && !pane.preflightRequested)
            pane.requestInstall()
    }
    onVisibleChanged: if (!visible) installAfterDownload = false
    onPhaseChanged: {
        if (phase === "error") sourceExpanded = true
        if (phase === "error" || phase === "idle" || phase === "up_to_date")
            installAfterDownload = false
        // Let canInstall and saveFirst settle before consuming the download intent.
        if (phase === "ready" && installAfterDownload) Qt.callLater(pane.maybeAutoInstall)
    }
    onSavingChanged: if (!saving && installAfterDownload && phase === "ready") Qt.callLater(pane.maybeAutoInstall)
    onBridgeBusyChanged: if (!bridgeBusy && installAfterDownload && phase === "ready") Qt.callLater(pane.maybeAutoInstall)
    // Abandon the request if the user leaves this pane before the reply arrives.
    function dismissPreflight() {
        preflightRequested = false
        blockReason = ""
        if (confirm.visible) confirm.close()
    }
    onCanInstallChanged: if (!canInstall) dismissPreflight()
    Connections {
        target: pane.bridge
        function onUpdatePreflightReady(preflight) {
            if (!pane.preflightRequested || !pane.canInstall) return
            pane.preflightRequested = false
            if (preflight.blocked) {
                pane.blockReason = preflight.blockReason || qsTr("无法安全断开当前远程会话，请稍后重试。")
            } else if (preflight.needsConfirmation) {
                confirm.summary = preflight.sessionSummary || qsTr("当前存在活动远程会话")
                confirm.open()
            } else {
                pane.bridge.applyUpdate(false)
            }
        }
    }
    // Refresh only on open, discard or acknowledgement, never on a poll.
    function reset(keepExpanded) {
        installAfterDownload = false
        dismissPreflight()
        savedSource = info.source
        savedMirror = info.mirrorUrl
        savedRepo = info.repo
        source = savedSource
        mirror.text = savedMirror
        repo.text = savedRepo
        const configured = mirrorSelected ? !!savedMirror : !!savedRepo
        if (!keepExpanded || !configured) sourceExpanded = !configured || phase === "error"
        clearSecret()
        clearTokenPending = false
    }
    function clearSecret() { token.text = "" }
    function save() {
        const mirrorUrl = mirror.text.trim()
        bridge.setUpdateConfig(source === savedSource ? null : source,
                               mirrorUrl === savedMirror ? null : mirrorUrl,
                               repo.text.trim(), token.text, clearTokenPending)
        clearSecret()
    }

    component Rule: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1; color: Views.Theme.line
    }
    component Caption: Views.PlainLabel {
        color: Views.Theme.secondary
        font.pixelSize: Views.Theme.caption
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: 10
        Views.KleinGroup {
            verticalPadding: 12
            rowSpacing: 8
            RowLayout {
                Layout.fillWidth: true
                spacing: 10
                ColumnLayout {
                    Layout.fillWidth: true; Layout.minimumWidth: 0; spacing: 3
                    Views.PlainLabel {
                        objectName: "updateVersion"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.pixelSize: Views.Theme.title; font.weight: Font.DemiBold
                        font.family: Views.Theme.monoFontFamily
                        text: pane.version(pane.bridge.appVersion) + (pane.bridge.appCommit ? " · " + pane.bridge.appCommit : "")
                    }
                    Caption {
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        text: pane.info.checkedAt ? qsTr("上次检查  %1").arg(pane.lastCheck(pane.info.checkedAt)) : qsTr("当前版本")
                    }
                }
                Views.StatusBadge { objectName: "updateState"; text: pane.status[0]; tone: pane.status[1] }
                Views.ViewButton {
                    objectName: "checkUpdateBtn"
                    text: pane.phase === "error" ? qsTr("重试") : qsTr("检查更新")
                    visible: !pane.active
                    variant: pane.hasRelease && !pane.dirty ? "quiet" : "primary"
                    enabled: visible && pane.editable
                    onClicked: pane.checkRequested()
                }
                Views.ViewButton {
                    objectName: "downloadUpdateBtn"; text: qsTr("下载并安装")
                    variant: "primary"
                    visible: pane.phase === "available" && !pane.dirty
                    enabled: visible && pane.editable
                    onClicked: {
                        pane.blockReason = ""
                        pane.installAfterDownload = true
                        pane.bridge.downloadUpdate()
                    }
                }
                Views.ViewButton {
                    objectName: "updateCancelButton"; text: qsTr("取消下载")
                    visible: pane.downloading
                    enabled: visible && pane.bridge.updateEnabled && !pane.bridge.busy && !pane.saving
                    onClicked: {
                        pane.installAfterDownload = false
                        pane.bridge.cancelUpdate()
                    }
                }
                Views.ViewButton {
                    id: install
                    objectName: "applyUpdateBtn"; text: qsTr("重启以安装")
                    variant: pane.saveFirst ? "secondary" : "primary"
                    visible: pane.phase === "ready" && !pane.dirty
                    enabled: pane.canInstall && !pane.bridge.busy && !pane.confirming
                    onClicked: pane.requestInstall()
                }
            }
            Views.PlainLabel {
                objectName: "updateMessage"
                Layout.fillWidth: true; Layout.minimumWidth: 0; wrapMode: Text.Wrap
                visible: !!text; font.pixelSize: Views.Theme.compact; elide: Text.ElideNone
                text: !pane.bridge.updateEnabled ? pane.bridge.message
                    : pane.blockReason ? pane.blockReason
                    : pane.downloading && pane.info.progress >= 99 ? qsTr("正在校验安装包…")
                    : pane.status[2] ? pane.status[2]
                    : pane.phase === "error" ? pane.info.message || qsTr("更新未完成，请重试。")
                    : pane.dirty ? qsTr("检查更新时将先保存更新源。")
                    : pane.saveFirst ? qsTr("安装前请先应用或放弃其他设置的改动。")
                    : pane.phase === "available" ? [pane.info.message, qsTr("下载并校验后将自动重启安装。")].filter(Boolean).join(" · ")
                    : pane.info.message
                color: pane.blockReason || pane.phase === "error" ? Views.Theme.danger : Views.Theme.secondary
            }
            RowLayout {
                Layout.fillWidth: true; spacing: 12
                visible: pane.downloading
                Views.KleinProgress {
                    objectName: "updateProgress"
                    Layout.fillWidth: true; from: 0; to: 100; value: pane.info.progress
                }
                Views.PlainLabel {
                    Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                    font.pixelSize: Views.Theme.compact; font.weight: Font.DemiBold
                    text: pane.info.progress + "%"
                }
            }
            Rule { visible: pane.hasRelease }
            ColumnLayout {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                spacing: 8; visible: pane.hasRelease
                RowLayout {
                    Layout.fillWidth: true; spacing: 10
                    Views.PlainLabel {
                        font.weight: Font.DemiBold
                        Layout.maximumWidth: parent.width * 0.45
                        text: pane.version(pane.info.latestVersion)
                    }
                    Views.PlainLabel {
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        text: pane.info.releaseName
                    }
                }
                ScrollView {
                    id: notesScroll
                    Layout.fillWidth: true
                    Layout.preferredHeight: Math.min(82, notes.implicitHeight)
                    contentWidth: availableWidth
                    clip: true
                    Views.PlainLabel {
                        id: notes; objectName: "releaseNotes"
                        width: notesScroll.availableWidth - notesScroll.effectiveScrollBarWidth
                        text: pane.info.releaseNotes || qsTr("此版本未提供更新说明。")
                        font.pixelSize: Views.Theme.compact; color: Views.Theme.secondary
                        wrapMode: Text.Wrap; elide: Text.ElideNone
                        onTextChanged: notesScroll.contentItem.contentY = 0
                    }
                }
                RowLayout {
                    Layout.fillWidth: true; spacing: 12
                    Caption {
                        visible: !pane.downloading
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        elide: Text.ElideMiddle
                        text: pane.info.assetName
                    }
                    Caption {
                        objectName: "updateSize"
                        font.family: Views.Theme.monoFontFamily
                        Layout.fillWidth: pane.downloading; Layout.minimumWidth: 0
                        text: (pane.downloading ? pane.size(pane.info.downloadedBytes) + " / " : "") + pane.size(pane.info.assetSize)
                    }
                    Caption {
                        objectName: "updateSpeed"
                        font.family: Views.Theme.monoFontFamily
                        visible: pane.downloading && pane.info.bytesPerSecond > 0
                        Layout.preferredWidth: 96; horizontalAlignment: Text.AlignRight
                        text: pane.size(pane.info.bytesPerSecond) + "/s"
                    }
                    Views.StatusBadge {
                        objectName: "updateWorkers"; tone: "brand"
                        visible: pane.downloading && pane.info.downloadMode === "parallel" && pane.info.activeWorkers > 1
                        text: qsTr("%1 线程").arg(pane.info.activeWorkers)
                    }
                }
            }
        }
        Views.KleinGroup {
            verticalPadding: 8
            rowSpacing: 6
            Views.ViewButton {
                id: sourceToggle
                objectName: "updateSourceToggle"
                Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.preferredHeight: 36
                variant: "quiet"; horizontalPadding: 6
                text: qsTr("更新源")
                Accessible.description: pane.sourceExpanded ? qsTr("收起更新源设置") : qsTr("展开更新源设置")
                onClicked: pane.sourceExpanded = !pane.sourceExpanded
                contentItem: RowLayout {
                    spacing: 8
                    Views.PlainLabel { text: sourceToggle.text }
                    Views.PlainLabel {
                        objectName: "updateSourceSummary"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        font.pixelSize: Views.Theme.compact; color: Views.Theme.secondary
                        text: pane.mirrorSelected ? qsTr("官方镜像 · %1").arg(pane.mirrorHost || qsTr("尚未配置"))
                            : qsTr("GitHub · %1").arg(repo.text.trim() || qsTr("尚未配置"))
                        elide: Text.ElideMiddle
                    }
                    Caption {
                        visible: !pane.mirrorSelected && pane.clearTokenPending
                        text: qsTr("将在保存后清除令牌")
                        color: Views.Theme.warningText
                    }
                    UtilityIcon {
                        glyph: pane.sourceExpanded ? "chevronDown" : "chevronRight"
                        ink: sourceToggle.foreground
                    }
                }
            }
            Views.KleinSegmented {
                visible: pane.sourceExpanded
                enabled: pane.editable
                Layout.fillWidth: true
                currentValue: pane.mirrorSelected ? "mirror" : "github"
                model: [
                    {objectName: "updateMirrorChoice", label: qsTr("官方镜像"), value: "mirror"},
                    {objectName: "updateGitHubChoice", label: qsTr("GitHub"), value: "github"}
                ]
                onChosen: value => pane.source = value
            }
            ColumnLayout {
                visible: pane.sourceExpanded && pane.mirrorSelected
                Layout.fillWidth: true; Layout.bottomMargin: 10; spacing: 4
                RowLayout {
                    Layout.fillWidth: true; spacing: 12
                    Views.PlainLabel { text: qsTr("镜像地址") }
                    Views.KleinField {
                        id: mirror; objectName: "updateMirrorInput"
                        font.family: Views.Theme.monoFontFamily
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        enabled: pane.editable
                        Accessible.name: qsTr("镜像地址")
                        placeholderText: "https://updates.example.com/latest.json"
                        maximumLength: 512
                    }
                }
                Caption {
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    wrapMode: Text.Wrap; elide: Text.ElideNone
                    text: qsTr("直连免代理，下载前严格校验 SHA-256")
                }
            }
            RowLayout {
                visible: pane.sourceExpanded && !pane.mirrorSelected
                Layout.fillWidth: true; spacing: 12
                Views.PlainLabel { text: qsTr("仓库"); Layout.preferredWidth: 40 }
                Views.KleinField {
                    id: repo; objectName: "updateRepoInput"
                    font.family: Views.Theme.monoFontFamily
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    enabled: pane.editable
                    Accessible.name: qsTr("GitHub 仓库")
                    placeholderText: "owner/repo"; maximumLength: 256
                }
            }
            RowLayout {
                visible: pane.sourceExpanded && !pane.mirrorSelected
                Layout.fillWidth: true; Layout.bottomMargin: 10; spacing: 12
                Views.PlainLabel { text: qsTr("令牌"); Layout.preferredWidth: 40 }
                Views.KleinField {
                    id: token; objectName: "updateTokenInput"
                    Layout.fillWidth: true; Layout.minimumWidth: 0
                    Accessible.name: qsTr("私有仓库令牌")
                    enabled: pane.editable && !pane.clearTokenPending
                    placeholderText: pane.clearTokenPending ? "" : pane.info.hasToken
                        ? qsTr("已保存令牌（留空保持不变）") : qsTr("可选，仅私有仓库需要")
                    echoMode: TextInput.Password; passwordMaskDelay: 0
                    maximumLength: 4096
                    inputMethodHints: Qt.ImhHiddenText | Qt.ImhSensitiveData | Qt.ImhNoPredictiveText
                }
                Views.ViewButton {
                    objectName: "clearUpdateTokenBtn"
                    text: pane.clearTokenPending ? qsTr("撤销清除") : qsTr("清除令牌")
                    variant: pane.clearTokenPending ? "secondary" : "danger"
                    visible: pane.info.hasToken || pane.clearTokenPending
                    enabled: pane.editable
                    onClicked: {
                        token.text = ""
                        pane.clearTokenPending = !pane.clearTokenPending
                    }
                }
            }
        }
    }
    Views.KleinDialog {
        id: confirm
        objectName: "updateConfirmDialog"
        property string summary
        width: Math.min(460, pane.width)
        title: qsTr("安装更新并断开远程连接？")
        closePolicy: Popup.CloseOnEscape
        onClosed: {
            summary = ""
            if (install.visible && install.enabled) install.forceActiveFocus()
        }
        contentItem: ColumnLayout {
            spacing: 14
            Views.PlainLabel {
                objectName: "updateSessionSummary"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.Wrap; color: Views.Theme.warningText; font.bold: true
                text: confirm.summary
            }
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.Wrap; elide: Text.ElideNone; lineHeight: 1.3
                color: Views.Theme.secondary
                text: qsTr("点击「继续安装」后，将先请求 Windows 管理员授权；授权通过后会自动断开当前远程连接、恢复本机显示器并重启 LandRemote 与系统服务。如果你正在远程操作本机，请在断开前完成管理员授权，更新完成后稍等片刻即可重新连接。")
            }
            Rule {}
            RowLayout {
                Layout.fillWidth: true; spacing: 10
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "updateConfirmCancelButton"; text: qsTr("取消")
                    Layout.preferredWidth: 86
                    onClicked: confirm.close()
                }
                Views.ViewButton {
                    objectName: "updateConfirmProceedButton"; text: qsTr("继续安装"); variant: "primary"
                    enabled: confirm.visible && pane.canInstall && !pane.bridge.busy
                    onClicked: {
                        confirm.close()
                        pane.bridge.applyUpdate(true)
                    }
                }
            }
        }
    }
}
