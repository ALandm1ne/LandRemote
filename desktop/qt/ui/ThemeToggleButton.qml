pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import "../components" as Views

Views.ViewButton {
    id: control
    objectName: "themeToggleButton"
    readonly property bool dark: Views.Theme.darkMode
    onDarkChanged: themeIcon.requestPaint()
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
        Canvas {
            id: themeIcon
            anchors.centerIn: parent
            width: 22; height: 22
            rotation: !control.dark && control.hovered ? 35 : 0
            scale: control.down ? 0.86 : control.hovered ? 1.08 : 1
            Behavior on rotation { NumberAnimation { duration: Views.Theme.celestialRotate; easing.type: Easing.OutCubic } }
            Behavior on scale { NumberAnimation { duration: Views.Theme.celestialScale; easing.type: Easing.OutCubic } }
            property color ink: control.hovered || control.visualFocus ? Views.Theme.ink : Views.Theme.secondary
            onInkChanged: requestPaint()
            onPaint: {
                const c = getContext("2d")
                c.reset()
                c.strokeStyle = ink
                c.lineWidth = 1.7
                c.lineCap = "round"
                c.lineJoin = "round"
                c.beginPath()
                if (control.dark) {
                    c.moveTo(10.3, 2.7)
                    c.bezierCurveTo(5, 3.2, 1.5, 8.5, 3.3, 13.8)
                    c.bezierCurveTo(5.5, 20.6, 15.7, 21.5, 19.1, 13.8)
                    c.bezierCurveTo(12.5, 15.5, 7.5, 9.2, 10.3, 2.7)
                    c.closePath()
                } else {
                    c.arc(11, 11, 4.2, 0, Math.PI * 2)
                    for (let i = 0; i < 8; ++i) {
                        const t = Math.PI * i / 4
                        c.moveTo(11 + 7 * Math.cos(t), 11 + 7 * Math.sin(t))
                        c.lineTo(11 + 9 * Math.cos(t), 11 + 9 * Math.sin(t))
                    }
                }
                c.stroke()
            }
        }
        component Spark: Canvas {
            id: star
            property int delay: 0
            opacity: 0
            scale: 0.55 + opacity * 0.55
            visible: control.dark && control.hovered
            onVisibleChanged: if (!visible) opacity = 0
            SequentialAnimation {
                running: star.visible
                loops: Animation.Infinite
                PauseAnimation { duration: star.delay }
                NumberAnimation { target: star; property: "opacity"; to: 1; duration: Views.Theme.starRise; easing.type: Easing.OutQuad }
                NumberAnimation { target: star; property: "opacity"; to: 0.1; duration: Views.Theme.starFade; easing.type: Easing.InOutSine }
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
