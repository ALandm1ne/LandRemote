pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Window
import LandRemote.Viewer 1.0
import "../components" as Views

Window {
    id: viewer
    required property var descriptor
    property var viewerShortcuts: ({})
    property bool trayAvailable: false
    signal finished(bool userClose)
    signal fileManagerRequested()
    property bool fileManagerAvailable: false
    property bool ending: false
    readonly property bool canControl: !!controller.session.controlAuthorized && !controller.session.readOnly
    readonly property var state: controller.display.state || ({})
    readonly property var dpi: state.dpi || ({})
    readonly property var mode: state.currentMode || ({})
    readonly property var result: controller.display.result || ({})
    readonly property var stats: controller.telemetry
    property string globalOutputId: ""
    readonly property var output: controller.audioOutputState
    readonly property var media: controller.media
    readonly property bool popupActive: chrome.popupActive
    readonly property bool titleBarVisible: viewer.visibility !== Window.FullScreen
    readonly property bool canEnterFullscreen: trayAvailable || controller.shortcuts.fullscreen !== "disabled"
    // Losing Explorer or disabling the last local shortcut must never strand
    // the user in a window with neither a caption nor an accessible exit.
    readonly property bool missingFullscreenExit: !titleBarVisible && !canEnterFullscreen
    onMissingFullscreenExitChanged: if (missingFullscreenExit) Qt.callLater(() => {
        if (missingFullscreenExit) exitFullscreen()
    })
    onTitleBarVisibleChanged: if (!titleBarVisible) chrome.closeAllMenus()
    function exitFullscreen() {
        if (!ending && visibility === Window.FullScreen) controller.toggleFullscreen()
    }
    readonly property bool darkChrome: Views.Theme.darkMode
    onDarkChromeChanged: controller.syncTheme()
    readonly property real captionHeight: popupActive || controller.relativeMouseActive ? 0 : chrome.titleHeight
    readonly property real captionEnd: captionHeight ? chrome.captionEnd : 0
    readonly property rect maximizeButtonRect: captionHeight
        ? chrome.maximizeButtonRect : Qt.rect(0, 0, 0, 0)
    property bool captionHovered: false
    property bool maximizeHovered: false
    property bool maximizePressed: false
    function toggleMaximized() {
        if (visibility === Window.Maximized) showNormal()
        else showMaximized()
    }
    readonly property bool reconnecting: controller.session.phase === "reconnecting"
    readonly property string duration: {
        const s = Math.floor(stats.sessionSeconds || 0)
        return [Math.floor(s / 3600), Math.floor(s / 60) % 60, s % 60].map(n => String(n).padStart(2, "0")).join(":")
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
        const startFullscreen = controller.open(viewer, surface, descriptor)
        showNormal()
        if (startFullscreen && canEnterFullscreen) controller.toggleFullscreen()
        requestActivate()
        surface.forceActiveFocus()
    }
    function finish(userClose, forUpdate = false) {
        if (ending) return
        ending = true
        controller.closeSession(forUpdate)
        hide()
        finished(userClose)
    }
    onClosing: event => { event.accepted = false; finish(true) }

    RemoteViewerController {
        id: controller
        objectName: "viewerController"
        shortcuts: viewer.viewerShortcuts
        localUiActive: chrome.localUiActive
        onRevealRequested: {
            if (viewer.visibility === Window.Minimized) viewer.showNormal()
            else viewer.show()
            viewer.raise()
            viewer.requestActivate()
        }
        onCloseRequested: viewer.finish(false)
    }
    D3D11SurfaceItem {
        id: surface
        anchors.left: parent.left
        anchors.right: parent.right
        anchors.top: parent.top
        anchors.topMargin: chrome.titleHeight
        anchors.bottom: parent.bottom
        focus: true
    }
    MouseArea {
        id: mouse
        objectName: "canvasMouse"
        anchors.fill: surface
        // Raw Input owns motion and button edges for the entire lock.
        enabled: !controller.relativeMouseActive
        hoverEnabled: true
        acceptedButtons: Qt.AllButtons
        function buttonIndex(b) {
            return [Qt.LeftButton,Qt.RightButton,Qt.MiddleButton,Qt.BackButton,Qt.ForwardButton].indexOf(b)+1
        }
        property point panStart
        property bool panCandidate: false
        property bool panning: false
        cursorShape: panning && !viewer.canControl ? Qt.ClosedHandCursor : Qt.ArrowCursor
        Connections {
            target: viewer
            function onCanControlChanged() { mouse.panCandidate = mouse.panning = false }
        }
        readonly property bool allowPan: enabled && viewer.active && viewer.visible && viewer.visibility !== Window.Minimized
            && !controller.localUiActive && !controller.safetyVeil && !dropZone.containsDrag
        onAllowPanChanged: if (!allowPan) panCandidate = panning = false
        // Integration and stationary-pointer replay belong to the controller.
        // QML supplies the local point only while the surface owns the gesture.
        readonly property bool edgeReady: allowPan && containsMouse && !pressed && !panCandidate
            && controller.edgePanEnabled && controller.pannable
        onExited: controller.pointerExited()
        onEdgeReadyChanged: if (!edgeReady) controller.stopEdgePan()
        onPositionChanged: m => {
            const point = Qt.point(m.x, m.y)
            if (viewer.canControl) {
                controller.pointer("move", point)
            } else if (panCandidate) {
                const dx = m.x - panStart.x, dy = m.y - panStart.y
                if (!panning && Math.abs(dx) + Math.abs(dy) < 4) return
                panning = true
                if (controller.scaleMode === "fit") surface.setActualSize(true)
                controller.panByDelta(dx, dy)
                panStart = point
            }
            if (edgeReady) controller.edgePanAt(point)
        }
        onPressed: m => {
            surface.forceActiveFocus()
            if (!viewer.canControl && allowPan && m.button === Qt.LeftButton) {
                panStart = Qt.point(m.x, m.y)
                panCandidate = true
            } else if (viewer.canControl && buttonIndex(m.button))
                controller.pointer("button",Qt.point(m.x,m.y),buttonIndex(m.button),true)
        }
        onReleased: m => {
            if (m.button === Qt.LeftButton) panCandidate = panning = false
            if (viewer.canControl && buttonIndex(m.button))
                controller.pointer("button",Qt.point(m.x,m.y),buttonIndex(m.button),false)
        }
        onCanceled: {
            panCandidate = panning = false
            controller.pointerExited()
        }
        onWheel: e => {
            const anchor = Qt.point(e.x, e.y)
            if (viewer.canControl)
                controller.pointer("wheel",anchor,0,false,e.angleDelta.x,e.angleDelta.y)
            else if (allowPan && surface.frameWidth && e.angleDelta.y) {
                const current = controller.effectiveScale
                controller.zoomAt(current * Math.pow(1.15, e.angleDelta.y / 120), anchor)
            }
        }
    }
    DropArea {
        id: dropZone
        objectName: "canvasDropArea"
        anchors.fill: surface
        enabled: viewer.canControl && !controller.safetyVeil && !viewer.popupActive && !controller.relativeMouseActive
        // Diagnostic only. Identity and hit-testing stay in C++ for the entire drag.
        property string dragRevision: ""
        function cancel() {
            if (dragRevision.length) controller.cancelDrop()
            dragRevision = ""
        }
        onEnabledChanged: if (!enabled) cancel()
        onEntered: drag => {
            controller.stopEdgePan()
            dragRevision = drag.hasUrls ? controller.beginDrop() : ""
            drag.accepted = dragRevision.length > 0
        }
        onExited: cancel()
        onDropped: drop => {
            if (drop.hasUrls && controller.drop(drop.urls, Qt.point(drop.x, drop.y)))
                drop.acceptProposedAction()
            else drop.accepted = false
            cancel()
        }
        Rectangle {
            anchors.fill: parent
            visible: dropZone.containsDrag
            color: Qt.alpha(Views.Theme.accent, 0.12)
            border.color: Views.Theme.accent
            border.width: 3
        }
    }
    ViewerChrome {
        id: chrome
        anchors.fill: parent
        root: viewer
        client: controller
        canvas: surface
    }
}
