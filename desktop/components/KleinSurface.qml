pragma ComponentBehavior: Bound
import QtQuick

Rectangle {
    id: surface
    radius: Theme.largeRadius
    color: Theme.surface
    border.color: Theme.lineStrong
    // Cache the shadow perimeter. Blurring a full dialog blocks the first
    // animation frames on the software renderer.
    Canvas {
        z: -1
        anchors.fill: parent
        anchors.margins: -18
        renderTarget: Canvas.Image
        readonly property color shadow: Theme.shadowColor
        readonly property real corner: surface.radius
        onShadowChanged: requestPaint()
        onCornerChanged: requestPaint()
        onCanvasSizeChanged: requestPaint()
        onPaint: {
            const ctx = getContext("2d")
            ctx.reset()
            const r = Math.min(corner, surface.width / 2, surface.height / 2)
            if (r <= 0) return
            const feather = 14
            const extent = r + feather
            function fade(gradient) {
                gradient.addColorStop(0, Qt.alpha(shadow, shadow.a * 0.55))
                gradient.addColorStop(0.35, Qt.alpha(shadow, shadow.a * 0.23))
                gradient.addColorStop(0.7, Qt.alpha(shadow, shadow.a * 0.06))
                gradient.addColorStop(1, Qt.alpha(shadow, 0))
                return gradient
            }
            // Draw each straight edge and its leading quarter circle. Sharing
            // the falloff keeps the corner tangents seamless at fractional DPI.
            ctx.translate(18 + r, 22 + r)
            for (let i = 0; i < 4; ++i) {
                const length = (i % 2 ? surface.height : surface.width) - 2 * r
                ctx.fillStyle = fade(ctx.createRadialGradient(0, 0, r, 0, 0, extent))
                ctx.fillRect(-extent, -extent, extent, extent)
                ctx.fillStyle = fade(ctx.createLinearGradient(0, -r, 0, -extent))
                ctx.fillRect(0, -extent, length, extent)
                ctx.translate(length, 0)
                ctx.rotate(Math.PI / 2)
            }
        }
    }
    Rectangle {
        visible: Theme.darkMode
        x: surface.radius; y: 1
        width: Math.max(0, surface.width - x * 2); height: 1
        color: Qt.alpha(Theme.topHighlight, Theme.topHighlight.a * 0.3)
    }
}
