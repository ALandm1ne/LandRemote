import QtQuick
import QtQuick.Controls.Basic

Switch {
    id: control
    property bool trailingIndicator: false
    padding: 0
    spacing: text ? 10 : 0
    implicitHeight: Theme.controlHeight
    implicitWidth: implicitContentWidth
    hoverEnabled: true
    font.family: Theme.fontFamily
    font.pixelSize: Theme.body
    indicator: Rectangle {
        x: control.trailingIndicator ? control.width - width : 0
        implicitWidth: 38
        implicitHeight: 22
        anchors.verticalCenter: parent.verticalCenter
        radius: height / 2
        color: !control.enabled ? (control.checked ? Theme.primaryDisabledBg : Theme.switchTrackDisabled)
            : control.checked ? (control.down ? Theme.pressed : control.hovered ? Theme.indicatorHover : Theme.indicator)
            : control.down || control.hovered ? Theme.switchTrackOffFillHover : Theme.switchTrackOffFill
        border.width: 1
        border.color: !control.enabled || control.checked ? "transparent"
            : control.down || control.hovered ? Theme.switchTrackOffBorderHover : Theme.switchTrackOffBorder
        Behavior on color { ColorAnimation { duration: Theme.motion } }
        Rectangle {
            x: 2 + (parent.width - width - 4) * control.visualPosition
            anchors.verticalCenter: parent.verticalCenter
            width: 18; height: 18; radius: 9
            color: control.enabled ? Theme.primaryText : Theme.knobDisabled
            scale: !control.enabled ? 1 : control.down ? 0.94 : control.hovered ? 1.06 : 1
            Behavior on scale { NumberAnimation { duration: Theme.motion; easing.type: Easing.OutCubic } }
            border.width: 1; border.color: Theme.knobRim
            Rectangle {
                z: -1; y: 1
                width: parent.width; height: parent.height; radius: parent.radius
                color: Theme.knobShadow
            }
            Behavior on x { NumberAnimation { duration: 120; easing.type: Easing.OutCubic } }
        }
        KleinFocusRing { focused: control.visualFocus; cornerRadius: parent.radius }
    }
    contentItem: PlainLabel {
        leftPadding: control.trailingIndicator ? 0 : control.indicator.width + control.spacing
        rightPadding: control.trailingIndicator ? control.indicator.width + control.spacing : 0
        text: control.text
        font: control.font
        color: control.enabled ? Theme.ink : Theme.muted
        verticalAlignment: Text.AlignVCenter
    }
}
