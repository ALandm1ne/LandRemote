import QtQuick
import QtQuick.Controls.Basic

TextField {
    id: control
    implicitHeight: 32
    hoverEnabled: true
    leftPadding: 10; rightPadding: 10
    font.family: Theme.fontFamily
    font.pixelSize: Theme.compact
    font.features: ({ "tnum": 1 })
    color: enabled ? Theme.ink : Theme.muted
    placeholderTextColor: enabled ? Theme.placeholderInk : Theme.muted
    selectionColor: Theme.primary
    selectedTextColor: Theme.primaryText
    background: Rectangle {
        radius: Theme.radius
        color: control.enabled ? Theme.controlSurface : Theme.canvas
        border.width: control.activeFocus ? 2 : 1
        Behavior on border.color { ColorAnimation { duration: Theme.motion } }
        border.color: !control.enabled ? Theme.line : control.activeFocus ? Theme.accent
            : control.hovered ? Theme.muted : Theme.lineStrong
    }
}
