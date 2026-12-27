pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Window
import QtQuick.Controls.Basic
import QtQuick.Layouts
import LandRemote.Viewer 1.0
import "../components" as Views

Window {
    id: root
    required property var descriptor
    signal finished(bool userClose)
    signal fileManagerRequested()
    property bool fileManagerAvailable: false
    property bool ending: false
    readonly property bool canControl: !!client.session.controlAuthorized && !client.session.readOnly
    readonly property var state: client.display.state || ({})
    readonly property var dpi: state.dpi || ({})
    readonly property var mode: state.currentMode || ({})
    readonly property var result: client.display.result || ({})
    readonly property var stats: client.telemetry
    property string globalOutputId: ""
    readonly property var output: client.audioOutputState
    readonly property var media: client.media
    readonly property bool popupActive: quickSettingsMenu.visible || menu.visible || qualityMenu.visible
        || audioMenu.visible || viewerOutput.popupOpen || clipboardMenu.visible
    readonly property bool titleBarVisible: root.visibility !== Window.FullScreen
    onTitleBarVisibleChanged: if (!titleBarVisible) closeAllMenus()
    readonly property bool darkChrome: Views.Theme.darkMode
    onDarkChromeChanged: client.syncTheme()
    readonly property real captionHeight: titleBarVisible && !popupActive ? viewerTitleBar.height : 0
    readonly property real captionEnd: captionHeight ? quickSettingsButton.x : 0
    readonly property rect maximizeButtonRect: captionHeight
        ? Qt.rect(windowButtons.x + maximize.x, 0, maximize.width, maximize.height) : Qt.rect(0, 0, 0, 0)
    property bool captionHovered: false
    property bool maximizeHovered: false
    property bool maximizePressed: false
    function toggleMaximized() {
        if (visibility === Window.Maximized) showNormal()
        else showMaximized()
    }
    readonly property bool reconnecting: client.session.phase === "reconnecting"
    readonly property string duration: {
        const s = Math.floor(stats.sessionSeconds || 0)
        return [Math.floor(s / 3600), Math.floor(s / 60) % 60, s % 60].map(n => String(n).padStart(2, "0")).join(":")
    }
    function openMenu(next) {
        if (!titleBarVisible) return
        next.open()
        closeAllMenus(next)
    }
    function closeAllMenus(except) {
        for (const popup of [quickSettingsMenu, menu, qualityMenu, audioMenu, clipboardMenu])
            if (popup !== except && popup.visible) popup.close()
    }
    color: Views.Theme.videoCanvas
    flags: Qt.Window | Qt.FramelessWindowHint | Qt.WindowMinMaxButtonsHint | Qt.WindowSystemMenuHint
    transientParent: null
    title: (descriptor.deviceName || qsTr("远程桌面")) + " · LandRemote"
    width: 960
    height: 600
    minimumWidth: 400
    minimumHeight: 300
    function start() {
        client.open(root, canvas, descriptor)
        show()
        requestActivate()
        canvas.forceActiveFocus()
    }
    function finish(userClose, forUpdate = false) {
        if (ending) return
        ending = true
        client.closeSession(forUpdate)
        hide()
        finished(userClose)
    }
    onClosing: event => { event.accepted = false; finish(true) }

    RemoteViewerController {
        id: client
        objectName: "viewerController"
        localUiActive: root.popupActive || (root.titleBarVisible
            && (titleBarHover.hovered || root.captionHovered || root.maximizeHovered))
            || (hScroll.visible && (hScroll.hovered || hScroll.pressed))
            || (vScroll.visible && (vScroll.hovered || vScroll.pressed))
        onRevealRequested: {
            if (root.visibility === Window.Minimized) root.showNormal()
            else root.show()
            root.raise()
            root.requestActivate()
        }
        onCloseRequested: root.finish(false)
    }
    D3D11SurfaceItem {
        id: canvas
        anchors.left: parent.left
        anchors.right: parent.right
        anchors.top: root.titleBarVisible ? viewerTitleBar.bottom : parent.top
        anchors.bottom: parent.bottom
        focus: true
    }
    MouseArea {
        id: mouse
        objectName: "canvasMouse"
        anchors.fill: canvas
        hoverEnabled: true
        acceptedButtons: Qt.AllButtons
        function buttonIndex(b) {
            return [Qt.LeftButton,Qt.RightButton,Qt.MiddleButton,Qt.BackButton,Qt.ForwardButton].indexOf(b)+1
        }
        property point panStart
        property bool panCandidate: false
        property bool panning: false
        cursorShape: panning && !root.canControl ? Qt.ClosedHandCursor : Qt.ArrowCursor
        Connections {
            target: root
            function onCanControlChanged() { mouse.panCandidate = mouse.panning = false }
        }
        // Keep moving under a stationary pointer at the edge. A blocked
        // axis stops the timer until the next pointer movement.
        Timer {
            id: edgeTimer
            property bool moved: false
            interval: 16
            repeat: true
            onRunningChanged: if (!running) moved = false
            onTriggered: {
                if (!mouse.containsMouse || mouse.panCandidate || !root.active || client.localUiActive) {
                    stop()
                    return
                }
                const point = Qt.point(mouse.mouseX, mouse.mouseY)
                if (moved && root.canControl) client.pointer("move", point)
                moved = client.edgePanStep(point)
                if (!moved) stop()
            }
        }
        onExited: edgeTimer.stop()
        onPositionChanged: m => {
            if (root.canControl) {
                client.pointer("move",Qt.point(m.x,m.y))
            } else if (panCandidate) {
                const dx = m.x - panStart.x, dy = m.y - panStart.y
                if (!panning && Math.abs(dx) + Math.abs(dy) < 4) return
                panning = true
                if (client.scaleMode === "fit") canvas.setActualSize(true)
                client.panByDelta(dx, dy)
                panStart = Qt.point(m.x, m.y)
            }
            if (!panCandidate && client.edgePanEnabled && client.pannable && !edgeTimer.running)
                edgeTimer.start()
        }
        onPressed: m => {
            canvas.forceActiveFocus()
            if (!root.canControl && m.button === Qt.LeftButton) {
                panStart = Qt.point(m.x, m.y)
                panCandidate = true
            } else if (root.canControl && buttonIndex(m.button))
                client.pointer("button",Qt.point(m.x,m.y),buttonIndex(m.button),true)
        }
        onReleased: m => {
            if (m.button === Qt.LeftButton) panCandidate = panning = false
            if (root.canControl && buttonIndex(m.button))
                client.pointer("button",Qt.point(m.x,m.y),buttonIndex(m.button),false)
        }
        onCanceled: panCandidate = panning = false
        onWheel: e => {
            const anchor = Qt.point(e.x, e.y)
            if (root.canControl)
                client.pointer("wheel",anchor,0,false,e.angleDelta.x,e.angleDelta.y)
            else if (canvas.frameWidth && e.angleDelta.y) {
                const current = client.effectiveScale
                client.zoomAt(current * Math.pow(1.15, e.angleDelta.y / 120), anchor)
            }
        }
    }
    Shortcut {
        sequence: "Ctrl+Alt+F"
        context: Qt.WindowShortcut
        autoRepeat: false
        enabled: root.active
        onActivated: client.toggleFullscreen()
    }
    DropArea {
        id: dropZone
        objectName: "canvasDropArea"
        anchors.fill: canvas
        enabled: root.canControl
        property var dragRevision
        onEntered: drag => {
            drag.accepted = drag.hasUrls
            dragRevision = client.geometryRevision
            edgeTimer.stop()
        }
        onDropped: drop => {
            if (drop.hasUrls && client.drop(drop.urls, Qt.point(drop.x,drop.y), dragRevision))
                drop.acceptProposedAction()
            else drop.accepted = false
        }
        Rectangle {
            anchors.fill: parent
            visible: dropZone.containsDrag
            color: Qt.alpha(Views.Theme.accent, 0.12)
            border.color: Views.Theme.accent
            border.width: 3
        }
    }
    Views.PlainLabel {
        anchors.centerIn: canvas
        width: Math.min(implicitWidth, root.width - 40)
        padding: 14; wrapMode: Text.Wrap; horizontalAlignment: Text.AlignHCenter
        visible: client.error.length > 0 || canvas.frameWidth === 0 || client.session.phase !== "connected"
        text: client.error || (client.session.phase === "reconnecting" ? qsTr("正在重新连接…")
                                 : client.session.reason || qsTr("正在等待远程画面…"))
        color: client.error ? Views.Theme.glassDanger : Views.Theme.glassText
        background: Rectangle {
            color: Views.Theme.glass; radius: Views.Theme.radius
            border.color: client.error ? Views.Theme.danger : Views.Theme.glassBorder
        }
    }

    component ViewportScrollBar: ScrollBar {
        hoverEnabled: true
        policy: ScrollBar.AlwaysOn
        palette.mid: hovered ? Views.Theme.accent : Views.Theme.glassSecondary
        palette.dark: Views.Theme.accent
        background: Rectangle { color: Views.Theme.glass }
    }
    ViewportScrollBar {
        id: hScroll
        objectName: "horizontalScrollBar"
        anchors.left: canvas.left
        anchors.right: canvas.right
        anchors.rightMargin: vScroll.visible ? vScroll.width : 0
        anchors.bottom: canvas.bottom
        orientation: Qt.Horizontal
        visible: client.scrollSize.x < 1
        size: client.scrollSize.x
        position: client.scrollPosition.x
        onPositionChanged: if (pressed) client.setScrollPosition(position, client.scrollPosition.y)
    }
    ViewportScrollBar {
        id: vScroll
        objectName: "verticalScrollBar"
        anchors.top: canvas.top
        anchors.bottom: canvas.bottom
        anchors.bottomMargin: hScroll.visible ? hScroll.height : 0
        anchors.right: canvas.right
        orientation: Qt.Vertical
        visible: client.scrollSize.y < 1
        size: client.scrollSize.y
        position: client.scrollPosition.y
        onPositionChanged: if (pressed) client.setScrollPosition(client.scrollPosition.x, position)
    }
    StatusHud {
        id: hud
        parent: canvas
        anchors.right: parent.right
        anchors.bottom: parent.bottom
        anchors.rightMargin: 12 + (vScroll.visible ? vScroll.width : 0)
        anchors.bottomMargin: Math.min(46 + (hScroll.visible ? hScroll.height : 0), Math.max(8, canvas.height - height - 8))
        width: Math.min(implicitWidth, canvas.width - anchors.rightMargin - 8)
        hudOpacity: client.hudOpacity
        media: root.media; stats: root.stats
        visible: client.hudVisible && (canvas.frameWidth > 0 || client.session.phase === "connected" || root.reconnecting)
        reconnecting: root.reconnecting; duration: root.duration
        resolution: canvas.frameWidth > 0 ? canvas.frameWidth + "×" + canvas.frameHeight
            : !root.reconnecting && stats.width && stats.height ? stats.width + "×" + stats.height : "—×—"
        muted: !!client.session.audioMuted || media.audioVolume === 0
    }
    component WindowButton: AbstractButton {
        id: action
        required property string glyph
        implicitWidth: root.width < 520 ? 34 : 44
        implicitHeight: viewerTitleBar.height - 1
        hoverEnabled: true
        readonly property bool held: down || (action === maximize && root.maximizePressed)
        readonly property bool hot: hovered || held || visualFocus || (action === maximize && root.maximizeHovered)
        background: Rectangle {
            color: !action.hot ? "transparent"
                : action.glyph === "close" ? (action.held ? Views.Theme.dangerPressed : Views.Theme.dangerSolid)
                : action.held ? Views.Theme.pressedSurface : Views.Theme.rowSelected
            border.color: action.visualFocus ? Views.Theme.accent : "transparent"
        }
        contentItem: Item {
            UtilityIcon {
                anchors.centerIn: parent
                glyph: action.glyph
                ink: action.hot && glyph === "close" ? Views.Theme.primaryText : Views.Theme.ink
            }
        }
    }
    Rectangle {
        id: viewerTitleBar
        objectName: "viewerTitleBar"
        visible: root.titleBarVisible
        width: parent.width
        // The canvas below must start on a physical pixel, even at 125% DPI.
        height: Math.round(36 * Screen.devicePixelRatio) / Screen.devicePixelRatio
        color: Views.Theme.surface
        HoverHandler { id: titleBarHover }
        Rectangle { anchors.bottom: parent.bottom; width: parent.width; height: 1; color: Views.Theme.line }
        RowLayout {
            x: 12
            width: Math.max(0, quickSettingsButton.x - x - 8)
            anchors.verticalCenter: parent.verticalCenter
            spacing: 8
            Image {
                Layout.preferredWidth: 18; Layout.preferredHeight: 18
                source: "mark.png"; mipmap: true
            }
            Views.PlainLabel {
                Layout.minimumWidth: 0; Layout.maximumWidth: implicitWidth
                text: root.descriptor.deviceName || qsTr("远程桌面")
                font.pixelSize: Views.Theme.compact; font.weight: Font.DemiBold
            }
            Views.StatusBadge {
                text: root.reconnecting ? qsTr("重连中") : root.canControl ? qsTr("控制中") : qsTr("只读观察")
                tone: root.reconnecting ? "warning" : root.canControl ? "online" : "neutral"
            }
            Views.PlainLabel {
                visible: root.width >= 500
                color: Views.Theme.secondary
                font.pixelSize: Views.Theme.caption
                text: root.duration
            }
            Item { Layout.fillWidth: true }
        }
        MouseArea {
            objectName: "captionDrag"
            width: root.captionEnd; height: root.captionHeight
            onDoubleClicked: root.toggleMaximized()
            onPressed: root.startSystemMove()
        }
        Views.ViewButton {
            id: quickSettingsButton
            objectName: "quickSettingsButton"
            anchors.right: windowButtons.left
            implicitHeight: viewerTitleBar.height - 1
            leftPadding: 12; rightPadding: 12
            topInset: 4; bottomInset: 4; leftInset: 4; rightInset: 4
            text: qsTr("控制中心")
            highlighted: root.popupActive
            background: Rectangle {
                radius: Views.Theme.smallRadius
                color: quickSettingsButton.down ? Views.Theme.pressedSurface
                    : quickSettingsButton.highlighted ? Views.Theme.accentSoft
                    : quickSettingsButton.hovered ? Views.Theme.rowSelected : "transparent"
                border.color: quickSettingsButton.visualFocus ? Views.Theme.accent : "transparent"
            }
            contentItem: Row {
                spacing: 5
                UtilityIcon {
                    anchors.verticalCenter: parent.verticalCenter
                    glyph: "gear"; width: 16; height: 16
                    ink: quickSettingsButton.foreground
                }
                Views.PlainLabel {
                    anchors.verticalCenter: parent.verticalCenter
                    text: quickSettingsButton.text; font.pixelSize: Views.Theme.compact
                    color: quickSettingsButton.foreground
                }
            }
            onClicked: root.openMenu(quickSettingsMenu)
        }
        Row {
            id: windowButtons
            anchors.right: parent.right
            WindowButton {
                objectName: "minimizeButton"; text: qsTr("最小化"); glyph: "minimize"
                onClicked: root.showMinimized()
            }
            WindowButton {
                id: maximize
                objectName: "maximizeButton"
                glyph: root.visibility === Window.Maximized ? "restore" : "maximize"
                text: root.visibility === Window.Maximized ? qsTr("还原") : qsTr("最大化")
                onClicked: root.toggleMaximized()
            }
            WindowButton {
                objectName: "closeButton"; text: qsTr("关闭"); glyph: "close"
                onClicked: root.finish(true)
            }
        }
    }

    component Divider: Rectangle {
        Layout.fillWidth: true
        implicitHeight: 1; color: Views.Theme.line
    }
    component MenuHeading: Views.PlainLabel {
        font.weight: Font.DemiBold; font.pixelSize: Views.Theme.title
        Layout.fillWidth: true
    }
    component MenuCaption: Views.PlainLabel {
        Layout.fillWidth: true
        font.pixelSize: Views.Theme.caption; color: Views.Theme.secondary
        wrapMode: Text.Wrap
    }
    component OptionButton: Views.ViewButton {
        implicitHeight: 30
        leftPadding: 10; rightPadding: 10
        Accessible.checkable: true; Accessible.checked: highlighted
    }
    component ViewerPopup: Popup {
        parent: root.contentItem
        x: Math.max(8, Math.min(quickSettingsButton.x + quickSettingsButton.width, root.width - 8) - width)
        y: viewerTitleBar.height + 6
        width: Math.min(root.width - 16, 368)
        height: Math.min(root.height - y - 8, implicitHeight)
        padding: 16; topPadding: 12
        modal: true; dim: false; focus: true
        closePolicy: Popup.CloseOnEscape | Popup.CloseOnPressOutside
        onClosed: if (!root.popupActive) canvas.forceActiveFocus()
        background: Views.KleinSurface {}
    }
    // Keep navigation accessible while long lists of resolutions or media options scroll.
    component ViewerPage: ViewerPopup {
        id: page
        required property string pageTitle
        default property alias rows: pageRows.data
        contentItem: ColumnLayout {
            spacing: 8
            RowLayout {
                Layout.fillWidth: true; spacing: 10
                Views.ViewButton {
                    objectName: page.objectName + "Back"
                    id: backButton
                    variant: "quiet"; text: qsTr("返回")
                    contentItem: RowLayout {
                        spacing: 2
                        UtilityIcon { glyph: "chevronLeft"; ink: backButton.foreground; implicitWidth: 16; implicitHeight: 16 }
                        Views.PlainLabel { text: backButton.text; color: backButton.foreground; font: backButton.font }
                    }
                    horizontalPadding: 8
                    onClicked: root.openMenu(quickSettingsMenu)
                }
                MenuHeading { text: page.pageTitle }
            }
            Divider {}
            ScrollView {
                id: pageScroll
                readonly property bool needsScroll: pageRows.implicitHeight > availableHeight + 1
                Layout.fillWidth: true; Layout.fillHeight: true
                Layout.minimumHeight: 0
                Layout.preferredHeight: pageRows.implicitHeight
                implicitHeight: pageRows.implicitHeight
                clip: true
                contentWidth: availableWidth
                contentHeight: pageRows.implicitHeight
                ScrollBar.vertical.policy: needsScroll ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
                ColumnLayout {
                    id: pageRows
                    width: pageScroll.availableWidth - (pageScroll.needsScroll ? Math.max(12, pageScroll.ScrollBar.vertical.width + 6) : 0)
                    spacing: 8
                }
            }
        }
    }
    component MenuLink: Views.ViewButton {
        id: link
        required property string summary
        required property string glyph
        Accessible.description: summary
        Layout.fillWidth: true
        implicitHeight: 38
        variant: "quiet"; horizontalPadding: 0
        contentItem: RowLayout {
            spacing: 7
            UtilityIcon { glyph: link.glyph; ink: link.foreground; implicitWidth: 16; implicitHeight: 16 }
            Views.PlainLabel { text: link.text }
            Views.PlainLabel {
                Layout.fillWidth: true; Layout.minimumWidth: 0
                horizontalAlignment: Text.AlignRight
                text: link.summary; color: Views.Theme.secondary
                font.pixelSize: Views.Theme.caption
            }
            UtilityIcon { glyph: "chevronRight"; ink: link.foreground; implicitWidth: 15; implicitHeight: 15 }
        }
    }
    ViewerPopup {
        id: quickSettingsMenu
        objectName: "quickSettingsMenu"
        contentItem: ColumnLayout {
            spacing: 0
            ScrollView {
                id: quickScroll
                readonly property bool needsScroll: quickRows.implicitHeight > availableHeight + 1
                Layout.fillWidth: true; Layout.fillHeight: true; Layout.minimumHeight: 0
                Layout.preferredHeight: quickRows.implicitHeight
                implicitHeight: quickRows.implicitHeight
                clip: true
                contentWidth: availableWidth
                contentHeight: quickRows.implicitHeight
                ScrollBar.vertical.policy: needsScroll ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
                ColumnLayout {
                    id: quickRows
                    width: quickScroll.availableWidth - (quickScroll.needsScroll ? Math.max(12, quickScroll.ScrollBar.vertical.width + 6) : 0)
                    spacing: 0
                    RowLayout {
                        Layout.fillWidth: true
                        Layout.bottomMargin: 6
                        spacing: 6
                        MenuHeading { objectName: "controlCenterHeading"; text: qsTr("控制中心") }
                        Views.ViewButton {
                            objectName: "fullscreenButton"
                            horizontalPadding: 10; implicitHeight: 30
                            text: root.titleBarVisible ? qsTr("进入全屏") : qsTr("退出全屏")
                            onClicked: {
                                quickSettingsMenu.close()
                                client.toggleFullscreen()
                            }
                        }
                        Item {
                            visible: root.canControl
                            implicitWidth: superScreenButton.implicitWidth
                            implicitHeight: superScreenButton.implicitHeight
                            HoverHandler { id: superScreenHover }
                            ToolTip {
                                id: superScreenHint
                                visible: quickSettingsMenu.opened && (superScreenButton.hovered || superScreenHover.hovered)
                                delay: 250; timeout: 8000
                                width: Math.min(implicitWidth, 340, root.width - 16)
                                y: superScreenButton.height + 8
                                padding: 10
                                text: client.superScreenError || (client.superScreenBusy ? qsTr("正在切换显示器")
                                    : client.superScreenActive ? qsTr("点击退出超级屏并恢复宿主物理显示器")
                                    : client.superScreenSupported ? qsTr("仅使用宿主虚拟显示器")
                                    : qsTr("宿主未安装虚拟屏驱动（需安装 SudoVDA）"))
                                contentItem: Views.PlainLabel {
                                    text: superScreenHint.text; wrapMode: Text.Wrap; font.pixelSize: Views.Theme.caption
                                    color: client.superScreenError ? Views.Theme.glassDanger : Views.Theme.glassText
                                }
                                background: Rectangle { color: Views.Theme.glass; border.color: Views.Theme.glassBorder; radius: Views.Theme.radius }
                            }
                            OptionButton {
                                id: superScreenButton
                                objectName: "superScreenButton"
                                anchors.fill: parent
                                text: client.superScreenBusy ? qsTr("切换中…") : client.superScreenActive ? qsTr("超级屏 · 开") : qsTr("超级屏")
                                highlighted: client.superScreenActive
                                enabled: !client.superScreenBusy && (client.superScreenSupported || client.superScreenActive)
                                onClicked: client.setSuperScreen(!client.superScreenActive)
                            }
                        }
                    }
                    Views.KleinGroup {
                        padding: 10
                        Views.ViewportControls {
                            Layout.fillWidth: true
                            viewport: client
                        }
                    }
                    Views.KleinGroup {
                        Layout.topMargin: 8
                        padding: 10
                        MenuLink {
                            objectName: "qualityButton"; glyph: "sliders"; text: qsTr("画质")
                            summary: (root.media.bitrateMbps ? root.media.bitrateMbps + " Mbps" : qsTr("自动"))
                                + " · " + (root.media.fpsCap ? root.media.fpsCap + " fps" : qsTr("匹配本机"))
                            onClicked: root.openMenu(qualityMenu)
                        }
                        MenuLink {
                            objectName: "audioButton"; glyph: "volume"; text: qsTr("音频")
                            summary: !client.session.audioAvailable ? qsTr("未启用")
                                : client.session.audioMuted ? qsTr("静音") : root.media.audioVolume + "%"
                            onClicked: root.openMenu(audioMenu)
                        }
                        MenuLink {
                            objectName: "displayButton"; glyph: "monitor"; text: qsTr("显示器与光标")
                            visible: root.canControl
                            summary: root.mode.width && root.mode.height ? root.mode.width + " × " + root.mode.height : ""
                            onClicked: root.openMenu(menu)
                        }
                        MenuLink {
                            objectName: "clipboardButton"; glyph: "clipboard"; text: qsTr("剪贴板")
                            visible: client.clipboardControlsSupported
                            summary: client.clipboardStatusText
                            onClicked: root.openMenu(clipboardMenu)
                        }
                        MenuLink {
                            objectName: "viewerFileManager"; glyph: "folder"
                            visible: root.canControl && client.session.phase === "connected" && root.fileManagerAvailable
                            text: qsTr("文件管理"); summary: ""
                            onClicked: {
                                quickSettingsMenu.close()
                                root.fileManagerRequested()
                            }
                        }
                    }
                    Views.KleinGroup {
                        Layout.topMargin: 8
                        padding: 10
                        Views.KleinSwitch {
                            objectName: "hudToggleButton"
                            Layout.fillWidth: true; Layout.preferredHeight: 38; trailingIndicator: true
                            text: qsTr("状态浮窗")
                            checked: client.hudVisible
                            onToggled: client.setHudVisible(checked)
                        }
                        Views.KleinSwitch {
                            objectName: "hudExpandedSwitch"
                            Layout.fillWidth: true; Layout.preferredHeight: 38; trailingIndicator: true
                            text: qsTr("显示更多信息")
                            checked: root.media.hudExpanded
                            onToggled: client.setHudPrefs(client.hudVisible, checked, -1, -1)
                        }
                        RowLayout {
                            Layout.fillWidth: true; Layout.preferredHeight: 38; spacing: 12
                            Views.PlainLabel { text: qsTr("背景深度") }
                            Views.KleinSlider {
                                id: hudOpacitySlider
                                objectName: "hudOpacitySlider"
                                Accessible.name: qsTr("背景深度")
                                Layout.fillWidth: true
                                from: 20; to: 100; stepSize: 5; snapMode: Slider.SnapAlways
                                live: true
                                value: client.hudOpacity * 100
                                onMoved: client.hudOpacity = value / 100
                            }
                            Views.PlainLabel {
                                Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                                text: Math.round(hudOpacitySlider.value) + "%"
                                color: Views.Theme.secondary; font.pixelSize: Views.Theme.compact
                            }
                        }
                    }
                }
            }
            // Keep the session exit reachable even when preferences must scroll.
            Divider { Layout.topMargin: 10; Layout.bottomMargin: 10 }
            RowLayout {
                Layout.fillWidth: true
                Views.ViewButton {
                    visible: root.canControl
                    text: "Ctrl+Alt+Del"
                    onClicked: {
                        quickSettingsMenu.close()
                        client.sas()
                    }
                }
                Item { Layout.fillWidth: true }
                Views.ViewButton {
                    objectName: "disconnectButton"
                    text: qsTr("断开连接"); variant: "danger"
                    onClicked: root.finish(true)
                }
            }
        }
    }
    ViewerPage {
        id: clipboardMenu; objectName: "clipboardMenu"
        pageTitle: qsTr("剪贴板")
        Views.KleinSwitch {
            objectName: "clipboardSwitch"
            Layout.fillWidth: true; trailingIndicator: true
            text: qsTr("图文剪贴板同步")
            checked: client.clipboardEnabled
            enabled: client.clipboardAvailable
            onToggled: client.setClipboardSyncEnabled(checked)
        }
        MenuCaption { text: qsTr("双向同步文字和图片") }
        Views.StatusBadge {
            objectName: "clipboardStatus"
            Layout.topMargin: 4
            text: qsTr("状态：%1").arg(client.clipboardStatusText)
            tone: client.clipboardEffective ? "online" : client.clipboardEnabled ? "warning" : "neutral"
        }
        MenuCaption {
            visible: text.length > 0
            text: client.clipboardError; color: Views.Theme.danger
        }
    }
    ViewerPage {
        id: qualityMenu; objectName: "qualityMenu"
        pageTitle: qsTr("画质")
        MediaPrefsEditor {
            Layout.fillWidth: true
            prefs: root.media; audio: false
            experimentalFeatures: !!root.media.experimentalFeatures
            monitorRefreshHz: client.monitorRefreshHz
            inSession: true
            stats: root.stats
            measuredMbps: (root.stats.bitrateKbps || 0) / 1000
            onEdited: change => client.applyMediaPrefs(change)
        }
        MenuCaption {
            visible: !!text; padding: 8
            text: root.media.notice || ""
            background: Rectangle {
                color: Views.Theme.warningBg; border.color: Views.Theme.warningBorder; radius: Views.Theme.smallRadius
            }
        }
    }
    ViewerPage {
        id: audioMenu; objectName: "audioMenu"
        pageTitle: qsTr("音频")
        onOpened: client.listAudioOutputs()
        MenuCaption {
            visible: client.audioOutputControlsSupported
            text: qsTr("播放设备 · 仅此设备")
        }
        Views.AudioOutputSelector {
            id: viewerOutput; objectName: "viewerAudioOutput"
            visible: client.audioOutputControlsSupported
            Layout.fillWidth: true; Layout.minimumWidth: 0
            compact: true; allowInherit: true
            inheritedDeviceId: root.output.override || root.output.status === "switching"
                ? root.globalOutputId : root.output.effectiveRequestedId || ""
            selectedMode: !root.output.override ? "inherit" : root.output.overrideDeviceId ? "pinned" : "default"
            selectedDeviceId: root.output.overrideDeviceId || ""
            supported: !!root.output.supported
            outputs: root.output.outputs || []
            status: root.output.status || "idle"
            requestedId: root.output.effectiveRequestedId || ""
            activeId: root.output.activeId || ""
            activeName: root.output.activeName || ""
            errorText: root.output.error || ""
            onChosen: id => client.setAudioOutput(id)
            onRefreshRequested: client.listAudioOutputs()
        }
        MenuCaption { visible: !client.session.audioAvailable; text: qsTr("当前会话未启用音频") }
        RowLayout {
            Layout.fillWidth: true; spacing: 12
            Views.ViewButton {
                objectName: "audioMenuMute"; enabled: !!client.session.audioAvailable
                text: client.session.audioMuted ? qsTr("取消静音") : qsTr("静音")
                selected: !!client.session.audioMuted
                onClicked: client.setMuted(!client.session.audioMuted)
            }
            Views.KleinSlider {
                id: volume
                objectName: "audioVolumeSlider"; Accessible.name: qsTr("播放音量")
                Layout.fillWidth: true
                from: 0; to: 100; stepSize: 1
                property int pendingVolume: -1
                function flushVolume() {
                    volumeTimer.stop()
                    const next = pendingVolume
                    pendingVolume = -1
                    if (next >= 0) client.setAudioVolume(next)
                }
                Binding {
                    target: volume; property: "value"; value: root.media.audioVolume
                    when: !volume.pressed; restoreMode: Binding.RestoreNone
                }
                Timer { id: volumeTimer; objectName: "audioVolumeTimer"; interval: 80; onTriggered: volume.flushVolume() }
                onMoved: {
                    pendingVolume = Math.round(value)
                    if (pendingVolume === 0 || !pressed) flushVolume()
                    else if (!volumeTimer.running) volumeTimer.start()
                }
                onPressedChanged: if (!pressed) flushVolume()
            }
            Views.PlainLabel {
                Layout.preferredWidth: 44; horizontalAlignment: Text.AlignRight
                color: Views.Theme.secondary; font.pixelSize: Views.Theme.compact
                text: Math.round(volume.value) + "%"
            }
        }
        Divider {}
        MediaPrefsEditor {
            Layout.fillWidth: true
            experimentalFeatures: !!root.media.experimentalFeatures
            prefs: root.media; quality: false; showOutputSelector: false
            onEdited: change => client.applyMediaPrefs(change)
        }
    }
    ViewerPage {
        id: menu; objectName: "displayMenu"
        pageTitle: qsTr("显示器与光标")
        RowLayout {
            visible: canvas.actualSize
            Layout.fillWidth: true; Layout.preferredHeight: 38
            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("手动缩放") }
            OptionButton {
                objectName: "zoomOutButton"
                text: "−"; Accessible.name: qsTr("缩小")
                enabled: canvas.zoomFactor > 0.25
                onClicked: canvas.setZoomFactor(canvas.zoomFactor / 1.15)
            }
            Views.PlainLabel {
                Layout.preferredWidth: 48
                horizontalAlignment: Text.AlignHCenter
                font.pixelSize: Views.Theme.compact
                text: Math.round(canvas.zoomFactor * 100) + "%"
            }
            OptionButton {
                objectName: "zoomInButton"
                text: "+"; Accessible.name: qsTr("放大")
                enabled: canvas.zoomFactor < 4
                onClicked: canvas.setZoomFactor(canvas.zoomFactor * 1.15)
            }
        }
        MenuCaption {
            visible: client.superScreenActive
            padding: 8; color: Views.Theme.accentText
            text: qsTr("超级屏已开启。以下设置仅调节虚拟屏，物理屏默认设置保持不变。")
            background: Rectangle { color: Views.Theme.tint; radius: Views.Theme.smallRadius }
        }
        Views.ViewButton {
            Layout.fillWidth: true
            text: {
                const monitor = client.monitor
                const size = monitor.controllerWidth && monitor.controllerHeight
                    ? monitor.controllerWidth + " × " + monitor.controllerHeight : ""
                const scale = monitor.controllerDpiPercent ? monitor.controllerDpiPercent + "%" : ""
                const details = [size, scale].filter(Boolean).join(" · ")
                return details ? qsTr("跟随当前显示屏 (%1)").arg(details) : qsTr("跟随当前显示屏")
            }
            onClicked: client.applyDisplay({resolutionMode:"follow_controller",dpiMode:"follow_controller"})
        }
        Views.ViewButton {
            Layout.fillWidth: true
            text: qsTr("跟随被控端（保持原设置）")
            onClicked: client.applyDisplay({resolutionMode:"keep",dpiMode:"keep"})
        }
        Divider { Layout.topMargin: 4 }
        Views.PlainLabel { visible: !!root.state.resolutions?.length; text: qsTr("分辨率与刷新率"); font.weight: Font.DemiBold }
        Repeater {
            model: root.state.resolutions || []
            delegate: ColumnLayout {
                id: res
                required property var modelData
                Layout.fillWidth: true
                MenuCaption {
                    text: (root.mode.width === res.modelData.Width && root.mode.height === res.modelData.Height ? "✓ " : "")
                        + res.modelData.Width + " × " + res.modelData.Height
                }
                Flow {
                    Layout.fillWidth: true
                    spacing: 6
                    Repeater {
                        model: res.modelData.RefreshRatesHz && res.modelData.RefreshRatesHz.length ? res.modelData.RefreshRatesHz : [0]
                        delegate: OptionButton {
                            required property int modelData
                            text: modelData ? modelData+" Hz" : qsTr("默认")
                            highlighted: root.mode.width === res.modelData.Width && root.mode.height === res.modelData.Height && root.mode.refreshHz === modelData
                            onClicked: client.applyDisplay({resolutionMode:"custom",customWidth:res.modelData.Width,
                                                                customHeight:res.modelData.Height,refreshHz:modelData})
                        }
                    }
                }
            }
        }
        Views.PlainLabel { Layout.topMargin: 6; text: qsTr("缩放（Windows DPI）"); font.bold: true }
        MenuCaption {
            visible: !root.dpi.supported || !root.dpi.availablePercents?.length
            text: !root.dpi.supported ? qsTr("被控端不支持更改缩放")
                : root.dpi.currentPercent ? qsTr("当前缩放 %1%").arg(root.dpi.currentPercent) : qsTr("暂无可选缩放比例")
        }
        Flow {
            visible: !!root.dpi.supported && !!root.dpi.availablePercents?.length
            Layout.fillWidth: true
            spacing: 6
            Repeater {
                model: root.dpi.supported ? root.dpi.availablePercents || [] : []
                delegate: OptionButton {
                    required property int modelData
                    text: modelData+"%" + (modelData === root.dpi.recommendedPercent ? qsTr(" 推荐") : "")
                    highlighted: modelData === root.dpi.currentPercent
                    onClicked: client.applyDisplay({dpiMode:"custom",customDpiPercent:modelData})
                }
            }
        }
        Divider { Layout.topMargin: 6 }
        Views.PlainLabel { text: qsTr("光标"); font.bold: true }
        MenuCaption {
            objectName: "cursorModeLabel"
            text: client.cursorInVideo ? qsTr("当前模式：画面内置（虚拟屏无独立硬件光标）")
                : qsTr("当前模式：主控端本地（低延迟）")
        }
        Views.KleinSwitch {
            objectName: "localCursorOverlaySwitch"
            Layout.fillWidth: true; trailingIndicator: true
            text: qsTr("画面内置光标时叠加本地鼠标")
            checked: client.localCursorOverlay
            onToggled: client.localCursorOverlay = checked
        }
        MenuCaption {
            text: qsTr("本地光标响应更快。快速移动时可能出现双光标残影。")
        }
        Divider { Layout.topMargin: 4 }
        Views.ViewButton {
            Layout.fillWidth: true
            text: client.superScreenActive ? qsTr("退出超级屏并恢复默认") : qsTr("恢复原显示")
            enabled: !client.superScreenBusy && (client.superScreenActive || !!root.state.hasBaseline)
            onClicked: client.restoreDisplay()
        }
        MenuCaption {
            visible: text.length > 0
            color: root.result.error ? Views.Theme.danger : Views.Theme.secondary
            text: root.result.error || (root.state.pendingUnlock ? qsTr("被控端当前锁屏，解锁后自动应用")
                : root.result.degradedReason === "unsupported_physical_mode"
                ? qsTr("被控端物理显示器不支持所选分辨率，已保持原分辨率并对齐缩放") : "")
        }
    }
}
