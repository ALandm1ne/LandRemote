import QtQuick

// Attach to the visible shape, independently of the control's hit target.
Rectangle {
    required property bool focused
    property real cornerRadius: Theme.radius
    property int offset: 3
    anchors.fill: parent
    anchors.margins: -offset
    radius: cornerRadius + offset
    visible: focused && enabled
    color: "transparent"
    border.width: 2
    border.color: Theme.focusRing
}
