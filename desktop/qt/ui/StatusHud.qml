pragma ComponentBehavior: Bound
import QtQuick
import "../components" as Views

Rectangle {
    id: hud
    objectName: "statusHud"
    required property var media
    required property var stats
    required property bool reconnecting
    required property bool muted
    required property string duration
    required property string resolution
    required property real hudOpacity
    readonly property bool expanded: !!media.hudExpanded
    readonly property int targetFps: (stats.requestedFpsCap ?? media.fpsCap) || stats.monitorRefreshHz || 0
    focus: false
    activeFocusOnTab: false
    // Measure each visible line at its natural width. Round up in small steps
    // so a growing counter doesn't shift the overlay by a pixel every frame.
    implicitWidth: {
        if (!expanded) return 104
        let widest = 0
        for (const row of body.children)
            if (row.visible) widest = Math.max(widest, row.implicitWidth)
        return Math.min(264, Math.max(156, Math.ceil((widest + 18) / 8) * 8))
    }
    implicitHeight: body.implicitHeight + 16
    radius: Views.Theme.radius
    // Map the full 20–100% slider to a 74–100% backdrop. Even over white,
    // secondary text retains >4.5:1 contrast. Text itself stays opaque.
    color: Qt.alpha(Views.Theme.midnight, 0.675 + 0.325 * hudOpacity)
    border.color: Views.Theme.glassBorder

    component Metric: Text {
        width: body.width
        font.family: Views.Theme.monoFontFamily
        font.pixelSize: Views.Theme.caption
        font.features: ({ "tnum": 1 })
        color: Views.Theme.glassSecondary
        textFormat: Text.PlainText
        lineHeight: 16
        lineHeightMode: Text.FixedHeight
        wrapMode: hud.expanded ? Text.Wrap : Text.NoWrap
        elide: hud.expanded ? Text.ElideNone : Text.ElideRight
    }

    // Keep the entire overlay transparent to canvas input, including the detail rows.
    Column {
        id: body
        x: 9; y: 8
        width: parent.width - 18
        spacing: 2
        Metric {
            objectName: "hudDuration"
            color: Views.Theme.glassText
            text: hud.duration
        }
        Metric {
            objectName: "hudTransport"
            color: hud.reconnecting || hud.stats.transport === "TURN" ? Views.Theme.glassWarning : Views.Theme.glassSecondary
            text: hud.reconnecting ? qsTr("重连中") : hud.stats.transport || "—"
        }
        Metric {
            objectName: "hudFps"
            color: Views.Theme.glassText
            text: Math.round(hud.stats.fps || 0) + " fps"
        }
        Metric {
            objectName: "hudBitrate"
            text: {
                const kbps = hud.stats.bitrateKbps || 0
                return kbps > 0 && kbps < 1000 ? Math.round(kbps) + " kbps" : (kbps / 1000).toFixed(1) + " Mbps"
            }
        }
        Metric {
            objectName: "hudLatency"
            visible: !!hud.stats.rttKnown
            text: (hud.stats.rttKnown ? Math.round(hud.stats.rttMs) : "—") + " ms"
        }
        Metric {
            objectName: "hudResolution"
            visible: hud.expanded
            text: hud.resolution
        }
        Metric {
            objectName: "hudCapture"
            visible: hud.expanded
            text: {
                const path = hud.stats.capturePath && hud.stats.capturePath !== "unknown" ? hud.stats.capturePath : "—"
                const software = hud.stats.codec && hud.stats.decoderMode === "software"
                const codec = software ? qsTr("%1 (软解)").arg(hud.stats.codec) : hud.stats.codec || "—"
                const separator = software || hud.stats.activeChroma === "4:4:4" ? "\n" : " · "
                return path + separator + codec
            }
        }
        Metric {
            objectName: "hudFpsCap"
            visible: hud.expanded
            color: hud.stats.effectiveFpsCap > 0 && hud.targetFps > hud.stats.effectiveFpsCap
                ? Views.Theme.glassWarning : Views.Theme.glassSecondary
            text: qsTr("上限 %1 · %2").arg(hud.stats.effectiveFpsCap || hud.targetFps || "—")
                .arg(hud.media.encoderMode === "software" ? qsTr("软编") : qsTr("自动"))
        }
        Metric {
            objectName: "hudDrops"
            visible: hud.expanded
            // QString's numeric arg() rounds large counters to six significant digits.
            text: qsTr("丢帧 %1/%2").arg(String(hud.stats.upstreamDrops ?? hud.stats.droppedFrames ?? 0))
                .arg(String(hud.stats.pipeDrops || 0))
        }
        Metric {
            objectName: "hudAudio"
            visible: hud.expanded
            text: hud.muted ? qsTr("静音") : qsTr("音量 %1%").arg(hud.media.audioVolume)
        }
    }
}
