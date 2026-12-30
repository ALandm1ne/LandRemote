import QtQuick
import QtQuick.Controls.Basic
import QtTest
import ".." as Views

Item {
    width: 368; height: 300
    Views.AudioOutputSelector {
        id: output
        x: 16; y: 12; width: 336
        allowInherit: true; compact: true
        onChosen: id => {
            selectedMode = id === null ? "inherit" : id ? "pinned" : "default"
            selectedDeviceId = id || ""
        }
    }
    SignalSpy { id: changes; target: output; signalName: "chosen" }
    TestCase {
        name: "AudioOutputSelector"
        when: windowShown
        function init() {
            const longName = "<b>耳机</b>".repeat(45)
            output.outputs = [
                { id: "one", name: longName, active: true, isDefault: true },
                { id: "two", name: longName, active: true, isDefault: false },
                { id: "gone", name: "离线", active: false, isDefault: false }
            ]
            output.allowInherit = true
            output.selectedMode = "inherit"
            output.selectedDeviceId = ""
            output.status = "idle"
            output.activeId = ""
            output.activeName = ""
            output.errorText = ""
            output.supported = true
            changes.clear()
        }
        function test_threeStates() {
            const picker = findChild(output, "audioOutputPicker")
            tryCompare(picker, "count", 4)
            compare(picker.currentIndex, 0)
            verify(picker.displayText.includes("继承全局设置"))
            picker.activated(1)
            compare(output.selectedMode, "default")
            verify(picker.displayText.includes("跟随系统默认"))
            picker.activated(3)
            compare(output.selectedDeviceId, "two")
            compare(output.selectedMode, "pinned")
            verify(output.choices[2].label !== output.choices[3].label)
            compare(picker.contentItem.textFormat, Text.PlainText)
            compare(picker.contentItem.elide, Text.ElideRight)
            const refresh = findChild(output, "refreshAudioOutputs")
            tryVerify(() => refresh.x + refresh.width <= 336 && picker.width > 200)
            mouseClick(picker)
            tryCompare(output, "popupOpen", true)
            verify(picker.popup.width <= 336)
            keyClick(Qt.Key_Escape)
            tryCompare(output, "popupOpen", false)
            picker.activated(0)
            compare(output.selectedMode, "inherit")
            compare(changes.count, 3)
        }
        function test_missing() {
            output.allowInherit = false
            output.selectedDeviceId = "gone"
            output.selectedMode = "pinned"
            const picker = findChild(output, "audioOutputPicker")
            tryCompare(picker, "displayText", "已保存设备（未连接）")
            output.outputs = []
            compare(picker.displayText, "已保存设备（未连接）")
            compare(output.selectedDeviceId, "gone")
            compare(changes.count, 0)
        }
        function test_normalOutputFitsOneRow() {
            const picker = findChild(output, "audioOutputPicker")
            const caption = findChild(output, "audioOutputCaption")
            const badge = findChild(output, "audioOutputRouteBadge")
            output.activeId = "one"
            for (const state of ["idle", "playing", "active", "follow_default"]) {
                output.status = state
                verify(!badge.visible && !caption.visible)
                tryCompare(output, "implicitHeight", picker.implicitHeight)
            }
            output.errorText = "刷新设备失败"
            tryVerify(() => caption.visible && output.implicitHeight > picker.height)
            compare(caption.text, output.errorText)
            output.errorText = ""
            tryCompare(output, "implicitHeight", picker.implicitHeight)
        }
        function test_truncatedDeviceName() {
            const picker = findChild(output, "audioOutputPicker")
            const tip = findChild(picker, "comboValueToolTip")
            verify(tip)
            tryCompare(picker.contentItem, "truncated", true)
            compare(tip.contentItem.textFormat, Text.PlainText)
            compare(tip.contentItem.text, picker.displayText)
            verify(tip.contentItem.text.includes(output.outputs[0].name))
            output.activeName = output.outputs[0].name
            output.status = "fallback"
            const detail = findChild(output, "audioOutputCaption")
            const detailTip = findChild(detail, "audioOutputDetailToolTip")
            tryCompare(detail, "truncated", true)
            compare(detailTip.contentItem.textFormat, Text.PlainText)
            verify(detailTip.contentItem.text.includes(output.activeName))
            output.errorText = "所选设备不可用"
            compare(detail.color, Views.Theme.warningText)
            verify(detailTip.contentItem.text.includes(output.activeName))
            verify(detailTip.contentItem.text.includes("已回退默认"))
            verify(detailTip.contentItem.text.includes(output.errorText))
        }
        function test_singleSelectionDuringRefresh() {
            const picker = findChild(output, "audioOutputPicker")
            mouseClick(picker)
            tryCompare(output, "popupOpen", true)
            const list = picker.popup.contentItem
            tryVerify(() => !!list.itemAtIndex(3))
            const option = list.itemAtIndex(3)
            mousePress(option)
            output.outputs = output.outputs.slice().reverse()
            mouseRelease(option)
            tryCompare(output, "popupOpen", false)
            compare(changes.count, 1)
            compare(output.selectedDeviceId, "two")
            tryCompare(picker, "currentIndex", 2)
        }
        function test_refreshRetainsSelection() {
            const picker = findChild(output, "audioOutputPicker")
            output.selectedDeviceId = "two"
            output.selectedMode = "pinned"
            compare(picker.currentIndex, 3)
            output.outputs = output.outputs.map(d => d.id === "two" ? Object.assign({}, d, {name: "耳机"}) : d)
            compare(picker.currentIndex, 3)
            compare(picker.displayText, "耳机")
            compare(changes.count, 0)
        }
        function test_warningDetails() {
            const caption = findChild(output, "audioOutputCaption")
            const picker = findChild(output, "audioOutputPicker")
            for (const state of ["waiting_pinned", "recovering", "unavailable", "fallback", "failed", "no-output"]) {
                output.status = state
                tryVerify(() => caption.visible && output.implicitHeight > picker.height)
                verify(caption.text.length > 0)
            }
            output.status = "playing"
            tryVerify(() => !caption.visible && output.implicitHeight === picker.height)
        }
        function test_status() {
            output.activeName = "扬声器"
            output.status = "fallback"
            compare(output.caption, "当前输出 · 扬声器（已回退默认）")
            output.status = "failed"
            verify(output.caption.includes("继续使用原设备"))
            output.status = "no-output"
            compare(output.caption, "暂无可用播放设备")
            output.supported = false
            verify(output.caption.includes("不支持"))
            verify(!findChild(output, "audioOutputPicker").enabled)
        }
    }
}
