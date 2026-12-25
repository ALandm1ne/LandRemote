import QtQuick
import QtQuick.Controls.Basic
import QtTest
import ".." as Views

Item {
    id: harness
    width: 640; height: 480
    property int remoteEvents: 0
    Item {
        id: viewer
        anchors.fill: parent
        Keys.onPressed: event => { harness.remoteEvents++; event.accepted = true }
        Keys.onReleased: event => { harness.remoteEvents++; event.accepted = true }
        MouseArea {
            anchors.fill: parent; acceptedButtons: Qt.AllButtons
            onPressed: harness.remoteEvents++
            onWheel: harness.remoteEvents++
        }
    }
    Views.SessionControlCenter { id: menu; returnFocusTo: viewer }
    QtObject {
        id: localViewport
        property string scaleMode: "fit"
        property bool manualZoom: false
        property real effectiveScale: 1.15
        property bool pannable: false
        property bool edgePanEnabled: false
        property int resets: 0
        function resetPan() { ++resets }
    }
    SignalSpy { id: intents; target: menu; signalName: "actionRequested" }
    TestCase {
        name: "SessionControlCenter"; when: windowShown
        function init() {
            failOnWarning(/.?/)
            viewer.forceActiveFocus(); harness.remoteEvents = 0; intents.clear()
            menu.sessionId = "viewer-a"; menu.actions = []
            menu.open(); tryCompare(menu, "opened", true); verify(menu.blocksRemoteInput)
        }
        function cleanup() {
            menu.close(); tryCompare(menu, "visible", false)
            menu.viewport = null
            Views.Theme.darkMode = false
        }
        function test_viewport_data() {
            return [{tag: "light", dark: false}, {tag: "dark", dark: true}]
        }
        function test_viewport(row) {
            Views.Theme.darkMode = row.dark
            localViewport.scaleMode = "fit"
            localViewport.manualZoom = false
            localViewport.pannable = localViewport.edgePanEnabled = false
            localViewport.resets = 0
            menu.viewport = localViewport
            const panel = findChild(menu.contentItem, "sessionPanel")
            const fit = findChild(panel, "viewportFitButton")
            const actual = findChild(panel, "viewportModeButton")
            const fill = findChild(panel, "viewportFillButton")
            const toggle = findChild(panel, "edgePanSwitch")
            const reset = findChild(panel, "resetPanButton")
            tryVerify(() => fit.visible && fit.width > 0 && fit.highlighted)
            waitForRendering(panel)
            compare(panel.width, 368)
            verify(!toggle.visible && !reset.visible)
            mouseClick(actual)
            compare(localViewport.scaleMode, "actual_1to1")
            verify(actual.highlighted && !fit.highlighted && !fill.highlighted)
            verify(!toggle.visible && !reset.visible)
            const manual = findChild(panel, "manualZoomLabel")
            localViewport.manualZoom = true
            verify(!actual.highlighted && manual.visible)
            verify(manual.text.includes("115%"))
            localViewport.manualZoom = false
            verify(actual.highlighted && !manual.visible)
            localViewport.pannable = true
            tryVerify(() => toggle.visible && reset.visible && toggle.width > 0)
            waitForRendering(panel)
            compare(panel.width, 368)
            mouseClick(toggle)
            verify(localViewport.edgePanEnabled)
            mouseClick(reset)
            compare(localViewport.resets, 1)
            mouseClick(fill)
            compare(localViewport.scaleMode, "fill")
            verify(fill.highlighted && !actual.highlighted && !fit.highlighted)
            verify(toggle.checked && toggle.visible && reset.visible)

            menu.actions = Array.from({length: 12}, (_, i) => ({id: "item" + i, label: "操作", enabled: true}))
            const scroll = findChild(panel, "sessionScroll")
            const bar = scroll.ScrollBar.vertical
            tryVerify(() => bar.visible && bar.width > 0)
            waitForRendering(panel)
            compare(panel.width, 368)
            for (const control of [fit, actual, fill, toggle, reset]) {
                verify(control.width >= control.implicitWidth)
                verify(control.mapToItem(bar, control.width, 0).x <= -6)
            }
            mouseClick(fit)
            compare(localViewport.scaleMode, "fit")
            verify(fit.highlighted && !actual.highlighted && !fill.highlighted)
            verify(!toggle.visible && !reset.visible)
            compare(panel.width, 368)
            compare(harness.remoteEvents, 0)
            compare(intents.count, 0)
        }
        function test_localInputAndReturnFocus() {
            // The sink must receive nothing until the local shield has closed.
            keyClick(Qt.Key_F); keyClick(Qt.Key_Tab); keyClick(Qt.Key_G)
            mouseClick(viewer, 2, 2, Qt.RightButton); mouseWheel(viewer, 2, 2, 0, 120)
            compare(harness.remoteEvents, 0); verify(menu.opened)
            keyPress(Qt.Key_Escape); verify(menu.blocksRemoteInput); keyRelease(Qt.Key_Escape)
            tryCompare(menu, "visible", false); tryCompare(viewer, "activeFocus", true)
            compare(harness.remoteEvents, 0); compare(intents.count, 0)
            keyClick(Qt.Key_H); compare(harness.remoteEvents, 2)
        }
        function test_explicitCapabilities() {
            menu.actions = [{id: "one", label: "<b>原文</b>", enabled: true},
                            {id: "two", label: "无授权"}]
            const one = findChild(menu.contentItem, "sessionAction.one")
            const two = findChild(menu.contentItem, "sessionAction.two")
            tryVerify(() => one.width > 0 && two.y > one.y)
            compare(one.contentItem.textFormat, Text.PlainText); verify(!two.enabled)
            mouseClick(two); compare(intents.count, 0); mouseClick(one); compare(intents.count, 1)
            compare(intents.signalArguments[0][0], "viewer-a"); compare(intents.signalArguments[0][1], "one")
            menu.actions = []; tryVerify(() => !findChild(menu.contentItem, "sessionAction.one"))
            menu.sessionId = "viewer-b"; tryCompare(menu, "visible", false)
        }
        function test_isolatedSessionActions() {
            const panel = findChild(menu.contentItem, "sessionPanel")
            const back = findChild(menu.contentItem, "closeCenter")
            tryCompare(panel, "width", 368)
            tryCompare(back, "activeFocus", true)
            menu.actions = [{id: "disconnect", label: "断开连接", enabled: true},
                            {id: "stats", label: "会话状态", enabled: true},
                            {id: "lock", label: "远端锁定", enabled: false}]
            const stats = findChild(panel, "sessionAction.stats")
            const divider = findChild(panel, "sessionActionDivider")
            const end = findChild(panel, "sessionAction.disconnect")
            const lock = findChild(panel, "sessionAction.lock")
            tryVerify(() => divider.visible && divider.y >= stats.y + stats.height && end.y > divider.y)
            compare(panel.width, 368)
            compare(end.variant, "danger"); compare(lock.variant, "danger")
            mouseClick(lock); compare(intents.count, 0)
            mouseClick(end); compare(intents.count, 1)
            compare(intents.signalArguments[0][1], "disconnect")
            mouseClick(back); tryCompare(viewer, "activeFocus", true)
            compare(harness.remoteEvents, 0)
        }
        function test_outsideDismissal() {
            mouseClick(viewer, 2, 2); tryCompare(menu, "visible", false)
            compare(harness.remoteEvents, 0); compare(intents.count, 0); tryCompare(viewer, "activeFocus", true)
        }
    }
}
