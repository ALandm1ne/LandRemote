pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Window
import QtQuick.Controls.Basic
import QtQuick.Layouts
import LandRemote.Viewer 1.0
import "../components" as Views

Item {
    id: chrome
    required property Window root
    required property RemoteViewerController client
    required property D3D11SurfaceItem canvas
    readonly property var menus: [quickSettingsMenu, viewportMenu, hudMenu, menu, qualityMenu, audioMenu, clipboardMenu]
    readonly property bool popupActive: menus.some(popup => popup.visible) || viewerOutput.popupOpen
        || displayControls.popupOpen
    readonly property bool localUiActive: popupActive || (!client.relativeMouseActive && root.titleBarVisible
            && (titleBarHover.hovered || root.captionHovered || root.maximizeHovered))
        || (hScroll.visible && (hScroll.hovered || hScroll.pressed))
        || (vScroll.visible && (vScroll.hovered || vScroll.pressed))
    readonly property real titleHeight: root.titleBarVisible ? viewerTitleBar.height : 0
    readonly property real captionEnd: quickSettingsButton.x
    readonly property rect maximizeButtonRect: windowButtons.maximizeButtonRect

    component ShortcutButton: Views.ViewButton {
        required property string actionKey
        readonly property string hint: client.shortcuts[actionKey] === "disabled" ? "" : client.shortcuts[actionKey]
        Accessible.description: hint
        ToolTip.visible: hovered && hint.length > 0
        ToolTip.delay: 300
        ToolTip.text: hint
    }

    // Reserve space for the visible HUD once per opening. Updating live counters
    // or switching pages must never move a control out from under the pointer.
    property real menuRightInset: Views.Theme.spaceSM
    function openMenu(next) {
        if (!root.titleBarVisible) return
        if (!popupActive)
            menuRightInset = hud.visible ? hud.width + hud.anchors.rightMargin + Views.Theme.spaceMD : Views.Theme.spaceSM
        next.open()
        closeAllMenus(next)
    }
    function closeAllMenus(except) {
        for (const popup of menus)
            if (popup !== except && popup.visible) popup.close()
    }

    // Keep this opaque sibling of the video independent of the decoder and HUD.
    Rectangle {
        id: veil
        objectName: "safetyVeil"
        anchors.fill: parent
        anchors.topMargin: chrome.titleHeight
        color: Views.Theme.videoCanvas
        visible: client.safetyVeil
    }
    Views.PlainLabel {
        anchors.centerIn: veil
        width: Math.min(implicitWidth, root.width - 40)
        padding: 14; wrapMode: Text.Wrap; horizontalAlignment: Text.AlignHCenter
        visible: veil.visible || client.error.length > 0 || client.session.phase !== "connected"
        text: client.error || (client.session.phase === "reconnecting" ? qsTr("正在重新连接…")
                                 : client.session.reason || qsTr("正在等待远程画面…"))
        color: client.error ? Views.Theme.glassDanger : Views.Theme.glassText
        background: Rectangle {
            color: Views.Theme.glass; radius: Views.Theme.radius
            border.color: client.error ? Views.Theme.danger : Views.Theme.glassBorder
        }
    }

    // Passive video overlay. Never enter local UI mode or intercept remote input.
    SequentialAnimation {
        id: exitHintAnimation
        PropertyAction { target: exitHint; property: "opacity"; value: 1 }
        PauseAnimation { duration: 2400 }
        NumberAnimation { target: exitHint; property: "opacity"; to: 0; duration: Views.Theme.motion }
    }
    Connections {
        target: chrome.root
        function onVisibilityChanged() {
            if (chrome.root.visibility === Window.FullScreen) exitHintAnimation.restart()
            else exitHintAnimation.stop()
        }
    }
    component ExitHint: Views.PlainLabel {
        enabled: false
        anchors.horizontalCenter: parent.horizontalCenter
        anchors.bottom: parent.bottom
        width: Math.min(implicitWidth, parent.width - 2 * Views.Theme.spaceLG)
        padding: Views.Theme.spaceSM
        leftPadding: Views.Theme.spaceMD
        rightPadding: Views.Theme.spaceMD
        horizontalAlignment: Text.AlignHCenter
        wrapMode: Text.Wrap
        font.pixelSize: Views.Theme.compact
        color: Views.Theme.glassText
        background: Rectangle {
            radius: Views.Theme.radius
            color: Views.Theme.glass
            border.color: Views.Theme.glassBorder
        }
    }
    ExitHint {
        id: exitHint
        objectName: "fullscreenExitHint"
        visible: exitHintAnimation.running && !client.relativeMouseActive
        anchors.bottomMargin: Views.Theme.spaceXXL
        onTextChanged: if (chrome.root.visibility === Window.FullScreen) exitHintAnimation.restart()
        text: client.shortcuts.fullscreen === "disabled"
            ? qsTr("全屏快捷键已关闭，可通过系统托盘「退出远控全屏」返回窗口模式")
            : qsTr("按 %1 退出全屏").arg(client.shortcuts.fullscreen)
    }
    ExitHint {
        objectName: "relativeMouseExitHint"
        visible: client.relativeMouseActive
        anchors.bottomMargin: Views.Theme.spaceSM
        text: qsTr("已锁定相对鼠标 · 按 Ctrl+Alt+G 释放")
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
        anchors.left: veil.left
        anchors.right: veil.right
        anchors.rightMargin: vScroll.visible ? vScroll.width : 0
        anchors.bottom: veil.bottom
        orientation: Qt.Horizontal
        visible: !veil.visible && !client.relativeMouseActive && client.scrollSize.x < 1
        size: client.scrollSize.x
        position: client.scrollPosition.x
        onPositionChanged: if (pressed) client.setScrollPosition(position, client.scrollPosition.y)
    }
    ViewportScrollBar {
        id: vScroll
        objectName: "verticalScrollBar"
        anchors.top: veil.top
        anchors.bottom: veil.bottom
        anchors.bottomMargin: hScroll.visible ? hScroll.height : 0
        anchors.right: veil.right
        orientation: Qt.Vertical
        visible: !veil.visible && !client.relativeMouseActive && client.scrollSize.y < 1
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
    Rectangle {
        id: viewerTitleBar
        objectName: "viewerTitleBar"
        visible: root.titleBarVisible
        width: parent.width
        // The canvas below must start on a physical pixel, even at 125% DPI.
        height: Math.round(36 * client.windowDpr) / client.windowDpr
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
                textRole: "numeric"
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
            onClicked: chrome.openMenu(quickSettingsMenu)
        }
        WindowControls {
            id: windowButtons
            anchors.right: parent.right
            targetWindow: root
            buttonWidth: root.width < 520 ? 34 : 44
            buttonHeight: viewerTitleBar.height - 1
            onCloseRequested: root.finish(true)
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
        x: Math.max(Views.Theme.spaceSM,
                    Math.min(quickSettingsButton.x + quickSettingsButton.width, root.width - chrome.menuRightInset) - width)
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
        onOpened: backButton.forceActiveFocus()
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
                    onClicked: chrome.openMenu(quickSettingsMenu)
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
        implicitHeight: Views.Theme.rowHeight
        variant: "quiet"; horizontalPadding: Views.Theme.spaceXS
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
        onOpened: fullscreenButton.forceActiveFocus()
        contentItem: Views.ControlCenterContent {
            viewport: client
            viewerShortcuts: client.shortcuts
            // Prefer a live decision over the one-use viewerSession snapshot.
            remoteHostUpdate: {
                const live = client["remoteHostUpdate"]
                if (live && Object.keys(live).length > 0) return live
                const sessionUpdate = client.session.remoteHostUpdate
                if (sessionUpdate && Object.keys(sessionUpdate).length > 0) return sessionUpdate
                return root.descriptor.remoteHostUpdate
            }
            canRequestHostUpdate: root.canControl && client.session.phase === "connected"
                && typeof client["requestRemoteHostUpdate"] === "function"
            fileManagerName: "viewerFileManager"
            fileManagerAvailable: root.canControl && client.session.phase === "connected" && root.fileManagerAvailable
            onFileManagerRequested: {
                quickSettingsMenu.close()
                root.fileManagerRequested()
            }
            actionsAvailable: !root.ending
            actions: [
                ...(root.canControl ? [{id: "sas", buttonName: "sasButton", label: "Ctrl+Alt+Del", enabled: true}] : []),
                {id: "disconnect", buttonName: "disconnectButton", label: qsTr("断开连接"), enabled: true}
            ]
            onActionRequested: action => {
                if (action === "disconnect") root.finish(true)
                else if (action === "remoteHostUpdate" && actionsAvailable && canRequestHostUpdate
                         && remoteHostUpdate?.eligible === true) {
                    quickSettingsMenu.close()
                    client["requestRemoteHostUpdate"]()
                } else if (action === "sas" && root.canControl) {
                    quickSettingsMenu.close()
                    client.sas()
                }
            }
            headerActions: [
                ShortcutButton {
                    actionKey: "fullscreen"
                    id: fullscreenButton
                    objectName: "fullscreenButton"
                    enabled: root.canEnterFullscreen
                    horizontalPadding: 10; implicitHeight: 30
                    text: root.titleBarVisible ? qsTr("进入全屏") : qsTr("退出全屏")
                    onClicked: {
                        quickSettingsMenu.close()
                        client.toggleFullscreen()
                    }
                },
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
            ]
            navigation: Views.KleinGroup {
                variant: "plain"
                padding: Views.Theme.spaceSM
                MenuCaption {
                    visible: !root.canEnterFullscreen
                    text: qsTr("系统托盘不可用，请先在设置中启用全屏快捷键。")
                }
                MenuLink {
                    objectName: "qualityButton"; glyph: "sliders"; text: qsTr("画质")
                    summary: (root.media.bitrateMbps ? root.media.bitrateMbps + " Mbps" : qsTr("自动"))
                        + " · " + (root.media.fpsCap ? root.media.fpsCap + " fps" : qsTr("匹配本机"))
                    onClicked: chrome.openMenu(qualityMenu)
                }
                MenuLink {
                    objectName: "audioButton"; glyph: "volume"; text: qsTr("音频")
                    summary: !client.session.audioAvailable ? qsTr("未启用")
                        : client.session.audioMuted ? qsTr("静音") : root.media.audioVolume + "%"
                    onClicked: chrome.openMenu(audioMenu)
                }
                MenuLink {
                    objectName: "displayButton"; glyph: "monitor"; text: qsTr("显示器与光标")
                    visible: root.canControl
                    summary: root.mode.width && root.mode.height ? root.mode.width + " × " + root.mode.height : ""
                    onClicked: chrome.openMenu(menu)
                }
                MenuLink {
                    objectName: "clipboardButton"; glyph: "clipboard"; text: qsTr("剪贴板")
                    visible: client.clipboardControlsSupported
                    summary: client.clipboardStatusText
                    onClicked: chrome.openMenu(clipboardMenu)
                }
                MenuLink {
                    objectName: "viewportButton"; glyph: "restore"; text: qsTr("画面与窗口")
                    summary: ""
                    onClicked: chrome.openMenu(viewportMenu)
                }
                MenuLink {
                    objectName: "hudButton"; glyph: "activity"; text: qsTr("状态浮窗")
                    summary: client.hudVisible ? qsTr("已开启") : qsTr("已关闭")
                    onClicked: chrome.openMenu(hudMenu)
                }
                ColumnLayout {
                    visible: root.canControl && (client.relativeMouseSupported
                        || client.gamepadAvailable || !!client.gamepadReason)
                    Layout.fillWidth: true
                    Layout.leftMargin: Views.Theme.spaceXS
                    Layout.rightMargin: Views.Theme.spaceXS
                    spacing: 0
                    enabled: client.session.phase === "connected" && !client.safetyVeil && !root.ending
                    Divider {}
                    Views.KleinSwitch {
                        id: mouseLock
                        objectName: "relativeMouseSwitch"
                        Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                        trailingIndicator: true
                        text: qsTr("游戏锁鼠")
                        Accessible.description: lockShortcut.text
                        enabled: client.relativeMouseSupported
                        checked: quickSettingsMenu.visible && client.relativeMouseActive
                        onToggled: {
                            quickSettingsMenu.close()
                            client.toggleRelativeMouse()
                        }
                        Views.PlainLabel {
                            id: lockShortcut
                            anchors.right: mouseLock.indicator.left
                            anchors.rightMargin: Views.Theme.spaceMD
                            anchors.verticalCenter: parent.verticalCenter
                            text: "Ctrl+Alt+G"
                            textRole: "mono"; font.pixelSize: Views.Theme.caption
                            color: Views.Theme.secondary
                            padding: 2
                            leftPadding: Views.Theme.spaceSM; rightPadding: Views.Theme.spaceSM
                            background: Rectangle {
                                radius: Views.Theme.smallRadius
                                color: Views.Theme.controlSurface; border.color: Views.Theme.lineStrong
                            }
                        }
                    }
                    Views.KleinSwitch {
                        objectName: "gamepadSwitch"
                        Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight
                        trailingIndicator: true
                        text: qsTr("手柄透传")
                        Accessible.description: padStatus.text
                        enabled: client.gamepadAvailable && client.gamepadReason !== "xinput_unavailable"
                        checked: quickSettingsMenu.visible && client.gamepadEnabled
                        onToggled: {
                            const activate = checked
                            quickSettingsMenu.close()
                            client.setGamepadEnabled(activate)
                        }
                    }
                    MenuCaption {
                        id: padStatus
                        objectName: "gamepadStatus"
                        visible: text.length > 0
                        Layout.bottomMargin: Views.Theme.spaceXS
                        textRole: "numeric"
                        text: {
                            if (client.gamepadReason === "xinput_unavailable")
                                return qsTr("本机无法加载 XInput，手柄透传不可用")
                            if (!client.gamepadAvailable)
                                return client.gamepadReason === "vigembus_not_installed"
                                    ? qsTr("被控端未安装 ViGEmBus 驱动，手柄透传不可用")
                                    : qsTr("被控端暂时无法使用手柄透传")
                            if (!client.gamepadEnabled) return ""
                            if (!client.localGamepadCount) return qsTr("正在等待本机连接手柄")
                            return qsTr("本机已连接 %1 个手柄，仅透传第一个").arg(client.localGamepadCount)
                        }
                    }
                }
            }
        }
    }
    ViewerPage {
        id: viewportMenu; objectName: "viewportMenu"
        pageTitle: qsTr("画面与窗口")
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
                textRole: "numeric"
                text: Math.round(canvas.zoomFactor * 100) + "%"
            }
            OptionButton {
                objectName: "zoomInButton"
                text: "+"; Accessible.name: qsTr("放大")
                enabled: canvas.zoomFactor < 4
                onClicked: canvas.setZoomFactor(canvas.zoomFactor * 1.15)
            }
        }
        Views.KleinGroup {
            variant: "plain"
            verticalPadding: Views.Theme.spaceSM
            Views.ViewportControls {
                Layout.fillWidth: true
                viewport: client
                viewportInfo: client.viewportInfo
                settings: client.viewportSettings
            }
        }
    }
    ViewerPage {
        id: hudMenu; objectName: "hudMenu"
        pageTitle: qsTr("状态浮窗")
        Views.KleinGroup {
            variant: "plain"
            Views.KleinSwitch {
                objectName: "hudToggleButton"
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight; trailingIndicator: true
                text: qsTr("状态浮窗")
                checked: client.hudVisible
                onToggled: client.setHudVisible(checked)
            }
            Views.KleinSwitch {
                objectName: "hudExpandedSwitch"
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight; trailingIndicator: true
                text: qsTr("显示更多信息")
                checked: root.media.hudExpanded
                onToggled: client.setHudPrefs(client.hudVisible, checked, -1, -1)
            }
            RowLayout {
                Layout.fillWidth: true; Layout.preferredHeight: Views.Theme.rowHeight; spacing: 12
                Views.PlainLabel { text: qsTr("背景不透明度") }
                Views.KleinSlider {
                    id: hudOpacitySlider
                    objectName: "hudOpacitySlider"
                    Accessible.name: qsTr("背景不透明度")
                    Layout.fillWidth: true
                    from: 20; to: 100; stepSize: 5; snapMode: Slider.SnapAlways
                    live: true
                    value: client.hudOpacity * 100
                    onMoved: client.hudOpacity = value / 100
                }
                Views.PlainLabel {
                    Layout.preferredWidth: 40; horizontalAlignment: Text.AlignRight
                    textRole: "numeric"
                    text: Math.round(hudOpacitySlider.value) + "%"
                    color: Views.Theme.secondary; font.pixelSize: Views.Theme.compact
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
            color: Views.Theme.warningText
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
            ShortcutButton {
                actionKey: "mute"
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
                textRole: "numeric"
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
        MenuCaption {
            visible: client.superScreenActive
            padding: 8; color: Views.Theme.accentText
            text: qsTr("超级屏已开启。以下设置仅调节虚拟屏，物理屏默认设置保持不变。")
            background: Rectangle { color: Views.Theme.tint; radius: Views.Theme.smallRadius }
        }
        RowLayout {
            Layout.fillWidth: true
            spacing: Views.Theme.spaceSM
            Views.ViewButton {
                Layout.fillWidth: true
                text: qsTr("跟随本机屏幕")
                enabled: root.canControl && !client.superScreenBusy
                ToolTip.visible: hovered && !!ToolTip.text
                ToolTip.text: {
                    const monitor = client.monitor
                    const size = monitor.controllerWidth && monitor.controllerHeight
                        ? monitor.controllerWidth + " × " + monitor.controllerHeight : ""
                    const scale = monitor.controllerDpiPercent ? monitor.controllerDpiPercent + "%" : ""
                    return [size, scale].filter(Boolean).join(" · ")
                }
                onClicked: {
                    displayControls.reset()
                    client.applyDisplay({resolutionMode: "follow_controller", dpiMode: "follow_controller"})
                }
            }
            Views.ViewButton {
                Layout.fillWidth: true
                text: qsTr("保持被控端设置")
                enabled: root.canControl && !client.superScreenBusy
                onClicked: {
                    displayControls.reset()
                    client.applyDisplay({resolutionMode: "keep", dpiMode: "keep"})
                }
            }
        }
        Views.DisplayControls {
            id: displayControls
            displayState: root.state
            enabled: root.canControl && !client.superScreenBusy
            onApplied: change => client.applyDisplay(change)
        }
        Views.PlainLabel { text: qsTr("光标"); font.weight: Font.DemiBold }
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
