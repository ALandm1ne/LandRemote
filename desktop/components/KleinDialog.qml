import QtQuick
import QtQuick.Controls.Basic

Dialog {
    id: dialog
    property string dialogRole: "form"
    property Component body
    property bool allowOutsideDismiss: false
    property real maximumHeight: parent ? Math.max(0, parent.height - 2 * Theme.spaceLG) : implicitHeight
    parent: Overlay.overlay
    anchors.centerIn: parent
    modal: true
    focus: true
    readonly property real preferredWidth: dialogRole === "workspace" ? 680 : dialogRole === "alert" ? 420 : 480
    width: parent ? Math.min(preferredWidth, Math.max(0, parent.width - 2 * Theme.spaceLG)) : preferredWidth
    height: Math.min(implicitHeight, maximumHeight)
    padding: dialogRole === "workspace" ? Theme.spaceLG : Theme.dialogPadding
    topPadding: !title || !header ? padding : dialogRole === "alert" ? Theme.spaceMD : 14
    font.family: Theme.fontFamily
    closePolicy: Popup.CloseOnEscape | (allowOutsideDismiss ? Popup.CloseOnPressOutside : 0)
    Overlay.modal: Rectangle { color: Theme.scrim }
    background: KleinSurface {}
    header: PlainLabel {
        visible: !!text
        text: dialog.title
        topPadding: dialog.padding; leftPadding: dialog.padding; rightPadding: dialog.padding
        font.pixelSize: Theme.title; font.weight: Font.DemiBold
    }
    // A single implicit-height body scrolls below the title and above the
    // footer. Workspaces can continue to supply their own contentItem.
    contentItem: ScrollView {
        clip: true
        contentWidth: availableWidth
        contentHeight: bodyLoader.implicitHeight
        Loader {
            id: bodyLoader
            width: parent.width
            sourceComponent: dialog.body
        }
        ScrollBar.horizontal.policy: ScrollBar.AlwaysOff
    }
}
