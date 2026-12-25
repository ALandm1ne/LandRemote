import QtQuick
import QtQuick.Controls.Basic

Button {
    id: control
    property bool primary: false
    property bool selected: highlighted
    property string variant: primary ? "primary" : "secondary"
    readonly property bool dark: variant === "dark"
    readonly property bool solid: variant === "primary" || (dark && selected)
    readonly property bool danger: variant === "danger" || variant === "quiet-danger"
    readonly property bool quiet: variant === "quiet" || variant === "ghost" || variant === "quiet-danger"
    readonly property color foreground: {
        if (!enabled) return dark ? Theme.glassSecondary : solid ? Theme.primaryDisabledText : Theme.muted
        if (solid) return Theme.primaryText
        if (dark) return Theme.glassText
        if (danger) return down ? Theme.primaryText : Theme.danger
        if (selected) return Theme.accentText
        return quiet && !hovered && !down ? Theme.secondary : Theme.ink
    }
    implicitHeight: 32
    padding: 0
    horizontalPadding: 12
    hoverEnabled: true
    font.family: Theme.fontFamily
    font.pixelSize: Theme.compact
    font.weight: solid || selected ? Font.DemiBold : Font.Normal
    contentItem: PlainLabel {
        text: control.text
        font: control.font
        horizontalAlignment: Text.AlignHCenter
        verticalAlignment: Text.AlignVCenter
        color: control.foreground
    }
    scale: down ? 0.98 : 1
    Behavior on scale { NumberAnimation { duration: Theme.motion; easing.type: Easing.OutCubic } }
    background: Rectangle {
        radius: Theme.radius
        color: {
            if (!control.enabled) {
                if (control.dark || control.quiet) return "transparent"
                return control.solid ? Theme.primaryDisabledBg : Theme.inset
            }
            if (control.solid) return control.down ? Theme.pressed : control.hovered ? Theme.hover : Theme.primary
            if (control.dark) return control.down ? Theme.glassBorder : control.hovered ? Theme.glassHover : "transparent"
            if (control.danger) {
                if (control.down) return Theme.dangerPressed
                if (control.hovered) return Theme.dangerBg
                return control.quiet ? "transparent" : Theme.controlSurface
            }
            if (control.selected) return control.down ? Theme.tintBorder : Theme.accentSoft
            if (control.down) return Theme.pressedSurface
            if (control.hovered) return Theme.hoverSurface
            return control.quiet ? "transparent" : Theme.controlSurface
        }
        border.width: 1
        border.color: {
            if (control.dark || control.quiet) return "transparent"
            if (!control.enabled) return control.solid ? Theme.primaryDisabledBorder : Theme.line
            if (control.solid) return "transparent"
            if (control.danger) return control.down ? Theme.dangerSolid : Theme.dangerBorder
            if (control.selected) return control.hovered ? Theme.accent : Theme.tintBorder
            return Theme.lineStrong
        }
        Rectangle {
            anchors.fill: parent
            anchors.margins: control.solid ? 2 : 0
            radius: control.solid ? Theme.smallRadius : Theme.radius
            visible: control.visualFocus
            color: "transparent"
            border.color: control.solid || control.dark ? Theme.primaryText : Theme.accent
        }
    }
}
