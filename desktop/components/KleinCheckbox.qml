import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import QtQuick.Shapes

CheckBox {
    id: control
    property string description: ""
    readonly property bool labelled: !!text || !!description
    Accessible.role: Accessible.CheckBox
    Accessible.name: text
    Accessible.description: description
    Layout.fillWidth: true
    implicitWidth: Math.max(Theme.compactControlHeight, implicitContentWidth + 2 * padding)
    implicitHeight: Math.max(Theme.compactControlHeight, implicitContentHeight + 2 * padding)
    padding: Theme.spaceXS
    spacing: Theme.spaceSM
    hoverEnabled: true
    // Qt's Basic checkbox already handles Space. Use the same click path
    // for both Enter keys so toggled() and the owning binding stay in sync.
    Keys.onReturnPressed: event => { if (!event.isAutoRepeat) control.click() }
    Keys.onEnterPressed: event => { if (!event.isAutoRepeat) control.click() }
    font.family: Theme.fontFamily
    font.pixelSize: Theme.body
    background: null
    indicator: Rectangle {
        id: box
        width: 16; height: 16; radius: 4
        x: control.labelled ? control.leftPadding : (control.width - width) / 2
        y: Math.round((control.height - height) / 2)
        color: !control.enabled ? (control.checked ? Theme.primaryDisabledBg : Theme.switchTrackDisabled)
            : control.checked ? (control.down ? Theme.pressed : control.hovered ? Theme.hover : Theme.primary)
            : control.down ? Theme.pressedSurface : control.hovered ? Theme.hoverSurface : Theme.controlSurface
        border.color: !control.enabled ? Theme.line : control.checked ? "transparent"
            : control.hovered || control.down ? Theme.accent : Theme.switchTrackOff
        Shape {
            anchors.fill: parent
            visible: control.checked
            ShapePath {
                strokeColor: control.enabled ? Theme.primaryText : Theme.primaryDisabledText
                strokeWidth: 2
                capStyle: ShapePath.RoundCap
                joinStyle: ShapePath.RoundJoin
                fillColor: "transparent"
                startX: 3.5; startY: 8
                PathLine { x: 6.5; y: 11 }
                PathLine { x: 12.5; y: 5 }
            }
        }
        KleinFocusRing { focused: control.visualFocus; cornerRadius: box.radius }
    }
    contentItem: Item {
        implicitWidth: labels.x + Math.max(label.implicitWidth, detail.implicitWidth)
        implicitHeight: labels.implicitHeight
        Column {
            id: labels
            anchors.verticalCenter: parent.verticalCenter
            x: control.labelled ? box.width + control.spacing : 0
            width: Math.max(0, parent.width - x)
            spacing: 2
            PlainLabel {
                id: label
                visible: !!text
                width: parent.width
                text: control.text
                font: control.font
                wrapMode: Text.Wrap
                color: control.enabled ? Theme.ink : Theme.muted
            }
            PlainLabel {
                id: detail
                visible: !!text
                width: parent.width
                text: control.description
                textRole: "caption"
                wrapMode: Text.Wrap
                color: control.enabled ? Theme.secondary : Theme.muted
            }
        }
    }
}
