pragma ComponentBehavior: Bound
import QtQuick
import QtQuick.Controls.Basic
import QtQuick.Layouts
import "../components" as Views

ColumnLayout {
    id: editor
    required property var prefs
    property bool experimentalFeatures: false
    property bool quality: true
    property bool audio: true
    property bool showOutputSelector: true
    property var outputBridge: null
    property var outputState: ({})
    property real measuredMbps: -1
    property int monitorRefreshHz: 0
    property bool inSession: false
    property var stats: ({})
    readonly property bool formatControls: quality && (!inSession || prefs.videoCodec !== undefined)
    readonly property int targetFps: (stats.requestedFpsCap ?? prefs.fpsCap) || stats.monitorRefreshHz || monitorRefreshHz
    readonly property var fpsChoices: {
        const hz = monitorRefreshHz > 0 ? monitorRefreshHz : 60
        const rates = [30, 60, ...[90, 120, 144, 165, 240].filter(rate => rate <= hz)]
        if (hz >= 15 && hz <= 240 && !rates.includes(hz)) rates.push(hz)
        return [0, ...rates.sort((a, b) => a - b)]
    }
    signal edited(var change)
    spacing: 10

    component PropertyRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: 42
        spacing: 10
    }
    component Divider: Rectangle {
        Layout.fillWidth: true
        Layout.topMargin: 3; Layout.bottomMargin: 3
        implicitHeight: 1
        color: Views.Theme.line
    }
    component Caption: Views.PlainLabel {
        Layout.fillWidth: true; Layout.minimumWidth: 0
        wrapMode: Text.Wrap
        color: Views.Theme.secondary
        font.pixelSize: Views.Theme.caption
    }
    component Readout: Views.PlainLabel {
        textRole: "numeric"
        Layout.preferredWidth: 80
        horizontalAlignment: Text.AlignRight
        font.pixelSize: Views.Theme.compact
        font.weight: Font.DemiBold
    }
    component Choices: Views.KleinSegmented {
        id: choices
        required property var values
        required property var labels
        required property var current
        property var shortLabels: labels
        property bool stretch: false
        compactLabels: stretch
        Layout.fillWidth: stretch
        Layout.preferredWidth: stretch ? 1 : 210
        Layout.minimumWidth: 0
        currentValue: current
        model: values.map((value, i) => ({
            value: value, label: labels[i] ?? "", shortLabel: shortLabels[i] ?? ""
        }))
    }
    component CustomValue: PropertyRow {
        id: custom
        required property int minimum
        required property int maximum
        required property string label
        required property string unit
        required property string fieldName
        signal applied(int value)
        spacing: 8
        Views.PlainLabel {
            Layout.fillWidth: true; font.pixelSize: Views.Theme.compact
            color: Views.Theme.secondary; text: custom.label
        }
        Views.KleinField {
            id: field
            objectName: custom.fieldName
            Layout.preferredWidth: 80
            Layout.preferredHeight: 28
            horizontalAlignment: TextInput.AlignRight
            Accessible.name: custom.label + " (" + custom.unit + ")"
            placeholderText: custom.minimum + "–" + custom.maximum
            validator: IntValidator { bottom: custom.minimum; top: custom.maximum; locale: "C" }
            inputMethodHints: Qt.ImhDigitsOnly
            function commit() {
                if (acceptableInput && Number.isInteger(Number(text))) {
                    custom.applied(Number(text))
                    clear()
                }
            }
            onAccepted: commit()
        }
        Caption {
            Layout.fillWidth: false; Layout.preferredWidth: 36
            text: custom.unit
        }
        Views.ViewButton {
            text: qsTr("应用")
            implicitHeight: 28
            enabled: field.acceptableInput
            onClicked: field.commit()
        }
    }

    Views.KleinGroup {
        title: qsTr("画质与帧率")
        visible: editor.quality
        PropertyRow {
            Views.PlainLabel { text: qsTr("画面码率") }
            Views.KleinSlider {
                id: rateSlider; objectName: "targetBitrate"
                Layout.fillWidth: true; Layout.minimumWidth: 60
                Accessible.name: qsTr("预期码率")
                from: 1; to: 300; stepSize: 1; live: false
                value: Math.max(1, editor.prefs.bitrateMbps || 0)
                opacity: editor.prefs.bitrateMbps === 0 && !pressed ? 0.45 : 1
                function commit() {
                    const rate = valueAt(position)
                    if (rate !== editor.prefs.bitrateMbps) editor.edited({bitrateMbps: rate})
                }
                onPressedChanged: if (!pressed) commit()
                onMoved: if (!pressed) commit()
            }
            Readout {
                text: rateSlider.pressed ? rateSlider.valueAt(rateSlider.position) + " Mbps"
                    : editor.prefs.bitrateMbps ? editor.prefs.bitrateMbps + " Mbps" : qsTr("自动")
            }
        }
        Choices {
            Layout.preferredHeight: 32
            stretch: true
            values: [0, 8, 15, 30, 50, 100, 200, 300]
            labels: [qsTr("自动 (0)"), "8M", "15M", "30M", "50M", "100M", "200M", "300M"]
            shortLabels: values.map(rate => rate ? String(rate) : qsTr("自动"))
            current: editor.prefs.bitrateMbps
            onChosen: rate => editor.edited({bitrateMbps: rate})
        }
        CustomValue {
            minimum: 1; maximum: 300; label: qsTr("自定义码率"); unit: "Mbps"; fieldName: "customBitrate"
            onApplied: value => editor.edited({bitrateMbps: value})
        }
        Caption {
            Layout.bottomMargin: 4
            textRole: "numeric"
            text: (editor.measuredMbps < 0 ? "" : qsTr("实测 %1 Mbps · ").arg(editor.measuredMbps.toFixed(1)))
                + qsTr("自动模式按分辨率和帧率调整，最高 60 Mbps。")
        }

        Divider { visible: editor.quality }
        PropertyRow {
            Views.PlainLabel { text: qsTr("帧率上限") }
            Caption { text: editor.monitorRefreshHz > 0 ? qsTr("本机 %1 Hz").arg(editor.monitorRefreshHz) : "" }
            Readout { text: editor.prefs.fpsCap ? editor.prefs.fpsCap + " fps" : qsTr("匹配本机") }
        }
        Choices {
            Layout.preferredHeight: 32
            stretch: true
            firstCellMinimumWidth: 64
            values: editor.fpsChoices
            labels: values.map(rate => rate ? rate + " fps" : editor.monitorRefreshHz > 0
                ? qsTr("匹配本机 (%1 Hz)").arg(editor.monitorRefreshHz) : qsTr("匹配本机"))
            shortLabels: values.map(rate => rate ? String(rate) : qsTr("匹配本机"))
            current: editor.prefs.fpsCap
            onChosen: fps => editor.edited({fpsCap: fps})
        }
        CustomValue {
            minimum: 15; maximum: 240; label: qsTr("自定义帧率"); unit: "fps"; fieldName: "customFps"
            onApplied: value => editor.edited({fpsCap: value})
        }
        Caption {
            visible: editor.quality && editor.monitorRefreshHz > 0 && editor.prefs.fpsCap > editor.monitorRefreshHz
            text: qsTr("高于当前屏幕刷新率（%1 Hz），可用于降低延迟或测试").arg(editor.monitorRefreshHz)
        }
        Caption {
            visible: editor.quality && (!editor.inSession || editor.stats.effectiveFpsCap > 0)
            Layout.bottomMargin: 4
            text: {
                if (!editor.inSession)
                    return qsTr("实际帧率取决于被控端分辨率和协商的编码格式。")
                const cap = editor.stats.effectiveFpsCap || 0
                const codec = editor.stats.codec || "—"
                const level = codec === "H.264" && editor.stats.h264Level > 0
                    ? " L" + (editor.stats.h264Level / 10).toFixed(1) : ""
                if (editor.targetFps > cap)
                    return qsTr("目标 %1 fps · 当前 %2 上限 %3 fps").arg(editor.targetFps).arg(codec + level).arg(cap)
                return qsTr("当前 %1 上限 %2 fps · 此分辨率最高 %3 fps").arg(codec + level).arg(cap).arg(editor.stats.maxFpsForRes || "—")
            }
        }
    }
    Views.KleinGroup {
        title: qsTr("编码与色彩")
        visible: editor.quality
        PropertyRow {
            visible: editor.formatControls
            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("视频编码") }
            Choices {
                values: ["auto", "h264", "hevc"]
                labels: [qsTr("自动"), "H.264", "HEVC"]
                current: editor.prefs.videoCodec || "auto"
                onChosen: codec => editor.edited({videoCodec: codec})
            }
        }
        PropertyRow {
            visible: editor.quality
            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("编码策略") }
            Choices {
                values: ["auto", "software"]; labels: [qsTr("硬件优先"), qsTr("兼容软编 (H.264)")]
                shortLabels: [qsTr("硬件优先"), qsTr("兼容软编")]
                current: editor.prefs.encoderMode
                onChosen: mode => editor.edited({encoderMode: mode})
            }
        }

        PropertyRow {
            visible: editor.formatControls && editor.experimentalFeatures
            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("4:4:4 真彩文字") }
            Views.KleinSwitch {
                objectName: "chroma444Switch"
                Accessible.name: qsTr("4:4:4 真彩文字")
                checked: !!editor.prefs.chroma444
                onToggled: editor.edited({chroma444: checked})
            }
        }
        Caption {
            visible: editor.formatControls && editor.experimentalFeatures
            Layout.bottomMargin: 4
            text: {
                if (!editor.inSession || !editor.prefs.chroma444 || !editor.stats.activeChroma)
                    return qsTr("下次连接生效。双方支持 HEVC 4:4:4 时彩色文字更清晰，否则自动回退到 4:2:0。")
                if (editor.stats.activeChroma === "4:4:4") {
                    if (editor.stats.decoderMode === "software") return qsTr("当前已启用 HEVC 4:4:4（软解）")
                    if (editor.stats.decoderMode === "hardware") return qsTr("当前已启用 HEVC 4:4:4（硬解）")
                    return qsTr("当前已启用 HEVC 4:4:4")
                }
                if (editor.stats.hevc444Support === "unsupported")
                    return qsTr("当前已回退到 4:2:0。本机无法解码 HEVC 4:4:4，请确认已安装 HEVC 视频扩展。")
                return qsTr("当前已回退到 4:2:0。被控端未输出 HEVC 4:4:4。请检查编码策略，更改设置后重新连接。")
            }
        }
    }

    Views.KleinGroup {
        title: qsTr("音频设置")
        visible: editor.audio
        verticalPadding: 8
        PropertyRow {
            visible: editor.audio && editor.showOutputSelector
            Layout.preferredHeight: Math.max(40, peerOutput.implicitHeight + 6)
            Views.PlainLabel { text: qsTr("播放设备"); Layout.fillWidth: true }
            Views.AudioOutputSelector {
                id: peerOutput; objectName: "peerAudioOutput"
                Layout.preferredWidth: 300; Layout.minimumWidth: 0
                allowInherit: true
                inheritedDeviceId: editor.outputBridge?.audioOutputDeviceId || ""
                selectedMode: editor.prefs.audioOutputDeviceId == null ? "inherit"
                    : editor.prefs.audioOutputDeviceId ? "pinned" : "default"
                selectedDeviceId: editor.prefs.audioOutputDeviceId || ""
                supported: !!editor.outputBridge?.audioOutputsSupported
                outputs: editor.outputBridge?.audioOutputs || []
                busy: !!editor.outputBridge?.busy
                status: editor.outputState.status || "idle"
                activeName: editor.outputState.activeName || ""
                errorText: editor.outputState.error || editor.outputBridge?.audioOutputError || ""
                onChosen: id => editor.edited({audioOutputDeviceId: id})
                onRefreshRequested: editor.outputBridge.listAudioOutputs()
            }
        }
        PropertyRow {
            Layout.preferredHeight: 44
            ColumnLayout {
                Layout.fillWidth: true; spacing: 2
                Views.PlainLabel { text: qsTr("音频缓冲") }
                Caption {
                    text: editor.prefs.audioJitterMode === "low" ? "40–80 ms"
                        : editor.prefs.audioJitterMode === "smooth" ? "100–200 ms" : "60–120 ms"
                }
            }
            Choices {
                values: ["low", "balanced", "smooth"]
                labels: [qsTr("低延迟 (40–80ms)"), qsTr("均衡 (60–120ms)"), qsTr("流畅抗抖 (100–200ms)")]
                shortLabels: [qsTr("低延迟"), qsTr("均衡"), qsTr("流畅抗抖")]
                current: editor.prefs.audioJitterMode
                onChosen: mode => editor.edited({audioJitterMode: mode})
            }
        }
        Divider { visible: editor.audio }
        PropertyRow {
            Views.PlainLabel { text: qsTr("Opus 码率") }
            Caption { text: qsTr("默认 128 kbps") }
            Readout { text: (editor.prefs.audioBitrateKbps || 128) + " kbps" }
        }
        Choices {
            Layout.preferredHeight: 32
            stretch: true
            values: [64, 96, 128, 192, 256, 320, 510]
            labels: ["64 kbps", "96 kbps", qsTr("128 kbps (默认)"), "192 kbps", "256 kbps", "320 kbps", "510 kbps"]
            shortLabels: values.map(rate => String(rate))
            current: editor.prefs.audioBitrateKbps || 128
            onChosen: rate => editor.edited({audioBitrateKbps: rate})
        }
    }
}
