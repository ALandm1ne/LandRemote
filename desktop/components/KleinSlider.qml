import QtQuick
import QtQuick.Controls.Basic

Slider {
    id: control
    readonly property color activeColor: !enabled ? Theme.muted : pressed ? Theme.pressed
        : Theme.indicator
    implicitHeight: 30
    implicitWidth: 170
    padding: 0
    hoverEnabled: true
    background: Rectangle {
        x: control.leftPadding; y: (control.height - height) / 2
        width: control.availableWidth; height: 4; radius: 2
        color: control.enabled ? Theme.sliderTrackOff : Theme.line
        Rectangle {
            width: control.handle.x + control.handle.width / 2 - control.leftPadding
            height: parent.height; radius: parent.radius
            color: control.activeColor
        }
    }
    handle: Rectangle {
        x: control.leftPadding + control.visualPosition * (control.availableWidth - width)
        y: (control.height - height) / 2
        implicitWidth: 16; implicitHeight: 16; radius: 8
        color: Theme.primaryText
        border.width: 1; border.color: Theme.knobRim
        scale: control.pressed ? 0.94 : control.hovered ? 1.1 : 1
        Behavior on scale { NumberAnimation { duration: Theme.motion; easing.type: Easing.OutCubic } }
        Rectangle {
            z: -1; y: 1
            width: parent.width; height: parent.height; radius: parent.radius
            color: Theme.knobShadow
        }
        Rectangle {
            anchors.fill: parent; anchors.margins: -3
            visible: control.visualFocus; color: "transparent"; radius: width / 2; border.color: Theme.accent
        }
    }
}
