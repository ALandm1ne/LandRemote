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
    readonly property int videoControlWidth: 248
    readonly property int bitrate: prefs.bitrateMbps || 0
    readonly property int fpsCap: prefs.fpsCap || 0
    readonly property int targetFps: (stats.requestedFpsCap ?? prefs.fpsCap) || stats.monitorRefreshHz || monitorRefreshHz
    readonly property var fpsChoices: {
        const hz = monitorRefreshHz > 0 ? monitorRefreshHz : 60
        const rates = [30, 60, ...[90, 120, 144, 165, 240].filter(rate => rate <= hz)]
        if (hz >= 15 && hz <= 240 && !rates.includes(hz)) rates.push(hz)
        return [0, ...rates.sort((a, b) => a - b)]
    }
    signal edited(var change)
    spacing: Views.Theme.spaceMD

    component PropertyRow: RowLayout {
        Layout.fillWidth: true
        Layout.preferredHeight: Views.Theme.rowHeight
        spacing: Views.Theme.spaceSM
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
    component Choices: Views.KleinSegmented {
        required property var values
        required property var labels
        required property var current
        property var shortLabels: labels
        Layout.preferredWidth: 210
        Layout.minimumWidth: 0
        currentValue: current
        model: values.map((value, i) => ({
            value: value, label: labels[i] ?? "", shortLabel: shortLabels[i] ?? ""
        }))
    }
    component NumberField: Views.KleinField {
        id: field
        required property int minimum
        required property int maximum
        required property int current
        readonly property string readout: current ? String(current) : ""
        signal applied(int value)
        signal editEnded()
        Layout.preferredWidth: 72
        Layout.preferredHeight: Views.Theme.compactControlHeight
        horizontalAlignment: TextInput.AlignRight
        validator: IntValidator { bottom: field.minimum; top: field.maximum; locale: "C" }
        inputMethodHints: Qt.ImhDigitsOnly
        color: acceptableInput || !text ? Views.Theme.ink : Views.Theme.danger
        placeholderText: minimum + "–" + maximum
        Accessible.description: qsTr("范围 %1 到 %2，按回车确认").arg(minimum).arg(maximum)
        // Changes from the slider or a preset replace the readout. Unrelated
        // telemetry updates must leave an in-progress edit alone.
        onReadoutChanged: text = readout
        Component.onCompleted: text = readout
        function finish(accept) {
            const value = Number(text)
            if (accept && visible && acceptableInput && Number.isInteger(value) && value !== current)
                applied(value)
            text = readout
            editEnded()
        }
        onAccepted: finish(true)
        onActiveFocusChanged: {
            if (activeFocus) selectAll()
            else finish(true)
        }
        Keys.onEscapePressed: finish(false)
    }

    Views.KleinGroup {
        flat: true
        title: qsTr("画质与帧率")
        visible: editor.quality
        Views.KleinSwitch {
            objectName: "autoBitrate"
            Layout.fillWidth: true
            Layout.preferredHeight: Views.Theme.rowHeight
            trailingIndicator: true
            text: qsTr("自动码率")
            checked: !editor.bitrate
            property int manualRate: 30
            onVisibleChanged: if (!visible) manualRate = 30
            onToggled: {
                if (checked) manualRate = editor.bitrate
                editor.edited({bitrateMbps: checked ? 0 : manualRate})
            }
        }
        Choices {
            objectName: "bitratePresets"
            visible: editor.bitrate > 0
            Accessible.name: qsTr("常用码率")
            Layout.fillWidth: true
            Layout.preferredWidth: 1
            values: [15, 30, 50]
            labels: values.map(rate => rate + " Mbps")
            current: editor.bitrate
            onChosen: rate => editor.edited({bitrateMbps: rate})
        }
        PropertyRow {
            visible: editor.bitrate > 0
            Layout.topMargin: Views.Theme.spaceXS
            Views.KleinSlider {
                id: rateSlider; objectName: "targetBitrate"
                Layout.fillWidth: true; Layout.minimumWidth: 60
                Accessible.name: qsTr("预期码率 (Mbps)")
                from: 1; to: 300; stepSize: 1; live: false
                value: Math.max(1, editor.bitrate)
                function commit() {
                    const rate = valueAt(position)
                    if (rate !== editor.bitrate) editor.edited({bitrateMbps: rate})
                }
                onPressedChanged: if (!pressed) commit()
                onMoved: if (!pressed) commit()
            }
            NumberField {
                objectName: "customBitrate"
                Accessible.name: qsTr("自定义码率 (Mbps)")
                minimum: rateSlider.from
                maximum: rateSlider.to
                current: rateSlider.pressed ? rateSlider.valueAt(rateSlider.position) : editor.bitrate
                onApplied: value => editor.edited({bitrateMbps: value})
            }
            Caption { Layout.fillWidth: false; text: "Mbps" }
        }
        Caption {
            Layout.bottomMargin: Views.Theme.spaceXS
            textRole: "numeric"
            text: (editor.measuredMbps < 0 ? "" : qsTr("实测 %1 Mbps · ").arg(editor.measuredMbps.toFixed(1)))
                + (editor.bitrate ? qsTr("手动范围 1–300 Mbps") : qsTr("按链路质量与分辨率自适应（0.3–60 Mbps）"))
        }

        Divider {}
        PropertyRow {
            Views.PlainLabel { text: qsTr("帧率上限"); Layout.fillWidth: true; Layout.minimumWidth: implicitWidth }
            Views.KleinComboBox {
                id: fpsPicker
                objectName: "fpsPicker"
                Accessible.name: qsTr("帧率上限")
                Layout.preferredWidth: editor.videoControlWidth
                Layout.minimumWidth: 0
                model: editor.fpsChoices.map(rate => ({
                    value: rate,
                    label: rate ? rate + " fps" : editor.monitorRefreshHz > 0
                        ? qsTr("匹配本机 (%1 Hz)").arg(editor.monitorRefreshHz) : qsTr("匹配本机")
                })).concat([{value: -1, label: qsTr("自定义…")}])
                property bool editingCustom: false
                readonly property bool custom: editingCustom || !editor.fpsChoices.includes(editor.fpsCap)
                currentIndex: model.findIndex(option => option.value === (custom ? -1 : editor.fpsCap))
                onVisibleChanged: if (!visible) editingCustom = false
                onActivated: index => {
                    editingCustom = model[index].value === -1
                    if (editingCustom) customFps.forceActiveFocus(Qt.TabFocusReason)
                    else editor.edited({fpsCap: model[index].value})
                }
            }
        }
        PropertyRow {
            visible: fpsPicker.custom
            Views.PlainLabel { text: qsTr("自定义帧率"); Layout.fillWidth: true }
            NumberField {
                id: customFps; objectName: "customFps"
                Accessible.name: qsTr("自定义帧率 (fps)")
                minimum: 15; maximum: 240
                current: editor.fpsCap
                onApplied: value => editor.edited({fpsCap: value})
                onEditEnded: fpsPicker.editingCustom = false
            }
            Caption { Layout.fillWidth: false; text: "fps" }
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
        flat: true
        title: qsTr("编码与色彩")
        visible: editor.quality
        PropertyRow {
            visible: editor.formatControls
            Views.PlainLabel { text: qsTr("视频编码"); Layout.fillWidth: true; Layout.minimumWidth: implicitWidth }
            Choices {
                Accessible.name: qsTr("视频编码")
                Layout.preferredWidth: editor.videoControlWidth
                values: ["auto", "h264", "hevc", "av1"]
                labels: [qsTr("自动"), "H.264", "HEVC", "AV1"]
                current: editor.prefs.videoCodec || "auto"
                onChosen: codec => editor.edited({videoCodec: codec})
            }
        }
        PropertyRow {
            visible: editor.quality
            Views.PlainLabel { text: qsTr("编码策略"); Layout.fillWidth: true; Layout.minimumWidth: implicitWidth }
            Choices {
                Accessible.name: qsTr("编码策略")
                Layout.preferredWidth: editor.videoControlWidth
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
        PropertyRow {
            visible: editor.formatControls && editor.experimentalFeatures
            Views.PlainLabel { Layout.fillWidth: true; text: qsTr("10-bit HDR 透传") }
            Views.KleinSwitch {
                id: hdrSwitch
                objectName: "hdrSwitch"
                Accessible.name: qsTr("10-bit HDR 透传")
                Accessible.description: enabled ? hdrCaption.text : hdrHint.text
                // Older bridges reject the entire edit if it includes an unknown key.
                enabled: editor.experimentalFeatures && typeof editor.prefs.hdr === "boolean"
                checked: !!editor.prefs.hdr
                onToggled: editor.edited({hdr: checked})
            }
            HoverHandler { id: hdrHover }
            Views.KleinToolTip {
                id: hdrHint
                visible: !hdrSwitch.enabled && hdrHover.hovered
                text: qsTr("当前版本暂不支持更改 HDR 设置")
            }
        }
        Caption {
            id: hdrCaption
            visible: editor.formatControls && editor.experimentalFeatures
            Layout.bottomMargin: Views.Theme.spaceXS
            text: qsTr("两端均支持 HDR 显示与 10-bit 编解码时启用，否则自动 GPU 色调映射至 SDR")
        }
    }

    Views.KleinGroup {
        flat: true
        title: qsTr("音频设置")
        visible: editor.audio
        verticalPadding: 8
        PropertyRow {
            visible: editor.audio && editor.showOutputSelector
            Layout.preferredHeight: Math.max(Views.Theme.rowHeight, peerOutput.implicitHeight + Views.Theme.spaceSM)
            Views.PlainLabel {
                text: qsTr("播放设备")
                Layout.fillWidth: true
                Layout.minimumWidth: implicitWidth
            }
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
                activeId: editor.outputState.activeId || ""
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
                Accessible.name: qsTr("音频缓冲")
                values: ["low", "balanced", "smooth"]
                labels: [qsTr("低延迟 (40–80ms)"), qsTr("均衡 (60–120ms)"), qsTr("流畅抗抖 (100–200ms)")]
                shortLabels: [qsTr("低延迟"), qsTr("均衡"), qsTr("流畅抗抖")]
                current: editor.prefs.audioJitterMode
                onChosen: mode => editor.edited({audioJitterMode: mode})
            }
        }
        Divider {}
        PropertyRow {
            Views.PlainLabel { text: qsTr("Opus 码率"); Layout.fillWidth: true }
            Views.KleinComboBox {
                objectName: "opusPicker"
                Accessible.name: qsTr("Opus 码率")
                Layout.preferredWidth: 210
                Layout.minimumWidth: 0
                model: [64, 96, 128, 192, 256, 320, 510].map(rate => ({
                    value: rate, label: rate === 128 ? qsTr("128 kbps (默认)") : rate + " kbps"
                }))
                currentIndex: model.findIndex(option => option.value === (editor.prefs.audioBitrateKbps || 128))
                onActivated: index => editor.edited({audioBitrateKbps: model[index].value})
            }
        }
    }
}
