import QtQuick
import QtQuick.Controls.Basic

Switch {
    id: control
    property bool trailingIndicator: false
    padding: 0
    spacing: text ? 10 : 0
    implicitHeight: 32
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
        color: !control.enabled ? Theme.switchTrackDisabled
            : control.checked ? (control.down ? Theme.pressed : Theme.indicator)
            : control.down || control.hovered ? Theme.switchTrackOffFillHover : Theme.switchTrackOffFill
        border.width: 1
        border.color: !control.enabled || control.checked ? "transparent"
            : control.down || control.hovered ? Theme.switchTrackOffBorderHover : Theme.switchTrackOffBorder
        Behavior on color { ColorAnimation { duration: Theme.motion } }
        Rectangle {
            x: 2 + (parent.width - width - 4) * control.visualPosition
            anchors.verticalCenter: parent.verticalCenter
            width: 18; height: 18; radius: 9
            color: Theme.primaryText
            border.width: 1; border.color: Theme.knobRim
            Rectangle {
                z: -1; y: 1
                width: parent.width; height: parent.height; radius: parent.radius
                color: Theme.knobShadow
            }
            Behavior on x { NumberAnimation { duration: 120; easing.type: Easing.OutCubic } }
        }
        Rectangle {
            anchors.fill: parent; anchors.margins: -3
            radius: height / 2
            visible: control.visualFocus
            color: "transparent"; border.width: 1; border.color: Theme.accent
        }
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
