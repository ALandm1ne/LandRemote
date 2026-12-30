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
    property var remoteHostUpdate: null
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
            ControlCenterContent {
                id: controls
                anchors.fill: parent; anchors.margins: Theme.spaceLG
                title: qsTr("会话控制中心")
                deviceName: panel.deviceName
                viewerShortcuts: panel.viewerShortcuts
                remoteHostUpdate: panel.remoteHostUpdate
                canRequestHostUpdate: panel.remoteHostUpdate?.eligible === true
                actions: panel.actions
                actionsAvailable: !!panel.sessionId
                fileManagerAvailable: panel.fileManagerAvailable
                viewport: panel.viewport
                onActionRequested: actionId => panel.actionRequested(panel.sessionId, actionId)
                onFileManagerRequested: {
                    panel.close()
                    panel.fileManagerRequested()
                }
                headerActions: ViewButton {
                    id: closeButton
                    objectName: "closeCenter"
                    text: qsTr("返回画面")
                    onClicked: panel.close()
                }
                navigation: [
                    ViewButton {
                        id: panButton
                        objectName: "sessionPanOptions"
                        Layout.fillWidth: true
                        visible: !!panel.viewport?.pannable && panel.viewport.scaleMode !== "fit"
                        checkable: true
                        text: checked ? qsTr("收起平移设置") : qsTr("平移设置")
                        onVisibleChanged: if (!visible) checked = false
                    },
                    ViewportControls {
                        Layout.fillWidth: true
                        visible: panButton.visible && panButton.checked
                        viewport: panel.viewport
                    }
                ]
            }
        }
    }
}
