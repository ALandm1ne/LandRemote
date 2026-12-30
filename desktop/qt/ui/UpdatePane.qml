pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

ScrollView {
    id: pane
    objectName: "updatePane"
    required property var bridge
    required property var updateController
    required property bool saving
    required property bool generalDirty
    signal checkRequested()
    readonly property var info: bridge.update
    readonly property bool negotiated: !!info.updateNegotiated
    readonly property bool canProbe: negotiated && info.sourceProbeSupported
    readonly property bool canAutomate: negotiated && info.automationSupported && bridge.preferencesAvailable && !installing && !awaitingOutcome
    readonly property bool boundInstall: negotiated && info.boundInstallSupported && !!info.releaseId
    readonly property bool missingIdentity: negotiated && !boundInstall && !info.manualDownloadOnly
                                            && (phase === "available" || phase === "ready")
    readonly property string phase: info.state
    readonly property string maintenanceText: {
        switch (bridge.maintenancePhase) {
        case "": case "idle": return ""
        case "authorizing": return qsTr("正在等待管理员授权维护。")
        case "draining": return qsTr("维护前正在断开会话。")
        case "handoff_committed": return qsTr("维护已交给安装程序。")
        case "applying": return qsTr("正在安装系统服务更新。")
        case "reboot_required": return qsTr("维护尚未完成，需要重启 Windows。")
        case "recovery_failed": return qsTr("维护后服务未恢复，请联系管理员。")
        case "unknown": case "outcome_unknown": return qsTr("维护结果待核验。")
        case "maintenance": return qsTr("系统服务维护中。")
        default: return qsTr("系统服务维护中（%1）。").arg(bridge.maintenancePhase)
        }
    }
    readonly property bool downloading: phase === "downloading"
    readonly property bool awaitingOutcome: phase === "outcome_unknown"
    readonly property bool installing: ["authorizing", "draining", "launching", "applying"].includes(phase)
    readonly property bool active: downloading || phase === "checking" || installing || !!info.revalidating || !!info.checkingInBackground
    readonly property bool hasRelease: phase === "available" || downloading || phase === "ready" || installing || !!info.releaseUrl
    readonly property bool saveFirst: phase === "ready" && generalDirty && !dirty
    readonly property bool editable: bridge.preferencesAvailable && !bridge.busy && !saving && !active && !awaitingOutcome
    readonly property bool canInstall: visible && phase === "ready" && editable && !dirty && !generalDirty && !updateController.accessBlocked
                                       && !updateController.updateConfirmVisible && !updateController.preflightRequestId
                                       && (!negotiated || boundInstall)
    readonly property string blockReason: updateController.updateBlockReason
    property string automationRequestId: ""
    property var automationTarget: ({})
    property string automationError: ""
    property bool linkFailed: false
    property string savedRevision: ""
    property string savedSource: "github"
    property string source: "github"
    property string savedMirror
    property string savedRepo
    property alias sourceExpanded: sourceToggle.expanded
    property alias detailsExpanded: detailsToggle.expanded
    readonly property bool releaseAction: !dirty && (phase === "available" || phase === "ready")
    property bool clearTokenPending: false
    readonly property bool mirrorSelected: source === "mirror"
    readonly property bool githubSelected: source === "github"
    readonly property string mirrorHost: bridge.updateMirrorHost(mirror.text.trim() || info.defaultMirrorUrl)
    readonly property bool customMirror: !!mirror.text.trim() && normalizedMirror(mirror.text.trim()) !== normalizedMirror(info.defaultMirrorUrl)
    readonly property string sourceSummary: {
        if (source === "auto") return qsTr("自动（推荐）")
        if (githubSelected) return qsTr("GitHub · %1").arg(repo.text.trim() || qsTr("尚未配置"))
        return (customMirror ? qsTr("自定义镜像 · %1") : qsTr("官方镜像 · %1")).arg(mirrorHost || qsTr("尚未配置"))
    }
    readonly property bool dirty: source !== savedSource || mirror.text.trim() !== savedMirror
                                  || repo.text.trim() !== savedRepo || token.text.length > 0 || clearTokenPending
    readonly property var phases: ({
        idle: [qsTr("待检查"), "neutral"], checking: [qsTr("检查中"), "neutral"],
        up_to_date: [qsTr("已是最新"), "online"], available: [qsTr("有新版本"), "brand"],
        downloading: [qsTr("下载中"), "brand"], ready: [qsTr("可安装"), "online"],
        authorizing: [qsTr("等待授权"), "neutral", qsTr("等待授权，请在 Windows 提示中允许管理员权限。")],
        draining: [qsTr("正在断开会话"), "warning", qsTr("正在断开会话并恢复本机显示器…")],
        launching: [qsTr("正在重启以更新"), "brand", qsTr("正在重启以更新，更新完成后即可重新连接。")],
        applying: [qsTr("安装中"), "warning"], outcome_unknown: [qsTr("待核验"), "warning"],
        error: [qsTr("更新失败"), "danger"]
    })
    readonly property var status: phases[phase] || phases.idle
    clip: true
    contentWidth: availableWidth
    ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
    ScrollBar.vertical.policy: contentHeight > availableHeight ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
    ScrollBar.vertical.palette.mid: Views.Theme.muted
    ScrollBar.vertical.palette.dark: Views.Theme.secondary
    function version(value) { return value && !value.startsWith("v") ? "v" + value : value }
    function lastCheck(value) {
        const time = new Date(value)
        return isNaN(time.getTime()) ? value : Qt.formatDateTime(time, "yyyy-MM-dd HH:mm")
    }
    function normalizedMirror(url) {
        // The Go updater compares the host case-insensitively, but the manifest path exactly.
        return (url || "").replace(/^https:\/\/([^/]+)\//i, (_, host) =>
            "https://" + host.toLowerCase().replace(/:443$/, "") + "/")
    }
    function latency(probe) {
        if (!probe) return "—"
        switch (probe.state) {
        case "ok":
            const quality = {fast: qsTr("快"), normal: qsTr("一般"), slow: qsTr("较慢")}
            return qsTr("%1 ms · %2").arg(probe.latencyMs).arg(quality[probe.quality])
        case "failed": return qsTr("不可用")
        case "unsupported": return qsTr("暂不可测")
        case "probing": return qsTr("测速中…")
        default: return "—"
        }
    }
    // The switches submit immediately. Never reload a settings draft on their receipts.
    function setAutomation(change) {
        const target = Object.assign({}, automationTarget, change)
        automationRequestId = bridge.setUpdateAutomation(change)
        automationTarget = automationRequestId ? target : {}
        automationError = automationRequestId ? "" : qsTr("自动更新设置未保存，请重试。")
    }
    Connections {
        target: pane.bridge
        function onUpdateOperationReceipt(receipt) {
            if (receipt.operation !== "set-update-automation") return
            // Follow only our acknowledged writes, including a toggle superseded in the UI.
            // A poll or a disable applied on top of another instance's edit must not rebase a draft.
            if (receipt.previousConfigRevision === pane.savedRevision && receipt.configRevision)
                pane.savedRevision = receipt.configRevision
            if (receipt.requestId !== pane.automationRequestId) return
            pane.automationRequestId = ""
            pane.automationTarget = {}
            if (!receipt.persisted && receipt.status !== "pending")
                pane.automationError = receipt.reason || qsTr("自动更新设置未保存，请重试。")
        }
    }
    function installNotice(outcome) {
        switch (outcome) {
        case "installed": return qsTr("LandRemote 已成功更新。")
        case "reboot_required": return qsTr("请重启 Windows 以完成更新。")
        case "setup_failed": return qsTr("安装未完成，请检查权限和磁盘空间。")
        case "recovery_failed": return qsTr("主机服务恢复失败，请检查服务和远程连接。")
        default: return qsTr("无法确认上次更新结果，请重新核验。")
        }
    }
    onPhaseChanged: {
        linkFailed = false
        if (phase === "error") sourceExpanded = true
        detailsExpanded = phase === "downloading" || phase === "error"
    }
    // The first unnegotiated snapshot reports a resolved source, even for auto.
    onNegotiatedChanged: if (negotiated && !dirty && !saving) reset(true)
    // Refresh only on open, discard or acknowledgement, never on a poll.
    function reset(keepExpanded) {
        linkFailed = false
        savedRevision = info.configRevision || ""
        savedSource = info.source
        savedMirror = info.mirrorUrl
        savedRepo = info.repo
        source = savedSource
        mirror.text = savedMirror
        repo.text = savedRepo
        if (!keepExpanded) detailsExpanded = downloading || phase === "error"
        const configured = source === "auto" || (mirrorSelected ? !!savedMirror : !!savedRepo)
        if (!keepExpanded || !configured) sourceExpanded = !configured || phase === "error"
        clearSecret()
        clearTokenPending = false
    }
    function clearSecret() { token.text = "" }
    function save() {
        const mirrorUrl = mirror.text.trim()
        const repository = repo.text.trim()
        bridge.setUpdateConfig(source === savedSource ? null : source,
                               mirrorUrl === savedMirror ? null : mirrorUrl,
                               negotiated && repository === savedRepo ? null : repository,
                               token.text, clearTokenPending, savedRevision)
        clearSecret()
    }

    component Rule: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1; color: Views.Theme.line
    }
    component Caption: Views.PlainLabel {
        color: Views.Theme.secondary
        textRole: "caption"
    }
    component LatencyRow: RowLayout {
        id: latencyRow
        required property string endpoint
        required property string valueName
        required property var probe
        Layout.fillWidth: true
        Caption {
            Layout.fillWidth: true; Layout.minimumWidth: 0
            text: qsTr("%1 HTTPS 请求延迟").arg(latencyRow.endpoint)
            wrapMode: Text.Wrap; elide: Text.ElideNone
        }
        Caption {
            objectName: latencyRow.valueName
            font.family: Views.Theme.monoFontFamily
            text: pane.latency(latencyRow.probe)
        }
    }
    component Notice: Views.PlainLabel {
        id: notice
        property color fill: Views.Theme.warningBg
        Layout.fillWidth: true; Layout.minimumWidth: 0
        padding: 10
        font.pixelSize: Views.Theme.compact
        wrapMode: Text.Wrap; elide: Text.ElideNone
        color: Views.Theme.warningText
        background: Rectangle { radius: Views.Theme.radius; color: notice.fill }
    }
    ColumnLayout {
        width: Math.max(0, pane.availableWidth - (pane.effectiveScrollBarWidth > 0 ? pane.effectiveScrollBarWidth + 8 : 0))
        spacing: Views.Theme.spaceSM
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
                        text: qsTr("当前版本")
                    }
                }
                Views.StatusBadge { objectName: "updateState"; text: pane.status[0]; tone: pane.status[1] }
                Views.ViewButton {
                    objectName: "checkUpdateBtn"
                    text: pane.phase === "error" ? qsTr("重试") : qsTr("检查更新")
                    visible: !pane.active && !pane.awaitingOutcome && !pane.releaseAction
                    variant: "primary"
                    enabled: visible && pane.editable
                    onClicked: pane.checkRequested()
                }
                Views.ViewButton {
                    objectName: "downloadUpdateBtn"
                    text: pane.boundInstall && !pane.generalDirty ? qsTr("下载并安装") : qsTr("下载更新")
                    variant: "primary"
                    visible: pane.phase === "available" && !pane.dirty
                    enabled: visible && pane.editable && !pane.missingIdentity
                    onClicked: pane.updateController.startBoundDownloadAndInstall("pane")
                }
                Views.ViewButton {
                    objectName: "updateCancelButton"; text: qsTr("取消下载")
                    visible: pane.downloading
                    enabled: visible && pane.bridge.updateEnabled
                    onClicked: pane.updateController.cancelUpdateDownload()
                }
                Views.ViewButton {
                    objectName: "applyUpdateBtn"; text: qsTr("重启以更新")
                    variant: pane.saveFirst ? "secondary" : "primary"
                    visible: pane.phase === "ready" && !pane.dirty
                    enabled: pane.canInstall
                    onClicked: pane.updateController.requestBoundInstall("pane")
                }
            }
            Views.PlainLabel {
                objectName: "updateMessage"
                Layout.fillWidth: true; Layout.minimumWidth: 0; wrapMode: Text.Wrap
                visible: !!text; font.pixelSize: Views.Theme.compact; elide: Text.ElideNone
                text: !pane.bridge.updateEnabled ? pane.bridge.message
                    : pane.info.checkingInBackground ? qsTr("正在后台复查更新…")
                    : pane.blockReason ? pane.blockReason
                    : pane.awaitingOutcome ? ""
                    : pane.downloading && pane.info.progress >= 99 ? qsTr("正在校验安装包…")
                    : pane.status[2] ? pane.status[2]
                    : pane.phase === "error" ? pane.info.message || qsTr("更新未完成，请重试。")
                    : pane.dirty ? qsTr("检查更新时将先保存更新源。")
                    : pane.missingIdentity ? qsTr("无法确认更新包的版本标识，请切换到官方更新源后重新检查。")
                    : pane.saveFirst ? qsTr("安装前请先应用或放弃其他设置的改动。")
                    : pane.phase === "available" && pane.boundInstall && !pane.generalDirty
                        ? [pane.info.message, qsTr("下载并校验后将自动重启以更新。")].filter(Boolean).join(" · ")
                    : pane.info.message
                color: pane.phase === "error" ? Views.Theme.danger
                    : pane.blockReason || pane.missingIdentity ? Views.Theme.warningText : Views.Theme.secondary
            }
            Caption {
                objectName: "updateUacFreeNotice"
                Layout.fillWidth: true; Layout.minimumWidth: 0
                wrapMode: Text.Wrap; elide: Text.ElideNone
                // An actual authorization prompt takes precedence over an earlier eligibility snapshot.
                visible: pane.info.uacFreeEligible === true && !pane.installing && pane.bridge.maintenancePhase !== "authorizing"
                text: qsTr("将通过系统服务静默安装，无需管理员确认")
            }
            RowLayout {
                Layout.fillWidth: true; spacing: 12
                visible: pane.downloading
                Views.KleinProgress {
                    objectName: "updateProgress"
                    Layout.fillWidth: true; from: 0; to: 100; value: pane.info.progress
                    indeterminate: !pane.info.assetSize && !pane.info.progress
                }
                Views.PlainLabel {
                    visible: pane.info.assetSize > 0 || pane.info.progress > 0
                    Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                    font.family: Views.Theme.monoFontFamily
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
                        font.family: Views.Theme.monoFontFamily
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
                        // Reserve a constant gutter. Wrapping affects whether the
                        // scrollbar is visible, so its visibility cannot size the text.
                        width: Math.max(0, notesScroll.availableWidth - Views.Theme.spacingMd)
                        text: pane.info.summary || pane.info.releaseNotes || qsTr("此版本未提供更新说明。")
                        font.pixelSize: Views.Theme.compact; color: Views.Theme.secondary
                        wrapMode: Text.Wrap; elide: Text.ElideNone
                        onTextChanged: notesScroll.contentItem.contentY = 0
                    }
                }
                RowLayout {
                    visible: !!pane.info.releaseUrl
                    Layout.fillWidth: true; spacing: 8
                    Views.ViewButton {
                        objectName: "openReleaseNotesBtn"
                        text: qsTr("查看完整说明")
                        variant: "quiet"; horizontalPadding: 6
                        onClicked: pane.linkFailed = !pane.bridge.openUpdateRelease()
                    }
                    Caption {
                        objectName: "updateReleaseLinkError"
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        visible: pane.linkFailed
                        wrapMode: Text.Wrap; elide: Text.ElideNone
                        color: Views.Theme.danger
                        text: qsTr("无法打开版本说明，请检查更新源。")
                    }
                }
            }
        }
        Notice {
            objectName: "updateMaintenancePhase"
            visible: !!text
            text: pane.maintenanceText
        }
        Notice {
            objectName: "updateSecurityBanner"
            visible: pane.info.signatureVerified === true && pane.info.securityCritical === true
            color: Views.Theme.danger; fill: Views.Theme.dangerBg
            text: qsTr("此版本包含重要安全修复，建议尽快更新。")
        }
        RowLayout {
            Layout.fillWidth: true; spacing: 8
            visible: !!pane.info.installOutcome || !!pane.info.installNotice || pane.awaitingOutcome
            Notice {
                objectName: "updateInstallNotice"
                readonly property bool installed: pane.info.installOutcome === "installed"
                color: installed ? Views.Theme.onlineText : Views.Theme.warningText
                fill: installed ? Views.Theme.onlineBg : Views.Theme.warningBg
                text: pane.info.installNotice || pane.installNotice(pane.info.installOutcome)
            }
            Views.ViewButton {
                objectName: "recheckInstallBtn"
                visible: pane.info.installOutcome === "unknown" || pane.awaitingOutcome
                enabled: pane.bridge.updateEnabled && !pane.bridge.busy && !pane.saving && !pane.active
                text: qsTr("重新核验")
                onClicked: {
                    pane.updateController.clearUpdateIntent()
                    pane.bridge.checkUpdate()
                }
            }
        }
        Views.KleinDisclosure {
            id: detailsToggle
            objectName: "updateDetailsToggle"
            text: qsTr("详细信息")
            detail: pane.canProbe ? qsTr("下载与更新源测速") : qsTr("下载与检查记录")
        }
        Views.KleinGroup {
            visible: pane.detailsExpanded
            verticalPadding: Views.Theme.spaceMD
            rowSpacing: Views.Theme.spaceSM
            RowLayout {
                Layout.fillWidth: true
                Caption { text: qsTr("上次检查") }
                Caption {
                    Layout.fillWidth: true
                    text: pane.info.checkedAt ? pane.lastCheck(pane.info.checkedAt) : qsTr("暂无记录")
                    font.family: Views.Theme.monoFontFamily
                }
                Views.ViewButton {
                    objectName: "checkAgainBtn"
                    visible: pane.releaseAction
                    enabled: pane.editable
                    text: qsTr("重新检查")
                    onClicked: pane.checkRequested()
                }
            }
            RowLayout {
                visible: pane.hasRelease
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
                    text: (pane.downloading ? Views.TransferFormat.size(pane.info.downloadedBytes) + " / " : "") + Views.TransferFormat.size(pane.info.assetSize)
                }
                Caption {
                    objectName: "updateSpeed"
                    font.family: Views.Theme.monoFontFamily
                    visible: pane.downloading && pane.info.bytesPerSecond > 0
                    Layout.preferredWidth: 96; horizontalAlignment: Text.AlignRight
                    text: Views.TransferFormat.speed(pane.info.bytesPerSecond)
                }
                Views.StatusBadge {
                    objectName: "updateWorkers"; tone: "brand"
                    visible: pane.downloading && pane.info.downloadMode === "parallel" && pane.info.activeWorkers > 1
                    text: qsTr("%1 线程").arg(pane.info.activeWorkers)
                }
            }
            Rule { visible: pane.canProbe && pane.hasRelease }
            RowLayout {
                Layout.fillWidth: true; spacing: 8
                visible: pane.canProbe
                ColumnLayout {
                    Layout.fillWidth: true; spacing: 5
                    LatencyRow {
                        endpoint: qsTr("官方镜像")
                        valueName: "updateMirrorLatency"
                        probe: pane.info.mirrorProbe
                    }
                    LatencyRow {
                        endpoint: "GitHub"
                        valueName: "updateGitHubLatency"
                        probe: pane.info.githubProbe
                    }
                }
                Views.ViewButton {
                    objectName: "probeUpdateSourcesBtn"
                    Layout.leftMargin: 12
                    enabled: pane.canProbe && pane.bridge.preferencesAvailable && !pane.installing
                        && pane.info.mirrorProbe.state !== "probing" && pane.info.githubProbe.state !== "probing"
                    text: qsTr("重新测速")
                    onClicked: pane.bridge.probeUpdateSources(true)
                }
            }
        }
        Views.KleinGroup {
            title: pane.negotiated && pane.info.automationSupported ? qsTr("自动更新 · 更改立即生效") : qsTr("自动更新")
            Views.KleinSwitch {
                id: autoCheck
                objectName: "autoCheckSwitch"; text: qsTr("自动检查更新")
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                trailingIndicator: true
                checked: pane.automationTarget.autoCheck ?? !!pane.info.autoCheck
                enabled: pane.canAutomate
                onToggled: pane.setAutomation({autoCheck: checked})
            }
            Rule {}
            Views.KleinSwitch {
                objectName: "autoDownloadSwitch"; text: qsTr("自动下载更新")
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                trailingIndicator: true
                checked: pane.automationTarget.autoDownload ?? !!pane.info.autoDownload
                enabled: pane.canAutomate && autoCheck.checked
                onToggled: pane.setAutomation({autoDownload: checked})
            }
            Caption {
                objectName: "updateAutomationStatus"
                Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.bottomMargin: 6
                visible: !!text
                wrapMode: Text.Wrap; elide: Text.ElideNone
                color: pane.automationError || (pane.canAutomate && !pane.info.configValid)
                    ? Views.Theme.danger : Views.Theme.secondary
                text: {
                    const info = pane.info
                    if (!pane.negotiated || !info.automationSupported) return qsTr("当前版本仅支持手动更新。")
                    if (pane.automationRequestId) return qsTr("正在保存自动更新设置…")
                    if (pane.automationError) return pane.automationError
                    if (!info.configValid) return qsTr("自动更新设置未保存，请重新配置更新源。")
                    if (info.automationPending) return qsTr("正在等待后台更新任务停止…")
                    if (info.autoCheck && !info.autoCheckEffective)
                        return qsTr("当前更新源无法自动更新，请使用官方镜像或官方 GitHub 仓库。")
                    if (info.autoCheck && info.autoDownload && !info.autoDownloadEffective)
                        return qsTr("当前无法自动下载，请手动下载更新。")
                    // A valid first-run configuration has no file until the first save.
                    return info.automationPersisted ? "" : qsTr("正在使用默认设置，尚未保存个人偏好。")
                }
            }
        }
        Views.KleinDisclosure {
            id: sourceToggle
            objectName: "updateSourceToggle"
            text: qsTr("更新源")
            detailObjectName: "updateSourceSummary"
            detail: pane.clearTokenPending ? qsTr("将在保存后清除令牌") : pane.sourceSummary
        }
        Views.KleinGroup {
            visible: pane.sourceExpanded
            verticalPadding: Views.Theme.spaceMD
            rowSpacing: Views.Theme.spaceSM
            Views.KleinSegmented {
                Accessible.name: qsTr("更新源")
                enabled: pane.editable
                Layout.fillWidth: true
                currentValue: pane.source
                model: (pane.negotiated ? [
                    {objectName: "updateAutoChoice", label: qsTr("自动（推荐）"), value: "auto"}
                ] : []).concat([
                    {objectName: "updateMirrorChoice", label: qsTr("官方镜像"), value: "mirror"},
                    {objectName: "updateGitHubChoice", label: qsTr("GitHub"), value: "github"}
                ])
                onChosen: value => pane.source = value
            }
            RowLayout {
                visible: pane.mirrorSelected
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
            RowLayout {
                visible: pane.githubSelected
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
                visible: pane.githubSelected
                Layout.fillWidth: true; spacing: 12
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
            Caption {
                Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.bottomMargin: 4
                visible: pane.negotiated && pane.source !== "auto"
                wrapMode: Text.Wrap; elide: Text.ElideNone
                text: qsTr("使用自定义镜像或非官方 GitHub 仓库时，仅支持手动检查和下载。")
            }
        }
    }
}
