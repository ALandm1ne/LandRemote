import QtQuick
import QtQuick.Controls.Basic
import QtTest
import ".." as Views

Item {
    id: harness
    width: 800; height: 480
    Views.DeviceWorkspace { id: page; anchors.fill: parent }
    Component { id: utilityBar; Item { objectName: "utilities"; implicitHeight: 56 } }
    Component {
        id: serviceCard
        Views.PlainLabel { objectName: "serviceCard"; text: "本机正由 LandRemoteService 后台托管" }
    }
    Component {
        id: sharingBanner
        Views.InboundBanner {
            objectName: "sharingBanner"
            status: "本机屏幕共享中 · 仅观看"
            canRevoke: true
            busy: false
        }
    }
    SignalSpy { id: refreshRequests; target: page; signalName: "refreshRequested" }
    SignalSpy { id: start; target: page; signalName: "startRequested" }
    SignalSpy { id: watch; target: page; signalName: "readOnlyRequested" }
    SignalSpy { id: reveal; target: page; signalName: "revealViewerRequested" }
    SignalSpy { id: selection; target: page; signalName: "selectionRequested" }
    SignalSpy { id: settingsRequests; target: page; signalName: "settingsRequested" }
    SignalSpy { id: clipboard; target: page; signalName: "clipboardRequested" }
    SignalSpy { id: transfer; target: page; signalName: "fileTransferRequested" }
    SignalSpy { id: superScreen; target: page; signalName: "superScreenRequested" }
    SignalSpy { id: media; target: page; signalName: "mediaRequested" }
    SignalSpy { id: send; target: page; signalName: "sendFilesRequested" }
    SignalSpy { id: unpair; target: page; signalName: "unpairRequested" }
    TestCase {
        name: "DeviceWorkspace"; when: windowShown
        function init() {
            page.devices = []; page.selectedId = ""; page.settingsEnabled = true
            refreshRequests.clear()
            settingsRequests.clear()
            start.clear(); watch.clear(); reveal.clear(); selection.clear()
            clipboard.clear(); transfer.clear(); superScreen.clear(); media.clear(); send.clear(); unpair.clear()
        }
        function cleanup() {
            Views.Theme.darkMode = false
            page.refreshing = false
            page.sidebarFooter = null; page.canvasFooter = null; page.managedContent = null
            page.actionsEnabled = true
            page.showingAssistance = false
            page.updateAvailable = false
            harness.width = 800; harness.height = 480
        }
        function test_unifiedSidebar() {
            const assistance = findChild(page, "startAssistance")
            const settings = findChild(page, "openSettings")
            const heading = findChild(page, "myDevices")
            const panel = findChild(page, "assistancePanel")
            const list = findChild(page, "deviceList")
            compare(heading.text, "我的设备")
            compare(findChild(page, "assistanceHeading").text, "远程协助")
            compare(assistance.text, "开始协助")
            compare(settings.text, "设置")
            compare(settings.y + settings.height, harness.height - Views.Theme.spacingSm)
            mouseClick(assistance)
            verify(assistance.selected && panel.visible && !findChild(page, "emptyPairButton").visible)
            mouseClick(heading)
            verify(!panel.visible && findChild(page, "emptyPairButton").visible)
            page.devices = Array.from({length: 16}, (_, i) => ({deviceId: "p" + i, name: "工作站 " + i, phase: "ready"}))
            page.selectedId = "p0"
            page.updateAvailable = true
            tryVerify(() => !!list.itemAtIndex(0) && list.contentHeight > list.height)
            verify(list.y + list.height <= assistance.y && assistance.y + assistance.height < settings.y)
            verify(settings.updateDot)
            for (const width of [800, 540]) {
                harness.width = width
                waitForRendering(page)
                tryVerify(() => !!list.itemAtIndex(0), 1000, "Selected device remains in view at " + width)
                mouseClick(assistance)
                verify(panel.visible && !findChild(page, "deviceAction").visible)
                verify(!list.itemAtIndex(0).selected)
                compare(page.selectedId, "p0")
                mouseClick(settings)
                mouseClick(list.itemAtIndex(0))
                verify(!panel.visible && list.itemAtIndex(0).selected)
            }
            compare(settingsRequests.count, 2)
            compare(start.count + watch.count + reveal.count, 0)
            mouseClick(assistance)
            page.managedContent = serviceCard
            verify(!panel.visible && !assistance.enabled && settings.enabled)
        }
        function test_lastConnection() {
            const row = {deviceId: "p", phase: "connected", name: "工作站", fileTransfer: true,
                         canSendFiles: true, canFileManager: true}
            page.selectedId = "p"
            const summary = findChild(page, "lastConnectionSummary")
            for (const value of [undefined, null, 0, -1, "2026-01-01", Infinity]) {
                page.devices = [Object.assign({}, row, {lastConnectedAt: value, lastRoute: "lan", lastRttMs: 4})]
                verify(!summary.visible && !summary.text)
            }
            const time = Date.now() - 125 * 60000
            page.devices = [Object.assign({}, row, {lastConnectedAt: time})]
            tryCompare(summary, "text", "上次连接 · 2 小时前")
            compare(summary.font.family, Views.Theme.monoFontFamily)
            page.devices = [Object.assign({}, row, {lastConnectedAt: Math.floor(time / 1000), lastRoute: "LAN", lastRttMs: 4})]
            compare(summary.text, "上次连接 · 2 小时前 · 局域网 · 4 ms")
            harness.width = 540
            waitForRendering(page)
            verify(!summary.truncated)
            for (const name of ["deviceAction", "sendFiles", "openFileManagerBtn"]) {
                const button = findChild(page, name)
                verify(button.visible && button.width >= button.implicitWidth)
                verify(button.mapToItem(page, 0, 0).y > summary.mapToItem(page, 0, summary.height).y)
                verify(button.mapToItem(page, button.width, 0).x <= harness.width)
            }
            page.devices = [Object.assign({}, row, {lastConnectedAt: time, lastRoute: "relay", lastRttMs: -1})]
            compare(summary.text, "上次连接 · 2 小时前 · 中继")
            page.devices = [row]
            verify(!summary.visible && !summary.text)
        }
        function test_deviceProblems() {
            for (const [phase, tone] of [["waiting", "neutral"], ["blocked", "warning"], ["error", "danger"], ["failed", "danger"]]) {
                page.devices = [{ deviceId: "peer", name: "工作站", phase: phase }]
                page.selectedId = "peer"
                compare(findChild(page, "deviceStatus").tone, tone)
                verify(!findChild(page, "deviceAction").enabled)
            }
        }
        function test_refreshSpinAnimation() {
            const button = findChild(page, "refreshDevices")
            const icon = findChild(page, "refreshIcon")
            verify(button && button.visible)
            verify(icon && icon.visible)
            compare(button.text, "刷新设备")
            compare(icon.rotation, 0)
            verify(!icon.spinning)

            page.refreshing = true
            page.actionsEnabled = false
            verify(!button.enabled)
            verify(icon.spinning)
            compare(button.text, "正在刷新设备…")
            compare(button.ToolTip.text, button.text)
            compare(button.Accessible.name, button.text)
            tryCompare(icon, "ink", Views.Theme.accent)
            tryVerify(() => icon.rotation > 270)
            tryVerify(() => icon.rotation > 0 && icon.rotation < 180)
            verify(icon.spinning)

            page.refreshing = false
            compare(button.text, "刷新设备")
            verify(icon.spinning)
            tryVerify(() => !icon.spinning && icon.rotation === 0)
            tryCompare(icon, "ink", Views.Theme.muted)

            page.actionsEnabled = true
            mouseClick(button)
            compare(refreshRequests.count, 1)
            verify(!page.refreshing && icon.spinning)
            tryVerify(() => icon.rotation > 0 && icon.rotation < 360)
            tryVerify(() => !icon.spinning && icon.rotation === 0)
            tryCompare(icon, "ink", button.hovered || button.visualFocus ? Views.Theme.ink : Views.Theme.secondary)
        }
        function test_refreshSpinRestartAndHide() {
            const icon = findChild(page, "refreshIcon")
            page.refreshing = true
            page.refreshing = false
            tryVerify(() => icon.spinning && icon.rotation > 0 && icon.rotation < 300)
            const angle = icon.rotation
            page.refreshing = true
            fuzzyCompare(icon.rotation, angle, 0.01)
            tryVerify(() => icon.rotation > angle)

            page.managedContent = serviceCard
            verify(!icon.visible && !icon.spinning)
            compare(icon.rotation, 0)
            page.managedContent = null
            tryVerify(() => icon.spinning && icon.rotation > 0)
            page.refreshing = false
            page.managedContent = serviceCard
            verify(!icon.spinning)
            compare(icon.rotation, 0)
        }
        function test_splitPaneAndCollapse() {
            const sidebar = findChild(page, "deviceSidebar")
            const pane = findChild(page, "devicePane")
            const splitter = findChild(page, "deviceSplitter")
            const list = findChild(page, "deviceList")
            verify(findChild(page, "emptyStateTitle").visible)
            verify(!findChild(page, "emptyDesktopArt"))
            verify(findChild(page, "emptyPairButton").visible)
            verify(!findChild(page, "addDeviceButton").visible)
            verify(!findChild(page, "emptyRefresh"))
            page.devices = [{deviceId: "peer", name: "工作站", phase: "ready"}]
            page.selectedId = "peer"
            tryVerify(() => findChild(page, "deviceAction").visible && !!list.itemAtIndex(0))
            verify(!findChild(page, "heroDesktopArt"))
            compare(sidebar.width, 204)
            verify(splitter.visible)
            compare(list.orientation, ListView.Vertical)
            // Drag in page coordinates because the splitter moves with the pointer.
            mouseDrag(page, sidebar.width, 100, 36, 0)
            compare(sidebar.width, 240)
            compare(pane.x, sidebar.width)
            compare(pane.width, page.width - sidebar.width)
            for (const width of [719, 540]) {
                harness.width = width
                compare(list.orientation, ListView.Horizontal)
                verify(!splitter.visible)
                compare(sidebar.width, width)
                compare(sidebar.height, 62)
                compare(pane.y, sidebar.height)
                compare(pane.x, 0)
                compare(pane.width, width)
            }
            harness.width = 720
            verify(splitter.visible)
            compare(list.orientation, ListView.Vertical)
            compare(pane.x, 240)
            compare(pane.y, 0)
            compare(page.selectedId, "peer")
            compare(start.count, 0)
            compare(watch.count, 0)
            page.sidebarWidth = 204
        }
        function test_narrowDeviceStrip() {
            page.sidebarFooter = utilityBar
            verify(findChild(page, "utilities").visible)
            harness.width = 540
            page.devices = ["a", "b", "c", "d"].map(id => ({deviceId: id, name: id, phase: "ready"}))
            page.selectedId = "a"
            const list = findChild(page, "deviceList")
            tryVerify(() => !!list.itemAtIndex(3))
            waitForRendering(page)
            const last = list.itemAtIndex(3)
            verify(last.width > 0 && last.x > 0 && last.x + last.width <= list.width)
            compare(list.height, last.height)
            mouseClick(last)
            compare(selection.count, 1)
            compare(selection.signalArguments[0][0], "d")
            compare(start.count, 0)
        }
        function test_themeContrast() {
            function linear(v) {
                return v <= 0.04045 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)
            }
            function luminance(c) {
                return 0.2126 * linear(c.r) + 0.7152 * linear(c.g) + 0.0722 * linear(c.b)
            }
            function check(fg, bg, minimum) {
                const a = luminance(fg), b = luminance(bg)
                const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)
                verify(ratio >= minimum, fg + " on " + bg + " has contrast " + ratio)
            }
            const theme = Views.Theme
            for (const dark of [false, true]) {
                theme.darkMode = dark
                for (const fill of [theme.primary, theme.hover, theme.pressed])
                    check(theme.primaryText, fill, 4.5)
                check(theme.placeholderInk, theme.controlSurface, 4.5)
                check(theme.selectedSecondary, theme.rowSelected, 4.5)
                for (const bg of [theme.surface, theme.canvas, theme.groupSurface, theme.controlSurface,
                                  theme.warningBg, theme.hoverSurface, theme.pressedSurface])
                    check(theme.warningText, bg, 4.5)
                for (const track of [theme.switchTrackOff, theme.switchTrackOffHover, theme.sliderTrackOff])
                    check(track, theme.groupSurface, 3)
            }
        }
        function test_themeAndSelection() {
            page.devices = [{deviceId: "peer", name: "工作站", phase: "ready"}]
            page.selectedId = "peer"
            const list = findChild(page, "deviceList")
            tryVerify(() => !!list.itemAtIndex(0))
            const selected = list.itemAtIndex(0)
            const name = findChild(page, "detailName")
            const action = findChild(page, "deviceAction")
            compare(findChild(page, "deviceCount").text, "1")
            const indicator = findChild(selected, "selectionIndicator")
            verify(indicator.visible)
            compare(indicator.color.toString(), "#0038c2")
            compare(page.background.color.toString(), "#f5f5f7")
            compare(findChild(page, "devicePane").color.toString(), "#ffffff")
            compare(selected.background.color.toString(), "#e4e6ec")
            compare(action.background.color.toString(), "#0038c2")
            Views.Theme.darkMode = true
            compare(page.background.color.toString(), "#121315")
            compare(findChild(page, "deviceSidebar").color.toString(), "#121315")
            compare(findChild(page, "devicePane").color.toString(), "#1a1b1e")
            compare(selected.background.color.toString(), "#30343d")
            compare(indicator.color.toString(), "#4c7bff")
            compare(name.color.toString(), "#f5f5f7")
            compare(action.background.color.toString(), "#3465e8")
            compare(action.contentItem.color.toString(), "#ffffff")
            Views.Theme.darkMode = false
            compare(name.color.toString(), "#1d1d1f")
            compare(start.count, 0)
        }
        function test_managedContentAndUtilities() {
            const title = findChild(page, "emptyStateTitle")
            verify(title.visible); compare(title.text, "等待设备配对")
            page.sidebarFooter = utilityBar
            page.managedContent = serviceCard
            page.actionsEnabled = false
            const card = findChild(page, "serviceCard")
            const tools = findChild(page, "utilities")
            verify(!title.visible); compare(title.text, "")
            verify(!findChild(page, "deviceCount").visible)
            verify(card.visible && card.enabled && tools.enabled)
            compare(card.width, page.width - page.sidebarWidth)
            compare(tools.width, page.sidebarWidth)
            compare(tools.mapToItem(page, 0, tools.height).y, page.height)
            page.managedContent = null
            verify(title.visible); compare(title.text, "等待设备配对")
        }
        function test_narrowSharingBanner_data() {
            return [{tag: "fullRow", width: 540}, {tag: "stacked", width: 324}]
        }
        function test_narrowSharingBanner(row) {
            harness.width = row.width
            page.canvasFooter = sharingBanner
            const bar = findChild(page, "sharingBanner")
            const revoke = findChild(page, "revokeInbound")
            const end = findChild(page, "endInbound")
            const status = findChild(page, "inboundStatus")
            tryVerify(() => bar.width === row.width && revoke.width > 0 && end.width > 0)
            waitForRendering(page)
            for (const item of [status, revoke, end]) {
                const origin = item.mapToItem(bar, 0, 0)
                verify(origin.x >= 0 && origin.y >= 0)
                verify(origin.x + item.width <= bar.width && origin.y + item.height <= bar.height)
                verify(item.width >= item.implicitWidth)
            }
            if (row.tag === "stacked")
                verify(revoke.mapToItem(bar, 0, 0).y >= status.mapToItem(bar, 0, status.height).y)
            else
                verify(revoke.mapToItem(bar, 0, 0).x >= status.mapToItem(bar, status.width, 0).x)
            verify(end.mapToItem(bar, 0, 0).x >= revoke.mapToItem(bar, revoke.width, 0).x)
        }
        function test_action_data() {
            return [ {tag: "offline", label: "设备离线", enabled: false},
                     {tag: "waiting", label: "等待设备就绪", enabled: false},
                     {tag: "unknown", label: "暂不可用", enabled: false},
                     {tag: "ready", label: "进入桌面", enabled: true},
                     {tag: "connected", label: "显示窗口", enabled: true} ]
        }
        function test_action(row) {
            page.selectedId = "peer"
            page.devices = [{deviceId: "peer", name: "<b>不是标记</b>", phase: row.tag, pixelWidth: 1920, pixelHeight: 1080}]
            const name = findChild(page, "detailName")
            compare(name.text, "<b>不是标记</b>"); compare(name.textFormat, Text.PlainText)
            compare(findChild(page, "resolution").text, "1920 × 1080")
            const button = findChild(page, "deviceAction")
            compare(button.text, row.label); compare(button.enabled, row.enabled)
            tryVerify(() => button.width > 0 && button.mapToItem(page, 0, 0).y > 0)
            waitForRendering(page)
            mouseClick(button)
            compare(start.count, row.tag === "ready" ? 1 : 0)
            compare(reveal.count, row.tag === "connected" ? 1 : 0)
            if (start.count) {
                compare(start.signalArguments[0][0], "peer")
                mouseClick(findChild(page, "readOnlyAction"))
                compare(watch.count, 1)
                compare(watch.signalArguments[0][0], "peer")
            }
            if (reveal.count) compare(reveal.signalArguments[0][0], "peer")
        }
        function test_quickSettings() {
            const row = {deviceId: "peer", name: "工作站", phase: "connected",
                         clipboardSync: true, fileTransfer: true, canSendFiles: true, superScreenOnConnect: false}
            page.devices = [row]
            page.selectedId = "peer"
            const sendBtn = findChild(page, "sendFiles")
            const mediaBtn = findChild(page, "deviceMediaSettings")
            const clipboardSwitch = findChild(page, "clipboardSync")
            const fileSwitch = findChild(page, "fileTransfer")
            const screenSwitch = findChild(page, "superScreenOnConnect")
            tryVerify(() => sendBtn.visible && sendBtn.width > 0 && mediaBtn.width > 0)
            waitForRendering(page)
            mouseClick(sendBtn); compare(send.count, 1)
            mouseClick(mediaBtn); compare(media.count, 1)
            const unpairBtn = findChild(page, "unpairDeviceButton")
            verify(unpairBtn && unpairBtn.visible && unpairBtn.enabled)
            mouseClick(unpairBtn)
            compare(unpair.count, 1)
            compare(unpair.signalArguments[0][0], "peer")
            compare(unpair.signalArguments[0][1], "工作站")
            mouseClick(clipboardSwitch); compare(clipboard.signalArguments[0][0], false)
            mouseClick(fileSwitch); compare(transfer.signalArguments[0][0], false)
            mouseClick(screenSwitch); compare(superScreen.signalArguments[0][0], true)
            verify(row.clipboardSync && row.fileTransfer && !row.superScreenOnConnect)
            page.settingsEnabled = false
            for (const item of [sendBtn, mediaBtn, clipboardSwitch, fileSwitch, screenSwitch])
                verify(!item.enabled)
            page.devices = [Object.assign({}, row, {canSendFiles: false})]
            verify(!sendBtn.visible)
            page.devices = [Object.assign({}, row, {fileTransfer: false})]
            verify(!sendBtn.visible)
            page.devices = [Object.assign({}, row, {phase: "ready"})]
            verify(!sendBtn.visible)
        }
        function test_clipboardFollowsSelectedDevice() {
            const first = {deviceId: "first", name: "工作站", phase: "connected", clipboardSync: true}
            const second = {deviceId: "second", name: "笔记本", phase: "ready", clipboardSync: false}
            page.devices = [first, second]
            page.selectedId = first.deviceId
            const toggle = findChild(page, "clipboardSync")
            tryVerify(() => toggle.visible && toggle.width > 0 && toggle.checked)
            waitForRendering(page)
            mouseClick(toggle)
            compare(clipboard.signalArguments[0][0], false)
            page.devices = [Object.assign({}, first, {clipboardSync: false}), second]
            verify(!toggle.checked)
            page.selectedId = second.deviceId
            mouseClick(toggle)
            compare(clipboard.signalArguments[1][0], true)
            page.devices = [page.devices[0], Object.assign({}, second, {clipboardSync: true})]
            verify(toggle.checked)
            page.selectedId = first.deviceId
            verify(!toggle.checked)
            page.settingsEnabled = false
            mouseClick(toggle)
            compare(clipboard.count, 2)
            compare(transfer.count, 0)
        }
        function test_detailHeaderWrap() {
            harness.width = 540
            page.selectedId = "peer"
            page.devices = [{deviceId: "peer", name: "工作站".repeat(9), phase: "waiting"}]
            const title = findChild(page, "detailName")
            const action = findChild(page, "deviceAction")
            compare(findChild(page, "deviceStatus").tone, "neutral")
            waitForRendering(page)
            verify(!title.truncated && action.width >= action.implicitWidth)
            verify(action.mapToItem(page, 0, 0).y >= title.mapToItem(page, 0, title.height).y)
        }
        function test_compactPrimaryAction() {
            const originalWidth = harness.width, originalHeight = harness.height
            try {
                harness.width = 320; harness.height = 360
                page.devices = [{deviceId: "peer", name: "工作站", phase: "ready", detail: "较长的设备说明".repeat(60)}]
                page.selectedId = "peer"
                const action = findChild(page, "deviceAction")
                tryVerify(() => {
                    const top = action.mapToItem(page, 0, 0), bottom = action.mapToItem(page, action.width, action.height)
                    return action.width > 0 && top.y > 0 && bottom.x <= page.width && bottom.y <= page.height
                })
                mouseClick(action); compare(start.count, 1)
            } finally {
                harness.width = originalWidth; harness.height = originalHeight
            }
        }
        function test_authoritativeSnapshots() {
            page.devices = [{deviceId: "peer", name: "工作站", phase: "ready", pixelWidth: 0, pixelHeight: 1080}]
            const list = findChild(page, "deviceList")
            tryVerify(() => !!list.itemAtIndex(0))
            mouseClick(list.itemAtIndex(0)); compare(selection.signalArguments[0][0], "peer")
            compare(page.selectedId, ""); verify(!findChild(page, "deviceAction").visible)
            page.selectedId = "peer"
            const metadata = findChild(page, "resolution")
            compare(metadata.text, ""); verify(!metadata.visible)
            page.devices = [Object.assign({}, page.devices[0], {detail: "  局域网  "})]
            compare(metadata.text, "局域网"); verify(metadata.visible)
            page.devices = []; verify(!findChild(page, "deviceAction").enabled)
            compare(page.resolution(12.3, 720), ""); compare(page.resolution(1280, "720"), "")
        }
    }
}
