import QtQuick
import QtQuick.Controls.Basic

Slider {
    id: control
    readonly property color activeColor: !enabled ? Theme.primaryDisabledBg : pressed ? Theme.pressed
        : hovered ? Theme.indicatorHover : Theme.indicator
    implicitHeight: Theme.controlHeight
    implicitWidth: 170
    padding: 0
    hoverEnabled: true
    background: Rectangle {
        x: control.leftPadding; y: (control.height - height) / 2
        width: control.availableWidth; height: 4; radius: 2
        color: !control.enabled ? Theme.switchTrackDisabled
            : control.pressed || control.hovered ? Theme.switchTrackOffHover : Theme.sliderTrackOff
        Rectangle {
            readonly property real center: control.handle.x + control.handle.width / 2 - control.leftPadding
            x: control.mirrored ? center : 0
            width: control.mirrored ? parent.width - center : center
            height: parent.height; radius: parent.radius
            color: control.activeColor
        }
    }
    handle: Rectangle {
        x: control.leftPadding + control.visualPosition * (control.availableWidth - width)
        y: (control.height - height) / 2
        implicitWidth: 16; implicitHeight: 16; radius: 8
        color: control.enabled ? Theme.primaryText : Theme.knobDisabled
        border.width: 1; border.color: Theme.knobRim
        scale: !control.enabled ? 1 : control.pressed ? 0.94 : control.hovered ? 1.06 : 1
        Behavior on scale { NumberAnimation { duration: Theme.motion; easing.type: Easing.OutCubic } }
        Rectangle {
            z: -1; y: 1
            width: parent.width; height: parent.height; radius: parent.radius
            color: Theme.knobShadow
        }
        KleinFocusRing { focused: control.visualFocus; cornerRadius: parent.radius }
    }
}
