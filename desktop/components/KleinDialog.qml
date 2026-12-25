import QtQuick
import QtQuick.Controls.Basic

Dialog {
    id: dialog
    parent: Overlay.overlay
    anchors.centerIn: parent
    modal: true
    focus: true
    padding: 20
    topPadding: 14
    font.family: Theme.fontFamily
    closePolicy: Popup.CloseOnEscape | Popup.CloseOnPressOutside
    Overlay.modal: Rectangle { color: Theme.scrim }
    background: KleinSurface {}
    header: PlainLabel {
        visible: !!text
        text: dialog.title
        topPadding: 18; leftPadding: 20; rightPadding: 20
        font.pixelSize: Theme.title; font.weight: Font.DemiBold
    }
}
