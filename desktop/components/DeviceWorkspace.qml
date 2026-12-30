pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../qt/ui" as Icons
Pane {
    id: page

    // Snapshots come from the shell. Selecting a row never starts a connection.
    property var devices: []
    property string selectedId: ""
    property string viewerDeviceId: ""
    property string viewerMode: ""
    property var activeViewerIds: []
    property var viewerModes: ({})
    property Component sidebarFooter: null
    property Component canvasFooter: null
    property Component managedContent: null
    property bool actionsEnabled: true
    property bool settingsEnabled: true
    property bool updateAvailable: false
    property Component assistanceContent: null
    property Component hostGroupContent: null
    readonly property Item hostGroupItem: hostGroupLoader.item as Item
    property bool showingHostGroup: false
    onShowingHostGroupChanged: if (showingHostGroup) {
        showingAssistance = false
        hostGroupLoader.active = true
    }
    readonly property Item assistanceItem: assistanceLoader.item as Item
    property bool assistanceEnabled: !managedContent
    property bool showingAssistance: false
    onAssistanceEnabledChanged: if (!assistanceEnabled) {
        showingAssistance = false
        assistanceLoader.active = false
    }
    onShowingAssistanceChanged: if (showingAssistance) {
        showingHostGroup = false
        // Create the form on first use, then keep edits across page switches.
        assistanceLoader.active = true
        assistanceOpened()
    }
    signal assistanceOpened()
    property bool refreshEnabled: actionsEnabled
    property bool refreshing: false
    signal refreshRequested()
    signal pairRequested()
    signal settingsRequested()
    signal selectionRequested(string deviceId)
    signal startRequested(string deviceId)
    signal readOnlyRequested(string deviceId)
    signal revealViewerRequested(string deviceId)
    signal clipboardRequested(bool value)
    signal fileTransferRequested(bool value)
    signal superScreenRequested(bool value)
    signal mediaRequested()
    signal sendFilesRequested()
    signal fileManagerRequested()
    signal unpairRequested(string deviceId, string deviceName)

    readonly property int selectedIndex: selectedId && devices
        ? devices.findIndex(row => row && row.deviceId === selectedId) : -1
    readonly property var device: selectedIndex >= 0 ? devices[selectedIndex] : null
    readonly property string phase: device ? phaseFor(device) : "unknown"
    readonly property bool viewerLimitReached: phase === "waiting"
        && (Array.isArray(activeViewerIds) ? activeViewerIds.length : Object.keys(activeViewerIds).length) >= 4
    readonly property var prefs: device && device.mediaPrefs ? device.mediaPrefs : ({})
    readonly property bool horizontalList: availableWidth < 720
    readonly property int gutter: pane.width < 400 ? 14 : pane.width < 720 ? 24 : 28
    property int sidebarWidth: 204

    // Coalesce the list and capability changes from a single snapshot. The shell
    // remains the source of truth for every action, including the first selection.
    function ensureSelection() {
        if (managedContent || device) return
        const first = devices && devices.length ? devices[0].deviceId : ""
        if (first !== selectedId) selectionRequested(first)
    }
    onDevicesChanged: Qt.callLater(ensureSelection)
    onManagedContentChanged: Qt.callLater(ensureSelection)
    onSelectedIdChanged: {
        if (!selectedId) Qt.callLater(ensureSelection)
    }

    function hasViewer(id) {
        return !!id && (id === viewerDeviceId || (Array.isArray(activeViewerIds)
            ? activeViewerIds.includes(id) : !!activeViewerIds[id]))
    }
    function phaseFor(row) {
        if (modeFor(row) === "closing") return "closing"
        return hasViewer(row.deviceId) ? "connected" : row.phase || "unknown"
    }
    function modeFor(row) {
        return viewerModes[row.deviceId] || (row.deviceId === viewerDeviceId ? viewerMode : "")
    }
    function phaseName(row) {
        switch (phaseFor(row)) {
        case "offline": return qsTr("离线")
        case "waiting": return qsTr("等待就绪")
        case "blocked": return qsTr("连接受阻")
        case "failed": case "error": return qsTr("连接失败")
        case "connecting": return qsTr("正在连接")
        case "closing": return qsTr("正在关闭")
        case "reconnecting": return qsTr("重连中")
        case "ready": return qsTr("在线就绪")
        case "connected":
            switch (modeFor(row)) {
            case "reconnecting": return qsTr("重连中")
            case "control": return qsTr("控制中")
            case "readOnly": return qsTr("只读观察")
            }
            return qsTr("已连接")
        default: return qsTr("状态未知")
        }
    }
    function phaseTone(row) {
        const state = phaseFor(row)
        if (state === "failed" || state === "error") return "danger"
        if (state === "blocked" || state === "reconnecting" || (state === "connected" && modeFor(row) === "reconnecting"))
            return "warning"
        return state === "ready" || state === "connected" ? "online" : "neutral"
    }
    function resolution(w, h) {
        return Number.isSafeInteger(w) && w > 0 && Number.isSafeInteger(h) && h > 0
                ? w + " × " + h : ""
    }
    readonly property string metadata: device
        ? [resolution(device.pixelWidth, device.pixelHeight), (device.detail || "").trim()].filter(Boolean).join(" · ") : ""
    function connectionSummary(row, now) {
        const timestamp = row?.lastConnectedAt
        if (!Number.isFinite(timestamp) || timestamp <= 0) return ""
        // Device snapshots may use Unix seconds or milliseconds.
        const date = new Date(timestamp < 1e11 ? timestamp * 1000 : timestamp)
        if (!Number.isFinite(date.getTime())) return ""
        const minutes = Math.floor((now - date.getTime()) / 60000)
        const age = minutes < 1 ? qsTr("刚刚")
            : minutes < 60 ? qsTr("%1 分钟前").arg(minutes)
            : minutes < 1440 ? qsTr("%1 小时前").arg(Math.floor(minutes / 60))
            : minutes < 10080 ? qsTr("%1 天前").arg(Math.floor(minutes / 1440))
            : Qt.formatDate(date, "yyyy-MM-dd")
        const parts = [qsTr("上次连接"), age]
        const route = typeof row.lastRoute === "string" ? row.lastRoute.trim() : ""
        switch (route.toLowerCase()) {
        case "lan": parts.push(qsTr("局域网")); break
        case "direct": case "p2p": parts.push(qsTr("直连")); break
        case "signal": parts.push(qsTr("信令")); break
        case "turn": case "relay": parts.push(qsTr("中继")); break
        case "ipv6": parts.push("IPv6"); break
        case "mesh": parts.push("Mesh"); break
        default: if (route && route !== "unknown") parts.push(route)
        }
        if (Number.isFinite(row.lastRttMs) && row.lastRttMs > 0)
            parts.push(qsTr("%1 ms").arg(Math.round(row.lastRttMs)))
        return parts.join(" · ")
    }
    readonly property string mediaSummary: [
        prefs.bitrateMbps ? prefs.bitrateMbps + " Mbps" : qsTr("自动画质"),
        prefs.fpsCap ? prefs.fpsCap + " fps" : qsTr("匹配本机"),
        prefs.audioJitterMode === "low" ? qsTr("低延迟") : prefs.audioJitterMode === "smooth" ? qsTr("抗抖") : qsTr("均衡")
    ].join(" · ")

    component Hairline: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1
        color: Theme.line
    }
    component Preference: KleinSwitch {
        Layout.fillWidth: true
        Layout.preferredHeight: Theme.rowHeight
        trailingIndicator: true
    }
    component NavigationBackground: Rectangle {
        required property ViewButton button
        radius: Theme.radius
        color: button.down ? Theme.pressedSurface : button.selected ? Theme.rowSelected
            : button.hovered ? Theme.hoverSurface : "transparent"
        KleinFocusRing { focused: parent.button.visualFocus; offset: 0 }
        Rectangle {
            objectName: "selectionIndicator"
            visible: parent.button.selected
            width: 3; height: Math.min(26, parent.height - 8); radius: 1.5
            anchors.verticalCenter: parent.verticalCenter
            color: Theme.indicator
        }
    }
    component NavigationButton: ViewButton {
        id: nav
        required property string glyph
        property bool updateDot: false
        width: page.horizontalList ? Theme.controlHeightMd : sidebar.width - 2 * Theme.spacingSm
        height: page.horizontalList ? Theme.controlHeightMd : 36
        role: "quiet"
        horizontalPadding: page.horizontalList ? 0 : Theme.spacingMd
        Accessible.name: text
        ToolTip.visible: page.horizontalList && (hovered || visualFocus)
        ToolTip.text: text
        ToolTip.delay: 400
        background: NavigationBackground { button: nav }
        contentItem: RowLayout {
            spacing: Theme.spacingSm
            Icons.UtilityIcon {
                implicitWidth: 18; implicitHeight: 18
                Layout.alignment: Qt.AlignCenter
                glyph: nav.glyph
                ink: nav.selected ? Theme.indicator : nav.foreground
            }
            PlainLabel {
                visible: !page.horizontalList
                Layout.fillWidth: true
                text: nav.text; font: nav.font
                color: nav.enabled ? Theme.ink : Theme.muted
            }
        }
        Rectangle {
            visible: nav.updateDot
            anchors.right: parent.right; anchors.rightMargin: page.horizontalList ? 2 : Theme.spacingMd
            y: page.horizontalList ? 3 : (parent.height - height) / 2
            width: 6; height: 6; radius: 3; color: Theme.indicator
        }
    }

    implicitWidth: 940
    implicitHeight: 520
    padding: 0
    background: Rectangle { color: Theme.canvas }
    contentItem: Item {
        // Loader retains its geometry when a footer is detached.
        readonly property real workspaceBottom: status.item ? status.y : height
        Loader {
            id: status
            anchors.left: parent.left; anchors.right: parent.right
            anchors.bottom: parent.bottom
            sourceComponent: page.canvasFooter
        }
        Rectangle {
            id: sidebar
            objectName: "deviceSidebar"
            width: page.horizontalList ? parent.width : page.sidebarWidth
            height: page.horizontalList ? (list.count ? 62 : 40) : parent.workspaceBottom
            visible: height > 0
            color: Theme.sidebar

            ViewButton {
                id: devicesHeading
                objectName: "myDevices"
                visible: !page.horizontalList || !list.count
                x: Theme.spacingSm; y: Theme.spacingXs; height: Theme.controlHeightMd
                horizontalPadding: Theme.spacingSm
                text: qsTr("我的设备")
                role: "quiet"
                enabled: page.showingAssistance || page.showingHostGroup
                onClicked: {
                    page.showingAssistance = false
                    page.showingHostGroup = false
                }
                contentItem: Row {
                    spacing: Theme.spacingSm
                    PlainLabel {
                        anchors.verticalCenter: parent.verticalCenter
                        text: devicesHeading.text
                        font.weight: Font.DemiBold; font.pixelSize: Theme.compact
                        color: devicesHeading.enabled ? Theme.ink : Theme.secondary
                    }
                    PlainLabel {
                        anchors.verticalCenter: parent.verticalCenter
                        objectName: "deviceCount"
                        visible: !page.managedContent
                        text: list.count
                        color: Theme.secondary; font.pixelSize: Theme.caption
                    }
                }
            }
            ViewButton {
                id: addDevice
                objectName: "addDeviceButton"
                anchors.right: refresh.left; anchors.rightMargin: 2
                y: refresh.y; width: 28; height: 28
                horizontalPadding: 0
                variant: "quiet"
                contentItem: Item {
                    Icons.UtilityIcon { anchors.centerIn: parent; glyph: "plus"; ink: addDevice.foreground }
                }
                visible: !page.managedContent && list.count > 0
                enabled: page.actionsEnabled
                Accessible.name: qsTr("配对新设备")
                ToolTip.visible: hovered || visualFocus
                ToolTip.text: Accessible.name
                ToolTip.delay: 500
                onClicked: page.pairRequested()
            }
            ViewButton {
                id: refresh
                objectName: "refreshDevices"
                anchors.right: page.horizontalList ? hostGroup.left : parent.right
                anchors.rightMargin: page.horizontalList ? Theme.spacingXs : Theme.spacingSm
                y: page.horizontalList && list.count ? 17 : 6
                width: 28; height: 28
                padding: 0; leftPadding: 0; rightPadding: 0
                variant: "quiet"
                visible: !page.managedContent
                enabled: page.refreshEnabled
                text: page.refreshing ? qsTr("正在刷新设备…") : qsTr("刷新设备")
                Accessible.name: text
                ToolTip.visible: hovered || visualFocus
                ToolTip.delay: 500
                ToolTip.text: text
                contentItem: Item {
                    Icons.UtilityIcon {
                        glyph: "refresh"
                        id: refreshIcon
                        objectName: "refreshIcon"
                        anchors.centerIn: parent
                        width: 18; height: 18
                        antialiasing: true
                        transformOrigin: Item.Center
                        scale: refresh.down ? 0.88 : 1
                        Behavior on scale {
                            NumberAnimation { duration: Theme.motion; easing.type: Easing.OutCubic }
                        }

                        property bool spinning: false
                        ink: spinning ? Theme.accent
                            : !refresh.enabled ? Theme.muted
                            : refresh.hovered || refresh.visualFocus ? Theme.ink : Theme.secondary
                        Behavior on ink { ColorAnimation { duration: Theme.motion } }
                        function normalizedAngle() {
                            return ((rotation % 360) + 360) % 360
                        }
                        function finishTurn() {
                            spinLoop.stop()
                            const angle = normalizedAngle()
                            rotation = angle
                            spinFinish.from = angle
                            spinFinish.duration = Math.max(Theme.refreshMinFinish,
                                Math.round((360 - angle) / 360 * Theme.refreshFinish))
                            spinning = true
                            spinFinish.restart()
                        }
                        readonly property bool loading: visible && page.refreshing
                        onLoadingChanged: {
                            if (loading) {
                                spinFinish.stop()
                                const angle = normalizedAngle()
                                rotation = angle
                                spinLoop.from = angle
                                spinLoop.to = angle + 360
                                spinning = true
                                spinLoop.restart()
                            } else if (visible && spinning) {
                                finishTurn()
                            }
                        }
                        onVisibleChanged: {
                            if (!visible) {
                                spinLoop.stop()
                                spinFinish.stop()
                                rotation = 0
                                spinning = false
                            }
                        }
                        NumberAnimation {
                            id: spinLoop
                            target: refreshIcon; property: "rotation"
                            duration: Theme.refreshPeriod
                            easing.type: Easing.Linear
                            loops: Animation.Infinite
                        }
                        NumberAnimation {
                            id: spinFinish
                            target: refreshIcon; property: "rotation"
                            to: 360
                            easing.type: Easing.OutCubic
                            onFinished: {
                                refreshIcon.rotation = 0
                                refreshIcon.spinning = false
                            }
                        }
                    }
                }
                onClicked: {
                    page.refreshRequested()
                    if (visible && !page.refreshing && !refreshIcon.spinning)
                        refreshIcon.finishTurn()
                }
            }
            PlainLabel {
                visible: !page.horizontalList && !list.count
                x: 16; y: 48; width: sidebar.width - 32; wrapMode: Text.Wrap
                color: Theme.secondary; font.pixelSize: Theme.compact
                text: page.managedContent ? qsTr("设备由系统服务管理") : qsTr("暂无设备")
            }
            Loader {
                id: toolbar
                anchors.left: parent.left; anchors.right: parent.right
                anchors.bottom: parent.bottom
                active: !page.horizontalList
                sourceComponent: page.sidebarFooter
            }
            PlainLabel {
                id: assistanceHeading
                objectName: "assistanceHeading"
                visible: !page.horizontalList
                x: Theme.spacingLg
                y: list.y + (list.count ? list.height : Theme.controlHeightMd) + Theme.groupSpacing
                height: Theme.controlHeightSm
                verticalAlignment: Text.AlignVCenter
                text: qsTr("远程协助")
                font.pixelSize: Theme.compact; font.weight: Font.DemiBold
                color: Theme.secondary
            }
            NavigationButton {
                id: assistance
                objectName: "startAssistance"
                x: page.horizontalList ? settings.x - width - Theme.spacingXs : Theme.spacingSm
                y: page.horizontalList ? settings.y : assistanceHeading.y + assistanceHeading.height
                glyph: "assistance"
                text: qsTr("开始协助")
                Accessible.name: qsTr("远程协助，开始协助")
                Accessible.checkable: true; Accessible.checked: selected
                enabled: page.assistanceEnabled
                selected: page.showingAssistance
                onClicked: page.showingAssistance = true
            }
            NavigationButton {
                id: hostGroup
                objectName: "openHostGroup"
                x: page.horizontalList ? assistance.x - width - Theme.spacingXs : Theme.spacingSm
                y: page.horizontalList ? settings.y : settings.y - height - Theme.spacingXs
                glyph: "shield"
                text: qsTr("本机与设备组")
                Accessible.checkable: true; Accessible.checked: selected
                enabled: !!page.hostGroupContent
                selected: page.showingHostGroup
                onClicked: page.showingHostGroup = true
            }
            NavigationButton {
                id: settings
                objectName: "openSettings"
                x: page.horizontalList ? sidebar.width - width - Theme.spacingSm : Theme.spacingSm
                y: page.horizontalList ? (sidebar.height - height) / 2
                    : (toolbar.item ? toolbar.y : sidebar.height) - height - Theme.spacingSm
                glyph: "gear"
                text: qsTr("设置")
                updateDot: page.updateAvailable
                Accessible.description: updateDot ? qsTr("有可用更新") : ""
                onClicked: page.settingsRequested()
            }
            ListView {
                id: list
                objectName: "deviceList"
                x: 8; y: page.horizontalList ? 6 : 40
                width: page.horizontalList ? addDevice.x - x - 4 : sidebar.width - 16
                // Leave the area immediately below a short list to the assistance entry.
                readonly property int deviceRowHeight: 50
                readonly property int listLimit: hostGroup.y - y - assistanceHeading.height - assistance.height - 2 * Theme.groupSpacing
                height: Math.max(0, page.horizontalList ? sidebar.height - 2 * y
                    : Math.min(listLimit, count * (deviceRowHeight + spacing) - spacing))
                orientation: page.horizontalList ? ListView.Horizontal : ListView.Vertical
                clip: true; spacing: 4
                // Keep four whole rows visible at the 540 px minimum width.
                readonly property int stripSlots: Math.max(1, Math.min(count, Math.floor((width + spacing) / (84 + spacing))))
                readonly property int stripWidth: Math.min(150, Math.floor((width + spacing) / stripSlots) - spacing)
                enabled: page.actionsEnabled
                model: page.devices || []
                currentIndex: page.selectedIndex
                function showSelection() {
                    if (currentIndex >= 0) positionViewAtIndex(currentIndex, ListView.Contain)
                }
                // A recycled delegate can still have the previous axis' size
                // during a resize. Rebase the strip before revealing the peer.
                function resetOrientation() {
                    forceLayout()
                    positionViewAtBeginning()
                    showSelection()
                }
                onOrientationChanged: Qt.callLater(resetOrientation)
                onCurrentIndexChanged: Qt.callLater(showSelection)
                ScrollBar.vertical: ScrollBar { policy: page.horizontalList ? ScrollBar.AlwaysOff : ScrollBar.AsNeeded }
                ScrollBar.horizontal: ScrollBar { policy: page.horizontalList ? ScrollBar.AsNeeded : ScrollBar.AlwaysOff }
                delegate: ViewButton {
                    id: row
                    required property var modelData
                    width: page.horizontalList ? list.stripWidth : list.width
                    height: list.deviceRowHeight
                    padding: 0; leftPadding: 14
                    rightPadding: 10 + (reveal.visible && !page.horizontalList ? reveal.width : 0)
                    selected: !page.showingAssistance && !page.showingHostGroup && modelData.deviceId === page.selectedId
                    enabled: !!modelData.deviceId
                    text: modelData.name || qsTr("未命名设备")
                    Accessible.name: text + "，" + page.phaseName(modelData)
                    Accessible.checkable: true; Accessible.checked: selected
                    background: NavigationBackground { button: row }
                    contentItem: ColumnLayout {
                        spacing: 0
                        PlainLabel {
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            Layout.alignment: Qt.AlignBottom
                            Layout.rightMargin: reveal.visible && page.horizontalList ? reveal.width : 0
                            text: row.text; font.weight: Font.DemiBold
                        }
                        StatusBadge {
                            objectName: "viewerStatus." + row.modelData.deviceId
                            Layout.alignment: Qt.AlignTop
                            selected: row.selected
                            text: page.phaseName(row.modelData)
                            tone: page.phaseTone(row.modelData)
                        }
                    }
                    ViewButton {
                        id: reveal
                        objectName: "revealViewer." + row.modelData.deviceId
                        visible: page.hasViewer(row.modelData.deviceId) && page.modeFor(row.modelData) !== "closing"
                        anchors.right: parent.right; anchors.rightMargin: Theme.spacingXs
                        y: page.horizontalList ? 0 : (parent.height - height) / 2
                        width: Theme.compactControlHeight
                        height: page.horizontalList ? Theme.compactControlHeight - Theme.spacingXs : width
                        horizontalPadding: 0
                        role: "quiet"
                        text: qsTr("切换到远控窗口")
                        Accessible.name: text + "，" + row.text
                        ToolTip.text: text
                        ToolTip.visible: hovered || visualFocus
                        ToolTip.delay: 500
                        contentItem: Item {
                            Icons.UtilityIcon {
                                anchors.centerIn: parent
                                width: 18; height: 18
                                glyph: "restore"; ink: reveal.foreground
                            }
                        }
                        onClicked: page.revealViewerRequested(row.modelData.deviceId)
                    }
                    onClicked: {
                        page.showingAssistance = false
                        page.showingHostGroup = false
                        page.selectionRequested(modelData.deviceId)
                    }
                    TapHandler {
                        acceptedButtons: Qt.RightButton
                        onTapped: {
                            deviceContextMenu.targetId = row.modelData.deviceId
                            deviceContextMenu.targetName = row.text
                            deviceContextMenu.popup(row)
                        }
                    }
                }
            }
            Menu {
                id: deviceContextMenu
                objectName: "deviceContextMenu"
                property string targetId: ""
                property string targetName: ""
                readonly property bool groupAccess: page.devices.some(row => row.deviceId === targetId && row.groupAccess)
                padding: 4
                background: Rectangle {
                    implicitWidth: 132
                    color: Theme.surface
                    border.color: Theme.lineStrong
                    radius: Theme.radius
                }
                MenuItem {
                    id: contextUnpair
                    objectName: "contextUnpairAction"
                    text: deviceContextMenu.groupAccess ? qsTr("管理设备组") : qsTr("解除配对")
                    enabled: page.actionsEnabled && !!deviceContextMenu.targetId
                    contentItem: PlainLabel {
                        leftPadding: 8; rightPadding: 8
                        text: contextUnpair.text
                        font.pixelSize: Theme.compact
                        color: !contextUnpair.enabled ? Theme.muted : deviceContextMenu.groupAccess ? Theme.ink : Theme.danger
                        verticalAlignment: Text.AlignVCenter
                    }
                    background: Rectangle {
                        implicitHeight: 30
                        radius: Theme.smallRadius
                        color: contextUnpair.down ? Theme.dangerBg : contextUnpair.highlighted ? Theme.hoverSurface : "transparent"
                    }
                    onTriggered: {
                        if (deviceContextMenu.groupAccess) page.showingHostGroup = true
                        else page.unpairRequested(deviceContextMenu.targetId, deviceContextMenu.targetName)
                    }
                }
            }
            Rectangle {
                anchors.right: parent.right; anchors.bottom: parent.bottom
                width: page.horizontalList ? parent.width : 1
                height: page.horizontalList ? 1 : parent.height
                color: splitter.containsMouse || splitter.pressed ? Theme.lineStrong : Theme.line
            }
        }

        // The hit area straddles the hairline, leaving all spare width to the detail pane.
        MouseArea {
            id: splitter
            objectName: "deviceSplitter"
            visible: !page.horizontalList
            x: sidebar.width - 4; z: 1
            width: 8; height: sidebar.height
            hoverEnabled: true
            cursorShape: Qt.SplitHCursor
            property real grabOffset
            onPressed: mouse => grabOffset = mouse.x
            onPositionChanged: mouse => {
                if (pressed) page.sidebarWidth = Math.min(280, Math.max(176, Math.round(x + mouse.x + 4 - grabOffset)))
            }
        }

        Rectangle {
            id: pane
            objectName: "devicePane"
            color: Theme.surface
            x: page.horizontalList ? 0 : sidebar.width
            y: page.horizontalList ? sidebar.height : 0
            width: parent.width - x; height: Math.max(0, parent.workspaceBottom - y)

            Loader {
                anchors.fill: parent
                visible: !page.showingHostGroup
                sourceComponent: page.managedContent
            }
            Loader {
                id: hostGroupLoader
                active: false
                visible: page.showingHostGroup
                anchors.fill: parent
                sourceComponent: page.hostGroupContent
            }
            Item {
                objectName: "assistancePanel"
                visible: page.showingAssistance
                anchors.fill: parent
                Loader {
                    id: assistanceLoader
                    anchors.fill: parent
                    active: false
                    sourceComponent: page.assistanceContent
                }
                ColumnLayout {
                    visible: !page.assistanceContent
                    anchors.centerIn: parent
                    width: Math.min(360, parent.width - 2 * page.gutter)
                    spacing: Theme.spacingMd
                    PlainLabel {
                        Layout.alignment: Qt.AlignHCenter
                        font.pixelSize: Theme.heading; font.weight: Font.DemiBold
                        text: qsTr("远程协助")
                    }
                    PlainLabel {
                        objectName: "assistanceDescription"
                        Layout.fillWidth: true
                        horizontalAlignment: Text.AlignHCenter
                        wrapMode: Text.Wrap
                        lineHeight: 1.3
                        color: Theme.secondary
                        text: qsTr("请使用支持临时远程协助的 LandRemote（v0.3.7 或更高版本）。")
                    }
                }
            }
            ColumnLayout {
                visible: !page.device && !page.managedContent && !page.showingAssistance && !page.showingHostGroup
                anchors.centerIn: parent
                width: Math.max(0, Math.min(parent.width - 32, 360)); spacing: 8
                PlainLabel {
                    objectName: "emptyStateTitle"
                    Layout.alignment: Qt.AlignHCenter
                    font.pixelSize: Theme.heading; font.weight: Font.DemiBold
                    text: page.managedContent ? "" : list.count ? qsTr("选择一台设备") : qsTr("等待设备配对")
                }
                PlainLabel {
                    Layout.fillWidth: true; horizontalAlignment: Text.AlignHCenter
                    wrapMode: Text.Wrap; color: Theme.secondary
                    text: list.count ? qsTr("选择设备后即可进入桌面或只读观察。")
                                     : qsTr("输入主机的配对码，或生成配对码让其他设备连接本机。")
                }
                ViewButton {
                    objectName: "emptyPairButton"
                    visible: !list.count
                    Layout.alignment: Qt.AlignHCenter
                    Layout.topMargin: Theme.spaceMD
                    role: "primary"
                    text: qsTr("配对新设备")
                    enabled: page.actionsEnabled
                    onClicked: page.pairRequested()
                }
            }
            ScrollView {
                id: details
                visible: !!page.device && !page.managedContent && !page.showingAssistance && !page.showingHostGroup
                enabled: page.actionsEnabled
                anchors.fill: parent
                clip: true; contentWidth: availableWidth
                ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
                Connections {
                    target: page
                    function onSelectedIdChanged() { details.contentItem.contentY = 0 }
                }
                ColumnLayout {
                    x: page.gutter
                    width: Math.max(0, Math.min(760, details.availableWidth - 2 * page.gutter))
                    spacing: 0
                    GridLayout {
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        Layout.topMargin: Theme.groupSpacing
                        Layout.bottomMargin: Theme.groupSpacing
                        readonly property real labelWidth: Math.max(detailTitle.implicitWidth, history.implicitWidth,
                            connectionState.implicitWidth + (deviceMetadata.visible ? deviceMetadata.implicitWidth + 10 : 0))
                        columns: width < Math.max(520, labelWidth + deviceActions.implicitWidth + Theme.spaceXXL) ? 1 : 2
                        columnSpacing: Theme.spaceLG
                        rowSpacing: Theme.spaceMD
                        ColumnLayout {
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            spacing: 4
                            PlainLabel {
                                id: detailTitle
                                objectName: "detailName"
                                wrapMode: Text.Wrap
                                elide: Text.ElideNone
                                Layout.fillWidth: true; Layout.minimumWidth: 0
                                font.pixelSize: Theme.heading; font.weight: Font.DemiBold
                                text: page.device ? page.device.name || qsTr("未命名设备") : qsTr("未选择设备")
                            }
                            RowLayout {
                                Layout.fillWidth: true; Layout.minimumWidth: 0; spacing: 10
                                StatusBadge {
                                    id: connectionState
                                    objectName: "deviceStatus"
                                    tone: page.device ? page.phaseTone(page.device) : "neutral"
                                    text: page.device ? page.phaseName(page.device) : ""
                                }
                                PlainLabel {
                                    id: deviceMetadata
                                    objectName: "resolution"
                                    Layout.fillWidth: true; Layout.minimumWidth: 0
                                    visible: !!text
                                    font.pixelSize: Theme.compact; color: Theme.secondary
                                    text: page.metadata
                                    HoverHandler { id: metadataHover }
                                    ToolTip {
                                        visible: deviceMetadata.truncated && metadataHover.hovered
                                        delay: 500
                                        width: Math.min(implicitWidth, page.width - 32)
                                        text: deviceMetadata.text
                                        contentItem: PlainLabel { text: page.metadata; wrapMode: Text.Wrap }
                                        background: Rectangle {
                                            color: Theme.inset; radius: Theme.smallRadius; border.color: Theme.line
                                        }
                                    }
                                }
                            }
                            PlainLabel {
                                id: history
                                objectName: "lastConnectionSummary"
                                Layout.fillWidth: true; Layout.minimumWidth: 0
                                visible: !!text
                                property double now: Date.now()
                                text: page.connectionSummary(page.device, now)
                                textRole: "mono"
                                font.pixelSize: Theme.caption
                                color: Theme.secondary
                                Timer {
                                    interval: 60000; repeat: true; triggeredOnStart: true
                                    running: history.visible
                                    onTriggered: history.now = Date.now()
                                }
                                HoverHandler { id: historyHover }
                                KleinToolTip { visible: history.truncated && historyHover.hovered; text: history.text }
                            }
                        }
                        RowLayout {
                            id: deviceActions
                            spacing: Theme.spaceSM
                            ViewButton {
                                objectName: "deviceAction"
                                Layout.minimumWidth: 96; Layout.preferredHeight: Theme.primaryActionHeight
                                visible: !!page.device
                                variant: "primary"
                                enabled: visible && (page.phase === "ready" || page.phase === "connected")
                                text: page.phase === "ready" ? qsTr("进入桌面") : page.phase === "closing" ? qsTr("正在关闭")
                                    : page.hasViewer(page.selectedId) ? qsTr("切换到远控窗口")
                                    : page.phase === "connected" ? qsTr("显示窗口")
                                    : page.viewerLimitReached ? qsTr("窗口已满")
                                    : page.phase === "waiting" ? qsTr("等待设备就绪") : page.phase === "offline" ? qsTr("设备离线")
                                    : page.phase === "connecting" ? qsTr("正在连接") : page.phase === "reconnecting" ? qsTr("重连中") : qsTr("暂不可用")
                                onClicked: {
                                    if (page.phase === "ready") page.startRequested(page.selectedId)
                                    else if (page.phase === "connected") page.revealViewerRequested(page.selectedId)
                                }
                            }
                            ViewButton {
                                objectName: "readOnlyAction"
                                visible: page.phase === "ready"
                                Layout.preferredHeight: Theme.primaryActionHeight
                                text: qsTr("只读观察")
                                onClicked: page.readOnlyRequested(page.selectedId)
                            }
                            ViewButton {
                                objectName: "sendFiles"
                                visible: page.phase === "connected" && !!page.device
                                    && !!page.device.fileTransfer && !!page.device.canSendFiles
                                enabled: page.settingsEnabled
                                Layout.preferredHeight: Theme.primaryActionHeight
                                text: qsTr("发送文件…")
                                onClicked: page.sendFilesRequested()
                            }
                            ViewButton {
                                objectName: "openFileManagerBtn"
                                visible: page.phase === "connected" && !!page.device && !!page.device.canFileManager
                                enabled: page.settingsEnabled
                                Layout.preferredHeight: Theme.primaryActionHeight
                                text: qsTr("文件管理")
                                onClicked: page.fileManagerRequested()
                            }
                        }
                    }
                    PlainLabel {
                        visible: page.viewerLimitReached
                        Layout.fillWidth: true
                        Layout.bottomMargin: Theme.spaceSM
                        font.pixelSize: Theme.caption
                        wrapMode: Text.Wrap
                        color: Theme.secondary
                        text: qsTr("已打开 4 个远程窗口，请先关闭一个。")
                    }
                    PlainLabel {
                        objectName: "peerFirewallWarning"
                        visible: !!page.device && page.device.firewallBlocked === true
                        Layout.fillWidth: true
                        Layout.minimumWidth: 0
                        Layout.bottomMargin: 10
                        font.pixelSize: Theme.caption
                        wrapMode: Text.Wrap
                        color: Theme.warningText
                        text: qsTr("对端 Windows 防火墙可能拦截入站连接，请在被控端「设置 → 网络与信令」中修复网络权限。")
                    }
                KleinGroup {
                    title: qsTr("连接偏好")
                    Layout.minimumWidth: 0
                    enabled: page.settingsEnabled
                        Preference {
                            objectName: "clipboardSync"; text: qsTr("图文剪贴板同步")
                            checked: !!page.device && !!page.device.clipboardSync
                            onClicked: page.clipboardRequested(checked)
                        }
                        Hairline {}
                        Preference {
                            objectName: "fileTransfer"; text: qsTr("文件剪贴板 / 文件传输")
                            checked: !!page.device && !!page.device.fileTransfer
                            onClicked: page.fileTransferRequested(checked)
                        }
                        Hairline {}
                        Preference {
                            objectName: "superScreenOnConnect"; text: qsTr("连接时默认开启超级屏")
                            checked: !!page.device && !!page.device.superScreenOnConnect
                            onClicked: page.superScreenRequested(checked)
                        }
                        Hairline {}
                        ViewButton {
                            id: media
                            objectName: "deviceMediaSettings"
                        Layout.fillWidth: true; Layout.minimumWidth: 0; Layout.preferredHeight: Theme.rowHeight
                        Layout.leftMargin: -8; Layout.rightMargin: -8
                            leftPadding: 8; rightPadding: 8
                            variant: "quiet"; text: qsTr("画质与音频")
                            Accessible.description: page.mediaSummary
                            contentItem: RowLayout {
                                spacing: 10
                                PlainLabel { text: media.text; color: media.enabled ? Theme.ink : Theme.muted }
                                PlainLabel {
                                    Layout.fillWidth: true; Layout.minimumWidth: 0
                                    horizontalAlignment: Text.AlignRight
                                    text: page.mediaSummary
                                    font.family: Theme.fontFamily
                                    textRole: "numeric"
                                    color: media.enabled ? Theme.secondary : Theme.muted
                                    font.pixelSize: Theme.compact
                                }
                            Icons.UtilityIcon { glyph: "chevronRight"; ink: Theme.secondary; implicitWidth: 16; implicitHeight: 16 }
                            }
                            onClicked: page.mediaRequested()
                        }
                    }
                    Hairline { Layout.topMargin: 16 }
                    RowLayout {
                        Layout.fillWidth: true
                        Layout.topMargin: 12
                        Layout.bottomMargin: 20
                        spacing: 12
                        PlainLabel {
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            wrapMode: Text.Wrap
                            font.pixelSize: Theme.caption
                            color: Theme.secondary
                            text: page.device?.groupAccess ? qsTr("此设备通过「我的设备组」授权") : qsTr("解除配对将断开连接并移除本机配对")
                        }
                        ViewButton {
                            objectName: "unpairDeviceButton"
                            text: page.device?.groupAccess ? qsTr("管理设备组") : qsTr("解除配对")
                            variant: page.device?.groupAccess ? "secondary" : "danger"
                            implicitHeight: 30
                            enabled: page.actionsEnabled && !!page.device
                            onClicked: {
                                if (page.device?.groupAccess) page.showingHostGroup = true
                                else page.unpairRequested(page.device.deviceId, page.device.name || qsTr("未命名设备"))
                            }
                        }
                    }
                }
            }
        }
    }
}
