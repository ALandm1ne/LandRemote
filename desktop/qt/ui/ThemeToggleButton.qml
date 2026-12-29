pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import "../components" as Views

Views.ViewButton {
    id: control
    objectName: "themeToggleButton"
    readonly property bool dark: Views.Theme.darkMode
    property bool reducedMotion: false
    scale: reducedMotion ? 1 : down ? 0.98 : 1
    variant: "quiet"
    implicitWidth: 30; implicitHeight: 30
    padding: 0; horizontalPadding: 0
    text: dark ? qsTr("切换亮色") : qsTr("切换暗色")
    ToolTip {
        visible: control.hovered && control.enabled
        delay: 550
        text: control.text
        contentItem: Views.PlainLabel { text: control.text; font.pixelSize: Views.Theme.caption }
        background: Rectangle { color: Views.Theme.surface; border.color: Views.Theme.lineStrong; radius: Views.Theme.radius }
    }
    contentItem: Item {
        UtilityIcon {
            anchors.centerIn: parent
            glyph: control.dark ? "moon" : "sun"
            ink: control.hovered || control.visualFocus ? Views.Theme.ink : Views.Theme.secondary
            rotation: !control.reducedMotion && !control.dark && control.hovered ? 25 : 0
            scale: control.reducedMotion ? 1 : control.down ? 0.94 : control.hovered ? 1.05 : 1
            Behavior on rotation {
                enabled: !control.reducedMotion
                NumberAnimation { duration: Views.Theme.celestialRotate; easing.type: Easing.OutCubic }
            }
            Behavior on scale {
                enabled: !control.reducedMotion
                NumberAnimation { duration: Views.Theme.celestialScale; easing.type: Easing.OutCubic }
            }
        }
        component Spark: Canvas {
            id: star
            property int delay: 0
            opacity: 0
            scale: 0.55 + opacity * 0.55
            visible: !control.reducedMotion && control.dark && control.hovered
            onVisibleChanged: if (!visible) opacity = 0
            SequentialAnimation {
                running: star.visible
                PauseAnimation { duration: star.delay }
                NumberAnimation { target: star; property: "opacity"; to: 1; duration: Views.Theme.starRise; easing.type: Easing.OutQuad }
                NumberAnimation { target: star; property: "opacity"; to: 0; duration: Views.Theme.starFade; easing.type: Easing.InOutSine }
            }
            onPaint: {
                const c = getContext("2d")
                c.reset()
                c.scale(width / 8, height / 8)
                c.fillStyle = Views.Theme.ink
                c.beginPath()
                c.moveTo(4, 0)
                c.quadraticCurveTo(4.6, 3.4, 8, 4)
                c.quadraticCurveTo(4.6, 4.6, 4, 8)
                c.quadraticCurveTo(3.4, 4.6, 0, 4)
                c.quadraticCurveTo(3.4, 3.4, 4, 0)
                c.fill()
            }
        }
        Spark { x: 16; y: 4; width: 8; height: 8 }
        Spark { x: 22; y: 10; width: 5; height: 5; delay: Views.Theme.starDelay }
    }
}
