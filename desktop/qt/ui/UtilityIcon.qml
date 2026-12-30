import QtQuick

// Rasterize the 20-unit vector grid at the current window DPR. The pen
// stays 1.5 logical pixels wide regardless of icon size or screen scale.
Item {
    id: icon
    required property string glyph
    required property color ink
    implicitWidth: 20
    implicitHeight: 20
    readonly property real side: Math.round(Math.min(width, height) * Screen.devicePixelRatio) / Screen.devicePixelRatio

    function pathFor(name) {
        switch (name) {
        case "moon": return "M9.5 2.3C4.7 2.9 1.5 7.7 3 12.4C5 18.7 14.4 19.5 17.5 12.5C11.5 14 6.8 8.3 9.5 2.3Z"
        case "sun": return "M14 10a4 4 0 1 1-8 0 4 4 0 1 1 8 0M10 1.5v2M10 16.5v2M1.5 10h2M16.5 10h2"
            + "M4 4l1.4 1.4M14.6 14.6L16 16M4 16l1.4-1.4M14.6 5.4L16 4"
        case "gear":
            let path = ""
            for (let i = 0; i < 8; ++i) {
                for (const [a, r] of [[-0.17, 8.3], [0.17, 8.3], [0.26, 6.6], [0.52, 6.6]]) {
                    const t = i * Math.PI / 4 + a
                    path += (path ? "L" : "M") + (10 + r * Math.cos(t)) + " " + (10 + r * Math.sin(t))
                }
            }
            return path + "ZM13 10a3 3 0 1 0-6 0 3 3 0 1 0 6 0"
        case "refresh": return "M17 10a7 7 0 1 1-1-3.6M16 2v4.5h-4.5"
        case "eye": return "M1.5 10Q5 4 10 4T18.5 10Q15 16 10 16T1.5 10ZM13 10a3 3 0 1 1-6 0 3 3 0 1 1 6 0"
        case "eyeOff": return "M2.5 2.5l15 15M5 5.8Q3 7.4 1.5 10Q5 16 10 16Q12.1 16 14 14.9"
            + "M8.5 4.2Q9.2 4 10 4Q15 4 18.5 10Q17.6 11.6 16.5 12.7M7.9 7.9a3 3 0 0 0 4.2 4.2"
        case "check": return "M3.5 10l4.5 4.5 8.5-9"
        case "plus": return "M3.5 10h13M10 3.5v13"
        case "minimize": return "M5 10h10"
        case "maximize": return "M5.5 5.5h9v9h-9Z"
        case "restore": return "M4.5 7.5h8v8h-8ZM7.5 7.5v-3h8v8h-3"
        case "close": return "M5 5l10 10M5 15L15 5"
        case "shield": return "M10 1.5l7 2.7V9Q17 15 10 18.5Q3 15 3 9V4.2ZM7 10l2 2 4.5-4.5"
        case "chevronRight": return "M7.5 5l5 5-5 5"
        case "back":
        case "chevronLeft": return "M12.5 5l-5 5 5 5"
        case "chevronDown": return "M5 8l5 5 5-5"
        case "sliders": return "M2.5 6H6m4 0h7.5M2.5 14H10m4 0h3.5M6 6a2 2 0 1 0 4 0 2 2 0 1 0-4 0M10 14a2 2 0 1 0 4 0 2 2 0 1 0-4 0"
        case "download": return "M10 2.5v10M6 9l4 4 4-4M3 13v2q0 2 2 2h10q2 0 2-2v-2"
        case "globe": return "M18 10a8 8 0 1 0-16 0 8 8 0 1 0 16 0M2 10h16M10 2C5 5 5 15 10 18C15 15 15 5 10 2"
        case "activity": return "M2 10h4l2.5-7L12 17l2.5-7H18"
        case "computer": return "M2 12l2.5-8h11l2.5 8v4H2ZM2 12h16M14 14h1"
        case "home": return "M2 9l8-7 8 7M4 8v9h4v-6h4v6h4V8"
        case "folder":
        case "folderPlus": return "M2 6q0-2 2-2h4l2 2h6q2 0 2 2v7q0 2-2 2H4q-2 0-2-2ZM2 8h16"
            + (name === "folderPlus" ? "M8 12.5h4M10 10.5v4" : "")
        case "file": return "M5 2h6l5 5v11H5ZM11 2v5h5M8 11h5M8 14h4"
        case "upload": return "M10 13V3M6 7l4-4 4 4M3 13v2q0 2 2 2h10q2 0 2-2v-2"
        case "arrowUp": return "M10 17V3M4 9l6-6 6 6"
        case "edit": return "M3 17l1-4L15 2l3 3L7 16ZM12 5l3 3"
        case "trash": return "M3 5h14M8 5V2h4v3M5 5l1 13h8l1-13M8.5 8v7M11.5 8v7"
        case "monitor": return "M2 3h16v11H2ZM10 14v3M6 17h8"
        case "assistance": return "M2.5 11V9a7.5 7.5 0 0 1 15 0v4q0 4-4 4H11"
            + "M2.5 9h2q1.5 0 1.5 1.5v3Q6 15 4.5 15h-1q-1 0-1-1ZM17.5 9h-2Q14 9 14 10.5v3q0 1.5 1.5 1.5H17M9 17h2"
        case "volume": return "M2 8h3l5-4v12l-5-4H2ZM13 7q3 3 0 6M15.5 4.5q5 5.5 0 11"
        case "clipboard": return "M7 4H4v14h12V4h-3M7 2h6v4H7ZM7 10h6M7 13h4"
        case "fullscreen": return "M3 8V3h5M12 3h5v5M17 12v5h-5M8 17H3v-5"
        case "copy": return "M7 7h10v11H7ZM4 13H3V2h10v2"
        case "search": return "M14 8a6 6 0 1 0-12 0 6 6 0 1 0 12 0M12 12l6 6"
        case "lock": return "M4 8h12v10H4ZM6 8V6a4 4 0 0 1 8 0v2M10 12v2"
        case "more": return "M4 10h.5M10 10h.5M16 10h.5"
        default: return ""
        }
    }
    Canvas {
        id: drawing
        anchors.centerIn: parent
        anchors.alignWhenCentered: false
        renderTarget: Canvas.Image
        width: Math.round(icon.side * Screen.devicePixelRatio)
        height: width
        scale: 1 / Screen.devicePixelRatio
        readonly property string outline: icon.pathFor(icon.glyph)
        readonly property color stroke: icon.ink
        onOutlineChanged: requestPaint()
        onStrokeChanged: requestPaint()
        onWidthChanged: requestPaint()
        onScaleChanged: requestPaint()
        onPaint: {
            if (width <= 0) return
            const pen = getContext("2d")
            pen.reset()
            pen.scale(width / 20, width / 20)
            pen.lineWidth = 30 / icon.side
            pen.strokeStyle = stroke
            pen.lineJoin = "round"
            pen.lineCap = "round"
            pen.path = outline
            pen.stroke()
        }
    }
}
