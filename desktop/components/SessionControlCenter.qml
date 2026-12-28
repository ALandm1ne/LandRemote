pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts

// Mount in the viewer window. It is a full-window LOCAL input surface, not a viewer.
Popup {
    id: panel

    property string sessionId: ""
    property string deviceName: ""
    property var actions: []
    property var viewerShortcuts: ({})
    property bool fileManagerAvailable: false
    property QtObject viewport: null
    property Item returnFocusTo: null
    readonly property bool blocksRemoteInput: visible
    signal actionRequested(string sessionId, string actionId)
    signal fileManagerRequested()

    parent: Overlay.overlay
    x: 0; y: 0
    width: parent ? parent.width : 0
    height: parent ? parent.height : 0
    padding: 0
    modal: true
    dim: false
    focus: true
    closePolicy: Popup.NoAutoClose
    background: Rectangle { color: Theme.scrim }
    onSessionIdChanged: if (visible) close()
    onOpened: closeButton.forceActiveFocus(Qt.PopupFocusReason)
    onClosed: if (returnFocusTo && returnFocusTo.visible && returnFocusTo.enabled)
                  returnFocusTo.forceActiveFocus(Qt.PopupFocusReason)

    function destructive(action) {
        return action.destructive === true || action.id === "disconnect" || action.id === "lock"
    }
    component SessionAction: ViewButton {
        required property var modelData
        objectName: "sessionAction." + modelData.id
        readonly property string chord: panel.viewerShortcuts[modelData.id] || ""
        Accessible.description: chord === "disabled" ? "" : chord
        ToolTip.visible: hovered && Accessible.description.length > 0
        ToolTip.delay: 300
        ToolTip.text: Accessible.description
        Layout.fillWidth: true
        implicitHeight: 38
        text: modelData.label || qsTr("未命名操作")
        enabled: !!panel.sessionId && !!modelData.id && !!modelData.label && modelData.enabled === true
        onClicked: panel.actionRequested(panel.sessionId, modelData.id)
    }

    contentItem: FocusScope {
        // Catch leftovers after focused controls (Space, Tab etc.) have had first use.
        // Close on release so the viewer never receives the matching Escape key-up.
        Keys.priority: Keys.AfterItem
        Keys.onShortcutOverride: event => { event.accepted = true }
        Keys.onPressed: event => { event.accepted = true }
        Keys.onReleased: event => {
            event.accepted = true
            if (event.key === Qt.Key_Escape && !event.isAutoRepeat) panel.close()
        }
        MouseArea {
            anchors.fill: parent
            acceptedButtons: Qt.AllButtons
            onWheel: wheel => { wheel.accepted = true }
            onClicked: mouse => { if (mouse.button === Qt.LeftButton) panel.close() }
        }
        KleinSurface {
            id: card
            objectName: "sessionPanel"
            anchors.centerIn: parent
            width: Math.max(0, Math.min(368, parent.width - 16))
            height: Math.min(Math.max(0, parent.height - 16), controls.implicitHeight + 32)
            // Clicks in card padding are local too; do not dismiss through the card.
            MouseArea { anchors.fill: parent; acceptedButtons: Qt.AllButtons; onWheel: wheel => { wheel.accepted = true } }
            ScrollView {
                id: scroll
                objectName: "sessionScroll"
                readonly property bool needsScroll: controls.implicitHeight > availableHeight + 1
                anchors.fill: parent; anchors.margins: 16; clip: true
                contentWidth: availableWidth
                contentHeight: controls.implicitHeight
                ScrollBar.vertical.policy: needsScroll ? ScrollBar.AlwaysOn : ScrollBar.AlwaysOff
                ColumnLayout {
                    id: controls
                    width: scroll.availableWidth - (scroll.needsScroll ? Math.max(12, scroll.ScrollBar.vertical.width + 6) : 0)
                    spacing: 8
                    RowLayout {
                        Layout.fillWidth: true
                        PlainLabel {
                            Layout.fillWidth: true; Layout.minimumWidth: 0
                            text: qsTr("会话控制中心")
                            font.pixelSize: Theme.title; font.weight: Font.DemiBold
                        }
                        ViewButton {
                            id: closeButton
                            objectName: "closeCenter"
                            text: qsTr("返回画面"); onClicked: panel.close()
                        }
                    }
                    PlainLabel {
                        Layout.fillWidth: true; Layout.minimumWidth: 0
                        text: panel.deviceName; visible: !!text
                        color: Theme.secondary; font.pixelSize: Theme.compact
                    }
                    KleinGroup {
                        padding: 10
                        rowSpacing: 4
                        ViewportControls {
                            Layout.fillWidth: true
                            viewport: panel.viewport
                            visible: !!viewport
                        }
                        PlainLabel {
                            Layout.fillWidth: true; wrapMode: Text.Wrap
                            visible: !panel.viewport && !panel.fileManagerAvailable && (!panel.actions || !panel.actions.length)
                            color: Theme.secondary
                            text: qsTr("当前会话没有提供操作。")
                        }
                        ViewButton {
                            objectName: "sessionFileManager"
                            visible: panel.fileManagerAvailable && !!panel.sessionId
                            Layout.fillWidth: true; implicitHeight: 38
                            text: qsTr("文件管理")
                            onClicked: {
                                panel.close()
                                panel.fileManagerRequested()
                            }
                        }
                        Repeater {
                            id: operations
                            model: (panel.actions || []).filter(action => !panel.destructive(action))
                            delegate: SessionAction {}
                        }
                        Rectangle {
                            objectName: "sessionActionDivider"
                            visible: (!!panel.viewport || panel.fileManagerAvailable || operations.count > 0) && destructiveActions.count > 0
                            Layout.fillWidth: true; Layout.topMargin: 4; Layout.bottomMargin: 4
                            implicitHeight: 1; color: Theme.line
                        }
                        Repeater {
                            id: destructiveActions
                            model: (panel.actions || []).filter(action => panel.destructive(action))
                            delegate: SessionAction { variant: "danger" }
                        }
                    }
                }
            }
        }
    }
}
