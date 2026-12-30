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
    SignalSpy { id: files; target: menu; signalName: "fileManagerRequested" }
    Component {
        id: displayFixture
        Views.DisplayControls { width: 318 }
    }
    TestCase {
        name: "SessionControlCenter"; when: windowShown
        function init() {
            failOnWarning(/.?/)
            viewer.forceActiveFocus(); harness.remoteEvents = 0; intents.clear(); files.clear()
            menu.sessionId = "viewer-a"; menu.actions = []
            menu.fileManagerAvailable = false
            menu.remoteHostUpdate = null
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
            const pan = findChild(panel, "sessionPanOptions")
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
            tryVerify(() => pan.visible && pan.width > 0)
            verify(!toggle.visible && !reset.visible)
            waitForRendering(panel)
            mouseClick(pan)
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
        function test_remoteHostUpdate() {
            const notice = findChild(menu.contentItem, "remoteHostUpdateNotice")
            const button = findChild(menu.contentItem, "remoteHostUpdateButton")
            verify(!notice.visible && !button.visible)
            for (const eligible of [false, "true", 1, undefined]) {
                menu.remoteHostUpdate = {eligible}
                verify(!notice.visible && !button.enabled)
            }
            menu.remoteHostUpdate = {eligible: true}
            tryVerify(() => notice.visible && button.visible && button.enabled && button.width > 0)
            compare(button.text, "远程更新宿主")
            mouseClick(button)
            compare(intents.count, 1)
            compare(intents.signalArguments[0][0], "viewer-a")
            compare(intents.signalArguments[0][1], "remoteHostUpdate")
            menu.remoteHostUpdate = {eligible: false}
            verify(!notice.visible && !button.enabled)
            compare(harness.remoteEvents, 0)
        }
        function test_displayCapabilities() {
            menu.close()
            tryCompare(menu, "visible", false)
            const current = {width: 1920, height: 1080, refreshHz: 60}
            const controls = createTemporaryObject(displayFixture, harness, {
                displayState: {currentMode: current, dpi: {supported: false, currentPercent: 100}}
            })
            verify(controls)
            const resolution = findChild(controls, "displayResolution")
            const rate = findChild(controls, "displayRefresh")
            const scale = findChild(controls, "displayDpi")
            const apply = findChild(controls, "applyDisplayButton")
            verify(!resolution.enabled && !rate.enabled && !scale.enabled && !apply.enabled)
            verify(resolution.displayText.includes("1920 × 1080"))
            const options = [
                {Width: 1920, Height: 1080, RefreshRatesHz: [60, 120]},
                {Width: 2560, Height: 1440, RefreshRatesHz: []},
                {Width: 3840, Height: 2160, RefreshRatesHz: [30, 60]}
            ]
            const dpi = {supported: true, currentPercent: 100, recommendedPercent: 125, availablePercents: [100, 125]}
            controls.displayState = {currentMode: current, resolutions: options, dpi: dpi}
            compare(resolution.currentIndex, 0)
            verify(scale.textAt(1).includes("推荐"))
            resolution.activated(1)
            compare(rate.count, 1)
            compare(rate.displayText, "默认")
            verify(apply.enabled)
            resolution.activated(2)
            compare(rate.count, 2)
            compare(rate.displayText, "60 Hz")
            scale.activated(1)
            // A fresh snapshot with the same mode must preserve non-zero
            // picker indices, including a pending custom resolution.
            controls.displayState = JSON.parse(JSON.stringify(controls.displayState))
            compare(resolution.currentIndex, 2)
            compare(rate.currentIndex, 1)
            compare(scale.currentIndex, 1)
            compare(rate.displayText, "60 Hz")
            compare(scale.displayText, "125% · 推荐")
            rate.activated(0)
            let change = null
            controls.applied.connect(value => change = value)
            mouseClick(apply)
            compare(change, {resolutionMode: "custom", customWidth: 3840, customHeight: 2160,
                             refreshHz: 30, dpiMode: "custom", customDpiPercent: 125})
            verify(!apply.enabled)
            resolution.activated(2)
            verify(apply.enabled)
            controls.displayState = {currentMode: current, resolutions: options.slice(0, 1), dpi: dpi}
            verify(!apply.enabled)
            compare(resolution.currentIndex, 0)
            compare(rate.currentIndex, 0)
            scale.activated(1)
            verify(apply.enabled)
            mouseClick(apply)
            compare(change, {dpiMode: "custom", customDpiPercent: 125})
            controls.displayState = {
                currentMode: {width: 3840, height: 2160, refreshHz: 60},
                resolutions: options,
                dpi: Object.assign({}, dpi, {currentPercent: 125})
            }
            controls.displayState = Object.assign({}, controls.displayState, {hasBaseline: true})
            compare(resolution.currentIndex, 2)
            compare(rate.currentIndex, 1)
            compare(scale.currentIndex, 1)
            compare(rate.displayText, "60 Hz · 当前")
            compare(scale.displayText, "125% · 当前 · 推荐")
            verify(!apply.enabled)
        }
        function test_displayTopology_data() {
            return [
                {tag: "resolution", remove: "resolution", expected: {dpiMode: "custom", customDpiPercent: 150}},
                {tag: "refresh", remove: "refresh", expected: {
                    resolutionMode: "custom", customWidth: 3840, customHeight: 2160,
                    refreshHz: 60, dpiMode: "custom", customDpiPercent: 150
                }},
                {tag: "scale", remove: "scale", expected: {
                    resolutionMode: "custom", customWidth: 3840, customHeight: 2160, refreshHz: 30
                }}
            ]
        }
        function test_displayTopology(row) {
            menu.close()
            tryCompare(menu, "visible", false)
            function snapshot(remove) {
                const modes = [{Width: 1920, Height: 1080, RefreshRatesHz: [30, 60]}]
                if (remove !== "resolution") {
                    modes.push({Width: 3840, Height: 2160, RefreshRatesHz: remove === "refresh" ? [60] : [30, 60]})
                }
                return {
                    currentMode: {width: 1920, height: 1080, refreshHz: 60}, resolutions: modes,
                    dpi: {supported: true, currentPercent: 100, availablePercents: remove === "scale" ? [100] : [100, 150]}
                }
            }
            const controls = createTemporaryObject(displayFixture, harness, {displayState: snapshot()})
            const resolution = findChild(controls, "displayResolution")
            const rate = findChild(controls, "displayRefresh")
            const scale = findChild(controls, "displayDpi")
            const apply = findChild(controls, "applyDisplayButton")
            resolution.activated(1)
            rate.activated(0)
            scale.activated(1)
            controls.displayState = snapshot(row.remove)
            compare(resolution.currentIndex, row.remove === "resolution" ? 0 : 1)
            compare(rate.currentText, row.remove === "resolution" ? "60 Hz · 当前"
                : row.remove === "refresh" ? "60 Hz" : "30 Hz")
            compare(scale.currentIndex, row.remove === "scale" ? 0 : 1)
            verify(apply.enabled)
            // A temporarily removed option must not silently reappear in the request.
            controls.displayState = snapshot()
            let change = null
            controls.applied.connect(value => change = value)
            mouseClick(apply)
            compare(change, row.expected)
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
            tryVerify(() => divider.visible && divider.y >= stats.mapToItem(divider.parent, 0, stats.height).y
                      && end.y > divider.y)
            compare(panel.width, 368)
            compare(end.variant, "danger"); compare(lock.variant, "danger")
            mouseClick(lock); compare(intents.count, 0)
            const footerY = end.mapToItem(panel, 0, end.height).y
            compare(footerY, panel.height - Views.Theme.spaceLG)
            mouseClick(end); compare(intents.count, 1)
            compare(intents.signalArguments[0][1], "disconnect")
            mouseClick(back); tryCompare(viewer, "activeFocus", true)
            compare(harness.remoteEvents, 0)
        }
        function test_pinnedExitAndFileManager() {
            const panel = findChild(menu.contentItem, "sessionPanel")
            const fileManager = findChild(panel, "sessionFileManager")
            verify(!fileManager.visible)
            menu.fileManagerAvailable = true
            menu.actions = Array.from({length: 16}, (_, i) => ({id: "item" + i, label: "操作", enabled: true}))
                .concat([{id: "disconnect", label: "断开连接", enabled: true}])
            const exitButton = findChild(panel, "sessionAction.disconnect")
            const scroll = findChild(panel, "sessionScroll")
            tryVerify(() => scroll.ScrollBar.vertical.visible && fileManager.visible)
            tryVerify(() => exitButton.mapToItem(panel, 0, exitButton.height).y === panel.height - Views.Theme.spaceLG)
            const before = exitButton.mapToItem(panel, 0, exitButton.height).y
            scroll.contentItem.contentY = 90
            verify(fileManager.mapToItem(panel, 0, 0).y < 0)
            compare(exitButton.mapToItem(panel, 0, exitButton.height).y, before)
            scroll.contentItem.contentY = 0
            mouseClick(fileManager)
            tryCompare(menu, "visible", false)
            compare(files.count, 1)
            compare(intents.count, 0)
            compare(harness.remoteEvents, 0)
        }
        function test_outsideDismissal() {
            mouseClick(viewer, 2, 2); tryCompare(menu, "visible", false)
            compare(harness.remoteEvents, 0); compare(intents.count, 0); tryCompare(viewer, "activeFocus", true)
        }
    }
}
