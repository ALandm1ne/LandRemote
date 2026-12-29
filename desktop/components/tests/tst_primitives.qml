import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import QtTest
import ".." as Views

Item {
    width: 540; height: 400
    Column {
        x: 16; y: 16; spacing: 8
        Views.KleinCheckbox {
            id: option
            width: 300
            text: "记住我的选择"
            description: "下次不再询问"
        }
        Views.KleinSegmented {
            id: choices
            model: [
                {label: "A", value: 1, objectName: "first"},
                {label: "B", value: 2, enabled: false},
                {label: "C", value: 3, objectName: "last"}
            ]
            currentValue: 1
            onChosen: value => currentValue = value
        }
        Views.KleinProgress { id: progress; width: 220; value: 0.75 }
        Views.PlainLabel { id: label; text: "<b>123</b>" }
        Views.ViewButton { id: button; text: "确认" }
        Views.StatusBadge { id: status; tone: "warning"; text: "注意" }
    }
    Views.KleinDialog {
        id: dialog
        dialogRole: "alert"
        title: "确认操作"
        body: ColumnLayout {
            Views.KleinGroup {
                variant: "plain"
                Views.PlainLabel { text: "内容" }
            }
            Item { implicitHeight: 600 }
        }
        footer: Views.KleinDialogActions {
            id: actions
            leading: Views.ViewButton { text: "帮助"; role: "quiet" }
            Views.ViewButton { id: cancel; text: "取消" }
            Views.ViewButton { id: accept; text: "保存并关闭"; role: "primary" }
        }
    }
    TestCase {
        name: "Primitives"
        when: windowShown
        function init() { failOnWarning(/.?/) }
        function cleanup() {
            dialog.close()
            Views.Theme.darkMode = false
        }
        function test_checkbox_data() {
            return [{tag: "light", dark: false}, {tag: "dark", dark: true}]
        }
        function test_checkbox(row) {
            Views.Theme.darkMode = row.dark
            compare(option.indicator.width, 16)
            compare(option.indicator.height, 16)
            verify(option.height >= 28)
            compare(option.Accessible.role, Accessible.CheckBox)
            mouseClick(option, option.width - 2, option.height / 2)
            verify(option.checked)
            button.forceActiveFocus()
            option.forceActiveFocus(Qt.TabFocusReason)
            verify(option.visualFocus)
            const ring = option.indicator.children.find(child => child instanceof Views.KleinFocusRing)
            verify(ring && ring.visible)
            compare(ring.border.width, 2)
            keyClick(Qt.Key_Space)
            verify(!option.checked)
            option.enabled = false
            mouseClick(option)
            verify(!option.checked && !ring.visible)
            option.enabled = true
        }
        function test_segmented() {
            compare(choices.Accessible.role, Accessible.Grouping)
            const first = findChild(choices, "first")
            const last = findChild(choices, "last")
            first.forceActiveFocus(Qt.TabFocusReason)
            keyClick(Qt.Key_Right)
            compare(choices.currentValue, 3)
            verify(last.activeFocus && last.Accessible.checked)
            keyClick(Qt.Key_Left)
            compare(choices.currentValue, 1)
            verify(first.activeFocus && first.Accessible.checked)
        }
        function test_progress() {
            const bar = progress.contentItem.children[0]
            compare(bar.width, 165)
            progress.indeterminate = true
            const before = bar.x
            tryVerify(() => bar.x !== before)
            progress.indeterminate = false
            compare(bar.x, 0)
            compare(bar.width, 165)
        }
        function test_roles() {
            compare(label.textFormat, Text.PlainText)
            verify(!label.font.features.tnum)
            label.textRole = "numeric"
            compare(label.font.features.tnum, 1)
            label.textRole = "mono"
            compare(label.font.family, Views.Theme.monoFontFamily)
            label.textRole = "caption"
            compare(label.font.pixelSize, Views.Theme.caption)
            verify(!label.font.features.tnum)
            button.primary = true
            verify(button.solid)
            button.role = "destructive"
            verify(button.danger && !button.solid)
            button.variant = "quiet-danger"
            verify(button.danger && button.quiet)
            compare(status.mode, "dot")
            status.mode = "pill"
            verify(status.pill)
            compare(status.dotColor, Views.Theme.warning)
        }
        function test_dialog() {
            dialog.open()
            tryCompare(dialog, "opened", true)
            compare(dialog.height, dialog.maximumHeight)
            verify(dialog.width > 300 && dialog.width <= dialog.parent.width)
            verify(dialog.contentItem.contentHeight > dialog.contentItem.height)
            const flickable = dialog.contentItem.contentItem
            flickable.contentY = 100
            compare(flickable.contentY, 100)
            compare(dialog.closePolicy, Popup.CloseOnEscape)
            tryCompare(accept, "height", Views.Theme.controlHeight)
            compare(accept.x - cancel.x - cancel.width, Views.Theme.dialogActionSpacing)
            compare(accept.mapToItem(actions, accept.width, 0).x, actions.width - actions.padding)
            actions.balanced = true
            tryVerify(() => Math.abs(accept.width - cancel.width) <= 1)
            dialog.allowOutsideDismiss = true
            verify(dialog.closePolicy & Popup.CloseOnPressOutside)
        }
    }
}
